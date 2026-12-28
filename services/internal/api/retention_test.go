package api_test

// The retention jobs and audit partitions of postgres.md §9, on the controlled clock.

import (
	"context"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

const day = 24 * time.Hour

func sweep(e *testenv.Env) {
	e.T.Helper()
	if err := e.Svc.Sweep(context.Background()); err != nil {
		e.T.Fatal(err)
	}
}

func rows(e *testenv.Env, table, where string) int {
	e.T.Helper()
	return testenv.One[int](e, "SELECT count(*) FROM "+table+" WHERE "+where)
}

// gone checks that rows are still there when their time is just reached and gone a second later. Each pair is a
// table and a condition on it.
func gone(t *testing.T, e *testenv.Env, age time.Duration, since time.Time, what ...[2]string) {
	t.Helper()
	e.Set(since.Add(age - time.Second))
	sweep(e)
	for _, w := range what {
		if rows(e, w[0], w[1]) == 0 {
			t.Errorf("%s (%s): nothing left before %v", w[0], w[1], age)
		}
	}
	e.Set(since.Add(age + time.Second))
	sweep(e)
	for _, w := range what {
		if n := rows(e, w[0], w[1]); n != 0 {
			t.Errorf("%s (%s): %d rows left after %v", w[0], w[1], n, age)
		}
	}
}

func TestRetention_EachKindAtItsAge(t *testing.T) {
	e := env(t)
	start := e.Now()
	r := e.Start(phone(90), sms, map[string]any{"demo_scenario": "manual_review"})
	vid := r.String("verification_id")
	e.SendCode(vid, "sms")
	want(t, e.Submit(vid, e.Code(vid)), 200, "status", "manual_review")
	// a reviewer's reason
	e.Exec(`INSERT INTO tg.operators (tenant_id, operator_id, idp_issuer, idp_subject, display_name, role)
		VALUES ($1, 'opr_' || repeat('1', 32), 'https://idp.example', 'reviewer', 'Reviewer', 'reviewer')`, e.Tenants[0].TenantID)
	e.Exec(`SELECT set_config('app.tenant_id', $1, false), tg.decide_review($2, 'opr_' || repeat('1', 32), false, 1,
		'caller could not explain')`, e.Tenants[0].TenantID, vid)
	if rows(e, "tg.review_reasons", "reason IS NOT NULL") != 1 {
		t.Fatal("no reason was written")
	}
	verified := e.Verified(phone(91))
	want(t, e.Issue(verified, testenv.Nonce), 201)
	want(t, simCheck(e, 92), 200) // a number seen by the standalone check only
	e.Exec("UPDATE tg.subscribers SET sim_swap_cleared_at = NULL")
	subscribers := rows(e, "tg.subscribers", "true")

	gone(t, e, 10*time.Minute, start, [2]string{"mock.demo_messages", "true"})
	e.Set(start.Add(21 * time.Minute))
	sweep(e)
	if n := rows(e, "tg.verifications", "phone_ciphertext IS NOT NULL"); n != 0 {
		t.Errorf("%d numbers kept past the verification", n)
	}
	gone(t, e, day, start, [2]string{"tg.idempotency", "tenant_id <> '-'"})
	gone(t, e, 25*time.Hour, start, [2]string{"tg.limit_events", "tenant_id <> '-'"}, [2]string{"tg.code_stats", "tenant_id <> '-'"},
		[2]string{"tg.subscribers", "NOT has_verification"})
	if n := rows(e, "tg.subscribers", "true"); n != subscribers-1 {
		t.Errorf("subscribers: %d, want %d", n, subscribers-1)
	}
	gone(t, e, 90*day, start, [2]string{"tg.verifications", "true"})
	for _, table := range []string{"tg.review_cases", "tg.code_sends", "tg.evidence_issues", "tg.outbox"} {
		if n := rows(e, table, "true"); n != 0 {
			t.Errorf("%s: %d rows outlive their verification", table, n)
		}
	}
	if rows(e, "tg.review_reasons", "reason IS NOT NULL") != 0 || rows(e, "tg.review_reasons", "redacted_at IS NOT NULL") != 1 {
		t.Error("the reviewer's words were not redacted")
	}
	months := start.AddDate(0, 13, 0).Sub(start)
	gone(t, e, months, start, [2]string{"tg.spend", "tenant_id <> '-'"}, [2]string{"tg.subscribers", "true"})
	if rows(e, "tg.pairwise_subjects", "true")+rows(e, "tg.subscriber_lookups", "true") != 0 {
		t.Error("what hangs from a subscriber was left")
	}
	if rows(e, "tg.audit_events", "true") == 0 {
		t.Error("audit rows are not this sweeper's to delete")
	}
}

func TestRetention_ADetectionKeepsItsNumber(t *testing.T) {
	e := env(t)
	start := e.Now()
	want(t, simCheck(e, 200), 200, "recommended_decision", "deny")
	e.Set(start.Add(26 * time.Hour))
	sweep(e)
	if rows(e, "tg.subscribers", "sim_swap_until IS NOT NULL") != 1 {
		t.Fatal("the detection was forgotten inside its window")
	}
	until := testenv.One[time.Time](e, "SELECT sim_swap_until FROM tg.subscribers")
	e.Set(until.Add(time.Second))
	sweep(e)
	if n := rows(e, "tg.subscribers", "true"); n != 0 {
		t.Errorf("%d subscribers left after the memory passed", n)
	}
}

func TestRetention_AuditPartitionsStayTwoMonthsAhead(t *testing.T) {
	e := env(t)
	e.Set(time.Date(2027, 6, 30, 23, 59, 0, 0, time.UTC))
	sweep(e)
	sweep(e) // again changes nothing
	for _, month := range []string{"2027_06", "2027_07", "2027_08"} {
		if testenv.One[bool](e, "SELECT to_regclass($1) IS NULL", "tg.audit_events_"+month) {
			t.Errorf("no partition for %s", month)
		}
	}
	want(t, simCheck(e, 93), 200)
	if n := rows(e, "tg.audit_events_default", "true"); n != 0 {
		t.Errorf("%d rows in the default partition", n)
	}
	// a partition made too late raises an alarm and does not stop the others
	e.Set(time.Date(2029, 1, 10, 0, 0, 0, 0, time.UTC))
	want(t, simCheck(e, 94), 200)
	sweep(e)
	if rows(e, "tg.alarms", "kind = 'audit_default_partition' AND cleared_at IS NULL") != 1 {
		t.Error("no alarm")
	}
	if testenv.One[bool](e, "SELECT to_regclass('tg.audit_events_2029_03') IS NULL") {
		t.Error("the later months were not made")
	}
}

// The two demo_scenario values of this phase answer as the contract's limits do.
func TestDemoScenarios_RateLimitedAndCodeCooldown(t *testing.T) {
	e := env(t)
	limitedStart := e.Start(phone(95), sms, map[string]any{"demo_scenario": "rate_limited"})
	want(t, limitedStart, 429, "code", "rate_limited", "limit_scope", "ip", "retry_after_seconds", "300")

	r := e.Start(phone(96), sms, map[string]any{"demo_scenario": "code_cooldown"})
	want(t, r, 201)
	vid := r.String("verification_id")
	want(t, e.SendCode(vid, "sms"), 200)
	// the code goes out, and from then on this verification is in a cooldown: the wait is from that first code
	want(t, e.SendCode(vid, "sms"), 429, "limit_scope", "code_checks", "retry_after_seconds", "900")
	e.Advance(time.Minute)
	want(t, e.Submit(vid, e.Code(vid)), 429, "limit_scope", "code_checks", "retry_after_seconds", "840")
	// nothing was guessed wrong, so the verification has not failed
	want(t, e.Get(vid), 200, "status", "code_sent")
}
