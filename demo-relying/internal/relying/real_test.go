package relying_test

// These tests run the relying service against a real mock TelcoGuard. They are
// skipped unless TELCOGUARD_REAL_URL and TELCOGUARD_REAL_KEYS (the demo-keys.json
// written by demo-seed) are set. A proxy in between tampers with and drops
// traffic, and counts what reaches online verify. Each test logs what TelcoGuard
// answered.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"demo-relying/internal/evidence"
	"demo-relying/internal/fakeguard"
	"demo-relying/internal/relying"
	"demo-relying/internal/telcoguard"
)

type realEnv struct {
	*env
	real, relyingKey, webKey string

	tamper     func(token map[string]any) // changes issued evidence on the way back
	onIssued   func()
	editKeys   func(string) string // changes the key document on the way back
	keysDown   atomic.Bool
	verifyDown atomic.Int32 // 1 closes the connection, 2 stalls past 2 s

	verifyCalls, keyFetches atomic.Int32
	genuine, lastToken      []byte // the latest evidence, as issued and as passed on
	lastVerify              string // raw answer of the latest online verify
}

func newRealEnv(t *testing.T) *realEnv {
	t.Helper()
	real, keysFile := os.Getenv("TELCOGUARD_REAL_URL"), os.Getenv("TELCOGUARD_REAL_KEYS")
	if real == "" || keysFile == "" {
		t.Skip("set TELCOGUARD_REAL_URL and TELCOGUARD_REAL_KEYS to test against a running TelcoGuard")
	}
	var file struct {
		Tenants []struct {
			Name     string `json:"name"`
			TenantID string `json:"tenant_id"`
			Keys     []struct{ Name, Key string }
		}
	}
	b, err := os.ReadFile(keysFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &file); err != nil {
		t.Fatal(err)
	}
	keys, tenant := map[string]string{}, ""
	for _, tn := range file.Tenants {
		if tn.Name == "demo-a" {
			tenant = tn.TenantID
			for _, k := range tn.Keys {
				keys[k.Name] = k.Key
			}
		}
	}
	r := &realEnv{real: real, relyingKey: keys["relying"], webKey: keys["web"]}
	if r.relyingKey == "" || r.webKey == "" {
		t.Logf("this TelcoGuard has no relying or web key; using full")
		r.relyingKey, r.webKey = keys["full"], keys["full"]
	}

	r.env = newEnv(t) // database and service; the stand-in is replaced below
	target, err := url.Parse(real)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(target) },
		ModifyResponse: func(resp *http.Response) error {
			path := resp.Request.URL.Path
			isIssue := strings.HasSuffix(path, "/evidence") && resp.StatusCode == 201
			isKeys := strings.HasSuffix(path, "/jwks.json")
			if !isIssue && !isKeys && path != "/v1/evidence/verify" {
				return nil
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			switch {
			case isKeys:
				if r.editKeys != nil {
					body = []byte(r.editKeys(string(body)))
				}
			case isIssue:
				var out map[string]any
				if err := json.Unmarshal(body, &out); err != nil {
					return err
				}
				token := out["evidence"].(map[string]any)
				r.genuine, _ = json.Marshal(token)
				if r.tamper != nil {
					r.tamper(token)
				}
				r.lastToken, _ = json.Marshal(token)
				body, _ = json.Marshal(out)
				if r.onIssued != nil {
					r.onIssued()
				}
			default:
				r.lastVerify = strconv.Itoa(resp.StatusCode) + " " + string(bytes.TrimSpace(body))
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/jwks.json"):
			r.keyFetches.Add(1)
			if r.keysDown.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		case req.URL.Path == "/v1/evidence/verify":
			r.verifyCalls.Add(1)
			switch r.verifyDown.Load() {
			case 1:
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					conn.Close()
				}
				return
			case 2:
				time.Sleep(2500 * time.Millisecond)
				return
			}
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)

	httpClient := telcoguard.NewHTTPClient()
	r.svc.Client = &telcoguard.Client{BaseURL: server.URL, APIKey: r.relyingKey, HTTP: httpClient}
	r.freshKeys()
	r.svc.Issuer, r.svc.TenantID = fakeguard.Issuer, tenant // the issuer is the one in config/demo.yaml
	r.url = server.URL
	return r
}

func (r *realEnv) freshKeys() {
	r.svc.Verifier.Keys = &evidence.KeyCache{URL: r.svc.Client.BaseURL + "/.well-known/telcoguard/jwks.json", Client: r.svc.Client.HTTP}
}

func b64Decode(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func decodeClaims(t *testing.T, token []byte, into any) {
	var tok fakeguard.Token
	if err := json.Unmarshal(token, &tok); err != nil {
		t.Fatal(err)
	}
	p, err := b64Decode(tok.Payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(p, into); err != nil {
		t.Fatal(err)
	}
}

// call talks to TelcoGuard directly: the web app's key starts verifications,
// the relying key does everything else.
func (r *realEnv) call(method, path string, in any) (int, map[string]any) {
	r.t.Helper()
	b, _ := json.Marshal(in)
	req, err := http.NewRequest(method, r.real+path, bytes.NewReader(b))
	if err != nil {
		r.t.Fatal(err)
	}
	key := r.relyingKey
	if path == "/v1/verifications" {
		key = r.webKey
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", rand.Text())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func randomBelow(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		panic(err)
	}
	return v.Int64()
}

// freshNumber is in the drama range the mock operator answers "not swapped" for.
func freshNumber() string { return "+447700900" + strconv.FormatInt(800+randomBelow(200), 10) }

// verify starts a verification for the payment and returns its id and status.
// Each has its own end-user address, so that the per-address limits do not add up.
func (r *realEnv) verify(a *relying.Action, number, scenario string) (string, string) {
	r.t.Helper()
	body := map[string]any{
		"phone_number": number, "methods": []string{"number_verification", "sms_otp"}, "purpose": a.Purpose,
		"audience": "routekit", "session_binding": strings.Repeat("A", 17) + rand.Text(), "initiator_ref": "usr_" + rand.Text(),
		"end_user_ip": fmt.Sprintf("2001:db8:%x:%x::1", randomBelow(65536), randomBelow(65536)), "demo_scenario": scenario,
		"transaction": map[string]any{"id": a.TxnID, "digest": a.Digest, "expires_at": a.ExpiresAt.Format(time.RFC3339)},
	}
	status, view := r.call("POST", "/v1/verifications", body)
	if status != 201 {
		r.t.Fatalf("start: %d %v", status, view)
	}
	return view["verification_id"].(string), view["status"].(string)
}

func (r *realEnv) begin() *relying.Action {
	r.t.Helper()
	a, err := r.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42")
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *realEnv) verified() (*relying.Action, string, string) {
	r.t.Helper()
	a := r.begin()
	number := freshNumber()
	vrf, status := r.verify(a, number, "network_confirms")
	if status != "verified" {
		r.t.Fatalf("status %s (a number with a remembered swap? restart TelcoGuard's database)", status)
	}
	return a, r.stored(a.TxnID, vrf), number
}

func (r *realEnv) report(name string, o *relying.Outcome) {
	raw := "-"
	if o.Online.Called {
		raw = redactClaims(r.lastVerify)
	}
	r.t.Logf("%s: state=%s offline={%s step:%d %s} online={%s %v} raw verify: %s",
		name, o.State, o.Offline.Status, o.Offline.Step, o.Offline.Reason, o.Online.Status, o.Online.Reasons, raw)
}

func redactClaims(s string) string {
	if i := strings.Index(s, `,"claims"`); i > 0 {
		return s[:i] + ",claims omitted}"
	}
	return s
}

// held gets evidence issued and leaves the payment pending with its nonce. n is
// the number of payments made so far.
func (r *realEnv) held(n int) (a *relying.Action, vrf, nonce string, token []byte) {
	r.t.Helper()
	a, vrf, _ = r.verified()
	r.verifyDown.Store(1)
	if o := r.finish(a.TxnID, vrf); o.Paid || o.Online.Status != relying.CheckNoAnswer {
		r.t.Fatalf("%+v %+v", o, o.Offline)
	}
	r.verifyDown.Store(0)
	r.wantPayments(n)
	now := r.pending(a.TxnID)
	return now, vrf, now.Nonce, r.lastToken
}

// ask sends a token to online verify directly, with the given request values,
// and summarises the answer. The token's bytes are sent as they are.
func (r *realEnv) ask(a *relying.Action, nonce string, token []byte, edit func(map[string]any)) string {
	r.t.Helper()
	req := map[string]any{"audience": "routekit", "purpose": "transaction", "nonce": nonce, "evidence": "@@",
		"transaction": map[string]any{"id": a.TxnID, "digest": a.Digest}, "accepted_environments": []string{"mock"}}
	if edit != nil {
		edit(req)
	}
	b, err := json.Marshal(req)
	if err != nil {
		r.t.Fatal(err)
	}
	b = bytes.Replace(b, []byte(`"@@"`), token, 1)
	hr, _ := http.NewRequest("POST", r.real+"/v1/evidence/verify", bytes.NewReader(b))
	hr.Header.Set("Authorization", "Bearer "+r.relyingKey)
	hr.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v struct {
		Valid   bool
		Reasons []string
		Code    string
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		r.t.Fatal(err)
	}
	if v.Valid {
		return "VALID"
	}
	return strconv.Itoa(resp.StatusCode) + " " + strings.Join(v.Reasons, ",") + v.Code
}

// stillValid verifies the genuine evidence online once: nothing used it up.
func (r *realEnv) stillValid(a *relying.Action, nonce string, token []byte) {
	r.t.Helper()
	if got := r.ask(a, nonce, token, nil); got != "VALID" {
		r.t.Fatalf("genuine evidence no longer verifies: %s", got)
	}
	if got := r.ask(a, nonce, token, nil); got != "200 replayed" {
		r.t.Fatalf("second verify: %s", got)
	}
	r.t.Log("the genuine evidence then verified online once, and answered replayed the second time")
}

// refused settles a token the offline check must refuse and confirms that no
// request reached online verify.
func (r *realEnv) refused(name string, txnID, vrf, nonce string, token []byte, reason string) *relying.Outcome {
	r.t.Helper()
	before := r.verifyCalls.Load()
	o := r.settle(txnID, vrf, nonce, token)
	r.report(name, o)
	r.wantNotAsked(o)
	if o.Offline.Reason != reason {
		r.t.Fatalf("offline reason %+v, want %s", o.Offline, reason)
	}
	if after := r.verifyCalls.Load(); after != before {
		r.t.Fatal("a request reached online verify")
	}
	return o
}

func TestRealValidPaysOnceConcurrently(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	out := concurrently(30, func(int) *relying.Outcome {
		o, err := r.svc.Finish(context.Background(), a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		return o
	})
	if n := countPaid(t, out); n != 1 {
		t.Fatalf("%d new payments", n)
	}
	r.wantPayments(1)
	for _, o := range out {
		if o.State == relying.StatePaid {
			r.report("paid", o)
		}
		if o.Offline.Status != relying.CheckPassed || o.Online.Status != relying.CheckPassed {
			t.Fatalf("results not shown: %+v", o)
		}
	}
	if n := r.verifyCalls.Load(); n != 1 {
		t.Fatal("online verify calls", n)
	}
	if got := r.ask(a, r.pending0(a.TxnID).Nonce, r.lastToken, nil); got != "200 replayed" {
		t.Fatal("second verify of the token:", got)
	}
	status, result := r.call("GET", "/v1/verifications/"+vrf+"/result", nil)
	t.Logf("result after payment: %d status=%v evidence=%v", status, result["status"], result["evidence"])
	status, problem := r.call("POST", "/v1/verifications/"+vrf+"/evidence", map[string]any{
		"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
	t.Logf("issue after consumption: %d %v", status, problem["code"])
}

// pending0 reads a payment whatever its state.
func (r *realEnv) pending0(txnID string) *relying.Action {
	r.t.Helper()
	a, err := r.svc.Action(context.Background(), txnID)
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func TestRealWrongTransaction(t *testing.T) {
	r := newRealEnv(t)
	other, _, otherNonce, otherToken := r.held(0)
	_, otherVrf, _ := r.verified()
	a, vrf, nonce, _ := r.held(0)

	r.refused("evidence of another payment", a.TxnID, vrf, nonce, otherToken, evidence.TransactionMismatch)
	r.stillValid(other, otherNonce, otherToken)

	before := r.verifyCalls.Load()
	o := r.finish(a.TxnID, otherVrf)
	t.Logf("finish with another payment's verification: %s: %s", o.State, o.Message)
	r.wantNoPayment(o)

	c := r.begin()
	o = r.finish(c.TxnID, r.stored(c.TxnID, otherVrf))
	t.Logf("stored verification is for another transaction: %s: %s", o.State, o.Message)
	if !strings.Contains(o.Message, "transaction_mismatch") || r.verifyCalls.Load() != before {
		t.Fatal("issue should have refused it")
	}
	r.wantNoPayment(o)

	b, vrfB, nonceB, tokenB := r.held(0)
	if _, err := r.pool.Exec(context.Background(), "UPDATE pending_actions SET amount_minor = 999999 WHERE txn_id = $1", b.TxnID); err != nil {
		t.Fatal(err)
	}
	r.wantNoPayment(r.refused("amount changed after verification", b.TxnID, vrfB, nonceB, tokenB, evidence.TransactionMismatch))
	r.stillValid(b, nonceB, tokenB)
}

func TestRealReusedNonce(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, oldNonce, oldToken := r.held(0)
	r.verifyDown.Store(1)
	r.finish(a.TxnID, vrf)
	r.verifyDown.Store(0)
	nonce := r.pending(a.TxnID).Nonce
	if nonce == oldNonce {
		t.Fatal("nonce was not replaced")
	}
	current := r.lastToken
	r.wantNoPayment(r.refused("token carrying a discarded nonce", a.TxnID, vrf, nonce, oldToken, evidence.NonceMismatch))
	r.stillValid(a, nonce, current) // the replaced token is superseded anyway

	// That verification's evidence is now used up, so pay with another.
	b, vrfB, _ := r.verified()
	paid := r.finish(b.TxnID, vrfB)
	r.report("another payment", paid)
	token, usedNonce := r.lastToken, r.pending0(b.TxnID).Nonce
	if o := r.settle(b.TxnID, vrfB, usedNonce, token); o.State != relying.StateAlreadyPaid {
		t.Fatalf("replay on the same payment: %+v", o)
	}
	c, vrfC, nonceC, _ := r.held(1)
	r.refused("completed payment's token on a new payment", c.TxnID, vrfC, nonceC, token, evidence.TransactionMismatch)
	r.wantPayments(1)
}

func TestRealFourthIssue(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	r.verifyDown.Store(1)
	for range 3 {
		r.finish(a.TxnID, vrf)
	}
	r.verifyDown.Store(0)
	o := r.finish(a.TxnID, vrf)
	t.Logf("fourth issue: %s: %s", o.State, o.Message)
	if o.State != relying.StateDropped || !strings.Contains(o.Message, "evidence_not_available") {
		t.Fatalf("%+v", o)
	}
	r.wantNoPayment(o)
}

func TestRealBlockedEvidence(t *testing.T) {
	r := newRealEnv(t)
	// A number of its own range, because this test leaves it remembered as
	// swapped; one left over from an earlier run is skipped.
	var a *relying.Action
	var vrf, number, state string
	for range 20 {
		a = r.begin()
		number = "+447700900" + strconv.FormatInt(700+randomBelow(100), 10)
		if vrf, state = r.verify(a, number, "network_confirms"); state == "verified" {
			break
		}
	}
	if state != "verified" {
		t.Fatal("no unswapped number found: restart TelcoGuard with a fresh database")
	}
	r.stored(a.TxnID, vrf)
	r.onIssued = func() {
		r.onIssued = nil
		_, status := r.verify(r.begin(), number, "sim_swap_detected")
		t.Logf("later verification of the same number: %s", status)
	}
	o := r.finish(a.TxnID, vrf)
	r.report("blocked after issue", o)
	if o.State != relying.StateDropped || o.Offline.Status != relying.CheckPassed || !slices.Contains(o.Online.Reasons, "evidence_blocked") {
		t.Fatalf("%+v %+v %+v", o, o.Offline, o.Online)
	}
	r.wantNoPayment(o)
	status, problem := r.call("POST", "/v1/verifications/"+vrf+"/evidence", map[string]any{
		"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
	_, result := r.call("GET", "/v1/verifications/"+vrf+"/result", nil)
	t.Logf("issue after block: %d %v; result status=%v decision=%v evidence=%v", status, problem["code"], result["status"], result["decision"], result["evidence"])
}

func TestRealReplacedEvidence(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	r.onIssued = func() {
		r.onIssued = nil
		status, _ := r.call("POST", "/v1/verifications/"+vrf+"/evidence", map[string]any{
			"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
		t.Logf("second issue: %d", status)
	}
	o := r.finish(a.TxnID, vrf)
	r.report("replaced", o)
	if o.Offline.Status != relying.CheckPassed || !slices.Equal(o.Online.Reasons, []string{"superseded"}) {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)
}

// badToken issues evidence altered on the way back, expects the offline check to
// refuse it without online verify, then asks online verify about both forms.
func badToken(t *testing.T, name, reason string, tamper func(map[string]any)) {
	r := newRealEnv(t)
	r.tamper = tamper
	a, vrf, _ := r.verified()
	o := r.finish(a.TxnID, vrf)
	r.report(name, o)
	r.wantNotAsked(o)
	if o.Offline.Reason != reason || r.verifyCalls.Load() != 0 {
		t.Fatalf("%+v, %d online verify requests", o.Offline, r.verifyCalls.Load())
	}
	r.wantNoPayment(o)
	now := r.pending(a.TxnID)
	got := r.ask(now, now.Nonce, r.lastToken, nil)
	t.Logf("%s, sent to online verify directly: %s", name, got)
	if got != "200 "+reason {
		t.Errorf("online verify: %s", got)
	}
	r.stillValid(now, now.Nonce, r.genuine)
}

func TestRealOneMissingSignature(t *testing.T) {
	sigs := func(tok map[string]any) []any { return tok["signatures"].([]any) }
	alg := func(sig any) string {
		p, _ := b64Decode(sig.(map[string]any)["protected"].(string))
		var h struct{ Alg string }
		json.Unmarshal(p, &h)
		return h.Alg
	}
	with := func(want string, times int) func(map[string]any) {
		return func(tok map[string]any) {
			for _, s := range sigs(tok) {
				if alg(s) == want {
					tok["signatures"] = slices.Repeat([]any{s}, times)
				}
			}
		}
	}
	for _, c := range []struct {
		name, reason string
		tamper       func(map[string]any)
	}{
		{"ML-DSA-65 removed", evidence.Malformed, with("ES256", 1)},
		{"ES256 removed", evidence.Malformed, with("ML-DSA-65", 1)},
		{"ES256 twice", evidence.SignatureSetInvalid, with("ES256", 2)},
		{"ML-DSA-65 twice", evidence.SignatureSetInvalid, with("ML-DSA-65", 2)},
	} {
		t.Run(c.name, func(t *testing.T) { badToken(t, c.name, c.reason, c.tamper) })
	}
}

// Encodings of a genuine signature that section 2 does not allow. They change
// no signed byte.
func TestRealLooseEncodings(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for name, loosen := range map[string]func(string) string{
		"line break inside a signature": func(s string) string { return s[:10] + "\n" + s[10:] },
		"padding":                       func(s string) string { return s + "==" },
		"unused trailing bits set": func(s string) string {
			return s[:len(s)-1] + string(alphabet[strings.IndexByte(alphabet, s[len(s)-1])|1])
		},
	} {
		t.Run(name, func(t *testing.T) {
			badToken(t, name, evidence.Malformed, func(tok map[string]any) {
				for _, s := range tok["signatures"].([]any) {
					m := s.(map[string]any)
					if sig := m["signature"].(string); len(sig) == 86 { // ES256
						m["signature"] = loosen(sig)
					}
				}
			})
		})
	}
}

// Every other kind of definite refusal that can be caused from outside.
func TestRealDefiniteRefusals(t *testing.T) {
	sql := func(r *realEnv, txnID, query string) {
		if _, err := r.pool.Exec(context.Background(), query, txnID); err != nil {
			r.t.Fatal(err)
		}
	}
	header := func(name, value string) func([]byte) []byte {
		return func(token []byte) []byte {
			var tok fakeguard.Token
			json.Unmarshal(token, &tok)
			for i := range tok.Signatures {
				raw, _ := b64Decode(tok.Signatures[i].Protected)
				var h map[string]any
				json.Unmarshal(raw, &h)
				h[name] = value
				changed, _ := json.Marshal(h)
				tok.Signatures[i].Protected = base64.RawURLEncoding.EncodeToString(changed)
			}
			b, _ := json.Marshal(tok)
			return b
		}
	}
	at := func(r *realEnv, d time.Duration) {
		r.svc.Verifier.Now = func() time.Time { return time.Now().Add(d) }
	}
	cases := []struct {
		name, reason string
		setup        func(r *realEnv, txnID string)
		present      func([]byte) []byte // nil presents the genuine token
	}{
		{"unknown profile", evidence.UnknownProfile, nil, header("tg_profile", "tg-hybrid-2")},
		{"unknown key", evidence.UnknownKey, nil, header("tg_ks", "ks-unknown")},
		{"revoked key", evidence.KeyRevoked, func(r *realEnv, _ string) {
			r.editKeys = func(s string) string { return strings.Replace(s, `"active"`, `"revoked"`, 1) }
			r.freshKeys()
		}, nil},
		{"wrong signature", evidence.SignatureInvalid, nil, func(token []byte) []byte {
			var tok fakeguard.Token
			json.Unmarshal(token, &tok)
			p := tok.Payload
			tok.Payload = p[:len(p)-8] + "AAAA" + p[len(p)-4:]
			b, _ := json.Marshal(tok)
			return b
		}},
		{"issuer", evidence.IssuerMismatch, func(r *realEnv, _ string) { r.svc.Issuer = "https://other.example" }, nil},
		{"tenant", evidence.TenantMismatch, func(r *realEnv, _ string) { r.svc.TenantID = "ten_" + strings.Repeat("0", 32) }, nil},
		{"audience", evidence.AudienceMismatch, func(r *realEnv, _ string) { r.svc.Audience = "demo-shop" }, nil},
		{"purpose", evidence.PurposeMismatch, func(r *realEnv, id string) {
			sql(r, id, "UPDATE pending_actions SET purpose = 'login' WHERE txn_id = $1")
		}, nil},
		{"nonce", evidence.NonceMismatch, func(r *realEnv, id string) {
			sql(r, id, "UPDATE pending_actions SET nonce = 'AAAAAAAAAAAAAAAAAAAAAAAAAA' WHERE txn_id = $1")
		}, nil},
		{"environment", evidence.EnvNotAccepted, func(r *realEnv, _ string) { r.svc.Verifier.Accepted = []string{"production"} }, nil},
		{"issued in the future", evidence.IssuedInFuture, func(r *realEnv, _ string) { at(r, -time.Minute) }, nil},
		{"expired by this service's clock", evidence.Expired, func(r *realEnv, _ string) { at(r, 5*time.Minute) }, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRealEnv(t)
			a, vrf, nonce, genuine := r.held(0)
			if c.setup != nil {
				c.setup(r, a.TxnID)
			}
			present := genuine
			if c.present != nil {
				present = c.present(genuine)
			}
			now := r.pending(a.TxnID)
			r.wantNoPayment(r.refused(c.name, a.TxnID, vrf, now.Nonce, present, c.reason))
			r.pending(a.TxnID)
			r.stillValid(a, nonce, genuine)
		})
	}
}

func TestRealKeysUnavailable(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	r.keysDown.Store(true)
	start := time.Now()
	o := r.finish(a.TxnID, vrf)
	took := time.Since(start)
	r.report("keys cannot be fetched", o)
	t.Logf("%d key fetches in %s", r.keyFetches.Load(), took.Round(100*time.Millisecond))
	r.wantNotCompleted(o, 0)
	if r.verifyCalls.Load() != 0 || r.keyFetches.Load() != 3 || took < 2*time.Second {
		t.Fatal(r.verifyCalls.Load(), r.keyFetches.Load(), took)
	}
	first := r.pending(a.TxnID).Nonce
	r.keysDown.Store(false)
	o = r.finish(a.TxnID, vrf)
	r.report("keys back", o)
	if o.State != relying.StatePaid || r.pending0(a.TxnID).Nonce == first {
		t.Fatalf("%+v %+v", o, o.Offline)
	}
	r.wantPayments(1)
}

func TestRealUnreachableVerify(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	nonces := map[string]bool{}
	for _, mode := range []int32{1, 2} {
		r.verifyDown.Store(mode)
		o := r.finish(a.TxnID, vrf)
		t.Logf("mode %d: %s: %s", mode, o.State, o.Online.Error)
		if o.Offline.Status != relying.CheckPassed || o.Online.Status != relying.CheckNoAnswer {
			t.Fatalf("%+v %+v", o.Offline, o.Online)
		}
		nonces[r.pending(a.TxnID).Nonce] = true
		r.wantNoPayment(o)
	}
	r.verifyDown.Store(0)
	if o := r.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("after recovery: %+v %+v", o, o.Online)
	}
	if nonces[r.pending0(a.TxnID).Nonce] || len(nonces) != 2 {
		t.Fatal("a nonce was used again")
	}
	r.wantPayments(1)
}

func TestRealVerificationStates(t *testing.T) {
	for _, scenario := range []string{"sim_swap_unavailable", "sim_swap_detected"} {
		r := newRealEnv(t)
		a := r.begin()
		number := freshNumber()
		if scenario == "sim_swap_detected" {
			number = "+447700900201" // remembered, so it has a range of its own
		}
		vrf, status := r.verify(a, number, scenario)
		o := r.finish(a.TxnID, r.stored(a.TxnID, vrf))
		t.Logf("%s: verification %s, relying %s: %s", scenario, status, o.State, o.Message)
		r.wantNoPayment(o)
	}
}

// The same altered tokens and requests go to the offline check and to online
// verify, which must give the same reason.
func TestRealDifferential(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, nonce, token := r.held(0)
	want := evidence.Expected{Issuer: r.svc.Issuer, TenantID: r.svc.TenantID, Audience: "routekit", Purpose: a.Purpose,
		TxnID: a.TxnID, TxnDigest: a.Digest, Nonce: nonce, VerificationID: vrf}

	line := func(name string, tok []byte, w evidence.Expected, mock bool, edit func(map[string]any)) {
		accepted := []string{"mock"}
		if !mock {
			accepted = []string{"production"}
		}
		verifier := &evidence.Verifier{Keys: r.svc.Verifier.Keys, Accepted: accepted}
		off := "VALID"
		if _, f := verifier.Verify(context.Background(), tok, w); f != nil {
			off = f.Reason
		}
		on := r.ask(a, nonce, tok, edit)
		t.Logf("%-28s offline: %-28s online: %s", name, off, on)
		if off == "VALID" || on != "200 "+off {
			t.Errorf("%s: offline %s, online %s", name, off, on)
		}
	}

	header := func(name string, edit func(map[string]any)) {
		var tok fakeguard.Token
		json.Unmarshal(token, &tok)
		raw, _ := b64Decode(tok.Signatures[0].Protected)
		var h map[string]any
		json.Unmarshal(raw, &h)
		edit(h)
		changed, _ := json.Marshal(h)
		tok.Signatures[0].Protected = base64.RawURLEncoding.EncodeToString(changed)
		b, _ := json.Marshal(tok)
		line(name, b, want, true, nil)
	}
	header("jwk header", func(h map[string]any) { h["jwk"] = map[string]any{} })
	header("other typ", func(h map[string]any) { h["typ"] = "JWT" })
	header("no crit", func(h map[string]any) { delete(h, "crit") })
	header("unknown profile", func(h map[string]any) { h["tg_profile"] = "tg-hybrid-2" })
	header("no tg_profile", func(h map[string]any) { delete(h, "tg_profile") })
	header("alg none", func(h map[string]any) { h["alg"] = "none" })
	header("no alg", func(h map[string]any) { delete(h, "alg") })
	header("headers differ in tg_ks", func(h map[string]any) { h["tg_ks"] = "ks-other" })
	header("other kid", func(h map[string]any) { h["kid"] = "other" })
	header("no kid", func(h map[string]any) { delete(h, "kid") })
	header("header re-serialised", func(map[string]any) {})

	shape := func(name string, edit func(m map[string]any, sigs []any)) {
		var m map[string]any
		json.Unmarshal(token, &m)
		edit(m, m["signatures"].([]any))
		b, _ := json.Marshal(m)
		line(name, b, want, true, nil)
	}
	shape("extra top-level member", func(m map[string]any, _ []any) { m["extra"] = 1 })
	shape("missing payload", func(m map[string]any, _ []any) { delete(m, "payload") })
	shape("unprotected header", func(_ map[string]any, s []any) { s[0].(map[string]any)["header"] = map[string]any{"a": 1} })
	shape("three signatures", func(m map[string]any, s []any) { m["signatures"] = append(s, s[0]) })
	shape("no signatures", func(m map[string]any, _ []any) { m["signatures"] = []any{} })
	shape("padded signature", func(_ map[string]any, s []any) {
		o := s[0].(map[string]any)
		o["signature"] = o["signature"].(string) + "=="
	})
	shape("space in payload", func(m map[string]any, _ []any) { m["payload"] = " " + m["payload"].(string) })
	shape("altered payload", func(m map[string]any, _ []any) {
		p := m["payload"].(string)
		m["payload"] = p[:len(p)-8] + "AAAA" + p[len(p)-4:]
	})
	var compact bytes.Buffer
	if err := json.Compact(&compact, token); err != nil {
		t.Fatal(err)
	}
	line("duplicate member", bytes.Replace(compact.Bytes(), []byte(`{`), []byte(`{"payload":"eyJ9",`), 1), want, true, nil)
	line("member name in other case", bytes.Replace(compact.Bytes(), []byte(`"payload"`), []byte(`"Payload"`), 1), want, true, nil)

	w := want
	w.Audience = "demo-shop"
	line("audience demo-shop", token, w, true, func(q map[string]any) { q["audience"] = "demo-shop" })
	w = want
	w.Purpose = "login"
	line("purpose login", token, w, true, func(q map[string]any) { q["purpose"] = "login" })
	line("mock not accepted", token, want, false, func(q map[string]any) { delete(q, "accepted_environments") })

	// Faults outside the evidence.
	for _, c := range []struct {
		name, want string
		evidence   string
		edit       func(map[string]any)
	}{
		{"audience not bound to the key", "403 forbidden", string(token), func(q map[string]any) { q["audience"] = "not-mine" }},
		{"evidence missing", "400 invalid_request", string(token), func(q map[string]any) { delete(q, "evidence") }},
		{"evidence a string", "400 invalid_request", `"a.b.c"`, nil},
		{"repeated request member", "400 invalid_request", string(token) + `,"nonce":"` + nonce + `"`, nil},
	} {
		got := r.ask(a, nonce, []byte(c.evidence), c.edit)
		t.Logf("%-28s online: %s", c.name, got)
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}

	r.stillValid(a, nonce, token) // none of the above used it up

	resp, err := http.Get(r.real + "/.well-known/telcoguard/jwks.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc map[string]any
	json.NewDecoder(resp.Body).Decode(&doc)
	t.Logf("key document: %d Content-Type=%s Cache-Control=%q key sets=%v", resp.StatusCode,
		resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"), doc["tg_key_sets"])
}

// Waits out a token's real lifetime (about 135 s), so it runs only on request.
func TestRealExpiry(t *testing.T) {
	if os.Getenv("TELCOGUARD_REAL_SLOW") == "" {
		t.Skip("set TELCOGUARD_REAL_SLOW=1 to wait out a token's lifetime")
	}
	r := newRealEnv(t)
	a, vrf, nonce, token := r.held(0)
	var claims struct{ Iat, Exp int64 }
	decodeClaims(t, token, &claims)
	t.Logf("exp - iat = %d", claims.Exp-claims.Iat)

	time.Sleep(time.Until(time.Unix(claims.Exp+2, 0)))
	o := r.settle(a.TxnID, vrf, nonce, token)
	r.report("2 s after exp", o)
	if o.Offline.Status != relying.CheckPassed || !slices.Equal(o.Online.Reasons, []string{"expired"}) {
		t.Errorf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)

	time.Sleep(time.Until(time.Unix(claims.Exp+11, 0)))
	r.wantNoPayment(r.refused("11 s after exp", a.TxnID, vrf, nonce, token, evidence.Expired))
}
