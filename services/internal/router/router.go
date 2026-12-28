// Package router holds what one copy of the service knows about its adapters: how many calls each is carrying
// and whether its circuit is open. It is kept in memory, per adapter and capability, and there is no queue.
package router

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	Slots     = 20               // calls of one capability an adapter carries at once
	threshold = 5                // failures in a run that open a circuit
	openFor   = 30 * time.Second // before the probe
	probeGood = 2 * time.Second  // how long a probe that passed lets the one call be taken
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
	opening   int       // counts the times it opened, so that a late probe cannot speak for another
	probing   bool      // one caller is asking the adapter
	passed    time.Time // when a probe of this opening last passed, zero: none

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

// open (re)opens the circuit. The caller holds the router's lock.
func (l *line) open(now time.Time) {
	l.openUntil, l.passed = now.Add(openFor), time.Time{}
	l.opening++
}

// Probe says whether the adapter's circuit keeps a call out. When an open circuit's time is over, one caller asks
// probe; the others are told that it is open, without waiting. An answer that comes after the circuit has changed
// is dropped. probe nil asks nothing.
func (r *Router) Probe(ctx context.Context, adapter, capability string, probe func(context.Context) error) (open bool) {
	r.mu.Lock()
	l := r.lines[[2]string{adapter, capability}]
	if l == nil || l.openUntil.IsZero() {
		r.mu.Unlock()
		return false
	}
	now := r.now()
	if now.Before(l.openUntil) || l.trial || l.probing {
		r.mu.Unlock()
		return true
	}
	if probe == nil || !l.passed.IsZero() && now.Sub(l.passed) < probeGood {
		defer r.mu.Unlock()
		return probe == nil && (l.passed.IsZero() || now.Sub(l.passed) >= probeGood)
	}
	l.probing = true
	opening := l.opening
	r.mu.Unlock()
	err := errors.New("the probe did not return")
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		l.probing = false
		switch {
		case l.openUntil.IsZero() || l.trial || l.opening != opening: // somebody else's circuit by now
		case err != nil:
			l.open(r.now())
		default:
			l.passed = r.now()
		}
		open = !l.openUntil.IsZero() && (l.trial || l.passed.IsZero())
	}()
	err = probe(ctx)
	return
}

// Acquire takes a slot, or says why there is none. When an open circuit's time is over, probe is asked first; only
// if it passes is the call the one that is let through. With probe nil nothing is asked and nothing waited for: a
// due circuit is taken only when a probe has just passed.
func (r *Router) Acquire(ctx context.Context, adapter, capability, tenant string,
	probe func(context.Context) error) (*Call, error) {
	if probe != nil {
		r.Probe(ctx, adapter, capability, probe)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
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
		now := r.now()
		if wait := l.openUntil.Sub(now); wait > 0 || l.trial || l.passed.IsZero() || now.Sub(l.passed) >= probeGood {
			return nil, &Unavailable{Open: true, Wait: max(wait, time.Second)}
		}
	}
	if l.held >= Slots || l.byTenant[tenant] >= r.share() {
		return nil, &Unavailable{}
	}
	l.held++
	l.byTenant[tenant]++
	if open {
		l.trial, l.passed = true, time.Time{}
	}
	return &Call{r: r, l: l, tenant: tenant, trial: open}, nil
}

// Change is what a reported call did to its circuit.
type Change int

const (
	Unchanged Change = iota
	Opened           // it was closed
	Closed           // it was open
)

// Report records what the call came to.
func (c *Call) Report(o Outcome, s Subject) (change Change) {
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	if c.reported {
		return
	}
	c.reported = true
	l := c.l
	defer func(was bool) {
		switch is := !l.openUntil.IsZero(); {
		case is && !was:
			change = Opened
		case was && !is:
			change = Closed
		}
	}(!l.openUntil.IsZero())
	switch {
	case c.trial:
		l.trial = false
		switch o {
		case Success:
			l.openUntil = time.Time{}
			l.reset()
		case Failure: // whatever it was about
			l.open(c.r.now())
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
			l.open(c.r.now())
			l.reset()
		}
	}
	return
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
