package processes_test

// Operator review across two service processes on one database, and processes killed around a decision or a block.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

const casePath = "/v1/operator/verifications/"

func change(o *testenv.Operator, path, idem string, body any) testenv.Request {
	return testenv.Request{Method: "POST", Path: path, Key: o.Token, Idem: idem, Body: body,
		Headers: map[string]string{"TG-CSRF-Token": o.CSRF}}
}

// lostChange sends an operator's change to a process that is expected to die before it answers.
func (p *process) lostChange(q testenv.Request) {
	p.T.Helper()
	body, _ := json.Marshal(q.Body)
	req, err := http.NewRequest(q.Method, p.URL+q.Path, bytes.NewReader(body))
	if err != nil {
		p.T.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+q.Key)
	req.Header.Set("Idempotency-Key", q.Idem)
	for k, v := range q.Headers {
		req.Header.Set(k, v)
	}
	if res, err := http.DefaultClient.Do(req); err == nil {
		p.T.Errorf("answered %d before dying", res.StatusCode)
		res.Body.Close()
	}
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		p.T.Fatal("still running")
	}
}

func decided(c *cluster, vid string) string {
	return c.one(`SELECT format('%s, %s audit, %s reasons, %s outbox',
		(SELECT status FROM tg.verifications WHERE verification_id=$1),
		(SELECT count(*) FROM tg.audit_events WHERE target_id=$1 AND action <> 'review.queued'),
		(SELECT count(*) FROM tg.review_reasons WHERE verification_id=$1),
		(SELECT count(*) FROM tg.outbox WHERE ref_id <> $1 || ':1' AND split_part(ref_id, ':', 1) = $1))`, vid)
}

func TestProcessKilledAroundADecisionOrABlock(t *testing.T) {
	for _, step := range []string{"decide.written", "decide.committed", "block.written", "block.committed"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			healthy := c.start("")
			vid := healthy.Queue("", number, nil)
			o := healthy.SignIn("a-reviewer-1")
			q := change(o, casePath+vid+"/decision", key, testenv.DecisionBody("approve", 1, nil))
			want := "approved, 1 audit, 1 reasons, 1 outbox"
			if strings.HasPrefix(step, "block") {
				if r := healthy.Do(change(o, q.Path, "prepare_decide_001", q.Body)); r.Status != 200 {
					t.Fatal(string(r.Raw))
				}
				q = change(o, casePath+vid+"/block-evidence", key, map[string]any{"reason": "Customer reported fraud"})
				want = "approved, 2 audit, 2 reasons, 2 outbox"
			}
			healthy.stop()
			c.start(step).lostChange(q)

			p := c.start("")
			committed := strings.HasSuffix(step, "committed")
			if !committed {
				if r := p.Do(q); r.Status != 409 || r.String("code") != "idempotency_in_progress" {
					t.Fatalf("within the lease: %d %s", r.Status, r.Raw)
				}
				c.lapse()
			}
			r := p.Do(q)
			if r.Status != 200 || (r.Header.Get("Idempotent-Replayed") == "true") != committed {
				t.Fatalf("retry: %d %v %s", r.Status, r.Header, r.Raw)
			}
			if again := p.Do(q); string(again.Raw) != string(r.Raw) {
				t.Errorf("then: %s", again.Raw)
			}
			if got := decided(c, vid); got != want {
				t.Errorf("%s, want %s", got, want)
			}
		})
	}
}

func TestT15_TwoProcessesOneWinner(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	one, two := c.start(""), c.start("")
	// sessions are the database's: opened on one process, used on both
	a, b := one.SignIn("a-reviewer-1"), one.SignIn("a-reviewer-2").On(two.Env)
	for round := range 4 {
		name := fmt.Sprint("user-", round)
		vid := one.Queue("", testenv.Number(200+round), map[string]any{"initiator_ref": name,
			"session_binding": testenv.Binding(name), "end_user_ip": fmt.Sprintf("198.51.100.%d", round+1)})
		var won, lost sync.Map
		var wg sync.WaitGroup
		for i := range 20 {
			o, p, decision := a, one, "approve"
			if i%2 == 1 {
				o, p, decision = b, two, "reject"
			}
			wg.Go(func() {
				r := p.Do(change(o, casePath+vid+"/decision", "", testenv.DecisionBody(decision, 1, nil)))
				switch {
				case r.Status == 200:
					won.Store(i, true)
				case r.Status == 409 && r.String("code") == "review_already_decided" && r.Body["winning_decision"] != nil:
					lost.Store(i, true)
				default:
					t.Errorf("%d %s", r.Status, r.Raw)
				}
			})
		}
		wg.Wait()
		count := func(m *sync.Map) (n int) { m.Range(func(any, any) bool { n++; return true }); return n }
		if count(&won) != 1 || count(&lost) != 19 {
			t.Errorf("%d won, %d lost", count(&won), count(&lost))
		}
		if got := decided(c, vid); !strings.HasSuffix(got, "1 audit, 1 reasons, 1 outbox") {
			t.Error(got)
		}
	}
	// disabled: signed out on every process at once
	c.exec("UPDATE tg.operators SET disabled_at = tg.clock() WHERE idp_subject = 'a-reviewer-1'")
	for _, p := range []*process{one, two} {
		if r := a.On(p.Env).List(""); r.Status != 401 {
			t.Errorf("%d %s", r.Status, r.Raw)
		}
	}
}

func TestQueueCapAcrossTwoProcesses(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.exec("UPDATE tg.tenants SET max_pending_reviews = 5")
	both := []*process{c.start(""), c.start("")}
	const n = 16
	submit := make([]testenv.Request, n)
	for i := range n {
		name := fmt.Sprint("user-", i)
		body := testenv.StartBody(testenv.Number(300+i), []string{"sms_otp"}, map[string]any{"demo_scenario": "manual_review",
			"initiator_ref": name, "session_binding": testenv.Binding(name), "end_user_ip": fmt.Sprintf("198.51.100.%d", i+1)})
		vid := both[i%2].Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body}).String("verification_id")
		binding := testenv.Binding(name)
		both[i%2].Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/code", Binding: binding,
			Body: map[string]any{"channel": "sms"}})
		submit[i] = testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp", Binding: binding,
			Body: map[string]any{"code": c.code(vid), "end_user_ip": body["end_user_ip"]}}
	}
	var wg sync.WaitGroup
	for i, q := range submit {
		wg.Go(func() {
			if r := both[i%2].Do(q); r.Status != 200 {
				t.Errorf("%d %s", r.Status, r.Raw)
			}
		})
	}
	wg.Wait()
	if got := c.one("SELECT count(*)::text FROM tg.review_cases WHERE state = 'pending'"); got != "5" {
		t.Errorf("%s waiting with a cap of 5", got)
	}
}

// A global spend cap below the tenants' caps together stops the service from starting.
func TestProcessRefusesALowGlobalCap(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	c.exec("ALTER TABLE tg.budgets DISABLE TRIGGER budgets_global_covers")
	c.exec("UPDATE tg.budgets SET daily_cap_minor = 1 WHERE budget_id = '*'")
	cmd := exec.CommandContext(t.Context(), binary.path, "serve", "--config", c.config)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "global spend cap") {
		t.Errorf("%v: %s", err, out)
	}
}

// The running service exports the trail by itself, and audit-verify agrees with it or fails.
func TestProcessExportsAndVerifiesTheAuditTrail(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	p := c.start("")
	vid := p.Queue("", number, nil)
	if r := p.SignIn("a-reviewer-1").Decide(vid, "reject", 1, nil); r.Status != 200 {
		t.Fatal(string(r.Raw))
	}
	p.stop()
	verify := func() (string, error) {
		cmd := exec.CommandContext(t.Context(), binary.path, "audit-verify", "--config", c.config)
		cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := verify(); err != nil || !strings.Contains(out, "agree") {
		t.Fatalf("%v: %s", err, out)
	}
	c.exec("ALTER TABLE tg.audit_events DISABLE TRIGGER audit_no_change")
	c.exec("DELETE FROM tg.audit_events WHERE action = 'review.rejected'")
	if out, err := verify(); err == nil || !strings.Contains(out, "removed") {
		t.Errorf("%v: %s", err, out)
	}
}

// A process that dies between writing the archive and its record leaves the archive ahead, which is no alarm.
func TestProcessKilledBetweenArchiveAndRecord(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	dying := c.start("export.archived")
	select {
	case <-dying.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the export did not run")
	}
	if n := c.one("SELECT count(*)::text FROM tg.audit_marks"); n != "0" {
		t.Fatalf("%s records written", n)
	}
	cmd := exec.CommandContext(t.Context(), binary.path, "audit-verify", "--config", c.config)
	cmd.Env = append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db)
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "agree") {
		t.Errorf("%v: %s", err, out)
	}
	if n := c.one("SELECT (count(*) > 0)::text FROM tg.audit_marks"); n != "true" {
		t.Error("no record after the next export")
	}
	if n := c.one("SELECT count(*)::text FROM tg.alarms WHERE kind LIKE 'audit%'"); n != "0" {
		t.Errorf("%s audit alarms", n)
	}
}

// A decision is running in one process: the other says so at once. When the first is killed, the key is free again
// after its lease, and the decision happens once.
func TestRepeatOnTheSecondProcessWhileADecisionRuns(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	one, two := c.start(""), c.start("")
	vid := one.Queue("", number, nil)
	o := one.SignIn("a-reviewer-1")
	q := change(o, casePath+vid+"/decision", key, testenv.DecisionBody("approve", 1, nil))

	tx, err := c.admin.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM tg.verifications WHERE verification_id=$1 FOR UPDATE", vid); err != nil {
		t.Fatal(err)
	}
	lost := make(chan struct{})
	go func() { defer close(lost); one.lostChange(q) }()
	waiting := func() bool {
		return c.one(`SELECT (count(*) > 0)::text FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock'`) == "true"
	}
	for i := 0; !waiting(); i++ {
		if i == 500 {
			t.Fatal("the decision never waited")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	answered := make(chan testenv.Response, 1)
	go func() { answered <- two.Do(q) }()
	select {
	case r := <-answered:
		if r.Status != 409 || r.String("code") != "idempotency_in_progress" {
			t.Fatalf("while it runs: %d %s", r.Status, r.Raw)
		}
	case <-ctx.Done():
		t.Fatal("the repeat waited for the first request")
	}

	one.stop()
	<-lost
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	// the killed process's own transaction ends with its connection; its claim stays until the lease runs out
	if r := two.Do(q); r.Status != 409 || r.String("code") != "idempotency_in_progress" {
		t.Fatalf("within the lease: %d %s", r.Status, r.Raw)
	}
	c.lapse()
	if r := two.Do(q); r.Status != 200 {
		t.Fatalf("after the lease: %d %s", r.Status, r.Raw)
	}
	if got, want := decided(c, vid), "approved, 1 audit, 1 reasons, 1 outbox"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}
