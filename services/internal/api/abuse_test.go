package api_test

// T06: every send, start, check and request-rate limit just below, at and above its value on the controlled clock,
// and concurrent requests racing for the last place.

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// actor is who the tenant says is acting: the three source keys.
type actor struct{ initiator, session, ip string }

func someone(n int) actor {
	return actor{fmt.Sprintf("usr_%d", n), fmt.Sprintf("browser-%d", n), fmt.Sprintf("198.51.%d.%d", n/250, n%250+1)}
}

func startAs(e *testenv.Env, number int, a actor) testenv.Response {
	e.T.Helper()
	return e.Start(phone(number), sms, map[string]any{"initiator_ref": a.initiator,
		"session_binding": testenv.Binding(a.session), "end_user_ip": a.ip})
}

func open(e *testenv.Env, number int, a actor) string {
	e.T.Helper()
	r := startAs(e, number, a)
	want(e.T, r, 201)
	return r.String("verification_id")
}

func sendAs(e *testenv.Env, vid string, a actor) testenv.Response {
	e.T.Helper()
	return e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/code",
		Binding: testenv.Binding(a.session), Body: map[string]any{"channel": "sms"}})
}

func submitAs(e *testenv.Env, vid string, a actor, code string) testenv.Response {
	e.T.Helper()
	return e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + vid + "/otp",
		Binding: testenv.Binding(a.session), Body: map[string]any{"code": code, "end_user_ip": a.ip}})
}

// sendNew starts a verification of the number as this actor and asks for a code.
func sendNew(e *testenv.Env, number int, a actor) testenv.Response {
	e.T.Helper()
	return sendAs(e, open(e, number, a), a)
}

func limited(t *testing.T, r testenv.Response, scope string, wait time.Duration) {
	t.Helper()
	secs := fmt.Sprint(int((wait + time.Second - 1) / time.Second))
	want(t, r, 429, "code", "rate_limited", "limit_scope", scope, "retry_after_seconds", secs)
	if r.Header != nil && r.Header.Get("Retry-After") != secs {
		t.Errorf("Retry-After %q, want %s", r.Header.Get("Retry-After"), secs)
	}
}

// tally is everything a send or a guess counts or reserves.
func tally(e *testenv.Env) string {
	e.T.Helper()
	return testenv.One[string](e, `SELECT format('events %s spend %s cooldowns %s sends %s messages %s',
		(SELECT count(*) FROM tg.limit_events WHERE scope NOT LIKE 'start%' AND tenant_id <> '-'), (SELECT count(*) FROM tg.spend WHERE tenant_id <> '-'),
		(SELECT string_agg(scope || blocked_until, ',' ORDER BY scope) FROM tg.cooldowns WHERE tenant_id <> '-'),
		(SELECT count(*) FROM tg.code_sends), (SELECT count(*) FROM mock.demo_messages))`)
}

func TestLimit_ResendWaitIsPerNumberAndTenant(t *testing.T) {
	e := env(t)
	want(t, sendNew(e, 1, someone(1)), 200)
	second := someone(2)
	vid := open(e, 1, second)
	before := tally(e)
	limited(t, sendAs(e, vid, second), "number", 60*time.Second)
	e.Advance(59 * time.Second)
	limited(t, sendAs(e, vid, second), "number", time.Second)
	if after := tally(e); after != before {
		t.Errorf("a refusal counted: %s, was %s", after, before)
	}
	// the same number in the other tenant is another number
	other := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Key: e.Tenants[1].Keys[0].Key,
		Body: testenv.StartBody(phone(1), sms, nil)})
	want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + other.String("verification_id") + "/code",
		Key: e.Tenants[1].Keys[0].Key, Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}}), 200)
	e.Advance(time.Second)
	want(t, sendAs(e, vid, second), 200)
}

// sends makes n sends to the number, 61 s apart, each by someone new.
func sends(e *testenv.Env, number, first, n int) {
	e.T.Helper()
	for i := range n {
		want(e.T, sendNew(e, number, someone(first+i)), 200)
		e.Advance(61 * time.Second)
	}
}

func TestLimit_NumberPerHourAndSlowedAfterTenADay(t *testing.T) {
	e := env(t)
	start := e.Now()
	sends(e, 2, 0, 5) // the fifth is allowed
	limited(t, sendNew(e, 2, someone(10)), "number", start.Add(time.Hour).Sub(e.Now()))
	e.Set(start.Add(time.Hour - time.Second))
	limited(t, sendNew(e, 2, someone(11)), "number", time.Second)
	e.Set(start.Add(time.Hour))
	want(t, sendNew(e, 2, someone(12)), 200) // the first has left the hour

	// sends 7 to 10 in the next hour; with ten in a day the hour allows two
	e.Set(start.Add(2 * time.Hour))
	sends(e, 2, 20, 4)
	e.Set(start.Add(4 * time.Hour))
	sends(e, 2, 30, 2) // 11th and 12th
	limited(t, sendNew(e, 2, someone(40)), "number", start.Add(5*time.Hour).Sub(e.Now()))
	// once fewer than ten are within a day, five an hour again
	e.Set(start.Add(27 * time.Hour))
	sends(e, 2, 50, 5)
}

func TestLimit_SourceShareOfANumber(t *testing.T) {
	for name, share := range map[string]func(i int) actor{
		"initiator_ref":   func(i int) actor { a := someone(100 + i); a.initiator = "usr_same"; return a },
		"session_binding": func(i int) actor { a := someone(100 + i); a.session = "same"; return a },
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			start := e.Now()
			want(t, sendNew(e, 3, share(1)), 200)
			e.Advance(time.Minute)
			want(t, sendNew(e, 3, share(2)), 200) // two an hour
			e.Advance(time.Minute)
			before := tally(e)
			limited(t, sendNew(e, 3, share(3)), "source", start.Add(time.Hour).Sub(e.Now()))
			if after := tally(e); after != before {
				t.Errorf("a refusal counted: %s, was %s", after, before)
			}
			e.Set(start.Add(time.Hour))
			want(t, sendNew(e, 3, share(4)), 200) // exactly an hour after the first
			e.Advance(time.Minute)
			want(t, sendNew(e, 3, share(5)), 200) // four a day
			e.Set(start.Add(3 * time.Hour))
			limited(t, sendNew(e, 3, share(6)), "source", 21*time.Hour)
			e.Set(start.Add(24 * time.Hour))
			want(t, sendNew(e, 3, share(7)), 200)
		})
	}
	t.Run("end_user_ip", func(t *testing.T) {
		e := env(t)
		start := e.Now()
		from := func(i int) actor { a := someone(100 + i); a.ip = "203.0.113.50"; return a }
		for i := range 3 {
			want(t, sendNew(e, 4, from(i)), 200) // three an hour
			e.Advance(time.Minute)
		}
		limited(t, sendNew(e, 4, from(3)), "source", start.Add(time.Hour).Sub(e.Now()))
		e.Set(start.Add(time.Hour))
		want(t, sendNew(e, 4, from(4)), 200)
	})
	t.Run("one an hour while the number is slowed", func(t *testing.T) {
		e := env(t)
		a := someone(1)
		vid := open(e, 5, a)
		e.Exec(`INSERT INTO tg.limit_events (tenant_id, scope, limit_key, at) SELECT tenant_id, 'number_send',
			convert_to(subscriber_id::text, 'UTF8'), tg.clock() - interval '2 hours' FROM tg.verifications,
			generate_series(1,10) WHERE verification_id = $1`, vid)
		start := e.Now()
		want(t, sendAs(e, vid, a), 200)
		e.Advance(time.Minute)
		limited(t, sendAs(e, vid, a), "source", start.Add(time.Hour).Sub(e.Now()))
	})
}

func TestLimit_SourceSendsToAllNumbers(t *testing.T) {
	for name, c := range map[string]struct {
		most  int
		every time.Duration
		span  time.Duration
		share func(i int) actor
	}{
		"initiator_ref, 10 a day": {10, time.Minute, 24 * time.Hour,
			func(i int) actor { a := someone(i); a.initiator = "usr_same"; return a }},
		"session_binding, 10 a day": {10, time.Minute, 24 * time.Hour,
			func(i int) actor { a := someone(i); a.session = "same"; return a }},
		// 61 s apart, or the ten starts in ten minutes would be reached first
		"end_user_ip, 20 an hour": {20, 61 * time.Second, time.Hour,
			func(i int) actor { a := someone(i); a.ip = "203.0.113.51"; return a }},
	} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			start := e.Now()
			for i := range c.most {
				want(t, sendNew(e, i, c.share(i)), 200)
				e.Advance(c.every)
			}
			limited(t, sendNew(e, 150, c.share(150)), "source", start.Add(c.span).Sub(e.Now()))
			e.Set(start.Add(c.span))
			want(t, sendNew(e, 151, c.share(151)), 200)
		})
	}
	t.Run("a shared service is not a source", func(t *testing.T) {
		e := env(t)
		for i := range 11 {
			a := someone(i)
			a.initiator = "svc:checkout"
			want(t, sendNew(e, i, a), 200)
			e.Advance(time.Second)
		}
	})
}

func TestLimit_StartsPerAddress(t *testing.T) {
	e := env(t)
	start := e.Now()
	// one /64 is one address, and an IPv4-mapped address is its IPv4 address
	address := func(i int) actor { a := someone(i); a.ip = fmt.Sprintf("2001:db8:7:7::%x", i+1); return a }
	for i := range 10 {
		want(t, startAs(e, i, address(i)), 201)
		e.Advance(time.Second)
	}
	limited(t, startAs(e, 20, address(20)), "ip", start.Add(10*time.Minute).Sub(e.Now()))
	other := someone(30)
	other.ip = "2001:db8:7:8::1"
	want(t, startAs(e, 30, other), 201)
	e.Set(start.Add(10*time.Minute - time.Second))
	limited(t, startAs(e, 21, address(21)), "ip", time.Second)
	e.Set(start.Add(10 * time.Minute))
	want(t, startAs(e, 22, address(22)), 201)
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.verifications"); n != 12 {
		t.Errorf("%d verifications", n)
	}

	mapped := someone(40)
	for i := range 10 {
		mapped.ip = [2]string{"203.0.113.77", "::ffff:203.0.113.77"}[i%2]
		want(t, startAs(e, 40+i, mapped), 201)
	}
	mapped.ip = "::ffff:203.0.113.77"
	limited(t, startAs(e, 60, mapped), "ip", 10*time.Minute)
}

func TestLimit_SubmissionsPerAddress(t *testing.T) {
	e := env(t)
	a := someone(1)
	start := e.Now()
	vid := open(e, 6, a)
	want(t, sendAs(e, vid, a), 200)
	want(t, submitAs(e, vid, a, e.Code(vid)), 200)
	for range 29 { // whatever they answer, they are submissions
		want(t, submitAs(e, vid, a, "123456"), 409, "code", "invalid_state")
	}
	limited(t, submitAs(e, vid, a, "123456"), "ip", 10*time.Minute)
	e.Set(start.Add(10 * time.Minute))
	want(t, submitAs(e, vid, a, "123456"), 409, "code", "invalid_state")
}

func simCheck(e *testenv.Env, number int) testenv.Response {
	e.T.Helper()
	return e.Do(testenv.Request{Method: "POST", Path: "/v1/sim-swap/check",
		Body: map[string]any{"phone_number": phone(number), "purpose": "login"}})
}

func TestLimit_SimSwapChecksPerNumber(t *testing.T) {
	e := env(t)
	start := e.Now()
	for range 10 {
		want(t, simCheck(e, 7), 200)
		e.Advance(time.Second)
	}
	limited(t, simCheck(e, 7), "number", start.Add(time.Hour).Sub(e.Now()))
	want(t, simCheck(e, 8), 200)
	// an unanswered check is a check: the provider was asked
	for range 10 {
		want(t, simCheck(e, 400), 200)
	}
	limited(t, simCheck(e, 400), "number", time.Hour)
	e.Set(start.Add(time.Hour))
	want(t, simCheck(e, 7), 200)
}

func view(e *testenv.Env, tenant int) testenv.Response {
	return e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/vrf_00000000000000000000000000000000",
		Key: e.Tenants[tenant].Keys[0].Key, Binding: testenv.Binding("browser")})
}

func TestLimit_TenantAndCallerRequestRates(t *testing.T) {
	e := env(t)
	for i := range 100 {
		if r := view(e, 0); r.Status != 404 {
			t.Fatalf("request %d: %d %s", i+1, r.Status, r.Raw)
		}
	}
	limited(t, view(e, 0), "tenant", 20*time.Millisecond)
	// the caller's address is full as well, whichever tenant asks
	limited(t, view(e, 1), "ip", 10*time.Millisecond)
	e.Advance(10 * time.Millisecond)
	want(t, view(e, 1), 404) // one more for the address
	e.Advance(10 * time.Millisecond)
	want(t, view(e, 0), 404) // and one for the first tenant
	limited(t, view(e, 0), "tenant", 20*time.Millisecond)

	// 50 a second on average: a second later, fifty more
	e.Advance(time.Second)
	passed := 0
	for range 60 {
		if view(e, 0).Status == 404 {
			passed++
		}
	}
	if passed != 50 {
		t.Errorf("%d in the second after", passed)
	}

	// key publication counts against the address, with no key at all
	e.Advance(time.Minute)
	jwks := testenv.Request{Method: "GET", Path: "/.well-known/telcoguard/jwks.json", Key: "-"}
	for range 100 {
		want(t, e.Do(jwks), 200)
	}
	limited(t, e.Do(jwks), "ip", 10*time.Millisecond)
	limited(t, e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/vrf_00000000000000000000000000000000",
		Key:     "tg_000000000000_0000000000000000000000000000000000000000000000000000000000000000",
		Binding: testenv.Binding("browser")}), "ip", 10*time.Millisecond)
}

// The answer is the longest wait, a refusal counts nothing and never makes a block longer.
func TestLimit_LongestWaitWins(t *testing.T) {
	e := env(t)
	a := someone(1)
	vid := open(e, 9, a)
	want(t, sendAs(e, vid, a), 200)
	cool := func(wait time.Duration) {
		e.Exec("DELETE FROM tg.cooldowns")
		e.Exec(`INSERT INTO tg.cooldowns (tenant_id, scope, limit_key, blocked_until) SELECT tenant_id,
			'number_wrong', uuid_send(subscriber_id), $2 FROM tg.verifications WHERE verification_id=$1`, vid, e.Now().Add(wait))
	}
	cool(15 * time.Minute)
	limited(t, sendAs(e, vid, a), "code_checks", 15*time.Minute)
	cool(30 * time.Second) // shorter than the resend wait
	limited(t, sendAs(e, vid, a), "number", time.Minute)
	cool(time.Minute) // equal: the first in the contract's list
	limited(t, sendAs(e, vid, a), "number", time.Minute)
	e.Advance(30 * time.Second)
	cool(45 * time.Second) // 30 s of the resend wait remain
	limited(t, sendAs(e, vid, a), "code_checks", 45*time.Second)

	// the request rate is one of the limits: the longer wait still wins, and nothing is counted or done
	e.Advance(time.Second)
	for range 100 {
		view(e, 0)
	}
	before := tally(e)
	limited(t, sendAs(e, vid, a), "code_checks", 44*time.Second)
	limited(t, submitAs(e, vid, a, "123456"), "code_checks", 44*time.Second)
	limited(t, startAs(e, 10, a), "tenant", 20*time.Millisecond)
	limited(t, simCheck(e, 10), "tenant", 20*time.Millisecond)
	limited(t, e.Issue(vid, testenv.Nonce), "tenant", 20*time.Millisecond)
	if after := tally(e); after != before {
		t.Errorf("a rate refusal counted: %s, was %s", after, before)
	}
	if n := testenv.One[int](e, "SELECT count(*) FROM tg.verifications"); n != 1 {
		t.Errorf("%d verifications", n)
	}
}

// race runs n requests at once and returns how many answered with the status.
func race(n, status int, request func(i int) testenv.Response) int {
	var passed atomic.Int32
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-gate
			if request(i).Status == status {
				passed.Add(1)
			}
		})
	}
	close(gate)
	wg.Wait()
	return int(passed.Load())
}

func TestRace_LastPlaceOfEachLimit(t *testing.T) {
	// opened makes n verifications, each of its own number and actor, a little apart so that no rate is reached
	opened := func(e *testenv.Env, n int, number func(int) int, a func(int) actor) []string {
		ids := make([]string, n)
		for i := range ids {
			e.Advance(100 * time.Millisecond)
			ids[i] = open(e, number(i), a(i))
		}
		e.Advance(2 * time.Second)
		return ids
	}
	each := func(i int) int { return 100 + i }
	t.Run("a number's fifth send of the hour", func(t *testing.T) {
		e := env(t)
		sends(e, 11, 0, 4)
		ids := opened(e, 20, func(int) int { return 11 }, func(i int) actor { return someone(200 + i) })
		if n := race(20, 200, func(i int) testenv.Response { return sendAs(e, ids[i], someone(200+i)) }); n != 1 {
			t.Errorf("%d sends passed", n)
		}
	})
	t.Run("a source's tenth send of the day", func(t *testing.T) {
		e := env(t)
		same := func(i int) actor { a := someone(i); a.initiator = "usr_same"; return a }
		for i := range 9 {
			want(t, sendNew(e, i, same(i)), 200)
			e.Advance(time.Second)
		}
		ids := opened(e, 10, each, func(i int) actor { return same(100 + i) })
		if n := race(10, 200, func(i int) testenv.Response { return sendAs(e, ids[i], same(100+i)) }); n != 1 {
			t.Errorf("%d sends passed", n)
		}
	})
	t.Run("an address's tenth start", func(t *testing.T) {
		e := env(t)
		from := func(i int) actor { a := someone(i); a.ip = "203.0.113.52"; return a }
		for i := range 9 {
			open(e, i, from(i))
		}
		e.Advance(2 * time.Second)
		if n := race(20, 201, func(i int) testenv.Response { return startAs(e, 100+i, from(100+i)) }); n != 1 {
			t.Errorf("%d starts passed", n)
		}
	})
	t.Run("an address's thirtieth submission", func(t *testing.T) {
		e := env(t)
		a := someone(1)
		vid := open(e, 12, a)
		want(t, sendAs(e, vid, a), 200)
		want(t, submitAs(e, vid, a, e.Code(vid)), 200)
		for range 28 {
			submitAs(e, vid, a, "123456")
		}
		e.Advance(2 * time.Second)
		if n := race(15, 409, func(int) testenv.Response { return submitAs(e, vid, a, "123456") }); n != 1 {
			t.Errorf("%d submissions passed", n)
		}
	})
	t.Run("a number's tenth SIM check", func(t *testing.T) {
		e := env(t)
		for range 9 {
			want(t, simCheck(e, 13), 200)
		}
		e.Advance(2 * time.Second)
		if n := race(15, 200, func(int) testenv.Response { return simCheck(e, 13) }); n != 1 {
			t.Errorf("%d checks passed", n)
		}
	})
	t.Run("the hundredth request at once", func(t *testing.T) {
		e := env(t)
		if n := race(130, 404, func(int) testenv.Response { return view(e, 0) }); n != 100 {
			t.Errorf("%d requests passed", n)
		}
	})
}

// Losing the counters refuses everything: no limit is ever open.
func TestLimit_LostCountersSendNothing(t *testing.T) {
	for _, table := range []string{"limit_events", "cooldowns", "rate_buckets", "spend", "code_stats"} {
		t.Run(table, func(t *testing.T) {
			e := env(t)
			a := someone(1)
			vid := open(e, 14, a)
			e.Exec("ALTER TABLE tg." + table + " RENAME TO gone")
			if table == "code_stats" {
				want(t, sendAs(e, vid, a), 200) // sending does not read it; checking a code does
				e.Exec("ALTER TABLE tg.gone RENAME TO code_stats")
				e.Exec("ALTER TABLE tg.code_stats RENAME TO gone")
				want(t, submitAs(e, vid, a, e.Code(vid)), 503, "code", "service_unavailable")
				want(t, e.Get(vid), 404) // another session
				return
			}
			want(t, sendAs(e, vid, a), 503, "code", "service_unavailable")
			if n := testenv.One[int](e, "SELECT count(*) FROM mock.demo_messages"); n != 0 {
				t.Error("a code was sent")
			}
			if n := testenv.One[int](e, "SELECT count(*) FROM tg.code_sends"); n != 0 {
				t.Error("a send was recorded")
			}
		})
	}
}
