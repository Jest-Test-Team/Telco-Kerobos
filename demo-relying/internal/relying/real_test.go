package relying_test

// These tests run the relying service against a real mock TelcoGuard. They are
// skipped unless TELCOGUARD_REAL_URL and TELCOGUARD_REAL_KEYS (the demo-keys.json
// written by demo-seed) are set. A proxy in between tampers with and drops
// traffic. Each test logs what TelcoGuard answered.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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
	real, key string

	tamper     func(token map[string]any) // changes issued evidence on the way back
	onIssued   func(vrf, nonce string)
	verifyDown atomic.Int32 // 1 closes the connection, 2 stalls past 2 s
	lastToken  []byte
	lastVerify string // raw answer of online verify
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
	r := &realEnv{real: real}
	tenant := ""
	for _, tn := range file.Tenants {
		for _, k := range tn.Keys {
			if tn.Name == "demo-a" && k.Name == "full" {
				r.key, tenant = k.Key, tn.TenantID
			}
		}
	}

	base := newEnv(t) // database and service; the stand-in is replaced below
	r.env = base
	target, err := url.Parse(real)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(target) },
		ModifyResponse: func(resp *http.Response) error {
			path := resp.Request.URL.Path
			isIssue := strings.HasSuffix(path, "/evidence") && resp.StatusCode == 201
			if !isIssue && path != "/v1/evidence/verify" {
				return nil
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			if isIssue {
				var out map[string]any
				if err := json.Unmarshal(body, &out); err != nil {
					return err
				}
				token := out["evidence"].(map[string]any)
				if r.tamper != nil {
					r.tamper(token)
				}
				r.lastToken, _ = json.Marshal(token)
				body, _ = json.Marshal(out)
				if r.onIssued != nil {
					var claims struct {
						Nonce          string
						VerificationID string `json:"verification_id"`
					}
					decodeClaims(t, r.lastToken, &claims)
					r.onIssued(claims.VerificationID, claims.Nonce)
				}
			} else {
				r.lastVerify = strconv.Itoa(resp.StatusCode) + " " + string(bytes.TrimSpace(body))
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/evidence/verify" {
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
	svc := r.svc
	svc.Client = &telcoguard.Client{BaseURL: server.URL, APIKey: r.key, HTTP: httpClient}
	svc.Verifier.Keys = &evidence.KeyCache{URL: server.URL + "/.well-known/telcoguard/jwks.json", Client: httpClient}
	svc.Issuer, svc.TenantID = fakeguard.Issuer, tenant // the issuer is the one in config/demo.yaml
	return r
}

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

// call talks to TelcoGuard directly, playing the web app.
func (r *realEnv) call(method, path string, headers map[string]string, in any) (int, map[string]any) {
	r.t.Helper()
	b, _ := json.Marshal(in)
	req, err := http.NewRequest(method, r.real+path, bytes.NewReader(b))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", rand.Text())
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// freshNumber is in the drama range the mock operator answers "not swapped" for.
func freshNumber() string {
	n, err := rand.Int(rand.Reader, big.NewInt(200))
	if err != nil {
		panic(err)
	}
	return "+447700900" + strconv.Itoa(800+int(n.Int64()))
}

// verify starts a verification for the payment and returns its id and status.
func (r *realEnv) verify(a *relying.Action, number, scenario string) (string, string) {
	r.t.Helper()
	body := map[string]any{
		"phone_number": number, "methods": []string{"number_verification", "sms_otp"}, "purpose": a.Purpose,
		"audience": "routekit", "session_binding": strings.Repeat("A", 17) + rand.Text(), "initiator_ref": "usr_" + rand.Text(),
		"end_user_ip": "203.0.113.7", "demo_scenario": scenario,
		"transaction": map[string]any{"id": a.TxnID, "digest": a.Digest, "expires_at": a.ExpiresAt.Format(time.RFC3339)},
	}
	status, view := r.call("POST", "/v1/verifications", nil, body)
	if status != 201 {
		r.t.Fatalf("start: %d %v", status, view)
	}
	return view["verification_id"].(string), view["status"].(string)
}

func (r *realEnv) verified() (*relying.Action, string, string) {
	r.t.Helper()
	a, err := r.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42")
	if err != nil {
		r.t.Fatal(err)
	}
	number := freshNumber()
	vrf, status := r.verify(a, number, "network_confirms")
	if status != "verified" {
		r.t.Fatalf("status %s (a number with a remembered swap? restart TelcoGuard's database)", status)
	}
	return a, vrf, number
}

func (r *realEnv) report(name string, o *relying.Outcome) {
	r.t.Logf("%s: state=%s offline={passed:%v step:%d %s} online={passed:%v answered:%v %v} raw verify: %s",
		name, o.State, o.Offline.Passed, o.Offline.Step, o.Offline.Reason, o.Online.Passed, o.Online.Answered,
		o.Online.Reasons, redactClaims(r.lastVerify))
}

func redactClaims(s string) string {
	if i := strings.Index(s, `,"claims"`); i > 0 {
		return s[:i] + ",claims omitted}"
	}
	return s
}

// held gets evidence issued and leaves the payment pending with its nonce.
func (r *realEnv) held() (a *relying.Action, vrf, nonce string, token []byte) {
	r.t.Helper()
	a, vrf, _ = r.verified()
	r.verifyDown.Store(1)
	r.wantNoPayment(r.finish(a.TxnID, vrf))
	r.verifyDown.Store(0)
	now, err := r.svc.Action(context.Background(), a.TxnID)
	if err != nil {
		r.t.Fatal(err)
	}
	return now, vrf, now.Nonce, r.lastToken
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
		if !o.Offline.Passed || !o.Online.Passed {
			t.Fatalf("results not shown: %+v", o)
		}
	}
	_, again := r.call("POST", "/v1/evidence/verify", nil, map[string]any{
		"evidence": json.RawMessage(r.lastToken), "audience": "routekit", "purpose": a.Purpose, "nonce": mustNonce(r, a.TxnID),
		"transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}, "accepted_environments": []string{"mock"},
	})
	t.Logf("second online verify of the same token: %v", again)
	status, result := r.call("GET", "/v1/verifications/"+vrf+"/result", nil, nil)
	t.Logf("result after payment: %d status=%v evidence=%v", status, result["status"], result["evidence"])
	status, problem := r.call("POST", "/v1/verifications/"+vrf+"/evidence", nil, map[string]any{
		"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
	t.Logf("issue after consumption: %d %v", status, problem["code"])
}

func mustNonce(r *realEnv, txnID string) string {
	a, err := r.svc.Action(context.Background(), txnID)
	if err != nil {
		r.t.Fatal(err)
	}
	return a.Nonce
}

func TestRealWrongTransaction(t *testing.T) {
	r := newRealEnv(t)
	_, otherVrf, _, otherToken := r.held()
	a, vrf, nonce, _ := r.held()

	o := r.settle(a.TxnID, vrf, nonce, otherToken)
	r.report("evidence of another payment", o)
	if o.Offline.Reason != evidence.TransactionMismatch {
		t.Fatalf("%+v", o.Offline)
	}
	r.wantNoPayment(o)

	o = r.finish(a.TxnID, otherVrf)
	t.Logf("finish with another payment's verification: %s: %s", o.State, o.Message)
	r.wantNoPayment(o)

	b, vrfB, nonceB, tokenB := r.held()
	if _, err := r.pool.Exec(context.Background(), "UPDATE pending_actions SET amount_minor = 999999 WHERE txn_id = $1", b.TxnID); err != nil {
		t.Fatal(err)
	}
	o = r.settle(b.TxnID, vrfB, nonceB, tokenB)
	r.report("amount changed after verification", o)
	if o.Offline.Reason != evidence.TransactionMismatch || o.Online.Passed {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)
}

func TestRealReusedNonce(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, oldNonce, oldToken := r.held()
	r.verifyDown.Store(1)
	r.finish(a.TxnID, vrf)
	r.verifyDown.Store(0)
	nonce := mustNonce(r, a.TxnID)
	if nonce == oldNonce {
		t.Fatal("nonce was not replaced")
	}
	o := r.settle(a.TxnID, vrf, nonce, oldToken)
	r.report("token carrying a discarded nonce", o)
	if o.Offline.Reason != evidence.NonceMismatch || o.Online.Passed {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)

	paid := r.finish(a.TxnID, vrf)
	r.report("third issue", paid)
	token, usedNonce := r.lastToken, mustNonce(r, a.TxnID)
	if o := r.settle(a.TxnID, vrf, usedNonce, token); o.State != relying.StateAlreadyPaid {
		t.Fatalf("replay on the same payment: %+v", o)
	}
	b, vrfB, nonceB, _ := r.held0(1)
	o = r.settle(b.TxnID, vrfB, nonceB, token)
	r.report("completed payment's token on a new payment", o)
	if o.State != relying.StateNotPaid || o.Offline.Passed || o.Online.Passed {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	r.wantPayments(1)
}

// held0 is held for a test that already has n payments.
func (r *realEnv) held0(n int) (a *relying.Action, vrf, nonce string, token []byte) {
	r.t.Helper()
	a, vrf, _ = r.verified()
	r.verifyDown.Store(1)
	if o := r.finish(a.TxnID, vrf); o.Paid {
		r.t.Fatal("paid with verify down")
	}
	r.verifyDown.Store(0)
	r.wantPayments(n)
	return a, vrf, mustNonce(r, a.TxnID), r.lastToken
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
	r.wantNoPayment(o)
}

func TestRealBlockedEvidence(t *testing.T) {
	r := newRealEnv(t)
	// A number of its own range, because this test leaves it remembered as
	// swapped; one left over from an earlier run is skipped.
	var a *relying.Action
	var vrf, number, state string
	for range 20 {
		var err error
		if a, err = r.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42"); err != nil {
			t.Fatal(err)
		}
		n, err := rand.Int(rand.Reader, big.NewInt(100))
		if err != nil {
			t.Fatal(err)
		}
		number = "+447700900" + strconv.Itoa(700+int(n.Int64()))
		if vrf, state = r.verify(a, number, "network_confirms"); state == "verified" {
			break
		}
	}
	if state != "verified" {
		t.Fatal("no unswapped number found: restart TelcoGuard with a fresh database")
	}
	r.onIssued = func(string, string) {
		r.onIssued = nil
		later, err := r.svc.Begin(context.Background(), 1, "GBP", "p")
		if err != nil {
			t.Fatal(err)
		}
		_, status := r.verify(later, number, "sim_swap_detected")
		t.Logf("later verification of the same number: %s", status)
	}
	o := r.finish(a.TxnID, vrf)
	r.report("blocked after issue", o)
	if o.State != relying.StateDropped || !o.Offline.Passed || !slices.Contains(o.Online.Reasons, "evidence_blocked") {
		t.Fatalf("%+v %+v %+v", o, o.Offline, o.Online)
	}
	r.wantNoPayment(o)
	status, problem := r.call("POST", "/v1/verifications/"+vrf+"/evidence", nil, map[string]any{
		"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
	_, result := r.call("GET", "/v1/verifications/"+vrf+"/result", nil, nil)
	t.Logf("issue after block: %d %v; result status=%v decision=%v evidence=%v", status, problem["code"], result["status"], result["decision"], result["evidence"])
}

func TestRealReplacedEvidence(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	r.onIssued = func(string, string) {
		r.onIssued = nil
		status, _ := r.call("POST", "/v1/verifications/"+vrf+"/evidence", nil, map[string]any{
			"nonce": rand.Text(), "transaction": map[string]string{"id": a.TxnID, "digest": a.Digest}})
		t.Logf("second issue: %d", status)
	}
	o := r.finish(a.TxnID, vrf)
	r.report("replaced", o)
	if !o.Offline.Passed || !slices.Equal(o.Online.Reasons, []string{"superseded"}) {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)
}

func TestRealOneMissingSignature(t *testing.T) {
	sigs := func(tok map[string]any) []any { return tok["signatures"].([]any) }
	alg := func(sig any) string {
		p, _ := b64Decode(sig.(map[string]any)["protected"].(string))
		var h struct{ Alg string }
		json.Unmarshal(p, &h)
		return h.Alg
	}
	keep := func(want string) func(map[string]any) {
		return func(tok map[string]any) {
			for _, s := range sigs(tok) {
				if alg(s) == want {
					tok["signatures"] = []any{s}
				}
			}
		}
	}
	twice := func(want string) func(map[string]any) {
		return func(tok map[string]any) {
			for _, s := range sigs(tok) {
				if alg(s) == want {
					tok["signatures"] = []any{s, s}
				}
			}
		}
	}
	for name, tamper := range map[string]func(map[string]any){
		"ML-DSA-65 removed": keep("ES256"),
		"ES256 removed":     keep("ML-DSA-65"),
		"ES256 twice":       twice("ES256"),
		"ML-DSA-65 twice":   twice("ML-DSA-65"),
	} {
		t.Run(name, func(t *testing.T) {
			r := newRealEnv(t)
			r.tamper = tamper
			a, vrf, _ := r.verified()
			o := r.finish(a.TxnID, vrf)
			r.report(name, o)
			if o.Offline.Passed || o.Online.Passed || !o.Online.Called {
				t.Fatalf("%+v %+v", o.Offline, o.Online)
			}
			r.wantNoPayment(o)
		})
	}
}

func TestRealUnreachableVerify(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, _ := r.verified()
	for _, mode := range []int32{1, 2} {
		r.verifyDown.Store(mode)
		o := r.finish(a.TxnID, vrf)
		t.Logf("mode %d: %s: %s", mode, o.State, o.Online.Error)
		if !o.Offline.Passed || o.Online.Answered {
			t.Fatalf("%+v %+v", o.Offline, o.Online)
		}
		r.wantNoPayment(o)
	}
	r.verifyDown.Store(0)
	if o := r.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("after recovery: %+v %+v", o, o.Online)
	}
	r.wantPayments(1)
}

func TestRealVerificationStates(t *testing.T) {
	for _, scenario := range []string{"sim_swap_unavailable", "sim_swap_detected"} {
		r := newRealEnv(t)
		a, err := r.svc.Begin(context.Background(), 1, "GBP", "p")
		if err != nil {
			t.Fatal(err)
		}
		vrf, status := r.verify(a, freshNumberFor(scenario), scenario)
		o := r.finish(a.TxnID, vrf)
		t.Logf("%s: verification %s, relying %s: %s", scenario, status, o.State, o.Message)
		r.wantNoPayment(o)
	}
}

// A detection is remembered for its number, so it gets a range of its own.
func freshNumberFor(scenario string) string {
	if scenario == "sim_swap_detected" {
		return "+447700900201"
	}
	return freshNumber()
}

func b64Decode(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// The same altered tokens and requests go to the offline check and to online
// verify; the log is the comparison.
func TestRealDifferential(t *testing.T) {
	r := newRealEnv(t)
	a, vrf, nonce, token := r.held()
	want := evidence.Expected{Issuer: r.svc.Issuer, TenantID: r.svc.TenantID, Audience: "routekit", Purpose: a.Purpose,
		TxnID: a.TxnID, TxnDigest: a.Digest, Nonce: nonce, VerificationID: vrf}

	request := func() map[string]any {
		return map[string]any{"audience": "routekit", "purpose": a.Purpose, "nonce": nonce,
			"transaction": map[string]any{"id": a.TxnID, "digest": a.Digest}, "accepted_environments": []string{"mock"}}
	}
	online := func(tok []byte, edit func(map[string]any)) string {
		req := request()
		req["evidence"] = json.RawMessage(tok)
		if edit != nil {
			edit(req)
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the altered token's bytes: json.Marshal would tidy duplicates away.
		b = bytes.Replace(b, []byte(`"evidence":`+string(mustCompact(t, tok))), []byte(`"evidence":`+string(tok)), 1)
		hr, _ := http.NewRequest("POST", r.real+"/v1/evidence/verify", bytes.NewReader(b))
		hr.Header.Set("Authorization", "Bearer "+r.key)
		hr.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var v struct {
			Valid   bool
			Reasons []string
			Code    string
		}
		json.Unmarshal(body, &v)
		if v.Valid {
			return "VALID"
		}
		return strconv.Itoa(resp.StatusCode) + " " + strings.Join(v.Reasons, ",") + v.Code
	}
	offline := func(tok []byte, w evidence.Expected, mock bool) string {
		verifier := &evidence.Verifier{Keys: r.svc.Verifier.Keys, AcceptMock: mock}
		if _, f := verifier.Verify(context.Background(), tok, w); f != nil {
			return "step " + strconv.Itoa(f.Step) + " " + f.Reason
		}
		return "VALID"
	}
	line := func(name string, tok []byte, w evidence.Expected, mock bool, edit func(map[string]any)) {
		off, on := offline(tok, w, mock), online(tok, edit)
		t.Logf("%-28s offline: %-34s online: %s", name, off, on)
		if off == "VALID" || on == "VALID" {
			t.Errorf("%s was accepted", name)
		}
	}

	header := func(name string, index int, edit func(map[string]any)) {
		var tok fakeguard.Token
		json.Unmarshal(token, &tok)
		raw, _ := b64Decode(tok.Signatures[index].Protected)
		var h map[string]any
		json.Unmarshal(raw, &h)
		edit(h)
		changed, _ := json.Marshal(h)
		tok.Signatures[index].Protected = base64.RawURLEncoding.EncodeToString(changed)
		b, _ := json.Marshal(tok)
		line(name, b, want, true, nil)
	}
	header("jwk header", 0, func(h map[string]any) { h["jwk"] = map[string]any{} })
	header("other typ", 0, func(h map[string]any) { h["typ"] = "JWT" })
	header("no crit", 0, func(h map[string]any) { delete(h, "crit") })
	header("unknown profile", 0, func(h map[string]any) { h["tg_profile"] = "tg-hybrid-2" })
	header("alg none", 0, func(h map[string]any) { h["alg"] = "none" })
	header("headers differ in tg_ks", 0, func(h map[string]any) { h["tg_ks"] = "ks-other" })
	header("other kid", 0, func(h map[string]any) { h["kid"] = "other" })
	header("header re-serialised", 0, func(map[string]any) {})

	shape := func(name string, edit func(m map[string]any, sigs []any)) {
		var m map[string]any
		json.Unmarshal(token, &m)
		edit(m, m["signatures"].([]any))
		b, _ := json.Marshal(m)
		line(name, b, want, true, nil)
	}
	shape("extra top-level member", func(m map[string]any, _ []any) { m["extra"] = 1 })
	shape("unprotected header", func(_ map[string]any, s []any) { s[0].(map[string]any)["header"] = map[string]any{"a": 1} })
	shape("three signatures", func(m map[string]any, s []any) { m["signatures"] = append(s, s[0]) })
	shape("no signatures", func(m map[string]any, _ []any) { m["signatures"] = []any{} })
	shape("padded signature", func(_ map[string]any, s []any) {
		o := s[0].(map[string]any)
		o["signature"] = o["signature"].(string) + "=="
	})
	shape("altered payload", func(m map[string]any, _ []any) {
		p := m["payload"].(string)
		m["payload"] = p[:len(p)-8] + "AAAA" + p[len(p)-4:]
	})
	compact := mustCompact(t, token)
	line("duplicate member", bytes.Replace(compact, []byte(`{`), []byte(`{"payload":"eyJ9",`), 1), want, true, nil)
	line("member name in other case", bytes.Replace(compact, []byte(`"payload"`), []byte(`"Payload"`), 1), want, true, nil)

	w := want
	w.Audience = "demo-shop"
	line("audience demo-shop", token, w, true, func(q map[string]any) { q["audience"] = "demo-shop" })
	w = want
	w.Purpose = "login"
	line("purpose login", token, w, true, func(q map[string]any) { q["purpose"] = "login" })
	line("mock not accepted", token, want, false, func(q map[string]any) { delete(q, "accepted_environments") })
	t.Logf("audience not bound to the key: %s", online(token, func(q map[string]any) { q["audience"] = "not-mine" }))

	// None of the above consumed the token.
	if got := online(token, nil); got != "VALID" {
		t.Errorf("the untouched token: %s", got)
	}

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

func mustCompact(t *testing.T, b []byte) []byte {
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// Waits out a token's real lifetime (about 135 s), so it runs only on request.
func TestRealExpiry(t *testing.T) {
	if os.Getenv("TELCOGUARD_REAL_SLOW") == "" {
		t.Skip("set TELCOGUARD_REAL_SLOW=1 to wait out a token's lifetime")
	}
	r := newRealEnv(t)
	a, vrf, nonce, token := r.held()
	var claims struct{ Iat, Exp int64 }
	decodeClaims(t, token, &claims)
	t.Logf("exp - iat = %d", claims.Exp-claims.Iat)

	time.Sleep(time.Until(time.Unix(claims.Exp+2, 0)))
	o := r.settle(a.TxnID, vrf, nonce, token)
	r.report("2 s after exp", o)
	if !o.Offline.Passed || !slices.Equal(o.Online.Reasons, []string{"expired"}) {
		t.Errorf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)

	time.Sleep(time.Until(time.Unix(claims.Exp+11, 0)))
	o = r.settle(a.TxnID, vrf, nonce, token)
	r.report("11 s after exp", o)
	if o.Offline.Reason != evidence.Expired || o.Online.Passed {
		t.Errorf("%+v %+v", o.Offline, o.Online)
	}
	r.wantNoPayment(o)
}

// Encodings of a genuine signature that section 2 does not allow. They change
// no signed byte, so this records whether each side insists on the exact form.
func TestRealLooseEncodings(t *testing.T) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	for name, loosen := range map[string]func(string) string{
		"line break inside a signature": func(s string) string { return s[:10] + "\n" + s[10:] },
		"unused trailing bits set": func(s string) string {
			return s[:len(s)-1] + string(alphabet[strings.IndexByte(alphabet, s[len(s)-1])|1])
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRealEnv(t)
			r.tamper = func(tok map[string]any) {
				for _, s := range tok["signatures"].([]any) {
					m := s.(map[string]any)
					if sig := m["signature"].(string); len(sig) == 86 { // ES256
						m["signature"] = loosen(sig)
					}
				}
			}
			a, vrf, _ := r.verified()
			o := r.finish(a.TxnID, vrf)
			r.report(name, o)
			if o.Offline.Passed {
				t.Errorf("offline check accepted it")
			}
			r.wantNoPayment(o)
		})
	}
}
