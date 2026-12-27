// Package policy is the rule table of architecture §5. It is pure: no database, no clock.
package policy

import (
	"slices"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

const (
	Continue = "" // possession still has to be proven
	Allow    = "allow"
	Review   = "manual_review"
	Deny     = "deny"
)

type Rules struct {
	Version         int
	Required        []string // sim_swap, network_number_mismatch
	UnknownOutcome  string
	MismatchOutcome string
	Methods         []string
	Countries       []string
}

type Input struct {
	Rules      Rules
	Signals    evidence.Signals
	SimPending bool // the SIM swap check has not been made yet, which is not the same as no result
	Proven     bool // possession of the number
	Remembered bool // a remembered detection is in force and this verification's own check gave no answer
}

type Outcome struct {
	Decision string
	Reasons  []string
}

// Evaluate returns the strictest outcome: deny > manual_review > allow. "allow" is only possible with proven
// possession, every required signal not_detected and nothing detected.
func Evaluate(in Input) Outcome {
	out := Outcome{Reasons: []string{}}
	rank := map[string]int{Continue: 0, Allow: 1, Review: 2, Deny: 3}
	worst := Continue
	raise := func(d string) {
		if rank[d] > rank[worst] {
			worst = d
		}
	}
	reason := func(r string) {
		if !slices.Contains(out.Reasons, r) {
			out.Reasons = append(out.Reasons, r)
		}
	}
	tenant := false
	if in.Remembered {
		reason("sim_swap_detected")
		raise(Deny)
	}
	for _, s := range []struct {
		name    string
		sig     evidence.Signal
		pending bool
	}{{"sim_swap", in.Signals.SimSwap, in.SimPending}, {"network_number_mismatch", in.Signals.Mismatch, false}} {
		if s.pending {
			continue
		}
		required := slices.Contains(in.Rules.Required, s.name)
		switch s.sig.State {
		case "not_detected":
		case "detected":
			reason(s.name + "_detected")
			if s.name == "sim_swap" {
				raise(Deny) // never configurable
			} else if in.Rules.MismatchOutcome == Deny {
				raise(Deny)
				tenant = true
			} else if in.Proven {
				raise(Review)
			}
		default: // unavailable, not_checked and anything unexpected are "no result"
			state := "not_checked"
			if s.sig.State == "unavailable" {
				state = "unavailable"
			}
			reason(s.name + "_" + state)
			if !required {
				continue
			}
			if in.Rules.UnknownOutcome == Deny {
				raise(Deny)
				tenant = true
			} else if in.Proven {
				raise(Review)
			}
		}
	}
	if tenant {
		reason("tenant_policy")
	}
	if worst == Continue && in.Proven && !in.SimPending {
		worst = Allow
	}
	if in.Proven && in.SimPending { // cannot happen in a correct flow; fail closed
		worst = Deny
	}
	out.Decision = worst
	return out
}
