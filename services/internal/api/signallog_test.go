package api_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

type silent struct{ provider.NetworkVerifier }

func (silent) VerifyNumber(context.Context, provider.NetworkOp) provider.NetworkResult {
	return provider.NetworkResult{Result: "unavailable", Reason: "timeout", Source: "mock-camara", Environment: "mock"}
}

func lines(e *testenv.Env, msg, capability string) (n int) {
	for line := range strings.Lines(e.Logs.String()) {
		if strings.Contains(line, `"msg":"`+msg+`"`) && strings.Contains(line, `"adapter":"mock-camara"`) &&
			strings.Contains(line, `"capability":"`+capability+`"`) {
			n++
		}
	}
	return n
}

// noNumber fails if any line that was logged holds one of the numbers.
func noNumber(t *testing.T, e *testenv.Env, numbers []string) {
	t.Helper()
	for _, number := range numbers {
		if strings.Contains(e.Logs.String(), strings.TrimPrefix(number, "+")) {
			t.Error("a number was logged")
		}
	}
}

// A signal call that was made and failed leaves a line, and so does a circuit that opens or closes. A failure that
// was asked for, and a call that was not made, leave none. No line holds a number.
func TestSignalFailuresAreLogged(t *testing.T) {
	e := env(t)
	const capability = "sim_swap"
	real := e.Svc.Providers.SimSwap
	e.Svc.Providers.SimSwap = dead{real}
	var numbers []string
	begin := func(n int, extra map[string]any) {
		t.Helper()
		numbers = append(numbers, phone(n))
		fields := map[string]any{"initiator_ref": fmt.Sprint("usr_", n),
			"session_binding": testenv.Binding(fmt.Sprint("browser-", n)), "end_user_ip": someone(n).ip}
		for k, v := range extra {
			fields[k] = v
		}
		want(t, e.Start(phone(n), sms, fields), 201)
	}
	count := func(failed, opened, closed int) {
		t.Helper()
		got := [3]int{lines(e, "signal call failed", capability), lines(e, "circuit opened", capability),
			lines(e, "circuit closed", capability)}
		if got != [3]int{failed, opened, closed} {
			t.Fatal("failed, opened, closed:", got, "want", failed, opened, closed)
		}
	}
	begin(1, map[string]any{"demo_scenario": "sim_swap_unavailable"})
	count(0, 0, 0)
	for n := 2; n <= 6; n++ {
		begin(n, nil)
	}
	count(5, 1, 0)
	begin(7, nil) // the circuit is open: no call is made
	count(5, 1, 0)
	e.Advance(30 * time.Second)
	e.Svc.Providers.SimSwap = real
	begin(8, nil)
	count(5, 1, 1)

	for _, tenant := range []string{"x", "y"} { // every slot taken: no call is made
		for range 10 {
			if _, err := e.Svc.Router.Acquire(context.Background(), "mock-camara", capability, tenant, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	begin(9, nil)
	count(5, 1, 1)

	e.Svc.Providers.Network = silent{e.Svc.Providers.Network}
	numbers = append(numbers, phone(10))
	want(t, e.Start(phone(10), []string{"number_verification", "sms_otp"}, map[string]any{"initiator_ref": "usr_10",
		"session_binding": testenv.Binding("browser-10"), "network_authorization": "mock-network-authorization"}), 201)
	if n := lines(e, "signal call failed", "network_verification"); n != 1 {
		t.Fatal(n, "lines for the number check")
	}
	noNumber(t, e, numbers)
}
