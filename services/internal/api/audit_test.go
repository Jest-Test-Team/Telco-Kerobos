package api_test

// The audit archive (T16): what an altered trail or archive is caught by, and what it is not.

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// inArchive runs SQL on the archive as its owner, past the triggers that stop anyone else.
func inArchive(e *testenv.Env, sql string) {
	e.T.Helper()
	conn, err := pgx.ConnectConfig(context.Background(), e.Archive.ConnConfig.Copy())
	if err != nil {
		e.T.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.PgConn().Exec(context.Background(), "SET session_replication_role = replica; "+sql).ReadAll(); err != nil {
		e.T.Fatal(err)
	}
}

// behind changes the trail in the database, past its append-only trigger.
func behind(e *testenv.Env, sql string) {
	e.T.Helper()
	e.Exec("ALTER TABLE tg.audit_events DISABLE TRIGGER audit_no_change")
	e.Exec(sql)
	e.Exec("ALTER TABLE tg.audit_events ENABLE TRIGGER audit_no_change")
}

// decidedAndArchived is a trail with a decision and a block, then something later, all of it exported.
func decidedAndArchived(t *testing.T) (*testenv.Env, string) {
	t.Helper()
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	o := e.SignIn("a-reviewer-1")
	want(t, o.Decide(vid, "approve", 1, nil), 200)
	want(t, o.Block(vid, "", "Customer reported fraud"), 200)
	export(t, e)
	e.Advance(10 * time.Minute)
	e.SignIn("a-reviewer-1")
	export(t, e)
	return e, vid
}

func export(t *testing.T, e *testenv.Env) {
	t.Helper()
	if err := e.Svc.ExportAudit(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func findings(t *testing.T, e *testenv.Env) string {
	t.Helper()
	found, err := e.Svc.Trail.Check(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, f := range found {
		kinds = append(kinds, f.Kind)
	}
	slices.Sort(kinds)
	got := strings.Join(slices.Compact(kinds), " ")
	alarms := testenv.One[string](e, `SELECT coalesce(string_agg(DISTINCT substr(kind, 7), ' ' ORDER BY substr(kind, 7)), '')
		FROM tg.alarms WHERE kind LIKE 'audit\_%' AND cleared_at IS NULL`)
	if alarms != got {
		t.Errorf("alarms %q for findings %q", alarms, got)
	}
	return got
}

func TestT16_AlteredTrailOrArchiveRaisesAnAlarm(t *testing.T) {
	const approved = " WHERE action = 'review.approved'"
	for _, c := range []struct {
		name, want string
		alter      func(e *testenv.Env, vid string)
	}{
		{"nothing altered", "", func(*testenv.Env, string) {}},
		{"archived row changed", "chain changed", func(e *testenv.Env, _ string) {
			inArchive(e, "UPDATE audit.events SET actor_id = 'someone_else'"+approved)
		}},
		{"archived row changed to match a changed database row", "chain", func(e *testenv.Env, _ string) {
			inArchive(e, "UPDATE audit.events SET actor_id = 'someone_else'"+approved)
			behind(e, "UPDATE tg.audit_events SET actor_id = 'someone_else'"+approved)
		}},
		{"archived row removed", "chain unarchived", func(e *testenv.Env, _ string) {
			inArchive(e, "DELETE FROM audit.events"+approved)
		}},
		{"removed from both", "case_without_event chain", func(e *testenv.Env, _ string) {
			// the approval of a blocked case; its case still says approved
			inArchive(e, "DELETE FROM audit.events"+approved)
			behind(e, "DELETE FROM tg.audit_events"+approved)
		}},
		{"row inserted in the archive", "chain removed", func(e *testenv.Env, _ string) {
			inArchive(e, `INSERT INTO audit.events SELECT tenant_id, seq + 1000, event_id + 1000, occurred_at, actor_type,
				actor_id, action, target_id, case_version, detail, mac FROM audit.events`+approved)
		}},
		{"database row changed", "changed", func(e *testenv.Env, _ string) {
			behind(e, "UPDATE tg.audit_events SET detail = detail || '{\"from\":\"nothing\"}'"+approved)
		}},
		{"database row removed", "case_without_event removed", func(e *testenv.Env, _ string) {
			behind(e, "DELETE FROM tg.audit_events"+approved)
		}},
		{"database row inserted with an earlier time", "unarchived", func(e *testenv.Env, vid string) {
			e.Exec(`INSERT INTO tg.audit_events (occurred_at, tenant_id, actor_type, actor_id, action, target_id)
				VALUES (tg.clock() - interval '1 hour', $1, 'operator', 'opr_x', 'review.approved', $2)`, e.Tenants[0].TenantID, vid)
		}},
		{"a decision written without its event", "case_without_event", func(e *testenv.Env, _ string) {
			other := e.Queue("", phone(2), other(2))
			e.Exec("UPDATE tg.review_cases SET state = 'expired', decided_at = tg.clock(), version = 2 WHERE verification_id = $1", other)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, vid := decidedAndArchived(t)
			c.alter(e, vid)
			export(t, e)
			if got := findings(t, e); got != c.want {
				t.Errorf("found %q, want %q", got, c.want)
			}
		})
	}
}

// What the check does not see, so that nobody believes it does.
func TestT16_WhatTheArchiveCannotDetect(t *testing.T) {
	e, vid := decidedAndArchived(t)
	// a row added in the ordinary way, as a compromised service could
	e.Exec(`INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id)
		VALUES ($1, 'operator', 'opr_x', 'evidence.blocked', $2)`, e.Tenants[0].TenantID, vid)
	export(t, e)
	// the newest entry removed from both, and the record put back to the entry before it
	last := "(SELECT max(event_id) FROM audit_events)"
	inArchive(e, "SET search_path = audit; DELETE FROM events WHERE event_id = "+strings.Replace(last, "audit_events", "events", 1))
	behind(e, "DELETE FROM tg.audit_events WHERE event_id = (SELECT max(event_id) FROM tg.audit_events)")
	for _, tenant := range e.Tenants {
		row := archived(e, "SELECT coalesce((SELECT seq || ' ' || encode(mac, 'hex') FROM audit.events WHERE tenant_id = '"+
			tenant.TenantID+"' ORDER BY seq DESC LIMIT 1), '')")
		if seq, mac, ok := strings.Cut(row, " "); ok {
			e.Exec("UPDATE tg.audit_marks SET seq = $2::bigint, mac = decode($3, 'hex') WHERE tenant_id = $1", tenant.TenantID, seq, mac)
		}
	}
	if got := findings(t, e); got != "" {
		t.Errorf("the documented limit no longer holds: %s", got)
	}
}

func TestT16_ArchiveOutageAndAppendOnly(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	o := e.SignIn("a-reviewer-1")
	export(t, e)

	for _, sql := range []string{"UPDATE audit.events SET action = 'x'", "DELETE FROM audit.events", "TRUNCATE audit.events",
		"ALTER TABLE audit.events DISABLE TRIGGER ALL"} {
		if _, err := e.Svc.Trail.Archive.Exec(t.Context(), sql); err == nil {
			t.Error("the archive login may:", sql)
		}
	}
	// nor may the service's database roles change their own trail
	for _, sql := range []string{"UPDATE tg.audit_events SET action = 'x'", "DELETE FROM tg.audit_events"} {
		if _, err := e.Svc.DB.Worker.Exec(t.Context(), sql); err == nil {
			t.Error("the worker may:", sql)
		}
	}

	away := func(allow string) {
		e.Exec("ALTER DATABASE " + e.Archive.ConnConfig.Database + " ALLOW_CONNECTIONS " + allow)
		e.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + e.Archive.ConnConfig.Database + "'")
	}
	away("false")
	e.Svc.Trail.Archive.Reset()
	want(t, o.Decide(vid, "approve", 1, nil), 200) // decisions go on
	lag := func() int {
		return testenv.One[int](e, "SELECT count(*) FROM tg.alarms WHERE kind = 'audit_lag' AND cleared_at IS NULL")
	}
	if e.Svc.ExportAudit(t.Context()) == nil || lag() != 0 {
		t.Error("an outage just begun")
	}
	e.Advance(5 * time.Minute)
	if e.Svc.ExportAudit(t.Context()) == nil || lag() != 1 {
		t.Error("no alarm after 5 minutes")
	}
	away("true")
	e.Restart()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { export(t, e) })
	}
	wg.Wait()
	if lag() != 0 {
		t.Error("the alarm stays after the export caught up")
	}
	if got := findings(t, e); got != "" {
		t.Errorf("after the outage: %s", got)
	}
	conn, err := pgx.ConnectConfig(t.Context(), e.Archive.ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var archived, distinct int
	if err := conn.QueryRow(t.Context(), "SELECT count(*), count(DISTINCT event_id) FROM audit.events").Scan(&archived, &distinct); err != nil {
		t.Fatal(err)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events"); archived != n || distinct != n {
		t.Errorf("%d events, %d archived, %d different", n, archived, distinct)
	}
}
