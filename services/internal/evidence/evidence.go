// Package evidence signs and verifies tokens of profile tg-hybrid-1 (docs/evidence-token.md).
package evidence

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math/big"
	"slices"
	"strings"
	"time"
)

const (
	Profile = "tg-hybrid-1"
	typ     = "tg-evidence+jws"
	maxSize = 16 << 10
)

var b64 = base64.RawURLEncoding.Strict()

// IsBase64URL says whether s holds nothing but A-Z, a-z, 0-9, "-" and "_".
func IsBase64URL(s string) bool {
	for _, c := range []byte(s) {
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Decode64 is the one way a base64url value from outside is decoded. Go's decoder skips CR and LF even when it is
// strict, so every character is checked first.
func Decode64(s string) ([]byte, error) {
	if !IsBase64URL(s) {
		return nil, errors.New("not base64url")
	}
	return b64.DecodeString(s)
}

type Signature struct {
	Protected string `json:"protected"`
	Signature string `json:"signature"`
}

type Token struct {
	Payload    string      `json:"payload"`
	Signatures []Signature `json:"signatures"`
}

// Signal is the contract's Signal schema.
type Signal struct {
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	Source      string     `json:"source,omitempty"`
	Environment string     `json:"environment,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
	WindowHours int        `json:"window_hours,omitempty"`
}

type Signals struct {
	SimSwap  Signal `json:"sim_swap"`
	Mismatch Signal `json:"network_number_mismatch"`
}

type PossessionCheck struct {
	Source        string    `json:"source"`
	Environment   string    `json:"environment"`
	ObservedAt    time.Time `json:"observed_at"`
	CodeCheckedBy string    `json:"code_checked_by,omitempty"`
}

type Claims struct {
	Iss             string          `json:"iss"`
	Aud             string          `json:"aud"`
	Sub             string          `json:"sub"`
	Tid             string          `json:"tid"`
	Jti             string          `json:"jti"`
	Iat             int64           `json:"iat"`
	Exp             int64           `json:"exp"`
	Env             string          `json:"env"`
	Purpose         string          `json:"purpose"`
	VerificationID  string          `json:"verification_id"`
	TxnID           string          `json:"txn_id"`
	TxnDigest       string          `json:"txn_digest"`
	Nonce           string          `json:"nonce"`
	Method          string          `json:"method"`
	Possession      string          `json:"possession"`
	PossessionCheck PossessionCheck `json:"possession_check"`
	Signals         Signals         `json:"signals"`
	Decision        string          `json:"decision"`
	DecisionSource  string          `json:"decision_source"`
	DecisionReasons []string        `json:"decision_reasons"`
	PolicyVersion   int             `json:"policy_version"`
	CryptoProfile   string          `json:"crypto_profile"`
}

type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
	Pub string `json:"pub,omitempty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

type KeySet struct {
	ID        string `json:"tg_ks"`
	Profile   string `json:"crypto_profile"`
	ES256Kid  string `json:"es256_kid"`
	MLDSAKid  string `json:"mldsa65_kid"`
	Status    string `json:"status"`
	NotBefore int64  `json:"not_before"`
	NotAfter  int64  `json:"not_after"`
}

type KeySetDocument struct {
	Keys    []JWK    `json:"keys"`
	KeySets []KeySet `json:"tg_key_sets"`
}

type SigningKeys struct {
	KeySet string
	ES256  *ecdsa.PrivateKey
	MLDSA  *mldsa.PrivateKey
}

type header struct {
	Alg     string   `json:"alg"`
	Kid     string   `json:"kid"`
	Typ     string   `json:"typ"`
	Profile string   `json:"tg_profile"`
	KeySet  string   `json:"tg_ks"`
	Crit    []string `json:"crit"`
}

func kids(keySet string) (string, string) { return keySet + "-es256", keySet + "-mldsa65" }

// PublicJWKs returns the published form of a key pair.
func PublicJWKs(keySet string, ec *ecdsa.PublicKey, pq *mldsa.PublicKey) (JWK, JWK) {
	ecKid, pqKid := kids(keySet)
	point, err := ec.Bytes() // 0x04 || X || Y
	if err != nil {
		panic(err)
	}
	return JWK{Kty: "EC", Crv: "P-256", X: b64.EncodeToString(point[1:33]), Y: b64.EncodeToString(point[33:]), Kid: ecKid, Alg: "ES256", Use: "sig"},
		JWK{Kty: "AKP", Pub: b64.EncodeToString(pq.Bytes()), Kid: pqKid, Alg: "ML-DSA-65", Use: "sig"}
}

// Sign produces exactly two signatures over the same payload.
func Sign(c Claims, k SigningKeys) (Token, error) {
	payload, err := json.Marshal(c)
	if err != nil {
		return Token{}, err
	}
	t := Token{Payload: b64.EncodeToString(payload)}
	ecKid, pqKid := kids(k.KeySet)
	for _, alg := range []struct{ alg, kid string }{{"ES256", ecKid}, {"ML-DSA-65", pqKid}} {
		h, err := json.Marshal(header{alg.alg, alg.kid, typ, Profile, k.KeySet, []string{"tg_profile", "tg_ks"}})
		if err != nil {
			return Token{}, err
		}
		protected := b64.EncodeToString(h)
		input := []byte(protected + "." + t.Payload)
		var sig []byte
		if alg.alg == "ES256" {
			digest := sha256.Sum256(input)
			r, s, err := ecdsa.Sign(rand.Reader, k.ES256, digest[:])
			if err != nil {
				return Token{}, err
			}
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
		} else if sig, err = k.MLDSA.Sign(nil, input, &mldsa.Options{}); err != nil {
			return Token{}, err
		}
		t.Signatures = append(t.Signatures, Signature{protected, b64.EncodeToString(sig)})
	}
	return t, nil
}

// Expect is the verifier's own trusted state; nothing here comes from the token.
type Expect struct {
	Issuer, Tenant, Audience, Purpose, TxnID, TxnDigest, Nonce string
	Environments                                               []string
	Now                                                        time.Time
	Skew                                                       time.Duration // 0 online, 10 s offline
}

type Result struct {
	SignatureStatus string   // valid, invalid, not_checked
	ExpiryStatus    string   // current, expired, not_checked
	Reasons         []string // empty means the token passed steps 1 to 10
	Claims          *Claims
}

func (r Result) OK() bool { return len(r.Reasons) == 0 }

func fail(status, reason string) Result {
	return Result{SignatureStatus: status, ExpiryStatus: "not_checked", Reasons: []string{reason}}
}

// Verify performs steps 1 to 10 of the token spec. Consuming the nonce (step 11) is the caller's.
func Verify(raw []byte, keys KeySetDocument, want Expect) Result {
	// 1. size and shape
	var t Token
	if len(raw) > maxSize || Strict(raw, &t) != nil || t.Payload == "" || len(t.Signatures) != 2 {
		return fail("not_checked", "malformed")
	}
	// the form of all five parts, before anything is made of any of them
	for _, part := range []string{t.Payload, t.Signatures[0].Protected, t.Signatures[0].Signature,
		t.Signatures[1].Protected, t.Signatures[1].Signature} {
		if b, err := Decode64(part); err != nil || len(b) == 0 {
			return fail("not_checked", "malformed")
		}
	}
	// 2. headers
	var heads [2]header
	for i, s := range t.Signatures {
		hb, err := Decode64(s.Protected)
		if err != nil {
			return fail("not_checked", "malformed")
		}
		var members map[string]any
		if Strict(hb, &members) != nil {
			return fail("not_checked", "malformed")
		}
		if p, ok := members["tg_profile"].(string); ok && p != Profile {
			return fail("not_checked", "unknown_crypto_profile")
		}
		if Strict(hb, &heads[i]) != nil || heads[i].Typ != typ || heads[i].Profile != Profile || heads[i].KeySet == "" ||
			!slices.Equal(heads[i].Crit, []string{"tg_profile", "tg_ks"}) {
			return fail("not_checked", "malformed")
		}
	}
	algs := []string{heads[0].Alg, heads[1].Alg}
	slices.Sort(algs)
	if heads[0].KeySet != heads[1].KeySet || !slices.Equal(algs, []string{"ES256", "ML-DSA-65"}) {
		return fail("not_checked", "signature_set_invalid")
	}
	// 3. keys, from the configured issuer's document
	var set *KeySet
	for i := range keys.KeySets {
		if keys.KeySets[i].ID == heads[0].KeySet && keys.KeySets[i].Profile == Profile {
			set = &keys.KeySets[i]
		}
	}
	if set == nil {
		return fail("not_checked", "unknown_key")
	}
	jwks := [2]JWK{}
	for i, h := range heads {
		wantKid := set.ES256Kid
		if h.Alg == "ML-DSA-65" {
			wantKid = set.MLDSAKid
		}
		j := slices.IndexFunc(keys.Keys, func(k JWK) bool { return k.Kid == h.Kid })
		if h.Kid != wantKid || j < 0 || keys.Keys[j].Alg != h.Alg {
			return fail("not_checked", "unknown_key")
		}
		jwks[i] = keys.Keys[j]
	}
	// 4. key status
	if set.Status == "revoked" {
		return fail("not_checked", "key_revoked")
	}
	if set.Status != "active" && set.Status != "retired" {
		return fail("not_checked", "unknown_key")
	}
	// 5. both signatures over the bytes as transmitted
	for i, s := range t.Signatures {
		sig, err := Decode64(s.Signature)
		if err != nil || !check(jwks[i], []byte(s.Protected+"."+t.Payload), sig) {
			return fail("invalid", "signature_invalid")
		}
	}
	// 6. claims
	payload, err := Decode64(t.Payload)
	if err != nil {
		return fail("valid", "malformed")
	}
	var c Claims
	if Strict(payload, &c) != nil || !c.wellFormed() {
		return fail("valid", "malformed")
	}
	if c.Iat < set.NotBefore || c.Iat > set.NotAfter {
		return fail("valid", "unknown_key")
	}
	// 7 to 10: every failure is listed, in the order of the contract's enum
	res := Result{SignatureStatus: "valid", ExpiryStatus: "current", Claims: &c}
	bad := func(cond bool, reason string) {
		if cond {
			res.Reasons = append(res.Reasons, reason)
		}
	}
	bad(c.Iss != want.Issuer, "issuer_mismatch")
	bad(c.Tid != want.Tenant, "tenant_mismatch")
	bad(c.Aud != want.Audience, "audience_mismatch")
	bad(c.Purpose != want.Purpose, "purpose_mismatch")
	bad(c.TxnID != want.TxnID || c.TxnDigest != want.TxnDigest, "transaction_mismatch")
	bad(c.Nonce != want.Nonce, "nonce_mismatch")
	envs := []string{c.Env, c.PossessionCheck.Environment}
	for _, s := range []Signal{c.Signals.SimSwap, c.Signals.Mismatch} {
		if s.Environment != "" {
			envs = append(envs, s.Environment)
		}
	}
	bad(slices.ContainsFunc(envs, func(e string) bool { return !slices.Contains(want.Environments, e) }), "environment_not_accepted")
	bad(time.Unix(c.Iat, 0).After(want.Now.Add(want.Skew)), "issued_in_future")
	if !want.Now.Before(time.Unix(c.Exp, 0).Add(want.Skew)) {
		res.ExpiryStatus = "expired"
		bad(true, "expired")
	}
	return res
}

func (c *Claims) wellFormed() bool {
	return c.Iss != "" && c.Aud != "" && c.Sub != "" && c.Tid != "" && c.Jti != "" && c.Iat > 0 && c.Exp > c.Iat &&
		c.Exp-c.Iat <= 120 && c.Env != "" && c.Purpose != "" && c.VerificationID != "" && c.TxnID != "" &&
		c.TxnDigest != "" && c.Nonce != "" && c.Method != "" && c.Possession == "verified" && c.Decision == "allow" &&
		(c.DecisionSource == "policy" || c.DecisionSource == "manual_review") && c.CryptoProfile == Profile &&
		c.PossessionCheck.Source != "" && c.PossessionCheck.Environment != "" && !c.PossessionCheck.ObservedAt.IsZero() &&
		c.Signals.SimSwap.State != "" && c.Signals.Mismatch.State != "" && c.PolicyVersion > 0 &&
		IsBase64URL(c.TxnDigest) && IsBase64URL(c.Nonce) && IsBase64URL(c.Jti) &&
		IsBase64URL(strings.TrimPrefix(c.Sub, "psub_"))
}

func check(k JWK, input, sig []byte) bool {
	switch k.Alg {
	case "ES256":
		x, errX := Decode64(k.X)
		y, errY := Decode64(k.Y)
		if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 || len(sig) != 64 || k.Kty != "EC" || k.Crv != "P-256" {
			return false
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		if err != nil {
			return false
		}
		digest := sha256.Sum256(input)
		return ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	case "ML-DSA-65":
		raw, err := Decode64(k.Pub)
		if err != nil || k.Kty != "AKP" {
			return false
		}
		pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw)
		return err == nil && mldsa.Verify(pub, input, sig, &mldsa.Options{}) == nil
	}
	return false
}

// Strict decodes exactly one JSON value: member names are case-sensitive, none unknown and none repeated.
func Strict(raw []byte, v any) error {
	return jsonv2.Unmarshal(raw, v, jsonv2.RejectUnknownMembers(true))
}
