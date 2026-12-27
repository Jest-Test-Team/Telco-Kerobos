package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

var (
	sms   = []string{"sms_otp"}
	voice = []string{"voice_otp"}
	net   = []string{"number_verification", "sms_otp"}
)

func env(t *testing.T) *testenv.Env {
	t.Parallel()
	return testenv.New(t)
}

// phone numbers are from the Ofcom drama range, reserved for fiction
func phone(n int) string { return fmt.Sprintf("+447700900%03d", n) }

func want(t *testing.T, r testenv.Response, status int, fields ...string) {
	t.Helper()
	if r.Status != status {
		t.Errorf("status %d, want %d: %s", r.Status, status, r.Raw)
		return
	}
	for i := 0; i+1 < len(fields); i += 2 {
		if got := fmt.Sprint(r.Body[fields[i]]); got != fields[i+1] {
			t.Errorf("%s = %s, want %s: %s", fields[i], got, fields[i+1], r.Raw)
		}
	}
}

func wrong(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

func evidenceState(r testenv.Response) string {
	m, _ := r.Body["evidence"].(map[string]any)
	s, _ := m["state"].(string)
	return s
}

// the full journey: evidence is issued, verified once, and refused the second time
func evidenceRoundTrip(t *testing.T, e *testenv.Env, vid string) {
	t.Helper()
	issued := e.Issue(vid, testenv.Nonce)
	want(t, issued, 201)
	body := testenv.VerifyBody(issued.Body["evidence"])
	ok := e.Verify(body)
	want(t, ok, 200, "valid", "true", "reasons", "[]", "signature_status", "valid", "expiry_status", "current")
	want(t, e.Verify(body), 200, "valid", "false", "reasons", "[replayed]")
	if s := evidenceState(e.Result(vid)); s != "valid" {
		t.Errorf("evidence state %q", s)
	}
}

func TestCodeFlows(t *testing.T) {
	for _, c := range []struct{ channel, method, unavailable string }{
		{"sms", "sms_otp", "sms_unavailable"}, {"voice", "voice_otp", "voice_unavailable"},
	} {
		t.Run(c.channel+" success", func(t *testing.T) {
			e := env(t)
			v := e.Start(phone(1), []string{c.method}, nil)
			want(t, v, 201, "status", "code_available", "next_actions", "[send_"+c.channel+" restart]", "phone_masked", "+44 ••••••• 001")
			vid := v.String("verification_id")
			sent := e.SendCode(vid, c.channel)
			want(t, sent, 200, "status", "code_sent", "method", c.method, "next_actions", "[submit_code resend_code restart]")
			done := e.Submit(vid, e.Code(vid))
			want(t, done, 200, "status", "verified", "method", c.method)
			want(t, e.Get(vid), 200, "status", "verified")
			r := e.Result(vid)
			want(t, r, 200, "decision", "allow", "decision_source", "policy", "possession", "verified",
				"decision_reasons", "[network_number_mismatch_not_checked]")
			evidenceRoundTrip(t, e, vid)
		})
		t.Run(c.channel+" failure", func(t *testing.T) {
			e := env(t)
			vid := e.Start(phone(2), []string{c.method}, nil).String("verification_id")
			want(t, e.Submit(vid, "123456"), 409, "code", "invalid_state")
			e.SendCode(vid, c.channel)
			code := e.Code(vid)
			for left := 4; left >= 1; left-- {
				want(t, e.Submit(vid, wrong(code)), 422, "code", "code_incorrect", "attempts_remaining", fmt.Sprint(left))
			}
			want(t, e.Submit(vid, wrong(code)), 409, "code", "attempts_exhausted")
			want(t, e.Get(vid), 200, "status", "failed", "restart_available_at", "2026-12-27T11:00:00Z")
			want(t, e.Submit(vid, code), 429, "code", "rate_limited", "limit_scope", "code_checks", "retry_after_seconds", "3600")
			want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_not_available")
			// a new verification of the same number cannot send during the cooldown
			other := e.Start(phone(2), []string{c.method}, nil).String("verification_id")
			want(t, e.SendCode(other, c.channel), 429, "limit_scope", "code_checks")
		})
		t.Run(c.channel+" provider unavailable", func(t *testing.T) {
			e := env(t)
			v := e.Start(phone(3), []string{c.method}, map[string]any{"demo_scenario": c.unavailable})
			vid := v.String("verification_id")
			want(t, e.SendCode(vid, c.channel), 503, "code", "provider_unavailable")
			want(t, e.Get(vid), 200, "status", "code_available")
			want(t, e.SendCode(vid, c.channel), 503) // nothing was sent, so no resend wait
			if e.Code(vid) != "" {
				t.Error("a message was delivered")
			}
		})
	}
}

func TestSendRules(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(4), []string{"sms_otp", "voice_otp"}, nil).String("verification_id")
	want(t, e.SendCode(vid, "sms"), 200, "next_actions", "[submit_code resend_code send_voice restart]")
	first := e.Code(vid)
	want(t, e.SendCode(vid, "sms"), 429, "limit_scope", "number", "retry_after_seconds", "60")
	e.Advance(59 * time.Second)
	want(t, e.SendCode(vid, "voice"), 429, "retry_after_seconds", "1")
	e.Advance(time.Second)
	want(t, e.SendCode(vid, "voice"), 200, "method", "voice_otp", "next_actions", "[submit_code restart]")
	second := e.Code(vid)
	if first != second {
		want(t, e.Submit(vid, first), 422, "code", "code_incorrect") // the new code replaced the old one
	}
	e.Advance(time.Minute)
	want(t, e.SendCode(vid, "sms"), 409, "code", "send_limit_reached")
	want(t, e.SendCode(vid, "voice"), 409, "code", "send_limit_reached")
	want(t, e.Submit(vid, e.Code(vid)), 200, "status", "verified")
	want(t, e.SendCode(vid, "sms"), 409, "code", "invalid_state")
}

func TestAmbiguousSend(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(5), sms, map[string]any{"demo_scenario": "send_ambiguous"}).String("verification_id")
	r := e.SendCode(vid, "sms")
	want(t, r, 200, "status", "code_sent")
	if code, _ := r.Body["code"].(map[string]any); code["delivery"] != "unknown" {
		t.Errorf("delivery: %s", r.Raw)
	}
	if e.Code(vid) != "" {
		t.Error("an ambiguous send of the simulation delivers nothing")
	}
}

func TestCodeAndVerificationExpiry(t *testing.T) {
	e := env(t)
	vid := e.Start(phone(6), sms, nil).String("verification_id")
	e.SendCode(vid, "sms")
	code := e.Code(vid)
	e.Advance(5*time.Minute - time.Second)
	want(t, e.Submit(vid, wrong(code)), 422)
	e.Advance(time.Second)
	want(t, e.Submit(vid, code), 409, "code", "code_expired")
	want(t, e.Get(vid), 200, "status", "code_sent", "next_actions", "[resend_code restart]")
	e.Advance(10 * time.Minute) // 15 minutes after start
	want(t, e.Get(vid), 200, "status", "expired", "expired_reason", "verification_timeout", "next_actions", "[restart]")
	want(t, e.Submit(vid, code), 410, "code", "verification_expired")
	want(t, e.SendCode(vid, "sms"), 410, "code", "verification_expired")
	if s := testenv.One[string](e, "SELECT status FROM tg.verifications WHERE verification_id=$1", vid); s != "code_sent" {
		t.Errorf("a read wrote %q", s)
	}
	if err := e.Svc.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.verifications WHERE verification_id=$1 AND status='expired' AND phone_ciphertext IS NULL", vid); n != 1 {
		t.Error("the sweeper did not expire the flow and drop the number")
	}
	want(t, e.Submit(vid, code), 410)

	// each on a number of its own: the 60 s between codes is per number
	number := 7
	for scenario, wait := range map[string]time.Duration{"code_expires_quickly": 10 * time.Second, "verification_expires_quickly": 20 * time.Second} {
		vid := e.Start(phone(number), sms, map[string]any{"demo_scenario": scenario}).String("verification_id")
		number++
		e.SendCode(vid, "sms")
		e.Advance(wait)
		status, code := 409, "code_expired"
		if scenario == "verification_expires_quickly" {
			status, code = 410, "verification_expired"
		}
		want(t, e.Submit(vid, e.Code(vid)), status, "code", code)
	}
}

func TestNetworkFlows(t *testing.T) {
	authorised := map[string]any{"network_authorization": "mock-network-authorization"}
	t.Run("success", func(t *testing.T) {
		e := env(t)
		for i, extra := range []map[string]any{authorised, {"demo_scenario": "network_confirms"}} {
			v := e.Start(phone(10+i), net, extra)
			want(t, v, 201, "status", "verified", "method", "number_verification", "next_actions", "[]")
			vid := v.String("verification_id")
			want(t, e.Result(vid), 200, "decision", "allow", "decision_reasons", "[]")
			evidenceRoundTrip(t, e, vid)
		}
	})
	t.Run("failure", func(t *testing.T) {
		e := env(t)
		extra := map[string]any{"demo_scenario": "network_not_confirmed"}
		v := e.Start(phone(12), net, extra)
		want(t, v, 201, "status", "code_available", "method", "<nil>")
		vid := v.String("verification_id")
		e.SendCode(vid, "sms")
		// a detected mismatch leads at best to review
		want(t, e.Submit(vid, e.Code(vid)), 200, "status", "manual_review")
		want(t, e.Result(vid), 200, "decision", "manual_review", "decision_reasons", "[network_number_mismatch_detected]")
		want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_not_available")
		v = e.Start(phone(13), []string{"number_verification"}, extra)
		want(t, v, 201, "status", "failed", "method", "number_verification", "next_actions", "[restart]")
		if _, ok := v.Body["restart_available_at"]; ok {
			t.Error("no cooldown started")
		}
	})
	t.Run("unavailable", func(t *testing.T) {
		e := env(t)
		for i, c := range []struct{ scenario, check string }{
			{"network_unavailable", "map[reason:timeout result:unavailable]"},
			{"unsupported_connection", "map[reason:unsupported_connection result:not_checked]"},
		} {
			extra := map[string]any{"demo_scenario": c.scenario}
			v := e.Start(phone(14+i), net, extra)
			want(t, v, 201, "status", "code_available", "network_check", c.check)
			vid := v.String("verification_id")
			e.SendCode(vid, "sms")
			want(t, e.Submit(vid, e.Code(vid)), 200, "status", "verified") // the mismatch signal is not required
			evidenceRoundTrip(t, e, vid)
			want(t, e.Start(phone(16+i), []string{"number_verification"}, extra), 201, "status", "unavailable", "next_actions", "[restart]")
		}
		v := e.Start(phone(18), net, nil)
		want(t, v, 201, "status", "code_available", "network_check", "map[reason:no_network_authorization result:not_checked]")
	})
}

// A detection ends a verification at start, before anything can be sent, for every method.
func TestSimSwapAtStart(t *testing.T) {
	e := env(t)
	for i, c := range []struct {
		methods []string
		extra   map[string]any
		number  int
	}{
		{sms, map[string]any{"demo_scenario": "sim_swap_detected"}, 200},
		{voice, map[string]any{"demo_scenario": "denied"}, 201},
		{net, map[string]any{"demo_scenario": "sim_swap_detected"}, 202},
		{sms, nil, 203}, // the number itself says so
		{net, nil, 301}, // swapped, date unknown
	} {
		v := e.Start(phone(c.number), c.methods, c.extra)
		want(t, v, 201, "status", "denied", "next_actions", "[restart]", "method", "<nil>")
		vid := v.String("verification_id")
		want(t, e.Result(vid), 200, "decision", "deny", "possession", "pending")
		want(t, e.SendCode(vid, "sms"), 409, "code", "invalid_state")
		if e.Code(vid) != "" {
			t.Errorf("case %d: a message was sent", i)
		}
	}
	// remembered from the above, and this verification's own check gives no answer
	want(t, e.Start(phone(200), sms, map[string]any{"demo_scenario": "sim_swap_unavailable"}), 201, "status", "denied")
	// the tenant denies an unknown signal: nothing is offered
	e.Exec("UPDATE tg.policies SET unknown_outcome = 'deny'")
	want(t, e.Start(phone(21), sms, map[string]any{"demo_scenario": "sim_swap_unavailable"}), 201, "status", "denied")
}

// flaky answers "not swapped" until it is told that the number was swapped.
type flaky struct {
	provider.SimSwapChecker
	swapped atomic.Bool
	calls   atomic.Int32
}

func (f *flaky) CheckSimSwap(ctx context.Context, op provider.SimSwapOp) provider.SimSwapResult {
	f.calls.Add(1)
	r := f.SimSwapChecker.CheckSimSwap(ctx, op)
	if f.swapped.Load() {
		r.State, r.Reason = "detected", ""
	}
	return r
}

// The send re-checks only when the observation from start is older than 60 s.
func TestSimSwapFoundAtTheReCheck(t *testing.T) {
	e := env(t)
	f := &flaky{SimSwapChecker: e.Svc.Providers.SimSwap}
	e.Svc.Providers.SimSwap = f
	first := e.Start(phone(22), sms, nil).String("verification_id")
	second := e.Start(phone(23), sms, nil).String("verification_id")
	f.swapped.Store(true)
	e.Advance(60 * time.Second) // exactly 60 s is not yet older
	want(t, e.SendCode(first, "sms"), 200, "status", "code_sent")
	if n := f.calls.Load(); n != 2 {
		t.Errorf("%d checks, want only the two made at start", n)
	}
	e.Advance(time.Second)
	want(t, e.SendCode(second, "sms"), 200, "status", "denied")
	want(t, e.Result(second), 200, "decision", "deny")
	if f.calls.Load() != 3 || e.Code(second) != "" {
		t.Errorf("calls %d, code %q", f.calls.Load(), e.Code(second))
	}
}

// Every signal state either reaches evidence or a non-allow; a required check without a result never allows.
func TestSignalStates(t *testing.T) {
	e := env(t)
	for i, c := range []struct {
		scenario, state, reason, status, decision string
	}{
		{"", "not_detected", "<nil>", "verified", "allow"},
		{"sim_swap_detected", "detected", "<nil>", "denied", "deny"},
		{"denied", "detected", "<nil>", "denied", "deny"},
		{"sim_swap_unavailable", "unavailable", "timeout", "manual_review", "manual_review"},
		{"sim_swap_insufficient_history", "unavailable", "insufficient_history", "manual_review", "manual_review"},
		{"manual_review", "unavailable", "timeout", "manual_review", "manual_review"},
	} {
		extra := map[string]any{}
		if c.scenario != "" {
			extra["demo_scenario"] = c.scenario
		}
		// by network and by code; the check runs at start for both
		for j, confirm := range []bool{true, false} {
			e.Advance(21 * time.Minute) // earlier review cases expire and free the session's share of the queue
			number := phone(20 + i*2 + j)
			var vid string
			status := ""
			if confirm {
				body := map[string]any{"network_authorization": "mock-network-authorization"}
				for k, v := range extra {
					body[k] = v
				}
				v := e.Start(number, []string{"number_verification"}, body)
				vid, status = v.String("verification_id"), v.String("status")
			} else {
				v := e.Start(number, sms, extra)
				vid, status = v.String("verification_id"), v.String("status")
				if status == "code_available" {
					e.SendCode(vid, "sms")
					status = e.Submit(vid, e.Code(vid)).String("status")
				} else {
					want(t, e.SendCode(vid, "sms"), 409, "code", "invalid_state")
					if e.Code(vid) != "" {
						t.Errorf("%s: a code was sent although denied", c.scenario)
					}
				}
			}
			r := e.Result(vid)
			signal := r.Body["signals"].(map[string]any)["sim_swap"].(map[string]any)
			if status != c.status || r.String("decision") != c.decision || signal["state"] != c.state || fmt.Sprint(signal["reason"]) != c.reason {
				t.Errorf("%s confirm=%v: %s %s", c.scenario, confirm, status, r.Raw)
			}
			if c.decision == "allow" {
				evidenceRoundTrip(t, e, vid)
			} else {
				want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_not_available")
			}
		}
	}
}

// A required signal that was not checked: a tenant requires the network check, and it cannot run.
func TestRequiredNetworkCheckWithoutResult(t *testing.T) {
	e := env(t)
	e.Exec("UPDATE tg.policies SET required_signals = '{sim_swap,network_number_mismatch}'")
	vid := e.Start(phone(40), sms, nil).String("verification_id") // not_checked
	e.SendCode(vid, "sms")
	want(t, e.Submit(vid, e.Code(vid)), 200, "status", "manual_review")
	want(t, e.Issue(vid, testenv.Nonce), 409)
	e.Exec("UPDATE tg.policies SET unknown_outcome = 'deny'")
	vid = e.Start(phone(41), sms, nil).String("verification_id")
	e.SendCode(vid, "sms")
	// the SIM swap answer is clean, the required network result is missing and the tenant chose deny
	want(t, e.Get(vid), 200, "status", "denied")
	want(t, e.Result(vid), 200, "decision", "deny", "decision_reasons", "[network_number_mismatch_not_checked tenant_policy]")
}

func TestReviewExpires(t *testing.T) {
	e := env(t)
	for i, c := range []struct {
		scenario string
		wait     time.Duration
	}{{"manual_review", 20 * time.Minute}, {"review_expires_quickly", 20 * time.Second}, {"review_missing_signals", 20 * time.Minute}} {
		start := e.Now()
		v := e.Start(phone(50+i), net, map[string]any{"demo_scenario": c.scenario, "network_authorization": "mock-network-authorization"})
		vid := v.String("verification_id")
		if v.String("status") == "code_available" {
			e.SendCode(vid, "sms")
			e.Submit(vid, e.Code(vid))
		}
		want(t, e.Get(vid), 200, "status", "manual_review", "expires_at", start.Add(c.wait).Format(time.RFC3339))
		e.Set(start.Add(c.wait - time.Second))
		want(t, e.Get(vid), 200, "status", "manual_review")
		e.Set(start.Add(c.wait))
		want(t, e.Get(vid), 200, "status", "expired", "expired_reason", "review_timeout")
		for swept := range 2 {
			if swept == 1 {
				if err := e.Svc.Sweep(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			r := e.Result(vid)
			want(t, r, 200, "status", "expired", "decision", "deny", "decision_source", "review_timeout", "system_decision", "manual_review")
			if review, _ := r.Body["review"].(map[string]any); review["state"] != "expired" || !strings.Contains(string(r.Raw), "review_expired") {
				t.Errorf("review: %s", r.Raw)
			}
		}
		want(t, e.Issue(vid, testenv.Nonce), 409)
	}
}

func TestLaterPhasesFailClearly(t *testing.T) {
	e := env(t)
	for _, s := range []string{"review_queue_full", "check_outcome_unknown"} {
		r := e.Start(phone(60), sms, map[string]any{"demo_scenario": s})
		want(t, r, 400, "code", "invalid_request")
		if !strings.Contains(r.String("detail"), "not implemented") {
			t.Error(r.String("detail"))
		}
	}
	want(t, e.Start(phone(60), sms, map[string]any{"demo_scenario": "nonsense"}), 400)
	want(t, e.Start(phone(60), sms, map[string]any{"demo_scenario": "network_confirms"}), 400)
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.verifications"); n != 0 {
		t.Errorf("%d verifications were created", n)
	}
	for _, p := range []string{"/v1/operator/verifications", "/v1/operator/sessions/current"} {
		r := e.Do(testenv.Request{Method: "GET", Path: p, NoContract: true})
		if r.Status != 501 || !strings.Contains(r.String("detail"), "phase 3") {
			t.Errorf("%s: %d %s", p, r.Status, r.Raw)
		}
	}
	r := e.Do(testenv.Request{Method: "POST", Path: "/v1/provider-callbacks/mock-sms", Body: "{}", NoContract: true})
	want(t, r, 404)
}

func TestEvidenceRefusals(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(70))
	issued := e.Issue(vid, testenv.Nonce)
	want(t, issued, 201)
	token := issued.Body["evidence"].(map[string]any)
	other := testenv.Txn()
	other["id"] = "txn_2"
	for _, c := range []struct {
		field  string
		value  any
		reason string
	}{
		{"nonce", "another_nonce_of_22_chars", "nonce_mismatch"},
		{"transaction", other, "transaction_mismatch"},
		{"purpose", "login", "purpose_mismatch"},
		{"audience", "demo-shop", "audience_mismatch"},
		{"accepted_environments", nil, "environment_not_accepted"},
	} {
		body := testenv.VerifyBody(token)
		if c.value == nil {
			delete(body, c.field)
		} else {
			body[c.field] = c.value
		}
		want(t, e.Verify(body), 200, "valid", "false", "reasons", "["+c.reason+"]", "signature_status", "valid")
	}
	body := testenv.VerifyBody(token)
	body["audience"] = "someone-else"
	want(t, e.Verify(body), 403, "code", "forbidden")
	// another tenant
	r := e.Do(testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Key: e.Tenants[1].Keys[0].Key, Body: testenv.VerifyBody(token)})
	want(t, r, 200, "valid", "false", "reasons", "[tenant_mismatch]")

	// one signature removed, both over the API
	sigs := token["signatures"].([]any)
	for i := range 2 {
		cut := map[string]any{"payload": token["payload"], "signatures": []any{sigs[i]}}
		want(t, e.Verify(testenv.VerifyBody(cut)), 200, "valid", "false", "reasons", "[malformed]", "signature_status", "not_checked")
		twice := map[string]any{"payload": token["payload"], "signatures": []any{sigs[i], sigs[i]}}
		want(t, e.Verify(testenv.VerifyBody(twice)), 200, "reasons", "[signature_set_invalid]")
	}
	// none of the refusals consumed it
	want(t, e.Verify(testenv.VerifyBody(token)), 200, "valid", "true")

	// issuing checks
	bad := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/evidence", Body: map[string]any{"nonce": testenv.Nonce, "transaction": other}})
	want(t, bad, 422, "code", "transaction_mismatch")
	want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_not_available") // consumed: no more evidence
}

func TestSupersededAndThreeIssues(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(71))
	first := e.Issue(vid, testenv.Nonce)
	second := e.Issue(vid, testenv.Nonce)
	want(t, e.Verify(testenv.VerifyBody(first.Body["evidence"])), 200, "valid", "false", "reasons", "[superseded]")
	want(t, second, 201)
	want(t, e.Issue(vid, testenv.Nonce), 201)
	want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_not_available")
}

func TestLaterDetectionBlocksEvidence(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(72))
	issued := e.Issue(vid, testenv.Nonce)
	// the number swaps: the standalone check is told by the simulated operator through a scripted verification
	e.Advance(time.Second)
	want(t, e.Start(phone(72), sms, map[string]any{"demo_scenario": "sim_swap_detected"}), 201, "status", "denied")
	want(t, e.Verify(testenv.VerifyBody(issued.Body["evidence"])), 200, "valid", "false", "reasons", "[evidence_blocked]")
	want(t, e.Issue(vid, testenv.Nonce), 409, "code", "evidence_blocked")
	if s := evidenceState(e.Result(vid)); s != "blocked" {
		t.Errorf("state %q", s)
	}
}

func TestTwoCorrectSubmitsOneWinner(t *testing.T) {
	e := env(t)
	for round := range 8 {
		vid := e.Start(phone(80+round), sms, nil).String("verification_id")
		e.SendCode(vid, "sms")
		code := e.Code(vid)
		var statuses [2]int
		var wg sync.WaitGroup
		for i := range statuses {
			wg.Go(func() { statuses[i] = e.Submit(vid, code).Status })
		}
		wg.Wait()
		slices.Sort(statuses[:])
		if statuses != [2]int{200, 409} {
			t.Fatalf("round %d: %v", round, statuses)
		}
	}
}

func TestTwoConsumesOneWinner(t *testing.T) {
	e := env(t)
	for round := range 8 {
		issued := e.Issue(e.Verified(phone(90+round)), testenv.Nonce)
		body := testenv.VerifyBody(issued.Body["evidence"])
		var out [2]string
		var wg sync.WaitGroup
		for i := range out {
			wg.Go(func() { r := e.Verify(body); out[i] = fmt.Sprint(r.Body["valid"], r.Body["reasons"]) })
		}
		wg.Wait()
		slices.Sort(out[:])
		if out != [2]string{"false [replayed]", "true []"} {
			t.Fatalf("round %d: %v", round, out)
		}
	}
}

func TestConcurrentSendsAndStarts(t *testing.T) {
	e := env(t)
	var wg sync.WaitGroup
	for range 6 { // first sight of one number from several requests at once
		wg.Go(func() { want(t, e.Start(phone(99), sms, nil), 201) })
	}
	wg.Wait()
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.subscribers"); n != 1 {
		t.Errorf("%d subscribers", n)
	}
	vid := e.Start(phone(98), sms, nil).String("verification_id")
	var statuses [3]int
	for i := range statuses {
		wg.Go(func() { statuses[i] = e.SendCode(vid, "sms").Status })
	}
	wg.Wait()
	slices.Sort(statuses[:])
	if statuses != [3]int{200, 429, 429} {
		t.Error(statuses)
	}
}

func TestIdempotency(t *testing.T) {
	e := env(t)
	start := testenv.Request{Method: "POST", Path: "/v1/verifications", Idem: "start_key_0000001", Body: testenv.StartBody(phone(100), sms, nil)}
	a, b := e.Do(start), e.Do(start)
	if string(a.Raw) != string(b.Raw) || b.Status != 201 || b.Header.Get("Idempotent-Replayed") != "true" || a.Header.Get("Idempotent-Replayed") != "" {
		t.Errorf("replay: %s / %s", a.Raw, b.Raw)
	}
	start.Body = testenv.StartBody(phone(101), sms, nil)
	want(t, e.Do(start), 422, "code", "idempotency_mismatch")
	vid := a.String("verification_id")
	e.SendCode(vid, "sms")
	submit := testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp", Binding: testenv.Binding("browser"),
		Idem: "submit_key_000001", Body: map[string]any{"code": wrong(e.Code(vid)), "end_user_ip": testenv.IP}}
	want(t, e.Do(submit), 422, "attempts_remaining", "4")
	want(t, e.Do(submit), 422, "attempts_remaining", "4") // replayed, not counted
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.limit_events WHERE scope='number_wrong'"); n != 1 {
		t.Errorf("%d attempts counted", n)
	}
	start.Idem = "short"
	want(t, e.Do(start), 400)
	start.Idem, start.NoIdem = "", true
	want(t, e.Do(start), 400)
}

func TestAuthAndTenancy(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(110))
	full, limited, other := e.Tenants[0].Keys[0].Key, e.Tenants[0].Keys[1].Key, e.Tenants[1].Keys[0].Key
	result := testenv.Request{Method: "GET", Path: "/v1/verifications/" + vid + "/result"}
	for key, status := range map[string]int{"-": 401, "nonsense": 401, full[:len(full)-1] + "x": 401, full[:len(full)-1] + flip(full): 401, limited: 403, other: 404} {
		q := result
		q.Key = key
		want(t, e.Do(q), status)
	}
	get := testenv.Request{Method: "GET", Path: "/v1/verifications/" + vid, Binding: testenv.Binding("another browser")}
	want(t, e.Do(get), 404)
	get.Binding, get.Key = testenv.Binding("browser"), other
	want(t, e.Do(get), 404)
	// a key bound to other audiences gets nothing
	e.Exec("UPDATE tg.api_keys SET audiences = '{demo-shop}' WHERE scopes @> '{results:read}'")
	want(t, e.Do(result), 403)
	want(t, e.Issue(vid, testenv.Nonce), 403)
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.evidence_issues"); n != 0 {
		t.Error("something was signed")
	}
	e.Exec("UPDATE tg.api_keys SET revoked_at = tg.clock()")
	want(t, e.Do(result), 401)
}

func flip(key string) string {
	if key[len(key)-1] == '0' {
		return "1"
	}
	return "0"
}

func TestBadInput(t *testing.T) {
	e := env(t)
	for _, c := range []struct {
		body   any
		status int
		code   string
	}{
		{`{`, 400, "invalid_request"}, {`[]`, 400, "invalid_request"}, {`null`, 400, "invalid_request"},
		{testenv.StartBody(phone(120), sms, map[string]any{"extra": 1}), 400, "invalid_request"},
		{testenv.StartBody(phone(120), sms, map[string]any{"end_user_ip": "x"}), 400, "invalid_request"},
		{testenv.StartBody(phone(120), []string{"carrier_pigeon"}, nil), 400, "invalid_request"},
		{testenv.StartBody("not a number", sms, nil), 422, "invalid_number"},
		{testenv.StartBody("+44770090012", sms, nil), 422, "invalid_number"},
		{testenv.StartBody("+12025550143", sms, nil), 422, "unsupported_number"},
		{testenv.StartBody(phone(120), sms, map[string]any{"audience": "unknown-party"}), 422, "unknown_audience"},
		{strings.Repeat(" ", 70000), 400, "invalid_request"},
	} {
		r := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: c.body})
		want(t, r, c.status, "code", c.code)
	}
	v := e.Start("07700 900121", sms, map[string]any{"country": "GB"})
	want(t, v, 201, "phone_masked", "+44 ••••••• 121")
}

func TestDatabaseUnavailable(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(130))
	issued := e.Issue(vid, testenv.Nonce)
	body, _ := json.Marshal(testenv.VerifyBody(issued.Body["evidence"]))
	e.Svc.DB.App.Close()
	want(t, e.Start(phone(131), sms, nil), 503, "code", "service_unavailable")
	want(t, e.Result(vid), 503)
	r := e.Do(testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Body: body})
	want(t, r, 503, "code", "service_unavailable")
}

// Codes, full numbers and keys appear in no log line, and the number is stored nowhere in clear.
func TestNoSecretsInLogsOrTables(t *testing.T) {
	e := env(t)
	var secrets []string
	number := phone(140)
	v := e.Start(number, []string{"sms_otp", "voice_otp"}, nil)
	vid := v.String("verification_id")
	e.SendCode(vid, "sms")
	code := e.Code(vid)
	e.Submit(vid, wrong(code))
	e.Submit(vid, code)
	issued := e.Issue(vid, testenv.Nonce)
	e.Verify(testenv.VerifyBody(issued.Body["evidence"]))
	e.Do(testenv.Request{Method: "POST", Path: "/v1/sim-swap/check", Body: map[string]any{"phone_number": number, "purpose": "login"}})
	e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + vid + "?phone=" + number, NoContract: true})
	e.Do(testenv.Request{Method: "GET", Path: "/nowhere/" + number + "/" + code, NoContract: true})
	e.Start("bad "+number, sms, nil)
	for _, tenant := range e.Tenants {
		for _, k := range tenant.Keys {
			secrets = append(secrets, k.Key, k.Key[len("tg_000000000000_"):])
		}
	}
	token, _ := json.Marshal(issued.Body["evidence"])
	payload := issued.Body["evidence"].(map[string]any)["payload"].(string)
	secrets = append(secrets, number, number[1:], "7700900140", string(token), payload, testenv.Binding("browser"), testenv.Nonce)
	logs := e.Logs.String()
	if !strings.Contains(logs, `"route":"POST /v1/verifications"`) {
		t.Fatal("no request log")
	}
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			t.Errorf("log contains %.20s…", s)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if strings.Contains(line, `"`+code+`"`) || strings.Contains(line, vid) {
			t.Errorf("log line: %s", line)
		}
	}
	tables := testenv.One[[]string](e, `SELECT array_agg(format('%I.%I', schemaname, tablename)) FROM pg_tables WHERE schemaname IN ('tg','mock')`)
	for _, table := range tables {
		for _, s := range []string{"7700900140", e.Tenants[0].Keys[0].Key[16:]} {
			if n := testenv.One[int](e, "SELECT count(*) FROM "+table+" x WHERE x::text LIKE '%' || $1 || '%'", s); n != 0 {
				t.Errorf("%s holds %.12s in clear", table, s)
			}
		}
	}
}
