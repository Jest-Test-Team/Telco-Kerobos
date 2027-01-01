package processes_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

// pair is a cluster whose SMS goes to mock-sms and, only when that one certainly did not send, to mock-sms-2,
// each a process of its own that can be told to fail.
type pair struct {
	*cluster
	control  map[string]string
	adapters map[string]*exec.Cmd
}

// env is what an adapter gets beside the inbox.
func newPair(t *testing.T, env ...string) *pair {
	t.Helper()
	c := &pair{newCluster(t), map[string]string{}, map[string]*exec.Cmd{}}
	raw, err := os.ReadFile(c.config)
	if err != nil {
		t.Fatal(err)
	}
	addresses := map[string]string{"mock-sms": freePort(t), "mock-sms-2": freePort(t)}
	list := fmt.Sprintf(`sms: [{ id: mock-sms, mode: mock, address: "https://%s" }, { id: mock-sms-2, mode: mock, address: "https://%s" }]`,
		addresses["mock-sms"], addresses["mock-sms-2"])
	s := regexp.MustCompile(`sms: +\{ id: mock-sms,[^}]*\}`).ReplaceAllString(string(raw), list)
	tls := filepath.Join(filepath.Dir(c.config), "certs")
	if err := os.WriteFile(c.config, []byte(s+"\nadapter_tls_dir: "+tls+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(binary.path, "certs", "--config", c.config).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	c.exec(`INSERT INTO tg.prices (adapter_id, channel, country, max_cost_minor)
		SELECT 'mock-sms-2', channel, country, max_cost_minor FROM tg.prices WHERE adapter_id='mock-sms'`)
	admin, err := db.Parse(c.db)
	if err != nil {
		t.Fatal(err)
	}
	for id, address := range addresses {
		c.control[id] = freePort(t)
		cmd, up := c.running(append([]string{"TELCOGUARD_DELIVERY_URL=" + db.DeliveryURL(admin)}, env...), "adapter", "--id="+id,
			"--listen="+address, "--tls-dir="+filepath.Join(tls, id), "--control="+c.control[id])
		await(t, up)
		c.adapters[id] = cmd
	}
	return c
}

func (c *pair) next(id string, how ...string) {
	c.t.Helper()
	body, _ := json.Marshal(map[string]any{"next": how})
	res, err := http.Post("http://"+c.control[id]+"/faults", "application/json", bytes.NewReader(body))
	if err != nil || res.StatusCode != 204 {
		c.t.Fatal(res, err)
	}
	res.Body.Close()
}

// received is the attempts an adapter was asked to make, or -1 when it is gone.
func (c *pair) received(id string) int {
	c.t.Helper()
	res, err := http.Get("http://" + c.control[id] + "/requests")
	if err != nil {
		return -1
	}
	defer res.Body.Close()
	var got []map[string]any
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		c.t.Fatal(err)
	}
	for _, r := range got {
		for member := range r {
			if member != "operation_id" && member != "attempt" && member != "at" {
				c.t.Error("the list holds " + member)
			}
		}
	}
	return len(got)
}

// outcome is the send, its attempts, its money and the messages delivered.
func (c *pair) outcome() string {
	return c.one(`SELECT format('%s; %s; %s; messages %s',
		(SELECT string_agg(state, ',' ORDER BY created_at) FROM tg.code_sends),
		(SELECT coalesce(string_agg(attempt || ' ' || adapter_id || ' ' || coalesce(outcome, '?'), ', ' ORDER BY a.claimed_at), '-')
			FROM tg.code_attempts a),
		(SELECT string_agg(state, ',' ORDER BY at) FROM tg.spend WHERE tenant_id <> '-'),
		(SELECT count(*) FROM mock.demo_messages))`)
}

func (c *pair) verification(p *process) string {
	c.t.Helper()
	r := p.Do(startRequest("prepare_start_0001"))
	if r.Status != 201 {
		c.t.Fatal(string(r.Raw))
	}
	return r.String("verification_id")
}

// Killed at every step of a send with a failover, and retried on another copy: a provider is called once at most,
// nothing follows a call that may have sent, and no more than one message is delivered.
func TestKilledDuringAFailover(t *testing.T) {
	for _, k := range []struct {
		step, first    string
		want           string
		toFirst, after int // requests each adapter has received once the retry is answered
		status         int
	}{
		// reserved but never claimed: the retry makes a send of its own
		{"send.reserved", "", "not_sent,accepted; 1 mock-sms accepted; released,spent; messages 1", 1, 0, 200},
		{"send.claimed1", "", "ambiguous; 1 mock-sms ambiguous; reserved; messages 0", 0, 0, 200},
		{"send.called1", "", "ambiguous; 1 mock-sms ambiguous; reserved; messages 1", 1, 0, 200},
		{"send.called1", "not_sent", "ambiguous; 1 mock-sms ambiguous; reserved; messages 0", 1, 0, 200},
		{"send.claimed2", "not_sent", "ambiguous; 1 mock-sms not_sent, 2 mock-sms-2 ambiguous; reserved; messages 0", 1, 0, 200},
		{"send.called2", "not_sent", "ambiguous; 1 mock-sms not_sent, 2 mock-sms-2 ambiguous; reserved; messages 1", 1, 1, 200},
		{"send.dispatched", "not_sent", "ambiguous; 1 mock-sms not_sent, 2 mock-sms-2 ambiguous; reserved; messages 1", 1, 1, 200},
		{"send.settled", "not_sent", "accepted; 1 mock-sms not_sent, 2 mock-sms-2 accepted; spent; messages 1", 1, 1, 200},
	} {
		t.Run(k.step+" "+k.first, func(t *testing.T) {
			t.Parallel()
			c := newPair(t)
			dying, other := c.start(k.step), c.start("")
			vid := c.verification(other)
			if k.first != "" {
				c.next("mock-sms", k.first)
			}
			dying.lost(sendRequest(vid, key))
			c.lapse()
			r := other.Do(sendRequest(vid, key))
			if r.Status != k.status {
				t.Error(r.Status, string(r.Raw))
			}
			again := other.Do(sendRequest(vid, key))
			if again.Status != r.Status {
				t.Error("a second retry:", string(again.Raw))
			}
			if got := c.outcome(); got != k.want {
				t.Error(got)
			}
			if a, b := c.received("mock-sms"), c.received("mock-sms-2"); a != k.toFirst || b != k.after {
				t.Error("requests", a, b)
			}
		})
	}
}

// An adapter that dies, stalls or answers without knowing leaves the send ambiguous: the other one is never
// asked, however often the request is repeated.
func TestAnUncertainSendGoesNowhereElse(t *testing.T) {
	for _, k := range []struct {
		how      string
		messages int
	}{{"ambiguous", 0}, {"crash_before", 0}, {"crash_after", 1}, {"slow", 1}} {
		t.Run(k.how, func(t *testing.T) {
			t.Parallel()
			c := newPair(t)
			p := c.start("")
			vid := c.verification(p)
			c.next("mock-sms", k.how)
			from := time.Now()
			for range 2 {
				r := p.Do(sendRequest(vid, key))
				code, _ := r.Body["code"].(map[string]any)
				if r.Status != 200 || code["delivery"] != "unknown" {
					t.Fatal(r.Status, string(r.Raw))
				}
			}
			if time.Since(from) > 15*time.Second {
				t.Error("slow", time.Since(from))
			}
			want := fmt.Sprintf("ambiguous; 1 mock-sms ambiguous; reserved; messages %d", k.messages)
			if got := c.outcome(); got != want || c.received("mock-sms-2") != 0 {
				t.Error(got, c.received("mock-sms-2"))
			}
		})
	}
}

// A build without the demo tag has no way to be told to fail.
func TestNoControlPortOutsideDemoBuilds(t *testing.T) {
	t.Parallel()
	out, err := exec.Command("go", "run", "../../cmd/telcoguard", "adapter", "--id=mock-sms", "--listen=127.0.0.1:0",
		"--tls-dir="+t.TempDir(), "--control=127.0.0.1:0").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "--control exists only in builds with -tags demo") {
		t.Error(string(out), err)
	}
}
