// Package evidence is the relying service's own offline check of TelcoGuard
// evidence, written from docs/evidence-token.md and docs/api/openapi.yaml.
package evidence

import (
	"context"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"time"
)

// Profile is the only crypto profile this verifier accepts (its own allow-list).
const Profile = "tg-hybrid-1"

const (
	maxTokenBytes = 16 * 1024
	maxSkew       = 10 // seconds
	maxLifetime   = 120
	es256SigLen   = 64
	mldsaSigLen   = 3309
)

// Reason codes are the verify `reasons` of the API contract.
const (
	Malformed           = "malformed"
	UnknownProfile      = "unknown_crypto_profile"
	SignatureSetInvalid = "signature_set_invalid"
	UnknownKey          = "unknown_key"
	KeyRevoked          = "key_revoked"
	SignatureInvalid    = "signature_invalid"
	IssuerMismatch      = "issuer_mismatch"
	TenantMismatch      = "tenant_mismatch"
	AudienceMismatch    = "audience_mismatch"
	PurposeMismatch     = "purpose_mismatch"
	TransactionMismatch = "transaction_mismatch"
	NonceMismatch       = "nonce_mismatch"
	EnvNotAccepted      = "environment_not_accepted"
	IssuedInFuture      = "issued_in_future"
	Expired             = "expired"
	// LocalRule is this service's own stricter rule (step 10), not a contract code.
	LocalRule = "local_rule"
)

// Failure says where the check stopped.
type Failure struct {
	Step   int
	Reason string
	Detail string
}

func (f *Failure) Error() string {
	return fmt.Sprintf("step %d: %s: %s", f.Step, f.Reason, f.Detail)
}

func fail(step int, reason, detail string) *Failure { return &Failure{step, reason, detail} }

// Expected is the verifier's own trusted state. Nothing in it comes from the token.
type Expected struct {
	Issuer, TenantID, Audience string
	Purpose, TxnID, TxnDigest  string
	Nonce, VerificationID      string
}

type Verifier struct {
	Keys       *KeyCache
	AcceptMock bool
	Now        func() time.Time
}

var b64Re = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// decodeB64 accepts unpadded base64url only. Go's decoder would skip line
// breaks, so the alphabet is checked first.
func decodeB64(s string) ([]byte, error) {
	if !b64Re.MatchString(s) {
		return nil, errors.New("not unpadded base64url")
	}
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

type signature struct {
	protected, signature string // as transmitted
	raw                  []byte
	alg, kid, tgks       string
}

// Verify runs steps 1 to 10 of evidence spec section 4. Step 11, consuming the
// nonce, belongs to the caller's database transaction.
func (v *Verifier) Verify(ctx context.Context, token []byte, want Expected) (*Claims, *Failure) {
	payload, sigs, f := parseShape(token)
	if f != nil {
		return nil, f
	}
	if f := parseHeaders(sigs); f != nil {
		return nil, f
	}

	// Step 3: keys of the configured issuer.
	doc, set, err := v.Keys.lookup(ctx, sigs[0].tgks)
	if err != nil {
		return nil, fail(3, UnknownKey, err.Error())
	}
	if set.profile != Profile {
		return nil, fail(3, UnknownKey, "key set belongs to another profile")
	}
	for i := range sigs {
		kid := set.es256Kid
		if sigs[i].alg == "ML-DSA-65" {
			kid = set.mldsaKid
		}
		if sigs[i].kid != kid {
			return nil, fail(3, UnknownKey, "kid is not the key set's key for "+sigs[i].alg)
		}
		if k, ok := doc.keys[kid]; !ok || k.alg != sigs[i].alg {
			return nil, fail(3, UnknownKey, "no published "+sigs[i].alg+" key with that kid")
		}
	}

	// Step 4: key status. The validity window needs iat, which is checked
	// once the payload is authenticated (see below).
	switch set.status {
	case "active", "retired":
	case "revoked":
		return nil, fail(4, KeyRevoked, "key set is revoked")
	default:
		return nil, fail(4, UnknownKey, "key set status is "+set.status)
	}

	// Step 5: both signatures over the bytes as transmitted.
	for _, s := range sigs {
		if !verifyOne(doc.keys[s.kid], []byte(s.protected+"."+payload), s.raw) {
			return nil, fail(5, SignatureInvalid, s.alg+" signature does not verify")
		}
	}

	// Step 6: payload.
	body, err := decodeB64(payload)
	if err != nil {
		return nil, fail(6, Malformed, "payload: "+err.Error())
	}
	c, err := parseClaims(body)
	if err != nil {
		return nil, fail(6, Malformed, err.Error())
	}
	if c.Iat < set.notBefore || c.Iat > set.notAfter {
		return nil, fail(4, UnknownKey, "iat is outside the key set's validity")
	}

	// Step 7: context.
	for _, m := range []struct{ got, want, reason string }{
		{c.Iss, want.Issuer, IssuerMismatch},
		{c.Tid, want.TenantID, TenantMismatch},
		{c.Aud, want.Audience, AudienceMismatch},
		{c.Purpose, want.Purpose, PurposeMismatch},
		{c.TxnID, want.TxnID, TransactionMismatch},
		{c.TxnDigest, want.TxnDigest, TransactionMismatch},
		{c.Nonce, want.Nonce, NonceMismatch},
	} {
		if m.want == "" || m.got != m.want {
			return nil, fail(7, m.reason, "claim differs from this service's own record")
		}
	}

	// Step 8: environment.
	if !v.AcceptMock {
		if c.Env != "production" || slices.ContainsFunc(c.Environments, func(e string) bool { return e != "production" }) {
			return nil, fail(8, EnvNotAccepted, "mock evidence is not accepted")
		}
	}

	// Step 9: time.
	now := time.Now()
	if v.Now != nil {
		now = v.Now()
	}
	// Range first, so that the arithmetic below cannot overflow.
	if c.Iat < 0 || c.Exp < 0 || c.Iat > 1<<40 || c.Exp > 1<<40 {
		return nil, fail(9, Malformed, "iat or exp is out of range")
	}
	if c.Exp-c.Iat > maxLifetime || c.Exp <= c.Iat {
		return nil, fail(9, Malformed, "lifetime is not between 1 and 120 seconds")
	}
	if time.Unix(c.Iat-maxSkew, 0).After(now) {
		return nil, fail(9, IssuedInFuture, "iat is more than 10 s ahead")
	}
	if !now.Before(time.Unix(c.Exp+maxSkew, 0)) {
		return nil, fail(9, Expired, "token has expired")
	}

	// Step 10: policy. possession and decision are constants of the schema; the
	// stricter local rule is that the evidence is for the verification asked about.
	if c.Possession != "verified" || c.Decision != "allow" {
		return nil, fail(10, LocalRule, "not an approval")
	}
	if c.VerificationID != want.VerificationID {
		return nil, fail(10, LocalRule, "evidence is for another verification")
	}
	return c, nil
}

// parseShape is step 1.
func parseShape(token []byte) (string, []signature, *Failure) {
	bad := func(detail string) (string, []signature, *Failure) {
		return "", nil, fail(1, Malformed, detail)
	}
	if len(token) > maxTokenBytes {
		return bad("larger than 16 kB")
	}
	v, err := parseStrict(token)
	if err != nil {
		return bad(err.Error())
	}
	root, ok := v.(map[string]any)
	if !ok || len(root) != 2 {
		return bad("not an object with exactly payload and signatures")
	}
	payload, ok := root["payload"].(string)
	if !ok || !b64Re.MatchString(payload) {
		return bad("payload is not unpadded base64url")
	}
	list, ok := root["signatures"].([]any)
	if !ok || len(list) != 2 {
		return bad("there must be exactly two signatures")
	}
	sigs := make([]signature, 2)
	for i, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok || len(m) != 2 {
			return bad("a signature must have exactly protected and signature")
		}
		protected, ok1 := m["protected"].(string)
		sig, ok2 := m["signature"].(string)
		if !ok1 || !ok2 || !b64Re.MatchString(protected) {
			return bad("protected or signature is missing or not base64url")
		}
		rawSig, err := decodeB64(sig)
		if err != nil {
			return bad("signature: " + err.Error())
		}
		sigs[i] = signature{protected: protected, signature: sig, raw: rawSig}
	}
	return payload, sigs, nil
}

// parseHeaders is step 2.
func parseHeaders(sigs []signature) *Failure {
	for i := range sigs {
		raw, err := decodeB64(sigs[i].protected)
		if err != nil {
			return fail(2, Malformed, "protected header: "+err.Error())
		}
		v, err := parseStrict(raw)
		if err != nil {
			return fail(2, Malformed, "protected header: "+err.Error())
		}
		h, ok := v.(map[string]any)
		if !ok || len(h) != 6 {
			return fail(2, Malformed, "protected header must have exactly six members")
		}
		alg, ok1 := h["alg"].(string)
		kid, ok2 := h["kid"].(string)
		typ, ok3 := h["typ"].(string)
		profile, ok4 := h["tg_profile"].(string)
		tgks, ok5 := h["tg_ks"].(string)
		crit, ok6 := h["crit"].([]any)
		if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) || kid == "" || tgks == "" {
			return fail(2, Malformed, "protected header member missing or of the wrong type")
		}
		if typ != "tg-evidence+jws" || len(crit) != 2 || crit[0] != "tg_profile" || crit[1] != "tg_ks" {
			return fail(2, Malformed, "typ or crit is not the required value")
		}
		if profile != Profile {
			return fail(2, UnknownProfile, "profile is not in the allow-list")
		}
		sigs[i].alg, sigs[i].kid, sigs[i].tgks = alg, kid, tgks
	}
	if sigs[0].tgks != sigs[1].tgks {
		return fail(2, SignatureSetInvalid, "the two headers name different key sets")
	}
	a, b := sigs[0].alg, sigs[1].alg
	if !(a == "ES256" && b == "ML-DSA-65") && !(a == "ML-DSA-65" && b == "ES256") {
		return fail(2, SignatureSetInvalid, "the algorithms must be ES256 and ML-DSA-65")
	}
	return nil
}

func verifyOne(k publicKey, input, sig []byte) bool {
	switch pk := k.key.(type) {
	case *ecdsa.PublicKey:
		if len(sig) != es256SigLen {
			return false
		}
		digest := sha256.Sum256(input)
		return ecdsa.Verify(pk, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	case *mldsa.PublicKey:
		// Pure ML-DSA with an empty context.
		return len(sig) == mldsaSigLen && mldsa.Verify(pk, input, sig, nil) == nil
	}
	return false
}
