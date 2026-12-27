// Package testidp is a test OpenID provider for one machine: it signs anyone in as any of its listed accounts,
// with a click and no password. Only demo builds of the command contain it. Its "multi-factor" sign-in is a
// claim in the token and nothing more.
package testidp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/oidc"
)

// The sign-in strengths it claims.
const (
	MFA      = "mfa"
	Password = "pwd"
)

// Account is one choice on the sign-in page.
type Account struct{ Subject, Name string }

// Grant is who signs in, how and when. The zero AuthTime is now.
type Grant struct {
	Subject, ACR string
	AuthTime     time.Time
}

type Provider struct {
	Issuer    string
	ClientID  string
	Redirects []string
	Accounts  []Account
	Now       func() time.Time

	key   *ecdsa.PrivateKey
	kid   string
	mu    sync.Mutex
	codes map[string]issued
}

type issued struct {
	Grant
	redirect, challenge, nonce string
	until                      time.Time
}

func New(issuer, clientID string, redirects []string, accounts []Account, now func() time.Time) (*Provider, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Provider{Issuer: issuer, ClientID: clientID, Redirects: redirects, Accounts: accounts, Now: now, key: key,
		kid: random()[:16], codes: map[string]issued{}}, nil
}

func random() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

var encode = base64.RawURLEncoding.EncodeToString

// request reads an authorization request and refuses anything the service would not send.
func (p *Provider) request(q url.Values) (redirect, state, nonce, challenge string, err error) {
	redirect, state, nonce, challenge = q.Get("redirect_uri"), q.Get("state"), q.Get("nonce"), q.Get("code_challenge")
	if q.Get("client_id") != p.ClientID || !slices.Contains(p.Redirects, redirect) || q.Get("response_type") != "code" ||
		q.Get("code_challenge_method") != "S256" || state == "" || nonce == "" || challenge == "" {
		err = errors.New("not an authorization request this provider accepts")
	}
	return
}

// Authorize signs someone in for an authorization URL, as a click on the page does, and returns where the browser
// is sent back to.
func (p *Provider) Authorize(authorization string, g Grant) (string, error) {
	u, err := url.Parse(authorization)
	if err != nil {
		return "", err
	}
	redirect, state, nonce, challenge, err := p.request(u.Query())
	if err != nil {
		return "", err
	}
	if g.AuthTime.IsZero() {
		g.AuthTime = p.Now()
	}
	code := random()
	p.mu.Lock()
	p.codes[code] = issued{g, redirect, challenge, nonce, p.Now().Add(time.Minute)}
	p.mu.Unlock()
	back, err := url.Parse(redirect)
	if err != nil {
		return "", err
	}
	q := back.Query()
	q.Set("code", code)
	q.Set("state", state)
	back.RawQuery = q.Encode()
	return back.String(), nil
}

// token answers a code once, to whoever holds its PKCE verifier.
func (p *Provider) token(form url.Values) (string, bool) {
	p.mu.Lock()
	c, ok := p.codes[form.Get("code")]
	delete(p.codes, form.Get("code"))
	p.mu.Unlock()
	now := p.Now()
	if !ok || now.After(c.until) || form.Get("grant_type") != "authorization_code" || form.Get("client_id") != p.ClientID ||
		form.Get("redirect_uri") != c.redirect || oidc.Challenge(form.Get("code_verifier")) != c.challenge {
		return "", false
	}
	return p.Sign(map[string]any{"iss": p.Issuer, "aud": p.ClientID, "sub": c.Subject, "nonce": c.nonce, "acr": c.ACR,
		"auth_time": c.AuthTime.Unix(), "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()}), true
}

// Sign makes an ID token of the given claims.
func (p *Provider) Sign(claims map[string]any) string {
	head, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": p.kid, "typ": "JWT"})
	body, _ := json.Marshal(claims)
	input := encode(head) + "." + encode(body)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, sum[:])
	if err != nil {
		return ""
	}
	return input + "." + encode(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}

var page = template.Must(template.New("").Parse(`<!doctype html><meta charset="utf-8"><title>Test sign-in (simulated)</title>
<h1>Test sign-in — simulated, no password</h1>
<p>This is the test identity provider of the TelcoGuard demonstration.</p>
{{range .Accounts}}<form method="post" action="/authorize?{{$.Query}}"><input type="hidden" name="subject" value="{{.Subject}}">
<p><button name="acr" value="mfa">{{.Name}}</button> <button name="acr" value="pwd">{{.Name}}, password only (refused)</button></p></form>
{{end}}`))

func (p *Provider) Handler() http.Handler {
	mux := http.NewServeMux()
	send := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		send(w, 200, oidc.Metadata{Issuer: p.Issuer, AuthorizationEndpoint: p.Issuer + "/authorize",
			TokenEndpoint: p.Issuer + "/token", JWKSURI: p.Issuer + "/jwks"})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, _ *http.Request) {
		point, err := p.key.PublicKey.Bytes() // 0x04, x, y
		if err != nil || len(point) != 65 {
			send(w, 500, nil)
			return
		}
		send(w, 200, map[string]any{"keys": []map[string]string{{"kty": "EC", "crv": "P-256", "kid": p.kid,
			"x": encode(new(big.Int).SetBytes(point[1:33]).FillBytes(make([]byte, 32))), "y": encode(point[33:])}}})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		if _, _, _, _, err := p.request(r.URL.Query()); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		_ = page.Execute(w, map[string]any{"Accounts": p.Accounts, "Query": template.URL(r.URL.Query().Encode())})
	})
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		subject, acr := r.PostFormValue("subject"), r.PostFormValue("acr")
		if !slices.ContainsFunc(p.Accounts, func(a Account) bool { return a.Subject == subject }) || acr != MFA && acr != Password {
			http.Error(w, "unknown account", 400)
			return
		}
		u := url.URL{Path: "/authorize", RawQuery: r.URL.RawQuery}
		back, err := p.Authorize(u.String(), Grant{Subject: subject, ACR: acr})
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		http.Redirect(w, r, back, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			send(w, 400, map[string]string{"error": "invalid_request"})
			return
		}
		token, ok := p.token(r.PostForm)
		if !ok {
			send(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		send(w, 200, map[string]any{"id_token": token, "token_type": "Bearer", "access_token": random()})
	})
	return mux
}
