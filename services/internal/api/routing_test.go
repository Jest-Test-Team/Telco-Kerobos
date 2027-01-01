package api_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// nothing is everything a send that was never made may leave behind.
func nothing(e *testenv.Env) [3]int {
	return [3]int{testenv.One[int](e, "SELECT count(*) FROM tg.code_sends"),
		testenv.One[int](e, "SELECT count(*) FROM tg.spend WHERE tenant_id <> '-'"),
		testenv.One[int](e, "SELECT count(*) FROM tg.limit_events WHERE scope NOT LIKE 'start%' AND tenant_id <> '-'")}
}

// An open circuit is skipped before anything is reserved, says when it will be tried, and closes on the first
// call that works.
func TestOpenCircuitReservesNothing(t *testing.T) {
	e := env(t)
	broken := &sender{provider.Ambiguous}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{broken}
	for n := 1; n <= 5; n++ {
		want(t, sendNew(e, n, someone(n)), 200)
	}
	a := someone(6)
	vid := open(e, 6, a)
	before := nothing(e)
	r := sendAs(e, vid, a)
	want(t, r, 503, "code", "provider_unavailable")
	if got := r.Header.Get("Retry-After"); got != "30" || r.Body["retry_after_seconds"] != float64(30) {
		t.Error("Retry-After", got, string(r.Raw))
	}
	e.Advance(10 * time.Second)
	if got := sendAs(e, vid, a).Header.Get("Retry-After"); got != "20" {
		t.Error("Retry-After", got)
	}
	if after := nothing(e); after != before {
		t.Error("something was kept:", before, after)
	}
	e.Advance(20 * time.Second)
	broken.outcome = provider.Accepted
	want(t, sendAs(e, vid, a), 200, "status", "code_sent")
	broken.outcome = provider.Ambiguous
	for n := 7; n <= 10; n++ {
		want(t, sendNew(e, n, someone(n)), 200)
	}
	broken.outcome = provider.Accepted
	want(t, sendNew(e, 11, someone(11)), 200)
}

// A full adapter is passed over for the next one; with no other, nothing is reserved.
func TestFullAdapter(t *testing.T) {
	e := env(t)
	full := &counted{CodeSender: &sender{provider.Accepted}}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{full}
	for _, tenant := range []string{"x", "y"} {
		for range 10 {
			if _, err := e.Svc.Router.Acquire(context.Background(), "mock-second", "code_delivery:sms", tenant, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	a := someone(1)
	vid := open(e, 1, a)
	before := nothing(e)
	r := sendAs(e, vid, a)
	want(t, r, 503, "code", "provider_unavailable")
	if r.Header.Get("Retry-After") != "5" || full.asked != 0 || nothing(e) != before {
		t.Error(r.Header.Get("Retry-After"), full.asked, before, nothing(e))
	}
}

// A tenant's list names who may carry its codes. An empty list allows every configured adapter.
func TestTenantAdapterList(t *testing.T) {
	e := env(t)
	first := &counted{CodeSender: e.Svc.Providers.Senders["sms"][0]}
	second := &counted{CodeSender: &sender{provider.Accepted}}
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{first, second}
	want(t, sendNew(e, 1, someone(1)), 200)
	e.Exec("UPDATE tg.tenants SET send_adapters='{mock-second}'")
	want(t, sendNew(e, 2, someone(2)), 200)
	if first.asked != 1 || second.asked != 1 {
		t.Fatal(first.asked, second.asked)
	}
	if got := testenv.One[string](e, "SELECT string_agg(adapter_id, ',' ORDER BY created_at, adapter_id) FROM tg.code_sends"); got !=
		"mock-second,mock-sms" && got != "mock-sms,mock-second" {
		t.Error(got)
	}
	e.Exec("UPDATE tg.tenants SET send_adapters='{mock-elsewhere}'")
	a := someone(3)
	vid := open(e, 3, a)
	before := nothing(e)
	want(t, sendAs(e, vid, a), 503, "code", "provider_unavailable")
	if first.asked != 1 || second.asked != 1 || nothing(e) != before {
		t.Error("a provider outside the list was used")
	}
}

type dead struct{ provider.SimSwapChecker }

func (dead) CheckSimSwap(context.Context, provider.SimSwapOp) provider.SimSwapResult {
	return provider.SimSwapResult{State: "unavailable", Reason: "provider_error", Source: "mock-camara", Environment: "mock"}
}

// One tenant cannot open the SIM swap circuit through the check route; verifications of different people can.
func TestSimSwapCircuit(t *testing.T) {
	e := env(t)
	e.Svc.Providers.SimSwap = dead{e.Svc.Providers.SimSwap}
	reason := func(r testenv.Response) any {
		signal, _ := r.Body["sim_swap"].(map[string]any)
		return signal["reason"]
	}
	check := func(n int) testenv.Response {
		return e.Do(testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
			Body: map[string]any{"phone_number": testenv.Number(200 + n), "purpose": "transaction"}})
	}
	for n := range 8 {
		if r := check(n); r.Status != 200 || reason(r) != "provider_error" {
			t.Fatal(n, string(r.Raw))
		}
	}
	for n := 1; n <= 4; n++ {
		open(e, n, someone(n))
	}
	if r := check(20); reason(r) != "circuit_open" {
		t.Error("the check route counts once, verifications four more times:", string(r.Raw))
	}
}

// Simulated failures that a demo_scenario asks for open nothing for anybody else.
func TestScenariosOpenNoCircuit(t *testing.T) {
	e := env(t)
	for n := 1; n <= 8; n++ {
		r := e.Start(testenv.Number(n), []string{"sms_otp"}, map[string]any{"demo_scenario": "sim_swap_unavailable",
			"initiator_ref": fmt.Sprint("usr_", n)})
		want(t, r, 201)
	}
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
		Body: map[string]any{"phone_number": testenv.Number(300), "purpose": "transaction"}}), 200)
	v := e.Verified(testenv.Number(101))
	if v == "" {
		t.Fatal("not verified")
	}
}
