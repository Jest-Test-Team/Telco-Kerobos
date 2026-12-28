package relying_test

// An attempt whose database sessions are ended loses its lock, so another call
// can pay while it is still working. It must then answer with what the payment
// really is, and with "unknown" if that cannot be read.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"demo-relying/internal/relying"
)

const interruptedName = "relying_interrupted_copy"

// interruptedCopy is a second copy of the service whose requests to TelcoGuard
// ending in suffix are answered by answers, in order; a nil answer, or none
// left, passes the request on. The first such request waits for release.
func (e *env) interruptedCopy(suffix string, answers ...http.HandlerFunc) (s *relying.Service, reached <-chan struct{}, release func()) {
	e.t.Helper()
	arrived, gate := make(chan struct{}), make(chan struct{})
	var seen atomic.Int32
	next := e.fake.Handler()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, suffix) {
			n := int(seen.Add(1))
			if n == 1 {
				close(arrived)
				<-gate
			}
			if n <= len(answers) && answers[n-1] != nil {
				answers[n-1](w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	e.t.Cleanup(proxy.Close)
	release = sync.OnceFunc(func() { close(gate) })
	e.t.Cleanup(release) // before proxy.Close, which waits for the request

	pool := func() *pgxpool.Pool {
		config, err := pgxpool.ParseConfig(databaseURL)
		if err != nil {
			e.t.Fatal(err)
		}
		config.ConnConfig.RuntimeParams["application_name"] = interruptedName
		p, err := pgxpool.NewWithConfig(context.Background(), config)
		if err != nil {
			e.t.Fatal(err)
		}
		e.t.Cleanup(p.Close)
		return p
	}
	s = e.service()
	s.Pool, s.Locks = pool(), pool()
	s.Client.BaseURL = proxy.URL
	return s, arrived, release
}

func (e *env) sql(query string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), query); err != nil {
		e.t.Fatal(err)
	}
}

// endSessions does what a restart or failover does to the copy's transactions.
func (e *env) endSessions() {
	e.t.Helper()
	e.sql(`SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity
		WHERE application_name = '` + interruptedName + `' AND state = 'idle in transaction'`)
}

func answer(status int, body any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if status >= 400 {
			w.Header().Set("Content-Type", "application/problem+json")
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	}
}

func refusal(status int, code string) http.HandlerFunc {
	return answer(status, map[string]any{"status": status, "code": code})
}

type interruption struct {
	name    string
	suffix  string
	answers func(vrf string) []http.HandlerFunc
}

func interruptions() []interruption {
	only := func(h ...http.HandlerFunc) func(string) []http.HandlerFunc {
		return func(string) []http.HandlerFunc { return h }
	}
	list := []interruption{
		{"503 then evidence_not_available", "/evidence", only(refusal(503, "service_unavailable"), refusal(409, "evidence_not_available"))},
		{"evidence_not_available", "/evidence", only(refusal(409, "evidence_not_available"))},
		{"evidence_blocked", "/verify", only(answer(200, map[string]any{"valid": false, "reasons": []string{"evidence_blocked"}}))},
		{"online verify gives no answer", "/verify", only(refusal(500, "internal_error"))},
		{"before the nonce is stored", "/result", only()},
	}
	for _, status := range []string{"denied", "failed", "expired", "unavailable"} {
		list = append(list, interruption{"verification " + status, "/result", func(vrf string) []http.HandlerFunc {
			return []http.HandlerFunc{answer(200, map[string]any{
				"verification_id": vrf, "status": status, "purpose": "transaction", "audience": "routekit",
			})}
		}})
	}
	return list
}

// run stops the copy at the named point, ends its sessions, lets meanwhile act,
// and returns what the copy then answers.
func (e *env) run(c interruption, txnID, vrf string, meanwhile func()) *relying.Outcome {
	e.t.Helper()
	s, reached, release := e.interruptedCopy(c.suffix, c.answers(vrf)...)
	done := make(chan *relying.Outcome, 1)
	go func() {
		o, err := s.Finish(context.Background(), txnID, vrf)
		if err != nil {
			e.t.Error(err)
		}
		done <- o
	}()
	select {
	case <-reached:
	case <-time.After(20 * time.Second):
		e.t.Fatal("the copy never got to the point")
	}
	e.endSessions()
	meanwhile()
	release()
	o := <-done
	if o == nil {
		e.t.Fatal("no outcome")
	}
	return o
}

func wantAlreadyPaid(t *testing.T, e *env, txnID string, o *relying.Outcome) {
	t.Helper()
	if o.State != relying.StateAlreadyPaid || !o.Paid || strings.Contains(o.Message, "Nothing was paid") {
		t.Fatalf("%s paid=%v: %s", o.State, o.Paid, o.Message)
	}
	// The checks shown are those of the call that paid.
	if !o.Online.Passed || !o.Offline.Passed {
		t.Fatalf("%+v %+v", o.Offline, o.Online)
	}
	a, err := e.svc.Action(context.Background(), txnID)
	if err != nil || a.DoneAt == nil || a.DroppedAt != nil || a.LastOutcome == nil || a.LastOutcome.State != relying.StatePaid {
		t.Fatal("stored payment changed", err, a)
	}
	e.wantPayments(1)
}

func TestInterruptedCopyReportsThePaymentAsPaid(t *testing.T) {
	for _, c := range interruptions() {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			a, vrf := e.begin()
			o := e.run(c, a.TxnID, vrf, func() {
				if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
					t.Errorf("the other call: %s: %s", o.State, o.Message)
				}
			})
			wantAlreadyPaid(t, e, a.TxnID, o)
		})
	}
}

// The expiry drop has no request to TelcoGuard before it, so the other attempt
// is a transaction that holds the row while the drop waits for it.
func TestExpiryDropThatChangesNoRowReportsThePaymentAsPaid(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, vrf := e.begin()
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
	// Hide the payment from the first read and show it to the drop.
	e.sql("UPDATE pending_actions SET done_at = NULL, expires_at = now() - interval '1 second'")
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "UPDATE pending_actions SET done_at = now()"); err != nil {
		t.Fatal(err)
	}
	done := make(chan *relying.Outcome, 1)
	go func() {
		o, err := e.svc.Finish(ctx, a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		done <- o
	}()
	waiting := 0
	for until := time.Now().Add(10 * time.Second); waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE 'UPDATE pending_actions SET dropped_at%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(until) {
			t.Fatal("the drop never waited for the row")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	o := <-done
	if o == nil {
		t.Fatal("no outcome")
	}
	wantAlreadyPaid(t, e, a.TxnID, o)
}

func TestUnreadablePaymentIsReportedAsUnknown(t *testing.T) {
	for _, c := range interruptions() {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			a, vrf := e.begin()
			restore := func() { e.pool.Exec(context.Background(), "ALTER TABLE IF EXISTS hidden RENAME TO pending_actions") }
			t.Cleanup(restore)
			o := e.run(c, a.TxnID, vrf, func() { e.sql("ALTER TABLE pending_actions RENAME TO hidden") })
			restore()
			b, err := json.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			if o.State != relying.StateUnknown || strings.Contains(string(b), "Nothing was paid") ||
				strings.Contains(string(b), "pretend_payment_done") || !strings.Contains(o.Message, "unknown") {
				t.Fatalf("%s", b)
			}
			e.wantPayments(0)
		})
	}
}

// holdAdvisoryLock takes the same per-payment lock that finish uses, and keeps
// it until the returned function is called. This is the hang that leaves the
// lock held after a payment is already closed.
func (e *env) holdAdvisoryLock(txnID string) (release func()) {
	e.t.Helper()
	ctx := context.Background()
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, txnID).Scan(&got); err != nil || !got {
		_ = tx.Rollback(ctx)
		e.t.Fatal("could not take the payment lock", err, got)
	}
	return sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) })
}

func (e *env) finishPastLockWait(txnID, vrf string) *relying.Outcome {
	e.t.Helper()
	e.svc.LockWait = 300 * time.Millisecond
	started := time.Now()
	o := e.finish(txnID, vrf)
	if time.Since(started) < e.svc.LockWait {
		e.t.Fatal("finish answered before the lock wait ended")
	}
	return o
}

// qaqc: hold the advisory lock on an already paid payment, then call finish
// and wait past the lock wait. The old code answered not_paid.
func TestBusyAnswerOnAPaidPayment(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	o := e.finishPastLockWait(a.TxnID, vrf)
	wantAlreadyPaid(t, e, a.TxnID, o)
	release()
	if again := e.finish(a.TxnID, vrf); again.State != relying.StateAlreadyPaid {
		t.Fatalf("after the lock is free: %+v", again)
	}
}

func TestBusyAnswerOnADroppedPayment(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	e.sql(`UPDATE pending_actions SET dropped_at = now(), drop_reason = 'held for the busy answer' WHERE txn_id = '` + a.TxnID + `'`)
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	o := e.finishPastLockWait(a.TxnID, vrf)
	if o.State != relying.StateDropped || o.Paid || !strings.Contains(o.Message, "held for the busy answer") {
		t.Fatalf("%+v", o)
	}
	e.wantPayments(0)
}

func TestBusyAnswerOnAPendingPaymentDoesNotClaimThePaymentWasNotMade(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	o := e.finishPastLockWait(a.TxnID, vrf)
	if o.State != relying.StateNotPaid || o.Paid || !strings.Contains(o.Message, "this request") ||
		!strings.Contains(o.Message, "still running") {
		t.Fatalf("%+v", o)
	}
	if strings.HasPrefix(o.Message, "Nothing was paid:") {
		t.Fatalf("claimed the payment itself was not made: %s", o.Message)
	}
	e.wantNoPayment(o)
}

func TestBusyAnswerWhenThePaymentCannotBeRead(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	restore := func() { e.pool.Exec(context.Background(), "ALTER TABLE IF EXISTS hidden RENAME TO pending_actions") }
	t.Cleanup(restore)
	e.sql("ALTER TABLE pending_actions RENAME TO hidden")
	o := e.finishPastLockWait(a.TxnID, vrf)
	restore()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if o.State != relying.StateUnknown || strings.Contains(string(b), "Nothing was paid") ||
		strings.Contains(string(b), "pretend_payment_done") || !strings.Contains(o.Message, "unknown") {
		t.Fatalf("%s", b)
	}
}

// silentProxy forwards a Unix-socket PostgreSQL connection until silence is
// called. After that, reads and writes wait and the sockets stay open.
// watch, if set, drops replies after that query is forwarded, so the write may
// already have happened. loseCommit forwards COMMIT and then drops its answer.
type silentProxy struct {
	dir        string
	backend    string
	ln         net.Listener
	mu         sync.Mutex
	silent     bool
	wake       chan struct{}
	conns      []net.Conn
	watch      string
	loseCommit bool
}

type proxyConn struct {
	mu          sync.Mutex
	fromClient  []byte
	dropReplies bool
}

func dbSocketDir(t *testing.T) string {
	t.Helper()
	for _, field := range strings.Fields(databaseURL) {
		if strings.HasPrefix(field, "host=") {
			dir := strings.TrimPrefix(field, "host=")
			if strings.HasPrefix(dir, "/") {
				return dir
			}
		}
	}
	t.Skip("silent-connection test needs the private Unix-socket PostgreSQL")
	return ""
}

func startSilentProxy(t *testing.T) *silentProxy {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "relying-silent-")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, ".s.PGSQL.5432"))
	if err != nil {
		os.RemoveAll(dir)
		t.Fatal(err)
	}
	p := &silentProxy{
		dir: dir, backend: filepath.Join(dbSocketDir(t), ".s.PGSQL.5432"),
		ln: ln, wake: make(chan struct{}),
	}
	go p.serve()
	return p
}

func (p *silentProxy) url() string {
	return "host=" + p.dir + " user=relying dbname=postgres"
}

func (p *silentProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		backend, err := net.Dial("unix", p.backend)
		if err != nil {
			client.Close()
			continue
		}
		p.mu.Lock()
		p.conns = append(p.conns, client, backend)
		p.mu.Unlock()
		st := &proxyConn{}
		go p.copy(backend, client, st, true)
		go p.copy(client, backend, st, false)
	}
}

func (p *silentProxy) copy(dst, src net.Conn, st *proxyConn, fromClient bool) {
	buf := make([]byte, 32*1024)
	for {
		p.waitIfSilent()
		n, err := src.Read(buf)
		if n > 0 {
			if fromClient {
				p.noteClient(st, buf[:n])
			} else if p.dropping(st) {
				if err != nil {
					return
				}
				continue
			}
			p.waitIfSilent()
			if !fromClient && p.dropping(st) {
				if err != nil {
					return
				}
				continue
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
			if fromClient {
				p.afterClientWrite(st)
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *silentProxy) noteClient(st *proxyConn, chunk []byte) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.fromClient = append(st.fromClient, chunk...)
	if len(st.fromClient) > 16*1024 {
		st.fromClient = st.fromClient[len(st.fromClient)-8*1024:]
	}
	p.mu.Lock()
	watch, lose := p.watch, p.loseCommit
	p.mu.Unlock()
	low := bytes.ToLower(st.fromClient)
	if watch != "" && bytes.Contains(low, bytes.ToLower([]byte(watch))) {
		st.dropReplies = true
	}
	if lose && bytes.Contains(low, []byte("commit")) {
		st.dropReplies = true
	}
}

func (p *silentProxy) afterClientWrite(st *proxyConn) {
	st.mu.Lock()
	drop := st.dropReplies
	st.mu.Unlock()
	if drop {
		// Keep the sockets open; later replies never reach the client.
		return
	}
}

func (p *silentProxy) dropping(st *proxyConn) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.dropReplies
}

func (p *silentProxy) watchFor(sql string) {
	p.mu.Lock()
	p.watch = sql
	p.mu.Unlock()
}

func (p *silentProxy) loseCommitReply() {
	p.mu.Lock()
	p.loseCommit = true
	p.mu.Unlock()
}

func (p *silentProxy) waitIfSilent() {
	for {
		p.mu.Lock()
		if !p.silent {
			p.mu.Unlock()
			return
		}
		wake := p.wake
		p.mu.Unlock()
		<-wake
	}
}

func (p *silentProxy) silence() {
	p.mu.Lock()
	p.silent = true
	p.mu.Unlock()
}

func (p *silentProxy) close() {
	p.ln.Close()
	p.mu.Lock()
	p.silent = false
	close(p.wake)
	for _, c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
	os.RemoveAll(p.dir)
}

func poolThrough(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	return pool
}

func finishWithin(t *testing.T, s *relying.Service, txnID, vrf string, limit time.Duration) *relying.Outcome {
	t.Helper()
	done := make(chan *relying.Outcome, 1)
	go func() {
		o, err := s.Finish(context.Background(), txnID, vrf)
		if err != nil {
			t.Error(err)
		}
		done <- o
	}()
	select {
	case o := <-done:
		if o == nil {
			t.Fatal("no outcome")
		}
		return o
	case <-time.After(limit):
		t.Fatal("finish gave no answer")
		return nil
	}
}

func wantUnknown(t *testing.T, o *relying.Outcome) {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if o.State != relying.StateUnknown || strings.Contains(string(b), "Nothing was paid") ||
		strings.Contains(string(b), "pretend_payment_done") || !strings.Contains(o.Message, "unknown") {
		t.Fatalf("%s", b)
	}
}

// After the busy wait, current() reads the payment. If that connection goes
// silent without closing, finish must still answer, and must not say that
// nothing was paid.
func TestBusyAnswerWhenThePaymentReadGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
	proxy := startSilentProxy(t)
	e.svc.Pool = poolThrough(t, proxy.url())
	t.Cleanup(proxy.close) // after the pool, so Close is not left waiting on a silent read
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	proxy.silence()
	e.svc.LockWait = 300 * time.Millisecond
	started := time.Now()
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	if time.Since(started) < e.svc.LockWait {
		t.Fatal("finish answered before the lock wait ended")
	}
	wantUnknown(t, o)
}

func TestLockWaitWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := startSilentProxy(t)
	e.svc.Locks = poolThrough(t, proxy.url())
	t.Cleanup(proxy.close)
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	e.svc.LockWait = 800 * time.Millisecond
	done := make(chan *relying.Outcome, 1)
	go func() {
		o, err := e.svc.Finish(context.Background(), a.TxnID, vrf)
		if err != nil {
			t.Error(err)
		}
		done <- o
	}()
	time.Sleep(150 * time.Millisecond) // let lock attempts start while the connection still answers
	proxy.silence()
	started := time.Now()
	select {
	case o := <-done:
		if o == nil {
			t.Fatal("no outcome")
		}
		elapsed := time.Since(started) + 150*time.Millisecond
		t.Logf("lock wait after the lock connection went silent answered in %s: %s %s", elapsed, o.State, o.Message)
		if elapsed > 6*time.Second {
			t.Fatalf("lock wait was not bounded: %s", elapsed)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("lock wait gave no answer after the database went silent")
	}
}

func (e *env) throughSilentPool(t *testing.T) *silentProxy {
	t.Helper()
	proxy := startSilentProxy(t)
	e.svc.Pool = poolThrough(t, proxy.url())
	t.Cleanup(proxy.close)
	return proxy
}

func (e *env) throughSilentLocks(t *testing.T) *silentProxy {
	t.Helper()
	proxy := startSilentProxy(t)
	e.svc.Locks = poolThrough(t, proxy.url())
	t.Cleanup(proxy.close)
	return proxy
}

func (e *env) restorePool() {
	e.svc.Pool = e.pool
}

func laterFinishPaysAtMostOnce(t *testing.T, e *env, txnID, vrf string) {
	t.Helper()
	e.restorePool()
	o := e.finish(txnID, vrf)
	switch o.State {
	case relying.StatePaid, relying.StateAlreadyPaid, relying.StateDropped, relying.StateNotPaid, relying.StateUnknown, relying.StateWaiting:
	default:
		t.Fatalf("later finish: %+v", o)
	}
	done, jti := e.paid()
	if done > 1 || jti > 1 {
		t.Fatalf("later finish paid more than once: done=%d jti=%d first later=%s", done, jti, o.State)
	}
	if o.State == relying.StatePaid || o.State == relying.StateAlreadyPaid {
		if done != 1 || jti != 1 {
			t.Fatalf("paid answer without one stored payment: done=%d jti=%d", done, jti)
		}
	}
}

// The lock rollback already has a 5 s limit. If that connection goes silent
// without closing, finish must still answer.
func TestLockRollbackWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentLocks(t)
	proxy.watchFor("rollback")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	if o.State != relying.StatePaid || !o.Paid {
		t.Fatalf("%+v", o)
	}
	e.wantPayments(1)
}

func TestPaymentReadAfterTheLockWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentPool(t)
	proxy.silence()
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
}

func TestRecordWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, err := e.svc.Begin(context.Background(), 12500, "GBP", "merchant_ref_42")
	if err != nil {
		t.Fatal(err)
	}
	vrf := e.stored(a.TxnID, e.fake.NewVerification(a.TxnID, a.Digest, "pending"))
	proxy := e.throughSilentPool(t)
	proxy.watchFor("SET last_outcome")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
}

func TestDropWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	e.sql(`UPDATE pending_actions SET expires_at = now() - interval '1 second' WHERE txn_id = '` + a.TxnID + `'`)
	proxy := e.throughSilentPool(t)
	proxy.watchFor("SET dropped_at")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
	done, _ := e.paid()
	if done != 0 {
		t.Fatal("an expired payment was paid")
	}
}

func TestNonceUpdateWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentPool(t)
	proxy.watchFor("SET nonce")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
}

func TestSettleWhenTheDatabaseGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentPool(t)
	proxy.watchFor("FOR UPDATE")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
}

// COMMIT is forwarded and succeeds, but the answer never comes back. finish
// must not say paid and must not say that nothing was paid. A later finish
// still pays at most once.
func TestCommitSucceededButTheAnswerWasLost(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentPool(t)
	proxy.loseCommitReply()
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	wantUnknown(t, o)
	done, jti := e.paid()
	if done > 1 || jti > 1 {
		t.Fatalf("commit answer lost: done=%d jti=%d", done, jti)
	}
	laterFinishPaysAtMostOnce(t, e, a.TxnID, vrf)
	e.wantPayments(1)
}

// After a successful commit, only last_outcome may run out of time. The payment
// is known, so the answer is paid, and the payment is stored once.
func TestPaidWhenOnlyTheOutcomeWriteGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	proxy := e.throughSilentPool(t)
	proxy.watchFor("SET last_outcome")
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	if o.State != relying.StatePaid || !o.Paid {
		t.Fatalf("%+v", o)
	}
	e.wantPayments(1)
	later := func() *relying.Outcome {
		e.restorePool()
		return e.finish(a.TxnID, vrf)
	}()
	if later.State != relying.StateAlreadyPaid {
		t.Fatalf("later finish: %+v", later)
	}
	e.wantPayments(1)
}

// Another attempt holds the lock. The failed try then rolls back on a
// connection that goes silent without closing. finish must still answer.
func TestFailedLockTryWhenRollbackGoesSilent(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	release := e.holdAdvisoryLock(a.TxnID)
	defer release()
	proxy := e.throughSilentLocks(t)
	proxy.watchFor("rollback")
	e.svc.LockWait = 300 * time.Millisecond
	started := time.Now()
	o := finishWithin(t, e.svc, a.TxnID, vrf, 8*time.Second)
	if time.Since(started) > 8*time.Second {
		t.Fatal("finish answered too late")
	}
	if o.State != relying.StateNotPaid || o.Paid || !strings.Contains(o.Message, "this request") ||
		!strings.Contains(o.Message, "still running") {
		t.Fatalf("%+v", o)
	}
	e.wantNoPayment(o)
}

func TestClosedPaymentIsNotDescribedAsSomethingElse(t *testing.T) {
	e := newEnv(t)
	a, vrf := e.begin()
	if o := e.finish(a.TxnID, vrf); o.State != relying.StatePaid {
		t.Fatalf("%+v", o)
	}
	if err := e.svc.SetVerification(context.Background(), a.TxnID, vrf); err == nil || !strings.Contains(err.Error(), "already made") {
		t.Fatal(err)
	}
	// As if the paying call's outcome could not be stored.
	e.sql(`UPDATE pending_actions SET last_outcome = '{"state":"not_paid","message":"Nothing was paid: stale."}'`)
	server := httptest.NewServer(e.svc.Handler())
	defer server.Close()
	resp, err := http.Get(server.URL + "/payments/" + a.TxnID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(page), "Pretend payment made.") || strings.Contains(string(page), "Nothing was paid") {
		t.Fatalf("%s", page)
	}
}
