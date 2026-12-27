package api_test

// The form of a token and of the request that carries it, at online verification.

import (
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// issued is a genuine token.
func issued(t *testing.T) (*testenv.Env, map[string]any) {
	e := env(t)
	vid := e.Verified(phone(170))
	r := e.Issue(vid, testenv.Nonce)
	want(t, r, 201)
	return e, r.Body["evidence"].(map[string]any)
}

// parts are the five base64url values of a token: a copy of the token and how to replace each.
var parts = []struct {
	name string
	at   func(token map[string]any) (map[string]any, string)
}{
	{"payload", func(t map[string]any) (map[string]any, string) { return t, "payload" }},
	{"protected 1", func(t map[string]any) (map[string]any, string) { return signature(t, 0), "protected" }},
	{"signature 1", func(t map[string]any) (map[string]any, string) { return signature(t, 0), "signature" }},
	{"protected 2", func(t map[string]any) (map[string]any, string) { return signature(t, 1), "protected" }},
	{"signature 2", func(t map[string]any) (map[string]any, string) { return signature(t, 1), "signature" }},
}

func signature(token map[string]any, i int) map[string]any {
	return token["signatures"].([]any)[i].(map[string]any)
}

// changed is a copy of the token with one part rewritten.
func changed(token map[string]any, part int, rewrite func(string) string) map[string]any {
	sigs := []any{}
	for _, s := range token["signatures"].([]any) {
		m := map[string]any{}
		for k, v := range s.(map[string]any) {
			m[k] = v
		}
		sigs = append(sigs, m)
	}
	out := map[string]any{"payload": token["payload"], "signatures": sigs}
	m, name := parts[part].at(out)
	m[name] = rewrite(m[name].(string))
	return out
}

func malformed(t *testing.T, e *testenv.Env, what string, token any) {
	t.Helper()
	// moves the clock on so that no request rate is met, well within the token's 120 s over all cases
	e.Advance(100 * time.Millisecond)
	r := e.Verify(testenv.VerifyBody(token))
	reasons, _ := r.Body["reasons"].([]any)
	if r.Status != 200 || r.Body["valid"] != false || len(reasons) != 1 || reasons[0] != "malformed" ||
		r.String("signature_status") != "not_checked" || r.String("expiry_status") != "not_checked" {
		t.Errorf("%s: %d %s", what, r.Status, r.Raw)
	}
}

// once checks that nothing was consumed: the genuine token verifies, once.
func once(t *testing.T, e *testenv.Env, token any) {
	t.Helper()
	want(t, e.Verify(testenv.VerifyBody(token)), 200, "valid", "true")
	r := e.Verify(testenv.VerifyBody(token))
	if reasons, _ := r.Body["reasons"].([]any); len(reasons) != 1 || reasons[0] != "replayed" {
		t.Errorf("a second time: %s", r.Raw)
	}
}

func TestForm_CharactersOutsideBase64URLAreMalformed(t *testing.T) {
	e, token := issued(t)
	for i, part := range parts {
		for _, bad := range []string{"\r", "\n", "\r\n", " ", "\t", "=", "+", "/", "é"} {
			for where, at := range map[string]func(string) int{
				"start":  func(string) int { return 0 },
				"middle": func(s string) int { return len(s) / 2 },
				"end":    func(s string) int { return len(s) },
			} {
				x := changed(token, i, func(s string) string { return s[:at(s)] + bad + s[at(s):] })
				malformed(t, e, part.name+" "+strings.Trim(strings.ReplaceAll(bad, " ", "space"), `"`)+" at the "+where, x)
			}
		}
	}
	once(t, e, token)
}

// Request fields that carry base64url are checked against the same alphabet.
func TestForm_RequestFieldsRefuseLineBreaks(t *testing.T) {
	e, token := issued(t)
	for _, bad := range []string{"\r", "\n", " ", "="} {
		body := testenv.VerifyBody(token)
		body["nonce"] = testenv.Nonce + bad
		want(t, e.Verify(body), 400, "code", "invalid_request")
		body = testenv.VerifyBody(token)
		txn := testenv.Txn()
		txn["digest"] = txn["digest"].(string) + bad
		body["transaction"] = txn
		want(t, e.Verify(body), 400, "code", "invalid_request")
		want(t, e.Start(phone(171), sms, map[string]any{"session_binding": testenv.Binding("browser") + bad}), 400)
	}
	once(t, e, token)
}
