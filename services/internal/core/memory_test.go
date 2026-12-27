// Tests of the remembered SIM swap rule (qaqc B-T1 to B-T9).
//
// Time: the schema and the service read only tg.clock(), which in a test database returns the row the test
// sets (see internal/testenv), so window boundaries are exact to the second.
package core_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

const (
	number = "+447700900700"
	window = 240 * time.Hour
	none   = "swapped=- undated=- observed=- until=-"
)

var t0 = testenv.Epoch

func env(t *testing.T) *testenv.Env {
	t.Parallel()
	return testenv.New(t)
}

// said is a SIM swap provider that answers exactly what the test says.
type said struct {
	state    string
	observed time.Time
	swapped  *time.Time
}

func (s said) ID() string          { return "mock-camara" }
func (s said) Environment() string { return "mock" }
func (s said) CheckSimSwap(context.Context, provider.SimSwapOp) provider.SimSwapResult {
	r := provider.SimSwapResult{State: s.state, Source: "mock-camara", Environment: "mock", ObservedAt: s.observed, SwappedAt: s.swapped}
	if s.state == "unavailable" {
		r.Reason = "timeout"
	}
	return r
}

func principal(e *testenv.Env, tenant int) core.Principal {
	k := e.Tenants[tenant].Keys[0]
	return core.Principal{KeyID: "test", TenantID: e.Tenants[tenant].TenantID, Scopes: k.Scopes, Audiences: k.Audiences}
}

// hear makes the standalone check with a scripted provider answer, then puts the simulation back.
func hear(e *testenv.Env, answer said, maxAge ...int) *core.SimSwapResponse {
	e.T.Helper()
	// these tests ask about one number far more often than the 10 checks an hour allow
	e.Exec("DELETE FROM tg.limit_events WHERE scope = 'number_simswap'")
	real := e.Svc.Providers.SimSwap
	defer func() { e.Svc.Providers.SimSwap = real }()
	e.Svc.Providers.SimSwap = answer
	req := core.SimSwapRequest{PhoneNumber: number, Purpose: "transaction"}
	if len(maxAge) > 0 {
		req.MaxAgeHours = &maxAge[0]
	}
	r, err := e.Svc.CheckSimSwap(e.T.Context(), principal(e, 0), req)
	if err != nil {
		e.T.Fatal(err)
	}
	return r
}

func detected(at time.Time, swapped ...time.Time) said {
	s := said{state: "detected", observed: at}
	if len(swapped) > 0 {
		s.swapped = &swapped[0]
	}
	return s
}

func clean(at time.Time) said { return said{state: "not_detected", observed: at} }

// memory is the stored state, as offsets from t0; no subscriber row is the same as nothing remembered.
func memory(e *testenv.Env) string {
	e.T.Helper()
	var swapped, undated, observed, until *time.Time
	rows, err := e.Admin.Query(e.T.Context(), `SELECT sim_swap_swapped_at, sim_swap_undated_since, sim_swap_observed_at,
		sim_swap_until FROM tg.subscribers`)
	if err != nil {
		e.T.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&swapped, &undated, &observed, &until); err != nil {
			e.T.Fatal(err)
		}
	}
	f := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.Sub(t0).String()
	}
	return fmt.Sprintf("swapped=%s undated=%s observed=%s until=%s", f(swapped), f(undated), f(observed), f(until))
}

func subscribers(e *testenv.Env) int {
	e.T.Helper()
	return testenv.One[int](e, "SELECT count(*) FROM tg.subscribers")
}

func forget(e *testenv.Env) { e.Exec("DELETE FROM tg.subscribers") }

func wantMemory(e *testenv.Env, want string) {
	e.T.Helper()
	if got := memory(e); got != want {
		e.T.Errorf("memory: %s\n  want: %s", got, want)
	}
}

// unanswered starts a verification whose own SIM swap check gets no answer, and returns its status.
func unanswered(e *testenv.Env) string {
	e.T.Helper()
	return e.Start(number, []string{"sms_otp"}, map[string]any{"demo_scenario": "sim_swap_unavailable"}).String("status")
}

func boundary(e *testenv.Env, until time.Time) {
	e.T.Helper()
	for _, c := range []struct {
		at   time.Duration
		want string
	}{{-time.Second, "denied"}, {0, "denied"}, {time.Second, "code_available"}} {
		e.Set(until.Add(c.at))
		if got := unanswered(e); got != c.want {
			e.T.Errorf("at window end %+v: %s, want %s", c.at, got, c.want)
		}
	}
}

func TestBT1_OtherTenantIsUnaffected(t *testing.T) {
	e := env(t)
	hear(e, detected(t0))
	if got := unanswered(e); got != "denied" {
		t.Errorf("own tenant: %s", got)
	}
	r := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Key: e.Tenants[1].Keys[0].Key,
		Body: testenv.StartBody(number, []string{"sms_otp"}, map[string]any{"demo_scenario": "sim_swap_unavailable"})})
	if r.String("status") != "code_available" {
		t.Errorf("other tenant: %s", r.Raw)
	}
}

func TestBT2_KnownSwapDateWindowBoundary(t *testing.T) {
	e := env(t)
	swap := t0.Add(-time.Hour)
	hear(e, detected(t0, swap))
	wantMemory(e, "swapped=-1h0m0s undated=- observed=0s until=239h0m0s")
	boundary(e, swap.Add(window))
}

func TestBT2_AlreadyExpiredSwapDateIsNotStored(t *testing.T) {
	e := env(t)
	r := hear(e, detected(t0, t0.Add(-window-time.Second)))
	if r.SimSwap.State != "detected" || r.RecommendedDecision != "deny" {
		t.Errorf("%+v", r)
	}
	wantMemory(e, none)
	if got := unanswered(e); got != "code_available" {
		t.Errorf("%s", got)
	}
}

func TestBT3_UndatedWindowBoundary(t *testing.T) {
	e := env(t)
	hear(e, detected(t0))
	wantMemory(e, "swapped=- undated=0s observed=0s until=240h0m0s")
	boundary(e, t0.Add(window))
}

func TestBT4_AnchorOfTheWindow(t *testing.T) {
	e := env(t)
	at := func(d time.Duration) time.Time { e.Set(t0.Add(d)); return t0.Add(d) }

	hear(e, detected(at(0)))
	hear(e, detected(at(10*time.Hour))) // an undated repeat does not extend
	wantMemory(e, "swapped=- undated=0s observed=10h0m0s until=240h0m0s")
	hear(e, detected(at(20*time.Hour), t0.Add(-100*time.Hour))) // the first date replaces the start, here earlier
	wantMemory(e, "swapped=-100h0m0s undated=- observed=20h0m0s until=140h0m0s")
	hear(e, detected(at(21*time.Hour), t0.Add(-150*time.Hour))) // an older date is ignored
	wantMemory(e, "swapped=-100h0m0s undated=- observed=21h0m0s until=140h0m0s")
	hear(e, detected(at(22*time.Hour), t0.Add(-10*time.Hour))) // a newer date extends
	wantMemory(e, "swapped=-10h0m0s undated=- observed=22h0m0s until=230h0m0s")
	hear(e, detected(at(23*time.Hour))) // and an undated one after it does not
	wantMemory(e, "swapped=-10h0m0s undated=- observed=23h0m0s until=230h0m0s")
	hear(e, detected(at(231*time.Hour))) // after the end a detection starts a new window
	wantMemory(e, "swapped=- undated=231h0m0s observed=231h0m0s until=471h0m0s")

	forget(e)
	hear(e, detected(at(0)))
	hear(e, detected(at(20*time.Hour), t0.Add(5*time.Hour))) // the first date replaces the start, here later
	wantMemory(e, "swapped=5h0m0s undated=- observed=20h0m0s until=245h0m0s")
}

func TestBT5_OnlyAFreshLaterFullWindowCleanAnswerClears(t *testing.T) {
	e := env(t)
	hear(e, detected(t0))
	remembered := "swapped=- undated=0s observed=0s until=240h0m0s"
	e.Set(t0.Add(10 * time.Second))
	for name, r := range map[string]*core.SimSwapResponse{
		"narrower":   hear(e, clean(e.Now()), 239),
		"equal time": hear(e, clean(t0)),
		"earlier":    hear(e, clean(t0.Add(-time.Second))),
		"no answer":  hear(e, said{state: "unavailable", observed: e.Now()}),
	} {
		if r.RecommendedDecision != "deny" {
			t.Errorf("%s: recommended %s", name, r.RecommendedDecision)
		}
	}
	wantMemory(e, remembered)
	if r := hear(e, clean(e.Now())); r.RecommendedDecision != "allow" {
		t.Errorf("clean: %+v", r)
	}
	wantMemory(e, none)
}

func TestBT6_ArrivalOrderDoesNotMatterAndTiesGoToDetection(t *testing.T) {
	e := env(t)
	s := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Second) }
	for _, c := range []struct {
		name   string
		events []said
		want   string
	}{
		{"detection, then clean", []said{detected(s(0)), clean(s(5))}, none},
		{"clean, then detection", []said{clean(s(0)), detected(s(5))}, "swapped=- undated=5s observed=5s until=240h0m5s"},
		{"tie", []said{detected(s(5)), clean(s(5))}, "swapped=- undated=5s observed=5s until=240h0m5s"},
		{"detection, clean, detection", []said{detected(s(0)), clean(s(5)), detected(s(10))}, "swapped=- undated=10s observed=10s until=240h0m10s"},
	} {
		for i, order := range permutations(c.events) {
			forget(e)
			e.Set(s(15))
			for _, ev := range order {
				hear(e, ev)
			}
			if got := memory(e); got != c.want {
				t.Errorf("%s, order %d:\n  got  %s\n  want %s", c.name, i, got, c.want)
			}
		}
	}
}

func permutations(in []said) [][]said {
	if len(in) <= 1 {
		return [][]said{in}
	}
	var out [][]said
	for i := range in {
		rest := append(append([]said{}, in[:i]...), in[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]said{in[i]}, p...))
		}
	}
	return out
}

// The memory applies before a send, before an automatic allow and before queueing, whether or not sim_swap is
// required. The stored signal keeps what the verification observed and nothing is sent or queued.
func TestBT7_AppliesAtSendAllowAndQueue(t *testing.T) {
	// clean answers that arrive after the detection and must not outrank it (B-T5's, here at each of these points)
	outranked := map[string]func(e *testenv.Env, detectedAt time.Time){
		"nothing after": func(*testenv.Env, time.Time) {},
		"narrower clean": func(e *testenv.Env, _ time.Time) {
			e.Advance(time.Second)
			hear(e, clean(e.Now()), 239)
		},
		"clean of the same time": func(e *testenv.Env, detectedAt time.Time) { hear(e, clean(detectedAt)) },
	}
	for _, required := range []string{"{sim_swap}", "{}"} {
		for after, answer := range outranked {
			t.Run("required="+required+"/"+after, func(t *testing.T) {
				e := env(t)
				e.Exec("UPDATE tg.policies SET required_signals = $1::text[]", required)
				check := func(vid, signal string) {
					t.Helper()
					r := e.Result(vid)
					got := r.Body["signals"].(map[string]any)["sim_swap"].(map[string]any)["state"]
					reasons := fmt.Sprint(r.Body["decision_reasons"])
					if r.String("status") != "denied" || r.String("decision") != "deny" || got != signal ||
						!strings.Contains(reasons, "sim_swap_detected") {
						t.Errorf("%s", r.Raw)
					}
				}
				start := func(extra map[string]any) string {
					return e.Start(number, []string{"sms_otp"}, extra).String("verification_id")
				}
				noAnswer := map[string]any{"demo_scenario": "sim_swap_unavailable"}
				later := func() {
					e.Advance(time.Second)
					at := e.Now()
					hear(e, detected(at))
					answer(e, at)
				}
				reset := func() {
					e.Advance(time.Minute)
					e.Exec("UPDATE tg.subscribers SET sim_swap_until=NULL, sim_swap_undated_since=NULL, sim_swap_observed_at=NULL, sim_swap_cleared_at=NULL")
				}

				atSend := start(nil) // clean at start, before the detection
				later()
				e.SendCode(atSend, "sms")
				check(atSend, "not_detected")
				if e.Code(atSend) != "" {
					t.Error("a code was sent")
				}

				reset()
				atSendNoAnswer := start(noAnswer) // no answer of its own, then the number is remembered
				later()
				e.SendCode(atSendNoAnswer, "sms")
				check(atSendNoAnswer, "unavailable")
				if e.Code(atSendNoAnswer) != "" {
					t.Error("a code was sent")
				}

				reset()
				atAllow := start(nil)
				e.SendCode(atAllow, "sms")
				code := e.Code(atAllow)
				later()
				e.Submit(atAllow, code)
				check(atAllow, "not_detected")

				reset()
				atQueue := start(noAnswer)
				e.SendCode(atQueue, "sms")
				code = e.Code(atQueue)
				later()
				e.Submit(atQueue, code)
				check(atQueue, "unavailable")

				// the network path: no answer at start, and the number already remembered
				byNetwork := e.Start(number, []string{"number_verification"}, map[string]any{
					"demo_scenario": "sim_swap_unavailable", "network_authorization": "mock-network-authorization"})
				check(byNetwork.String("verification_id"), "unavailable")
				if n := testenv.One[int](e, "SELECT count(*) FROM tg.review_cases"); n != 0 {
					t.Errorf("%d cases queued", n)
				}
			})
		}
	}
}

func TestBT8_PurgeTimes(t *testing.T) {
	e := env(t)
	sweep := func(at time.Time) {
		t.Helper()
		e.Set(at)
		if err := e.Svc.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	hear(e, detected(t0))
	sweep(t0.Add(window)) // the window's last instant: still in force
	wantMemory(e, "swapped=- undated=0s observed=0s until=240h0m0s")
	sweep(t0.Add(window + time.Second))
	wantMemory(e, none)
	if n := subscribers(e); n != 0 { // unused for more than 25 h as well: the whole row goes
		t.Errorf("%d subscribers", n)
	}

	e.Set(t0)
	hear(e, clean(t0))
	cleared := func() int {
		return testenv.One[int](e, "SELECT count(*) FROM tg.subscribers WHERE sim_swap_cleared_at IS NOT NULL")
	}
	sweep(t0.Add(time.Hour))
	if cleared() != 1 {
		t.Error("clean time erased before 1 h")
	}
	sweep(t0.Add(time.Hour + time.Second))
	if cleared() != 0 {
		t.Error("clean time kept after 1 h")
	}
	sweep(t0.Add(25 * time.Hour))
	if subscribers(e) != 1 {
		t.Error("subscriber purged early")
	}
	sweep(t0.Add(25*time.Hour + time.Second))
	if subscribers(e) != 0 {
		t.Error("subscriber kept")
	}
}

func TestBT9_StaleAnswerWritesNothing(t *testing.T) {
	e := env(t)
	stale := func(r *core.SimSwapResponse) {
		t.Helper()
		if r.SimSwap.State != "unavailable" || r.SimSwap.Reason != "stale_response" || r.RecommendedDecision != "deny" {
			t.Errorf("%+v", r)
		}
	}
	stale(hear(e, detected(t0.Add(-31*time.Second))))
	stale(hear(e, clean(t0.Add(-31*time.Second))))
	wantMemory(e, none)
	if r := hear(e, detected(t0.Add(-30*time.Second))); r.SimSwap.State != "detected" {
		t.Errorf("30 s old: %+v", r)
	}
	before := memory(e)
	e.Set(t0.Add(time.Minute))
	stale(hear(e, clean(t0.Add(29*time.Second)))) // later than the detection, but 31 s old on arrival
	wantMemory(e, before)

	// the same with the service restarted before the next check: nothing of the stale answer was held in the process
	for _, remembered := range []bool{true, false} {
		forget(e)
		e.Set(t0)
		if remembered {
			hear(e, detected(t0))
		}
		e.Set(t0.Add(time.Minute))
		was := memory(e)
		stale(hear(e, detected(t0.Add(29*time.Second))))
		stale(hear(e, clean(t0.Add(29*time.Second))))
		e.Restart()
		wantMemory(e, was)
		if remembered {
			if r := hear(e, said{state: "unavailable", observed: e.Now()}); r.RecommendedDecision != "deny" {
				t.Errorf("no answer after the restart: %+v", r)
			}
		}
		if r := hear(e, clean(t0.Add(-time.Second))); r.SimSwap.State != "unavailable" || r.RecommendedDecision != "deny" {
			t.Errorf("remembered %v, another stale answer: %+v", remembered, r)
		}
		wantMemory(e, was)
		// only a fresh answer, later than the detection, clears it
		if r := hear(e, clean(t0.Add(time.Minute))); r.RecommendedDecision != "allow" {
			t.Errorf("remembered %v, a fresh later clean answer: %+v", remembered, r)
		}
		wantMemory(e, none)
	}

	// an idempotent replay writes nothing
	forget(e)
	q := testenv.Request{Method: "POST", Path: "/v1/sim-swap/check", Idem: "replay_key_000001",
		Body: map[string]any{"phone_number": "+447700900205", "purpose": "login"}}
	first := e.Do(q)
	forget(e)
	again := e.Do(q)
	if string(first.Raw) != string(again.Raw) || again.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("%s / %s", first.Raw, again.Raw)
	}
	wantMemory(e, none)
	if subscribers(e) != 0 {
		t.Error("the replay wrote a row")
	}
}

// The numbers of the simulated operator drive the standalone check without any scenario.
func TestSimulatedOperatorNumbers(t *testing.T) {
	e := env(t)
	for n, want := range map[int][3]string{
		200: {"detected", "", "deny"}, 299: {"detected", "", "deny"}, 300: {"detected", "", "deny"},
		400: {"unavailable", "timeout", "deny"}, 500: {"unavailable", "stale_response", "deny"},
		600: {"unavailable", "insufficient_history", "deny"}, 100: {"not_detected", "", "allow"},
	} {
		r := e.Do(testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
			Body: map[string]any{"phone_number": fmt.Sprintf("+447700900%03d", n), "purpose": "login"}})
		sig, _ := r.Body["sim_swap"].(map[string]any)
		reason, _ := sig["reason"].(string)
		if got := [3]string{fmt.Sprint(sig["state"]), reason, r.String("recommended_decision")}; got != want {
			t.Errorf("%03d: %v", n, got)
		}
	}
	// 9002xx carries a swap date one hour before the check, 9003xx none
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.subscribers WHERE sim_swap_swapped_at = $1", t0.Add(-time.Hour)); n != 2 {
		t.Errorf("%d dated", n)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.subscribers WHERE sim_swap_undated_since = $1", t0); n != 1 {
		t.Errorf("%d undated", n)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.audit_events WHERE action = 'sim_swap.check'"); n != 7 {
		t.Errorf("%d audit rows", n)
	}
}
