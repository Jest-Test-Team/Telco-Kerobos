// Package oidc is the relying party's half of the OpenID Connect authorization code flow with PKCE, for one
// provider on this machine. It follows no redirect, uses no proxy and accepts ES256 ID tokens only.
package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrRefused is a code or a token that fails a check. Any other error means the provider could not be asked.
var ErrRefused = errors.New("sign-in refused")

// Metadata is the part of the provider's discovery document that is used.
type Metadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

var client = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func fetch(ctx context.Context, req *http.Request, into any) (status int, err error) {
	res, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return 0, errors.New("the OpenID provider cannot be reached")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return res.StatusCode, fmt.Errorf("the OpenID provider answered %d", res.StatusCode)
	}
	return 200, json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(into)
}

func get(ctx context.Context, address string, into any) error {
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	_, err = fetch(ctx, req, into)
	return err
}

// Discover reads the provider's metadata. Every endpoint must be on the issuer's own origin.
func Discover(ctx context.Context, issuer string) (m Metadata, err error) {
	if err := get(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", &m); err != nil {
		return m, err
	}
	want, err := url.Parse(issuer)
	if err != nil || m.Issuer != issuer {
		return m, errors.New("the OpenID provider names another issuer")
	}
	for _, endpoint := range []string{m.AuthorizationEndpoint, m.TokenEndpoint, m.JWKSURI} {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != want.Scheme || u.Host != want.Host || u.User != nil {
			return m, errors.New("an OpenID endpoint is not on the issuer's origin")
		}
	}
	return m, nil
}

// Challenge is the S256 code challenge of a PKCE verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Exchange trades the code for an ID token.
func Exchange(ctx context.Context, m Metadata, clientID, code, redirect, verifier string) (string, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"client_id": {clientID}, "code_verifier": {verifier}}
	req, err := http.NewRequest(http.MethodPost, m.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var answer struct {
		IDToken string `json:"id_token"`
	}
	status, err := fetch(ctx, req, &answer)
	if status >= 400 && status < 500 {
		return "", ErrRefused
	}
	if err != nil {
		return "", err
	}
	return answer.IDToken, nil
}

// Claims is what an accepted ID token says.
type Claims struct {
	Subject  string
	AuthTime time.Time
	ACR      string
}

func part(s string, into any) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && json.Unmarshal(b, into) == nil
}

// Verify checks the ID token's signature against the provider's keys, its issuer, audience, nonce and times.
func Verify(ctx context.Context, m Metadata, clientID, nonce, token string, now time.Time) (Claims, error) {
	var none Claims
	parts := strings.Split(token, ".")
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if len(parts) != 3 || !part(parts[0], &head) || head.Alg != "ES256" || head.Kid == "" {
		return none, ErrRefused
	}
	var set struct {
		Keys []struct {
			Kty, Crv, Kid, X, Y string
		} `json:"keys"`
	}
	if err := get(ctx, m.JWKSURI, &set); err != nil {
		return none, err
	}
	var key *ecdsa.PublicKey
	for _, k := range set.Keys {
		if k.Kid != head.Kid || k.Kty != "EC" || k.Crv != "P-256" {
			continue
		}
		x, errX := base64.RawURLEncoding.DecodeString(k.X)
		y, errY := base64.RawURLEncoding.DecodeString(k.Y)
		if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
			continue
		}
		key, _ = ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if key == nil || err != nil || len(sig) != 64 ||
		!ecdsa.Verify(key, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return none, ErrRefused
	}
	var c struct {
		Iss, Sub, Nonce, ACR, Azp string
		Aud                       any
		Exp, Iat                  int64
		AuthTime                  int64 `json:"auth_time"`
	}
	if !part(parts[1], &c) {
		return none, ErrRefused
	}
	audience := c.Aud == clientID
	if list, ok := c.Aud.([]any); ok {
		audience = len(list) == 1 && list[0] == clientID
	}
	const skew = time.Minute
	switch {
	case c.Iss != m.Issuer, !audience, c.Azp != "" && c.Azp != clientID, c.Sub == "",
		c.Nonce != nonce || nonce == "",
		!now.Before(time.Unix(c.Exp, 0).Add(skew)), time.Unix(c.Iat, 0).After(now.Add(skew)),
		c.AuthTime <= 0, time.Unix(c.AuthTime, 0).After(now.Add(skew)):
		return none, ErrRefused
	}
	return Claims{Subject: c.Sub, AuthTime: time.Unix(c.AuthTime, 0).UTC(), ACR: c.ACR}, nil
}
