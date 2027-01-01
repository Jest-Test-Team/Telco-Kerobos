//go:build load

package processes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// quiet maps 0-499 to drama numbers the simulated operator has nothing special to say about.
func quiet(i int) int {
	if i >= 200 {
		return i + 500
	}
	return i
}

// besideTenant sends the traffic beside the measured one, and nothing else.
const besideTenant = "load-beside"

// besideURLs are the running services, for the traffic beside the measured one.
var besideURLs []string

// faultyAdapters puts every adapter in a process of its own, adds a slow and a crashing message adapter for the
// beside tenant alone, and gives what starts that tenant's traffic once the services run.
func (c *cluster) faultyAdapters() func() (stop func()) {
	c.t.Helper()
	raw, err := os.ReadFile(c.config)
	if err != nil {
		c.t.Fatal(err)
	}
	addresses := map[string]string{}
	for _, id := range []string{"mock-camara", "mock-sms", "mock-sms-crash", "mock-sms-slow", "mock-voice"} {
		addresses[id] = freePort(c.t)
	}
	at := func(id string) string {
		return `{ id: ` + id + `, mode: mock, address: "https://` + addresses[id] + `" }`
	}
	s := string(raw)
	for key, value := range map[string]string{"network": at("mock-camara"), "sim_swap": at("mock-camara"),
		"sms": "[" + at("mock-sms") + ", " + at("mock-sms-crash") + ", " + at("mock-sms-slow") + "]", "voice": at("mock-voice")} {
		s = regexp.MustCompile(`(?m)^(  `+key+`: +)\{[^}]*\}`).ReplaceAllString(s, "${1}"+value)
	}
	tls := filepath.Join(filepath.Dir(c.config), "certs")
	if err := os.WriteFile(c.config, []byte(s+"\nadapter_tls_dir: "+tls+"\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	if out, err := exec.Command(binary.path, "certs", "--config", c.config).CombinedOutput(); err != nil {
		c.t.Fatal(string(out), err)
	}
	c.exec(`INSERT INTO tg.prices (adapter_id, channel, country, max_cost_minor)
		SELECT a, channel, country, max_cost_minor FROM tg.prices, unnest(ARRAY['mock-sms-crash','mock-sms-slow']) a
		WHERE adapter_id='mock-sms' ON CONFLICT DO NOTHING`)
	c.exec("UPDATE tg.tenants SET send_adapters = '{mock-sms}' WHERE name <> $1", besideTenant)
	c.exec("UPDATE tg.tenants SET send_adapters = '{mock-sms-crash,mock-sms-slow}' WHERE name = $1", besideTenant)
	admin, err := db.Parse(c.db)
	if err != nil {
		c.t.Fatal(err)
	}
	env := []string{"TELCOGUARD_DELIVERY_URL=" + db.DeliveryURL(admin)}
	args := func(id string, more ...string) []string {
		return append([]string{"adapter", "--id=" + id, "--listen=" + addresses[id], "--tls-dir=" + filepath.Join(tls, id)}, more...)
	}
	measuredPath := map[string]*exec.Cmd{} // the adapters the measured traffic goes through
	for _, id := range []string{"mock-camara", "mock-sms", "mock-voice"} {
		cmd, up := c.running(env, args(id)...)
		await(c.t, up)
		measuredPath[id] = cmd
	}
	control := freePort(c.t)
	_, up := c.running(env, args("mock-sms-slow", "--control="+control)...)
	await(c.t, up)
	slow := func() {
		body := `{"next":["slow"` + strings.Repeat(`,"slow"`, 99) + `]}`
		res, err := http.Post("http://"+control+"/faults", "application/json", strings.NewReader(body))
		if err == nil {
			res.Body.Close()
		}
	}

	return func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		var killed, asked atomic.Int64
		var mu sync.Mutex
		answers := map[string]int{}
		wg.Go(func() { // killed every other second, down for one
			for ctx.Err() == nil {
				cmd := exec.CommandContext(ctx, binary.path, args("mock-sms-crash")...)
				cmd.Env = env
				if err := cmd.Start(); err != nil {
					c.t.Error(err)
					return
				}
				select {
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
				}
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				killed.Add(1)
				time.Sleep(time.Second)
			}
		})
		wg.Go(func() { // ten sends a second by the tenant beside
			key := c.tenants[len(c.tenants)-1].Keys[0].Key
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			var flows sync.WaitGroup
			defer flows.Wait()
			m := &measured{ms: map[string][]float64{}, errors: map[string]int{}}
			for n := 0; ; n++ {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				if n%50 == 0 {
					slow()
				}
				flows.Go(func() {
					url := besideURLs[n%2]
					binding := testenv.Binding(fmt.Sprint("beside-", n))
					v, ok := m.post("start", url+"/v1/verifications", key, "", testenv.StartBody(testenv.Number(quiet(n%500)),
						[]string{"sms_otp"}, map[string]any{"initiator_ref": fmt.Sprint("beside_", n), "session_binding": binding,
							"end_user_ip": fmt.Sprintf("2001:db9:%x:%x::1", n>>16, n&0xffff)}), 201)
					if !ok {
						return
					}
					asked.Add(1)
					req, _ := http.NewRequest("POST", url+"/v1/verifications/"+v["verification_id"].(string)+"/code",
						bytes.NewReader([]byte(`{"channel":"sms"}`)))
					req.Header.Set("Authorization", "Bearer "+key)
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Idempotency-Key", fmt.Sprintf("beside-send-%016d", n))
					req.Header.Set("TG-Session-Binding", binding)
					answer := "no answer"
					if res, err := http.DefaultClient.Do(req); err == nil {
						var p struct {
							Code any // the error code of a problem; in a view, the code that was sent
						}
						_ = json.NewDecoder(res.Body).Decode(&p)
						res.Body.Close()
						answer = fmt.Sprint(res.StatusCode)
						if code, ok := p.Code.(string); ok {
							answer += " " + code
						}
					}
					mu.Lock()
					answers[answer]++
					mu.Unlock()
				})
			}
		})
		return func() {
			cancel()
			wg.Wait()
			for _, id := range []string{"mock-camara", "mock-sms", "mock-voice"} {
				c.failedCalls(id, c.logged(measuredPath[id]))
			}
			c.t.Logf("beside: the crashing adapter was killed %d times; %d sends asked of the two, answered %v", killed.Load(),
				asked.Load(), answers)
			c.t.Log("beside: attempts " + c.one(`SELECT coalesce(string_agg(x, ', '), 'none') FROM (SELECT adapter_id || ' ' ||
				coalesce(outcome, '?') || ' ' || count(*) x FROM tg.code_attempts WHERE adapter_id <> 'mock-sms'
				GROUP BY adapter_id, outcome ORDER BY 1) q`))
		}
	}
}

// failedCalls logs what an adapter wrote about a call that failed or was refused, with its time. An adapter writes
// a line only for a request it has read: a connection or handshake that failed leaves none.
func (c *cluster) failedCalls(id, output string) {
	c.t.Helper()
	lines, failed := 0, 0
	for line := range strings.Lines(output) {
		var l struct {
			Time, Level, Msg, Capability, State, Outcome, Reason string
			Refused                                              bool
		}
		if json.Unmarshal([]byte(line), &l) != nil {
			failed++
			c.t.Logf("%s wrote: %s", id, strings.TrimSpace(line))
			continue
		}
		if l.Msg == "adapter listening" {
			continue
		}
		lines++
		if l.Level == "INFO" && (l.Msg == "send" && l.Outcome == "accepted" ||
			(l.Msg == "sim_swap" || l.Msg == "number") && l.State != "unavailable" || l.Msg == "callback" && !l.Refused) {
			continue
		}
		failed++
		c.t.Logf("%s %s %s: %s capability %q state %q outcome %q reason %q refused %v", id, l.Time, l.Level, l.Msg,
			l.Capability, l.State, l.Outcome, l.Reason, l.Refused)
	}
	c.t.Logf("%s: %d lines about calls, %d of them failed or refused", id, lines, failed)
}
