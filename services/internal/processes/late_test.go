package processes_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func until(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still not so: " + what)
		}
	}
}

// stopped waits until the process stands, as SIGSTOP leaves it.
func stopped(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	until(t, "the process is stopped", 30*time.Second, func() bool {
		out, _ := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(cmd.Process.Pid)).Output()
		return strings.HasPrefix(strings.TrimSpace(string(out)), "T")
	})
}

func resume(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
}

type reply struct {
	status int
	body   string
}

// later sends a request and gives its answer when it comes.
func (p *process) later(q testenv.Request) <-chan reply {
	p.T.Helper()
	body, _ := json.Marshal(q.Body)
	req, err := http.NewRequest(q.Method, p.URL+q.Path, bytes.NewReader(body))
	if err != nil {
		p.T.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+p.Tenants[0].Keys[0].Key)
	req.Header.Set("Idempotency-Key", q.Idem)
	req.Header.Set("TG-Session-Binding", q.Binding)
	got := make(chan reply, 1)
	go func() {
		res, err := (&http.Client{Timeout: time.Minute}).Do(req)
		if err != nil {
			got <- reply{body: err.Error()}
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		got <- reply{res.StatusCode, string(b)}
	}()
	return got
}

func answered(t *testing.T, got <-chan reply) reply {
	t.Helper()
	select {
	case r := <-got:
		return r
	case <-time.After(time.Minute):
		t.Fatal("no answer")
		return reply{}
	}
}

// operations is the operation ids an adapter was asked about.
func (c *pair) operations(id string) []string {
	c.t.Helper()
	res, err := http.Get("http://" + c.control[id] + "/requests")
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	var got []struct {
		Operation string `json:"operation_id"`
	}
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		c.t.Fatal(err)
	}
	var out []string
	for _, r := range got {
		out = append(out, r.Operation)
	}
	return out
}

// age makes the sends in flight older than the sweeper's 30 s, and the limit counts old enough for a resend.
func (c *pair) age() {
	c.exec("UPDATE tg.code_sends SET created_at = created_at - interval '2 minutes'")
	c.exec("UPDATE tg.limit_events SET at = at - interval '2 minutes'")
}

// A process that stands still after its claim, while the sweeper settles the send and the person gets a new code,
// sends nothing when it runs again: the old operation reaches no provider.
func TestAProcessPausedAfterItsClaimSendsNothingLate(t *testing.T) {
	for _, k := range []struct {
		step, first, old string
		asked            int // requests to the first provider in the end
	}{
		{"send.claimed1", "", "1 mock-sms ambiguous", 1},
		{"send.claimed2", "not_sent", "1 mock-sms not_sent, 2 mock-sms-2 ambiguous", 2},
	} {
		t.Run(k.step, func(t *testing.T) {
			t.Parallel()
			c := newPair(t)
			paused, other := c.startWith("TELCOGUARD_PAUSE_AT="+k.step), c.start("")
			vid := c.verification(other)
			if k.first != "" {
				c.next("mock-sms", k.first)
			}
			old := paused.later(sendRequest(vid, key))
			stopped(t, paused.cmd)
			c.age()
			until(t, "the other copy settled it", 15*time.Second, func() bool {
				return c.one("SELECT string_agg(state, ',') FROM tg.code_sends") == "ambiguous"
			})
			operation := c.one("SELECT operation_id::text FROM tg.code_sends")
			time.Sleep(6 * time.Second) // past the attempt's deadline
			if r := other.Do(sendRequest(vid, "resend_after_pause_1")); r.Status != 200 {
				t.Fatal(string(r.Raw))
			}
			resume(t, paused.cmd)
			if r := answered(t, old); r.status != 200 {
				t.Error("the old request:", r.status, r.body)
			}
			if got := c.one(`SELECT coalesce(string_agg(attempt || ' ' || adapter_id || ' ' || coalesce(outcome, '?'), ', '
				ORDER BY attempt), '-') FROM tg.code_attempts WHERE operation_id::text=$1`, operation); got != k.old {
				t.Error("attempts:", got)
			}
			a, b := c.operations("mock-sms"), c.operations("mock-sms-2")
			// the old operation reaches the provider of claim 1 only where that one had answered not_sent
			want := 0
			if k.first != "" {
				want = 1
			}
			count := func(list []string) (n int) {
				for _, x := range list {
					if x == operation {
						n++
					}
				}
				return n
			}
			if len(a) != k.asked || count(a) != want || count(b) != 0 {
				t.Error("requests:", a, b, "old operation", operation)
			}
			if got := c.one("SELECT count(*)::text FROM mock.demo_messages"); got != "1" {
				t.Error("messages", got)
			}
		})
	}
}

// An adapter that stands still after it has read a send, and runs again past the deadline, does not call its
// provider.
func TestAnAdapterPausedBeforeItsProviderCall(t *testing.T) {
	t.Parallel()
	c := newPair(t, "TELCOGUARD_PAUSE_AT=adapter.call")
	p := c.start("")
	vid := c.verification(p)
	sms := c.adapters["mock-sms"]
	got := p.later(sendRequest(vid, key))
	stopped(t, sms)
	r := answered(t, got) // the core gives up after 5 s
	if r.status != 200 || !strings.Contains(r.body, `"delivery":"unknown"`) {
		t.Error(r.status, r.body)
	}
	resume(t, sms)
	until(t, "the adapter answered", 10*time.Second, func() bool {
		return strings.Contains(c.logged(sms), `"outcome":"not_sent","reason":"deadline"`)
	})
	if got := c.outcome(); got != "ambiguous; 1 mock-sms ambiguous; reserved; messages 0" {
		t.Error(got)
	}
	if a, b := c.received("mock-sms"), c.received("mock-sms-2"); a != 0 || b != 0 {
		t.Error("requests", a, b)
	}
}

// The database goes away between the provider's answer and the record of it, and the process lives on. The send
// stays in flight and is settled as unknown; nobody is asked again.
func TestDatabaseCutOffAtTheSettle(t *testing.T) {
	t.Parallel()
	c := newPair(t)
	u, err := url.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	other := c.start("")
	line := plug(t, u.Host)
	cut := *u
	cut.Host = line.l.Addr().String()
	direct := c.db
	c.db = cut.String()
	p := c.startWith("TELCOGUARD_PAUSE_AT=send.called1")
	c.db = direct
	vid := c.verification(other)
	got := p.later(sendRequest(vid, key))
	stopped(t, p.cmd)
	line.cut()
	resume(t, p.cmd)
	if r := answered(t, got); r.status != 503 {
		t.Error(r.status, r.body)
	}
	if got := c.outcome(); got != "sending; 1 mock-sms ?; reserved; messages 1" {
		t.Error("left:", got)
	}
	c.age()
	c.lapse()
	until(t, "settled", 15*time.Second, func() bool {
		return c.outcome() == "ambiguous; 1 mock-sms ambiguous; reserved; messages 1"
	})
	if r := other.Do(sendRequest(vid, key)); r.Status != 200 {
		t.Error(string(r.Raw))
	}
	if a, b := c.received("mock-sms"), c.received("mock-sms-2"); a != 1 || b != 0 {
		t.Error("requests", a, b)
	}
}

// swallow is a database connection that loses the answer to the commit of the first claim: the database commits,
// the process never hears of it.
func swallow(t *testing.T, to string) (address string, lost *atomic.Bool) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lost = new(atomic.Bool)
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
			var mute atomic.Bool
			go func() {
				defer server.Close()
				claiming, buf := false, make([]byte, 64<<10)
				for {
					n, err := from.Read(buf)
					if n > 0 {
						claiming = claiming || bytes.Contains(buf[:n], []byte("INSERT INTO tg.code_attempts"))
						drop := claiming && bytes.Contains(buf[:n], []byte("commit\x00")) && lost.CompareAndSwap(false, true)
						if drop {
							mute.Store(true)
						}
						if _, err := server.Write(buf[:n]); err != nil {
							return
						}
						if drop {
							time.Sleep(500 * time.Millisecond) // the commit is done
							from.Close()
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
			go func() {
				defer from.Close()
				buf := make([]byte, 64<<10)
				for {
					n, err := server.Read(buf)
					if n > 0 && !mute.Load() {
						if _, err := from.Write(buf[:n]); err != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String(), lost
}

func TestAClaimWhoseCommitAnswerIsLostCallsNobody(t *testing.T) {
	t.Parallel()
	c := newPair(t)
	u, err := url.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	other := c.start("")
	address, lost := swallow(t, u.Host)
	through := *u
	through.Host = address
	direct := c.db
	c.db = through.String()
	p := c.start("")
	c.db = direct
	vid := c.verification(other)
	r := p.Do(sendRequest(vid, key))
	if !lost.Load() || r.Status < 500 {
		t.Fatal(lost.Load(), r.Status, string(r.Raw))
	}
	if got := c.outcome(); got != "sending; 1 mock-sms ?; reserved; messages 0" {
		t.Error("left:", got)
	}
	c.age()
	until(t, "settled", 15*time.Second, func() bool {
		return c.outcome() == "ambiguous; 1 mock-sms ambiguous; reserved; messages 0"
	})
	if a, b := c.received("mock-sms"), c.received("mock-sms-2"); a != 0 || b != 0 {
		t.Error("requests", a, b)
	}
}

// A process told to stop finishes the send it has in flight and records it.
func TestSIGTERMDuringASlowSend(t *testing.T) {
	t.Parallel()
	c := newPair(t)
	p := c.start("")
	vid := c.verification(p)
	c.next("mock-sms", "slow")
	got := p.later(sendRequest(vid, key))
	until(t, "the adapter has the send", 10*time.Second, func() bool { return c.received("mock-sms") == 1 })
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if r := answered(t, got); r.status != 200 || !strings.Contains(r.body, `"delivery":"unknown"`) {
		t.Error(r.status, r.body)
	}
	select {
	case <-p.done:
	case <-time.After(25 * time.Second):
		t.Fatal("still running")
	}
	if got := c.outcome(); got != "ambiguous; 1 mock-sms ambiguous; reserved; messages 1" || c.received("mock-sms-2") != 0 {
		t.Error(got)
	}
}
