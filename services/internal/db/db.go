// Package db holds the schema, the migration and the connections. The service only ever logs in as a
// restricted role; the URL in TELCOGUARD_DATABASE_URL is the administrator's, used by the CLI.
package db

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
)

//go:embed migrations/0001_schema.sql
var Schema string

//go:embed migrations/0002_session_touch.sql
var sessionTouch string

//go:embed migrations/0003_keys.sql
var keyRecords string

//go:embed migrations/0004_mock_delivery.sql
var mockDelivery string

//go:embed migrations/0005_send_adapters.sql
var sendAdapters string

//go:embed migrations/0006_code_attempts.sql
var codeAttempts string

//go:embed migrations/0007_delivery_reports.sql
var deliveryReports string

//go:embed migrations/0008_restore_hold.sql
var restoreHold string

// migrations are applied in order, each once; the position is the version, from 1.
var migrations = []string{Schema + `
RESET ROLE;
CREATE TABLE public.tg_schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
`, sessionTouch, keyRecords, mockDelivery, sendAdapters, codeAttempts, deliveryReports, restoreHold}

const (
	AppLogin    = "telcoguard_app"
	WorkerLogin = "telcoguard_worker"
	ReaderLogin = "telcoguard_archiver" // reads the audit trail for export, nothing else
	// DeliveryLogin is the simulated message adapter's: it may only add to the mock inbox.
	DeliveryLogin = "telcoguard_delivery"
)

// Parse reads a connection URL and refuses a database that is not on this machine.
func Parse(conn string) (*pgxpool.Config, error) {
	if conn == "" {
		return nil, errors.New("TELCOGUARD_DATABASE_URL is not set")
	}
	cfg, err := pgxpool.ParseConfig(conn)
	if err != nil {
		return nil, errors.New("TELCOGUARD_DATABASE_URL is not a valid connection string")
	}
	hosts := []string{cfg.ConnConfig.Host}
	for _, f := range cfg.ConnConfig.Fallbacks {
		hosts = append(hosts, f.Host)
	}
	for _, h := range hosts {
		if strings.HasPrefix(h, "/") { // unix socket
			continue
		}
		if err := config.Loopback(h + ":0"); err != nil && config.Loopback("["+h+"]:0") != nil {
			return nil, fmt.Errorf("refusing to start: database host is not loopback: %w", err)
		}
	}
	return cfg, nil
}

// LoginPassword derives the restricted logins' passwords from the administrator's, so that nothing has to be
// stored and two processes always agree.
func LoginPassword(admin *pgxpool.Config, role string) string {
	m := hmac.New(sha256.New, []byte("telcoguard-login:"+admin.ConnConfig.Password))
	m.Write([]byte(role))
	return hex.EncodeToString(m.Sum(nil))
}

// DeliveryURL is the connection string of the mock inbox login, on the database admin names.
func DeliveryURL(admin *pgxpool.Config) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(DeliveryLogin, LoginPassword(admin, DeliveryLogin)),
		Path: "/" + admin.ConnConfig.Database}
	q := url.Values{"sslmode": {"disable"}}
	port := strconv.Itoa(int(admin.ConnConfig.Port))
	if h := admin.ConnConfig.Host; strings.HasPrefix(h, "/") {
		q.Set("host", h)
		q.Set("port", port)
	} else {
		u.Host = net.JoinHostPort(h, port)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Migrate applies the schema once and makes sure the two login roles exist.
func Migrate(ctx context.Context, admin *pgxpool.Config) error {
	conn, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	// one migration of this database at a time
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext('telcoguard-migrate'))"); err != nil {
		return err
	}
	version, err := schemaVersion(ctx, conn)
	if err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		// one simple-protocol message is one transaction: all of it or none
		script := migrations[i] + fmt.Sprintf("\nINSERT INTO public.tg_schema_migrations (version) VALUES (%d);", i+1)
		if _, err := conn.PgConn().Exec(ctx, script).ReadAll(); err != nil {
			return fmt.Errorf("migration %04d: %w", i+1, err)
		}
	}
	for _, l := range []struct{ login, group, extra string }{
		{AppLogin, "tg_app", ""},
		{WorkerLogin, "tg_worker", "ALTER ROLE " + WorkerLogin + " SET role = 'tg_worker';"},
		{ReaderLogin, "tg_archiver", "ALTER ROLE " + ReaderLogin + " SET role = 'tg_archiver';"},
		{DeliveryLogin, "tg_mock_delivery", ""},
	} {
		sql := fmt.Sprintf(`DO $$ BEGIN
  BEGIN CREATE ROLE %[1]s LOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END;
END $$;
ALTER ROLE %[1]s LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS PASSWORD '%[2]s';
GRANT %[3]s TO %[1]s;
%[4]s`, l.login, LoginPassword(admin, l.login), l.group, l.extra)
		// role rows are cluster-wide: retry when another database is being migrated at the same moment
		for attempt := 0; ; attempt++ {
			_, err = conn.PgConn().Exec(ctx, sql).ReadAll()
			if err == nil {
				break
			}
			if attempt == 20 {
				return fmt.Errorf("login role %s: %w", l.login, err)
			}
			time.Sleep(time.Duration(10*(attempt+1)) * time.Millisecond)
		}
	}
	return nil
}

// schemaVersion is the newest migration that has been applied, 0 for an empty database.
func schemaVersion(ctx context.Context, conn *pgx.Conn) (version int, err error) {
	var applied bool
	if err := conn.QueryRow(ctx, "SELECT to_regclass('public.tg_schema_migrations') IS NOT NULL").Scan(&applied); err != nil {
		return 0, err
	}
	if applied {
		err = conn.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM public.tg_schema_migrations").Scan(&version)
	}
	return version, err
}

// Pools are the service's connections: requests (row-level security), dispatcher and sweeper, and the reader of
// the audit trail.
type Pools struct{ App, Worker, Reader *pgxpool.Pool }

func (p Pools) Close() {
	p.App.Close()
	p.Worker.Close()
	p.Reader.Close()
}

// Open logs in as the restricted roles and fails if either has more power than it should.
func Open(ctx context.Context, admin *pgxpool.Config) (Pools, error) {
	open := func(login, want string) (*pgxpool.Pool, error) {
		cfg := admin.Copy()
		cfg.ConnConfig.User, cfg.ConnConfig.Password = login, LoginPassword(admin, login)
		if cfg.MaxConns < 10 {
			cfg.MaxConns = 10
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return nil, err
		}
		var session string
		var super, owner bool
		err = pool.QueryRow(ctx, `SELECT session_user, r.rolsuper, pg_has_role(session_user, 'tg_owner', 'MEMBER')
			FROM pg_roles r WHERE r.rolname = session_user`).Scan(&session, &super, &owner)
		if err == nil && (session != want || super || owner) {
			err = fmt.Errorf("connected as %q, which is not the restricted role %q", session, want)
		}
		if err == nil {
			_, err = pool.Exec(ctx, "SELECT tg.clock()")
		}
		if err == nil {
			var version int
			err = pool.QueryRow(ctx, "SELECT coalesce(max(version), 0) FROM public.tg_schema_migrations").Scan(&version)
			if err == nil && version < len(migrations) {
				err = fmt.Errorf("the schema is at version %d and this build needs %d", version, len(migrations))
			}
		}
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("database login %s (has migrate run?): %w", login, err)
		}
		return pool, nil
	}
	app, err := open(AppLogin, AppLogin)
	if err != nil {
		return Pools{}, err
	}
	worker, err := open(WorkerLogin, WorkerLogin)
	if err != nil {
		app.Close()
		return Pools{}, err
	}
	reader, err := open(ReaderLogin, ReaderLogin)
	if err != nil {
		app.Close()
		worker.Close()
		return Pools{}, err
	}
	return Pools{app, worker, reader}, nil
}

// InTenant runs fn in a transaction scoped to one tenant, retrying deadlocks and serialisation failures
// (postgres.md §5.7). fn must have no effect outside the database.
func InTenant(ctx context.Context, pool *pgxpool.Pool, tenant string, fn func(pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
				return err
			}
			return fn(tx)
		})
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || (pe.Code != "40P01" && pe.Code != "40001") {
			return err
		}
	}
	return err
}

// CheckCaps fails when the global spend cap is missing or lower than the tenant caps together. The database
// refuses a change that would make it so (trigger budgets_global_covers); this catches one made around it.
func CheckCaps(ctx context.Context, pool *pgxpool.Pool) error {
	var global *int64
	var tenants int64
	if err := pool.QueryRow(ctx, `SELECT max(daily_cap_minor) FILTER (WHERE budget_id = '*'),
		coalesce(sum(daily_cap_minor) FILTER (WHERE budget_id <> '*'), 0)::bigint FROM tg.budgets`).Scan(&global, &tenants); err != nil {
		return err
	}
	if tenants > 0 && (global == nil || *global < tenants) {
		return errors.New("the global spend cap is lower than the tenant caps together")
	}
	return nil
}

// Safe describes an error for the log without any value it may carry.
func Safe(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return "postgres " + pe.Code + " " + pe.ConstraintName
	}
	return fmt.Sprintf("%T", err)
}
