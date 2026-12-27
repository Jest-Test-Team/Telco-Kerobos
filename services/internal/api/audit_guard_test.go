package api_test

// The exporter's own guards: a shortened archive, one that hangs, a login that could change it, and its server.

import (
	"context"
	tcp "net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func archived(e *testenv.Env, sql string) (v string) {
	e.T.Helper()
	conn, err := pgx.ConnectConfig(context.Background(), e.Archive.ConnConfig.Copy())
	if err != nil {
		e.T.Fatal(err)
	}
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(), sql).Scan(&v); err != nil {
		e.T.Fatal(err)
	}
	return v
}

// Someone who can change both databases cuts the end off the archive: the exporter must not sign the rows again.
func TestT16_AShortenedArchiveIsNotSignedAgain(t *testing.T) {
	const newest = "DELETE FROM audit.events a WHERE seq = (SELECT max(seq) FROM audit.events b WHERE b.tenant_id = a.tenant_id)"
	const fromApproval = `DELETE FROM audit.events a WHERE seq >= (SELECT seq FROM audit.events b
		WHERE b.tenant_id = a.tenant_id AND action = 'review.approved')`
	for name, alter := range map[string]func(e *testenv.Env){
		"newest entry deleted": func(e *testenv.Env) { inArchive(e, newest) },
		"archive emptied":      func(e *testenv.Env) { inArchive(e, "DELETE FROM audit.events") },
		"tail deleted and the row changed": func(e *testenv.Env) {
			inArchive(e, fromApproval)
			behind(e, "UPDATE tg.audit_events SET actor_id = 'someone_else' WHERE action = 'review.approved'")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := decidedAndArchived(t)
			alter(e)
			count := "SELECT count(*)::text FROM audit.events WHERE tenant_id = '" + e.Tenants[0].TenantID + "'"
			before := archived(e, count)
			e.Advance(time.Minute)
			e.SignIn("a-reviewer-1") // something new to export
			export(t, e)
			export(t, e)
			if after := archived(e, count); after != before {
				t.Errorf("entries went from %s to %s", before, after)
			}
			if n := testenv.One[int](e, `SELECT count(*) FROM tg.alarms WHERE kind = 'audit_truncated'
				AND tenant_id = $1 AND cleared_at IS NULL`, e.Tenants[0].TenantID); n != 1 {
				t.Errorf("%d alarms", n)
			}
		})
	}
}

// A person who has looked clears the record and the alarm; the export then goes on.
func TestT16_ClearingAShortenedArchive(t *testing.T) {
	e, _ := decidedAndArchived(t)
	inArchive(e, "DELETE FROM audit.events a WHERE seq = (SELECT max(seq) FROM audit.events b WHERE b.tenant_id = a.tenant_id)")
	export(t, e)
	e.Exec("DELETE FROM tg.audit_marks") // every tenant lost an entry here
	e.Exec("UPDATE tg.alarms SET cleared_at = tg.clock() WHERE kind = 'audit_truncated'")
	export(t, e)
	if got := findings(t, e); got != "" {
		t.Errorf("after clearing: %s", got)
	}
	// the service's roles that handle requests and sweep cannot touch the record
	for _, pool := range []*pgxpool.Pool{e.Svc.DB.App, e.Svc.DB.Worker} {
		if _, err := pool.Exec(t.Context(), "DELETE FROM tg.audit_marks"); err == nil {
			t.Error("the record can be removed by a serving role")
		}
	}
}

// An archive that accepts a connection and never answers holds up nothing else.
func TestAHangingArchiveStopsNothing(t *testing.T) {
	e := env(t)
	vid := e.Queue("", phone(1), nil)
	listener, err := tcp.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []tcp.Conn
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	pool, err := pgxpool.New(t.Context(), "postgres://nobody@"+listener.Addr().String()+"/none?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	trail := *e.Svc.Trail
	trail.Archive, trail.Limit = pool, time.Second
	e.Svc.Trail = &trail
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		listener.Close()
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
		<-stopped
		pool.Close()
	})
	e.Advance(21 * time.Minute)
	go func() { defer close(stopped); e.Svc.RunSweeper(ctx) }()
	eventually := func(what, sql string, args ...any) {
		t.Helper()
		for start := time.Now(); !testenv.One[bool](e, sql, args...); time.Sleep(200 * time.Millisecond) {
			if time.Since(start) > 40*time.Second {
				t.Fatal(what)
			}
		}
	}
	eventually("the case did not expire", "SELECT state = 'expired' FROM tg.review_cases WHERE verification_id = $1", vid)
	time.Sleep(3 * time.Second) // the first export has failed
	e.Advance(5 * time.Minute)
	eventually("no audit_lag alarm", "SELECT EXISTS (SELECT 1 FROM tg.alarms WHERE kind = 'audit_lag' AND cleared_at IS NULL)")
}

func TestAPowerfulArchiveLoginDoesNotExport(t *testing.T) {
	e := env(t)
	pool, err := pgxpool.NewWithConfig(t.Context(), e.Archive.Copy()) // the superuser
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	trail := *e.Svc.Trail
	trail.Archive = pool
	e.SignIn("a-reviewer-1")
	if trail.Export(t.Context()) == nil {
		t.Error("exported with a login that can change the archive")
	}
}

// Setup is given the archive's server alone and makes the database there.
func TestArchiveSetupUsesTheArchivesServer(t *testing.T) {
	e := env(t)
	elsewhere := e.Archive.Copy()
	elsewhere.ConnConfig.Database += "_new"
	t.Cleanup(func() { e.Exec("DROP DATABASE IF EXISTS " + elsewhere.ConnConfig.Database + " WITH (FORCE)") })
	for range 2 {
		if err := audit.Setup(t.Context(), elsewhere); err != nil {
			t.Fatal(err)
		}
	}
}
