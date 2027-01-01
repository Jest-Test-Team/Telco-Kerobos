package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// hold locks rows as the superuser, so that an operation that needs them stays in progress until release.
func hold(t *testing.T, e *testenv.Env, sql string, args ...any) (release func()) {
	t.Helper()
	tx, err := e.Admin.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(context.Background()) }
	t.Cleanup(release)
	return release
}

// blocked waits until n statements of this test's database wait for a lock.
func blocked(t *testing.T, e *testenv.Env, n int) {
	t.Helper()
	for range 500 {
		if testenv.One[int](e, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock'`) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d statements never waited for a lock", n)
}

// soon sends a request that must be answered while the first one is still held.
func soon(t *testing.T, e *testenv.Env, q testenv.Request, release func()) testenv.Response {
	t.Helper()
	got := make(chan testenv.Response, 1)
	go func() { got <- e.Do(q) }()
	select {
	case r := <-got:
		return r
	case <-time.After(5 * time.Second):
		release()
		r := <-got
		t.Fatalf("the repeat waited for the first request, then answered %d %s", r.Status, r.Raw)
		return r
	}
}

// A repeat with the same key, in the same session, while the first request is still running.
func TestRepeatWhileADecisionOrBlockRunsIsInProgress(t *testing.T) {
	for _, action := range []string{"decision", "block-evidence"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			vid := e.Queue("", "+447700900820", nil)
			o := e.SignIn("a-reviewer-1")
			body := any(testenv.DecisionBody("approve", 1, nil))
			if action == "block-evidence" {
				if r := o.Decide(vid, "approve", 1, nil); r.Status != 200 {
					t.Fatal(string(r.Raw))
				}
				body = map[string]any{"reason": "Customer reported fraud"}
			}
			q := testenv.Request{Method: "POST", Path: "/v1/operator/verifications/" + vid + "/" + action,
				Key: o.Token, Idem: idemKey, Body: body, Headers: map[string]string{"TG-CSRF-Token": o.CSRF}}
			release := hold(t, e, "SELECT 1 FROM tg.verifications WHERE verification_id = $1 FOR UPDATE", vid)
			first := make(chan testenv.Response, 1)
			go func() { first <- e.Do(q) }()
			blocked(t, e, 1)

			r := soon(t, e, q, release)
			if r.Status != 409 || r.String("code") != "idempotency_in_progress" {
				t.Errorf("repeat: %d %s", r.Status, r.Raw)
			}
			// the same session's reads do not wait either
			read := soon(t, e, testenv.Request{Method: "GET", Path: "/v1/operator/sessions/current", Key: o.Token}, release)
			if read.Status != 200 {
				t.Errorf("session: %d %s", read.Status, read.Raw)
			}
			release()
			done := <-first
			again := e.Do(q)
			if done.Status != 200 || again.Header.Get("Idempotent-Replayed") != "true" || string(again.Raw) != string(done.Raw) {
				t.Errorf("first %d %s, then %d %s", done.Status, done.Raw, again.Status, again.Raw)
			}
		})
	}
}

// A sign-out or a disabling during a decision waits for it: the decision, which held the session first, stands.
func TestSignOutAndDisableWaitForARunningDecision(t *testing.T) {
	for _, end := range []string{"sign-out", "disable"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			vid := e.Queue("", "+447700900821", nil)
			o := e.SignIn("a-reviewer-1")
			release := hold(t, e, "SELECT 1 FROM tg.verifications WHERE verification_id = $1 FOR UPDATE", vid)
			first := make(chan testenv.Response, 1)
			go func() { first <- o.Decide(vid, "reject", 1, nil) }()
			blocked(t, e, 1)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				if end == "disable" {
					e.Exec("UPDATE tg.operators SET disabled_at = tg.clock() WHERE idp_subject = 'a-reviewer-1'")
					return
				}
				r := e.Do(testenv.Request{Method: "DELETE", Path: "/v1/operator/sessions/current", Key: o.Token,
					Headers: map[string]string{"TG-CSRF-Token": o.CSRF}})
				if r.Status != 204 {
					t.Errorf("sign-out: %d %s", r.Status, r.Raw)
				}
			}()
			blocked(t, e, 2)
			release()
			<-ended
			if r := <-first; r.Status != 200 {
				t.Errorf("decision: %d %s", r.Status, r.Raw)
			}
			if r := o.Case(vid); r.Status != 401 {
				t.Errorf("afterwards: %d %s", r.Status, r.Raw)
			}
		})
	}
}

// The tenant routes, with the first request held before it can finish.
func TestRepeatWhileATenantOperationRunsIsInProgress(t *testing.T) {
	for _, c := range idemCases {
		if c.name != "send" && c.name != "submit" && c.name != "issue evidence" {
			continue // the other two make their object: the test below covers their key
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			release := hold(t, e, "SELECT 1 FROM tg.verifications FOR UPDATE")
			first := make(chan testenv.Response, 1)
			go func() { first <- e.Do(q) }()
			blocked(t, e, 1)
			if r := soon(t, e, q, release); r.Status != 409 || r.String("code") != "idempotency_in_progress" {
				t.Errorf("repeat: %d %s", r.Status, r.Raw)
			}
			release()
			done := <-first
			again := e.Do(q)
			if done.Status != c.success || string(again.Raw) != string(done.Raw) {
				t.Errorf("first %d %s, then %d %s", done.Status, done.Raw, again.Status, again.Raw)
			}
		})
	}
}

// The attempt that holds a key may be writing its row, committed or not yet. A repeat does not wait for that.
func TestRepeatDoesNotWaitForTheKeysRow(t *testing.T) {
	for _, c := range idemCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			if r := e.Do(q); r.Status != c.success {
				t.Fatal(string(r.Raw))
			}
			e.Exec(`UPDATE tg.idempotency SET state='in_progress', http_status=NULL, body_ciphertext=NULL,
				locked_until = tg.clock() + interval '30 seconds' WHERE idem_key=$1`, idemKey)
			release := hold(t, e, "UPDATE tg.idempotency SET ref = ref WHERE idem_key = $1", idemKey)
			if r := soon(t, e, q, release); r.Status != 409 || r.String("code") != "idempotency_in_progress" {
				t.Errorf("%d %s", r.Status, r.Raw)
			}
		})
	}
}
