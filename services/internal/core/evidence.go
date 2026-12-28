package core

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type IssueRequest struct {
	Nonce       string      `json:"nonce"`
	Transaction Transaction `json:"transaction"`
}

type Issued struct {
	Evidence  evidence.Token `json:"evidence"`
	IssuedAt  time.Time      `json:"issued_at"`
	ExpiresAt time.Time      `json:"expires_at"`
}

var nonceR = regexp.MustCompile(`^[A-Za-z0-9_-]{22,128}$`)

func checkBinding(nonce string, t Transaction) error {
	if !nonceR.MatchString(nonce) || !txnIDR.MatchString(t.ID) || !b64R.MatchString(t.Digest) {
		return invalid("nonce or transaction")
	}
	return nil
}

// Issue signs evidence for an allowed verification. The row lock orders it against a block, a detection and a
// consumption; a signer failure rolls everything back.
func (s *Service) Issue(ctx context.Context, p Principal, id string, r IssueRequest) (out *Issued, err error) {
	if err := checkBinding(r.Nonce, r.Transaction); err != nil {
		return nil, err
	}
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		v, err := load(ctx, tx, p.TenantID, id, true)
		if err != nil {
			return err
		}
		if err := p.audience(v.Audience); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		v.expire(at)
		var count int
		var consumed bool
		if err := tx.QueryRow(ctx, `SELECT count(*), count(consumed_at) > 0 FROM tg.evidence_issues
			WHERE tenant_id=$1 AND verification_id=$2`, p.TenantID, id).Scan(&count, &consumed); err != nil {
			return err
		}
		switch {
		case deref(v.Decision) != "allow" || v.Possession != "verified" || v.Method == nil:
			return Fail(409, "evidence_not_available")
		case r.Transaction.ID != v.TxnID || r.Transaction.Digest != v.TxnDigest:
			return Fail(422, "transaction_mismatch")
		case v.BlockedAt != nil:
			return Fail(409, "evidence_blocked")
		case !v.TxnExpires.After(at):
			return Fail(409, "transaction_expired")
		case v.OldestObserved == nil || !v.OldestObserved.Add(evidenceOf).After(at):
			return Fail(409, "observations_stale")
		case consumed || count >= 3 || v.CollectBy == nil || !v.CollectBy.After(at):
			return Fail(409, "evidence_not_available")
		}
		check, err := possessionCheck(ctx, tx, v)
		if err != nil {
			return err
		}
		sub, err := pairwise(ctx, tx, v)
		if err != nil {
			return err
		}
		iat := at.Truncate(time.Second)
		claims := evidence.Claims{Iss: s.Issuer, Aud: v.Audience, Sub: sub, Tid: v.Tenant, Jti: random64(16),
			Iat: iat.Unix(), Exp: iat.Unix() + 120, Env: v.Mode, Purpose: v.Purpose, VerificationID: v.ID,
			TxnID: v.TxnID, TxnDigest: v.TxnDigest, Nonce: r.Nonce, Method: *v.Method, Possession: "verified",
			PossessionCheck: check, Signals: v.Signals, Decision: "allow", DecisionSource: deref(v.Source),
			DecisionReasons: v.Reasons, PolicyVersion: v.PolicyVersion, CryptoProfile: evidence.Profile}
		tag, err := tx.Exec(ctx, `INSERT INTO tg.evidence_issues (tenant_id, jti, verification_id, issued_at, expires_at)
			SELECT v.tenant_id, $3, v.verification_id, $4::timestamptz, $4::timestamptz + interval '120 seconds'
			  FROM tg.verifications v
			 WHERE v.tenant_id = $1 AND v.verification_id = $2 AND v.decision = 'allow' AND v.possession = 'verified'
			   AND v.evidence_blocked_at IS NULL AND v.collect_by > tg.clock() AND v.txn_expires_at > tg.clock()
			   AND v.oldest_observed_at > tg.clock() - interval '30 minutes'`, p.TenantID, id, claims.Jti, iat)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return Fail(409, "evidence_not_available")
		}
		if _, err := tx.Exec(ctx, `UPDATE tg.evidence_issues SET superseded_at = tg.clock()
			WHERE tenant_id=$1 AND verification_id=$2 AND jti <> $3 AND superseded_at IS NULL`,
			p.TenantID, id, claims.Jti); err != nil {
			return err
		}
		revoked, err := s.revokedKeySets(ctx, tx)
		if err != nil {
			return err
		}
		token, err := s.Signer.Sign(claims, revoked)
		if err != nil {
			s.Log.Error("evidence signer unavailable")
			return noKeys()
		}
		out = &Issued{token, iat, iat.Add(120 * time.Second)}
		crashPoint("issue.before_commit")
		return claimFrom(ctx).finish(ctx, tx, out, nil)
	})
	if err != nil {
		return nil, err
	}
	crashPoint("issue.committed")
	return out, nil
}

// possessionCheck says who showed possession and when: the network, or the provider that carried the code.
func possessionCheck(ctx context.Context, tx pgx.Tx, v *verification) (evidence.PossessionCheck, error) {
	if *v.Method == "number_verification" {
		if v.Network.Result != "confirmed" || v.Network.ObservedAt == nil {
			return evidence.PossessionCheck{}, errors.New("no network observation")
		}
		return evidence.PossessionCheck{Source: v.Network.Source, Environment: v.Network.Environment,
			ObservedAt: v.Network.ObservedAt.UTC()}, nil
	}
	c := evidence.PossessionCheck{Environment: v.Mode, CodeCheckedBy: "telcoguard"}
	err := tx.QueryRow(ctx, `SELECT adapter_id, consumed_at FROM tg.code_sends WHERE tenant_id=$1
		AND verification_id=$2 AND consumed_at IS NOT NULL`, v.Tenant, v.ID).Scan(&c.Source, &c.ObservedAt)
	c.ObservedAt = c.ObservedAt.UTC()
	return c, err
}

// pairwise is the subject for this tenant, number and audience: random, never derived from the number.
func pairwise(ctx context.Context, tx pgx.Tx, v *verification) (sub string, err error) {
	if _, err := tx.Exec(ctx, `INSERT INTO tg.pairwise_subjects (tenant_id, subscriber_id, audience, sub)
		VALUES ($1,$2,$3,$4) ON CONFLICT (tenant_id, subscriber_id, audience) DO NOTHING`,
		v.Tenant, v.Subscriber, v.Audience, "psub_"+random64(16)); err != nil {
		return "", err
	}
	err = tx.QueryRow(ctx, `SELECT sub FROM tg.pairwise_subjects WHERE tenant_id=$1 AND subscriber_id=$2 AND audience=$3`,
		v.Tenant, v.Subscriber, v.Audience).Scan(&sub)
	return sub, err
}

type VerifyRequest struct {
	Evidence     json.RawMessage `json:"evidence"`
	Audience     string          `json:"audience"`
	Purpose      string          `json:"purpose"`
	Transaction  Transaction     `json:"transaction"`
	Nonce        string          `json:"nonce"`
	Environments []string        `json:"accepted_environments"`
}

type Verdict struct {
	Valid           bool             `json:"valid"`
	Reasons         []string         `json:"reasons"`
	SignatureStatus string           `json:"signature_status"`
	ExpiryStatus    string           `json:"expiry_status"`
	ConsumedAt      *time.Time       `json:"consumed_at,omitempty"`
	Claims          *evidence.Claims `json:"claims,omitempty"`
}

// Verify checks a token and, if everything passes, consumes it. Of two concurrent calls one succeeds.
func (s *Service) Verify(ctx context.Context, p Principal, r VerifyRequest) (*Verdict, error) {
	if len(r.Evidence) == 0 || r.Evidence[0] != '{' || !slices.Contains(purposes, r.Purpose) || !audienceR.MatchString(r.Audience) {
		return nil, invalid("evidence, audience or purpose")
	}
	if err := checkBinding(r.Nonce, r.Transaction); err != nil {
		return nil, err
	}
	envs := r.Environments
	if envs == nil {
		envs = []string{"production"}
	}
	for i, e := range envs {
		if e != "mock" && e != "production" || slices.Index(envs, e) != i {
			return nil, invalid("accepted_environments")
		}
	}
	if len(envs) == 0 {
		return nil, invalid("accepted_environments")
	}
	if err := p.audience(r.Audience); err != nil {
		return nil, err
	}
	var at time.Time
	if err := s.DB.App.QueryRow(ctx, "SELECT tg.clock()").Scan(&at); err != nil {
		return nil, err
	}
	published, err := s.PublishedKeys(ctx)
	if err != nil {
		return nil, err
	}
	res := evidence.Verify(r.Evidence, published, evidence.Expect{Issuer: s.Issuer, Tenant: p.TenantID,
		Audience: r.Audience, Purpose: r.Purpose, TxnID: r.Transaction.ID, TxnDigest: r.Transaction.Digest,
		Nonce: r.Nonce, Environments: envs, Now: at})
	out := &Verdict{Reasons: res.Reasons, SignatureStatus: res.SignatureStatus, ExpiryStatus: res.ExpiryStatus}
	if !res.OK() {
		return out, nil
	}
	c := res.Claims
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		out.Reasons, out.Valid = []string{}, false
		if _, err := tx.Exec(ctx, "SELECT 1 FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2 FOR SHARE",
			p.TenantID, c.VerificationID); err != nil {
			return err
		}
		var consumedAt time.Time
		err := tx.QueryRow(ctx, `UPDATE tg.evidence_issues e SET consumed_at = tg.clock()
			WHERE e.tenant_id = $1 AND e.jti = $2 AND e.consumed_at IS NULL AND e.superseded_at IS NULL
			  AND e.expires_at > tg.clock()
			  AND NOT EXISTS (SELECT 1 FROM tg.verifications v WHERE v.tenant_id = e.tenant_id
			                  AND v.verification_id = e.verification_id AND v.evidence_blocked_at IS NOT NULL)
			RETURNING e.consumed_at`, p.TenantID, c.Jti).Scan(&consumedAt)
		if err == nil {
			out.Valid, out.ConsumedAt, out.Claims = true, utc(&consumedAt), c
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var superseded, blocked, consumed, expired bool
		err = tx.QueryRow(ctx, `SELECT e.superseded_at IS NOT NULL, v.evidence_blocked_at IS NOT NULL,
			e.consumed_at IS NOT NULL, e.expires_at <= tg.clock()
			FROM tg.evidence_issues e JOIN tg.verifications v USING (tenant_id, verification_id)
			WHERE e.tenant_id=$1 AND e.jti=$2`, p.TenantID, c.Jti).Scan(&superseded, &blocked, &consumed, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			blocked, err = true, nil // signed, but the issuer has no record of it: refuse
		}
		if err != nil {
			return err
		}
		if expired {
			out.ExpiryStatus, out.Reasons = "expired", append(out.Reasons, "expired")
		}
		for _, x := range []struct {
			is     bool
			reason string
		}{{superseded, "superseded"}, {blocked, "evidence_blocked"}, {consumed, "replayed"}} {
			if x.is {
				out.Reasons = append(out.Reasons, x.reason)
			}
		}
		if len(out.Reasons) == 0 {
			return errors.New("evidence not consumed for no reason")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// keyRetry is the Retry-After, in seconds, when the keys cannot be used.
const keyRetry = 5

func noKeys() error { return &Problem{Status: 503, Code: "service_unavailable", RetryAfter: keyRetry} }

type queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// revokedKeySets reads the revocations the database holds and returns them with every one this process has read
// before. It only ever adds: a database that does not answer, or that was restored to an earlier time, takes no
// revocation back from a running copy. On an error the ones seen before are returned with it.
func (s *Service) revokedKeySets(ctx context.Context, q queryer) ([]string, error) {
	var read []string
	rows, err := q.Query(ctx, "SELECT key_set FROM tg.revoked_key_sets")
	if err == nil {
		read, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	for _, id := range read {
		if !slices.Contains(s.seenRevoked, id) {
			s.seenRevoked = append(s.seenRevoked, id)
		}
	}
	return slices.Clone(s.seenRevoked), err
}

// PublishedKeys is the key document as it stands now. A revocation recorded in the database counts beside the
// file's; with the database out of reach, the file and the revocations seen before count.
func (s *Service) PublishedKeys(ctx context.Context) (evidence.KeySetDocument, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	revoked, _ := s.revokedKeySets(ctx, s.DB.App)
	doc, err := s.Signer.Published(revoked)
	if err != nil {
		s.Log.Error("key file unusable", "error", err.Error())
		return doc, noKeys()
	}
	return doc, nil
}
