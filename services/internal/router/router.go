// Package router holds what one copy of the service knows about its adapters: how many calls each is carrying
// and whether its circuit is open. It is kept in memory, per adapter and capability, and there is no queue.
package router

import (
	"context"
	"sync"
	"time"
)

const (
	Slots     = 20               // calls of one capability an adapter carries at once
	threshold = 5                // failures in a run that open a circuit
	openFor   = 30 * time.Second // before the probe
)

// Outcome is what one call says about an adapter.
type Outcome int

const (
	Neutral Outcome = iota // says nothing: refused for load, cancelled, or a rejected send
	Success                // ends the run of failures
	Failure
)

// Subject says whom a failed call was about, so that one person cannot open a circuit for everybody: a failure
// that shares its verification or its number with an earlier one of the run does not count. Number is a keyed
// hash, never the number. OncePerTenant limits a tenant to one counted failure in a run.
type Subject struct {
	Tenant, Verification, Number string
	OncePerTenant                bool
}

// Unavailable is why no call may be made. Wait is how long until an open circuit is tried again.
type Unavailable struct {
	Open bool
	Wait time.Duration
}

func (u *Unavailable) Error() string {
	if u.Open {
		return "circuit open"
	}
	return "every slot is taken"
}

// Router is ready to use as its zero value. Set the fields before the first call only.
type Router struct {
	Share int              // the most of an adapter's slots one tenant holds, in percent; 0 means 50
	Now   func() time.Time // nil: time.Now

	mu    sync.Mutex
	lines map[[2]string]*line
}

type line struct {
	held      int
	byTenant  map[string]int
	openUntil time.Time // zero: closed
	trial     bool      // one real call is being let through

	counted                       int
	verifications, numbers, tries map[string]bool
}

func (l *line) reset() {
	l.counted, l.verifications, l.numbers, l.tries = 0, map[string]bool{}, map[string]bool{}, map[string]bool{}
}

// Call is a slot for one call. Report what came of it and Release the slot; Cancel a call that was never made.
type Call struct {
	r               *Router
	l               *line
	tenant          string
	trial           bool
	reported, freed bool
}

func (r *Router) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Router) share() int {
	percent := r.Share
	if percent <= 0 {
		percent = 50
	}
	return max(Slots*min(percent, 100)/100, 1)
}

// Acquire takes a slot, or says why there is none. When an open circuit's time is over, probe is asked first; only
// if it passes is the call the one that is let through.
func (r *Router) Acquire(ctx context.Context, adapter, capability, tenant string,
	probe func(context.Context) error) (*Call, error) {
	r.mu.Lock()
	if r.lines == nil {
		r.lines = map[[2]string]*line{}
	}
	l := r.lines[[2]string{adapter, capability}]
	if l == nil {
		l = &line{byTenant: map[string]int{}}
		l.reset()
		r.lines[[2]string{adapter, capability}] = l
	}
	open := !l.openUntil.IsZero()
	if open {
		if wait := l.openUntil.Sub(r.now()); wait > 0 || l.trial {
			r.mu.Unlock()
			return nil, &Unavailable{Open: true, Wait: max(wait, time.Second)}
		}
	}
	if l.held >= Slots || l.byTenant[tenant] >= r.share() {
		r.mu.Unlock()
		return nil, &Unavailable{}
	}
	l.held++
	l.byTenant[tenant]++
	l.trial = l.trial || open
	r.mu.Unlock()
	c := &Call{r: r, l: l, tenant: tenant, trial: open}
	if open && probe != nil {
		if err := probe(ctx); err != nil {
			c.Report(Failure, Subject{})
			c.Release()
			return nil, &Unavailable{Open: true, Wait: openFor}
		}
	}
	return c, nil
}

// Probe asks probe about an adapter whose circuit's time is over, and keeps the circuit open when it fails. It is
// for a caller that cannot wait for an answer where it takes its slot.
func (r *Router) Probe(ctx context.Context, adapter, capability string, probe func(context.Context) error) {
	r.mu.Lock()
	l := r.lines[[2]string{adapter, capability}]
	due := l != nil && !l.openUntil.IsZero() && !l.trial && !r.now().Before(l.openUntil)
	r.mu.Unlock()
	if due && probe != nil && probe(ctx) != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		l.openUntil = r.now().Add(openFor)
	}
}

// Report records what the call came to.
func (c *Call) Report(o Outcome, s Subject) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.reported {
		return
	}
	c.reported = true
	l := c.l
	switch {
	case c.trial:
		l.trial = false
		switch o {
		case Success:
			l.openUntil = time.Time{}
			l.reset()
		case Failure: // whatever it was about
			l.openUntil = c.r.now().Add(openFor)
		}
	case !l.openUntil.IsZero(): // a late answer to a call made before the circuit opened
	case o == Success:
		l.reset()
	case o == Failure:
		known := l.verifications[s.Verification] || l.numbers[s.Number] || s.OncePerTenant && l.tries[s.Tenant]
		if s.Verification != "" {
			l.verifications[s.Verification] = true
		}
		if s.Number != "" {
			l.numbers[s.Number] = true
		}
		if s.OncePerTenant {
			l.tries[s.Tenant] = true
		}
		if known {
			return
		}
		if l.counted++; l.counted >= threshold {
			l.openUntil = c.r.now().Add(openFor)
			l.reset()
		}
	}
}

// Release gives the slot back, once the call has really ended.
func (c *Call) Release() {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.freed {
		return
	}
	c.freed = true
	c.l.held--
	if c.l.byTenant[c.tenant]--; c.l.byTenant[c.tenant] == 0 {
		delete(c.l.byTenant, c.tenant)
	}
}

// Cancel gives back a call that was not made. It does nothing after Report or Release.
func (c *Call) Cancel() {
	c.r.mu.Lock()
	made := c.reported || c.freed
	if !made && c.trial {
		c.l.trial = false
	}
	c.reported = true
	c.r.mu.Unlock()
	if !made {
		c.Release()
	}
}
