package policy

import (
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

var states = []string{"not_detected", "detected", "unavailable", "not_checked", "", "garbage"}

// Exhaustive: whatever the tenant configures, a required check without a result and any detection never allow.
func TestAllowNeedsEveryRequiredResult(t *testing.T) {
	for _, sim := range states {
		for _, mm := range states {
			for _, required := range [][]string{{"sim_swap"}, {"sim_swap", "network_number_mismatch"}, {}} {
				for _, unknown := range []string{Review, Deny} {
					for _, mismatch := range []string{Review, Deny} {
						for _, proven := range []bool{true, false} {
							for _, remembered := range []bool{true, false} {
								in := Input{Rules: Rules{Required: required, UnknownOutcome: unknown, MismatchOutcome: mismatch},
									Signals: evidence.Signals{SimSwap: evidence.Signal{State: sim}, Mismatch: evidence.Signal{State: mm}},
									Proven:  proven, Remembered: remembered}
								d := Evaluate(in).Decision
								noResult := func(name, state string) bool {
									for _, r := range required {
										if r == name {
											return state != "not_detected" && state != "detected"
										}
									}
									return false
								}
								if d == Allow && (!proven || remembered || sim == "detected" || mm == "detected" ||
									noResult("sim_swap", sim) || noResult("network_number_mismatch", mm)) {
									t.Fatalf("allow for %+v", in)
								}
								if (sim == "detected" || remembered) && d != Deny {
									t.Fatalf("detection not denied: %+v", in)
								}
								if d == Review && !proven {
									t.Fatalf("review without possession: %+v", in)
								}
							}
						}
					}
				}
			}
		}
	}
}

func TestDefaults(t *testing.T) {
	r := Rules{Required: []string{"sim_swap"}, UnknownOutcome: Review, MismatchOutcome: Review}
	sig := func(a, b string) evidence.Signals {
		return evidence.Signals{SimSwap: evidence.Signal{State: a}, Mismatch: evidence.Signal{State: b}}
	}
	for _, c := range []struct {
		sim, mm string
		proven  bool
		want    string
	}{
		{"not_detected", "not_detected", true, Allow},
		{"not_detected", "unavailable", true, Allow},
		{"not_detected", "not_checked", true, Allow},
		{"not_detected", "detected", true, Review},
		{"not_detected", "detected", false, Continue},
		{"unavailable", "not_checked", true, Review},
		{"unavailable", "not_checked", false, Continue},
		{"not_checked", "not_checked", true, Review},
		{"detected", "not_checked", false, Deny},
	} {
		if got := Evaluate(Input{Rules: r, Signals: sig(c.sim, c.mm), Proven: c.proven}).Decision; got != c.want {
			t.Errorf("%s/%s proven=%v: %q want %q", c.sim, c.mm, c.proven, got, c.want)
		}
	}
}
