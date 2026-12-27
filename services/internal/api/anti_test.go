package api_test

// T07: a number TelcoGuard has seen answers like one it has not, and nothing stored lets numbers be looked up or
// correlated outside their scope. The timing comparison is in internal/load.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// journey is everything a tenant can see of one number, without what differs between any two requests.
func journey(e *testenv.Env, number int, a actor) []string {
	e.T.Helper()
	var out []string
	keep := func(r testenv.Response) {
		for _, k := range []string{"verification_id", "support_reference", "phone_masked", "request_id", "evidence_blocked_at"} {
			delete(r.Body, k)
		}
		out = append(out, strings.TrimSpace(toJSON(r.Body)))
	}
	start := startAs(e, number, a)
	vid := start.String("verification_id")
	keep(start)
	keep(sendAs(e, vid, a))
	keep(e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + vid, Binding: testenv.Binding(a.session)}))
	keep(sendAs(e, vid, a))
	code := e.Code(vid)
	keep(submitAs(e, vid, a, wrong(code)))
	keep(submitAs(e, vid, a, code))
	keep(simCheck(e, number))
	return out
}

func TestT07_KnownAndUnknownNumbersAnswerAlike(t *testing.T) {
	e := env(t)
	// numbers 1 to 3 have a past: verified, only guessed at, only checked for a SIM swap
	journey(e, 1, someone(1))
	code := codeFor(e, 2, someone(2))
	code.incorrect(e, 4)
	want(t, simCheck(e, 3), 200)
	e.Advance(26 * time.Hour)
	unknown := journey(e, 50, someone(50))
	for _, known := range []int{1, 2, 3} {
		got := journey(e, known, someone(50+known))
		for i := range unknown {
			if got[i] != unknown[i] {
				t.Errorf("number %d, step %d:\nknown   %s\nunknown %s", known, i, got[i], unknown[i])
			}
		}
	}
}

func TestT07_NonMobileAndPremiumNumbersAreRefused(t *testing.T) {
	e := env(t)
	// Ofcom ranges reserved for drama: a London landline and a freephone number; and a premium range
	for _, number := range []string{"+442079460123", "+448081570123", "+449098790123"} {
		r := e.Start(number, sms, nil)
		want(t, r, 422, "code", "unsupported_number")
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.subscribers"); n != 0 {
		t.Error("something was stored")
	}
}

func TestT07_ReferencesAreScopedAndNumbersAreNotDigested(t *testing.T) {
	e := env(t)
	number := phone(60)
	subject := func(tenant int, audience string) string {
		key := e.Tenants[tenant].Keys[0].Key
		body := testenv.StartBody(number, sms, map[string]any{"audience": audience})
		r := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Key: key, Body: body})
		want(t, r, 201)
		vid := r.String("verification_id")
		send := testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/code", Key: key,
			Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}}
		want(t, e.Do(send), 200)
		submit := testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp", Key: key,
			Binding: testenv.Binding("browser"), Body: map[string]any{"code": e.Code(vid), "end_user_ip": testenv.IP}}
		want(t, e.Do(submit), 200, "status", "verified")
		issue := testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/evidence", Key: key,
			Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}}
		want(t, e.Do(issue), 201)
		e.Advance(2 * time.Hour)
		return testenv.One[string](e, `SELECT p.sub FROM tg.pairwise_subjects p JOIN tg.verifications v
			USING (tenant_id, subscriber_id) WHERE v.verification_id=$1 AND p.audience=v.audience`, vid)
	}
	subjects := map[string]bool{}
	for _, s := range []string{subject(0, "routekit"), subject(0, "demo-shop"), subject(1, "routekit")} {
		subjects[s] = true
	}
	if len(subjects) != 3 {
		t.Errorf("subjects: %v", subjects)
	}
	digest := sha256.Sum256([]byte(number))
	tables := testenv.One[[]string](e, `SELECT array_agg(format('%I.%I', schemaname, tablename)) FROM pg_tables
		WHERE schemaname IN ('tg','mock')`)
	for _, table := range tables {
		for _, s := range []string{base64.StdEncoding.EncodeToString(digest[:])[:20], hex.EncodeToString(digest[:])} {
			if n := testenv.One[int](e, "SELECT count(*) FROM "+table+" x WHERE x::text LIKE '%' || $1 || '%'", s); n != 0 {
				t.Errorf("%s holds an unkeyed digest of the number", table)
			}
		}
	}
}
