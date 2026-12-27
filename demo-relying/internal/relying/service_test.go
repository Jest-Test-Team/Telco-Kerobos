package relying_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"demo-relying/internal/evidence"
	"demo-relying/internal/fakeguard"
	"demo-relying/internal/relying"
	"demo-relying/internal/telcoguard"
)

var databaseURL string

// TestMain uses RELYING_TEST_DATABASE_URL, or starts a private PostgreSQL that
// listens only on a Unix socket in a temporary directory and is removed again.
func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if databaseURL = os.Getenv("RELYING_TEST_DATABASE_URL"); databaseURL != "" {
		return m.Run()
	}
	dir, err := os.MkdirTemp("/tmp", "relying-pg-") // short, for the socket path limit
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	data := filepath.Join(dir, "data")
	// initdb and pg_ctl are taken from beside the server binary: a client-only
	// install (libpq) puts an initdb on PATH that has no server.
	bin := os.Getenv("PG_BIN")
	if bin == "" {
		server, err := exec.LookPath("postgres")
		if err == nil {
			server, err = filepath.EvalSymlinks(server)
		}
		if err != nil {
			panic("no postgres on PATH: set PG_BIN or RELYING_TEST_DATABASE_URL: " + err.Error())
		}
		bin = filepath.Dir(server)
	}
	command := func(name string, args ...string) {
		c := exec.Command(filepath.Join(bin, name), args...)
		c.Env = append(os.Environ(), "LC_ALL=C")
		if out, err := c.CombinedOutput(); err != nil {
			panic(name + " failed (PostgreSQL tools on PATH, or set RELYING_TEST_DATABASE_URL): " + err.Error() + "\n" + string(out))
		}
	}
	command("initdb", "-D", data, "-U", "relying", "--auth=trust", "--no-sync")
	command("pg_ctl", "-D", data, "-w", "-l", filepath.Join(dir, "log"), "-o", "-c listen_addresses='' -c fsync=off -k "+dir, "start")
	defer command("pg_ctl", "-D", data, "-m", "fast", "-w", "stop")
	databaseURL = "host=" + dir + " user=relying dbname=postgres"
	return m.Run()
}

type env struct {
	t    *testing.T
	fake *fakeguard.Server
	url  string
	pool *pgxpool.Pool
	svc  *relying.Service
	pays atomic.Int32
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	pool, err := relying.OpenStore(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, "TRUNCATE used_jti, pending_actions"); err != nil {
		t.Fatal(err)
	}
	fake := fakeguard.NewServer()
	server := httptest.NewServer(fake.Handler())
	t.Cleanup(server.Close)
	e := &env{t: t, fake: fake, url: server.URL, pool: pool}
	e.svc = e.service()
	return e
}

func (e *env) service() *relying.Service {
	httpClient := telcoguard.NewHTTPClient()
	return &relying.Service{
		Pool:   e.pool,
		Client: &telcoguard.Client{BaseURL: e.url, APIKey: "test-key", HTTP: httpClient},
		Verifier: &evidence.Verifier{
			Keys:       &evidence.KeyCache{URL: e.url + "/.well-known/telcoguard/jwks.json", Client: httpClient},
			AcceptMock: true,
		},
		Issuer: fakeguard.Issuer, TenantID: fakeguard.TenantID, Audience: fakeguard.Audience,
		AcceptMock: true, RetryPause: 10 * time.Millisecond,
		OnPay: func(context.Context, *relying.Action) error { e.pays.Add(1); return nil },
	}
}

func (e *env) begin() (*relying.Action, string) {
	e.t.Helper()
	a, err := e.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42")
	if err != nil {
		e.t.Fatal(err)
	}
	return a, e.fake.NewVerification(a.TxnID, a.Digest, "verified")
}

func (e *env) finish(txnID, verificationID string) *relying.Outcome {
	e.t.Helper()
	o, err := e.svc.Finish(context.Background(), txnID, verificationID)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

// paid counts the payments the database holds.
func (e *env) paid() (done, jti int) {
	e.t.Helper()
	err := e.pool.QueryRow(context.Background(),
		"SELECT (SELECT count(*) FROM pending_actions WHERE done_at IS NOT NULL), (SELECT count(*) FROM used_jti)").Scan(&done, &jti)
	if err != nil {
		e.t.Fatal(err)
	}
	return done, jti
}

func (e *env) wantNoPayment(o *relying.Outcome) {
	e.t.Helper()
	done, jti := e.paid()
	if o.Paid || o.State == relying.StatePaid || done != 0 || jti != 0 || e.pays.Load() != 0 {
		e.t.Fatalf("payment happened or was reported: %+v done=%d jti=%d pays=%d", o, done, jti, e.pays.Load())
	}
}

func (e *env) wantPayments(n int) {
	e.t.Helper()
	done, jti := e.paid()
	if done != n || jti != n || int(e.pays.Load()) != n {
		e.t.Fatalf("want %d payments, got done=%d jti=%d pays=%d", n, done, jti, e.pays.Load())
	}
}

func TestValidEvidencePaysOnce(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	o := e.finish(a.TxnID, vrf)
	if o.State != relying.StatePaid || !o.Offline.Passed || !o.Online.Passed || !strings.Contains(o.Notice, "PRETEND") {
		t.Fatalf("%+v %+v %+v", o, o.Offline, o.Online)
	}
	again := e.finish(a.TxnID, vrf)
	if again.State != relying.StateAlreadyPaid || !again.Offline.Passed || !again.Online.Passed {
		t.Fatalf("%+v", again)
	}
	e.wantPayments(1)
	if issues, verifies := e.fake.Counts(); issues != 1 || verifies != 1 {
		t.Fatalf("issues=%d verifies=%d", issues, verifies)
	}
}

func concurrently(n int, f func(i int) *relying.Outcome) []*relying.Outcome {
	out := make([]*relying.Outcome, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = f(i)
		}()
	}
	close(start)
	wg.Wait()
	return out
}

func countPaid(t *testing.T, out []*relying.Outcome) (n int) {
	for _, o := range out {
		if o == nil {
			t.Error("a request returned an error")
		} else if o.State == relying.StatePaid {
			n++
		}
	}
	return n
}

func TestConcurrentFinishPaysOnce(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	out := concurrently(30, func(int) *relying.Outcome {
		o, err := e.svc.Finish(context.Background(), a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		return o
	})
	if n := countPaid(t, out); n != 1 {
		t.Fatalf("%d requests reported a new payment", n)
	}
	e.wantPayments(1)
}

// Without the in-process lock: the database alone must allow only one.
func TestConcurrentSettleOfOneTokenPaysOnce(t *testing.T) {
	for _, onlineSingleUse := range []bool{true, false} {
		e := newEnv(t)
		e.fake.AlwaysValid = !onlineSingleUse
		a, vrf, nonce, token := e.issueWithoutSettling()
		out := concurrently(20, func(int) *relying.Outcome {
			o, err := e.svc.Settle(context.Background(), a.TxnID, vrf, nonce, token)
			if err != nil {
				t.Error(err)
			}
			return o
		})
		if n := countPaid(t, out); n != 1 {
			t.Fatalf("single use online=%v: %d payments reported", onlineSingleUse, n)
		}
		e.wantPayments(1)
	}
}

func TestTwoInstancesPayAtMostOnce(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	instances := []*relying.Service{e.svc, e.service()}
	out := concurrently(20, func(i int) *relying.Outcome {
		o, err := instances[i%2].Finish(context.Background(), a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		return o
	})
	n := countPaid(t, out)
	if n > 1 {
		t.Fatalf("%d payments", n)
	}
	e.wantPayments(n)
}

// issueWithoutSettling gets a token the way Finish does and stops before the
// checks, leaving the payment pending with that nonce.
func (e *env) issueWithoutSettling() (a *relying.Action, vrf, nonce string, token []byte) {
	e.t.Helper()
	a, vrf = e.begin()
	saved := e.fake.VerifyHook
	e.fake.VerifyHook = unavailable
	o := e.finish(a.TxnID, vrf)
	e.fake.VerifyHook = saved
	e.wantNoPayment(o)
	now, err := e.svc.Action(context.Background(), a.TxnID)
	if err != nil {
		e.t.Fatal(err)
	}
	return now, vrf, now.Nonce, e.fake.LastToken
}

func unavailable(w http.ResponseWriter) bool {
	w.WriteHeader(http.StatusServiceUnavailable)
	return true
}

func (e *env) settle(txnID, vrf, nonce string, token []byte) *relying.Outcome {
	e.t.Helper()
	o, err := e.svc.Settle(context.Background(), txnID, vrf, nonce, token)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

func TestWrongTransaction(t *testing.T) {
	t.Run("evidence for another payment", func(t *testing.T) {
		e := newEnv(t)
		e.fake.AlwaysValid = true // the offline check alone must refuse it
		_, _, _, other := e.issueWithoutSettling()
		a, vrf, nonce, _ := e.issueWithoutSettling()
		o := e.settle(a.TxnID, vrf, nonce, other)
		if o.Offline.Reason != evidence.TransactionMismatch {
			t.Fatalf("%+v", o.Offline)
		}
		e.wantNoPayment(o)
	})
	t.Run("payment changed after the verification", func(t *testing.T) {
		e := newEnv(t)
		a, vrf, nonce, token := e.issueWithoutSettling()
		if _, err := e.pool.Exec(context.Background(), "UPDATE pending_actions SET amount_minor = 999999 WHERE txn_id = $1", a.TxnID); err != nil {
			t.Fatal(err)
		}
		o := e.settle(a.TxnID, vrf, nonce, token)
		if o.Offline.Reason != evidence.TransactionMismatch || o.Online.Passed {
			t.Fatalf("%+v %+v", o.Offline, o.Online)
		}
		e.wantNoPayment(o)
	})
	t.Run("verification of another payment", func(t *testing.T) {
		e := newEnv(t)
		_, otherVrf := e.begin()
		a, _ := e.begin()
		e.wantNoPayment(e.finish(a.TxnID, otherVrf))
	})
}

func TestReusedNonce(t *testing.T) {
	t.Run("discarded nonce of an earlier request", func(t *testing.T) {
		e := newEnv(t)
		e.fake.AlwaysValid = true
		a, vrf, oldNonce, oldToken := e.issueWithoutSettling()
		e.fake.VerifyHook = unavailable
		e.finish(a.TxnID, vrf) // a new nonce replaces the old one
		e.fake.VerifyHook = nil
		now, _ := e.svc.Action(context.Background(), a.TxnID)
		if now.Nonce == oldNonce {
			t.Fatal("nonce was not replaced")
		}
		// Presented under either nonce, the old token pays nothing.
		e.wantNoPayment(e.settle(a.TxnID, vrf, oldNonce, oldToken))
		o := e.settle(a.TxnID, vrf, now.Nonce, oldToken)
		if o.Offline.Reason != evidence.NonceMismatch {
			t.Fatalf("%+v", o.Offline)
		}
		e.wantNoPayment(o)
	})
	t.Run("token of a completed payment", func(t *testing.T) {
		e := newEnv(t)
		e.fake.AlwaysValid = true
		a, vrf := e.begin()
		e.finish(a.TxnID, vrf)
		token := e.fake.LastToken
		now, _ := e.svc.Action(context.Background(), a.TxnID)
		if o := e.settle(a.TxnID, vrf, now.Nonce, token); o.State != relying.StateAlreadyPaid {
			t.Fatalf("%+v", o)
		}
		b, vrfB := e.begin()
		e.fake.VerifyHook = unavailable
		e.finish(b.TxnID, vrfB)
		e.fake.VerifyHook = nil
		nowB, _ := e.svc.Action(context.Background(), b.TxnID)
		o := e.settle(b.TxnID, vrfB, nowB.Nonce, token)
		if o.State != relying.StateNotPaid || o.Offline.Passed {
			t.Fatalf("%+v", o)
		}
		e.wantPayments(1)
	})
}

func TestBlockedEvidence(t *testing.T) {
	t.Run("blocked after issue", func(t *testing.T) {
		e := newEnv(t)
		a, vrf := e.begin()
		e.fake.OnIssued = func(id string, _ []byte) { e.fake.Block(id) }
		o := e.finish(a.TxnID, vrf)
		if o.State != relying.StateDropped || !o.Offline.Passed || o.Online.Passed || o.Online.Reasons[0] != "evidence_blocked" {
			t.Fatalf("%+v %+v %+v", o, o.Offline, o.Online)
		}
		e.wantNoPayment(o)
		e.fake.OnIssued = nil
		e.wantNoPayment(e.finish(a.TxnID, vrf))
	})
	t.Run("issue refused", func(t *testing.T) {
		e := newEnv(t)
		a, vrf := e.begin()
		e.fake.IssueStatus = func(int) (int, string) { return 409, "evidence_blocked" }
		o := e.finish(a.TxnID, vrf)
		if o.State != relying.StateDropped {
			t.Fatalf("%+v", o)
		}
		e.wantNoPayment(o)
	})
}

func TestReplacedEvidence(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	e.fake.OnIssued = func(id string, _ []byte) { e.fake.Supersede(id) }
	o := e.finish(a.TxnID, vrf)
	if !o.Offline.Passed || o.Online.Passed || len(o.Online.Reasons) != 1 || o.Online.Reasons[0] != "superseded" {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	e.wantNoPayment(o)
}

func TestOneMissingSignature(t *testing.T) {
	for _, c := range []struct {
		name   string
		tamper func(*fakeguard.Token)
	}{
		{"ES256 removed", func(tok *fakeguard.Token) { tok.Signatures = tok.Signatures[1:] }},
		{"ML-DSA-65 removed", func(tok *fakeguard.Token) { tok.Signatures = tok.Signatures[:1] }},
		{"ES256 replaced by a second ML-DSA-65", func(tok *fakeguard.Token) { tok.Signatures[0] = tok.Signatures[1] }},
		{"ML-DSA-65 replaced by a second ES256", func(tok *fakeguard.Token) { tok.Signatures[1] = tok.Signatures[0] }},
		{"ES256 broken", func(tok *fakeguard.Token) { tok.Signatures[0].Signature = strings.Repeat("A", 86) }},
		{"ML-DSA-65 broken", func(tok *fakeguard.Token) { tok.Signatures[1].Signature = strings.Repeat("A", 4412) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.AlwaysValid = true // even if online verify wrongly says yes
			e.fake.Tamper = c.tamper
			a, vrf := e.begin()
			o := e.finish(a.TxnID, vrf)
			if o.Offline.Passed || !o.Online.Called {
				t.Fatalf("%+v %+v", o.Offline, o.Online)
			}
			e.wantNoPayment(o)
		})
	}
}

func TestUnreachableOnlineVerify(t *testing.T) {
	raw := func(status int, body string) func(http.ResponseWriter) bool {
		return func(w http.ResponseWriter) bool {
			w.WriteHeader(status)
			io.WriteString(w, body)
			return true
		}
	}
	release := make(chan struct{})
	defer close(release)
	dropConnection := func(w http.ResponseWriter) bool {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
		return true
	}
	for name, hook := range map[string]func(http.ResponseWriter) bool{
		"connection closed": dropConnection,
		"slower than 2 s": func(http.ResponseWriter) bool {
			select {
			case <-release:
			case <-time.After(3 * time.Second):
			}
			return false
		},
		"503":                  unavailable,
		"500":                  raw(500, `{"code":"internal_error"}`),
		"429":                  raw(429, `{"code":"rate_limited"}`),
		"401":                  raw(401, `{"code":"unauthorized"}`),
		"not JSON":             raw(200, `<html>ok</html>`),
		"empty object":         raw(200, `{}`),
		"valid without status": raw(200, `{"valid":true,"reasons":[]}`),
		"valid with a reason":  raw(200, `{"valid":true,"reasons":["expired"],"signature_status":"valid","expiry_status":"current"}`),
		"redirect": func(w http.ResponseWriter) bool {
			w.Header().Set("Location", "http://127.0.0.1:1/")
			w.WriteHeader(307)
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fake.VerifyHook = hook
			a, vrf := e.begin()
			o := e.finish(a.TxnID, vrf)
			if !o.Offline.Passed || !o.Online.Called || o.Online.Passed {
				t.Fatalf("%+v %+v", o.Offline, o.Online)
			}
			e.wantNoPayment(o)
		})
	}
	t.Run("nothing listening, then recovered", func(t *testing.T) {
		e := newEnv(t)
		a, vrf, nonce, token := e.issueWithoutSettling()
		good := e.svc.Client.BaseURL
		e.svc.Client.BaseURL = "http://127.0.0.1:1"
		o := e.settle(a.TxnID, vrf, nonce, token)
		if o.Online.Answered || o.Online.Error == "" {
			t.Fatalf("%+v", o.Online)
		}
		e.wantNoPayment(o)
		e.svc.Client.BaseURL = good
		if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
			t.Fatalf("after recovery: %+v %+v", o, o.Online)
		}
		e.wantPayments(1)
	})
}

func TestKeysUnreachable(t *testing.T) {
	e := newEnv(t)
	e.fake.KeysDown = true
	a, vrf := e.begin()
	o := e.finish(a.TxnID, vrf)
	if o.Offline.Passed {
		t.Fatalf("%+v", o.Offline)
	}
	e.wantNoPayment(o)
}

func TestFailedPretendActionRollsBack(t *testing.T) {
	e := newEnv(t)
	good := e.svc.OnPay
	e.svc.OnPay = func(context.Context, *relying.Action) error { return errors.New("boom") }
	a, vrf := e.begin()
	e.wantNoPayment(e.finish(a.TxnID, vrf))
	e.svc.OnPay = good
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
	e.wantPayments(1)
}

func TestVerificationStates(t *testing.T) {
	for status, want := range map[string]string{
		"manual_review": relying.StateWaiting, "code_sent": relying.StateWaiting,
		"denied": relying.StateDropped, "failed": relying.StateDropped,
		"expired": relying.StateDropped, "unavailable": relying.StateDropped,
	} {
		e := newEnv(t)
		a, err := e.svc.Begin(context.Background(), 1, "GBP", "p")
		if err != nil {
			t.Fatal(err)
		}
		o := e.finish(a.TxnID, e.fake.NewVerification(a.TxnID, a.Digest, status))
		if o.State != want {
			t.Errorf("%s: %+v", status, o)
		}
		if issues, _ := e.fake.Counts(); issues != 0 {
			t.Errorf("%s: evidence was requested", status)
		}
		e.wantNoPayment(o)
	}
}

func TestIssue503IsRetried(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	e.fake.IssueStatus = func(n int) (int, string) {
		if n < 3 {
			return 503, "service_unavailable"
		}
		return 0, ""
	}
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
}

func TestHTTP(t *testing.T) {
	e := newEnv(t)
	server := httptest.NewServer(e.svc.Handler())
	defer server.Close()

	post := func(path, contentType, body string) (int, map[string]any) {
		resp, err := http.Post(server.URL+path, contentType, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	status, begun := post("/payments", "application/json", `{"amount_minor":12500,"currency":"GBP","payee":"merchant_ref_42"}`)
	if status != 201 || !strings.Contains(begun["notice"].(string), "PRETEND") {
		t.Fatal(status, begun)
	}
	txn := begun["transaction"].(map[string]any)
	vrf := e.fake.NewVerification(txn["id"].(string), txn["digest"].(string), "verified")
	status, done := post("/payments/"+txn["id"].(string)+"/finish", "application/json", `{"verification_id":"`+vrf+`"}`)
	if status != 200 || done["state"] != "paid" || done["offline_check"].(map[string]any)["passed"] != true ||
		done["online_verify"].(map[string]any)["passed"] != true {
		t.Fatal(status, done)
	}
	resp, err := http.Get(server.URL + "/payments/" + txn["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, want := range []string{"PRETEND", "Offline check", "Online verify", "<td>passed</td>"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("page lacks %q:\n%s", want, page)
		}
	}

	if status, _ := post("/payments", "text/plain", `{}`); status != 415 {
		t.Error("form content type accepted", status)
	}
	if status, _ := post("/payments", "application/json", `{"amount_minor":-1,"currency":"GBP","payee":"x"}`); status != 400 {
		t.Error("negative amount", status)
	}
	if status, _ := post("/payments", "application/json", `{"amount_minor":1,"currency":"GBP","payee":"x\ny"}`); status != 400 {
		t.Error("line break in payee", status)
	}
	req, _ := http.NewRequest("GET", server.URL+"/", nil)
	req.Host = "attacker.example"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Error("foreign Host accepted", resp.StatusCode)
	}
}
