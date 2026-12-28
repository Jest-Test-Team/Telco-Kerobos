package api_test

// T04: wrong-code cooldowns for every key with their repeats, and elevated mode.

import (
	"context"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// sent is a verification with a code to check.
type sent struct {
	vid, code string
	actor     actor
}

func codeFor(e *testenv.Env, number int, a actor) sent {
	e.T.Helper()
	vid := open(e, number, a)
	want(e.T, sendAs(e, vid, a), 200)
	return sent{vid, e.Code(vid), a}
}

func (s sent) wrong(e *testenv.Env) testenv.Response {
	e.T.Helper()
	return submitAs(e, s.vid, s.actor, wrong(s.code))
}

// incorrect makes n wrong guesses that trip nothing.
func (s sent) incorrect(e *testenv.Env, n int) {
	e.T.Helper()
	for range n {
		want(e.T, s.wrong(e), 422, "code", "code_incorrect")
	}
}

// exhaust is the guess that uses up a limit; the cooldown it starts lasts hold.
func (s sent) exhaust(e *testenv.Env, hold time.Duration) {
	e.T.Helper()
	want(e.T, s.wrong(e), 409, "code", "attempts_exhausted")
	want(e.T, submitAs(e, s.vid, s.actor, "123456"), 429, "limit_scope", "code_checks")
	want(e.T, e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + s.vid,
		Binding: testenv.Binding(s.actor.session)}), 200, "status", "failed",
		"restart_available_at", e.Now().Add(hold).Format(time.RFC3339))
}

// later moves the clock.
func later(e *testenv.Env, d time.Duration) { e.T.Helper(); e.Advance(d) }

func TestT04_NumberCooldownAndItsRepeats(t *testing.T) {
	e := env(t)
	n := 0
	next := func() actor { n++; return someone(n) }
	// five wrong codes, over two verifications so that no source reaches five
	trip := func(hold time.Duration) sent {
		t.Helper()
		first := codeFor(e, 20, next())
		first.incorrect(e, 4)
		later(e, time.Minute)
		second := codeFor(e, 20, next())
		second.exhaust(e, hold)
		return first
	}
	first := trip(15 * time.Minute)
	// only the verification that used up the limit failed; the others wait with it
	want(t, e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + first.vid,
		Binding: testenv.Binding(first.actor.session)}), 200, "status", "code_sent")
	started := e.Now()
	third := next()
	blocked := open(e, 20, third) // start keeps working
	before := tally(e)
	limited(t, sendAs(e, blocked, third), "code_checks", 15*time.Minute)
	limited(t, submitAs(e, first.vid, first.actor, first.code), "code_checks", 15*time.Minute)
	e.Set(started.Add(15*time.Minute - time.Second))
	third = next()
	blocked = open(e, 20, third)
	limited(t, sendAs(e, blocked, third), "code_checks", time.Second)
	if after := tally(e); after != before {
		t.Errorf("a blocked call counted: %s, was %s", after, before)
	}
	e.Set(started.Add(15 * time.Minute))
	want(t, sendAs(e, blocked, third), 200)

	// repeats within 24 h last an hour, and no longer
	later(e, 2*time.Hour)
	trip(time.Hour)
	later(e, 3*time.Hour)
	trip(time.Hour)
	// a day after the last one ended, it starts over
	later(e, 25*time.Hour)
	trip(15 * time.Minute)
}

func TestT04_SourceCooldownsAndTheirRepeats(t *testing.T) {
	for name, share := range map[string]func(i int) actor{
		"initiator_ref":   func(i int) actor { a := someone(i); a.initiator = "usr_same"; return a },
		"session_binding": func(i int) actor { a := someone(i); a.session = "same"; return a },
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			n := 0
			// five wrong codes from one source over two numbers, so that neither number reaches five
			trip := func(hold time.Duration) {
				t.Helper()
				codeFor(e, 30+n, share(n+1)).incorrect(e, 3)
				n++
				s := codeFor(e, 30+n, share(n+1))
				n++
				s.incorrect(e, 1)
				s.exhaust(e, hold)
				other := share(90 + n)
				vid := open(e, 60+n, other) // a number that has had no wrong code
				limited(t, sendAs(e, vid, other), "code_checks", hold)
				later(e, hold+25*time.Minute-time.Minute) // past the cooldown, still within 24 h of it
			}
			trip(time.Hour)
			trip(6 * time.Hour)
			trip(24 * time.Hour)
			trip(24 * time.Hour)
			later(e, 25*time.Hour)
			trip(time.Hour)
		})
	}
	t.Run("end_user_ip", func(t *testing.T) {
		e := env(t)
		n := 0
		from := func() actor { n++; a := someone(n); a.ip = "203.0.113.90"; return a }
		trip := func(hold time.Duration) {
			t.Helper()
			for i := range 4 { // 16 wrong codes, four a number
				codeFor(e, 40+i, from()).incorrect(e, 4)
				later(e, time.Second)
			}
			s := codeFor(e, 44, from())
			s.incorrect(e, 3) // the nineteenth
			s.exhaust(e, hold)
		}
		trip(15 * time.Minute)
		later(e, 70*time.Minute)
		trip(time.Hour)
		later(e, 3*time.Hour)
		trip(time.Hour)
	})
	t.Run("a shared service is not a source", func(t *testing.T) {
		e := env(t)
		for i := range 3 {
			a := someone(i)
			a.initiator = "svc:checkout"
			codeFor(e, 50+i, a).incorrect(e, 4)
		}
	})
}

// stats puts codes on the tenant's last hour, as if that many had been submitted.
func stats(e *testenv.Env, submitted, wrong int) {
	e.T.Helper()
	e.Exec("DELETE FROM tg.code_stats")
	e.Exec("INSERT INTO tg.code_stats VALUES ($1, tg.clock(), 0, $2, $3)", e.Tenants[0].TenantID, submitted, wrong)
}

func TestT04_ElevatedModeThresholds(t *testing.T) {
	// what the hour holds before one more wrong code is submitted
	for name, c := range map[string]struct {
		submitted, wrong int
		elevated         bool
	}{
		"99 wrong":                           {98, 98, false},
		"100 wrong":                          {99, 99, true},
		"100 wrong, exactly 15% and above":   {665, 99, true},  // 100 of 666
		"100 wrong, just under 15%":          {666, 99, false}, // 100 of 667
		"999 wrong among very many":          {100_000, 998, false},
		"1 000 wrong, whatever the share is": {100_000, 999, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			s := codeFor(e, 21, someone(1))
			stats(e, c.submitted, c.wrong)
			s.incorrect(e, 1) // the guess the case describes
			open := testenv.One[int](e, "SELECT count(*) FROM tg.alarms WHERE kind='elevated_mode' AND cleared_at IS NULL")
			if (open == 1) != c.elevated {
				t.Errorf("%d alarms", open)
			}
			if c.elevated { // the number's rule is two wrong codes, then an hour
				s.exhaust(e, time.Hour)
				return
			}
			stats(e, 0, 0) // or this next guess would be one more
			s.incorrect(e, 1)
		})
	}
}

func TestT04_ElevatedModeRefusesNobodyAndEndsByItself(t *testing.T) {
	e := env(t)
	early := codeFor(e, 22, someone(1))
	stats(e, 200, 200)
	early.incorrect(e, 1) // notices the attack
	// a number with no recent wrong code can always submit one
	for i := range 3 {
		s := codeFor(e, 23+i, someone(2+i))
		want(t, submitAs(e, s.vid, s.actor, s.code), 200, "status", "verified")
	}
	// the other tenant is not under attack
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.attack_modes WHERE tenant_id NOT IN ($1, '-')", e.Tenants[0].TenantID); n != 0 {
		t.Error("another tenant is elevated")
	}

	// the hour's window empties after an hour; the mode holds for one more
	start := e.Now()
	e.Set(start.Add(2*time.Hour - time.Minute))
	s := codeFor(e, 26, someone(9))
	s.incorrect(e, 1)
	s.exhaust(e, time.Hour)
	e.Set(start.Add(2 * time.Hour))
	s = codeFor(e, 27, someone(10))
	s.incorrect(e, 4)       // five again, not two
	s.exhaust(e, time.Hour) // the session's cooldown; the number's is 15 minutes
	a := someone(11)
	vid := open(e, 27, a)
	limited(t, sendAs(e, vid, a), "code_checks", 15*time.Minute)
	if err := e.Svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.alarms WHERE kind='elevated_mode' AND cleared_at IS NULL"); n != 0 {
		t.Error("the alarm did not clear")
	}
}

// Guesses at one number from many verifications at once never get more than the five the window allows.
func TestT04_RaceForTheLastGuess(t *testing.T) {
	e := env(t)
	codes := make([]sent, 5)
	for i := range codes {
		codes[i] = codeFor(e, 28, someone(i))
		e.Advance(61 * time.Second)
	}
	e.Advance(-4 * 61 * time.Second) // all five codes in date
	for _, s := range codes[:4] {
		s.incorrect(e, 1)
	}
	if n := race(5, 409, func(n int) testenv.Response { return codes[n].wrong(e) }); n != 1 {
		t.Errorf("%d guesses were the fifth", n)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.limit_events WHERE scope='number_wrong'"); n != 5 {
		t.Errorf("%d wrong codes counted", n)
	}
}
