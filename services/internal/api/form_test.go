package api_test

// The form of a token and of the request that carries it, at online verification.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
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

// testSigner adds a key set of the test's own to the published ones, so that it can sign any payload at all.
type testSigner struct {
	core.Signer
	ec  *ecdsa.PrivateKey
	pq  *mldsa.PrivateKey
	set string
}

func (s testSigner) Published(revoked []string) (evidence.KeySetDocument, error) {
	doc, err := s.Signer.Published(revoked)
	ec, pq := evidence.PublicJWKs(s.set, &s.ec.PublicKey, s.pq.PublicKey())
	doc.Keys = append(doc.Keys, ec, pq)
	doc.KeySets = append(doc.KeySets, evidence.KeySet{ID: s.set, Profile: evidence.Profile, ES256Kid: ec.Kid,
		MLDSAKid: pq.Kid, Status: "active", NotBefore: 0, NotAfter: 1 << 40})
	return doc, err
}

func (s testSigner) token(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	b64 := base64.RawURLEncoding.EncodeToString
	ecKey, pqKey := evidence.PublicJWKs(s.set, &s.ec.PublicKey, s.pq.PublicKey())
	body := b64(payload)
	var sigs []any
	for _, k := range []evidence.JWK{ecKey, pqKey} {
		head := b64([]byte(fmt.Sprintf(`{"alg":%q,"kid":%q,"typ":"tg-evidence+jws","tg_profile":"tg-hybrid-1","tg_ks":%q,"crit":["tg_profile","tg_ks"]}`,
			k.Alg, k.Kid, s.set)))
		input := []byte(head + "." + body)
		var sig []byte
		if k.Alg == "ES256" {
			digest := sha256.Sum256(input)
			r, v, err := ecdsa.Sign(rand.Reader, s.ec, digest[:])
			if err != nil {
				t.Fatal(err)
			}
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			v.FillBytes(sig[32:])
		} else {
			var err error
			if sig, err = s.pq.Sign(nil, input, &mldsa.Options{}); err != nil {
				t.Fatal(err)
			}
		}
		sigs = append(sigs, map[string]any{"protected": head, "signature": b64(sig)})
	}
	return map[string]any{"payload": body, "signatures": sigs}
}

// Every case of the contract's "Badly formed evidence", over HTTP. Each has its own genuine token, which verifies
// once afterwards.
func TestForm_EveryFaultOfTheContract(t *testing.T) {
	e := env(t)
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pq, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	signer := testSigner{Signer: e.Svc.Signer, ec: ec, pq: pq, set: "ks_test"}
	e.Svc.Signer = signer

	// a case rewrites the request made from the genuine token
	type request struct {
		token   map[string]any
		body    string // the request as sent
		payload []byte // the genuine claims
	}
	in := func(old, new string) func(*testing.T, request) string {
		return func(t *testing.T, r request) string {
			t.Helper()
			evidence := toJSON(r.token)
			if !strings.Contains(evidence, old) {
				t.Fatalf("no %q", old)
			}
			return strings.Replace(r.body, evidence, strings.Replace(evidence, old, new, 1), 1)
		}
	}
	part := func(i int, rewrite func(string) string) func(*testing.T, request) string {
		return func(t *testing.T, r request) string {
			return strings.Replace(r.body, toJSON(r.token), toJSON(changed(r.token, i, rewrite)), 1)
		}
	}
	claims := func(rewrite func(c map[string]any)) func(*testing.T, request) string {
		return func(t *testing.T, r request) string {
			t.Helper()
			var c map[string]any
			if err := json.Unmarshal(r.payload, &c); err != nil {
				t.Fatal(err)
			}
			rewrite(c)
			raw := []byte(toJSON(c))
			if testenv.Valid("EvidenceClaims", raw) == nil && c["exp"] != c["iat"].(float64)+121 {
				t.Error("the contract's schema accepts this payload")
			}
			return strings.Replace(r.body, toJSON(r.token), toJSON(signer.token(t, raw)), 1)
		}
	}
	set := func(name string, value any) func(*testing.T, request) string {
		return claims(func(c map[string]any) { c[name] = value })
	}
	within := func(name, member string, value any) func(*testing.T, request) string {
		return claims(func(c map[string]any) { c[name].(map[string]any)[member] = value })
	}
	add := func(s string) func(string) string { return func(v string) string { return v + s } }
	long := func(n int) func(string) string { return func(string) string { return strings.Repeat("A", n) } }

	const form, signed, refused = "not_checked", "valid", "400"
	cases := []struct {
		name, answer string
		change       func(*testing.T, request) string
	}{
		{"line break in a signature", form, part(2, func(s string) string { return s[:9] + "\n" + s[9:] })},
		{"character outside base64url", form, part(0, add("+"))},
		{"padding", form, part(1, add("="))},
		{"unused trailing bits", form, part(2, func(s string) string { return s[:len(s)-1] + string(s[len(s)-1]+1) })},
		{"duplicate member", form, in(`{"payload":`, `{"payload":"AAAA","payload":`)},
		{"duplicate member in a signature", form, in(`{"protected":`, `{"protected":"AAAA","protected":`)},
		{"unknown member", form, in(`{"payload":`, `{"header":{},"payload":`)},
		{"unknown member in a signature", form, in(`{"protected":`, `{"header":{},"protected":`)},
		{"missing payload", form, in(`"payload":`, `"Payload":`)},
		{"missing signatures", form, func(t *testing.T, r request) string {
			return strings.Replace(r.body, toJSON(r.token), `{"payload":"AAAA"}`, 1)
		}},
		{"one signature", form, func(t *testing.T, r request) string {
			one := map[string]any{"payload": r.token["payload"], "signatures": r.token["signatures"].([]any)[:1]}
			return strings.Replace(r.body, toJSON(r.token), toJSON(one), 1)
		}},
		{"missing signature value", form, in(`,"signature":`, `,"Signature":`)},
		{"payload a number", form, in(`{"payload":"`, `{"payload":5,"x":"`)},
		{"signatures not an array", form, in(`"signatures":[`, `"signatures":5,"x":[`)},
		{"member null", form, part(1, long(0))},
		{"payload over its length", form, part(0, long(4100))},
		{"header over its length", form, part(3, long(516))},
		{"signature over its length", form, part(4, long(4416))},
		{"evidence over 16 KiB", form, in(`{"payload":`, `{`+strings.Repeat(" ", 17<<10)+`"payload":`)},

		{"claim missing", signed, claims(func(c map[string]any) { delete(c, "decision_reasons") })},
		{"claim null", signed, set("decision_reasons", nil)},
		{"claim unknown", signed, set("phone", "x")},
		{"claim of the wrong type", signed, set("iat", "now")},
		{"claim a fraction", signed, set("policy_version", 1.5)},
		{"iss not a URI", signed, set("iss", "telcoguard")},
		{"aud outside its pattern", signed, set("aud", "Route Kit")},
		{"sub outside its pattern", signed, set("sub", "psub_short")},
		{"tid outside its pattern", signed, set("tid", "ten_1")},
		{"jti outside its pattern", signed, set("jti", "short")},
		{"env outside its values", signed, set("env", "test")},
		{"purpose outside its values", signed, set("purpose", "payment")},
		{"verification_id outside its pattern", signed, set("verification_id", "vrf_1")},
		{"nonce outside its pattern", signed, set("nonce", "short")},
		{"method outside its values", signed, set("method", "email_otp")},
		{"possession not verified", signed, set("possession", "unverified")},
		{"decision not allow", signed, set("decision", "deny")},
		{"decision_source outside its values", signed, set("decision_source", "operator")},
		{"decision_reasons outside its values", signed, set("decision_reasons", []any{"because"})},
		{"policy_version zero", signed, set("policy_version", 0)},
		{"another crypto_profile", signed, set("crypto_profile", "tg-hybrid-2")},
		{"possession_check without a time", signed, claims(func(c map[string]any) { delete(c["possession_check"].(map[string]any), "observed_at") })},
		{"possession_check with another member", signed, within("possession_check", "number", "x")},
		{"code_checked_by outside its values", signed, within("possession_check", "code_checked_by", "nobody")},
		{"a signal missing", signed, claims(func(c map[string]any) { delete(c["signals"].(map[string]any), "sim_swap") })},
		{"signal state outside its values", signed, claims(func(c map[string]any) { c["signals"].(map[string]any)["sim_swap"].(map[string]any)["state"] = "clean" })},
		{"a detected signal without a source", signed, claims(func(c map[string]any) { delete(c["signals"].(map[string]any)["sim_swap"].(map[string]any), "source") })},
		{"an unchecked signal without a reason", signed, claims(func(c map[string]any) {
			delete(c["signals"].(map[string]any)["network_number_mismatch"].(map[string]any), "reason")
		})},
		{"lifetime over 120 s", signed, claims(func(c map[string]any) { c["exp"] = c["iat"].(float64) + 121 })},

		{"request: a bad member", refused, func(_ *testing.T, r request) string {
			return strings.Replace(r.body, `"purpose":"transaction"`, `"purpose":"x"`, 1)
		}},
		{"request: evidence missing", refused, func(t *testing.T, r request) string {
			return strings.Replace(r.body, `"evidence":`+toJSON(r.token)+`,`, ``, 1)
		}},
		{"request: evidence not an object", refused, func(t *testing.T, r request) string { return strings.Replace(r.body, toJSON(r.token), `"token"`, 1) }},
		{"request: over 64 KiB", refused, func(_ *testing.T, r request) string {
			return strings.Replace(r.body, `{`, `{`+strings.Repeat(" ", 65<<10), 1)
		}},
	}
	verify := func(body string) testenv.Response {
		t.Helper()
		return e.Do(testenv.Request{Method: "POST", Path: "/v1/evidence/verify", NoIdem: true, Body: body})
	}
	genuine := func(number int) (request, string) {
		t.Helper()
		e.Advance(25 * time.Hour) // so that no limit on codes is met
		vid := e.Verified(phone(number))
		issued := e.Issue(vid, testenv.Nonce)
		want(t, issued, 201)
		token := issued.Body["evidence"].(map[string]any)
		payload, err := base64.RawURLEncoding.DecodeString(token["payload"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return request{token, toJSON(testenv.VerifyBody(token)), payload}, vid
	}
	// the control: the test's own key is accepted for the claims as they are, so a refusal below is the change's
	r, _ := genuine(100)
	want(t, verify(strings.Replace(r.body, toJSON(r.token), toJSON(signer.token(t, r.payload)), 1)), 200, "valid", "true")

	for i, c := range cases {
		r, vid := genuine(101 + i)
		body := c.change(t, r)
		if body == r.body {
			t.Fatalf("%s: nothing changed", c.name)
		}
		got := verify(body)
		if c.answer == refused {
			if got.Status != 400 || got.Body["code"] != "invalid_request" {
				t.Errorf("%s: %d %.300s", c.name, got.Status, got.Raw)
			}
		} else if reasons, _ := got.Body["reasons"].([]any); got.Status != 200 || got.Body["valid"] != false ||
			len(reasons) != 1 || reasons[0] != "malformed" || got.String("signature_status") != c.answer {
			t.Errorf("%s: %d %.300s", c.name, got.Status, got.Raw)
		}
		if n := testenv.One[int](e, `SELECT count(*) FROM tg.evidence_issues WHERE verification_id=$1
			AND consumed_at IS NOT NULL`, vid); n != 0 {
			t.Errorf("%s: something was consumed", c.name)
		}
		if first, second := verify(r.body), verify(r.body); first.Body["valid"] != true || second.Body["valid"] != false {
			t.Errorf("%s, then the genuine token: %.200s, %.200s", c.name, first.Raw, second.Raw)
		}
	}
}
