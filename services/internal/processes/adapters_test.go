package processes_test

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider/mock"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// freePort is a loopback port that was free a moment ago.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// remote rewrites the cluster's configuration so that every adapter is a process of its own, and makes the
// certificates. It gives each adapter's address and the certificate directory.
func (c *cluster) remote() (map[string]string, string) {
	c.t.Helper()
	raw, err := os.ReadFile(c.config)
	if err != nil {
		c.t.Fatal(err)
	}
	tls := filepath.Join(filepath.Dir(c.config), "certs")
	addresses := map[string]string{"mock-camara": freePort(c.t), "mock-sms": freePort(c.t), "mock-voice": freePort(c.t)}
	s := string(raw)
	for id, address := range addresses {
		s = regexp.MustCompile(`(id: `+id+`,\s+mode: mock, address: )inproc`).ReplaceAllString(s, `${1}"https://`+address+`"`)
	}
	if err := os.WriteFile(c.config, []byte(s+"\nadapter_tls_dir: "+tls+"\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	if out, err := exec.Command(binary.path, "certs", "--config", c.config).CombinedOutput(); err != nil {
		c.t.Fatal(string(out), err)
	}
	return addresses, tls
}

type listening struct {
	Msg, Adapter, Address string
	PID                   int
}

// logged is what a process started by running has written so far.
func (c *cluster) logged(cmd *exec.Cmd) string {
	log, _ := c.logs.Load(cmd)
	return log.(*testenv.Buffer).String()
}

// running starts a command of the binary with only the environment given, and reports the adapters that start to
// listen.
func (c *cluster) running(env []string, args ...string) (*exec.Cmd, <-chan listening) {
	c.t.Helper()
	cmd := exec.Command(binary.path, args...)
	cmd.Env = env
	stderr, err := cmd.StderrPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	up, done := make(chan listening, 32), make(chan struct{})
	log := &testenv.Buffer{}
	c.logs.Store(cmd, log)
	go func() {
		defer close(done)
		for lines := bufio.NewScanner(stderr); lines.Scan(); {
			log.Write(append(lines.Bytes(), '\n'))
			var l listening
			if json.Unmarshal(lines.Bytes(), &l) == nil && l.Msg == "adapter listening" {
				up <- l
			}
		}
		_ = cmd.Wait()
	}()
	// SIGTERM first: the launcher then stops its children
	c.t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if c.t.Failed() {
			c.t.Logf("what %s logged:\n%s", strings.Join(args, " "), log.String())
		}
	})
	return cmd, up
}

func await(t *testing.T, up <-chan listening) listening {
	t.Helper()
	select {
	case l := <-up:
		return l
	case <-time.After(60 * time.Second):
		t.Fatal("no adapter started")
		return listening{}
	}
}

func TestAdaptersAreProcessesOfTheirOwn(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	addresses, tls := c.remote()
	admin, err := db.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	inbox := db.DeliveryURL(admin)
	// no adapter needs the core's configuration or its keys: both are unreadable while they start
	keys := filepath.Dir(c.keyFile())
	unreadable := func(mode, dirMode os.FileMode) {
		if err := os.Chmod(c.config, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(keys, dirMode); err != nil {
			t.Fatal(err)
		}
	}
	unreadable(0, 0)
	defer unreadable(0o600, 0o700)
	adapters := map[string]*exec.Cmd{}
	start := func(id string) {
		var env []string
		if id != "mock-camara" {
			env = []string{"TELCOGUARD_DELIVERY_URL=" + inbox}
		}
		cmd, up := c.running(env, "adapter", "--id="+id, "--listen="+addresses[id], "--tls-dir="+filepath.Join(tls, id))
		await(t, up)
		adapters[id] = cmd
	}
	for id := range addresses {
		start(id)
	}
	unreadable(0o600, 0o700)

	out, err := exec.Command(binary.path, "adapter", "--id=mock-sms", "--listen=127.0.0.1:0",
		"--tls-dir="+filepath.Join(tls, "mock-voice")).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "holds the certificate of") {
		t.Error("an adapter started as another:", string(out))
	}

	p := c.start("")
	verification := func(n int) string {
		r := p.Start(startNumber(n), []string{"sms_otp", "voice_otp"}, nil)
		if r.Status != 201 {
			t.Fatal(string(r.Raw))
		}
		return r.String("verification_id")
	}
	first := verification(1)
	if r := p.SendCode(first, "sms"); r.Status != 200 {
		t.Fatal(string(r.Raw))
	}
	if r := p.Submit(first, c.code(first)); r.String("status") != "verified" {
		t.Fatal(string(r.Raw))
	}

	// the adapter process authenticates a delivery report with the secret in its own directory
	raw, err := os.ReadFile(filepath.Join(tls, "mock-sms", certs.CallbackKey))
	if err != nil {
		t.Fatal(err)
	}
	secret, err := hex.DecodeString(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	report := fmt.Sprintf(`{"events":[{"event_id":"e1","tenant":%q,"operation_id":%q,"status":"delivered"}]}`,
		c.one("SELECT tenant_id FROM tg.code_sends"), c.one("SELECT operation_id::text FROM tg.code_sends"))
	for want, signature := range map[int]string{204: mock.Sign(secret, time.Now(), []byte(report)),
		401: mock.Sign([]byte("another"), time.Now(), []byte(report))} {
		req, err := http.NewRequest("POST", p.URL+"/v1/provider-callbacks/mock-sms", strings.NewReader(report))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(mock.SignatureHeader, signature)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Error("callback", res.StatusCode, want)
		}
	}

	// the message adapter's login can add to the inbox and nothing else
	cfg, err := db.Parse(inbox)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(context.Background(), cfg.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	for _, sql := range []string{"SELECT code FROM mock.demo_messages", "DELETE FROM mock.demo_messages",
		"SELECT * FROM tg.verifications", "SELECT * FROM mock.scenarios", "SET ROLE tg_app"} {
		if _, err := conn.Exec(context.Background(), sql); err == nil {
			t.Error("the delivery login may " + sql)
		}
	}

	// a dead adapter: nothing is sent, nothing is charged, and the others go on
	_ = adapters["mock-sms"].Process.Kill()
	second := verification(2)
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if conn, err := net.Dial("tcp", addresses["mock-sms"]); err != nil {
			break
		} else {
			conn.Close()
		}
		if time.Now().After(until) {
			t.Fatal("still listening")
		}
	}
	if r := p.SendCode(second, "sms"); r.Status != 503 || r.String("code") != "provider_unavailable" {
		t.Error(r.Status, string(r.Raw))
	}
	if got := c.one(`SELECT coalesce(string_agg(state, ',' ORDER BY state), '') FROM tg.spend WHERE tenant_id <> '-'`); got != "released,spent" {
		t.Error("spend", got)
	}
	if r := p.SendCode(second, "voice"); r.Status != 200 {
		t.Error("voice:", string(r.Raw))
	}
	start("mock-sms")
	if r := p.SendCode(verification(3), "sms"); r.Status != 200 {
		t.Error("after the restart:", string(r.Raw))
	}
}

func TestLauncherRestartsAnAdapter(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	addresses, _ := c.remote()
	launcher, up := c.running([]string{"TELCOGUARD_DATABASE_URL=" + c.db}, "adapters", "--config", c.config)
	started := map[string]listening{}
	for range len(addresses) {
		l := await(t, up)
		started[l.Adapter] = l
	}
	if len(started) != len(addresses) {
		t.Fatal(started)
	}
	victim := started["mock-sms"]
	// a child of the launcher this test started
	if err := syscall.Kill(victim.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if again := await(t, up); again.Adapter != "mock-sms" || again.PID == victim.PID {
		t.Error(again)
	}
	_ = launcher.Process.Signal(syscall.SIGTERM)
	for _, address := range addresses {
		for until := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				break
			}
			conn.Close()
			if time.Now().After(until) {
				t.Fatal("an adapter outlived the launcher", address)
			}
		}
	}
}

// startNumber is a fictional number the simulated operator treats plainly.
func startNumber(n int) string { return testenv.Number(100 + n) }

// A launcher that is killed outright takes its adapters with it, so that the next one gets their ports.
func TestAdaptersEndWithTheirLauncher(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	addresses, _ := c.remote()
	launcher, up := c.running([]string{"TELCOGUARD_DATABASE_URL=" + c.db}, "adapters", "--config", c.config)
	for range len(addresses) {
		await(t, up)
	}
	if err := launcher.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	for _, address := range addresses {
		until(t, "the adapter at "+address+" is gone", 20*time.Second, func() bool {
			conn, err := net.Dial("tcp", address)
			if err == nil {
				conn.Close()
			}
			return err != nil
		})
	}
}
