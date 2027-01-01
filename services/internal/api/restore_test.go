package api_test

// The hold after a restored or emptied database (docs/phase4-design.md, f).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/counters"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func step(e *testenv.Env, dir string) counters.State {
	e.T.Helper()
	s, err := counters.Step(context.Background(), e.Svc.DB.Worker, dir)
	if err != nil {
		e.T.Fatal(err)
	}
	return s
}

// send starts a new verification of the nth number and asks for a code.
func send(e *testenv.Env, n int) testenv.Response {
	e.T.Helper()
	v := e.Start(testenv.Number(n), []string{"sms_otp"}, nil)
	if v.Status != 201 {
		e.T.Fatalf("start: %s", v.Raw)
	}
	return e.SendCode(v.String("verification_id"), "sms")
}

func wantHeld(t *testing.T, r testenv.Response) {
	t.Helper()
	// as for the kill switch: no time is promised
	if r.Status != 503 || r.String("code") != "service_unavailable" || r.Header.Get("Retry-After") != "" {
		t.Fatalf("not held: %d %s %q", r.Status, r.Raw, r.Header.Get("Retry-After"))
	}
}

func messages(e *testenv.Env) int {
	return testenv.One[int](e, "SELECT count(*) FROM mock.demo_messages")
}

func TestAnEmptiedCounterTableHoldsSending(t *testing.T) {
	for _, table := range []string{"limit_events", "spend", "cooldowns", "idempotency", "code_stats", "attack_modes"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			dir := t.TempDir()
			// a new installation is not held
			if s := step(e, dir); s.Detected != "" || s.HoldUntil != nil {
				t.Fatalf("a new installation: %+v", s)
			}
			if r := send(e, 1); r.Status != 200 {
				t.Fatalf("%s", r.Raw)
			}
			e.Exec("TRUNCATE tg." + table)
			s := step(e, dir)
			if s.Detected != "emptied" || s.HoldUntil == nil || !s.HoldUntil.Equal(testenv.Epoch.Add(24*time.Hour)) {
				t.Fatalf("%+v", s)
			}
			sent, reserved := messages(e), testenv.One[int](e, "SELECT count(*) FROM tg.spend")
			wantHeld(t, send(e, 2))
			if messages(e) != sent || testenv.One[int](e, "SELECT count(*) FROM tg.spend") != reserved {
				t.Fatal("a held send left something")
			}
			// detected once: the markers are back and the hold keeps its end
			e.Advance(time.Hour)
			if again := step(e, dir); again.Detected != "" || !again.HoldUntil.Equal(*s.HoldUntil) {
				t.Fatalf("%+v", again)
			}
			if !testenv.One[bool](e, "SELECT tg.counters_marked()") {
				t.Fatal("the markers are not back")
			}
			// what is older than the sweeper's ages is purged, the markers never
			e.Advance(14 * 31 * 24 * time.Hour)
			if err := e.Svc.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if after := step(e, dir); after.Detected != "" || after.HoldUntil != nil {
				t.Fatalf("after a sweep: %+v", after)
			}
		})
	}
}

func TestADatabaseBehindTheMarkHoldsSending(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	dir := t.TempDir()
	first := step(e, dir)
	if next := step(e, dir); !first.Mark.Less(next.Mark) {
		t.Fatal("the number is not raised", first.Mark, next.Mark)
	}
	// what the operators and the flows had when the database turns out to be old
	queued := e.Queue("", phone(1), nil)
	open := e.Start(phone(2), []string{"sms_otp"}, nil).String("verification_id")
	session := e.SignIn("a-reviewer-1")
	sent := e.Start(phone(3), []string{"sms_otp"}, nil).String("verification_id")
	e.SendCode(sent, "sms")
	code := e.Code(sent)

	// as if the database had been put back to where it was 100 numbers ago
	mark, err := counters.ReadMark(dir)
	if err != nil {
		t.Fatal(err)
	}
	ahead := counters.Mark{Epoch: mark.Epoch, N: mark.N + 100}
	if err := counters.WriteMark(dir, ahead); err != nil {
		t.Fatal(err)
	}
	s := step(e, dir)
	if s.Detected != "restored" || s.HoldUntil == nil || s.Epoch != ahead.Epoch+1 {
		t.Fatalf("%+v", s)
	}
	if kept, _ := counters.ReadMark(dir); !ahead.Less(kept) {
		t.Fatalf("the mark went down: %+v", kept)
	}
	wantHeld(t, send(e, 4))
	if r := session.List("status=manual_review"); r.Status != 401 {
		t.Fatalf("the session lives: %d %s", r.Status, r.Raw)
	}
	for _, id := range []string{open, sent, queued} {
		if got := testenv.One[string](e, "SELECT status FROM tg.verifications WHERE verification_id=$1", id); got != "expired" {
			t.Fatal(id, "is", got)
		}
	}
	if got := testenv.One[string](e, "SELECT state FROM tg.review_cases WHERE verification_id=$1", queued); got != "expired" {
		t.Fatal("the case is", got)
	}
	if r := e.Submit(sent, code); r.Status == 200 && r.String("status") == "verified" {
		t.Fatal("a code of before the restore still works")
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action='counters.hold' AND target_id='restored'"); n != 1 {
		t.Fatal(n, "audit events")
	}
	// the hold is over by itself after 24 h
	e.Advance(24*time.Hour + time.Second)
	if r := send(e, 5); r.Status != 200 {
		t.Fatalf("after the hold: %s", r.Raw)
	}
}

func TestAMarkOrStateThatCannotBeReadStopsTheCounting(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	dir := t.TempDir()
	step(e, dir)
	for _, bad := range []string{"", "{", "{}", `{"epoch":1}`, `{"epoch":-1,"n":5}`} {
		if err := os.WriteFile(filepath.Join(dir, "counter-mark"), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := counters.Step(context.Background(), e.Svc.DB.Worker, dir); err == nil {
			t.Fatalf("%q was read", bad)
		}
	}
	other := t.TempDir()
	e.Exec("DELETE FROM tg.counter_state")
	if _, err := counters.Step(context.Background(), e.Svc.DB.Worker, other); err == nil {
		t.Fatal("no counter_state row and no error")
	}
	wantHeld(t, send(e, 1)) // and nothing is reserved meanwhile
}

type stale struct{}

func (stale) Fresh() bool { return false }

func TestACopyThatCannotCountSendsNothing(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	v := e.Start(phone(1), []string{"sms_otp"}, nil).String("verification_id")
	e.Svc.Counters = stale{}
	r := e.SendCode(v, "sms")
	if r.Status != 503 || r.Header.Get("Retry-After") != "5" || messages(e) != 0 {
		t.Fatal(r.Status, r.Header.Get("Retry-After"), messages(e), string(r.Raw))
	}
	g := &counters.Guard{Pool: e.Svc.DB.Worker, Dir: t.TempDir()}
	if g.Fresh() {
		t.Fatal("fresh before the first tick")
	}
	if err := g.Start(context.Background()); err != nil || !g.Fresh() {
		t.Fatal(err)
	}
	e.Svc.Counters = g
	if r := e.SendCode(v, "sms"); r.Status != 200 {
		t.Fatalf("%s", r.Raw)
	}
}

// Whatever was lost, repairing it counts as a detection: nobody knows how new the database is.
func TestARepairClosesWhatABackupMayHaveBroughtBack(t *testing.T) {
	mark := func(dir string) string { return filepath.Join(dir, "counter-mark") }
	for name, lose := range map[string]func(e *testenv.Env, dir string) error{
		"an unreadable mark": func(_ *testenv.Env, dir string) error { return os.WriteFile(mark(dir), []byte("{"), 0o600) },
		"a missing mark":     func(_ *testenv.Env, dir string) error { return os.Remove(mark(dir)) },
		"a missing row": func(e *testenv.Env, _ string) error {
			e.Exec("DELETE FROM tg.counter_state")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			dir := t.TempDir()
			step(e, dir)
			before := step(e, dir)
			queued := e.Queue("", phone(1), nil)
			open := e.Start(phone(2), []string{"sms_otp"}, nil).String("verification_id")
			session := e.SignIn("a-reviewer-1")
			if err := lose(e, dir); err != nil {
				t.Fatal(err)
			}
			if _, err := counters.Step(context.Background(), e.Svc.DB.Worker, dir); err == nil {
				t.Fatal("counting went on")
			}
			s, err := counters.Repair(context.Background(), e.Svc.DB.Worker, dir)
			if err != nil || s.Detected != "unknown" || s.HoldUntil == nil || s.Epoch <= before.Epoch {
				t.Fatal(s, err)
			}
			if r := session.List("status=manual_review"); r.Status != 401 {
				t.Fatalf("the session lives: %d %s", r.Status, r.Raw)
			}
			for _, id := range []string{open, queued} {
				if got := testenv.One[string](e, "SELECT status FROM tg.verifications WHERE verification_id=$1", id); got != "expired" {
					t.Fatal(id, "is", got)
				}
			}
			if got := testenv.One[string](e, "SELECT state FROM tg.review_cases WHERE verification_id=$1", queued); got != "expired" {
				t.Fatal("the case is", got)
			}
			if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action='counters.hold' AND target_id='unknown'"); n != 1 {
				t.Fatal(n, "audit events")
			}
			if kept, err := counters.ReadMark(dir); err != nil || kept != s.Mark {
				t.Fatal(kept, err)
			}
			if after := step(e, dir); after.Detected != "" {
				t.Fatalf("%+v", after)
			}
		})
	}
}

// A backup may be older than a block or than the use of a token: after a restore no verification that had ended well
// gives evidence, and a token from before fails the online check.
func TestARestoreBlocksEvidence(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	dir := t.TempDir()
	step(e, dir)
	approved := e.Queue("", phone(1), nil)
	if r := e.SignIn("a-reviewer-1").Decide(approved, "approve", 1, nil); r.Status != 200 {
		t.Fatalf("%s", r.Raw)
	}
	verified := e.Verified(phone(2))
	tokens := map[string]any{}
	for _, id := range []string{approved, verified} {
		r := e.Issue(id, testenv.Nonce)
		if r.Status != 201 {
			t.Fatalf("%s", r.Raw)
		}
		tokens[id] = r.Body["evidence"]
	}
	mark, err := counters.ReadMark(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := counters.WriteMark(dir, counters.Mark{Epoch: mark.Epoch, N: mark.N + 100}); err != nil {
		t.Fatal(err)
	}
	if s := step(e, dir); s.Detected != "restored" {
		t.Fatalf("%+v", s)
	}
	for id, token := range tokens {
		if r := e.Issue(id, testenv.Nonce); r.Status != 409 || r.String("code") != "evidence_blocked" {
			t.Errorf("issue after a restore: %d %s", r.Status, r.Raw)
		}
		r := e.Verify(testenv.VerifyBody(token))
		if r.Status != 200 || r.Body["valid"] != false || !strings.Contains(string(r.Raw), "evidence_blocked") {
			t.Errorf("online verify after a restore: %d %s", r.Status, r.Raw)
		}
	}
}
