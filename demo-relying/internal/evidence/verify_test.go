package evidence_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"demo-relying/internal/evidence"
	"demo-relying/internal/fakeguard"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../docs/examples/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func keyServer(t *testing.T, doc *[]byte) (*httptest.Server, *int) {
	fetches := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		if *doc == nil {
			w.WriteHeader(503)
			return
		}
		w.Write(*doc)
	}))
	t.Cleanup(s.Close)
	return s, &fetches
}

var exampleWant = evidence.Expected{
	Issuer: "https://mock.telcoguard.example", TenantID: "ten_0197f3a2b4c77d0e9a115f2b3c4d5e6f", Audience: "routekit",
	Purpose: "transaction", TxnID: "txn_8c1f", TxnDigest: "8PSUMdbQeCkW8sN99blio83e6b4H0yAP_PqD7QFP9b8",
	Nonce: "q1Zr8m0n3bXk5Tq2LwE7cA", VerificationID: "vrf_0197f3a2b4c77d0e9a115f2b3c4d5e6f",
}

const exampleIat = 1798365660

func TestExampleTransactionDigest(t *testing.T) {
	got, err := evidence.TransactionDigest("txn_8c1f", "transaction", "12500", "GBP", "merchant_ref_42")
	if err != nil || got != exampleWant.TxnDigest {
		t.Fatal(got, err)
	}
}

// The shared vector of docs/examples, with a fixed clock.
func TestSharedVector(t *testing.T) {
	token := read(t, "evidence-example.json")
	jwks := read(t, "evidence-example-jwks.json")

	type change struct {
		token   func() []byte
		want    func(*evidence.Expected)
		keys    func(string) string
		at      int64
		noMock  bool
		reason  string
		keyDown bool
	}
	edit := func(f func(m map[string]any, sigs []any)) func() []byte {
		return func() []byte {
			var m map[string]any
			if err := json.Unmarshal(token, &m); err != nil {
				t.Fatal(err)
			}
			f(m, m["signatures"].([]any))
			b, _ := json.Marshal(m)
			return b
		}
	}
	replace := func(old, new string) func() []byte {
		return func() []byte { return []byte(strings.Replace(string(token), old, new, 1)) }
	}
	cases := map[string]change{
		"as published":             {},
		"expiry just inside skew":  {at: exampleIat + 129},
		"expired":                  {at: exampleIat + 130, reason: evidence.Expired},
		"issued in the future":     {at: exampleIat - 11, reason: evidence.IssuedInFuture},
		"clock 10 s behind":        {at: exampleIat - 10},
		"mock under production":    {noMock: true, reason: evidence.EnvNotAccepted},
		"wrong audience":           {want: func(e *evidence.Expected) { e.Audience = "other" }, reason: evidence.AudienceMismatch},
		"wrong issuer":             {want: func(e *evidence.Expected) { e.Issuer = "https://telcoguard.example" }, reason: evidence.IssuerMismatch},
		"wrong tenant":             {want: func(e *evidence.Expected) { e.TenantID = "ten_" + strings.Repeat("0", 32) }, reason: evidence.TenantMismatch},
		"wrong purpose":            {want: func(e *evidence.Expected) { e.Purpose = "login" }, reason: evidence.PurposeMismatch},
		"wrong transaction id":     {want: func(e *evidence.Expected) { e.TxnID = "txn_other" }, reason: evidence.TransactionMismatch},
		"wrong transaction digest": {want: func(e *evidence.Expected) { e.TxnDigest = strings.Repeat("A", 43) }, reason: evidence.TransactionMismatch},
		"wrong nonce":              {want: func(e *evidence.Expected) { e.Nonce = strings.Repeat("A", 22) }, reason: evidence.NonceMismatch},
		"nothing expected":         {want: func(e *evidence.Expected) { e.Nonce = "" }, reason: evidence.NonceMismatch},
		"wrong verification":       {want: func(e *evidence.Expected) { e.VerificationID = "vrf_" + strings.Repeat("0", 32) }, reason: evidence.LocalRule},
		"revoked key":              {keys: func(s string) string { return strings.Replace(s, `"active"`, `"revoked"`, 1) }, reason: evidence.KeyRevoked},
		"next key":                 {keys: func(s string) string { return strings.Replace(s, `"active"`, `"next"`, 1) }, reason: evidence.UnknownKey},
		"retired key":              {keys: func(s string) string { return strings.Replace(s, `"active"`, `"retired"`, 1) }},
		"unknown key set":          {keys: func(s string) string { return strings.ReplaceAll(s, "ks-mock-2026-12", "ks-other") }, reason: evidence.UnknownKey},
		"key endpoint down":        {keyDown: true, reason: "incomplete"},
		"altered payload":          {token: replace(`"payload": "eyJpc3Mi`, `"payload": "eyJpc3Mj`), reason: evidence.SignatureInvalid},
		"signature 1 missing":      {token: edit(func(m map[string]any, s []any) { m["signatures"] = s[1:] }), reason: evidence.Malformed},
		"signature 2 missing":      {token: edit(func(m map[string]any, s []any) { m["signatures"] = s[:1] }), reason: evidence.Malformed},
		"a third signature":        {token: edit(func(m map[string]any, s []any) { m["signatures"] = append(s, s[0]) }), reason: evidence.Malformed},
		"same signature twice":     {token: edit(func(m map[string]any, s []any) { s[1] = s[0] }), reason: evidence.SignatureSetInvalid},
		"order swapped":            {token: edit(func(m map[string]any, s []any) { s[0], s[1] = s[1], s[0] })},
		"extra top-level member":   {token: edit(func(m map[string]any, s []any) { m["extra"] = 1 }), reason: evidence.Malformed},
		"unprotected header":       {token: edit(func(m map[string]any, s []any) { s[0].(map[string]any)["header"] = map[string]any{} }), reason: evidence.Malformed},
		"duplicate member":         {token: replace(`{`, `{"payload":"eyJ9",`), reason: evidence.Malformed},
		"member in other case":     {token: replace(`"payload"`, `"Payload"`), reason: evidence.Malformed},
		"padded signature": {token: edit(func(m map[string]any, s []any) {
			s[0].(map[string]any)["signature"] = s[0].(map[string]any)["signature"].(string) + "=="
		}), reason: evidence.Malformed},
		"line break in signature": {token: edit(func(m map[string]any, s []any) {
			s[0].(map[string]any)["signature"] = s[0].(map[string]any)["signature"].(string) + "\n"
		}), reason: evidence.Malformed},
		"over 16 kB": {token: func() []byte { return append([]byte(strings.Repeat(" ", 17000)), token...) }, reason: evidence.Malformed},
		"not JSON":   {token: func() []byte { return []byte("a.b.c") }, reason: evidence.Malformed},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			doc := jwks
			if c.keys != nil {
				doc = []byte(c.keys(string(jwks)))
			}
			if c.keyDown {
				doc = nil
			}
			server, _ := keyServer(t, &doc)
			at := int64(exampleIat + 30)
			if c.at != 0 {
				at = c.at
			}
			tok := token
			if c.token != nil {
				tok = c.token()
			}
			want := exampleWant
			if c.want != nil {
				c.want(&want)
			}
			accepted := []string{"mock"}
			if c.noMock {
				accepted = []string{"production"}
			}
			v := &evidence.Verifier{
				Keys:     &evidence.KeyCache{URL: server.URL, Client: server.Client()},
				Accepted: accepted,
				Now:      func() time.Time { return time.Unix(at, 0) },
			}
			_, f := v.Verify(context.Background(), tok, want)
			if c.reason == "incomplete" {
				if f == nil || !f.Incomplete || f.Reason != "" {
					t.Fatalf("want an incomplete check, got %v", f)
				}
				return
			}
			switch {
			case c.reason == "" && f != nil:
				t.Fatal(f)
			case c.reason != "" && f == nil:
				t.Fatal("accepted, want " + c.reason)
			case f != nil && f.Reason != c.reason:
				t.Fatalf("got %v, want %s", f, c.reason)
			}
		})
	}
}

// Signed by a test key, so that header and claim rules are tested on their own.
func TestHeaderAndClaimRules(t *testing.T) {
	signer := fakeguard.NewSigner()
	doc := signer.JWKS()
	server, _ := keyServer(t, &doc)
	v := &evidence.Verifier{Keys: &evidence.KeyCache{URL: server.URL, Client: server.Client()}, Accepted: []string{"mock"}}
	now := time.Now()
	want := exampleWant
	want.Issuer = fakeguard.Issuer
	claims := func() map[string]any {
		return fakeguard.Claims(want.VerificationID, want.TxnID, want.TxnDigest, want.Nonce, now)
	}
	check := func(name, reason string, tok fakeguard.Token) {
		t.Helper()
		b, _ := json.Marshal(tok)
		_, f := v.Verify(context.Background(), b, want)
		got := ""
		if f != nil {
			got = f.Reason
		}
		if got != reason {
			t.Errorf("%s: got %q (%v), want %q", name, got, f, reason)
		}
	}
	check("valid", "", signer.Sign(claims()))

	payload := base64.RawURLEncoding.EncodeToString(mustJSON(claims()))
	header := func(name, reason string, edit func(map[string]any)) {
		t.Helper()
		es, ml := signer.Header("ES256"), signer.Header("ML-DSA-65")
		edit(es)
		check(name, reason, fakeguard.Token{Payload: payload, Signatures: []fakeguard.Signature{
			signer.SignOne("ES256", es, payload), signer.SignOne("ML-DSA-65", ml, payload)}})
	}
	header("unknown profile", evidence.UnknownProfile, func(h map[string]any) { h["tg_profile"] = "tg-hybrid-2" })
	header("jwk header", evidence.Malformed, func(h map[string]any) { h["jwk"] = map[string]any{} })
	header("no crit", evidence.Malformed, func(h map[string]any) { delete(h, "crit") })
	header("other typ", evidence.Malformed, func(h map[string]any) { h["typ"] = "JWT" })
	header("alg none", evidence.SignatureSetInvalid, func(h map[string]any) { h["alg"] = "none" })
	header("other key set", evidence.SignatureSetInvalid, func(h map[string]any) { h["tg_ks"] = "ks-2" })
	header("no kid", evidence.UnknownKey, func(h map[string]any) { delete(h, "kid") })
	header("no alg", evidence.SignatureSetInvalid, func(h map[string]any) { delete(h, "alg") })
	header("alg not a string", evidence.Malformed, func(h map[string]any) { h["alg"] = 1 })
	header("no tg_profile", evidence.Malformed, func(h map[string]any) { delete(h, "tg_profile") })
	header("profile looked at first", evidence.UnknownProfile, func(h map[string]any) { h["tg_profile"] = "x"; h["jwk"] = 1 })
	header("other kid", evidence.UnknownKey, func(h map[string]any) { h["kid"] = signer.MLKid })

	claim := func(name, reason string, edit func(map[string]any)) {
		t.Helper()
		c := claims()
		edit(c)
		check(name, reason, signer.Sign(c))
	}
	sim := func(c map[string]any) map[string]any {
		return c["signals"].(map[string]any)["sim_swap"].(map[string]any)
	}
	claim("unknown claim", evidence.Malformed, func(c map[string]any) { c["phone_number"] = "x" })
	claim("missing nonce", evidence.Malformed, func(c map[string]any) { delete(c, "nonce") })
	claim("aud as array", evidence.Malformed, func(c map[string]any) { c["aud"] = []string{"routekit"} })
	claim("decision deny", evidence.Malformed, func(c map[string]any) { c["decision"] = "deny" })
	claim("possession pending", evidence.Malformed, func(c map[string]any) { c["possession"] = "pending" })
	claim("iat as fraction", evidence.Malformed, func(c map[string]any) { c["iat"] = 1.5 })
	claim("unavailable without reason", evidence.Malformed, func(c map[string]any) { sim(c)["state"] = "unavailable" })
	claim("lifetime 121 s", evidence.Malformed, func(c map[string]any) { c["exp"] = now.Unix() + 121 })
	// Step 8: every environment must be in the list.
	possession := func(c map[string]any) map[string]any { return c["possession_check"].(map[string]any) }
	mismatch := func(c map[string]any) map[string]any {
		return c["signals"].(map[string]any)["network_number_mismatch"].(map[string]any)
	}
	allProduction := func(c map[string]any) {
		c["env"], possession(c)["environment"], sim(c)["environment"] = "production", "production", "production"
	}
	for _, list := range [][]string{{"mock"}, {"production"}} {
		v.Accepted = list
		mockOnly := list[0] == "mock"
		refusedIf := func(refused bool) string {
			if refused {
				return evidence.EnvNotAccepted
			}
			return ""
		}
		claim(list[0]+" list: all mock", refusedIf(!mockOnly), func(map[string]any) {})
		claim(list[0]+" list: all production", refusedIf(mockOnly), allProduction)
		claim(list[0]+" list: production env, mock checks", evidence.EnvNotAccepted, func(c map[string]any) { c["env"] = "production" })
		claim(list[0]+" list: nested possession_check differs", evidence.EnvNotAccepted, func(c map[string]any) {
			if !mockOnly {
				allProduction(c)
				possession(c)["environment"] = "mock"
			} else {
				possession(c)["environment"] = "production"
			}
		})
		claim(list[0]+" list: nested sim_swap differs", evidence.EnvNotAccepted, func(c map[string]any) {
			if !mockOnly {
				allProduction(c)
				sim(c)["environment"] = "mock"
			} else {
				sim(c)["environment"] = "production"
			}
		})
		claim(list[0]+" list: second signal differs", evidence.EnvNotAccepted, func(c map[string]any) {
			other := "production"
			if !mockOnly {
				allProduction(c)
				other = "mock"
			}
			mismatch(c)["environment"] = other
		})
	}
	v.Accepted = nil
	claim("empty list", evidence.EnvNotAccepted, func(map[string]any) {})
	v.Accepted = []string{"mock"}

	dup := strings.Replace(string(mustJSON(claims())), `{`, `{"aud":"other",`, 1)
	check("duplicate claim", evidence.Malformed, signer.SignPayload([]byte(dup)))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Key status older than 60 s is not used. A name the document lacks causes one
// fresh fetch, which a document fetched within 10 s already is; if that fetch
// fails the check is incomplete, not a refusal.
func TestKeyCacheAges(t *testing.T) {
	doc := read(t, "evidence-example-jwks.json")
	saved := doc
	server, fetches := keyServer(t, &doc)
	clock := time.Unix(exampleIat+1, 0)
	now := func() time.Time { return clock }
	v := &evidence.Verifier{Keys: &evidence.KeyCache{URL: server.URL, Client: server.Client(), Now: now}, Accepted: []string{"mock"}, Now: now}
	token := read(t, "evidence-example.json")
	verify := func() *evidence.Failure {
		_, f := v.Verify(context.Background(), token, exampleWant)
		return f
	}
	if f := verify(); f != nil {
		t.Fatal(f)
	}
	clock = clock.Add(59 * time.Second)
	if f := verify(); f != nil || *fetches != 1 {
		t.Fatal(f, *fetches)
	}
	clock = clock.Add(time.Second)
	doc = nil // endpoint down once the status is 60 s old
	if f := verify(); f == nil || !f.Incomplete {
		t.Fatal("stale key status:", f)
	}

	doc = []byte(strings.ReplaceAll(string(saved), "ks-mock-2026-12", "ks-other"))
	*fetches = 0
	for range 2 { // a stale cache: the one fetch is the fresh one
		if f := verify(); f == nil || f.Incomplete || f.Reason != evidence.UnknownKey {
			t.Fatal(f)
		}
	}
	if *fetches != 1 {
		t.Fatal("fetches", *fetches)
	}

	clock = clock.Add(11 * time.Second)
	doc = nil // unknown in a document 11 s old, and the fresh fetch fails
	if f := verify(); f == nil || !f.Incomplete || *fetches != 2 {
		t.Fatal(f, *fetches)
	}
	doc = saved // published by now: the fresh fetch finds it
	if f := verify(); f != nil || *fetches != 3 {
		t.Fatal(f, *fetches)
	}
}

// A revocation reaches this verifier when its copy of the key status is 60 s old, without a restart.
func TestRevocationWithinSixtySeconds(t *testing.T) {
	doc := read(t, "evidence-example-jwks.json")
	server, _ := keyServer(t, &doc)
	clock := time.Unix(exampleIat+1, 0)
	now := func() time.Time { return clock }
	v := &evidence.Verifier{Keys: &evidence.KeyCache{URL: server.URL, Client: server.Client(), Now: now}, Accepted: []string{"mock"}, Now: now}
	token := read(t, "evidence-example.json")
	if _, f := v.Verify(context.Background(), token, exampleWant); f != nil {
		t.Fatal(f)
	}
	doc = []byte(strings.Replace(string(doc), `"active"`, `"revoked"`, 1))
	clock = clock.Add(60 * time.Second)
	if _, f := v.Verify(context.Background(), token, exampleWant); f == nil || f.Reason != evidence.KeyRevoked {
		t.Fatal("after 60 s:", f)
	}
}
