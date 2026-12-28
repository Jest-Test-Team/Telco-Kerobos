// Package processes_test runs the real service as separate processes on one database: killed at each step of each
// idempotent operation, and two at once under concurrent load.
package processes_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/config"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/seed"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testidp"
)

var binary = struct {
	sync.Once
	dir, path string
	err       error
}{}

func TestMain(m *testing.M) { testenv.Main(cleaning{m}) }

// cleaning removes the built binary after the tests.
type cleaning struct{ m *testing.M }

func (c cleaning) Run() int {
	defer func() {
		if binary.dir != "" {
			os.RemoveAll(binary.dir)
		}
	}()
	return c.m.Run()
}

// How the service is built and seeded here; the load run changes both.
var (
	buildTags   = "demo crashtest"
	tenantNames = []string{"demo-a", "demo-b"}
)

// build makes the service with the demo inbox and the crash points, which no other build has.
func build(t *testing.T) string {
	binary.Do(func() {
		if binary.dir, binary.err = os.MkdirTemp("", "tg-processes-"); binary.err != nil {
			return
		}
		binary.path = filepath.Join(binary.dir, "telcoguard")
		args := []string{"build", "-tags", buildTags, "-o", binary.path}
		if raceEnabled {
			args = append(args, "-race")
		}
		if out, err := exec.Command("go", append(args, "../../cmd/telcoguard")...).CombinedOutput(); err != nil {
			binary.err = fmt.Errorf("%w: %s", err, out)
		}
	})
	if binary.err != nil {
		t.Fatal(binary.err)
	}
	return binary.path
}

// cluster is one database that any number of service processes share.
type cluster struct {
	t       *testing.T
	db      string // its URL
	admin   *pgxpool.Pool
	config  string
	tenants []seed.Tenant
	outside func() *pgxpool.Pool // the server's own database, to take this one away
	signIn  *config.Config       // its operator_sign_in names the test provider
	idp     *testidp.Provider
	logs    sync.Map // what each process started by running wrote
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	build(t)
	cfg := testenv.Database(t) // tg.clock() is the wall clock while tgtest.clock is empty
	u := cfg.ConnConfig
	c := &cluster{t: t, db: fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", u.User, u.Password, u.Host, u.Port, u.Database)}
	var err error
	if c.admin, err = pgxpool.NewWithConfig(context.Background(), cfg.Copy()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.admin.Close)
	server := cfg.Copy()
	server.ConnConfig.Database = "postgres"
	outside, err := pgxpool.NewWithConfig(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(outside.Close)
	c.outside = func() *pgxpool.Pool { return outside }
	dir := t.TempDir()
	ring, err := keys.LoadOrCreate(filepath.Join(dir, "keys"))
	if err != nil {
		t.Fatal(err)
	}
	if c.tenants, err = seed.Run(context.Background(), cfg, ring, tenantNames...); err != nil {
		t.Fatal(err)
	}
	demo, err := os.ReadFile("../../config/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(demo), "listen: 127.0.0.1:8080", "listen: 127.0.0.1:0", 1)
	s = strings.Replace(s, "keys_dir: .local/keys", "keys_dir: "+filepath.Join(dir, "keys"), 1)
	if c.signIn, err = config.Load("../../config/demo.yaml", func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	issuer := c.signIn.OperatorSignIn.Issuer
	c.idp = testenv.Provider(t, c.signIn, time.Now)
	s = strings.Replace(s, issuer, c.signIn.OperatorSignIn.Issuer, 1)
	if err := seed.SeedOperators(context.Background(), cfg, c.signIn.OperatorSignIn.Issuer, c.tenants); err != nil {
		t.Fatal(err)
	}
	c.config = filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(c.config, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

type process struct {
	*testenv.Env
	cmd  *exec.Cmd
	done chan struct{}
	log  *testenv.Buffer
}

// start runs one service process. crashAt names the step at which it will be killed, or is empty.
func (c *cluster) start(crashAt string) *process {
	c.t.Helper()
	return c.startWith("TELCOGUARD_CRASH_AT=" + crashAt)
}

// startWith runs one service process with more in its environment.
func (c *cluster) startWith(env ...string) *process {
	c.t.Helper()
	cmd := exec.Command(binary.path, "serve", "--config", c.config)
	cmd.Env = append(append(os.Environ(), "TELCOGUARD_DATABASE_URL="+c.db), env...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	p := &process{Env: &testenv.Env{T: c.t, Tenants: c.tenants, Admin: c.admin, Cfg: c.signIn, IdP: c.idp}, cmd: cmd, done: make(chan struct{})}
	address := make(chan string, 1)
	log := &testenv.Buffer{}
	p.log = log
	go func() {
		defer close(p.done)
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			var line struct{ Msg, Address string }
			log.Write(append(lines.Bytes(), '\n'))
			if json.Unmarshal(lines.Bytes(), &line) == nil && line.Msg == "listening" {
				address <- line.Address
			}
		}
		_ = cmd.Wait()
	}()
	c.t.Cleanup(p.stop) // only ever a process this test started
	select {
	case a := <-address:
		p.URL = "http://" + a
	case <-time.After(60 * time.Second):
		c.t.Fatal("the service did not start: " + log.String())
	case <-p.done:
		c.t.Fatal("the service exited: " + log.String())
	}
	return p
}

func (p *process) stop() {
	_ = p.cmd.Process.Kill()
	<-p.done
}

// lost sends a request to a process that is expected to die before it answers.
func (p *process) lost(q testenv.Request) {
	p.T.Helper()
	body, _ := json.Marshal(q.Body)
	req, err := http.NewRequest(q.Method, p.URL+q.Path, bytes.NewReader(body))
	if err != nil {
		p.T.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.Tenants[0].Keys[0].Key)
	req.Header.Set("Idempotency-Key", q.Idem)
	if q.Binding != "" {
		req.Header.Set("TG-Session-Binding", q.Binding)
	}
	if res, err := http.DefaultClient.Do(req); err == nil {
		p.T.Errorf("answered %d before dying", res.StatusCode)
		res.Body.Close()
	}
	select {
	case <-p.done:
	case <-time.After(30 * time.Second):
		p.T.Fatal("still running")
	}
}

func (c *cluster) exec(sql string, args ...any) {
	c.t.Helper()
	if _, err := c.admin.Exec(context.Background(), sql, args...); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) one(sql string, args ...any) (v string) {
	c.t.Helper()
	if err := c.admin.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		c.t.Fatal(err)
	}
	return v
}

// lapse lets the lease of every unfinished key run out, instead of waiting the 30 s.
func (c *cluster) lapse() {
	c.exec("UPDATE tg.idempotency SET locked_until = tg.clock() - interval '1 second' WHERE state = 'in_progress'")
}

// effects is what must never happen twice.
func (c *cluster) effects() string {
	return c.one(`SELECT format('verifications %s, messages %s, sends %s, spent %s, reserved %s, released %s, used codes %s, evidence %s, starts %s, checks %s, wrong %s',
		(SELECT count(*) FROM tg.verifications),
		(SELECT count(*) FROM mock.demo_messages),
		(SELECT count(*) FROM tg.code_sends WHERE state <> 'not_sent'),
		(SELECT coalesce(sum(amount_minor),0) FROM tg.spend WHERE state='spent'),
		(SELECT coalesce(sum(amount_minor),0) FROM tg.spend WHERE state='reserved'),
		(SELECT coalesce(sum(amount_minor),0) FROM tg.spend WHERE state='released'),
		(SELECT count(*) FROM tg.code_sends WHERE consumed_at IS NOT NULL),
		(SELECT count(*) FROM tg.evidence_issues),
		(SELECT count(*) FROM tg.limit_events WHERE scope='start_ip'),
		(SELECT count(*) FROM tg.limit_events WHERE scope='number_simswap'),
		(SELECT count(*) FROM tg.limit_events WHERE scope='number_wrong'))`)
}

func effects(verifications, messages, sends, spent, reserved, released, used, evidence, starts, checks, wrong int) string {
	return fmt.Sprintf("verifications %d, messages %d, sends %d, spent %d, reserved %d, released %d, used codes %d, evidence %d, starts %d, checks %d, wrong %d",
		verifications, messages, sends, spent, reserved, released, used, evidence, starts, checks, wrong)
}

const number = "+447700900123"

func startRequest(key string) testenv.Request {
	return testenv.Request{Method: "POST", Path: "/v1/verifications", Idem: key,
		Body: testenv.StartBody(number, []string{"sms_otp"}, nil)}
}

func sendRequest(vid, key string) testenv.Request {
	return testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/code", Idem: key,
		Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}}
}

func submitRequest(vid, code, key string) testenv.Request {
	return testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp", Idem: key,
		Binding: testenv.Binding("browser"), Body: map[string]any{"code": code, "end_user_ip": testenv.IP}}
}

func (c *cluster) code(vid string) string {
	return c.one("SELECT code FROM mock.demo_messages WHERE verification_id=$1 ORDER BY sent_at DESC LIMIT 1", vid)
}

const key = "crash_test_key_001"

// killed is one step at which a process dies, and what the retry with the same key must then find.
type killed struct {
	step string
	// committed: the answer was stored with the effect, so the retry is a replay and needs no lease to run out
	committed bool
	want      string // effects after the retries
	answer    []string
}

func TestProcessKilledAtEachStep(t *testing.T) {
	type operation struct {
		name    string
		prepare func(c *cluster, p *process) testenv.Request
		success int
		steps   []killed
	}
	started := func(c *cluster, p *process) string {
		r := p.Do(startRequest("prepare_start_0001"))
		if r.Status != 201 {
			c.t.Fatal(string(r.Raw))
		}
		return r.String("verification_id")
	}
	sentCode := func(c *cluster, p *process) (string, string) {
		vid := started(c, p)
		if r := p.Do(sendRequest(vid, "prepare_send_00001")); r.Status != 200 {
			c.t.Fatal(string(r.Raw))
		}
		return vid, c.code(vid)
	}
	one := effects(1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0)
	delivered := effects(1, 1, 1, 5, 0, 0, 0, 0, 1, 0, 0)
	verified := effects(1, 1, 1, 5, 0, 0, 1, 0, 1, 0, 0)
	evidence := effects(1, 1, 1, 5, 0, 0, 1, 1, 1, 0, 0)
	for _, op := range []operation{
		{"start", func(*cluster, *process) testenv.Request { return startRequest(key) }, 201, []killed{
			{step: "claimed", want: one}, {step: "start.created", want: one}, {step: "start.checked", want: one},
			{step: "start.committed", committed: true, want: one}}},
		{"send", func(c *cluster, p *process) testenv.Request { return sendRequest(started(c, p), key) }, 200, []killed{
			{step: "claimed", want: delivered},
			{step: "send.before_reserve", want: delivered},
			// reserved, never handed to a provider: given back, and the retry makes the one send
			{step: "send.reserved", want: effects(1, 1, 1, 5, 0, 5, 0, 0, 1, 0, 0), answer: []string{"accepted"}},
			// it may have reached the provider: never sent again, the money stays reserved
			{step: "send.claimed1", want: effects(1, 0, 1, 0, 5, 0, 0, 0, 1, 0, 0), answer: []string{"unknown"}},
			{step: "send.dispatched", want: effects(1, 1, 1, 0, 5, 0, 0, 0, 1, 0, 0), answer: []string{"unknown"}},
			{step: "send.settled", want: delivered, answer: []string{"accepted"}}}},
		{"submit", func(c *cluster, p *process) testenv.Request {
			vid, code := sentCode(c, p)
			return submitRequest(vid, code, key)
		}, 200, []killed{{step: "claimed", want: verified}, {step: "submit.before_commit", want: verified},
			{step: "submit.committed", committed: true, want: verified}}},
		{"issue evidence", func(c *cluster, p *process) testenv.Request {
			vid, code := sentCode(c, p)
			p.Do(submitRequest(vid, code, "prepare_submit_001"))
			return testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/evidence", Idem: key,
				Body: map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}}
		}, 201, []killed{{step: "claimed", want: evidence}, {step: "issue.before_commit", want: evidence},
			{step: "issue.committed", committed: true, want: evidence}}},
		{"sim swap check", func(*cluster, *process) testenv.Request {
			return testenv.Request{Method: "POST", Path: "/v1/sim-swap/check", Idem: key,
				Body: map[string]any{"phone_number": number, "purpose": "login"}}
		}, 200, []killed{{step: "claimed", want: effects(0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0)},
			{step: "simswap.counted", want: effects(0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0)},
			{step: "simswap.before_commit", want: effects(0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0)}}},
	} {
		for _, k := range op.steps {
			t.Run(op.name+" at "+k.step, func(t *testing.T) {
				t.Parallel()
				c := newCluster(t)
				healthy := c.start("")
				q := op.prepare(c, healthy)
				healthy.stop()
				c.start(k.step).lost(q)

				p := c.start("")
				if !k.committed { // the dead attempt still holds the key
					if r := p.Do(q); r.Status != 409 || r.String("code") != "idempotency_in_progress" {
						t.Fatalf("within the lease: %d %s", r.Status, r.Raw)
					}
					c.lapse()
				}
				r := p.Do(q)
				if r.Status != op.success {
					t.Fatalf("retry: %d %s", r.Status, r.Raw)
				}
				if replayed := r.Header.Get("Idempotent-Replayed") == "true"; replayed != k.committed {
					t.Errorf("replayed = %v", replayed)
				}
				for _, a := range k.answer {
					if code, _ := r.Body["code"].(map[string]any); code["delivery"] != a {
						t.Errorf("delivery %v, want %s: %s", code["delivery"], a, r.Raw)
					}
				}
				again := p.Do(q)
				if again.Status != r.Status || string(again.Raw) != string(r.Raw) || again.Header.Get("Idempotent-Replayed") != "true" {
					t.Errorf("then: %d %s, was %s", again.Status, again.Raw, r.Raw)
				}
				if got := c.effects(); got != k.want {
					t.Errorf("effects: %s\n   want: %s", got, k.want)
				}
			})
		}
	}
}

// A wrong guess whose process dies before committing is counted once, and one that committed is replayed.
func TestProcessKilledOnAWrongCode(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	healthy := c.start("")
	vid := healthy.Do(startRequest("prepare_start_0001")).String("verification_id")
	healthy.Do(sendRequest(vid, "prepare_send_00001"))
	wrong := "000000"
	if c.code(vid) == wrong {
		wrong = "111111"
	}
	healthy.stop()
	q := submitRequest(vid, wrong, key)
	c.start("claimed").lost(q)
	p := c.start("")
	c.lapse()
	for range 2 {
		if r := p.Do(q); r.Status != 422 || r.Body["attempts_remaining"] != 4.0 {
			t.Errorf("%d %s", r.Status, r.Raw)
		}
	}
	if n := c.one("SELECT count(*)::text FROM tg.limit_events WHERE scope='number_wrong'"); n != "1" {
		t.Errorf("%s wrong codes counted", n)
	}
}

// Two processes on one database: the limits are the database's, not a process's.
func TestTwoProcessesShareEveryLimit(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	both := []*process{c.start(""), c.start("")}
	// parallel runs n requests at once, half on each process, and returns how many answered with each status
	parallel := func(n int, request func(p *process, i int) int) map[int]int {
		var mu sync.Mutex
		var wg sync.WaitGroup
		statuses := map[int]int{}
		for i := range n {
			wg.Go(func() {
				s := request(both[i%2], i)
				mu.Lock()
				statuses[s]++
				mu.Unlock()
			})
		}
		wg.Wait()
		return statuses
	}
	body := func(phone string, i int) map[string]any {
		return testenv.StartBody(phone, []string{"sms_otp"}, map[string]any{"initiator_ref": fmt.Sprintf("usr_%d", i),
			"session_binding": testenv.Binding(fmt.Sprint(i)), "end_user_ip": fmt.Sprintf("198.51.100.%d", i+1)})
	}
	const numbers, each = 5, 8
	ids := make([]string, numbers*each)
	for i := range ids {
		r := both[i%2].Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body(testenv.Number(i%numbers), i)})
		ids[i] = r.String("verification_id")
	}
	send := func(p *process, i int) int {
		return p.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + ids[i] + "/code",
			Binding: testenv.Binding(fmt.Sprint(i)), Body: map[string]any{"channel": "sms"}}).Status
	}
	// eight verifications of each number ask at once: one message per number
	if got := parallel(len(ids), send); got[200] != numbers || got[429] != len(ids)-numbers {
		t.Errorf("sends: %v", got)
	}
	if n := c.one("SELECT count(*)::text FROM mock.demo_messages"); n != fmt.Sprint(numbers) {
		t.Errorf("%s messages", n)
	}
	// one address starting on both processes at once
	got := parallel(30, func(p *process, i int) int {
		b := body(testenv.Number(100+i), 100+i)
		b["end_user_ip"] = "203.0.113.200"
		return p.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: b}).Status
	})
	if got[201] != 10 || got[429] != 20 {
		t.Errorf("starts from one address: %v", got)
	}
	// one key sent to both processes at once: one send
	r := both[0].Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body(testenv.Number(150), 150)})
	q := testenv.Request{Method: "POST", Path: "/v1/verifications/" + r.String("verification_id") + "/code", Idem: key,
		Binding: testenv.Binding("150"), Body: map[string]any{"channel": "sms"}}
	got = parallel(10, func(p *process, _ int) int { return p.Do(q).Status })
	if got[200] < 1 || got[200]+got[409] != 10 {
		t.Errorf("one key: %v", got)
	}
	if n := c.one("SELECT count(*)::text FROM mock.demo_messages"); n != fmt.Sprint(numbers+1) {
		t.Errorf("%s messages after one key on both", n)
	}

	// without the database both refuse everything and send nothing
	fresh := both[1].Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Body: body(testenv.Number(151), 151)})
	dbName := c.one("SELECT current_database()")
	other := c.outside()
	exec := func(sql string) {
		if _, err := other.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("ALTER DATABASE " + dbName + " ALLOW_CONNECTIONS false")
	exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = '" + dbName + "' AND pid <> pg_backend_pid()")
	got = parallel(10, func(p *process, _ int) int {
		return p.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + fresh.String("verification_id") + "/code",
			Binding: testenv.Binding("151"), Body: map[string]any{"channel": "sms"}}).Status
	})
	if got[503] != 10 {
		t.Errorf("without the database: %v", got)
	}
	exec("ALTER DATABASE " + dbName + " ALLOW_CONNECTIONS true")
	c.admin.Reset() // its connections were cut with the others
	if n := c.one("SELECT count(*)::text FROM mock.demo_messages"); n != fmt.Sprint(numbers+1) {
		t.Errorf("%s messages after the outage", n)
	}
}

// An operator revokes a signing key set by editing the key file and restarting the service, which reads it at start.
func TestProcessRevokedKeyInTheKeyFile(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	p := c.start("")
	vid := p.Do(startRequest("prepare_start_0001")).String("verification_id")
	p.Do(sendRequest(vid, "prepare_send_00001"))
	if r := p.Do(submitRequest(vid, c.code(vid), "prepare_submit_001")); r.String("status") != "verified" {
		t.Fatal(string(r.Raw))
	}
	issued := p.Issue(vid, testenv.Nonce) // not yet consumed when the key is revoked
	if issued.Status != 201 {
		t.Fatal(string(issued.Raw))
	}
	p.stop()

	file := filepath.Join(filepath.Dir(c.config), "keys", "keys.json")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	revoked := bytes.Replace(raw, []byte(`"status":"active"`), []byte(`"status":"revoked"`), 1)
	if bytes.Equal(raw, revoked) {
		t.Fatal("no active key set in the file")
	}
	if err := os.WriteFile(file, revoked, 0o600); err != nil {
		t.Fatal(err)
	}

	p = c.start("")
	r := p.Verify(testenv.VerifyBody(issued.Body["evidence"]))
	if reasons, _ := r.Body["reasons"].([]any); r.Body["valid"] != false || len(reasons) == 0 || reasons[0] != "key_revoked" {
		t.Errorf("verify: %s", r.Raw)
	}
	if r := p.Issue(vid, testenv.Nonce); r.Status != 503 {
		t.Errorf("a revoked key set signed: %d %s", r.Status, r.Raw)
	}
	published := p.Do(testenv.Request{Method: "GET", Path: "/.well-known/telcoguard/jwks.json", Key: "-"})
	if sets, _ := published.Body["tg_key_sets"].([]any); len(sets) != 1 || sets[0].(map[string]any)["status"] != "revoked" {
		t.Errorf("published: %s", published.Raw)
	}
}
