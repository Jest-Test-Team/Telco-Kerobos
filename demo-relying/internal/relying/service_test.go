package relying_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	t     *testing.T
	fake  *fakeguard.Server
	url   string
	pool  *pgxpool.Pool
	locks *pgxpool.Pool
	svc   *relying.Service
	pays  atomic.Int32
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
	e := &env{t: t, fake: fake, url: server.URL, pool: pool, locks: newPool(t)}
	e.svc = e.service()
	return e
}

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (e *env) service() *relying.Service {
	httpClient := telcoguard.NewHTTPClient()
	return &relying.Service{
		Pool:   e.pool,
		Locks:  e.locks,
		Client: &telcoguard.Client{BaseURL: e.url, APIKey: "test-key", HTTP: httpClient},
		Verifier: &evidence.Verifier{
			Keys:     &evidence.KeyCache{URL: e.url + "/.well-known/telcoguard/jwks.json", Client: httpClient},
			Accepted: []string{"mock"},
		},
		Issuer: fakeguard.Issuer, TenantID: fakeguard.TenantID, Audience: fakeguard.Audience,
		RetryPause: 10 * time.Millisecond,
		OnPay:      func(context.Context, *relying.Action) error { e.pays.Add(1); return nil },
	}
}

func (e *env) begin() (*relying.Action, string) {
	e.t.Helper()
	a, err := e.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42")
	if err != nil {
		e.t.Fatal(err)
	}
	return a, e.stored(a.TxnID, e.fake.NewVerification(a.TxnID, a.Digest, "verified"))
}

// stored records the verification with its payment, as the web app does.
func (e *env) stored(txnID, verificationID string) string {
	e.t.Helper()
	if err := e.svc.SetVerification(context.Background(), txnID, verificationID); err != nil {
		e.t.Fatal(err)
	}
	return verificationID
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
	instances := []*relying.Service{e.svc, e.copyOfService()}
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
		b, vrfB, nonceB, other := e.issueWithoutSettling()
		a, vrf, nonce, _ := e.issueWithoutSettling()
		e.wantNoPayment(e.refusedOffline(a.TxnID, vrf, nonce, other, evidence.TransactionMismatch))
		e.stillGood(b, vrfB, nonceB, other)
	})
	t.Run("payment changed after the verification", func(t *testing.T) {
		e := newEnv(t)
		a, vrf, nonce, token := e.issueWithoutSettling()
		if _, err := e.pool.Exec(context.Background(), "UPDATE pending_actions SET amount_minor = 999999 WHERE txn_id = $1", a.TxnID); err != nil {
			t.Fatal(err)
		}
		e.wantNoPayment(e.refusedOffline(a.TxnID, vrf, nonce, token, evidence.TransactionMismatch))
		e.stillGood(a, vrf, nonce, token)
	})
	t.Run("verification of another payment", func(t *testing.T) {
		e := newEnv(t)
		_, otherVrf := e.begin()
		a, _ := e.begin()
		e.wantNoPayment(e.finish(a.TxnID, otherVrf))
		if issues, verifies := e.fake.Counts(); issues != 0 || verifies != 0 {
			t.Fatal("another verification was used", issues, verifies)
		}
	})
	t.Run("stored verification is for another transaction", func(t *testing.T) {
		e := newEnv(t)
		a, err := e.svc.Begin(context.Background(), 1, "GBP", "p")
		if err != nil {
			t.Fatal(err)
		}
		vrf := e.stored(a.TxnID, e.fake.NewVerification("txn_other", a.Digest, "verified"))
		o := e.finish(a.TxnID, vrf)
		if !strings.Contains(o.Message, "transaction_mismatch") {
			t.Fatal(o.Message)
		}
		e.wantNoPayment(o)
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
		e.wantNoPayment(e.refusedOffline(a.TxnID, vrf, now.Nonce, oldToken, evidence.NonceMismatch))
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
		e.refusedOffline(b.TxnID, vrfB, nowB.Nonce, token, evidence.TransactionMismatch)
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
			var genuine []byte
			e.fake.Tamper = func(tok *fakeguard.Token) {
				genuine, _ = json.Marshal(tok)
				tok.Signatures = slices.Clone(tok.Signatures)
				c.tamper(tok)
			}
			a, vrf := e.begin()
			o := e.finish(a.TxnID, vrf)
			e.wantNotAsked(o)
			if _, verifies := e.fake.Counts(); verifies != 0 {
				t.Fatal("online verify was called", verifies)
			}
			e.wantNoPayment(o)
			now := e.pending(a.TxnID)
			e.stillGood(now, vrf, now.Nonce, genuine)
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

// wantNotAsked checks a refusal: shown as refused, online shown as not asked.
func (e *env) wantNotAsked(o *relying.Outcome) {
	e.t.Helper()
	if o.State != relying.StateNotPaid || o.Offline.Status != relying.CheckRefused || o.Offline.Passed ||
		o.Online.Status != relying.CheckNotAsked || o.Online.Called {
		e.t.Fatalf("%+v offline=%+v online=%+v", o, o.Offline, o.Online)
	}
}

// refusedOffline settles a token the offline check must refuse and confirms
// that no request reached online verify.
func (e *env) refusedOffline(txnID, vrf, nonce string, token []byte, reason string) *relying.Outcome {
	e.t.Helper()
	_, before := e.fake.Counts()
	o := e.settle(txnID, vrf, nonce, token)
	e.wantNotAsked(o)
	if o.Offline.Reason != reason {
		e.t.Fatalf("offline reason %+v, want %s", o.Offline, reason)
	}
	if _, after := e.fake.Counts(); after != before {
		e.t.Fatal("online verify was called")
	}
	return o
}

// stillGood verifies the genuine evidence online once: nothing used it up.
func (e *env) stillGood(a *relying.Action, vrf, nonce string, token []byte) {
	e.t.Helper()
	verify := func() *telcoguard.Verdict {
		v, err := e.svc.Client.Verify(context.Background(), telcoguard.VerifyRequest{
			Evidence: token, Audience: fakeguard.Audience, Purpose: "transaction", Nonce: nonce,
			Transaction: telcoguard.Transaction{ID: a.TxnID, Digest: a.Digest}, AcceptedEnvironments: []string{"mock"},
		})
		if err != nil {
			e.t.Fatal(err)
		}
		return v
	}
	e.fake.AlwaysValid = false
	if v := verify(); !v.Passed() {
		e.t.Fatalf("genuine evidence no longer verifies: %+v", v)
	}
	if v := verify(); v.Passed() {
		e.t.Fatal("verified twice")
	}
}

// pending checks that a payment can still be finished.
func (e *env) pending(txnID string) *relying.Action {
	e.t.Helper()
	a, err := e.svc.Action(context.Background(), txnID)
	if err != nil || a.DoneAt != nil || a.DroppedAt != nil {
		e.t.Fatal("not pending", err, a)
	}
	return a
}

func TestDefiniteRefusalsNeverReachOnlineVerify(t *testing.T) {
	type edit = func(*fakeguard.Token)
	header := func(e *env, name string, value any) edit {
		return func(tok *fakeguard.Token) {
			for i, alg := range []string{"ES256", "ML-DSA-65"} {
				h := e.fake.Signer.Header(alg)
				h[name] = value
				tok.Signatures[i] = e.fake.Signer.SignOne(alg, h, tok.Payload)
			}
		}
	}
	sql := func(e *env, txnID, query string) {
		if _, err := e.pool.Exec(context.Background(), query, txnID); err != nil {
			e.t.Fatal(err)
		}
	}
	at := func(e *env, d time.Duration) { e.svc.Verifier.Now = func() time.Time { return time.Now().Add(d) } }
	cases := []struct {
		name, reason string
		setup        func(e *env, txnID string) edit // edit may be nil
	}{
		{"malformed", evidence.Malformed, func(*env, string) edit {
			return func(t *fakeguard.Token) { t.Signatures[0].Signature += "==" }
		}},
		{"claims fail the schema", evidence.Malformed, func(e *env, _ string) edit {
			return func(t *fakeguard.Token) { *t = e.fake.Signer.SignPayload([]byte(`{"iss":"x"}`)) }
		}},
		{"unknown profile", evidence.UnknownProfile, func(e *env, _ string) edit { return header(e, "tg_profile", "tg-hybrid-2") }},
		{"wrong signature set", evidence.SignatureSetInvalid, func(*env, string) edit {
			return func(t *fakeguard.Token) { t.Signatures[1] = t.Signatures[0] }
		}},
		{"unknown key", evidence.UnknownKey, func(e *env, _ string) edit { return header(e, "tg_ks", "ks-unknown") }},
		{"revoked key", evidence.KeyRevoked, func(e *env, _ string) edit {
			e.fake.Signer.Status = "revoked"
			e.svc.Verifier.Keys = &evidence.KeyCache{URL: e.url + "/.well-known/telcoguard/jwks.json", Client: telcoguard.NewHTTPClient()}
			return nil
		}},
		{"wrong signature", evidence.SignatureInvalid, func(*env, string) edit {
			return func(t *fakeguard.Token) { t.Signatures[0].Signature = strings.Repeat("A", 86) }
		}},
		{"issuer", evidence.IssuerMismatch, func(e *env, _ string) edit { e.svc.Issuer = "https://other.example"; return nil }},
		{"tenant", evidence.TenantMismatch, func(e *env, _ string) edit { e.svc.TenantID = "ten_" + strings.Repeat("0", 32); return nil }},
		{"audience", evidence.AudienceMismatch, func(e *env, _ string) edit { e.svc.Audience = "demo-shop"; return nil }},
		{"purpose", evidence.PurposeMismatch, func(e *env, id string) edit {
			sql(e, id, "UPDATE pending_actions SET purpose = 'login' WHERE txn_id = $1")
			return nil
		}},
		{"transaction", evidence.TransactionMismatch, func(e *env, id string) edit {
			sql(e, id, "UPDATE pending_actions SET amount_minor = 1 WHERE txn_id = $1")
			return nil
		}},
		{"nonce", evidence.NonceMismatch, func(e *env, id string) edit {
			sql(e, id, "UPDATE pending_actions SET nonce = 'AAAAAAAAAAAAAAAAAAAAAAAAAA' WHERE txn_id = $1")
			return nil
		}},
		{"environment", evidence.EnvNotAccepted, func(e *env, _ string) edit { e.svc.Verifier.Accepted = []string{"production"}; return nil }},
		{"issued in the future", evidence.IssuedInFuture, func(e *env, _ string) edit { at(e, -time.Minute); return nil }},
		{"expired", evidence.Expired, func(e *env, _ string) edit { at(e, 5*time.Minute); return nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			a, vrf, nonce, genuine := e.issueWithoutSettling()
			present := genuine
			if f := c.setup(e, a.TxnID); f != nil {
				var tok fakeguard.Token
				if err := json.Unmarshal(genuine, &tok); err != nil {
					t.Fatal(err)
				}
				f(&tok)
				present, _ = json.Marshal(tok)
			}
			now := e.pending(a.TxnID)
			e.wantNoPayment(e.refusedOffline(a.TxnID, vrf, now.Nonce, present, c.reason))
			e.pending(a.TxnID)
			e.stillGood(a, vrf, nonce, genuine)
		})
	}
}

// wantNotCompleted checks case 3. verifies is how often online verify had been
// called before.
func (e *env) wantNotCompleted(o *relying.Outcome, verifies int) {
	e.t.Helper()
	if o.State != relying.StateNotPaid || o.Offline.Status != relying.CheckNotCompleted || o.Offline.Reason != "" ||
		o.Online.Status != relying.CheckNotAsked || o.Online.Called {
		e.t.Fatalf("%+v offline=%+v online=%+v", o, o.Offline, o.Online)
	}
	if _, now := e.fake.Counts(); now != verifies {
		e.t.Fatal("online verify was called")
	}
	e.wantNoPayment(o)
}

func TestKeysUnreachable(t *testing.T) {
	t.Run("three tries one second apart, then new evidence", func(t *testing.T) {
		e := newEnv(t) // KeyRetryPause is left at its default
		e.fake.KeysDown = true
		a, vrf := e.begin()
		start := time.Now()
		o := e.finish(a.TxnID, vrf)
		took := time.Since(start)
		e.wantNotCompleted(o, 0)
		if e.fake.KeyFetches != 3 || took < 2*time.Second || took > 8*time.Second {
			t.Fatal("fetches", e.fake.KeyFetches, took)
		}
		first := e.pending(a.TxnID).Nonce
		e.fake.KeysDown = false
		if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
			t.Fatalf("%+v %+v", o, o.Offline)
		}
		now, _ := e.svc.Action(context.Background(), a.TxnID)
		if issues, _ := e.fake.Counts(); issues != 2 || now.Nonce == first {
			t.Fatal("not new evidence and a new nonce", issues)
		}
		e.wantPayments(1)
	})
	t.Run("back on the second try", func(t *testing.T) {
		e := newEnv(t)
		e.svc.KeyRetryPause = 10 * time.Millisecond
		e.fake.KeyFailures = 1
		a, vrf := e.begin()
		if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid || e.fake.KeyFetches != 2 {
			t.Fatalf("%+v %+v %d", o, o.Offline, e.fake.KeyFetches)
		}
	})
	for _, c := range []struct {
		name string
		age  time.Duration
		ks   string
	}{
		{"status older than 60 s", 61 * time.Second, "ks-test"},
		{"unknown key and the fresh fetch fails", 11 * time.Second, "ks-new"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.svc.KeyRetryPause = 10 * time.Millisecond
			a, vrf, nonce, token := e.issueWithoutSettling() // fills the key cache
			_, verifies := e.fake.Counts()
			e.svc.Verifier.Keys.Now = func() time.Time { return time.Now().Add(c.age) }
			e.fake.KeysDown, e.fake.KeyFetches = true, 0
			var tok fakeguard.Token
			if err := json.Unmarshal(token, &tok); err != nil {
				t.Fatal(err)
			}
			for i := range tok.Signatures {
				h, _ := base64.RawURLEncoding.DecodeString(tok.Signatures[i].Protected)
				tok.Signatures[i].Protected = base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(h), "ks-test", c.ks, 1)))
			}
			token, _ = json.Marshal(tok)
			e.wantNotCompleted(e.settle(a.TxnID, vrf, nonce, token), verifies)
			if e.fake.KeyFetches != 3 {
				t.Fatal("fetches", e.fake.KeyFetches)
			}
			e.pending(a.TxnID)
		})
	}
	t.Run("no retry once the evidence has expired", func(t *testing.T) {
		e := newEnv(t)
		a, vrf := e.begin()
		const nonce = "AAAAAAAAAAAAAAAAAAAAAAAAAA"
		old := fakeguard.Claims(vrf, a.TxnID, a.Digest, nonce, time.Now().Add(-time.Hour))
		token, _ := json.Marshal(e.fake.Signer.Sign(old))
		e.fake.KeysDown = true
		if _, err := e.pool.Exec(context.Background(), "UPDATE pending_actions SET nonce = $1 WHERE txn_id = $2", nonce, a.TxnID); err != nil {
			t.Fatal(err)
		}
		e.wantNotCompleted(e.settle(a.TxnID, vrf, nonce, token), 0)
		if e.fake.KeyFetches != 1 {
			t.Fatal("fetches", e.fake.KeyFetches)
		}
	})
}

func TestOneStoredVerification(t *testing.T) {
	e := newEnv(t)
	a, err := e.svc.Begin(context.Background(), 1, "GBP", "p")
	if err != nil {
		t.Fatal(err)
	}
	first := e.fake.NewVerification(a.TxnID, a.Digest, "verified")
	second := e.fake.NewVerification(a.TxnID, a.Digest, "verified")
	e.wantNoPayment(e.finish(a.TxnID, first)) // nothing stored yet
	e.stored(a.TxnID, first)
	e.stored(a.TxnID, first)
	if err := e.svc.SetVerification(context.Background(), a.TxnID, second); err == nil {
		t.Fatal("a second verification was stored")
	}
	e.wantNoPayment(e.finish(a.TxnID, second))
	if issues, verifies := e.fake.Counts(); issues != 0 || verifies != 0 {
		t.Fatal(issues, verifies)
	}
	if o := e.finish(a.TxnID, first); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
}

func TestEvidenceNotAvailableDropsThePayment(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	e.fake.IssueStatus = func(int) (int, string) { return 409, "evidence_not_available" }
	o := e.finish(a.TxnID, vrf)
	if o.State != relying.StateDropped {
		t.Fatalf("%+v", o)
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
		o := e.finish(a.TxnID, e.stored(a.TxnID, e.fake.NewVerification(a.TxnID, a.Digest, status)))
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

func TestFinishMissingPaymentHTTP(t *testing.T) {
	e := newEnv(t)
	server := httptest.NewServer(e.svc.Handler())
	defer server.Close()

	resp, err := http.Post(server.URL+"/payments/txn_missing/finish", "application/json",
		strings.NewReader(`{"verification_id":"vrf_`+strings.Repeat("0", 32)+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("finish on a missing payment: status %d body %+v, want 404", resp.StatusCode, out)
	}
	if out["error"] != "no such payment" {
		t.Fatalf("finish on a missing payment: %+v", out)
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
	stored := "/payments/" + txn["id"].(string) + "/verification"
	if status, out := post(stored, "application/json", `{"verification_id":"`+vrf+`"}`); status != 200 {
		t.Fatal(status, out)
	}
	if status, _ := post(stored, "application/json", `{"verification_id":"vrf_`+strings.Repeat("0", 32)+`"}`); status != 409 {
		t.Fatal("second verification accepted", status)
	}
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

// copyOfService is a second copy of the service: the same database through
// connections of its own, sharing no memory with the first.
func (e *env) copyOfService() *relying.Service {
	s := e.service()
	s.Pool, s.Locks = newPool(e.t), newPool(e.t)
	return s
}

func TestTwoCopiesFinishingTogetherPayOnce(t *testing.T) {
	e := newEnv(t)
	copies := []*relying.Service{e.svc, e.copyOfService()}
	for round := 1; round <= 10; round++ {
		a, vrf := e.begin()
		issuedBefore, _ := e.fake.Counts()
		out := concurrently(8, func(i int) *relying.Outcome {
			o, err := copies[i%2].Finish(context.Background(), a.TxnID, vrf)
			if err != nil {
				t.Error(err)
			}
			return o
		})
		if n := countPaid(t, out); n != 1 {
			for _, o := range out {
				t.Logf("%s: %s", o.State, o.Message)
			}
			t.Fatalf("round %d: %d requests reported a new payment", round, n)
		}
		for _, o := range out {
			if o.State != relying.StatePaid && o.State != relying.StateAlreadyPaid {
				t.Fatalf("round %d: %s: %s", round, o.State, o.Message)
			}
		}
		now, err := e.svc.Action(context.Background(), a.TxnID)
		if err != nil || now.DoneAt == nil || now.DroppedAt != nil {
			t.Fatal("round", round, "the valid payment was not made or was dropped", err, now)
		}
		if issued, _ := e.fake.Counts(); issued-issuedBefore != 1 {
			t.Fatalf("round %d: %d evidence requests", round, issued-issuedBefore)
		}
		e.wantPayments(round)
	}
}

// holdFirstIssue makes the first evidence request hang, so that its attempt
// stops halfway with the lock held.
func (e *env) holdFirstIssue() (arrived <-chan struct{}) {
	reached, release := make(chan struct{}), make(chan struct{})
	e.t.Cleanup(func() { close(release) })
	e.fake.IssueStatus = func(attempt int) (int, string) {
		if attempt == 1 {
			close(reached)
			<-release
			return 503, "service_unavailable"
		}
		return 0, ""
	}
	return reached
}

const helperEnv = "RELYING_TEST_HELPER"

// TestHelperCopy is not a test: it is the copy that TestKilledCopyReleasesTheLock
// runs as a process of its own and kills.
func TestHelperCopy(t *testing.T) {
	args := strings.Split(os.Getenv(helperEnv), "|")
	if len(args) != 3 {
		t.Skip("only run as a child of TestKilledCopyReleasesTheLock")
	}
	e := &env{t: t, url: args[0], pool: newPool(t), locks: newPool(t)}
	e.service().Finish(context.Background(), args[1], args[2])
	t.Fatal("the parent should have killed this process")
}

func TestKilledCopyReleasesTheLock(t *testing.T) {
	e := newEnv(t)
	arrived := e.holdFirstIssue()
	a, vrf := e.begin()

	child := exec.Command(os.Args[0], "-test.run=^TestHelperCopy$")
	child.Env = append(os.Environ(), helperEnv+"="+e.url+"|"+a.TxnID+"|"+vrf,
		"RELYING_TEST_DATABASE_URL="+databaseURL)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Process.Kill()
	select {
	case <-arrived:
	case <-time.After(20 * time.Second):
		t.Fatal("the other copy never asked for evidence")
	}

	// While it lives, nobody else gets the payment.
	e.svc.LockWait = 300 * time.Millisecond
	o := e.finish(a.TxnID, vrf)
	if o.State != relying.StateNotPaid || !strings.Contains(o.Message, "still running") {
		t.Fatalf("%+v", o)
	}
	e.wantNoPayment(o)
	if issues, _ := e.fake.Counts(); issues != 1 {
		t.Fatal("the waiting copy asked for evidence", issues)
	}

	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.Wait()
	e.svc.LockWait = 10 * time.Second
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("after the kill: %+v", o)
	}
	e.wantPayments(1)
}

// A copy that is alive but stuck loses the lock when its lease runs out, and
// cannot pay a second time when it wakes.
func TestStuckCopyLosesTheLock(t *testing.T) {
	e := newEnv(t)
	stuck := e.copyOfService()
	stuck.LockLease = time.Second
	reached, release := make(chan struct{}), make(chan struct{})
	e.fake.IssueStatus = func(attempt int) (int, string) {
		if attempt == 1 {
			close(reached)
			<-release
		}
		return 0, ""
	}
	a, vrf := e.begin()
	late := make(chan *relying.Outcome)
	go func() {
		o, err := stuck.Finish(context.Background(), a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		late <- o
	}()
	<-reached
	o := e.finish(a.TxnID, vrf)
	if o.State != relying.StatePaid {
		t.Errorf("the other copy: %+v", o)
	}
	close(release)
	if o := <-late; o == nil || o.State == relying.StatePaid {
		t.Errorf("the stuck copy: %+v", o)
	}
	e.wantPayments(1)
}

// refusedForEnvironment finishes a payment with evidence whose environments are
// set by edit, expects the offline check to refuse it with online verify never
// called, and then shows that the same token was not used up: it verifies once
// with a list that includes its environments.
func refusedForEnvironment(t *testing.T, list []string, edit func(map[string]any)) {
	e := newEnv(t)
	e.svc.Verifier.Accepted = list
	e.fake.EditClaims = edit
	a, vrf := e.begin()
	o := e.finish(a.TxnID, vrf)
	e.wantNotAsked(o)
	if o.Offline.Reason != evidence.EnvNotAccepted {
		t.Fatalf("%+v", o.Offline)
	}
	if _, verifies := e.fake.Counts(); verifies != 0 {
		t.Fatal("online verify was called", verifies)
	}
	e.wantNoPayment(o)
	now := e.pending(a.TxnID)

	verify := func(accepted ...string) *telcoguard.Verdict {
		v, err := e.svc.Client.Verify(context.Background(), telcoguard.VerifyRequest{
			Evidence: e.fake.LastToken, Audience: fakeguard.Audience, Purpose: "transaction", Nonce: now.Nonce,
			Transaction: telcoguard.Transaction{ID: a.TxnID, Digest: a.Digest}, AcceptedEnvironments: accepted,
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// Online verify with the same list refuses it too.
	if v := verify(list...); v.Passed() || !slices.Equal(v.Reasons, []string{"environment_not_accepted"}) {
		t.Fatalf("same list online: %+v", v)
	}
	if v := verify("mock", "production"); !v.Passed() {
		t.Fatalf("the token was used up: %+v", v)
	}
	if v := verify("mock", "production"); v.Passed() {
		t.Fatal("verified twice")
	}
}

func environmentOf(c map[string]any, path ...string) map[string]any {
	for _, k := range path {
		c = c[k].(map[string]any)
	}
	return c
}

func TestMockModeRefusesProductionEvidence(t *testing.T) {
	set := func(c map[string]any, value string, path ...string) {
		environmentOf(c, path...)["environment"] = value
	}
	for name, edit := range map[string]func(map[string]any){
		"env production": func(c map[string]any) {
			c["env"] = "production"
			set(c, "production", "possession_check")
			set(c, "production", "signals", "sim_swap")
		},
		"env production, mock checks":           func(c map[string]any) { c["env"] = "production" },
		"env mock, possession_check production": func(c map[string]any) { set(c, "production", "possession_check") },
		"env mock, sim_swap production":         func(c map[string]any) { set(c, "production", "signals", "sim_swap") },
		"env mock, second signal production":    func(c map[string]any) { set(c, "production", "signals", "network_number_mismatch") },
	} {
		t.Run(name, func(t *testing.T) { refusedForEnvironment(t, []string{"mock"}, edit) })
	}
}

func TestProductionModeRefusesMockEvidence(t *testing.T) {
	refusedForEnvironment(t, []string{"production"}, nil)
}

// The default claims have a signal without an environment, which is no failure.
func TestSignalWithoutEnvironmentIsAccepted(t *testing.T) {
	e := newEnv(t)
	e.fake.EditClaims = func(c map[string]any) {
		if _, has := environmentOf(c, "signals", "network_number_mismatch")["environment"]; has {
			t.Error("this signal should have no environment")
		}
	}
	a, vrf := e.begin()
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v %+v", o, o.Offline)
	}
	e.wantPayments(1)
}
