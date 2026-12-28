package core

// Operator sign-in and sessions (contract, "Operator sign-in"). The token and the state are stored only as keyed
// hashes; tenant, role and whether the account is active are read on every request.

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/oidc"
)

const (
	idleTimeout = 15 * time.Minute
	freshAuth   = 5 * time.Minute
	clockSkew   = time.Minute
)

type Operator struct {
	TenantID, ID, DisplayName, Role string
	UserRef                         *string
	AuthTime, LastSeen, Ends, At    time.Time
	token                           []byte // keyed hash of the session token
}

func (o *Operator) Reviewer() bool { return o.Role == "reviewer" }

// Fresh refuses a decision on a sign-in older than 5 minutes.
func (o *Operator) Fresh() error {
	if !o.At.Before(o.AuthTime.Add(freshAuth)) {
		return Fail(401, "reauth_required")
	}
	return nil
}

type SignInStart struct {
	AuthorizationURL string `json:"authorization_url"`
	State            string `json:"state"`
}

type SessionOperator struct {
	OperatorID  string   `json:"operator_id"`
	DisplayName string   `json:"display_name"`
	TenantID    string   `json:"tenant_id"`
	Permissions []string `json:"permissions"`
}

type Session struct {
	Token           string          `json:"session_token,omitempty"`
	CSRF            string          `json:"csrf_token"`
	Expires         time.Time       `json:"expires_at"`
	IdleExpires     time.Time       `json:"idle_expires_at"`
	AbsoluteExpires time.Time       `json:"absolute_expires_at"`
	DecisionExpires time.Time       `json:"decision_auth_expires_at"`
	ServerTime      time.Time       `json:"server_time"`
	Operator        SessionOperator `json:"operator"`
}

func (s *Service) secretHash(kind, value string) []byte { return s.Keys.MAC("operator-"+kind, value) }

// CSRF is the token that must come with a change: derived from the session token, so it is never stored.
func (s *Service) CSRF(token string) string {
	return base64.RawURLEncoding.EncodeToString(s.secretHash("csrf", token))
}

func (s *Service) metadata(ctx context.Context) (oidc.Metadata, error) {
	m, err := oidc.Discover(ctx, s.SignIn.Issuer)
	if err != nil {
		s.Log.Error("OpenID provider", "error", err.Error())
		return m, Fail(503, "service_unavailable")
	}
	return m, nil
}

// BeginSignIn makes a state, a nonce and a PKCE verifier and says where to send the browser.
func (s *Service) BeginSignIn(ctx context.Context, redirect string, fresh bool) (*SignInStart, error) {
	if s.SignIn == nil {
		return nil, Fail(503, "service_unavailable")
	}
	if !slices.Contains(s.SignIn.RedirectURIs, redirect) {
		return nil, invalid("redirect_uri is not registered")
	}
	m, err := s.metadata(ctx)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(m.AuthorizationEndpoint)
	if err != nil {
		return nil, err
	}
	state, nonce, verifier := random64(32), random64(32), random64(32)
	if _, err := s.DB.App.Exec(ctx, "SELECT tg.oidc_begin($1,$2,$3,$4,$5)", s.secretHash("state", state), nonce, verifier,
		fresh, redirect); err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("scope", "openid")
	q.Set("client_id", s.SignIn.ClientID)
	q.Set("redirect_uri", redirect)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", oidc.Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	if fresh {
		q.Set("prompt", "login")
		q.Set("max_age", "0")
	}
	u.RawQuery = q.Encode()
	return &SignInStart{u.String(), state}, nil
}

// CompleteSignIn exchanges the code and opens a new session. A used, expired or unknown state answers like a
// failed check.
func (s *Service) CompleteSignIn(ctx context.Context, state, code string) (*Session, error) {
	if s.SignIn == nil {
		return nil, Fail(503, "service_unavailable")
	}
	var nonce, verifier, redirect string
	var fresh, expired bool
	var started time.Time
	err := s.DB.App.QueryRow(ctx, "SELECT * FROM tg.oidc_take($1)", s.secretHash("state", state)).
		Scan(&nonce, &verifier, &fresh, &started, &redirect, &expired)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && expired {
		return nil, Fail(401, "unauthorized")
	}
	if err != nil {
		return nil, err
	}
	m, err := s.metadata(ctx)
	if err != nil {
		return nil, err
	}
	var at time.Time
	if err := s.DB.App.QueryRow(ctx, "SELECT tg.clock()").Scan(&at); err != nil {
		return nil, err
	}
	idToken, err := oidc.Exchange(ctx, m, s.SignIn.ClientID, code, redirect, verifier)
	var claims oidc.Claims
	if err == nil {
		claims, err = oidc.Verify(ctx, m, s.SignIn.ClientID, nonce, idToken, at)
	}
	if errors.Is(err, oidc.ErrRefused) {
		return nil, Fail(401, "unauthorized")
	}
	if err != nil {
		s.Log.Error("OpenID provider", "error", err.Error())
		return nil, Fail(503, "service_unavailable")
	}
	if fresh && claims.AuthTime.Before(started.Add(-clockSkew)) {
		return nil, Fail(401, "reauth_required")
	}
	if !slices.Contains(s.SignIn.ACRValues, claims.ACR) {
		return nil, Fail(403, "forbidden")
	}
	if claims.AuthTime.After(at) {
		claims.AuthTime = at
	}
	token := random64(32)
	var known bool
	if err := s.DB.App.QueryRow(ctx, "SELECT tg.operator_sign_in($1,$2,$3,$4)", m.Issuer, claims.Subject,
		s.secretHash("session", token), claims.AuthTime).Scan(&known); err != nil {
		return nil, err
	}
	if !known {
		return nil, Fail(403, "forbidden")
	}
	o, err := s.OperatorSession(ctx, token, false)
	if err != nil {
		return nil, err
	}
	out := s.SessionView(o, token)
	out.Token = token
	return out, nil
}

// OperatorSession finds the live session of a token. touch counts the request as activity.
func (s *Service) OperatorSession(ctx context.Context, token string, touch bool) (*Operator, error) {
	o := &Operator{token: s.secretHash("session", token)}
	err := s.DB.App.QueryRow(ctx, "SELECT * FROM tg.operator_session($1,$2)", o.token, touch).Scan(&o.TenantID, &o.ID,
		&o.DisplayName, &o.Role, &o.UserRef, &o.AuthTime, &o.LastSeen, &o.Ends, &o.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, Fail(401, "unauthorized")
	}
	return o, err
}

// SessionView is what a session response says, with the permissions of the role as it is now.
func (s *Service) SessionView(o *Operator, token string) *Session {
	permissions := []string{"view_verifications"}
	if o.Reviewer() {
		permissions = append(permissions, "review_verifications")
	}
	out := &Session{CSRF: s.CSRF(token), IdleExpires: o.LastSeen.Add(idleTimeout).UTC(), AbsoluteExpires: o.Ends.UTC(),
		DecisionExpires: o.AuthTime.Add(freshAuth).UTC(), ServerTime: o.At.UTC(),
		Operator: SessionOperator{o.ID, o.DisplayName, o.TenantID, permissions}}
	out.Expires = out.IdleExpires
	if out.AbsoluteExpires.Before(out.Expires) {
		out.Expires = out.AbsoluteExpires
	}
	return out
}

// SignOut ends the session. A second time it answers like any dead session and records nothing.
func (s *Service) SignOut(ctx context.Context, o *Operator) error {
	var ok bool
	if err := s.DB.App.QueryRow(ctx, "SELECT tg.operator_sign_out($1)", o.token).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return Fail(401, "unauthorized")
	}
	return nil
}

// hold checks, inside a transaction that changes something, that the session is still live and locks it so.
func (o *Operator) hold(ctx context.Context, tx pgx.Tx) error {
	var live bool
	if err := tx.QueryRow(ctx, "SELECT tg.operator_hold($1)", o.token).Scan(&live); err != nil {
		return err
	}
	if !live {
		return Fail(401, "unauthorized")
	}
	return nil
}
