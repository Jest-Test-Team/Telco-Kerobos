// Package testenv gives each test its own database on a real PostgreSQL 17, a controlled clock and the API.
//
// The clock: tg.clock() is the only time the schema and the service read. In a test database its body is
// replaced to return the row in tgtest.clock, which the test sets; no service role can do either. The fake
// mobile operator is handed the same time.
package testenv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/api"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/app"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testidp"
)

// Epoch is where every test clock starts.
var Epoch = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

var (
	mu       sync.Mutex // one CREATE DATABASE from the template at a time
	template string
)

const clockSQL = `
CREATE SCHEMA tgtest;
CREATE TABLE tgtest.clock (t timestamptz NOT NULL);
GRANT USAGE ON SCHEMA tgtest TO PUBLIC;
GRANT SELECT ON tgtest.clock TO PUBLIC;
CREATE OR REPLACE FUNCTION tg.clock() RETURNS timestamptz LANGUAGE sql VOLATILE AS
  'SELECT coalesce((SELECT t FROM tgtest.clock), clock_timestamp())';
`

func adminURL() (*pgxpool.Config, error) {
	url := os.Getenv("TELCOGUARD_TEST_DATABASE_URL")
	if url == "" {
		url = os.Getenv("TELCOGUARD_DATABASE_URL")
	}
	if url == "" {
		return nil, fmt.Errorf("set TELCOGUARD_TEST_DATABASE_URL to a PostgreSQL 17 (or run scripts/test.sh); database tests are not skipped")
	}
	return db.Parse(url)
}

func exec(ctx context.Context, cfg *pgxpool.Config, sql string) error {
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.PgConn().Exec(ctx, sql).ReadAll()
	return err
}

func named(admin *pgxpool.Config, name string) *pgxpool.Config {
	c := admin.Copy()
	c.ConnConfig.Database = name
	return c
}

func randomName(prefix string) string {
	b := make([]byte, 6)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// Main runs a package's tests and removes its template database.
func Main(m interface{ Run() int }) {
	code := m.Run()
	mu.Lock()
	defer mu.Unlock()
	if template != "" {
		if admin, err := adminURL(); err == nil {
			_ = exec(context.Background(), admin, "DROP DATABASE IF EXISTS "+template+" WITH (FORCE)")
		}
	}
	os.Exit(code)
}

// Empty makes a database with nothing in it, for tests of an upgrade.
func Empty(t testing.TB) *pgxpool.Config {
	t.Helper()
	admin, err := adminURL()
	if err != nil {
		t.Fatal(err)
	}
	name := randomName("tge_")
	if err := exec(context.Background(), admin, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec(context.Background(), admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	return named(admin, name)
}

// Database makes a migrated database with a clock frozen at Epoch.
func Database(t testing.TB) *pgxpool.Config {
	t.Helper()
	ctx := context.Background()
	admin, err := adminURL()
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if template == "" {
		name := randomName("tgtpl_")
		if err := exec(ctx, admin, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		cfg := named(admin, name)
		if err := db.Migrate(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if err := exec(ctx, cfg, clockSQL); err != nil {
			t.Fatal(err)
		}
		template = name
	}
	name := randomName("tgt_")
	if err := exec(ctx, admin, "CREATE DATABASE "+name+" TEMPLATE "+template); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = exec(context.Background(), admin, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = exec(context.Background(), admin, "DROP DATABASE IF EXISTS "+name+"_audit WITH (FORCE)")
	})
	cfg := named(admin, name)
	if err := audit.Setup(ctx, named(admin, name+"_audit")); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Buffer is a log sink that tests can read while the service writes.
type Buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type Env struct {
	T       testing.TB
	Admin   *pgxpool.Pool // superuser, for arranging and inspecting only
	Cfg     *config.Config
	Ring    *keys.Ring
	Svc     *core.Service
	Tenants []seed.Tenant
	Logs    *Buffer
	URL     string
	IdP     *testidp.Provider

	Archive  *pgxpool.Config // the audit archive's database, as the superuser
	database *pgxpool.Config
	stop     func()

	mu  sync.Mutex
	now time.Time
}

func (e *Env) Now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

// Set moves the database's clock and the fake operator's.
func (e *Env) Set(t time.Time) {
	e.T.Helper()
	e.mu.Lock()
	e.now = t
	e.mu.Unlock()
	e.Exec("UPDATE tgtest.clock SET t = $1", t)
}

func (e *Env) Advance(d time.Duration) { e.T.Helper(); e.Set(e.Now().Add(d)) }

func (e *Env) Exec(sql string, args ...any) {
	e.T.Helper()
	if _, err := e.Admin.Exec(context.Background(), sql, args...); err != nil {
		e.T.Fatal(err)
	}
}

// One reads a single value as the superuser.
func One[T any](e *Env, sql string, args ...any) (v T) {
	e.T.Helper()
	if err := e.Admin.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		e.T.Fatal(err)
	}
	return v
}

// Code is the newest demo message of a verification, "" when nothing was delivered.
func (e *Env) Code(verification string) string {
	e.T.Helper()
	return One[string](e, `SELECT coalesce((SELECT code FROM mock.demo_messages WHERE verification_id=$1
		ORDER BY sent_at DESC LIMIT 1), '')`, verification)
}

// New starts a service with two seeded tenants on a fresh database.
func New(t testing.TB) *Env {
	t.Helper()
	ctx := context.Background()
	cfg := Database(t)
	admin, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	e := &Env{T: t, Admin: admin, Logs: &Buffer{}}
	e.Exec("INSERT INTO tgtest.clock VALUES ($1)", Epoch)
	e.now = Epoch
	if e.Cfg, err = config.Load("../../config/demo.yaml", func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	if e.Ring, err = keys.New(Epoch); err != nil {
		t.Fatal(err)
	}
	if e.Tenants, err = seed.Run(ctx, cfg, e.Ring, "demo-a", "demo-b"); err != nil {
		t.Fatal(err)
	}
	// the message providers that tests stand in for the simulated ones need a price, or nothing is sent to them
	e.Exec(`INSERT INTO tg.prices (adapter_id, channel, country, max_cost_minor)
		SELECT a, c, k, 5 FROM unnest(ARRAY['mock-second','mock-hang']) a, unnest(ARRAY['sms','voice']) c,
		unnest(ARRAY['GB','TW']) k ON CONFLICT DO NOTHING`)
	e.IdP = Provider(t, e.Cfg, e.Now)
	if err := seed.SeedOperators(ctx, cfg, e.Cfg.OperatorSignIn.Issuer, e.Tenants); err != nil {
		t.Fatal(err)
	}
	e.database = cfg
	e.Archive = named(cfg, cfg.ConnConfig.Database+"_audit")
	e.serve()
	t.Cleanup(func() { e.stop() })
	return e
}

// serve starts a service and its API on the environment's database.
func (e *Env) serve() {
	e.T.Helper()
	pools, err := db.Open(context.Background(), e.database)
	if err != nil {
		e.T.Fatal(err)
	}
	log := slog.New(slog.NewJSONHandler(e.Logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	providers, err := app.Providers(e.Cfg, mock.Inbox(pools.App), e.Now)
	if err != nil {
		e.T.Fatal(err)
	}
	e.Svc = &core.Service{DB: pools, Keys: e.Ring, Signer: e.Ring, Issuer: e.Cfg.Issuer,
		Providers: providers, Timeouts: core.DefaultTimeouts(), Rates: core.DefaultRates(), Log: log, SignIn: e.Cfg.OperatorSignIn}
	e.Svc.Router.Now = e.Now
	archive, err := audit.Open(context.Background(), e.Archive)
	if err != nil {
		e.T.Fatal(err)
	}
	e.Svc.Trail = app.Trail(pools, archive, e.Ring)
	server := httptest.NewServer((&api.API{Core: e.Svc, Log: log, TrustedProxies: e.Cfg.Proxies()}).Handler()) // binds 127.0.0.1
	e.URL = server.URL
	e.stop = func() {
		server.Close()
		pools.Close()
		archive.Close()
	}
}

// Restart replaces the service with a new one on the same database and keys: whatever the old one held in memory is
// gone.
func (e *Env) Restart() {
	e.T.Helper()
	e.stop()
	e.serve()
}
