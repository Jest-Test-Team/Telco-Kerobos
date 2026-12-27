package api_test

// T08: two tenants use identical identifiers all the way through. Each reaches its own records; reaching for the
// other's discloses nothing and changes none of its records, sends or evidence.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// tenantTables are all tables that hold a tenant's rows.
func tenantTables(e *testenv.Env) []string {
	e.T.Helper()
	return testenv.One[[]string](e, `SELECT array_agg(format('%I.%I', table_schema, table_name) ORDER BY 1)
		FROM information_schema.columns c JOIN information_schema.tables t USING (table_schema, table_name)
		WHERE column_name = 'tenant_id' AND table_schema IN ('tg','mock') AND table_type = 'BASE TABLE'`)
}

// records is every row of one tenant, its request-rate bucket aside: its own requests move that.
func records(e *testenv.Env, tenant string) string {
	e.T.Helper()
	var all strings.Builder
	for _, table := range tenantTables(e) {
		if table == "tg.rate_buckets" {
			continue
		}
		fmt.Fprintf(&all, "%s %s\n", table, testenv.One[string](e,
			"SELECT coalesce(string_agg(x::text, ';' ORDER BY x::text), '') FROM "+table+" x WHERE tenant_id = $1", tenant))
	}
	return all.String()
}

type own struct {
	key, vid, token string
	answers         map[string]string // idempotency key -> stored answer
}

func TestT08_IdenticalIdentifiersStayApart(t *testing.T) {
	e := env(t)
	number := phone(80)
	var tenants [2]own
	for i := range tenants {
		o := &tenants[i]
		o.key, o.answers = e.Tenants[i].Keys[0].Key, map[string]string{}
		// the same request twice with the same idempotency key, for every step
		step := func(idem string, status int, q testenv.Request) testenv.Response {
			t.Helper()
			q.Key, q.Idem = o.key, idem
			first := e.Do(q)
			want(t, first, status)
			again := e.Do(q)
			want(t, again, status)
			if string(first.Raw) != string(again.Raw) || first.Header.Get("Idempotent-Replayed") != "" ||
				again.Header.Get("Idempotent-Replayed") != "true" {
				t.Errorf("tenant %d, %s: %s then %s", i, idem, first.Raw, again.Raw)
			}
			o.answers[idem] = string(first.Raw)
			return first
		}
		// limits are per tenant: the second tenant's send of the same number at the same instant goes out
		start := step("same_key_start_001", 201, testenv.Request{Method: "POST", Path: "/v1/verifications",
			Body: testenv.StartBody(number, sms, nil)})
		o.vid = start.String("verification_id")
		path := "/v1/verifications/" + o.vid
		step("same_key_send_0001", 200, testenv.Request{Method: "POST", Path: path + "/code",
			Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}})
		step("same_key_submit_01", 200, testenv.Request{Method: "POST", Path: path + "/otp",
			Binding: testenv.Binding("browser"), Body: map[string]any{"code": e.Code(o.vid), "end_user_ip": testenv.IP}})
		issued := step("same_key_issue_001", 201, testenv.Request{Method: "POST", Path: path + "/evidence",
			Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}})
		o.token = toJSON(issued.Body["evidence"])
		step("same_key_check_001", 200, testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
			Body: map[string]any{"phone_number": number, "purpose": "login"}})
	}
	for idem, answer := range tenants[0].answers {
		if idem != "same_key_check_001" && tenants[1].answers[idem] == answer {
			t.Errorf("%s: one stored answer for both tenants", idem)
		}
	}
	a, b := tenants[0], tenants[1]
	idA := e.Tenants[0].TenantID
	before := records(e, idA)
	// B reaches for A's verification on every route that takes an id
	path := "/v1/verifications/" + a.vid
	foreign := []testenv.Request{
		{Method: "GET", Path: path, Binding: testenv.Binding("browser")},
		{Method: "GET", Path: path + "/result"},
		{Method: "POST", Path: path + "/code", Idem: "same_key_send_0002", Binding: testenv.Binding("browser"),
			Body: map[string]any{"channel": "sms"}},
		{Method: "POST", Path: path + "/otp", Idem: "same_key_submit_02", Binding: testenv.Binding("browser"),
			Body: map[string]any{"code": "123456", "end_user_ip": testenv.IP}},
		{Method: "POST", Path: path + "/evidence", Idem: "same_key_issue_002",
			Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}},
		{Method: "GET", Path: "/v1/demo/inbox?verification_id=" + a.vid},
	}
	missing := strings.Replace(a.vid, a.vid[len(a.vid)-6:], "zzzzzz", 1)
	for _, q := range foreign {
		q.Key = b.key
		got := e.Do(q)
		// exactly as for an id that exists nowhere
		q.Path = strings.Replace(q.Path, a.vid, missing, 1)
		if q.Idem != "" {
			q.Idem += "x"
		}
		none := e.Do(q)
		delete(got.Body, "request_id")
		delete(none.Body, "request_id")
		if got.Status != none.Status || toJSON(got.Body) != toJSON(none.Body) {
			t.Errorf("%s %s: %d %s, but %d %s for no such id", q.Method, q.Path, got.Status, got.Raw, none.Status, none.Raw)
		}
		if got.Status != 404 && !strings.Contains(q.Path, "inbox") {
			t.Errorf("%s %s: %d", q.Method, q.Path, got.Status)
		}
		if strings.Contains(string(got.Raw), `"code":"`) && strings.Contains(q.Path, "inbox") && got.Status == 200 {
			t.Errorf("another tenant's inbox: %s", got.Raw)
		}
	}
	// B redeems A's evidence: not accepted, and A's stays unconsumed
	token := e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + a.vid + "/result", Key: a.key})
	want(t, token, 200)
	issuedA := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + a.vid + "/evidence", Key: a.key,
		Idem: "same_key_issue_001", Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}})
	want(t, issuedA, 201)
	verify := testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true,
		Body: testenv.VerifyBody(issuedA.Body["evidence"]), Key: b.key}
	if r := e.Do(verify); r.Body["valid"] == true {
		t.Errorf("another tenant's evidence: %s", r.Raw)
	}
	if after := records(e, idA); after != before {
		t.Errorf("tenant A changed:\n%s\n---\n%s", before, after)
	}
	verify.Key = a.key
	want(t, e.Do(verify), 200, "valid", "true")
}

func TestT08_CountersAreATenantsOwn(t *testing.T) {
	e := env(t)
	// the global cap may not be below the tenants' caps together
	e.Exec("UPDATE tg.budgets SET daily_cap_minor=10000000 WHERE budget_id='*'")
	budget(e, 1_000_000, 50)
	number := phone(81)
	a := someone(1)
	code := codeFor(e, 81, a)
	code.incorrect(e, 4)
	code.exhaust(e, time.Hour)
	// the other tenant has the same number, actor and address and none of the cooldown, share or wait
	other := e.Tenants[1].Keys[0].Key
	r := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Key: other, Body: testenv.StartBody(number, sms,
		map[string]any{"initiator_ref": a.initiator, "session_binding": testenv.Binding(a.session), "end_user_ip": a.ip})})
	want(t, r, 201)
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + r.String("verification_id") + "/code",
		Key: other, Binding: testenv.Binding(a.session), Body: map[string]any{"channel": "sms"}}), 200)
	// a kill switch and an exhausted budget of one stop only that one
	e.Exec("UPDATE tg.budgets SET kill_switch = true WHERE budget_id = $1", e.Tenants[0].TenantID)
	want(t, sendNew(e, 82, someone(2)), 503, "code", "service_unavailable")
}

// Every table with a tenant's rows is closed to a request of another tenant, also below the API.
func TestT08_RowSecurityOnEveryTable(t *testing.T) {
	e := env(t)
	ctx := context.Background()
	vid := e.Verified(phone(83))
	e.Issue(vid, testenv.Nonce)
	want(t, simCheck(e, 84), 200)
	idA, idB := e.Tenants[0].TenantID, e.Tenants[1].TenantID
	open := testenv.One[[]string](e, `SELECT coalesce(array_agg(c.relname ORDER BY 1), '{}') FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id'
		WHERE n.nspname IN ('tg','mock') AND c.relkind IN ('r','p') AND NOT c.relispartition AND NOT c.relrowsecurity
		AND has_table_privilege('tg_app', c.oid, 'SELECT, INSERT, UPDATE, DELETE')`)
	if len(open) != 0 {
		t.Errorf("tables a request can reach without row security: %v", open)
	}
	before := records(e, idA)
	for _, tenant := range []string{"", idB} {
		for _, table := range tenantTables(e) {
			if !testenv.One[bool](e, "SELECT has_table_privilege('tg_app', $1, 'SELECT')", table) {
				continue
			}
			tx, err := e.Svc.DB.App.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE tenant_id = $1", idA).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("%q sees %d rows of another tenant in %s", tenant, n, table)
			}
			_ = tx.Rollback(ctx)
		}
	}
	// the functions that run above row security take the tenant from the request, not from the arguments
	for _, call := range []string{
		"SELECT tg.submit_code($1, '\\x00', NULL, NULL, NULL, 5)",
		"SELECT tg.queue_review($1)",
		"SELECT tg.decide_review($1, 'op', true, 1, 'other')",
	} {
		err := pgx.BeginFunc(ctx, e.Svc.DB.App, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", idB); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, call, vid)
			return err
		})
		if err != nil {
			t.Logf("%s: %v", call, err)
		}
	}
	if after := records(e, idA); after != before {
		t.Errorf("tenant A changed:\n%s\n---\n%s", before, after)
	}
}
