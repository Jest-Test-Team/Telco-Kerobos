//go:build load

package processes_test

// The load run and the timing comparison of T07, started by scripts/load.sh.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func init() {
	buildTags = "demo"
	// enough tenants that neither a tenant's request rate nor a number's hourly limit is what gets measured
	tenantNames = []string{"load-a", "load-b", "load-c", "load-d", "load-e", "load-f", "load-g", "load-h"}
}

// roomy raises what a load from a handful of test numbers would otherwise trip, and nothing else.
const roomy = `UPDATE tg.budgets SET country_share_percent = 100,
	daily_cap_minor = CASE WHEN budget_id = '*' THEN 100000000000 ELSE 1000000000 END;
	UPDATE tg.tenants SET velocity_min_sends = 1000000, velocity_rise_floor = 1000000`

type measured struct {
	mu     sync.Mutex
	ms     map[string][]float64
	errors map[string]int
}

func (m *measured) add(op string, took time.Duration, problem string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ms[op] = append(m.ms[op], float64(took.Microseconds())/1000)
	if problem != "" {
		m.errors[op+": "+problem]++
	}
}

func percentile(ms []float64, p int) float64 {
	s := slices.Clone(ms)
	slices.Sort(s)
	return s[min(len(s)*p/100, len(s)-1)]
}

var client = &http.Client{Timeout: 30 * time.Second,
	Transport: &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 256}}

func idempotencyKey() string { b := make([]byte, 16); rand.Read(b); return fmt.Sprintf("load_%x", b) }

func (m *measured) post(op, url, key, binding string, body any, status int) (map[string]any, bool) {
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey())
	if binding != "" {
		req.Header.Set("TG-Session-Binding", binding)
	}
	start := time.Now()
	res, err := client.Do(req)
	if err != nil {
		m.add(op, time.Since(start), "no answer")
		return nil, false
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	took := time.Since(start)
	out := map[string]any{}
	if err != nil || json.Unmarshal(answer, &out) != nil {
		m.add(op, took, "unreadable answer")
		return nil, false
	}
	if res.StatusCode != status {
		m.add(op, took, fmt.Sprint(res.StatusCode, " ", out["code"], " ", out["limit_scope"]))
		return nil, false
	}
	m.add(op, took, "")
	return out, true
}

// TestLoad offers TG_LOAD_RATE verification operations a second to two service processes for TG_LOAD_DURATION. A
// verification is four operations: start, send a code, submit it, issue evidence. Starts keep their pace whether
// or not earlier ones have finished.
func TestLoad(t *testing.T) {
	duration, err := time.ParseDuration(os.Getenv("TG_LOAD_DURATION"))
	if err != nil {
		t.Skip("run scripts/load.sh")
	}
	rate, err := strconv.Atoi(os.Getenv("TG_LOAD_RATE"))
	if err != nil || rate < 4 {
		t.Fatal("TG_LOAD_RATE")
	}
	// TG_LOAD_FAULTY: every adapter is a process of its own, and one more tenant's sends go to a slow one and one that
	// keeps being killed. The measured traffic uses neither, and is spread over the same tenants as without it.
	faulty := os.Getenv("TG_LOAD_FAULTY") != ""
	measuredTenants := len(tenantNames)
	if faulty {
		tenantNames = append(slices.Clip(tenantNames), besideTenant)
	}
	c := newCluster(t)
	c.exec(roomy)
	var beside func() (stop func())
	if faulty {
		beside = c.faultyAdapters()
	}
	// two addresses, so that the requests arrive from two caller addresses
	first := c.start("")
	raw, err := os.ReadFile(c.config)
	if err != nil {
		t.Fatal(err)
	}
	c.config += ".v6"
	if err := os.WriteFile(c.config, []byte(strings.Replace(string(raw), "listen: 127.0.0.1:0", "listen: '[::1]:0'", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	urls := []string{first.URL, c.start("").URL}

	m := &measured{ms: map[string][]float64{}, errors: map[string]int{}}
	flow := func(n int) {
		url, key := urls[n%2], c.tenants[n%measuredTenants].Keys[0].Key
		// drama numbers the simulated operator has nothing special to say about: 000-199 and 700-999
		i := n / measuredTenants % 500
		if i >= 200 {
			i += 500
		}
		binding := testenv.Binding(fmt.Sprint("load-", n))
		ip := fmt.Sprintf("2001:db8:%x:%x::1", n>>16, n&0xffff)
		v, ok := m.post("start", url+"/v1/verifications", key, "", testenv.StartBody(testenv.Number(i), []string{"sms_otp"},
			map[string]any{"initiator_ref": fmt.Sprint("usr_", n), "session_binding": binding, "end_user_ip": ip}), 201)
		if !ok {
			return
		}
		vid := v["verification_id"].(string)
		path := url + "/v1/verifications/" + vid
		if _, ok := m.post("send code", path+"/code", key, binding, map[string]any{"channel": "sms"}, 200); !ok {
			return
		}
		var code string // read straight from the simulated inbox: not an operation of the run
		if err := c.admin.QueryRow(context.Background(), `SELECT code FROM mock.demo_messages WHERE verification_id=$1
			ORDER BY sent_at DESC LIMIT 1`, vid).Scan(&code); err != nil {
			m.add("submit code", 0, "no message")
			return
		}
		if r, ok := m.post("submit code", path+"/otp", key, binding, map[string]any{"code": code, "end_user_ip": ip}, 200); !ok {
			var row string // what the database held, for the report of an unexpected refusal
			if err := c.admin.QueryRow(context.Background(), `SELECT format('now %s; verification %s; sends %s', tg.clock(),
				(SELECT status FROM tg.verifications WHERE verification_id=$1),
				(SELECT string_agg(format('%s %s created %s expires %s superseded %s consumed %s wrong %s', adapter_id, state,
				 created_at, code_expires_at, superseded_at, consumed_at, failed_attempts), ' | ') FROM tg.code_sends
				 WHERE verification_id=$1))`, vid).Scan(&row); err == nil {
				t.Log("refused submit: " + row)
			}
			return
		} else if r["status"] != "verified" {
			m.add("submit code", 0, fmt.Sprint("status ", r["status"]))
			// what the database holds behind the decision: names and times only, no number and no code
			var row string
			if err := c.admin.QueryRow(context.Background(), `SELECT format('asked %s; verification created %s status %s; sim_swap %s reason %s observed %s; network mismatch %s; decision reasons %s',
				tg.clock(), created_at, status, sim_swap_state, signals->'sim_swap'->>'reason', signals->'sim_swap'->>'observed_at',
				signals->'network_number_mismatch'->>'state', decision_reasons) FROM tg.verifications WHERE verification_id=$1`,
				vid).Scan(&row); err != nil {
				row = "not read: " + err.Error()
			}
			t.Logf("status %v: %s", r["status"], row)
			return
		}
		m.post("issue evidence", path+"/evidence", key, "", map[string]any{"nonce": testenv.Nonce, "transaction": testenv.Txn()}, 201)
	}
	flows := int(duration.Seconds() * float64(rate) / 4)
	every := duration / time.Duration(flows)
	var wg sync.WaitGroup
	stopBeside := func() {}
	if faulty {
		besideURLs = urls
		stopBeside = beside()
	}
	began := time.Now()
	for n := range flows {
		time.Sleep(time.Until(began.Add(time.Duration(n) * every)))
		wg.Go(func() { flow(n) })
		if n > 0 && n%(flows/10+1) == 0 {
			t.Logf("%v: %d of %d verifications started", time.Since(began).Round(time.Second), n, flows)
		}
	}
	wg.Wait()
	took := time.Since(began)
	stopBeside() // the counts below are read with nothing in flight

	var all []float64
	failed := 0
	for _, op := range []string{"start", "send code", "submit code", "issue evidence"} {
		ms := m.ms[op]
		all = append(all, ms...)
		if len(ms) > 0 {
			t.Logf("%-15s %6d requests  p50 %7.1f ms  p95 %7.1f ms  max %8.1f ms", op, len(ms), percentile(ms, 50), percentile(ms, 95), percentile(ms, 100))
		}
	}
	for what, n := range m.errors {
		failed += n
		t.Logf("error %s: %d", what, n)
	}
	t.Logf("offered %d/s for %v; all %d requests done in %v (%.1f/s)  p50 %.1f ms  p95 %.1f ms  errors %d (%.2f%%)", rate, duration,
		len(all), took.Round(time.Millisecond), float64(len(all))/took.Seconds(), percentile(all, 50), percentile(all, 95),
		failed, 100*float64(failed)/float64(len(all)))
	ledger := c.one(`SELECT format('verifications %s, accepted sends %s, messages sent %s, spent %s, reserved %s, evidence %s, keys in progress %s',
		(SELECT count(*) FROM tg.verifications), (SELECT count(*) FROM tg.code_sends WHERE state='accepted'),
		(SELECT count(DISTINCT verification_id) FROM tg.code_sends WHERE state <> 'not_sent'),
		(SELECT coalesce(sum(amount_minor),0) FROM tg.spend WHERE state='spent'),
		(SELECT coalesce(sum(amount_minor),0) FROM tg.spend WHERE state='reserved'),
		(SELECT count(*) FROM tg.evidence_issues), (SELECT count(*) FROM tg.idempotency WHERE state='in_progress'))`)
	t.Log(ledger)
	if n := c.one(`SELECT count(*)::text FROM (SELECT verification_id FROM tg.code_sends WHERE state <> 'not_sent'
		GROUP BY verification_id HAVING count(*) > 1) x`); n != "0" {
		t.Errorf("%s verifications had more than the one send asked for", n)
	}
	// the gate of the threat model's load target
	if p := percentile(all, 95); p > 500 {
		t.Errorf("p95 %.1f ms is over 500 ms", p)
	}
	if failed*100 >= len(all) {
		t.Errorf("errors are %d of %d, 1%% or more", failed, len(all))
	}
}

// TestTiming compares a number TelcoGuard knows with one it does not: 1,000 samples each, interleaved, p95 within
// 20 ms. One process, controlled clock, moved a day on between rounds so that no limit is met.
func TestTiming(t *testing.T) {
	if os.Getenv("TG_TIMING") == "" {
		t.Skip("run scripts/load.sh timing")
	}
	e := testenv.New(t)
	e.Svc.Rates = core.Rates{Tenant: core.Rate{PerSecond: 100000, Burst: 100000}, Caller: core.Rate{PerSecond: 100000, Burst: 100000}}
	e.Exec(roomy)
	const rounds, each = 10, 100
	times := map[string]map[bool][]float64{"start": {}, "send code": {}}
	sample := func(number, n int, known, keep bool) {
		a := fmt.Sprint("t-", n)
		extra := map[string]any{"initiator_ref": a, "session_binding": testenv.Binding(a),
			"end_user_ip": fmt.Sprintf("2001:db8:%x:%x::1", n>>16, n&0xffff)}
		timed := func(op string, q testenv.Request, status int) testenv.Response {
			began := time.Now()
			r := e.Do(q)
			if r.Status != status {
				t.Fatalf("%s: %d %s", op, r.Status, r.Raw)
			}
			if keep {
				times[op][known] = append(times[op][known], float64(time.Since(began).Microseconds())/1000)
			}
			return r
		}
		v := timed("start", testenv.Request{Method: "POST", Path: "/v1/verifications",
			Body: testenv.StartBody(testenv.Number(number), []string{"sms_otp"}, extra)}, 201)
		timed("send code", testenv.Request{Method: "POST", Path: "/v1/verifications/" + v.String("verification_id") + "/code",
			Binding: testenv.Binding(a), Body: map[string]any{"channel": "sms"}}, 200)
	}
	n := 0
	for i := range each { // the known numbers get their past
		sample(i, n, true, false)
		n++
	}
	known := testenv.One[[]string](e, "SELECT array_agg(subscriber_id::text) FROM tg.subscribers")
	for range rounds {
		e.Advance(25 * time.Hour)
		e.Exec("DELETE FROM tg.subscriber_lookups WHERE NOT subscriber_id::text = ANY($1)", known)
		for i := range each {
			// alternate which goes first
			for j := range 2 {
				isKnown := (i+j)%2 == 0
				number := i
				if !isKnown {
					number = 700 + i
				}
				sample(number, n, isKnown, true)
				n++
			}
		}
	}
	for _, op := range []string{"start", "send code"} {
		k, u := percentile(times[op][true], 95), percentile(times[op][false], 95)
		t.Logf("%-10s known: %d samples p50 %.1f p95 %.1f ms; unknown: %d samples p50 %.1f p95 %.1f ms; p95 difference %.1f ms",
			op, len(times[op][true]), percentile(times[op][true], 50), k, len(times[op][false]), percentile(times[op][false], 50), u, max(k-u, u-k))
		if max(k-u, u-k) > 20 {
			t.Errorf("%s: p95 differs by more than 20 ms", op)
		}
	}
}
