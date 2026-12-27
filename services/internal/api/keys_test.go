package api_test

import (
	"slices"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// The web app's key and the relying service's key each do their own part and are refused for all the rest.
func TestDemoKeys_WebAndRelyingHaveOnlyTheirScopes(t *testing.T) {
	e := env(t)
	vid := e.Verified(phone(180))
	for name, scopes := range map[string][]string{
		"web":     {"verifications:write", "verifications:read", "demo:inbox"},
		"relying": {"results:read", "evidence:issue", "evidence:verify"},
	} {
		i := slices.IndexFunc(e.Tenants[0].Keys, func(k seed.Key) bool { return k.Name == name })
		if i < 0 {
			t.Fatalf("no key %q", name)
		}
		key := e.Tenants[0].Keys[i]
		if !slices.Equal(key.Scopes, scopes) {
			t.Errorf("%s: scopes %v", name, key.Scopes)
		}
		path, binding := "/v1/verifications/"+vid, testenv.Binding("browser")
		operations := []struct {
			scope string
			q     testenv.Request
		}{
			{"verifications:write", testenv.Request{Method: "POST", Path: "/v1/verifications", Body: testenv.StartBody(phone(181), sms, nil)}},
			{"verifications:write", testenv.Request{Method: "POST", Path: path + "/code", Binding: binding, Body: map[string]any{"channel": "sms"}}},
			{"verifications:write", testenv.Request{Method: "POST", Path: path + "/otp", Binding: binding, Body: map[string]any{"code": "123456", "end_user_ip": testenv.IP}}},
			{"verifications:read", testenv.Request{Method: "GET", Path: path, Binding: binding}},
			{"demo:inbox", testenv.Request{Method: "GET", Path: "/v1/demo/inbox?verification_id=" + vid}},
			{"results:read", testenv.Request{Method: "GET", Path: path + "/result"}},
			{"evidence:issue", testenv.Request{Method: "POST", Path: path + "/evidence", Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}}},
			{"evidence:verify", testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Body: testenv.VerifyBody(map[string]any{})}},
			{"sim_swap:check", testenv.Request{Method: "POST", Path: "/v1/sim-swap/check", Body: map[string]any{"phone_number": phone(182), "purpose": "login"}}},
		}
		for _, o := range operations {
			q := o.q
			q.Key = key.Key
			r := e.Do(q)
			if has := slices.Contains(scopes, o.scope); has == (r.Status == 403) {
				t.Errorf("%s, %s %s (%s): %d %s", name, q.Method, q.Path, o.scope, r.Status, r.Raw)
			}
		}
	}
}
