package api_test

import (
	"context"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// The five idempotent operations, asked again by another key of the same tenant. Idempotency keys belong to the
// tenant, so whatever decides who may see an answer has to be asked before the stored one is returned.

const idemKey = "shared_key_000001"

type idemCase struct {
	name, operation, scope string
	audienceBound, binding bool
	success                int
	// prepare brings a fresh environment to the point of the request
	prepare func(e *testenv.Env) testenv.Request
}

var idemCases = []idemCase{
	{name: "start", operation: "startVerification", scope: "verifications:write", success: 201,
		prepare: func(e *testenv.Env) testenv.Request {
			return testenv.Request{Method: "POST", Path: "/v1/verifications",
				Body: testenv.StartBody("+447700900810", []string{"sms_otp"}, nil)}
		}},
	{name: "send", operation: "sendCode", scope: "verifications:write", binding: true, success: 200,
		prepare: func(e *testenv.Env) testenv.Request {
			id := e.Start("+447700900811", []string{"sms_otp"}, nil).String("verification_id")
			return testenv.Request{Method: "POST", Path: "/v1/verifications/" + id + "/code",
				Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}}
		}},
	{name: "submit", operation: "submitOtp", scope: "verifications:write", binding: true, success: 200,
		prepare: func(e *testenv.Env) testenv.Request {
			id := e.Start("+447700900812", []string{"sms_otp"}, nil).String("verification_id")
			e.SendCode(id, "sms")
			return testenv.Request{Method: "POST", Path: "/v1/verifications/" + id + "/otp",
				Binding: testenv.Binding("browser"), Body: map[string]any{"code": e.Code(id), "end_user_ip": testenv.IP}}
		}},
	{name: "issue evidence", operation: "issueEvidence", scope: "evidence:issue", audienceBound: true, success: 201,
		prepare: func(e *testenv.Env) testenv.Request {
			id := e.Verified("+447700900813")
			return testenv.Request{Method: "POST", Path: "/v1/verifications/" + id + "/evidence",
				Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}}
		}},
	{name: "sim swap check", operation: "checkSimSwap", scope: "sim_swap:check", success: 200,
		prepare: func(e *testenv.Env) testenv.Request {
			return testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
				Body: map[string]any{"phone_number": "+447700900814", "purpose": "login"}}
		}},
}

// second is the tenant's other key, narrowed as the test needs.
func second(e *testenv.Env, sql string, args ...any) string {
	k := e.Tenants[0].Keys[1].Key
	id := k[3 : 3+12]
	e.Exec("UPDATE tg.api_keys SET "+sql+" WHERE key_id = $1", append([]any{id}, args...)...)
	return k
}

func claims(e *testenv.Env) int {
	return testenv.One[int](e, "SELECT count(*) FROM tg.idempotency WHERE idem_key = $1", idemKey)
}

// refused asks with a caller that must be turned away, while the key is unused, used and in progress, and with the
// same and another body. Every answer has to be the same, and none may claim or change the key.
func refused(t *testing.T, e *testenv.Env, c idemCase, rightful, wrong testenv.Request, status int, code string) {
	t.Helper()
	expect := func(when string, q testenv.Request) {
		t.Helper()
		r := e.Do(q)
		if r.Status != status || r.String("code") != code || r.Header.Get("Idempotent-Replayed") != "" {
			t.Errorf("%s: %d %s, want %d %s", when, r.Status, r.Raw, status, code)
		}
	}
	expect("unused key", wrong)
	if n := claims(e); n != 0 {
		t.Fatalf("a refused caller claimed the key (%d rows)", n)
	}
	// the rightful caller is not hindered by the refusal
	first := e.Do(rightful)
	if first.Status != c.success || first.Header.Get("Idempotent-Replayed") != "" {
		t.Fatalf("rightful caller afterwards: %d %s", first.Status, first.Raw)
	}
	other := wrong
	other.Body = map[string]any{"channel": "voice"}
	expect("stored answer", wrong)
	expect("stored answer, other body", other)
	again := e.Do(rightful)
	if again.Status != c.success || again.Header.Get("Idempotent-Replayed") != "true" || string(again.Raw) != string(first.Raw) {
		t.Errorf("rightful replay: %d %s", again.Status, again.Raw)
	}
	e.Exec("UPDATE tg.idempotency SET state='in_progress', http_status=NULL, body_ciphertext=NULL WHERE idem_key=$1", idemKey)
	expect("in progress", wrong)
	expect("in progress, other body", other)
}

func TestReplayNeedsTheScope(t *testing.T) {
	for _, c := range idemCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			wrong := q
			wrong.Key = second(e, "scopes = array_remove(scopes, $2)", c.scope)
			refused(t, e, c, q, wrong, 403, "forbidden")
		})
	}
}

// Only evidence issue is bound to an audience among these (openapi.yaml, "Caching, reads and tenancy"). For the
// others a key for another audience may make the request afresh, so it may also see the replay.
func TestReplayAndAudience(t *testing.T) {
	for _, c := range idemCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			other := q
			other.Key = second(e, "audiences = '{demo-shop}'")
			if c.audienceBound {
				refused(t, e, c, q, other, 403, "forbidden")
				return
			}
			first := e.Do(q)
			r := e.Do(other)
			if first.Status != c.success || r.Status != c.success || string(r.Raw) != string(first.Raw) {
				t.Errorf("%d %s / %d %s", first.Status, first.Raw, r.Status, r.Raw)
			}
		})
	}
}

func TestReplayNeedsTheSessionBinding(t *testing.T) {
	for _, c := range idemCases {
		if !c.binding {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			wrong := q
			wrong.Binding = testenv.Binding("another browser")
			refused(t, e, c, q, wrong, 404, "not_found")
			wrong.Key = second(e, "scopes = scopes")
			if r := e.Do(wrong); r.Status != 404 {
				t.Errorf("second key, other session: %d %s", r.Status, r.Raw)
			}
		})
	}
}

func TestReplayNeedsTheTenant(t *testing.T) {
	for _, c := range idemCases {
		if c.name == "start" || c.name == "sim swap check" {
			continue // no existing object: another tenant has its own keys
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := testenv.New(t)
			q := c.prepare(e)
			q.Idem = idemKey
			wrong := q
			wrong.Key = e.Tenants[1].Keys[0].Key
			refused(t, e, c, q, wrong, 404, "not_found")
		})
	}
}

// Between the first check and the operation's own, under the row lock, a key can lose its audience. That 403 must
// not stay under the idempotency key.
func TestRefusalInsideTheOperationIsNotStored(t *testing.T) {
	t.Parallel()
	e := testenv.New(t)
	ran := 0
	for range 2 {
		status, _, replayed, err := e.Svc.Idempotent(t.Context(), e.Tenants[0].TenantID, "issueEvidence", idemKey,
			[]byte("same"), func(context.Context) error { return nil },
			func() (int, []byte) { ran++; return 403, []byte(`{}`) })
		if err != nil || status != 403 || replayed {
			t.Fatal(status, replayed, err)
		}
	}
	if ran != 2 || claims(e) != 0 {
		t.Errorf("ran %d times, %d rows", ran, claims(e))
	}
}
