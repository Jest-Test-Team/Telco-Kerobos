package mock

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Operator is the fake mobile network behind CAMARA Number Verification and SIM Swap. Its answer is chosen by
// the number, and a SIM swap demo_scenario overrides that for one verification:
//
//	+4477009002xx swapped one hour before the check      +4477009005xx answer is stale (60 s old)
//	+4477009003xx swapped, date unknown                  +4477009006xx history shorter than asked
//	+4477009004xx no answer (timeout)                    every other number: not swapped
type Operator struct {
	Now func() time.Time // the operator's own clock
}

var errTimeout = errors.New("operator did not answer")

type simAnswer struct {
	swapped    bool
	latest     *time.Time
	history    int // hours the operator holds
	observedAt time.Time
}

func (o *Operator) sim(number, script string, window int) (simAnswer, error) {
	now := o.Now()
	a := simAnswer{history: 2400, observedAt: now}
	kind := ""
	switch script {
	case "sim_swap_detected", "denied":
		kind = "2"
	case "sim_swap_unavailable", "manual_review", "review_missing_signals", "review_expires_quickly", "review_queue_full":
		kind = "4"
	case "sim_swap_insufficient_history":
		kind = "6"
	default:
		if rest, ok := strings.CutPrefix(number, "+447700900"); ok && len(rest) == 3 {
			kind = rest[:1]
		}
	}
	switch kind {
	case "2":
		at := now.Add(-time.Hour)
		a.swapped, a.latest = true, &at
	case "3":
		a.swapped = true
	case "4":
		return a, errTimeout
	case "5":
		a.observedAt = now.Add(-time.Minute)
	case "6":
		a.history = min(24, window-1)
	}
	return a, nil
}

// Camara adapts the operator to the provider interfaces.
type Camara struct {
	Name     string
	Operator *Operator
}

func (c *Camara) ID() string          { return c.Name }
func (c *Camara) Environment() string { return "mock" }

func (c *Camara) CheckSimSwap(ctx context.Context, op provider.SimSwapOp) provider.SimSwapResult {
	r := provider.SimSwapResult{Source: c.Name, Environment: "mock"}
	// CAMARA check returns only "swapped"; retrieve-date also tells how much history the operator holds.
	a, err := c.Operator.sim(op.Number, op.Script, op.WindowHours)
	r.ObservedAt = a.observedAt
	switch {
	case err != nil || ctx.Err() != nil:
		r.State, r.Reason = "unavailable", "timeout"
	case a.swapped:
		r.State, r.SwappedAt = "detected", a.latest
	case a.history < op.WindowHours:
		r.State, r.Reason = "unavailable", "insufficient_history"
	default:
		r.State = "not_detected"
	}
	return r
}

func (c *Camara) VerifyNumber(ctx context.Context, op provider.NetworkOp) provider.NetworkResult {
	r := provider.NetworkResult{Source: c.Name, Environment: "mock", ObservedAt: c.Operator.Now()}
	switch op.Script {
	case "network_confirms":
		r.Result = "confirmed"
	case "network_not_confirmed":
		r.Result = "not_confirmed"
	case "network_unavailable", "review_missing_signals":
		r.Result, r.Reason = "unavailable", "timeout"
	case "unsupported_connection":
		r.Result, r.Reason = "not_checked", "unsupported_connection"
	default:
		if op.Authorization == Authorization {
			r.Result = "confirmed"
		} else {
			r.Result, r.Reason = "not_checked", "no_network_authorization"
		}
	}
	if ctx.Err() != nil {
		r.Result, r.Reason = "unavailable", "timeout"
	}
	return r
}
