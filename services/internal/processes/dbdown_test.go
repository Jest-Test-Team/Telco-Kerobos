package processes_test

import (
	"io"
	"net"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// cable stands between one process and the database, so that a test can cut that process off.
type cable struct {
	l     net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func plug(t *testing.T, to string) *cable {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &cable{l: l}
	go func() {
		for {
			from, err := l.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", to)
			if err != nil {
				from.Close()
				continue
			}
			c.mu.Lock()
			c.conns = append(c.conns, from, server)
			c.mu.Unlock()
			go func() { _, _ = io.Copy(server, from); server.Close() }()
			go func() { _, _ = io.Copy(from, server); from.Close() }()
		}
	}()
	t.Cleanup(c.cut)
	return c
}

// cut refuses new connections and drops the open ones.
func (c *cable) cut() {
	c.l.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, x := range c.conns {
		x.Close()
	}
}

func TestDatabaseDownAnswers503WithRetryAfter(t *testing.T) {
	t.Parallel()
	c := newCluster(t)
	u, err := url.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	line := plug(t, u.Host)
	u.Host = line.l.Addr().String()
	c.db = u.String()
	p := c.start("")
	vid := p.Queue("", number, nil)
	o := p.SignIn("a-reviewer-1")
	line.cut()

	operator := func(method, path string) testenv.Request {
		return testenv.Request{Method: method, Path: "/v1/operator/" + path, Key: o.Token, Idem: key,
			Headers: map[string]string{"TG-CSRF-Token": o.CSRF}}
	}
	signIn := func(path string, body map[string]any) testenv.Request {
		return testenv.Request{Method: "POST", Path: "/v1/operator/" + path, Key: "-", NoIdem: true, Body: body}
	}
	decision := operator("POST", "verifications/"+vid+"/decision")
	decision.Body = testenv.DecisionBody("approve", 1, nil)
	block := operator("POST", "verifications/"+vid+"/block-evidence")
	block.Body = map[string]any{"reason": "Customer reported fraud"}
	for _, q := range []testenv.Request{
		signIn("sessions/authorize", map[string]any{"redirect_uri": c.signIn.OperatorSignIn.RedirectURIs[0], "fresh_login": false}),
		signIn("sessions", map[string]any{"state": "s", "code": "c"}),
		operator("GET", "sessions/current"), operator("DELETE", "sessions/current"),
		operator("GET", "verifications"), operator("GET", "verifications/"+vid), decision, block,
		// the tenant routes and the key document
		startRequest(key), {Method: "GET", Path: "/.well-known/telcoguard/jwks.json", Key: "-"},
	} {
		r := p.Do(q)
		seconds, _ := strconv.Atoi(r.Header.Get("Retry-After"))
		if r.Status != 503 || r.String("code") != "service_unavailable" || seconds < 1 ||
			r.Body["retry_after_seconds"] != float64(seconds) {
			t.Errorf("%s %s: %d, Retry-After %q, %s", q.Method, q.Path, r.Status, r.Header.Get("Retry-After"), r.Raw)
		}
	}
}
