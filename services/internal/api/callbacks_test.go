package api_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"context"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adaptertest"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

var callbackSecret = []byte("a secret that only this test knows")

// reporting is a message adapter served over mutual TLS whose provider does what send says.
type reporting struct {
	e    *testenv.Env
	send func(provider.SendOp) provider.SendOutcome
	ops  []provider.SendOp
}

func (*reporting) ID() string          { return "mock-sms" }
func (*reporting) Environment() string { return "mock" }
func (r *reporting) Send(_ context.Context, op provider.SendOp) provider.SendOutcome {
	r.ops = append(r.ops, op)
	return r.send(op)
}

func reports(t *testing.T, e *testenv.Env, then ...provider.CodeSender) *reporting {
	t.Helper()
	b, d, err := adapter.Mock("mock-sms", mock.Discard, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	r := &reporting{e: e, send: func(provider.SendOp) provider.SendOutcome { return provider.Ambiguous }}
	b.SMS = r
	b.Reports.(*mock.Reports).Secret = callbackSecret
	running := adaptertest.Start(t, b, d)
	e.Svc.Providers.Senders["sms"] = append([]provider.CodeSender{running.Client}, then...)
	return r
}

func report(id, tenant, operation, status string) []byte {
	b, _ := json.Marshal(map[string]any{"events": []map[string]string{{"event_id": id, "tenant": tenant,
		"operation_id": operation, "status": status}}})
	return b
}

func post(e *testenv.Env, adapterID, signature string, body []byte) testenv.Response {
	return e.Do(testenv.Request{Method: "POST", Path: "/v1/provider-callbacks/" + adapterID, Key: "-", NoIdem: true,
		Headers: map[string]string{mock.SignatureHeader: signature}, Body: json.RawMessage(body)})
}

func signed(e *testenv.Env, id string, op provider.SendOp, status string) testenv.Response {
	body := report(id, op.Tenant, op.OperationID, status)
	return post(e, "mock-sms", mock.Sign(callbackSecret, time.Now(), body), body)
}

// books is what the send is, what was booked for it and what has been counted.
func books(e *testenv.Env) string {
	return testenv.One[string](e, `SELECT format('%s; %s; counted %s; verification sends %s',
		(SELECT string_agg(state, ',' ORDER BY created_at) FROM tg.code_sends),
		(SELECT string_agg(state || ' ' || amount_minor, ',' ORDER BY at) FROM tg.spend WHERE tenant_id <> '-'),
		(SELECT count(*) FROM tg.limit_events WHERE scope NOT LIKE 'start%' AND tenant_id <> '-'),
		(SELECT max(send_count) FROM tg.verifications))`)
}

// An authentic report finishes an ambiguous send once. Repeating it, or contradicting it later, changes nothing.
func TestCallbackFinishesAnAmbiguousSend(t *testing.T) {
	for status, state := range map[string]string{"delivered": "accepted", "rejected": "rejected"} {
		t.Run(status, func(t *testing.T) {
			e := env(t)
			r := reports(t, e)
			want(t, sendNew(e, 1, someone(1)), 200)
			before := books(e)
			counted := before[strings.Index(before, "; counted"):]
			if !strings.HasPrefix(before, "ambiguous; reserved 5;") {
				t.Fatal(before)
			}
			for range 2 {
				want(t, signed(e, "event-1", r.ops[0], status), 204)
			}
			want(t, signed(e, "event-2", r.ops[0], "rejected"), 204)
			if got := books(e); got != state+"; spent 5"+counted {
				t.Error(got)
			}
			if len(r.ops) != 1 || testenv.One[int](e, "SELECT count(*) FROM tg.callback_events") != 2 {
				t.Error("calls", len(r.ops))
			}
		})
	}
}

// Forged, stale, altered and mismatched reports change nothing (T20).
func TestCallbackRefusals(t *testing.T) {
	e := env(t)
	r := reports(t, e)
	want(t, sendNew(e, 1, someone(1)), 200)
	op, before := r.ops[0], books(e)
	body := report("event-1", op.Tenant, op.OperationID, "delivered")
	now := time.Now()
	good := mock.Sign(callbackSecret, now, body)
	for name, c := range map[string]struct {
		signature string
		body      []byte
	}{
		"no signature":     {"", body},
		"another secret":   {mock.Sign([]byte("another"), now, body), body},
		"stale":            {mock.Sign(callbackSecret, now.Add(-6*time.Minute), body), body},
		"from the future":  {mock.Sign(callbackSecret, now.Add(6*time.Minute), body), body},
		"an altered body":  {good, report("event-1", op.Tenant, op.OperationID, "rejected")},
		"a changed time":   {strings.Replace(good, fmt.Sprintf("t=%d", now.Unix()), fmt.Sprintf("t=%d", now.Unix()+1), 1), body},
		"too large":        {good, []byte(`"` + strings.Repeat("x", 70_000) + `"`)},
		"an unknown state": {mock.Sign(callbackSecret, now, report("e", op.Tenant, op.OperationID, "read")), report("e", op.Tenant, op.OperationID, "read")},
	} {
		if got := post(e, "mock-sms", c.signature, c.body); got.Status != 401 {
			t.Error(name, got.Status, string(got.Raw))
		}
	}
	// authentic, but about no dispatch of this adapter
	for name, b := range map[string][]byte{
		"another tenant":    report("event-2", "demo-b", op.OperationID, "delivered"),
		"another operation": report("event-3", op.Tenant, "00000000-0000-4000-8000-000000000009", "delivered"),
		"not an operation":  report("event-4", op.Tenant, strings.Repeat("x", 36), "delivered"),
	} {
		if got := post(e, "mock-sms", mock.Sign(callbackSecret, now, b), b); got.Status != 204 {
			t.Error(name, got.Status, string(got.Raw))
		}
	}
	for _, other := range []string{"mock-voice", "mock-camara", "mock-nobody"} {
		want(t, post(e, other, good, body), 404)
	}
	if got := books(e); got != before {
		t.Error(got)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.callback_events"); n != 0 {
		t.Error("events kept", n)
	}
}

// After 24 hours the money is booked already: a report then changes the status only. Events are kept for 30 days.
func TestCallbackAfterTheBooking(t *testing.T) {
	e := env(t)
	r := reports(t, e)
	want(t, sendNew(e, 1, someone(1)), 200)
	e.Advance(25 * time.Hour)
	if err := e.Svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	want(t, signed(e, "late", r.ops[0], "delivered"), 204)
	if got := testenv.One[string](e, `SELECT (SELECT state FROM tg.code_sends) || ' ' ||
		(SELECT string_agg(state || ' ' || amount_minor, ',') FROM tg.spend WHERE tenant_id <> '-')`); got != "accepted spent 5" {
		t.Error(got)
	}
	e.Advance(31 * 24 * time.Hour)
	if err := e.Svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.callback_events"); n != 0 {
		t.Error("events kept", n)
	}
}

func raised(e *testenv.Env) int {
	return testenv.One[int](e, "SELECT count(*) FROM tg.alarms WHERE kind='delivered_after_not_sent'")
}

// "Delivered" for a send recorded as not sent is the only sign of a double send: an alarm and an audit event, and
// no money moves.
func TestDeliveredAfterNotSent(t *testing.T) {
	e := env(t)
	r := reports(t, e)
	r.send = func(provider.SendOp) provider.SendOutcome { return provider.NotSent }
	want(t, sendNew(e, 1, someone(1)), 503)
	before := books(e)
	for range 2 {
		want(t, signed(e, "event-1", r.ops[0], "delivered"), 204)
	}
	if got := books(e); got != before || !strings.HasPrefix(got, "not_sent; released 5") {
		t.Error(got)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action='send.delivered_after_not_sent'"); n != 1 || raised(e) != 1 {
		t.Error("audit", n, "alarms", raised(e))
	}
}

// A report that arrives while the send is in flight is applied when the send is settled. One that says delivered
// ends the failover, whatever the adapter answers.
func TestCallbackWhileTheSendIsInFlight(t *testing.T) {
	for name, c := range map[string]struct {
		answer provider.SendOutcome
		status string
		state  string
		alarms int
	}{
		"delivered, answer unknown":  {provider.Ambiguous, "delivered", "accepted", 0},
		"rejected, answer unknown":   {provider.Ambiguous, "rejected", "rejected", 0},
		"delivered, answer not sent": {provider.NotSent, "delivered", "accepted", 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			second := &counted{CodeSender: &sender{provider.Accepted}}
			r := reports(t, e, second)
			r.send = func(op provider.SendOp) provider.SendOutcome {
				if got := signed(e, "early", op, c.status); got.Status != 204 {
					t.Error(got.Status, string(got.Raw))
				}
				return c.answer
			}
			want(t, sendNew(e, 1, someone(1)), 200, "status", "code_sent")
			if got := books(e); !strings.HasPrefix(got, c.state+"; spent 5;") || !strings.HasSuffix(got, "sends 1") {
				t.Error(got)
			}
			if second.asked != 0 || raised(e) != c.alarms {
				t.Error("second asked", second.asked, "alarms", raised(e))
			}
		})
	}
}

func TestCallbackWithAnUpperCaseOperationID(t *testing.T) {
	e := env(t)
	r := reports(t, e)
	want(t, sendNew(e, 1, someone(1)), 200)
	op := r.ops[0]
	op.OperationID = strings.ToUpper(op.OperationID)
	want(t, signed(e, "event-1", op, "delivered"), 204)
	if got := books(e); !strings.HasPrefix(got, "accepted; spent 5;") {
		t.Error(got)
	}
}

// during is a second provider that lets something happen while it is being called.
type during struct{ do func() }

func (during) ID() string          { return "mock-second" }
func (during) Environment() string { return "mock" }
func (d during) Send(context.Context, provider.SendOp) provider.SendOutcome {
	d.do()
	return provider.NotSent
}

// The first attempt was recorded not sent and the second runs, when the first turns out to have delivered. Then the
// second sends nothing: the send is accepted all the same, its money stays booked and its code works.
func TestDeliveredByAnEarlierAttempt(t *testing.T) {
	e := env(t)
	var r *reporting
	r = reports(t, e, during{func() {
		if got := signed(e, "first", r.ops[0], "delivered"); got.Status != 204 {
			t.Error(got.Status, string(got.Raw))
		}
	}})
	r.send = func(provider.SendOp) provider.SendOutcome { return provider.NotSent }
	sent := sendNew(e, 1, someone(1))
	want(t, sent, 200, "status", "code_sent")
	if got := books(e); !strings.HasPrefix(got, "accepted; spent 5;") || !strings.HasSuffix(got, "sends 1") {
		t.Error(got)
	}
	if got := attempts(e); got != "1 mock-sms not_sent, 2 mock-second not_sent" {
		t.Error(got)
	}
	if got := testenv.One[string](e, "SELECT adapter_id FROM tg.code_sends"); got != "mock-sms" {
		t.Error(got)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action='send.delivered_after_not_sent'"); n != 1 || raised(e) != 1 {
		t.Error("audit", n, "alarms", raised(e))
	}
	if got := testenv.One[bool](e, "SELECT superseded_at IS NULL FROM tg.code_sends"); !got {
		t.Error("the code the person has is void")
	}
}
