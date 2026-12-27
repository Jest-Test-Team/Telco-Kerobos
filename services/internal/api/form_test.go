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

// Padding and unused trailing bits that are not zero are faults of form like any other: step 1, no signature work.
func TestForm_PaddingAndTrailingBitsAreMalformed(t *testing.T) {
	e, token := issued(t)
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	tried := 0
	for i, part := range parts {
		for _, pad := range []string{"=", "=="} {
			malformed(t, e, part.name+" padded", changed(token, i, func(s string) string { return s + pad }))
		}
		// the last character of a value whose length is not a multiple of four carries bits that decode to nothing
		_, value := func() (map[string]any, string) { m, name := part.at(token); return m, m[name].(string) }()
		if len(value)%4 != 0 {
			tried++
			malformed(t, e, part.name+" with a trailing bit set", changed(token, i, func(s string) string {
				return s[:len(s)-1] + string(alphabet[strings.IndexByte(alphabet, s[len(s)-1])|1])
			}))
		}
		malformed(t, e, part.name+" empty", changed(token, i, func(string) string { return "" }))
		malformed(t, e, part.name+" of impossible length", changed(token, i, func(s string) string { return s[:len(s)/4*4] + "A" }))
	}
	if tried < 2 { // the two signatures always have unused bits
		t.Errorf("only %d parts had unused bits", tried)
	}
	once(t, e, token)
}

// A fault inside the evidence object is the token's; a fault outside it is the request's.
func TestForm_FaultsInsideAndOutsideTheEvidence(t *testing.T) {
	e, token := issued(t)
	raw := toJSON(token)
	body := toJSON(testenv.VerifyBody(token))
	send := func(body string) testenv.Response {
		t.Helper()
		e.Advance(100 * time.Millisecond)
		return e.Do(testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Body: []byte(body)})
	}
	replace := func(s, old, new string) string {
		t.Helper()
		if !strings.Contains(s, old) {
			t.Fatalf("no %q in %.80s", old, s)
		}
		return strings.Replace(s, old, new, 1)
	}
	for what, evidence := range map[string]string{
		"duplicate payload, same value":  replace(raw, `{"payload":`, `{"payload":"`+token["payload"].(string)+`","payload":`),
		"duplicate payload, other first": replace(raw, `{"payload":`, `{"payload":"AAAA","payload":`),
		"duplicate payload, other last":  raw[:len(raw)-1] + `,"payload":"AAAA"}`,
		"duplicate signatures":           raw[:len(raw)-1] + `,"signatures":[]}`,
		"duplicate deeper":               replace(raw, `{"protected":`, `{"protected":"AAAA","protected":`),
		"duplicate escaped name":         replace(raw, `{"payload":`, `{"\u0070ayload":"AAAA","payload":`),
		"unknown member":                 raw[:len(raw)-1] + `,"header":{}}`,
		"unknown member deeper":          replace(raw, `{"protected":`, `{"header":{},"protected":`),
		"duplicate inside an unknown":    raw[:len(raw)-1] + `,"header":{"a":1,"a":2}}`,
		"wrong type":                     replace(raw, `"signatures":[`, `"signatures":["a",`),
		"nothing":                        `{}`,
		"lone surrogate":                 replace(raw, `{"payload":"`, `{"payload":"\ud800`),
		"not UTF-8":                      replace(raw, `{"payload":"`, "{\"payload\":\"\xff"),
	} {
		r := send(replace(body, raw, evidence))
		reasons, _ := r.Body["reasons"].([]any)
		if r.Status != 200 || r.Body["valid"] != false || len(reasons) != 1 || reasons[0] != "malformed" ||
			r.String("signature_status") != "not_checked" {
			t.Errorf("%s: %d %s", what, r.Status, r.Raw)
		}
	}
	for what, request := range map[string]string{
		"duplicate evidence":            body[:len(body)-1] + `,"evidence":` + raw + `}`,
		"duplicate nonce":               body[:len(body)-1] + `,"nonce":"` + testenv.Nonce + `"}`,
		"duplicate in transaction":      replace(body, `"transaction":{`, `"transaction":{"id":"txn_1",`),
		"unknown member":                body[:len(body)-1] + `,"header":{}}`,
		"evidence missing":              replace(body, `"evidence":`+raw+`,`, ""),
		"evidence a string":             replace(body, raw, `"token"`),
		"evidence an array":             replace(body, raw, `[`+raw+`]`),
		"evidence null":                 replace(body, raw, `null`),
		"evidence not finished":         replace(body, raw, raw[:len(raw)-1]),
		"text after the request":        body + `{}`,
		"not an object":                 `[` + body + `]`,
		"wrong name of the member":      replace(body, `"evidence":`, `"Evidence":`),
		"transaction of the wrong type": replace(body, `"transaction":{`, `"transaction":5,"x":{`),
	} {
		if r := send(request); r.Status != 400 || r.Body["code"] != "invalid_request" {
			t.Errorf("%s: %d %s", what, r.Status, r.Raw)
		}
	}
	once(t, e, token)
}
