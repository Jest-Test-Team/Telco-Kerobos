// Package telcoguard is a client of TelcoGuard's public HTTP API, written from
// docs/api/openapi.yaml. It imports no TelcoGuard code.
package telcoguard

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

const (
	apiTimeout    = 10 * time.Second
	verifyTimeout = 2 * time.Second // architecture 4.4
	maxResponse   = 64 << 10
)

type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// NewHTTPClient follows no redirect and uses no proxy, so that the API key and
// the evidence go only to the configured address.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Transport:     &http.Transport{Proxy: nil, TLSHandshakeTimeout: 5 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// CheckBaseURL refuses to send the key in clear text off this computer.
func CheckBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("not an absolute URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("must be https, or http on a loopback address")
}

// APIError is a problem-details answer.
type APIError struct {
	Status int
	Code   string
}

func (e *APIError) Error() string { return fmt.Sprintf("TelcoGuard answered %d %s", e.Status, e.Code) }

func NewIdempotencyKey() string { return rand.Text() }

type Transaction struct {
	ID        string `json:"id"`
	Digest    string `json:"digest"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

type Result struct {
	VerificationID string `json:"verification_id"`
	Status         string `json:"status"`
	Purpose        string `json:"purpose"`
	Audience       string `json:"audience"`
	Possession     string `json:"possession"`
	Decision       string `json:"decision"`
	Evidence       struct {
		State     string `json:"state"`
		CollectBy string `json:"collect_by"`
	} `json:"evidence"`
}

func (c *Client) do(ctx context.Context, method, path, idemKey string, headers map[string]string, in, out any, wantStatus int) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponse {
		return errors.New("answer is too large")
	}
	if resp.StatusCode != wantStatus {
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(data, &p)
		return &APIError{resp.StatusCode, p.Code}
	}
	return json.Unmarshal(data, out)
}

func (c *Client) Result(ctx context.Context, verificationID string) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	var r Result
	err := c.do(ctx, http.MethodGet, "/v1/verifications/"+url.PathEscape(verificationID)+"/result", "", nil, nil, &r, http.StatusOK)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// IssueEvidence returns the token exactly as TelcoGuard sent it.
func (c *Client) IssueEvidence(ctx context.Context, verificationID, idemKey, nonce string, txn Transaction) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	var out struct {
		Evidence json.RawMessage `json:"evidence"`
	}
	err := c.do(ctx, http.MethodPost, "/v1/verifications/"+url.PathEscape(verificationID)+"/evidence", idemKey, nil,
		map[string]any{"nonce": nonce, "transaction": txn}, &out, http.StatusCreated)
	if err != nil {
		return nil, err
	}
	if len(out.Evidence) == 0 {
		return nil, errors.New("answer has no evidence")
	}
	return out.Evidence, nil
}

type VerifyRequest struct {
	Evidence             json.RawMessage `json:"evidence"`
	Audience             string          `json:"audience"`
	Purpose              string          `json:"purpose"`
	Transaction          Transaction     `json:"transaction"`
	Nonce                string          `json:"nonce"`
	AcceptedEnvironments []string        `json:"accepted_environments"`
}

type Verdict struct {
	Valid           bool     `json:"valid"`
	Reasons         []string `json:"reasons"`
	SignatureStatus string   `json:"signature_status"`
	ExpiryStatus    string   `json:"expiry_status"`
	ConsumedAt      string   `json:"consumed_at"`
}

// Passed is true only for a complete, consistent yes.
func (v *Verdict) Passed() bool {
	return v.Valid && len(v.Reasons) == 0 && v.SignatureStatus == "valid" && v.ExpiryStatus == "current"
}

// Verify is online verification, which also consumes the token. Any error means
// there is no answer and the caller must not act.
func (c *Client) Verify(ctx context.Context, in VerifyRequest) (*Verdict, error) {
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	var v Verdict
	if err := c.do(ctx, http.MethodPost, "/v1/evidence/verify", "", nil, in, &v, http.StatusOK); err != nil {
		return nil, err
	}
	return &v, nil
}
