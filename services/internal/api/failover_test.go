package api_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// meanwhile answers not_sent after something has happened.
type meanwhile struct {
	*sender
	then func()
}

func (m meanwhile) Send(context.Context, provider.SendOp) provider.SendOutcome {
	m.then()
	return provider.NotSent
}

func attempts(e *testenv.Env) string {
	return testenv.One[string](e, `SELECT coalesce(string_agg(attempt || ' ' || adapter_id || ' ' || coalesce(outcome, '?'),
		', ' ORDER BY operation_id, attempt), '') FROM tg.code_attempts`)
}

// Whatever ends the right to send while one provider is being asked ends the failover: the next is not claimed,
// nothing is charged and nothing counted.
func TestNoNextClaimAfterTheRightToSendEnds(t *testing.T) {
	for name, c := range map[string]struct {
		then func(e *testenv.Env)
		code string
	}{
		"ten seconds have passed": {func(e *testenv.Env) { e.Advance(11 * time.Second) }, "provider_unavailable"},
		"the kill switch":         {func(e *testenv.Env) { e.Exec("UPDATE tg.budgets SET kill_switch=true WHERE budget_id='*'") }, "service_unavailable"},
		"the verification was denied": {func(e *testenv.Env) {
			e.Exec("UPDATE tg.verifications SET status='denied', completed_at=tg.clock()")
		}, "provider_unavailable"},
		"the code has expired": {func(e *testenv.Env) {
			e.Exec("UPDATE tg.code_sends SET code_expires_at=tg.clock()")
		}, "provider_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			second := &counted{CodeSender: another{&sender{provider.Accepted}}}
			a := someone(1)
			vid := open(e, 1, a)
			e.Svc.Providers.Senders["sms"] = []provider.CodeSender{meanwhile{&sender{}, func() { c.then(e) }}, second}
			want(t, sendAs(e, vid, a), 503, "code", c.code)
			if second.asked != 0 || attempts(e) != "1 mock-second not_sent" || total(e, "released") != 5 || total(e, "reserved") != 0 {
				t.Error(second.asked, attempts(e), tally(e))
			}
			if got := testenv.One[string](e, "SELECT state FROM tg.code_sends"); got != "not_sent" {
				t.Error(got)
			}
		})
	}
}

// A failover is one operation: one reservation, one row, one attempt per provider.
func TestFailoverIsOneOperation(t *testing.T) {
	e := env(t)
	first, second := &sender{provider.NotSent}, &counted{CodeSender: another{&sender{provider.Accepted}}}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{first, second}
	want(t, sendNew(e, 1, someone(1)), 200, "status", "code_sent")
	if got := attempts(e); got != "1 mock-second not_sent, 2 mock-sms accepted" {
		t.Error(got)
	}
	if got := testenv.One[string](e, "SELECT adapter_id || ' ' || state FROM tg.code_sends"); got != "mock-sms accepted" {
		t.Error(got)
	}
	if got := testenv.One[int](e, "SELECT count(*) FROM tg.spend WHERE tenant_id <> '-'"); got != 1 {
		t.Error("reservations", got)
	}
	second.CodeSender = another{&sender{provider.NotSent}}
	want(t, sendNew(e, 2, someone(2)), 503, "code", "provider_unavailable")
	if got := testenv.One[int](e, "SELECT count(*) FROM tg.code_attempts WHERE outcome='not_sent'"); got != 3 {
		t.Error(attempts(e))
	}
}

// Without a committed claim nobody is called, and the row left behind is closed as never sent.
func TestNoCallWithoutAClaim(t *testing.T) {
	e := env(t)
	only := &counted{CodeSender: &sender{provider.Accepted}}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{only}
	e.Exec(`CREATE FUNCTION tgtest.refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'no'; END $$`)
	e.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON tg.code_attempts FOR EACH ROW EXECUTE FUNCTION tgtest.refuse()`)
	a := someone(1)
	vid := open(e, 1, a)
	if r := sendAs(e, vid, a); r.Status < 500 || only.asked != 0 {
		t.Fatal(r.Status, only.asked)
	}
	e.Exec("DROP TRIGGER refuse ON tg.code_attempts")
	// a resend that meets the row after 30 s closes it and goes on
	e.Advance(time.Minute)
	want(t, sendAs(e, vid, a), 200, "status", "code_sent")
	if got := testenv.One[string](e, "SELECT string_agg(state, ',' ORDER BY created_at) FROM tg.code_sends"); got !=
		"not_sent,accepted" || only.asked != 1 {
		t.Error(got, only.asked)
	}
}

// A second provider that cannot take the claim's place, being full or closed off, is not asked: the send is not
// sent and its money returned.
func TestNoRoomForTheSecondClaim(t *testing.T) {
	for name, take := range map[string]func(e *testenv.Env){
		"full": func(e *testenv.Env) {
			for _, tenant := range []string{"x", "y"} {
				for range 10 {
					if _, err := e.Svc.Router.Acquire(context.Background(), "mock-sms", "code_delivery:sms", tenant, nil); err != nil {
						e.T.Fatal(err)
					}
				}
			}
		},
		"its circuit open": func(e *testenv.Env) {
			for n := range 5 {
				slot, err := e.Svc.Router.Acquire(context.Background(), "mock-sms", "code_delivery:sms", "x", nil)
				if err != nil {
					e.T.Fatal(err)
				}
				slot.Report(router.Failure, router.Subject{Verification: fmt.Sprint(n), Number: fmt.Sprint(n)})
				slot.Release()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			second := &counted{CodeSender: another{&sender{provider.Accepted}}}
			e.Svc.Providers.Senders["sms"] = []provider.CodeSender{meanwhile{&sender{}, func() { take(e) }}, second}
			r := sendNew(e, 1, someone(1))
			want(t, r, 503, "code", "provider_unavailable")
			if second.asked != 0 || attempts(e) != "1 mock-second not_sent" || total(e, "released") != 5 || total(e, "reserved") != 0 {
				t.Error(second.asked, attempts(e), tally(e))
			}
		})
	}
}

// A claim refused because somebody else has settled the send answers what the row says, not that nothing was sent.
func TestASendSettledByAnotherIsAnsweredFromTheRow(t *testing.T) {
	e := env(t)
	second := &counted{CodeSender: another{&sender{provider.Accepted}}}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{meanwhile{&sender{}, func() {
		e.Exec("UPDATE tg.code_sends SET state='ambiguous'")
		e.Exec("UPDATE tg.code_attempts SET outcome='ambiguous'")
	}}, second}
	r := sendNew(e, 1, someone(1))
	want(t, r, 200)
	if code, _ := r.Body["code"].(map[string]any); second.asked != 0 || total(e, "reserved") != 5 {
		t.Error(second.asked, tally(e), code)
	}
}
