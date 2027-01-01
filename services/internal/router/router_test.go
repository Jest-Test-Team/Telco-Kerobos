package router

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func setup() (*Router, *clock) {
	c := &clock{time.Unix(1_800_000_000, 0)}
	return &Router{Now: func() time.Time { return c.t }}, c
}

func one(t *testing.T, r *Router, tenant string, probe func(context.Context) error) (*Call, *Unavailable) {
	t.Helper()
	c, err := r.Acquire(t.Context(), "mock-sms", "sms", tenant, probe)
	var no *Unavailable
	if err != nil && !errors.As(err, &no) {
		t.Fatal(err)
	}
	return c, no
}

func report(t *testing.T, r *Router, o Outcome, s Subject) {
	t.Helper()
	c, no := one(t, r, "a", nil)
	if no != nil {
		t.Fatal(no)
	}
	c.Report(o, s)
	c.Release()
}

func about(i int) Subject {
	return Subject{Tenant: "a", Verification: fmt.Sprint("v", i), Number: fmt.Sprint("n", i)}
}

func opened(t *testing.T, r *Router) bool {
	t.Helper()
	c, no := one(t, r, "probe-less", nil)
	if no != nil {
		return no.Open
	}
	c.Cancel()
	return false
}

func TestSlots(t *testing.T) {
	r, _ := setup()
	var held []*Call
	for _, tenant := range []string{"a", "b"} {
		for range Slots / 2 {
			c, no := one(t, r, tenant, nil)
			if no != nil {
				t.Fatal(tenant, len(held), no)
			}
			held = append(held, c)
		}
		if _, no := one(t, r, tenant, nil); no == nil || no.Open {
			t.Fatal(tenant, "holds more than half")
		}
	}
	if _, no := one(t, r, "c", nil); no == nil {
		t.Fatal("more than 20 at once")
	}
	// another capability and another adapter have slots of their own
	if _, err := r.Acquire(t.Context(), "mock-sms", "voice", "a", nil); err != nil {
		t.Error(err)
	}
	if _, err := r.Acquire(t.Context(), "mock-voice", "sms", "a", nil); err != nil {
		t.Error(err)
	}
	held[0].Release()
	held[0].Release()
	held[0].Cancel()
	if _, no := one(t, r, "c", nil); no != nil {
		t.Fatal(no)
	}
	if _, no := one(t, r, "c", nil); no == nil {
		t.Error("one slot was given back twice")
	}
}

func TestCircuit(t *testing.T) {
	r, c := setup()
	for i := range 4 {
		report(t, r, Failure, about(i))
	}
	report(t, r, Neutral, about(9))
	if opened(t, r) {
		t.Fatal("open after four")
	}
	report(t, r, Success, Subject{})
	for i := range 4 {
		report(t, r, Failure, about(i))
	}
	if opened(t, r) {
		t.Fatal("a success did not end the run")
	}
	report(t, r, Failure, about(4))
	if !opened(t, r) {
		t.Fatal("closed after five")
	}
	c.t = c.t.Add(openFor - time.Millisecond)
	if _, no := one(t, r, "a", nil); no == nil || no.Wait != time.Second {
		t.Fatal(no)
	}
	c.t = c.t.Add(time.Millisecond)

	// the probe fails: no call is let through
	probes := 0
	if _, no := one(t, r, "a", func(context.Context) error { probes++; return errors.New("down") }); no == nil || !no.Open {
		t.Fatal("let through after a failed probe")
	}
	if _, no := one(t, r, "a", nil); no == nil || no.Wait != openFor || probes != 1 {
		t.Fatal(no, probes)
	}
	c.t = c.t.Add(openFor)
	trial, no := one(t, r, "a", func(context.Context) error { return nil })
	if no != nil {
		t.Fatal(no)
	}
	if _, no := one(t, r, "b", nil); no == nil || !no.Open {
		t.Fatal("two calls were let through")
	}
	// it fails, even about somebody already counted
	trial.Report(Failure, about(0))
	trial.Release()
	if !opened(t, r) {
		t.Fatal("closed after the trial failed")
	}
	c.t = c.t.Add(openFor)
	// a trial that says nothing, or was never made, leaves the next one to be tried
	passes := func(context.Context) error { return nil }
	if _, no := one(t, r, "a", nil); no == nil || !no.Open {
		t.Fatal("a due circuit was taken without a probe")
	}
	trial, _ = one(t, r, "a", passes)
	trial.Cancel()
	trial, _ = one(t, r, "a", passes)
	trial.Report(Neutral, about(1))
	trial.Release()
	trial, no = one(t, r, "a", passes)
	if no != nil {
		t.Fatal(no)
	}
	trial.Report(Success, about(1))
	trial.Release()
	for i := range 4 {
		report(t, r, Failure, about(i))
	}
	if opened(t, r) {
		t.Error("not closed afresh")
	}
}

func TestOnePersonCannotOpenACircuit(t *testing.T) {
	for name, subject := range map[string]func(int) Subject{
		"one verification": func(i int) Subject { return Subject{Tenant: "a", Verification: "v", Number: fmt.Sprint("n", i)} },
		"one number":       func(i int) Subject { return Subject{Tenant: "a", Verification: fmt.Sprint("v", i), Number: "n"} },
		"one tenant on the check route": func(i int) Subject {
			return Subject{Tenant: "a", Number: fmt.Sprint("n", i), OncePerTenant: true}
		},
	} {
		r, _ := setup()
		for i := range 20 {
			report(t, r, Failure, subject(i))
		}
		if opened(t, r) {
			t.Error(name)
		}
	}
	r, _ := setup()
	for i := range threshold {
		report(t, r, Failure, Subject{Tenant: fmt.Sprint(i), Number: fmt.Sprint("n", i), OncePerTenant: true})
	}
	if !opened(t, r) {
		t.Error("five tenants on the check route did not open it")
	}
}

// due opens a circuit and lets its time pass.
func due(t *testing.T, r *Router, c *clock) {
	t.Helper()
	for i := range threshold {
		report(t, r, Failure, about(i))
	}
	c.t = c.t.Add(openFor)
}

// One caller asks a due adapter; while it waits, the others are told at once that the circuit is open.
func TestOneProbeAtATime(t *testing.T) {
	r, c := setup()
	due(t, r, c)
	var probes atomic.Int32
	entered, hang := make(chan struct{}), make(chan struct{})
	ask := func(context.Context) error {
		if probes.Add(1) == 1 {
			close(entered)
		}
		<-hang
		return errors.New("no answer")
	}
	first := make(chan error)
	go func() {
		_, err := r.Acquire(context.Background(), "mock-sms", "sms", "a", ask)
		first <- err
	}()
	<-entered
	for range 20 {
		if _, no := one(t, r, "b", ask); no == nil || !no.Open {
			t.Fatal("let through while the probe runs")
		}
		if !r.Probe(t.Context(), "mock-sms", "sms", ask) {
			t.Fatal("not open while the probe runs")
		}
	}
	close(hang)
	if err := <-first; err == nil || probes.Load() != 1 {
		t.Error(err, probes.Load())
	}
}

// A probe that fails after the circuit has closed, or has opened anew, changes nothing.
func TestALateProbeSpeaksForNobody(t *testing.T) {
	for name, meanwhile := range map[string]func(r *Router, l *line){
		"closed":      func(_ *Router, l *line) { l.openUntil = time.Time{} },
		"opened anew": func(r *Router, l *line) { l.open(r.now().Add(-openFor)) },
		"in trial":    func(_ *Router, l *line) { l.trial = true },
	} {
		r, c := setup()
		due(t, r, c)
		var l *line
		var until time.Time
		r.Probe(t.Context(), "mock-sms", "sms", func(context.Context) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			l = r.lines[[2]string{"mock-sms", "sms"}]
			meanwhile(r, l)
			until = l.openUntil
			return errors.New("no answer")
		})
		if !l.openUntil.Equal(until) {
			t.Error(name, "was reopened")
		}
	}
}

// A passed probe is good for a short while only.
func TestAProbeGoesStale(t *testing.T) {
	r, c := setup()
	due(t, r, c)
	if r.Probe(t.Context(), "mock-sms", "sms", func(context.Context) error { return nil }) {
		t.Fatal("open after a passed probe")
	}
	c.t = c.t.Add(probeGood)
	if _, no := one(t, r, "a", nil); no == nil || !no.Open {
		t.Error("taken on a stale probe")
	}
}
