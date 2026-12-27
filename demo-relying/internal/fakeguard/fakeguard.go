// Package fakeguard is a stand-in for TelcoGuard used only by tests. It was
// written from the specification documents and shares no code with TelcoGuard.
package fakeguard

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	Issuer   = "https://mock.telcoguard.example"
	TenantID = "ten_0197f3a2b4c77d0e9a115f2b3c4d5e6f"
	Audience = "routekit"
)

var b64 = base64.RawURLEncoding

// Signer holds one mock key pair.
type Signer struct {
	ec                 *ecdsa.PrivateKey
	ml                 *mldsa.PrivateKey
	TGKS, ECKid, MLKid string
	Status             string // of the key set, as published
}

func NewSigner() *Signer {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	ml, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		panic(err)
	}
	return &Signer{ec: ec, ml: ml, TGKS: "ks-test", ECKid: "es-test", MLKid: "ml-test", Status: "active"}
}

// JWKS is the published key document.
func (s *Signer) JWKS() []byte {
	point, err := s.ec.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	b, _ := json.Marshal(map[string]any{
		"keys": []any{
			map[string]any{"kty": "EC", "crv": "P-256", "x": b64.EncodeToString(point[1:33]), "y": b64.EncodeToString(point[33:]), "kid": s.ECKid, "alg": "ES256", "use": "sig"},
			map[string]any{"kty": "AKP", "alg": "ML-DSA-65", "pub": b64.EncodeToString(s.ml.PublicKey().Bytes()), "kid": s.MLKid, "use": "sig"},
		},
		"tg_key_sets": []any{map[string]any{
			"tg_ks": s.TGKS, "crypto_profile": "tg-hybrid-1", "es256_kid": s.ECKid, "mldsa65_kid": s.MLKid,
			"status": s.Status, "not_before": time.Now().Add(-10 * 365 * 24 * time.Hour).Unix(), "not_after": time.Now().Add(10 * 365 * 24 * time.Hour).Unix(),
		}},
	})
	return b
}

// Token is the General JSON Serialization of evidence.
type Token struct {
	Payload    string      `json:"payload"`
	Signatures []Signature `json:"signatures"`
}

type Signature struct {
	Protected string `json:"protected"`
	Signature string `json:"signature"`
}

func (s *Signer) Header(alg string) map[string]any {
	kid := s.ECKid
	if alg == "ML-DSA-65" {
		kid = s.MLKid
	}
	return map[string]any{"alg": alg, "kid": kid, "typ": "tg-evidence+jws", "tg_profile": "tg-hybrid-1", "tg_ks": s.TGKS, "crit": []string{"tg_profile", "tg_ks"}}
}

// SignOne signs payload (base64url) under the given header with the key of alg.
func (s *Signer) SignOne(alg string, header map[string]any, payload string) Signature {
	h, err := json.Marshal(header)
	if err != nil {
		panic(err)
	}
	protected := b64.EncodeToString(h)
	input := []byte(protected + "." + payload)
	var sig []byte
	if alg == "ES256" {
		d := sha256.Sum256(input)
		r, sv, err := ecdsa.Sign(rand.Reader, s.ec, d[:])
		if err != nil {
			panic(err)
		}
		sig = append(r.FillBytes(make([]byte, 32)), sv.FillBytes(make([]byte, 32))...)
	} else {
		sig, err = s.ml.Sign(nil, input, &mldsa.Options{})
		if err != nil {
			panic(err)
		}
	}
	return Signature{protected, b64.EncodeToString(sig)}
}

func (s *Signer) SignPayload(payload []byte) Token {
	p := b64.EncodeToString(payload)
	return Token{p, []Signature{s.SignOne("ES256", s.Header("ES256"), p), s.SignOne("ML-DSA-65", s.Header("ML-DSA-65"), p)}}
}

func (s *Signer) Sign(claims map[string]any) Token {
	b, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	return s.SignPayload(b)
}

// Claims is a complete, valid set of claims.
func Claims(verificationID, txnID, digest, nonce string, now time.Time) map[string]any {
	at := now.UTC().Format(time.RFC3339)
	return map[string]any{
		"iss": Issuer, "aud": Audience, "sub": "psub_" + rand.Text()[:22], "tid": TenantID, "jti": rand.Text()[:22],
		"iat": now.Unix(), "exp": now.Unix() + 120, "env": "mock", "purpose": "transaction",
		"verification_id": verificationID, "txn_id": txnID, "txn_digest": digest, "nonce": nonce,
		"method": "sms_otp", "possession": "verified",
		"possession_check": map[string]any{"source": "mock-sms", "environment": "mock", "observed_at": at, "code_checked_by": "telcoguard"},
		"signals": map[string]any{
			"sim_swap":                map[string]any{"state": "not_detected", "source": "mock-camara", "environment": "mock", "observed_at": at, "window_hours": 240},
			"network_number_mismatch": map[string]any{"state": "not_checked", "reason": "not_requested"},
		},
		"decision": "allow", "decision_source": "policy", "decision_reasons": []string{"network_number_mismatch_not_checked"},
		"policy_version": 1, "crypto_profile": "tg-hybrid-1",
	}
}

type verification struct {
	txnID, digest, status string
	latestJTI             string
	blocked               bool
}

// Server imitates the four endpoints the relying service uses.
type Server struct {
	Signer *Signer

	mu            sync.Mutex
	verifications map[string]*verification
	consumed      map[string]bool
	Issues        int
	Verifies      int
	KeyFetches    int
	LastToken     []byte

	// Test controls, set before requests are made.
	EditClaims  func(map[string]any)                        // change the claims before signing
	Tamper      func(*Token)                                // change the token before it is returned
	VerifyHook  func(w http.ResponseWriter) bool            // answer online verify instead; true if it did
	AlwaysValid bool                                        // online verify accepts anything
	IssueStatus func(attempt int) (status int, code string) // non-zero status refuses issue
	KeysDown    bool
	KeyFailures int // this many key fetches fail first
	OnIssued    func(verificationID string, token []byte)
}

func NewServer() *Server {
	return &Server{Signer: NewSigner(), verifications: map[string]*verification{}, consumed: map[string]bool{}}
}

// NewVerification adds a finished verification bound to a transaction and
// returns its id. status is the view status.
func (f *Server) NewVerification(txnID, digest, status string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b [16]byte
	rand.Read(b[:])
	const hexdigits = "0123456789abcdef"
	var sb strings.Builder
	sb.WriteString("vrf_")
	for _, c := range b {
		sb.WriteByte(hexdigits[c>>4])
		sb.WriteByte(hexdigits[c&15])
	}
	f.verifications[sb.String()] = &verification{txnID: txnID, digest: digest, status: status}
	return sb.String()
}

func (f *Server) Block(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifications[id].blocked = true
}

// Supersede records a newer issue, as if another one had been requested.
func (f *Server) Supersede(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verifications[id].latestJTI = "newer"
}

func (f *Server) Counts() (issues, verifies int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Issues, f.Verifies
}

func problem(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code})
}

func (f *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/telcoguard/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.KeyFetches++
		if f.KeyFailures > 0 || f.KeysDown {
			f.KeyFailures--
			problem(w, 503, "service_unavailable")
			return
		}
		w.Write(f.Signer.JWKS())
	})
	mux.HandleFunc("GET /v1/verifications/{id}/result", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		v := f.verifications[r.PathValue("id")]
		if v == nil {
			problem(w, 404, "not_found")
			return
		}
		decision := "deny"
		if v.status == "verified" || v.status == "approved" {
			decision = "allow"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"verification_id": r.PathValue("id"), "status": v.status, "purpose": "transaction", "audience": Audience,
			"possession": "verified", "decision": decision,
			"evidence": map[string]any{"state": "not_issued", "collect_by": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)},
		})
	})
	mux.HandleFunc("POST /v1/verifications/{id}/evidence", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Nonce       string
			Transaction struct{ ID, Digest string }
		}
		json.NewDecoder(r.Body).Decode(&in)
		id := r.PathValue("id")
		f.mu.Lock()
		f.Issues++
		attempt, v := f.Issues, f.verifications[id]
		f.mu.Unlock()
		if f.IssueStatus != nil {
			if status, code := f.IssueStatus(attempt); status != 0 {
				problem(w, status, code)
				return
			}
		}
		if v == nil {
			problem(w, 404, "not_found")
			return
		}
		if in.Transaction.ID != v.txnID || in.Transaction.Digest != v.digest {
			problem(w, 422, "transaction_mismatch")
			return
		}
		claims := Claims(id, v.txnID, v.digest, in.Nonce, time.Now())
		if f.EditClaims != nil {
			f.EditClaims(claims)
		}
		token := f.Signer.Sign(claims)
		if f.Tamper != nil {
			f.Tamper(&token)
		}
		raw, _ := json.Marshal(token)
		f.mu.Lock()
		v.latestJTI = claims["jti"].(string)
		f.LastToken = raw
		f.mu.Unlock()
		if f.OnIssued != nil {
			f.OnIssued(id, raw)
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"evidence": json.RawMessage(raw)})
	})
	mux.HandleFunc("POST /v1/evidence/verify", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.Verifies++
		f.mu.Unlock()
		if f.VerifyHook != nil && f.VerifyHook(w) {
			return
		}
		var in struct {
			Evidence    Token
			Nonce       string
			Accepted    []string `json:"accepted_environments"`
			Transaction struct{ ID, Digest string }
		}
		json.Unmarshal(body, &in)
		var claims struct {
			Env            string
			Possession     struct{ Environment string } `json:"possession_check"`
			Signals        map[string]struct{ Environment string }
			Jti            string
			Nonce          string
			VerificationID string `json:"verification_id"`
			TxnDigest      string `json:"txn_digest"`
		}
		p, _ := b64.DecodeString(in.Evidence.Payload)
		json.Unmarshal(p, &claims)

		f.mu.Lock()
		defer f.mu.Unlock()
		reasons := []string{}
		v := f.verifications[claims.VerificationID]
		if !f.AlwaysValid {
			switch {
			case !accepted(in.Accepted, claims.Env, claims.Possession.Environment,
				claims.Signals["sim_swap"].Environment, claims.Signals["network_number_mismatch"].Environment):
				reasons = append(reasons, "environment_not_accepted")
			case v == nil || len(in.Evidence.Signatures) != 2:
				reasons = append(reasons, "malformed")
			case claims.TxnDigest != in.Transaction.Digest:
				reasons = append(reasons, "transaction_mismatch")
			case claims.Nonce != in.Nonce:
				reasons = append(reasons, "nonce_mismatch")
			case v.latestJTI != claims.Jti:
				reasons = append(reasons, "superseded")
			case v.blocked:
				reasons = append(reasons, "evidence_blocked")
			case f.consumed[claims.Jti]:
				reasons = append(reasons, "replayed")
			}
		}
		if len(reasons) == 0 {
			f.consumed[claims.Jti] = true
		}
		json.NewEncoder(w).Encode(map[string]any{"valid": len(reasons) == 0, "reasons": reasons, "signature_status": "valid", "expiry_status": "current"})
	})
	return mux
}

// accepted reports whether every environment named is in the list.
func accepted(list []string, named ...string) bool {
	for _, e := range named {
		if e != "" && !slices.Contains(list, e) {
			return false
		}
	}
	return true
}
