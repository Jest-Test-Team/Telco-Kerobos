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

// Failure says where the check stopped. With Incomplete it is no answer, neither
// pass nor refusal, because the keys could not be obtained; Reason is then empty.
type Failure struct {
	Step       int
	Reason     string
	Detail     string
	Incomplete bool
}

func (f *Failure) Error() string {
	if f.Incomplete {
		return fmt.Sprintf("step %d: not completed: %s", f.Step, f.Detail)
	}
	return fmt.Sprintf("step %d: %s: %s", f.Step, f.Reason, f.Detail)
}

func fail(step int, reason, detail string) *Failure {
	return &Failure{Step: step, Reason: reason, Detail: detail}
}

// Expected is the verifier's own trusted state. Nothing in it comes from the token.
type Expected struct {
	Issuer, TenantID, Audience string
	Purpose, TxnID, TxnDigest  string
	Nonce, VerificationID      string
}

type Verifier struct {
	Keys *KeyCache
	// Accepted is the configured list of accepted environments. The same list
	// is sent to online verify as accepted_environments.
	Accepted []string
	Now      func() time.Time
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
	raw, header          []byte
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

	// Steps 3 and 4: keys of the configured issuer and their status.
	doc, set, f := v.keys(ctx, sigs, nil)
	if f != nil {
		return nil, f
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
	// The rest of step 4: the validity window needs iat.
	if c.Iat < set.notBefore || c.Iat > set.notAfter {
		if _, _, f := v.keys(ctx, sigs, &c.Iat); f != nil {
			return nil, f
		}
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

	// Step 8: environment. The top-level value, possession_check's and that of
	// every signal that has one must all be accepted.
	for _, e := range append([]string{c.Env}, c.Environments...) {
		if !slices.Contains(v.Accepted, e) {
			return nil, fail(8, EnvNotAccepted, e+" is not an accepted environment")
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

// keys finds the key set both headers name and checks its keys and status. With
// iat it also checks the set's validity window.
func (v *Verifier) keys(ctx context.Context, sigs []signature, iat *int64) (*keyDocument, keySet, *Failure) {
	find := func(doc *keyDocument) (keySet, string) {
		set, ok := doc.sets[sigs[0].tgks]
		if !ok {
			return set, "key set is not published by the configured issuer"
		}
		if set.profile != Profile {
			return set, "key set belongs to another profile"
		}
		for _, s := range sigs {
			kid := set.es256Kid
			if s.alg == "ML-DSA-65" {
				kid = set.mldsaKid
			}
			if s.kid == "" || s.kid != kid {
				return set, "kid is not the key set's key for " + s.alg
			}
			if k, ok := doc.keys[kid]; !ok || k.alg != s.alg {
				return set, "no published " + s.alg + " key with that kid"
			}
		}
		switch set.status {
		case "active", "retired", "revoked":
		default:
			return set, "key set status is " + set.status
		}
		if iat != nil && (*iat < set.notBefore || *iat > set.notAfter) {
			return set, "iat is outside the key set's validity"
		}
		return set, ""
	}
	doc, err := v.Keys.lookup(ctx, func(d *keyDocument) bool { _, why := find(d); return why == "" })
	if err != nil {
		return nil, keySet{}, &Failure{Step: 3, Detail: err.Error(), Incomplete: true}
	}
	set, why := find(doc)
	if why != "" {
		return nil, set, fail(3, UnknownKey, why)
	}
	if set.status == "revoked" {
		return nil, set, fail(4, KeyRevoked, "key set is revoked")
	}
	return doc, set, nil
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
	if _, err := decodeB64(payload); !ok || err != nil {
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
		if !ok1 || !ok2 {
			return bad("protected or signature is missing")
		}
		header, err := decodeB64(protected)
		if err != nil {
			return bad("protected header: " + err.Error())
		}
		rawSig, err := decodeB64(sig)
		if err != nil {
			return bad("signature: " + err.Error())
		}
		sigs[i] = signature{protected: protected, signature: sig, raw: rawSig, header: header}
	}
	return payload, sigs, nil
}

// parseHeaders is step 2, with the reasons tabulated in evidence spec section 4.
// The first header is examined completely before the second.
func parseHeaders(sigs []signature) *Failure {
	for i := range sigs {
		v, err := parseStrict(sigs[i].header)
		if err != nil {
			return fail(2, Malformed, "protected header: "+err.Error())
		}
		h, ok := v.(map[string]any)
		if !ok {
			return fail(2, Malformed, "protected header is not an object")
		}
		profile, ok := h["tg_profile"].(string)
		if !ok {
			return fail(2, Malformed, "tg_profile is missing or not a string")
		}
		if profile != Profile {
			return fail(2, UnknownProfile, "profile is not in the allow-list")
		}
		for name, value := range h {
			ok := false
			switch name {
			case "alg", "kid", "typ", "tg_profile", "tg_ks":
				_, ok = value.(string)
			case "crit":
				_, ok = value.([]any)
			}
			if !ok {
				return fail(2, Malformed, "protected header has an unknown member or one of the wrong type")
			}
		}
		crit, _ := h["crit"].([]any)
		tgks, _ := h["tg_ks"].(string)
		if h["typ"] != "tg-evidence+jws" || tgks == "" || len(crit) != 2 || crit[0] != "tg_profile" || crit[1] != "tg_ks" {
			return fail(2, Malformed, "typ, tg_ks or crit is not as required")
		}
		sigs[i].tgks = tgks
		sigs[i].alg, _ = h["alg"].(string)
		sigs[i].kid, _ = h["kid"].(string) // a missing kid fails at step 3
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
