package evidence_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../docs/examples/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The published vector was signed with OpenSSL; our verifier must accept it with a fixed clock.
func TestPublishedVector(t *testing.T) {
	var keysDoc evidence.KeySetDocument
	var c evidence.Claims
	if err := json.Unmarshal(read(t, "evidence-example-jwks.json"), &keysDoc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(read(t, "evidence-example-claims.json"), &c); err != nil {
		t.Fatal(err)
	}
	want := expectFor(c)
	got := evidence.Verify(read(t, "evidence-example.json"), keysDoc, want)
	if !got.OK() || got.SignatureStatus != "valid" || got.ExpiryStatus != "current" {
		t.Fatalf("%+v", got)
	}
}

func expectFor(c evidence.Claims) evidence.Expect {
	return evidence.Expect{Issuer: c.Iss, Tenant: c.Tid, Audience: c.Aud, Purpose: c.Purpose, TxnID: c.TxnID,
		TxnDigest: c.TxnDigest, Nonce: c.Nonce, Environments: []string{"mock"}, Now: time.Unix(c.Iat+1, 0)}
}

var now = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

func sample() evidence.Claims {
	at := now
	return evidence.Claims{Iss: "https://mock.telcoguard.example", Aud: "routekit", Sub: "psub_q7Xk2mP9sL4vN8rT1wY6zA",
		Tid: "ten_0197f3a2b4c77d0e9a115f2b3c4d5e6f", Jti: "Jt3nV8pQ2xLm5rK9sW1yBg", Iat: now.Unix(), Exp: now.Unix() + 120,
		Env: "mock", Purpose: "transaction", VerificationID: "vrf_0197f3a2b4c77d0e9a115f2b3c4d5e6f", TxnID: "txn_1",
		TxnDigest: "8PSUMdbQeCkW8sN99blio83e6b4H0yAP_PqD7QFP9b8", Nonce: "q1Zr8m0n3bXk5Tq2LwE7cA", Method: "sms_otp",
		Possession: "verified", PossessionCheck: evidence.PossessionCheck{Source: "mock-sms", Environment: "mock", ObservedAt: now},
		Signals: evidence.Signals{SimSwap: evidence.Signal{State: "not_detected", Source: "mock-camara", Environment: "mock", ObservedAt: &at, WindowHours: 240},
			Mismatch: evidence.Signal{State: "not_checked", Reason: "not_requested"}},
		Decision: "allow", DecisionSource: "policy", DecisionReasons: []string{}, PolicyVersion: 1, CryptoProfile: evidence.Profile}
}

func TestDualSignatureAndContextNegatives(t *testing.T) {
	ring, err := keys.New(now)
	if err != nil {
		t.Fatal(err)
	}
	other, err := keys.New(now)
	if err != nil {
		t.Fatal(err)
	}
	c := sample()
	tok, err := ring.Sign(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := other.Sign(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := expectFor(c)
	verify := func(x evidence.Token, w evidence.Expect) evidence.Result {
		raw, _ := json.Marshal(x)
		return evidence.Verify(raw, published(ring), w)
	}
	if got := verify(tok, want); !got.OK() {
		t.Fatalf("good token refused: %+v", got)
	}
	clone := func() evidence.Token {
		return evidence.Token{Payload: tok.Payload, Signatures: slices.Clone(tok.Signatures)}
	}
	flip := func(s string) string {
		b, _ := base64.RawURLEncoding.DecodeString(s)
		b[len(b)/2] ^= 1
		return base64.RawURLEncoding.EncodeToString(b)
	}
	header := func(s string, old, new string) string {
		b, _ := base64.RawURLEncoding.DecodeString(s)
		return base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(b), old, new, 1)))
	}
	cases := []struct {
		name, reason string
		change       func(*evidence.Token)
	}{
		{"ES256 missing", "malformed", func(x *evidence.Token) { x.Signatures = x.Signatures[1:] }},
		{"ML-DSA missing", "malformed", func(x *evidence.Token) { x.Signatures = x.Signatures[:1] }},
		{"third signature", "malformed", func(x *evidence.Token) { x.Signatures = append(x.Signatures, x.Signatures[0]) }},
		{"ES256 twice", "signature_set_invalid", func(x *evidence.Token) { x.Signatures[1] = x.Signatures[0] }},
		{"ML-DSA twice", "signature_set_invalid", func(x *evidence.Token) { x.Signatures[0] = x.Signatures[1] }},
		{"ES256 wrong", "signature_invalid", func(x *evidence.Token) { x.Signatures[0].Signature = flip(x.Signatures[0].Signature) }},
		{"ML-DSA wrong", "signature_invalid", func(x *evidence.Token) { x.Signatures[1].Signature = flip(x.Signatures[1].Signature) }},
		{"signatures swapped", "signature_invalid", func(x *evidence.Token) {
			x.Signatures[0].Signature, x.Signatures[1].Signature = x.Signatures[1].Signature, x.Signatures[0].Signature
		}},
		{"ES256 from another key", "signature_invalid", func(x *evidence.Token) { x.Signatures[0].Signature = foreign.Signatures[0].Signature }},
		{"ML-DSA from another key", "signature_invalid", func(x *evidence.Token) { x.Signatures[1].Signature = foreign.Signatures[1].Signature }},
		{"payload changed", "signature_invalid", func(x *evidence.Token) { x.Payload = header(x.Payload, "txn_1", "txn_2") }},
		{"unknown profile", "unknown_crypto_profile", func(x *evidence.Token) {
			x.Signatures[1].Protected = header(x.Signatures[1].Protected, evidence.Profile, "tg-hybrid-2")
		}},
		{"extra header", "malformed", func(x *evidence.Token) {
			x.Signatures[0].Protected = header(x.Signatures[0].Protected, `{`, `{"jku":"https://x.example",`)
		}},
		{"duplicate header", "malformed", func(x *evidence.Token) {
			x.Signatures[0].Protected = header(x.Signatures[0].Protected, `{`, `{"alg":"none",`)
		}},
		{"other key set", "unknown_key", func(x *evidence.Token) { *x = foreign }},
	}
	for _, tc := range cases {
		x := clone()
		tc.change(&x)
		got := verify(x, want)
		if !slices.Equal(got.Reasons, []string{tc.reason}) || got.ExpiryStatus != "not_checked" || got.Claims != nil {
			t.Errorf("%s: %+v, want %s", tc.name, got, tc.reason)
		}
	}
	for _, raw := range []string{`{}`, `[]`, `{"payload":"a","signatures":[{},{}],"header":{}}`,
		`{"Payload":"a","signatures":[{},{}]}`, strings.Repeat("x", 17000)} {
		if got := evidence.Verify([]byte(raw), published(ring), want); !slices.Equal(got.Reasons, []string{"malformed"}) {
			t.Errorf("%.40s: %v", raw, got.Reasons)
		}
	}
	for _, tc := range []struct {
		reason string
		change func(*evidence.Expect)
	}{
		{"issuer_mismatch", func(w *evidence.Expect) { w.Issuer = "https://other.example" }},
		{"tenant_mismatch", func(w *evidence.Expect) { w.Tenant = "ten_other" }},
		{"audience_mismatch", func(w *evidence.Expect) { w.Audience = "demo-shop" }},
		{"purpose_mismatch", func(w *evidence.Expect) { w.Purpose = "login" }},
		{"transaction_mismatch", func(w *evidence.Expect) { w.TxnDigest = "x" }},
		{"transaction_mismatch", func(w *evidence.Expect) { w.TxnID = "x" }},
		{"nonce_mismatch", func(w *evidence.Expect) { w.Nonce = "x" }},
		{"environment_not_accepted", func(w *evidence.Expect) { w.Environments = []string{"production"} }},
		{"issued_in_future", func(w *evidence.Expect) { w.Now = now.Add(-time.Second) }},
		{"expired", func(w *evidence.Expect) { w.Now = now.Add(120 * time.Second) }},
	} {
		w := want
		tc.change(&w)
		if got := verify(tok, w); !slices.Equal(got.Reasons, []string{tc.reason}) {
			t.Errorf("%s: %v", tc.reason, got.Reasons)
		}
	}
	// offline verifiers may allow 10 s of skew
	w := want
	w.Now, w.Skew = now.Add(129*time.Second), 10*time.Second
	if !verify(tok, w).OK() {
		t.Error("skew not honoured")
	}
	// revoked and not-yet-active key sets
	id := published(ring).KeySets[0].ID
	for status, reason := range map[string]string{"revoked": "key_revoked", "next": "unknown_key"} {
		ring.SetStatus(id, status)
		if got := verify(tok, want); !slices.Equal(got.Reasons, []string{reason}) {
			t.Errorf("%s key: %v", status, got.Reasons)
		}
		if _, err := ring.Sign(c, nil); err == nil {
			t.Errorf("%s key still signs", status)
		}
	}
	ring.SetStatus(id, "retired")
	if !verify(tok, want).OK() {
		t.Error("retired key must still verify")
	}
}

// Step 8: every environment in the evidence must be one the verifier accepts, the nested ones too.
func TestEveryEnvironmentMustBeAccepted(t *testing.T) {
	ring, err := keys.New(now)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*evidence.Claims){
		"env":              func(c *evidence.Claims) { c.Env = "production" },
		"possession_check": func(c *evidence.Claims) { c.PossessionCheck.Environment = "production" },
		"sim_swap":         func(c *evidence.Claims) { c.Signals.SimSwap.Environment = "production" },
		"network_number_mismatch": func(c *evidence.Claims) {
			c.Signals.Mismatch = c.Signals.SimSwap
			c.Signals.Mismatch.Environment = "production"
		},
	} {
		c := sample()
		change(&c)
		tok, err := ring.Sign(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(tok)
		want := expectFor(c) // accepts mock only
		if got := evidence.Verify(raw, published(ring), want); !slices.Equal(got.Reasons, []string{"environment_not_accepted"}) {
			t.Errorf("production %s, mock verifier: %v", name, got.Reasons)
		}
	}
}

func published(r *keys.Ring) evidence.KeySetDocument {
	doc, err := r.Published(nil)
	if err != nil {
		panic(err)
	}
	return doc
}
