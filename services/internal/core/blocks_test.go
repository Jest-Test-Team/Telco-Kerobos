package core

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Equal waits, as they are reported in whole seconds, go to the first scope of the contract's list.
func TestEqualWaitsFollowTheScopeList(t *testing.T) {
	order := []string{"tenant", "global", "number", "source", "ip", "destination", "code_checks"}
	for i, first := range order {
		for _, second := range order[i+1:] {
			for _, b := range []blocks{{{first, time.Minute}, {second, time.Minute}},
				{{second, time.Minute}, {first, time.Minute - time.Millisecond}}} {
				var p *Problem
				if !errors.As(b.err(), &p) || p.LimitScope != first || p.RetryAfter != 60 {
					t.Errorf("%v: %+v", b, p)
				}
			}
			var p *Problem
			if !errors.As(refuse(context.Background(), blocks{{first, time.Second}, {second, time.Minute}}), &p) || p.LimitScope != second {
				t.Errorf("the longer wait of %s lost: %+v", second, p)
			}
		}
	}
}
