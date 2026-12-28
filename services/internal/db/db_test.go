package db_test

import (
	"os"
	"strings"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

func TestMigrationIsTheSchemaOfTheDesign(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/postgres.md")
	if err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("migrations/0001_schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, after, _ := strings.Cut(string(doc), "## 2. Schema")
	_, after, _ = strings.Cut(after, "```sql\n")
	sql, _, _ := strings.Cut(after, "\n```\n")
	if strings.TrimSpace(sql) != strings.TrimSpace(string(migration)) {
		t.Error("docs/postgres.md section 2 and migrations/0001_schema.sql differ")
	}
}

func TestOnlyALoopbackDatabase(t *testing.T) {
	for url, ok := range map[string]bool{
		"postgres://u@127.0.0.1:55432/d":          true,
		"postgres://u@localhost/d":                true,
		"postgres://u@[::1]:5432/d":               true,
		"postgres://u@db.example.com/d":           false,
		"postgres://u@192.0.2.1/d":                false,
		"postgres://u@127.0.0.1,db.example.com/d": false,
		"host=10.0.0.8 user=u dbname=d":           false,
		"":                                        false,
	} {
		if _, err := db.Parse(url); (err == nil) != ok {
			t.Errorf("%q: %v", url, err)
		}
	}
}

func TestTheServiceRolesCannotSkipTheRules(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	e.Verified("+447700900800")
	app := e.Svc.DB.App
	var session string
	var super bool
	if err := app.QueryRow(t.Context(), "SELECT session_user, (SELECT rolsuper FROM pg_roles WHERE rolname=session_user)").
		Scan(&session, &super); err != nil || session != db.AppLogin || super {
		t.Fatalf("%q %v %v", session, super, err)
	}
	for _, table := range []string{"verifications", "subscribers", "code_sends", "evidence_issues"} {
		var n int
		if err := app.QueryRow(t.Context(), "SELECT count(*) FROM tg."+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s without a tenant: %d rows, %v", table, n, err)
		}
	}
	for _, sql := range []string{
		"SELECT * FROM tg.api_keys",
		"UPDATE tg.budgets SET kill_switch = false",
		"UPDATE tg.policies SET unknown_outcome = 'deny'",
		"DELETE FROM tg.audit_events",
		"DELETE FROM tg.cooldowns",
		"UPDATE tg.subscribers SET sim_swap_until = NULL",
		"UPDATE tg.code_sends SET failed_attempts = 0",
		"CREATE OR REPLACE FUNCTION tg.clock() RETURNS timestamptz LANGUAGE sql AS 'SELECT now()'",
		"UPDATE tgtest.clock SET t = now()",
		"SET ROLE tg_owner",
		"SET ROLE tg_worker",
	} {
		if _, err := app.Exec(t.Context(), sql); err == nil {
			t.Errorf("allowed: %s", sql)
		}
	}
	if _, err := e.Svc.DB.Worker.Exec(t.Context(), "SELECT * FROM tg.api_keys"); err == nil {
		t.Error("the worker reads api keys")
	}
}

func TestMigrateTwice(t *testing.T) {
	t.Parallel()
	cfg := testenv.Database(t)
	if err := db.Migrate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

// The simulated message adapter's login can put a message in the mock inbox and nothing else: it reads no table,
// changes nothing, and runs no function of the service beyond the two that the insert needs.
func TestTheDeliveryLoginCanOnlyAddToTheInbox(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	list := func(sql string) string {
		t.Helper()
		return testenv.One[string](e, "SELECT coalesce(string_agg(x, ', ' ORDER BY x), '') FROM ("+sql+") q(x)")
	}
	const role = "'telcoguard_delivery'"
	functions := list(`SELECT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
		WHERE n.nspname='tg' AND p.prorettype <> 'trigger'::regtype AND has_function_privilege(` + role + `, p.oid, 'EXECUTE')`)
	if functions != "clock, current_tenant" {
		t.Error("functions:", functions)
	}
	tables := `FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname IN ('tg','mock','public') AND c.relkind IN ('r','p','v','m') AND has_schema_privilege(` + role + `, n.oid, 'USAGE')`
	if got := list(`SELECT n.nspname || '.' || c.relname ` + tables + ` AND has_any_column_privilege(` + role + `, c.oid, 'SELECT')`); got != "" {
		t.Error("may read:", got)
	}
	if got := list(`SELECT n.nspname || '.' || c.relname ` + tables + ` AND has_table_privilege(` + role +
		`, c.oid, 'UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER')`); got != "" {
		t.Error("may change:", got)
	}
	if got := list(`SELECT n.nspname || '.' || c.relname ` + tables + ` AND has_any_column_privilege(` + role + `, c.oid, 'INSERT')`); got !=
		"mock.demo_messages" {
		t.Error("may add to:", got)
	}
}
