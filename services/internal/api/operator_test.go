package api_test

// Operator review. A test name that carries T11 to T17 covers that row of the table in services/README.md.

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testidp"
)

const caseRoute = "/v1/operator/verifications/"

// other makes one request look like it comes from another user, session and address.
func other(n int) map[string]any {
	name := fmt.Sprint("user-", n)
	return map[string]any{"initiator_ref": name, "session_binding": testenv.Binding(name),
		"end_user_ip": fmt.Sprintf("203.0.113.%d", 20+n)}
}

func decisions(e *testenv.Env) int {
	e.T.Helper()
	return testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action IN ('review.approved','review.rejected')")
}

func TestOperatorSignIn(t *testing.T) {
	e := env(t)
	mfa := testidp.Grant{Subject: "a-reviewer-1", ACR: testidp.MFA}

	authorization, state := e.Begin(false)
	u, err := url.Parse(authorization)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"state", "nonce", "code_challenge", "redirect_uri"} {
		if u.Query().Get(name) == "" {
			t.Errorf("no %s in %s", name, authorization)
		}
	}
	code := e.Callback(authorization, mfa)
	r := e.Complete(state, code)
	want(t, r, 201)
	token := r.String("session_token")
	want(t, e.Complete(state, code), 401, "code", "unauthorized") // the state works once
	want(t, e.Complete("never-issued", code), 401, "code", "unauthorized")

	// only hashes are stored
	stored := testenv.One[string](e, `SELECT coalesce((SELECT string_agg(s::text, ' ') FROM tg.operator_sessions s), '')`)
	for _, secret := range []string{token, hex.EncodeToString([]byte(token))} {
		if strings.Contains(stored, secret) || strings.Contains(e.Logs.String(), secret) {
			t.Error("the session token is stored or logged")
		}
	}

	// an altered nonce or PKCE challenge, and a code of another sign-in
	for _, name := range []string{"nonce", "code_challenge"} {
		authorization, state := e.Begin(false)
		u, _ := url.Parse(authorization)
		q := u.Query()
		q.Set(name, testenv.Binding("forged"))
		u.RawQuery = q.Encode()
		want(t, e.Complete(state, e.Callback(u.String(), mfa)), 401, "code", "unauthorized")
	}
	first, _ := e.Begin(false)
	_, second := e.Begin(false)
	want(t, e.Complete(second, e.Callback(first, mfa)), 401, "code", "unauthorized")

	// the redirect address is compared exactly
	registered := e.Cfg.OperatorSignIn.RedirectURIs[0]
	for _, redirect := range []string{registered + "/", registered + "?next=x", "http://127.0.0.1:3000/", "https://example.test/api/operator/callback"} {
		want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/operator/sessions/authorize", Key: "-", NoIdem: true,
			Body: map[string]any{"redirect_uri": redirect, "fresh_login": false}}), 400)
	}

	// a state lasts a short time
	authorization, state = e.Begin(false)
	code = e.Callback(authorization, mfa)
	e.Advance(11 * time.Minute)
	want(t, e.Complete(state, code), 401, "code", "unauthorized")

	// no account, a disabled one, and a fresh sign-in answered with an old one
	for _, subject := range []string{"a-disabled", "stranger"} {
		authorization, state := e.Begin(false)
		e.IdP.Accounts = append(e.IdP.Accounts, testidp.Account{Subject: subject})
		want(t, e.Complete(state, e.Callback(authorization, testidp.Grant{Subject: subject, ACR: testidp.MFA})), 403, "code", "forbidden")
	}
	authorization, state = e.Begin(true)
	old := testidp.Grant{Subject: "a-reviewer-1", ACR: testidp.MFA, AuthTime: e.Now().Add(-2 * time.Minute)}
	want(t, e.Complete(state, e.Callback(authorization, old)), 401, "code", "reauth_required")

	// a tenant key is not a session and a session is not a tenant key
	want(t, e.Do(testenv.Request{Method: "GET", Path: "/v1/operator/verifications"}), 401, "code", "unauthorized")
	session := e.SignIn("a-reviewer-1")
	want(t, e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + e.Verified(phone(1)) + "/result", Key: session.Token}), 401)
}

func TestOperatorSessionTimes(t *testing.T) {
	e := env(t)
	o := e.SignIn("a-reviewer-1")
	const current = "/v1/operator/sessions/current"
	e.Advance(10 * time.Minute)
	want(t, e.Do(testenv.Request{Method: "GET", Path: current, Key: o.Token,
		Headers: map[string]string{"TG-Background-Refresh": "true"}}), 200) // does not count as activity
	e.Advance(5 * time.Minute)
	want(t, o.Get(current), 401, "code", "unauthorized")

	o = e.SignIn("a-reviewer-1")
	began := e.Now()
	for e.Now().Sub(began) < 24*time.Hour {
		e.Advance(14 * time.Minute)
		if r := o.Get(current); r.Status != 200 {
			want(t, r, 401, "code", "unauthorized")
			break
		}
	}
	if lived := e.Now().Sub(began); lived < time.Hour || lived >= 24*time.Hour {
		t.Errorf("an active session lived %s", lived)
	}

	o = e.SignIn("a-reviewer-1")
	signOut := func() testenv.Response {
		return e.Do(testenv.Request{Method: "DELETE", Path: current, Key: o.Token, Headers: map[string]string{"TG-CSRF-Token": o.CSRF}})
	}
	want(t, signOut(), 204)
	want(t, signOut(), 401, "code", "unauthorized")
	want(t, o.Get(current), 401)
}

func TestT11_DecisionsNeedAFreshMultiFactorSession(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)

	authorization, state := e.Begin(false)
	r := e.Complete(state, e.Callback(authorization, testidp.Grant{Subject: "a-reviewer-1", ACR: testidp.Password}))
	want(t, r, 403, "code", "forbidden")
	if r.String("session_token") != "" {
		t.Error("a password-only sign-in opened a session")
	}

	stale := e.SignIn("a-reviewer-1")
	e.Advance(5 * time.Minute)
	want(t, stale.Case(vid), 200) // reading is still allowed
	want(t, stale.Decide(vid, "approve", 1, nil), 401, "code", "reauth_required")

	gone := e.SignIn("a-reviewer-1")
	want(t, e.Do(testenv.Request{Method: "DELETE", Path: "/v1/operator/sessions/current", Key: gone.Token,
		Headers: map[string]string{"TG-CSRF-Token": gone.CSRF}}), 204)
	want(t, gone.Decide(vid, "approve", 1, nil), 401, "code", "unauthorized")

	disabled := e.SignIn("a-reviewer-2")
	e.Exec("UPDATE tg.operators SET disabled_at = tg.clock() WHERE idp_subject = 'a-reviewer-2'")
	want(t, disabled.Decide(vid, "approve", 1, nil), 401, "code", "unauthorized")

	if n := decisions(e); n != 0 {
		t.Fatalf("%d decisions", n)
	}
	want(t, e.SignIn("a-reviewer-1").Decide(vid, "approve", 1, nil), 200, "status", "approved")
	if n := decisions(e); n != 1 {
		t.Errorf("%d decisions", n)
	}
}

func TestOperatorDisabledOrLowered(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	one, two, lowered := e.SignIn("a-reviewer-1"), e.SignIn("a-reviewer-1"), e.SignIn("a-reviewer-2")

	e.Exec("UPDATE tg.operators SET disabled_at = tg.clock() WHERE idp_subject = 'a-reviewer-1'")
	for _, o := range []*testenv.Operator{one, two} {
		for _, r := range []testenv.Response{o.Get("/v1/operator/sessions/current"), o.List(""), o.Case(vid),
			o.Decide(vid, "reject", 1, nil), o.Block(vid, "", "Customer reported fraud")} {
			want(t, r, 401, "code", "unauthorized")
		}
	}
	// enabling again does not bring the old sessions back
	e.Exec("UPDATE tg.operators SET disabled_at = NULL WHERE idp_subject = 'a-reviewer-1'")
	want(t, one.List(""), 401)

	e.Exec("UPDATE tg.operators SET role = 'viewer' WHERE idp_subject = 'a-reviewer-2'")
	r := lowered.Get("/v1/operator/sessions/current")
	want(t, r, 200)
	if strings.Contains(string(r.Raw), "review_verifications") {
		t.Errorf("still a reviewer: %s", r.Raw)
	}
	want(t, lowered.Decide(vid, "reject", 1, nil), 403, "code", "forbidden")
	want(t, lowered.Block(vid, "", "Customer reported fraud"), 403, "code", "forbidden")
	if n := decisions(e); n != 0 {
		t.Errorf("%d decisions", n)
	}
}

func TestT12_ChangesNeedTheSessionsOwnCSRFToken(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	o, another := e.SignIn("a-reviewer-1"), e.SignIn("a-reviewer-1")
	send := func(path, csrf string) testenv.Response {
		return e.Do(testenv.Request{Method: "POST", Path: path, Key: o.Token, Body: testenv.DecisionBody("approve", 1, nil),
			Headers: map[string]string{"TG-CSRF-Token": csrf, "Origin": "https://attacker.example.test"}})
	}
	for _, csrf := range []string{"", another.CSRF, "x" + o.CSRF[1:], o.Token} {
		want(t, send(caseRoute+vid+"/decision", csrf), 403, "code", "csrf_failed")
		want(t, e.Do(testenv.Request{Method: "DELETE", Path: "/v1/operator/sessions/current", Key: o.Token,
			Headers: map[string]string{"TG-CSRF-Token": csrf}}), 403, "code", "csrf_failed")
	}
	// a page of another origin cannot send the header: the service grants no cross-origin request
	r := e.Do(testenv.Request{Method: "OPTIONS", Path: caseRoute + vid + "/decision", Key: "-", NoContract: true,
		Headers: map[string]string{"Origin": "https://attacker.example.test", "Access-Control-Request-Method": "POST",
			"Access-Control-Request-Headers": "tg-csrf-token,authorization"}})
	if r.Status < 400 || r.Header.Get("Access-Control-Allow-Origin") != "" || r.Header.Get("Access-Control-Allow-Headers") != "" {
		t.Errorf("preflight: %d %v", r.Status, r.Header)
	}
	want(t, o.Case(vid), 200, "status", "manual_review")
	if n := decisions(e); n != 0 {
		t.Fatalf("%d decisions", n)
	}
	want(t, o.Decide(vid, "approve", 1, nil), 200, "status", "approved")
	if n := decisions(e); n != 1 {
		t.Errorf("%d decisions", n)
	}
}

func TestT13_TenantAndRole(t *testing.T) {
	e := env(t)
	mine := e.Queue("", phone(1), nil)
	theirs := e.Queue(e.Tenants[1].Keys[0].Key, phone(2), nil)
	reviewer, viewer, foreign := e.SignIn("a-reviewer-1"), e.SignIn("a-viewer"), e.SignIn("b-reviewer-1")

	// another tenant's case answers like one that does not exist
	absent := "vrf_" + strings.Repeat("0", 32)
	for _, ask := range []func(string) testenv.Response{
		foreign.Case,
		func(id string) testenv.Response { return foreign.Decide(id, "approve", 1, nil) },
		func(id string) testenv.Response { return foreign.Block(id, "", "Customer reported fraud") },
	} {
		a, b := ask(mine), ask(absent)
		want(t, a, 404, "code", "not_found")
		want(t, b, 404, "code", "not_found")
		for _, field := range []string{"code", "title", "detail"} {
			if a.Body[field] != b.Body[field] {
				t.Errorf("%s differs: %s / %s", field, a.Raw, b.Raw)
			}
		}
	}
	list := foreign.List("")
	want(t, list, 200, "pending_review_count", "1")
	if strings.Contains(string(list.Raw), mine) || !strings.Contains(string(list.Raw), theirs) {
		t.Errorf("list of tenant B: %s", list.Raw)
	}
	want(t, viewer.Case(mine), 200)
	want(t, viewer.Decide(mine, "reject", 1, nil), 403, "code", "forbidden")
	if n := decisions(e); n != 0 {
		t.Fatalf("%d decisions", n)
	}
	want(t, reviewer.Decide(mine, "reject", 1, nil), 200, "status", "denied")
}

// v1 has one reviewer per case: the second reviewer of this row is not built.
func TestT14_NoSelfApprovalAndAReason(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), map[string]any{"initiator_ref": "staff_reviewer_a"})
	own := e.SignIn("a-reviewer-1")
	r := own.Case(vid)
	want(t, r, 200)
	review, _ := r.Body["review"].(map[string]any)
	if review["unavailable_reason"] != "own_case" || fmt.Sprint(review["allowed_actions"]) != "[]" {
		t.Errorf("review: %s", r.Raw)
	}
	for _, decision := range []string{"approve", "reject"} {
		want(t, own.Decide(vid, decision, 1, nil), 403, "code", "self_review_forbidden")
	}
	// a change of role does not separate the person from their case
	e.Exec("UPDATE tg.operators SET role = 'viewer' WHERE idp_subject = 'a-reviewer-1'")
	want(t, own.Decide(vid, "approve", 1, nil), 403)
	e.Exec("UPDATE tg.operators SET role = 'reviewer' WHERE idp_subject = 'a-reviewer-1'")
	want(t, own.Decide(vid, "approve", 1, nil), 403, "code", "self_review_forbidden")

	second := e.SignIn("a-reviewer-2")
	for _, decision := range []string{"approve", "reject"} {
		want(t, second.Decide(vid, decision, 1, map[string]any{"reason": nil}), 422, "code", "reason_required")
		want(t, second.Decide(vid, decision, 1, map[string]any{"reason": "  "}), 422, "code", "reason_required")
		want(t, second.Decide(vid, decision, 1, map[string]any{"reason": "no"}), 422, "code", "reason_invalid")
	}
	if n := decisions(e); n != 0 {
		t.Fatalf("%d decisions", n)
	}
	want(t, second.Decide(vid, "approve", 1, nil), 200, "status", "approved")
}

func TestT15_OneWinnerAndReplay(t *testing.T) {
	e := env(t)
	for round := range 6 {
		vid := e.Queue("", phone(10+round), other(round))
		one, two := e.SignIn("a-reviewer-1"), e.SignIn("a-reviewer-2")
		var out [2]testenv.Response
		var wg sync.WaitGroup
		wg.Go(func() { out[0] = one.Decide(vid, "approve", 1, nil) })
		wg.Go(func() { out[1] = two.Decide(vid, "reject", 1, nil) })
		wg.Wait()
		won, lost := out[0], out[1]
		if won.Status != 200 {
			won, lost = lost, won
		}
		want(t, won, 200)
		want(t, lost, 409, "code", "review_already_decided")
		if lost.Body["winning_decision"] == nil {
			t.Errorf("the loser is not told the outcome: %s", lost.Raw)
		}
		n := testenv.One[int](e, `SELECT (SELECT count(*) FROM tg.audit_events WHERE target_id=$1 AND action IN ('review.approved','review.rejected'))
			* 10 + (SELECT count(*) FROM tg.outbox WHERE ref_id = $1 || ':2')`, vid)
		if n != 11 {
			t.Errorf("audit and outbox: %d", n)
		}
	}

	// the same key after a restart gets the stored answer and does nothing
	vid := e.Queue("", phone(30), other(30))
	o := e.SignIn("a-reviewer-1")
	body := testenv.DecisionBody("approve", 1, nil)
	a := o.Post(caseRoute+vid+"/decision", "decide_key_0000001", body)
	want(t, a, 200)
	e.Restart()
	o = o.On(e)
	b := o.Post(caseRoute+vid+"/decision", "decide_key_0000001", body)
	if b.Status != 200 || string(a.Raw) != string(b.Raw) || b.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("replay: %d %s", b.Status, b.Raw)
	}
	// another operator with the same key and body gets no stored answer
	want(t, e.SignIn("a-reviewer-2").Post(caseRoute+vid+"/decision", "decide_key_0000001", body), 422, "code", "idempotency_mismatch")
	want(t, o.Post(caseRoute+vid+"/decision", "decide_key_0000001", testenv.DecisionBody("reject", 1, nil)), 422, "code", "idempotency_mismatch")
	// and a stored answer is not given to one who may no longer decide
	e.Exec("UPDATE tg.operators SET role = 'viewer' WHERE idp_subject = 'a-reviewer-1'")
	want(t, o.Post(caseRoute+vid+"/decision", "decide_key_0000001", body), 403, "code", "forbidden")
}

func TestT16_NoDecisionWithoutItsAuditEvent(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	o := e.SignIn("a-reviewer-1")
	e.Exec(`CREATE FUNCTION tg.refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit is away'; END $$`)
	e.Exec("CREATE TRIGGER refuse BEFORE INSERT ON tg.audit_events FOR EACH ROW EXECUTE FUNCTION tg.refuse()")
	if r := o.Decide(vid, "approve", 1, nil); r.Status < 500 {
		t.Errorf("%d %s", r.Status, r.Raw)
	}
	if s := testenv.One[string](e, "SELECT state FROM tg.review_cases WHERE verification_id=$1", vid); s != "pending" {
		t.Errorf("case is %s", s)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.outbox WHERE ref_id = $1 || ':2'", vid); n != 0 {
		t.Error("an effect of the decision remains")
	}
	e.Exec("DROP TRIGGER refuse ON tg.audit_events")
	want(t, o.Decide(vid, "approve", 1, nil), 200)
}

func TestT17_ApprovalCannotLiftWhatIsUnproven(t *testing.T) {
	e := env(t)
	o := e.SignIn("a-reviewer-1")
	refused := func(vid string, status int, code string) {
		t.Helper()
		want(t, o.Decide(vid, "approve", 1, nil), status, "code", code)
		if n := testenv.One[int](e, `SELECT (SELECT count(*) FROM tg.audit_events WHERE target_id=$1 AND action='review.approved')
			+ (SELECT count(*) FROM tg.evidence_issues WHERE verification_id=$1)`, vid); n != 0 {
			t.Errorf("%s: an approval or evidence exists", code)
		}
		want(t, e.Issue(vid, testenv.Nonce), 409)
	}

	// a number that was never proven has no case, and the database accepts none for it
	unproven := e.Start(phone(1), sms, nil).String("verification_id")
	e.SendCode(unproven, "sms")
	refused(unproven, 409, "possession_not_proven")
	if _, err := e.Admin.Exec(t.Context(), `INSERT INTO tg.review_cases (tenant_id, verification_id, possession,
		sim_swap_state, requested_at, expires_at) SELECT tenant_id, verification_id, 'verified', sim_swap_state,
		tg.clock(), tg.clock() + interval '1 minute' FROM tg.verifications WHERE verification_id=$1`, unproven); err == nil {
		t.Error("a review case exists for an unproven number")
	}

	// a SIM swap found after the case was queued
	swapped := e.Queue("", phone(2), other(2))
	e.Advance(time.Second)
	later := other(9)
	later["demo_scenario"] = "sim_swap_detected"
	want(t, e.Start(phone(2), sms, later), 201, "status", "denied")
	refused(swapped, 409, "review_not_pending")

	stale := e.Queue("", phone(3), other(3))
	want(t, o.Decide(stale, "approve", 2, nil), 409, "code", "review_version_conflict")
	want(t, o.Decide(stale, "approve", 1, map[string]any{"acknowledged_gaps": []string{}}), 422, "code", "acknowledgement_required")
	want(t, o.Decide(stale, "approve", 1, map[string]any{"acknowledged_gaps": nil}), 422, "code", "acknowledgement_required")
	e.Advance(20 * time.Minute)
	o = e.SignIn("a-reviewer-1")
	refused(stale, 409, "review_not_pending")

	// an unknown signal stays unknown after the decision, whichever it is
	for i, decision := range []string{"approve", "reject"} {
		vid := e.Queue("", phone(10+i), other(10+i))
		r := o.Decide(vid, decision, 1, nil)
		want(t, r, 200, "possession", "verified", "unresolved_signal_count", "2")
		result := e.Result(vid)
		want(t, result, 200)
		if !strings.Contains(string(result.Raw), `"unavailable"`) && !strings.Contains(string(result.Raw), `"not_checked"`) {
			t.Errorf("the unknown signal is gone: %s", result.Raw)
		}
	}
}

func TestBlockEvidence(t *testing.T) {
	e := env(t)
	o := e.SignIn("a-reviewer-1")
	vid := e.Queue("", phone(1), nil)
	want(t, o.Block(vid, "", "Customer reported fraud"), 409, "code", "invalid_state")
	want(t, o.Decide(vid, "approve", 1, nil), 200)
	issued := e.Issue(vid, testenv.Nonce)
	want(t, issued, 201)

	first := o.Block(vid, "block_key_00000001", "Customer reported fraud")
	want(t, first, 200, "already_consumed", "false")
	e.Advance(time.Second)
	again := o.Block(vid, "block_key_00000001", "Customer reported fraud")
	if string(first.Raw) != string(again.Raw) || again.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("replay: %s", again.Raw)
	}
	want(t, o.Block(vid, "", "Reported a second time"), 200, "blocked_at", first.String("blocked_at"))
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { want(t, o.Block(vid, "", "Reported at once"), 200, "blocked_at", first.String("blocked_at")) })
	}
	wg.Wait()
	if n := testenv.One[int](e, `SELECT (SELECT count(*) FROM tg.audit_events WHERE target_id=$1 AND action='evidence.blocked') * 100
		+ (SELECT count(*) FROM tg.review_reasons WHERE verification_id=$1) * 10
		+ (SELECT count(*) FROM tg.outbox WHERE ref_id = $1 || ':blocked')`, vid); n != 121 {
		t.Errorf("audit, reasons, outbox: %d", n)
	}
	r := o.Case(vid)
	if strings.Count(string(r.Raw), "evidence_blocked") != 1 {
		t.Errorf("history: %s", r.Raw)
	}
	want(t, e.Issue(vid, "another_nonce_00000000"), 409)
	v := e.Verify(testenv.VerifyBody(issued.Body["evidence"]))
	if v.Body["valid"] != false {
		t.Errorf("blocked evidence verified: %s", v.Raw)
	}
}

func TestBlockAgainstConsume(t *testing.T) {
	e := env(t)
	o := e.SignIn("a-reviewer-1")
	for round := range 8 {
		vid := e.Queue("", phone(40+round), other(round))
		want(t, o.Decide(vid, "approve", 1, nil), 200)
		issued := e.Issue(vid, testenv.Nonce)
		want(t, issued, 201)
		body := testenv.VerifyBody(issued.Body["evidence"])
		var verified, blocked testenv.Response
		var wg sync.WaitGroup
		wg.Go(func() { verified = e.Verify(body) })
		wg.Go(func() { blocked = o.Block(vid, "", "Customer reported fraud") })
		wg.Wait()
		want(t, blocked, 200)
		// either the consumer came first and the block says so, or the evidence did not verify
		if verified.Body["valid"] != blocked.Body["already_consumed"] {
			t.Errorf("round %d: verify %s, block %s", round, verified.Raw, blocked.Raw)
		}
		if v := e.Verify(body); v.Body["valid"] != false {
			t.Errorf("round %d: verifies after the block", round)
		}
	}
}

func TestQueueCapAndSharesUnderLoad(t *testing.T) {
	e := env(t)
	e.Exec("UPDATE tg.tenants SET max_pending_reviews = 6")
	// every request reaches the queue at the same moment; six share one initiator
	const n = 14
	submit := make([]testenv.Request, n)
	ids := make([]string, n)
	for i := range n {
		extra := other(i)
		if i < 6 {
			extra["initiator_ref"] = "one-busy-user"
		}
		extra["demo_scenario"] = "manual_review"
		body := testenv.StartBody(phone(60+i), []string{"sms_otp"}, extra)
		v := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body})
		ids[i] = v.String("verification_id")
		binding := body["session_binding"].(string)
		want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + ids[i] + "/code", Binding: binding,
			Body: map[string]any{"channel": "sms"}}), 200)
		submit[i] = testenv.Request{Method: "POST", Path: "/v1/verifications/" + ids[i] + "/otp", Binding: binding,
			Body: map[string]any{"code": e.Code(ids[i]), "end_user_ip": body["end_user_ip"]}}
	}
	var wg sync.WaitGroup
	for _, q := range submit {
		wg.Go(func() { want(t, e.Do(q), 200) })
	}
	wg.Wait()
	got := testenv.One[string](e, `SELECT count(*) || ' ' || (count(*) FILTER (WHERE v.initiator_ref='one-busy-user') <= 4)
		FROM tg.review_cases c JOIN tg.verifications v USING (tenant_id, verification_id) WHERE c.state='pending'`)
	if got != "6 true" {
		t.Errorf("waiting and share: %s", got)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.verifications WHERE status='unavailable' AND 'review_queue_full' = ANY(decision_reasons)"); n != 8 {
		t.Errorf("%d turned away", n)
	}
	o := e.SignIn("a-reviewer-1")
	want(t, o.List(""), 200, "pending_review_count", "6", "pending_review_limit", "6")
}

func TestOperatorList(t *testing.T) {
	e := env(t)
	var queued []string
	for i := range 3 {
		queued = append(queued, e.Queue("", phone(80+i), other(i)))
		e.Advance(time.Minute)
	}
	verified := e.Verified(phone(90))
	o := e.SignIn("a-reviewer-1")

	ids := func(r testenv.Response) (out []string) {
		t.Helper()
		want(t, r, 200)
		items, _ := r.Body["items"].([]any)
		for _, item := range items {
			out = append(out, item.(map[string]any)["verification_id"].(string))
		}
		return out
	}
	is := func(got []string, expect ...string) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(expect) {
			t.Errorf("got %v, want %v", got, expect)
		}
	}
	is(ids(o.List("")), verified, queued[2], queued[1], queued[0])
	is(ids(o.List("sort=longest_waiting")), queued[0], queued[1], queued[2], verified)
	is(ids(o.List("review_state=pending")), queued[2], queued[1], queued[0])
	is(ids(o.List("status=verified")), verified)
	is(ids(o.List("status=denied")))

	first := o.List("limit=3")
	is(ids(first), verified, queued[2], queued[1])
	second := o.List("limit=3&cursor=" + first.String("next_cursor"))
	is(ids(second), queued[0])
	if second.Body["next_cursor"] != nil || first.Body["previous_cursor"] != nil {
		t.Errorf("cursors at the ends: %s / %s", first.Raw, second.Raw)
	}
	is(ids(o.List("limit=3&cursor="+second.String("previous_cursor"))), verified, queued[2], queued[1])

	for _, query := range []string{"limit=0", "limit=101", "limit=x", "sort=oldest", "status=x", "review_state=approved",
		"cursor=x", "sort=longest_waiting&cursor=" + first.String("next_cursor")} {
		want(t, o.List(query), 400, "code", "invalid_request")
	}
	// reading changes nothing
	before := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events")
	for _, r := range []testenv.Response{o.List(""), o.Case(queued[0])} {
		if strings.Contains(string(r.Raw), phone(80)) || strings.Contains(string(r.Raw), testenv.IP) {
			t.Errorf("unmasked data: %s", r.Raw)
		}
	}
	if after := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events"); after != before {
		t.Error("a read wrote an audit event")
	}
}

func TestSweeperForOperators(t *testing.T) {
	e := env(t)
	sweep := func() {
		t.Helper()
		if err := e.Svc.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	open := func() string {
		t.Helper()
		return testenv.One[string](e, `SELECT coalesce(string_agg(split_part(kind, ':', 1), ' ' ORDER BY kind), '')
			FROM tg.alarms WHERE cleared_at IS NULL AND kind NOT LIKE 'spend%'`)
	}
	e.Exec("UPDATE tg.tenants SET max_pending_reviews = 2")
	o := e.SignIn("a-reviewer-1")
	e.Begin(false) // a sign-in that is never completed
	first := e.Queue("", phone(1), other(1))
	e.Queue("", phone(2), other(2))
	body := other(3)
	body["demo_scenario"] = "review_queue_full"
	v := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: testenv.StartBody(phone(3), sms, body)})
	want(t, v, 201)
	sweep()
	if open() != "review_queue_half" {
		t.Errorf("open: %s", open())
	}
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + v.String("verification_id") + "/code",
		Binding: body["session_binding"].(string), Body: map[string]any{"channel": "sms"}}), 200)
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + v.String("verification_id") + "/otp",
		Binding: body["session_binding"].(string), Body: map[string]any{"code": e.Code(v.String("verification_id")),
			"end_user_ip": body["end_user_ip"]}}), 200, "status", "unavailable")
	sweep()
	if open() != "review_queue_full review_queue_half" {
		t.Errorf("open: %s", open())
	}
	want(t, o.Decide(first, "reject", 1, nil), 200)
	e.Advance(21 * time.Minute) // the other case expires
	sweep()
	if open() != "" {
		t.Errorf("still open: %s", open())
	}

	// money reserved for a send of unknown outcome is booked after a day
	vid := e.Start(phone(4), sms, map[string]any{"demo_scenario": "send_ambiguous"}).String("verification_id")
	e.SendCode(vid, "sms")
	reserved := func() int {
		return testenv.One[int](e, "SELECT count(*) FROM tg.spend WHERE state = 'reserved'")
	}
	e.Advance(23 * time.Hour)
	sweep()
	if reserved() != 1 || open() != "" {
		t.Errorf("booked early: %d %s", reserved(), open())
	}
	e.Advance(2 * time.Hour)
	sweep()
	if reserved() != 0 || open() != "unreconciled_spend" {
		t.Errorf("after a day: %d %s", reserved(), open())
	}
	e.Advance(12 * time.Hour) // the session ended more than a day ago
	sweep()
	if n := testenv.One[int](e, "SELECT (SELECT count(*) FROM tg.oidc_states) * 100 + (SELECT count(*) FROM tg.operator_sessions)"); n != 0 {
		t.Errorf("states and sessions left: %d", n)
	}
}

func TestGlobalCapCoversTenants(t *testing.T) {
	e := env(t)
	pool := e.Svc.DB.Worker
	sum := testenv.One[int](e, "SELECT sum(daily_cap_minor)::int FROM tg.budgets WHERE budget_id <> '*'")
	global := func(v int) error {
		_, err := e.Admin.Exec(t.Context(), "UPDATE tg.budgets SET daily_cap_minor=$1 WHERE budget_id='*'", v)
		return err
	}
	if err := global(sum); err != nil {
		t.Fatalf("equal: %v", err)
	}
	if err := db.CheckCaps(t.Context(), pool); err != nil {
		t.Errorf("equal: %v", err)
	}
	if global(sum-1) == nil {
		t.Error("a lower global cap was accepted")
	}
	// raising a tenant's cap later is checked too
	if _, err := e.Admin.Exec(t.Context(), "UPDATE tg.budgets SET daily_cap_minor=daily_cap_minor+1 WHERE budget_id=$1",
		e.Tenants[0].TenantID); err == nil {
		t.Error("a tenant cap above what the global cap covers was accepted")
	}
	// changed around the database's check: the service finds it at startup
	globalCap(e, sum-1)
	if db.CheckCaps(t.Context(), pool) == nil {
		t.Error("a lower global cap starts")
	}
	e.Exec("DELETE FROM tg.budgets WHERE budget_id='*'")
	if db.CheckCaps(t.Context(), pool) == nil {
		t.Error("a missing global cap starts")
	}
}

// An answer of 401, 403 or 404 does not use an idempotency key up, whether it is given before the key is looked at
// or found inside the operation.
func TestRefusalsKeepTheKeyFree(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), map[string]any{"initiator_ref": "staff_reviewer_a"})
	decide, block := caseRoute+vid+"/decision", caseRoute+vid+"/block-evidence"
	approve := testenv.DecisionBody("approve", 1, nil)
	reason := map[string]any{"reason": "Customer reported fraud"}
	run := func(r testenv.Response, status int) {
		t.Helper()
		want(t, r, status)
		if r.Header.Get("Idempotent-Replayed") != "" {
			t.Errorf("a replay: %s", r.Raw)
		}
	}
	stale := e.SignIn("a-reviewer-2")
	e.Advance(5 * time.Minute)
	run(stale.Post(decide, "refused_key_000001", approve), 401) // old sign-in
	foreign := e.SignIn("b-reviewer-1")
	run(foreign.Post(decide, "refused_key_000001", approve), 404)
	run(foreign.Post(block, "refused_key_000002", reason), 404)
	own := e.SignIn("a-reviewer-1")
	run(own.Post(decide, "refused_key_000001", approve), 403) // their own case: found inside the operation

	// the role lowered and the session ended between the check and the transaction: the triggers stand in for that
	e.Exec(`CREATE FUNCTION tg.lower() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN
		IF current_setting('tg.lower', true) IS DISTINCT FROM 'done' THEN
			PERFORM set_config('tg.lower', 'done', true);
			UPDATE tg.operators SET role = 'viewer' WHERE idp_subject = 'a-reviewer-2';
		END IF; RETURN NEW; END $$`)
	second := e.SignIn("a-reviewer-2")
	for _, c := range []struct {
		path, key string
		body      map[string]any
	}{{decide, "refused_key_000001", approve}, {block, "refused_key_000002", reason}} {
		e.Exec("CREATE TRIGGER lower AFTER INSERT ON tg.idempotency FOR EACH ROW EXECUTE FUNCTION tg.lower()")
		run(second.Post(c.path, c.key, c.body), 403)
		e.Exec("DROP TRIGGER lower ON tg.idempotency")
		e.Exec("UPDATE tg.operators SET role = 'reviewer' WHERE idp_subject = 'a-reviewer-2'")
		if n := testenv.One[int](e, "SELECT count(*) FROM tg.idempotency WHERE idem_key=$1", c.key); n != 0 {
			t.Errorf("%s: the key is held", c.key)
		}
		run(second.Post(c.path, c.key, c.body), 200) // the cause is gone: it runs
	}

	// the answer was lost and the operator signed in again: the same key replays it
	later := e.SignIn("a-reviewer-2")
	for _, c := range []struct {
		path, key string
		body      map[string]any
	}{{decide, "refused_key_000001", approve}, {block, "refused_key_000002", reason}} {
		r := later.Post(c.path, c.key, c.body)
		want(t, r, 200)
		if r.Header.Get("Idempotent-Replayed") != "true" {
			t.Errorf("not a replay: %s", r.Raw)
		}
	}
}

// The queue_full demo scenario, as the screens expect it.
func TestQueueFullScenario(t *testing.T) {
	e := env(t)
	v := e.Start(phone(1), []string{"sms_otp"}, map[string]any{"demo_scenario": "review_queue_full"})
	want(t, v, 201)
	vid := v.String("verification_id")
	if !strings.Contains(string(v.Raw), `"send_sms"`) {
		t.Errorf("sms_otp is not offered: %s", v.Raw)
	}
	want(t, e.SendCode(vid, "sms"), 200)
	r := e.Submit(vid, e.Code(vid))
	want(t, r, 200, "status", "unavailable", "next_actions", "[restart]")
	result := e.Result(vid)
	want(t, result, 200, "possession", "verified", "decision", "<nil>", "decision_source", "<nil>", "system_decision", "<nil>")
	if !strings.Contains(string(result.Raw), "review_queue_full") {
		t.Errorf("reasons: %s", result.Raw)
	}
}

// A cursor the service did not make is refused or gives a normal page, never a server error.
func TestMadeUpCursors(t *testing.T) {
	e := env(t)
	e.Queue("", phone(1), nil)
	o := e.SignIn("a-reviewer-1")
	id := "vrf_" + strings.Repeat("0", 32)
	for _, raw := range []string{"", "x", "[]", "1", "null", `{}`, `{"s":1}`, `{"s":"newest"}`,
		`{"s":"oldest","g":1,"k":0,"i":"` + id + `"}`,
		`{"s":"newest","g":"1","k":0,"i":"` + id + `"}`,
		`{"s":"newest","g":9223372036854775807,"k":0,"i":"` + id + `"}`,
		`{"s":"newest","g":2147483648,"k":0,"i":"` + id + `"}`,
		`{"s":"newest","g":1,"k":9223372036854775807,"i":"` + id + `"}`,
		`{"s":"newest","g":1,"k":-9223372036854775808,"i":"` + id + `"}`,
		`{"s":"newest","g":1,"k":1e400,"i":"` + id + `"}`,
		`{"s":"newest","g":1,"k":0,"i":"vrf_` + strings.Repeat("\\u0000", 32) + `"}`,
		`{"s":"newest","g":1,"k":0,"i":"vrf_'); --"}`,
		`{"s":"newest","g":0,"k":9007199254740992,"i":"` + id + `"}`,
		`{"s":"newest","b":true,"g":0,"k":-9007199254740992,"i":"` + id + `"}`,
		`{"s":"longest_waiting","g":0,"k":9007199254740992,"i":"` + id + `"}`,
		`{"s":"longest_waiting","b":true,"g":1,"k":-9007199254740992,"i":"` + id + `"}`,
	} {
		for _, sort := range []string{"newest", "longest_waiting"} {
			for _, more := range []string{"", "&review_state=pending"} {
				r := o.List("sort=" + sort + more + "&cursor=" + base64.RawURLEncoding.EncodeToString([]byte(raw)))
				if r.Status != 200 && !(r.Status == 400 && r.Body["code"] == "invalid_request") {
					t.Errorf("%s as %s%s: %d %s", raw, sort, more, r.Status, r.Raw)
				}
			}
		}
	}
}

// A row that lacks its observation time, which normal use never makes, is refused and not a server error.
func TestApprovalWithoutAnObservationTime(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	e.Exec("ALTER TABLE tg.verifications DROP CONSTRAINT " + testenv.One[string](e, `SELECT conname FROM pg_constraint
		WHERE conrelid = 'tg.verifications'::regclass AND pg_get_constraintdef(oid) LIKE '%oldest_observed_at IS NOT NULL%'`))
	e.Exec("ALTER TABLE tg.verifications DISABLE TRIGGER USER")
	e.Exec("UPDATE tg.verifications SET oldest_observed_at = NULL WHERE verification_id = $1", vid)
	e.Exec("ALTER TABLE tg.verifications ENABLE TRIGGER USER")
	o := e.SignIn("a-reviewer-1")
	want(t, o.Decide(vid, "approve", 1, nil), 409, "code", "possession_not_proven")
	if n := decisions(e); n != 0 {
		t.Errorf("%d decisions", n)
	}
}

// A verification without a review case cannot be decided, and the refusal leaves nothing behind.
func TestDecisionWithoutAReviewCase(t *testing.T) {
	e := env(t)
	live := e.Start(phone(1), sms, other(1)).String("verification_id") // code_available
	sent := e.Start(phone(2), sms, other(2)).String("verification_id")
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + sent + "/code",
		Binding: testenv.Binding("user-2"), Body: map[string]any{"channel": "sms"}}), 200)
	extra := other(3)
	extra["demo_scenario"] = "review_queue_full"
	body := testenv.StartBody(phone(3), sms, extra)
	full := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body}).String("verification_id")
	binding := testenv.Binding("user-3")
	e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + full + "/code", Binding: binding, Body: map[string]any{"channel": "sms"}})
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + full + "/otp", Binding: binding,
		Body: map[string]any{"code": e.Code(full), "end_user_ip": body["end_user_ip"]}}), 200, "status", "unavailable")
	verified := e.Verified(phone(4))
	own := e.Start(phone(5), sms, map[string]any{"initiator_ref": "staff_reviewer_a"}).String("verification_id")

	o, viewer := e.SignIn("a-reviewer-1"), e.SignIn("a-viewer")
	foreign := e.SignIn("b-reviewer-1")
	state := func(vid string) string {
		return testenv.One[string](e, `SELECT (SELECT row(status, possession, decision, completed_at)::text FROM tg.verifications
			WHERE verification_id = $1) || (SELECT count(*) FROM tg.audit_events WHERE target_id = $1)
			|| ' ' || (SELECT count(*) FROM tg.review_reasons WHERE verification_id = $1)
			|| ' ' || (SELECT count(*) FROM tg.outbox WHERE split_part(ref_id, ':', 1) = $1)`, vid)
	}
	for _, c := range []struct{ vid, approve string }{{live, "possession_not_proven"}, {sent, "possession_not_proven"},
		{full, "review_not_pending"}, {verified, "review_not_pending"}} {
		before := state(c.vid)
		for decision, code := range map[string]string{"approve": c.approve, "reject": "review_not_pending"} {
			want(t, viewer.Decide(c.vid, decision, 1, nil), 403, "code", "forbidden")
			want(t, o.Decide(c.vid, decision, 1, nil), 409, "code", code)
			want(t, foreign.Decide(c.vid, decision, 1, nil), 404, "code", "not_found")
		}
		if after := state(c.vid); after != before {
			t.Errorf("changed: %s -> %s", before, after)
		}
		r := o.Case(c.vid)
		want(t, r, 200)
		if review, _ := r.Body["review"].(map[string]any); review["state"] != "not_required" || review["history"] != nil {
			t.Errorf("review: %s", r.Raw)
		}
	}
	want(t, o.Decide(own, "approve", 1, nil), 403, "code", "self_review_forbidden")
}

// A case without any risk check asks for that to be acknowledged.
func TestNoRiskChecksGap(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	e.Exec("UPDATE tg.verifications SET signals = '{}' WHERE verification_id = $1", vid)
	o := e.SignIn("a-reviewer-1")
	r := o.Case(vid)
	want(t, r, 200)
	if review, _ := r.Body["review"].(map[string]any); fmt.Sprint(review["required_gaps"]) != "[no_risk_checks]" {
		t.Errorf("review: %s", r.Raw)
	}
	want(t, o.Decide(vid, "approve", 1, nil), 422, "code", "acknowledgement_required")
	want(t, o.Decide(vid, "approve", 1, map[string]any{"acknowledged_gaps": []string{"no_risk_checks"}}), 200, "status", "approved")
}

// A reason removed by retention leaves its history entry, without the text.
func TestRedactedReason(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	o := e.SignIn("a-reviewer-1")
	want(t, o.Decide(vid, "reject", 1, nil), 200)
	e.Exec("UPDATE tg.review_reasons SET reason = NULL, redacted_at = tg.clock() WHERE verification_id = $1", vid)
	r := o.Case(vid)
	want(t, r, 200)
	if s := string(r.Raw); !strings.Contains(s, `"rejected"`) || strings.Contains(s, "support desk") {
		t.Errorf("history: %s", s)
	}
}

// Keys live 24 hours; limits and failures are answered and not stored.
func TestOperatorKeysAndFailures(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	decide := caseRoute + vid + "/decision"
	body := testenv.DecisionBody("approve", 1, nil)
	o := e.SignIn("a-reviewer-1")
	stored := func(key string) int {
		return testenv.One[int](e, "SELECT count(*) FROM tg.idempotency WHERE idem_key = $1", key)
	}

	rates := e.Svc.Rates
	e.Svc.Rates.Caller = core.Rate{PerSecond: 1, Burst: 1}
	o.Case(vid) // takes the one request
	want(t, o.Post(decide, "limited_key_000001", body), 429, "code", "rate_limited")
	want(t, o.List(""), 429, "code", "rate_limited")
	e.Svc.Rates = rates
	if stored("limited_key_000001") != 0 {
		t.Error("a 429 was stored")
	}

	// the counters cannot be written: nothing is let through
	e.Exec(`CREATE FUNCTION tg.broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'away'; END $$`)
	e.Exec("CREATE TRIGGER broken BEFORE INSERT OR UPDATE ON tg.rate_buckets FOR EACH ROW EXECUTE FUNCTION tg.broken()")
	want(t, o.Post(decide, "limited_key_000001", body), 503, "code", "service_unavailable")
	want(t, o.List(""), 503)
	e.Exec("DROP TRIGGER broken ON tg.rate_buckets")

	e.Exec("CREATE TRIGGER broken BEFORE INSERT ON tg.audit_events FOR EACH ROW EXECUTE FUNCTION tg.broken()")
	if r := o.Post(decide, "limited_key_000001", body); r.Status < 500 {
		t.Errorf("%d %s", r.Status, r.Raw)
	}
	e.Exec("DROP TRIGGER broken ON tg.audit_events")
	if stored("limited_key_000001") != 0 {
		t.Error("a 5xx was stored")
	}
	want(t, o.Post(decide, "limited_key_000001", body), 200)

	e.Advance(23*time.Hour + 59*time.Minute)
	o = e.SignIn("a-reviewer-1")
	r := o.Post(decide, "limited_key_000001", body)
	if r.Status != 200 || r.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("within 24 hours: %d %s", r.Status, r.Raw)
	}
	e.Advance(2 * time.Minute)
	r = o.Post(decide, "limited_key_000001", body)
	want(t, r, 409, "code", "review_already_decided")
}
