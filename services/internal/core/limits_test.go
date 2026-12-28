package core_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

var (
	sms       = []string{"sms_otp"}
	byNetwork = []string{"number_verification", "sms_otp"}
	allowNet  = map[string]any{"network_authorization": "mock-network-authorization"}
)

// hang is a provider that ignores its deadline.
type hang struct{ release chan struct{} }

func newHang(t *testing.T) hang {
	h := hang{make(chan struct{})}
	t.Cleanup(func() { close(h.release) })
	return h
}
func (hang) ID() string          { return "mock-hang" }
func (hang) Environment() string { return "mock" }
func (h hang) VerifyNumber(context.Context, provider.NetworkOp) provider.NetworkResult {
	<-h.release
	return provider.NetworkResult{Result: "confirmed"}
}
func (h hang) CheckSimSwap(context.Context, provider.SimSwapOp) provider.SimSwapResult {
	<-h.release
	return provider.SimSwapResult{State: "not_detected"}
}
func (h hang) Send(context.Context, provider.SendOp) provider.SendOutcome {
	<-h.release
	return provider.Accepted
}

func within(t *testing.T, started time.Time, limit time.Duration) {
	t.Helper()
	if took := time.Since(started); took < limit || took > limit+900*time.Millisecond {
		t.Errorf("took %v, want about %v", took, limit)
	}
}

// The real deadlines, measured in wall time against providers that never answer.
func TestTimeLimit_Network3s(t *testing.T) {
	e := env(t)
	e.Svc.Providers.Network = newHang(t)
	start := time.Now()
	r := e.Start(number, byNetwork, allowNet)
	within(t, start, 3*time.Second)
	check, _ := r.Body["network_check"].(map[string]any)
	if r.String("status") != "code_available" || check["reason"] != "timeout" {
		t.Errorf("%s", r.Raw)
	}
}

func TestTimeLimit_SimSwap2s(t *testing.T) {
	e := env(t)
	e.Svc.Providers.SimSwap = newHang(t)
	start := time.Now()
	r := e.Start(number, []string{"number_verification"}, allowNet)
	within(t, start, 2*time.Second)
	if r.String("status") != "manual_review" {
		t.Errorf("%s", r.Raw)
	}
}

func TestTimeLimit_WholeStart8s(t *testing.T) {
	e := env(t)
	e.Svc.Providers.Network = newHang(t)
	e.Svc.Timeouts.Network = time.Minute
	start := time.Now()
	r := e.Start(number, byNetwork, allowNet)
	within(t, start, 8*time.Second)
	if r.String("status") != "code_available" {
		t.Errorf("%s", r.Raw)
	}
}

func TestTimeLimit_Send5sIsAmbiguous(t *testing.T) {
	e := env(t)
	var second sender
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{newHang(t), &second}
	vid := e.Start(number, sms, nil).String("verification_id")
	start := time.Now()
	r := e.SendCode(vid, "sms")
	within(t, start, 5*time.Second)
	code, _ := r.Body["code"].(map[string]any)
	if code["delivery"] != "unknown" || second.calls.Load() != 0 {
		t.Errorf("%s, second provider called %d times", r.Raw, second.calls.Load())
	}
}

type sender struct {
	id      string // "": mock-second; two providers of one channel never share an id
	outcome provider.SendOutcome
	calls   atomic.Int32
}

func (s *sender) ID() string {
	if s.id != "" {
		return s.id
	}
	return "mock-second"
}
func (*sender) Environment() string { return "mock" }
func (s *sender) Send(context.Context, provider.SendOp) provider.SendOutcome {
	s.calls.Add(1)
	return s.outcome
}

func TestFailoverOnlyAfterADefiniteFailure(t *testing.T) {
	e := env(t)
	first, second := &sender{outcome: provider.NotSent}, &sender{id: "mock-sms", outcome: provider.Accepted}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{first, second}
	vid := e.Start("+447700900701", sms, nil).String("verification_id")
	if r := e.SendCode(vid, "sms"); r.Status != 200 || first.calls.Load() != 1 || second.calls.Load() != 1 {
		t.Errorf("%d %s", r.Status, r.Raw)
	}
	live := "SELECT operation_id::text FROM tg.code_sends WHERE superseded_at IS NULL AND state IN ('accepted','ambiguous')"
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.code_sends WHERE state='accepted'"); n != 1 {
		t.Errorf("%d accepted", n)
	}

	// a verification has two sends, so the next two cases use one of their own
	vid = e.Start("+447700900704", sms, nil).String("verification_id")
	first.outcome, second.outcome = provider.Accepted, provider.Accepted
	e.SendCode(vid, "sms")
	first.outcome = provider.Ambiguous
	second.calls.Store(0)
	e.Advance(time.Minute)
	if r := e.SendCode(vid, "sms"); r.Status != 200 || second.calls.Load() != 0 {
		t.Errorf("failover after an ambiguous send: %s", r.Raw)
	}

	// all definitely not sent: 503, and the earlier code is still the usable one
	vid = e.Start("+447700900705", sms, nil).String("verification_id")
	first.outcome = provider.Accepted
	e.SendCode(vid, "sms")
	first.outcome, second.outcome = provider.NotSent, provider.NotSent
	e.Advance(time.Minute)
	usable := live + " AND verification_id = '" + vid + "'"
	before := testenv.One[string](e, usable)
	if r := e.SendCode(vid, "sms"); r.Status != 503 {
		t.Errorf("%s", r.Raw)
	}
	if testenv.One[string](e, usable) != before ||
		testenv.One[int](e, "SELECT send_count::int FROM tg.verifications WHERE verification_id=$1", vid) != 1 {
		t.Error("a failed resend replaced or counted")
	}
}

type broken struct{ published evidence.KeySetDocument }

func (broken) Sign(evidence.Claims, []string) (evidence.Token, error) {
	return evidence.Token{}, errors.New("hsm down")
}
func (b broken) Published([]string) (evidence.KeySetDocument, error) { return b.published, nil }

func TestSignerOutageGives503AndNothingIsIssued(t *testing.T) {
	e := env(t)
	vid := e.Verified(number)
	published, err := e.Ring.Published(nil)
	if err != nil {
		t.Fatal(err)
	}
	e.Svc.Signer = broken{published}
	q := testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/evidence", Idem: "issue_key_0000001",
		Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}}
	if r := e.Do(q); r.Status != 503 || r.String("code") != "service_unavailable" {
		t.Errorf("%s", r.Raw)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.evidence_issues"); n != 0 {
		t.Error("something was recorded")
	}
	e.Svc.Signer = e.Ring
	if r := e.Do(q); r.Status != 201 { // a 5xx is not stored under the key
		t.Errorf("%s", r.Raw)
	}
}

func TestCollectByAndObservationsStale(t *testing.T) {
	e := env(t)
	txn := testenv.Txn()
	txn["expires_at"] = t0.Add(2 * time.Hour).Format(time.RFC3339)
	start := func(n string, transaction map[string]any) string {
		v := e.Start(n, []string{"number_verification"}, map[string]any{"transaction": transaction, "network_authorization": "mock-network-authorization"})
		return v.String("verification_id")
	}
	collectBy := func(vid, want string) {
		t.Helper()
		r := e.Result(vid)
		got, _ := r.Body["evidence"].(map[string]any)
		if got["collect_by"] != want {
			t.Errorf("collect_by, want %s: %s", want, r.Raw)
		}
	}
	issue := func(vid string, at time.Duration, status int, code string) {
		t.Helper()
		e.Set(t0.Add(at))
		if r := e.Issue(vid, testenv.Nonce); r.Status != status || r.String("code") != code {
			t.Errorf("at %v: %d %s", at, r.Status, r.Raw)
		}
	}
	vid := start("+447700900702", txn)
	collectBy(vid, "2026-12-27T10:05:00Z")
	issue(vid, 5*time.Minute-time.Second, 201, "")
	issue(vid, 5*time.Minute, 409, "evidence_not_available")
	issue(vid, 30*time.Minute-time.Second, 409, "evidence_not_available")
	issue(vid, 30*time.Minute, 409, "observations_stale")

	// collect_by never passes the transaction's expiry
	e.Set(t0)
	short := testenv.Txn()
	short["expires_at"] = t0.Add(time.Minute).Format(time.RFC3339)
	vid = start("+447700900703", short)
	collectBy(vid, "2026-12-27T10:01:00Z")
	issue(vid, time.Minute, 409, "transaction_expired")
}

func TestRevokedKey(t *testing.T) {
	e := env(t)
	vid := e.Verified(number)
	issued := e.Issue(vid, testenv.Nonce)
	doc, _ := e.Ring.Published(nil)
	id := doc.KeySets[0].ID
	e.Ring.SetStatus(id, "revoked")
	r := e.Verify(testenv.VerifyBody(issued.Body["evidence"]))
	reasons, _ := r.Body["reasons"].([]any)
	if r.Body["valid"] != false || len(reasons) == 0 || reasons[0] != "key_revoked" {
		t.Errorf("%s", r.Raw)
	}
	if r := e.Issue(vid, testenv.Nonce); r.Status != 503 {
		t.Errorf("a revoked key set signed: %s", r.Raw)
	}
	published := e.Do(testenv.Request{Method: "GET", Path: "/.well-known/telcoguard/jwks.json", Key: "-"})
	if sets, _ := published.Body["tg_key_sets"].([]any); len(sets) == 0 || sets[0].(map[string]any)["status"] != "revoked" {
		t.Errorf("%s", published.Raw)
	}
}

func TestEvidenceExpiresAfter120s(t *testing.T) {
	e := env(t)
	vid := e.Verified(number)
	issued := e.Issue(vid, testenv.Nonce)
	e.Advance(121 * time.Second)
	r := e.Verify(testenv.VerifyBody(issued.Body["evidence"]))
	if r.Body["valid"] != false || r.String("expiry_status") != "expired" {
		t.Errorf("%s", r.Raw)
	}
	res := e.Result(vid)
	if s, _ := res.Body["evidence"].(map[string]any); s["state"] != "expired" {
		t.Errorf("%s", res.Raw)
	}
}

// A send left behind by a crash is never repeated.
func TestSweeperSettlesAbandonedSends(t *testing.T) {
	e := env(t)
	e.Start(number, sms, nil)
	insert := func() {
		e.Exec(`INSERT INTO tg.code_sends (tenant_id, verification_id, channel, adapter_id, code_model, code_hmac, code_expires_at)
			SELECT tenant_id, verification_id, 'sms', 'mock-sms', 'telcoguard', '\x00', tg.clock() + interval '5 minutes' FROM tg.verifications`)
	}
	sweep := func(state string) {
		t.Helper()
		e.Advance(31 * time.Second)
		if err := e.Svc.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := testenv.One[int](e, "SELECT count(*) FROM tg.code_sends WHERE state=$1", state); n != 1 {
			t.Errorf("no %s send", state)
		}
	}
	insert()
	sweep("not_sent")
	insert()
	e.Exec("UPDATE tg.code_sends SET state='sending' WHERE state='pending'")
	sweep("ambiguous")
}

// A revocation read once stays with the running copy when the database no longer answers.
func TestSeenRevocationsSurviveADatabaseThatStops(t *testing.T) {
	e := env(t)
	status := func() string {
		t.Helper()
		doc, err := e.Svc.PublishedKeys(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return doc.KeySets[0].Status
	}
	if got := status(); got != "active" {
		t.Fatal(got)
	}
	// the key file still says active, as an older one put back would
	e.Exec("INSERT INTO tg.revoked_key_sets (key_set) SELECT $1", func() string {
		doc, _ := e.Ring.Published(nil)
		return doc.KeySets[0].ID
	}())
	if got := status(); got != "revoked" {
		t.Fatal(got)
	}
	e.Svc.DB.App.Close()
	if got := status(); got != "revoked" {
		t.Errorf("with the database gone: %s", got)
	}
}
