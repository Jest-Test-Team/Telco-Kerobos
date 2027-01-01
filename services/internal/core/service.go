// Package core is the verification service: flows, policy application, evidence and housekeeping. It learns
// about phones only through the provider interfaces and keeps state only in Postgres.
package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/audit"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/policy"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
)

// Signer signs evidence and publishes the keys that verify it.
type Signer interface {
	// revoked names the key sets the database holds as revoked, whatever the signer's own keys say.
	Sign(claims evidence.Claims, revoked []string) (evidence.Token, error)
	Published(revoked []string) (evidence.KeySetDocument, error)
}

type Providers struct {
	Network provider.NetworkVerifier
	SimSwap provider.SimSwapChecker
	// Senders per channel, in order of preference. A later one is tried only after a definite "not sent".
	Senders map[string][]provider.CodeSender
}

type Timeouts struct{ Network, SimSwap, Send, Start time.Duration }

func DefaultTimeouts() Timeouts {
	return Timeouts{Network: 3 * time.Second, SimSwap: 2 * time.Second, Send: 5 * time.Second, Start: 8 * time.Second}
}

type Service struct {
	DB        db.Pools
	Keys      *keys.Ring
	Signer    Signer
	Issuer    string
	Providers Providers
	Timeouts  Timeouts
	Rates     Rates
	Log       *slog.Logger
	SignIn    *config.SignIn // nil: no operator sign-in
	Trail     *audit.Trail   // the audit archive
	// Counters says whether this copy's counter loop is current; nil: there is none (tests).
	Counters interface{ Fresh() bool }
	exported time.Time // the last export that worked; used by the sweeper only

	// Router holds the slots and circuits of this copy.
	Router router.Router

	seenMu      sync.Mutex
	seenRevoked []string // key sets this process has read as revoked
}

// Principal is who an API key says is calling. The tenant comes from nowhere else.
type Principal struct {
	KeyID, TenantID string
	Scopes          []string
	Audiences       []string
}

func (p Principal) audience(a string) error {
	if !slices.Contains(p.Audiences, a) {
		return Fail(403, "forbidden")
	}
	return nil
}

// Problem is an expected refusal, answered as RFC 9457 problem details.
type Problem struct {
	Status            int
	Code              string
	Detail            string
	LimitScope        string
	RetryAfter        int
	AttemptsRemaining *int
	Winner            *Winner // with review_already_decided, to operators only
}

func (p *Problem) Error() string { return fmt.Sprintf("%d %s", p.Status, p.Code) }

func Fail(status int, code string) error { return &Problem{Status: status, Code: code} }

func invalid(detail string) error {
	return &Problem{Status: 400, Code: "invalid_request", Detail: detail}
}

func rateLimited(scope string, wait time.Duration) error {
	secs := int((wait + time.Second - 1) / time.Second)
	return &Problem{Status: 429, Code: "rate_limited", LimitScope: scope, RetryAfter: max(secs, 1)}
}

func (s *Service) tx(ctx context.Context, tenant string, fn func(pgx.Tx) error) error {
	return db.InTenant(ctx, s.DB.App, tenant, fn)
}

// now is database time, so that replicas agree and tests can control it.
func now(ctx context.Context, tx pgx.Tx) (t time.Time, err error) {
	err = tx.QueryRow(ctx, "SELECT tg.clock()").Scan(&t)
	return t.UTC(), err
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func random64(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// call bounds a provider call. A provider that does not answer in time, or ignores the deadline, gives
// onTimeout; its late answer is discarded.
func call[T any](ctx context.Context, limit time.Duration, fn func(context.Context) T, onTimeout T) T {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	done := make(chan T, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- onTimeout
			}
		}()
		done <- fn(ctx)
	}()
	select {
	case v := <-done:
		return v
	case <-ctx.Done():
		return onTimeout
	}
}

type networkCheck struct {
	Result      string     `json:"result"`
	Reason      string     `json:"reason,omitempty"`
	Source      string     `json:"source,omitempty"`
	Environment string     `json:"environment,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
}

type review struct {
	State     string
	ExpiresAt time.Time
	DecidedAt *time.Time
}

// verification is one row, plus its review case and the simulation's script.
type verification struct {
	Tenant, ID, Subscriber            string
	Purpose, Audience, Status, Locale string
	Method                            *string
	Methods                           []string
	Possession                        string
	Signals                           evidence.Signals
	Network                           networkCheck
	SystemDecision, Decision, Source  *string
	Reasons                           []string
	PolicyVersion                     int
	SessionBinding, TxnID, TxnDigest  string
	InitiatorRef                      string
	AddressHMAC                       []byte // of end_user_ip as given at start
	TxnExpires                        time.Time
	OldestObserved                    *time.Time
	PhoneMasked                       string
	Phone                             []byte
	Mode                              string
	SendCount                         int
	Reference                         string
	Created, Expires                  time.Time
	Completed, CollectBy, BlockedAt   *time.Time
	RestartAt                         *time.Time

	review *review
	script string
}

func load(ctx context.Context, tx pgx.Tx, tenant, id string, lock bool) (*verification, error) {
	q := `SELECT tenant_id, verification_id, subscriber_id::text, purpose, audience, status, locale, method, methods,
		possession, signals, network_check, system_decision, decision, decision_source, decision_reasons,
		policy_version, session_binding, txn_id, txn_digest, txn_expires_at, oldest_observed_at, phone_masked,
		phone_ciphertext, provider_mode, send_count, support_reference, created_at, expires_at, completed_at,
		collect_by, evidence_blocked_at, restart_available_at, initiator_ref, end_user_ip_hmac
		FROM tg.verifications WHERE tenant_id = $1 AND verification_id = $2`
	if lock {
		q += " FOR UPDATE"
	}
	v := &verification{}
	err := tx.QueryRow(ctx, q, tenant, id).Scan(&v.Tenant, &v.ID, &v.Subscriber, &v.Purpose, &v.Audience, &v.Status,
		&v.Locale, &v.Method, &v.Methods, &v.Possession, &v.Signals, &v.Network, &v.SystemDecision, &v.Decision,
		&v.Source, &v.Reasons, &v.PolicyVersion, &v.SessionBinding, &v.TxnID, &v.TxnDigest, &v.TxnExpires,
		&v.OldestObserved, &v.PhoneMasked, &v.Phone, &v.Mode, &v.SendCount, &v.Reference, &v.Created, &v.Expires,
		&v.Completed, &v.CollectBy, &v.BlockedAt, &v.RestartAt,
		&v.InitiatorRef, &v.AddressHMAC)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, Fail(404, "not_found")
	}
	if err != nil {
		return nil, err
	}
	var r review
	err = tx.QueryRow(ctx, `SELECT state, expires_at, decided_at FROM tg.review_cases
		WHERE tenant_id = $1 AND verification_id = $2`, tenant, id).Scan(&r.State, &r.ExpiresAt, &r.DecidedAt)
	if err == nil {
		v.review = &r
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	err = tx.QueryRow(ctx, `SELECT scenario FROM mock.scenarios WHERE tenant_id = $1 AND verification_id = $2`,
		tenant, id).Scan(&v.script)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return v, err
}

// inProgress reports whether possession can still be proven.
func (v *verification) inProgress() bool {
	return v.Status == "checking_network" || v.Status == "code_available" || v.Status == "code_sent"
}

// expire applies, for reading, the expiry that the sweeper will write. Reads change nothing in the database.
func (v *verification) expire(at time.Time) {
	if v.inProgress() && !v.Expires.After(at) {
		v.Status, v.Completed = "expired", &v.Expires
	}
	if v.Status == "manual_review" && v.review != nil && v.review.State == "pending" && !v.review.ExpiresAt.After(at) {
		deny, source := "deny", "review_timeout"
		v.Status, v.Decision, v.Source, v.Completed = "expired", &deny, &source, &v.review.ExpiresAt
		v.Reasons = append(v.Reasons, "review_expired")
		v.review.State = "expired"
	}
}

func (v *verification) target(number string) provider.Target {
	return provider.Target{Tenant: v.Tenant, VerificationID: v.ID, Number: number, Script: v.script}
}

func (s *Service) number(v *verification) (string, error) {
	n, err := s.Keys.Open("phone", v.Phone, v.Tenant+"/"+v.ID)
	return string(n), err
}

func loadRules(ctx context.Context, tx pgx.Tx, tenant, purpose string, version int) (r policy.Rules, err error) {
	err = tx.QueryRow(ctx, `SELECT version, required_signals, unknown_outcome, mismatch_outcome, allowed_methods,
		allowed_countries FROM tg.policies WHERE tenant_id = $1 AND purpose = $2 AND ($3 = 0 OR version = $3)
		ORDER BY version DESC LIMIT 1`, tenant, purpose, version).
		Scan(&r.Version, &r.Required, &r.UnknownOutcome, &r.MismatchOutcome, &r.Methods, &r.Countries)
	if err != nil {
		err = fmt.Errorf("policy for %s: %w", purpose, err)
	}
	return r, err
}

// NewRequestID is a random id that lets a caller quote a failed request.
func NewRequestID() string { return randomHex(8) }
