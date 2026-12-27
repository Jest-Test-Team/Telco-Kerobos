// Package audit copies the audit trail to an archive in another database and checks the two against each other
// (architecture R16, postgres.md §10).
//
// The archive holds one chain per tenant: every entry carries its place and a MAC over itself and the entry before,
// with a key that is in neither database. The archive login may only add and read.
//
// What is found: a row changed or removed on either side, a row slipped into the database behind the exporter, a
// review case decided without its event. What is not: a change made before the row was exported, the same newest
// entries removed from both sides, a row that the service or a database administrator inserts in the ordinary way,
// and anything done by someone who holds the MAC key as well as the archive.
package audit

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

const writerLogin = "telcoguard_archive"

// late is how long after its own time a row may still reach the archive unremarked: identity values are assigned
// out of commit order.
const late = 5 * time.Minute

// Where is the archive's connection, as an administrator: TELCOGUARD_ARCHIVE_DATABASE_URL, or a database beside
// the service's own, named after it.
func Where(admin *pgxpool.Config) (*pgxpool.Config, error) {
	if url := os.Getenv("TELCOGUARD_ARCHIVE_DATABASE_URL"); url != "" {
		return db.Parse(url)
	}
	c := admin.Copy()
	c.ConnConfig.Database += "_audit"
	return c, nil
}

const schema = `
CREATE SCHEMA IF NOT EXISTS audit;
CREATE TABLE IF NOT EXISTS audit.events (
  tenant_id    text NOT NULL,
  seq          bigint NOT NULL,
  event_id     bigint NOT NULL,
  occurred_at  timestamptz NOT NULL,
  actor_type   text NOT NULL,
  actor_id     text NOT NULL,
  action       text NOT NULL,
  target_id    text NOT NULL,
  case_version int,
  detail       text NOT NULL,
  mac          bytea NOT NULL,
  PRIMARY KEY (tenant_id, seq),
  UNIQUE (tenant_id, event_id, occurred_at)
);
CREATE OR REPLACE FUNCTION audit.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'the audit archive is append-only' USING ERRCODE = 'insufficient_privilege';
END $$;
CREATE OR REPLACE TRIGGER no_change BEFORE UPDATE OR DELETE ON audit.events
  FOR EACH ROW EXECUTE FUNCTION audit.append_only();
CREATE OR REPLACE TRIGGER no_truncate BEFORE TRUNCATE ON audit.events EXECUTE FUNCTION audit.append_only();
DO $$ BEGIN
  BEGIN CREATE ROLE ` + writerLogin + ` LOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END;
END $$;
GRANT USAGE ON SCHEMA audit TO ` + writerLogin + `;
GRANT SELECT, INSERT ON audit.events TO ` + writerLogin + `;
`

// Setup creates the archive database, its table and the login that may only add and read. It can be run again.
func Setup(ctx context.Context, admin, archive *pgxpool.Config) error {
	server, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer server.Close(ctx)
	var pe *pgconn.PgError
	_, err = server.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{archive.ConnConfig.Database}.Sanitize())
	if err != nil && !(errors.As(err, &pe) && pe.Code == "42P04") { // already there
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, archive.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	sql := schema + fmt.Sprintf("ALTER ROLE %s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD '%s';",
		writerLogin, db.LoginPassword(archive, writerLogin))
	// role rows are cluster-wide: retry when another database is being set up at the same moment
	for attempt := 0; ; attempt++ {
		if _, err = conn.PgConn().Exec(ctx, sql).ReadAll(); err == nil || attempt == 20 {
			return err
		}
		time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
	}
}

// Open logs in to the archive as the login that may only add and read. When the archive cannot be reached it
// returns the pool with the error: decisions do not wait for the archive, and the export retries.
func Open(ctx context.Context, archive *pgxpool.Config) (*pgxpool.Pool, error) {
	c := archive.Copy()
	c.ConnConfig.User, c.ConnConfig.Password = writerLogin, db.LoginPassword(archive, writerLogin)
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	var powerful bool
	err = pool.QueryRow(ctx, `SELECT session_user <> $1 OR has_table_privilege('audit.events', 'UPDATE, DELETE, TRUNCATE')`,
		writerLogin).Scan(&powerful)
	if err != nil {
		return pool, fmt.Errorf("audit archive (has migrate run?): %w", err)
	}
	if powerful {
		pool.Close()
		return nil, errors.New("audit archive: the login can change the archive")
	}
	return pool, nil
}

// Trail is the audit trail and its archive.
type Trail struct {
	Source  *pgxpool.Pool // reads audit_events (tg_archiver)
	Cases   *pgxpool.Pool // reads review cases (tg_worker)
	Archive *pgxpool.Pool
	MAC     func(purpose string, parts ...string) []byte
}

type event struct {
	Tenant, ActorType, ActorID, Action, Target, Detail string
	ID                                                 int64
	At                                                 time.Time
	Version                                            *int
}

const columns = "tenant_id, event_id, occurred_at, actor_type, actor_id, action, target_id, case_version, detail::text"

func (e *event) fields() []any {
	return []any{&e.Tenant, &e.ID, &e.At, &e.ActorType, &e.ActorID, &e.Action, &e.Target, &e.Version, &e.Detail}
}

type key struct {
	id int64
	at int64
}

func (e *event) key() key { return key{e.ID, e.At.UnixMicro()} }

func (e *event) parts() []string {
	version := ""
	if e.Version != nil {
		version = strconv.Itoa(*e.Version)
	}
	return []string{e.Tenant, strconv.FormatInt(e.ID, 10), strconv.FormatInt(e.At.UnixMicro(), 10), e.ActorType, e.ActorID,
		e.Action, e.Target, version, e.Detail}
}

func (t *Trail) link(previous []byte, seq int64, e *event) []byte {
	return t.MAC("audit-chain", append([]string{hex.EncodeToString(previous), strconv.FormatInt(seq, 10)}, e.parts()...)...)
}

// newest is the time of the newest archived event, the mark behind which nothing new may appear.
func newest(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (at time.Time, err error) {
	var found *time.Time
	if err = q.QueryRow(ctx, "SELECT max(occurred_at) FROM audit.events").Scan(&found); err == nil && found != nil {
		at = *found
	}
	return at, err
}

func events(ctx context.Context, pool interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, sql string, args ...any) ([]event, error) {
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (e event, err error) {
		err = r.Scan(e.fields()...)
		return e, err
	})
}

// Export appends what is new, one process at a time. A row older than the mark by more than the trailing window is
// left out on purpose, and Verify reports it.
func (t *Trail) Export(ctx context.Context) error {
	return pgx.BeginFunc(ctx, t.Archive, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('audit-export'))"); err != nil {
			return err
		}
		mark, err := newest(ctx, tx)
		if err != nil {
			return err
		}
		since := time.Time{}
		if !mark.IsZero() {
			since = mark.Add(-late)
		}
		old, err := events(ctx, tx, "SELECT "+strings.Replace(columns, "::text", "", 1)+" FROM audit.events WHERE occurred_at >= $1", since)
		if err != nil {
			return err
		}
		archived := map[key]bool{}
		for _, e := range old {
			archived[e.key()] = true
		}
		fresh, err := events(ctx, t.Source, "SELECT "+columns+` FROM tg.audit_events WHERE occurred_at >= $1
			ORDER BY occurred_at, event_id`, since)
		if err != nil {
			return err
		}
		type head struct {
			seq int64
			mac []byte
		}
		heads := map[string]*head{}
		for _, e := range fresh {
			if archived[e.key()] {
				continue
			}
			h := heads[e.Tenant]
			if h == nil {
				h = &head{}
				err := tx.QueryRow(ctx, "SELECT seq, mac FROM audit.events WHERE tenant_id=$1 ORDER BY seq DESC LIMIT 1",
					e.Tenant).Scan(&h.seq, &h.mac)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				heads[e.Tenant] = h
			}
			h.seq, h.mac = h.seq+1, t.link(h.mac, h.seq+1, &e)
			if _, err := tx.Exec(ctx, `INSERT INTO audit.events (tenant_id, event_id, occurred_at, actor_type, actor_id,
				action, target_id, case_version, detail, seq, mac) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
				e.Tenant, e.ID, e.At, e.ActorType, e.ActorID, e.Action, e.Target, e.Version, e.Detail, h.seq, h.mac); err != nil {
				return err
			}
		}
		return nil
	})
}

// Finding is one thing that does not agree. Kind is changed, removed, unarchived, chain or case_without_event.
type Finding struct {
	Tenant, Kind, Ref string
}

// Verify compares the trail with the archive and the review cases with the trail.
func (t *Trail) Verify(ctx context.Context) ([]Finding, error) {
	rows, err := t.Archive.Query(ctx, "SELECT DISTINCT tenant_id FROM audit.events")
	if err != nil {
		return nil, err
	}
	tenants, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if rows, err = t.Source.Query(ctx, "SELECT DISTINCT tenant_id FROM tg.audit_events"); err != nil {
		return nil, err
	}
	more, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	tenants = append(tenants, more...)
	slices.Sort(tenants)
	mark, err := newest(ctx, t.Archive)
	if err != nil {
		return nil, err
	}
	var found []Finding
	for _, tenant := range slices.Compact(tenants) {
		// ponytail: one tenant's whole trail in memory; page by sequence when a tenant outgrows that
		type entry struct {
			event
			seq int64
			mac []byte
		}
		rows, err := t.Archive.Query(ctx, "SELECT "+strings.Replace(columns, "::text", "", 1)+
			", seq, mac FROM audit.events WHERE tenant_id=$1 ORDER BY seq", tenant)
		if err != nil {
			return nil, err
		}
		archive, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x entry, err error) {
			err = r.Scan(append(x.fields(), &x.seq, &x.mac)...)
			return x, err
		})
		if err != nil {
			return nil, err
		}
		source, err := events(ctx, t.Source, "SELECT "+columns+" FROM tg.audit_events WHERE tenant_id=$1", tenant)
		if err != nil {
			return nil, err
		}
		here := map[key]*event{}
		for i := range source {
			here[source[i].key()] = &source[i]
		}
		add := func(kind string, e *event) {
			found = append(found, Finding{tenant, kind, fmt.Sprintf("event %d", e.ID)})
		}
		var previous []byte
		for i, a := range archive {
			// each entry is judged against the one before it as stored, so one bad entry is one finding
			if a.seq != int64(i+1) && (i == 0 || a.seq != archive[i-1].seq+1) ||
				!hmac.Equal(a.mac, t.link(previous, a.seq, &a.event)) {
				add("chain", &a.event)
			}
			previous = a.mac
			switch s := here[a.key()]; {
			case s == nil:
				add("removed", &a.event)
			case !slices.Equal(s.parts(), a.parts()):
				add("changed", &a.event)
			}
			delete(here, a.key())
		}
		for _, s := range here {
			if s.At.Before(mark.Add(-late)) {
				add("unarchived", s)
			}
		}
	}
	rows, err = t.Cases.Query(ctx, `SELECT c.tenant_id, c.verification_id FROM tg.review_cases c WHERE NOT EXISTS (
		SELECT 1 FROM tg.audit_events a WHERE a.tenant_id = c.tenant_id AND a.target_id = c.verification_id
		AND a.case_version = c.version AND a.action = CASE c.state WHEN 'pending' THEN 'review.queued'
		WHEN 'closed' THEN 'review.closed_sim_swap' ELSE 'review.' || c.state END)`)
	if err != nil {
		return nil, err
	}
	var f Finding
	f.Kind = "case_without_event"
	_, err = pgx.ForEachRow(rows, []any{&f.Tenant, &f.Ref}, func() error {
		found = append(found, f)
		return nil
	})
	return found, err
}

// Alarm opens one alarm per tenant and kind. An integrity alarm stays open until a person closes it.
func (t *Trail) Alarm(ctx context.Context, tenant, kind string) error {
	_, err := t.Cases.Exec(ctx, `INSERT INTO tg.alarms (tenant_id, kind) VALUES ($1,$2)
		ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO UPDATE SET last_at = tg.clock()`, tenant, kind)
	return err
}

// Check verifies and raises an alarm for everything found.
func (t *Trail) Check(ctx context.Context) ([]Finding, error) {
	found, err := t.Verify(ctx)
	for _, f := range found {
		if err == nil {
			err = t.Alarm(ctx, f.Tenant, "audit_"+f.Kind)
		}
	}
	return found, err
}
