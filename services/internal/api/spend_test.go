package api_test

// T05: money is reserved before dispatch and stays within every cap; kill switches, alarms, unknown prices,
// ambiguous and rejected sends, and the destination velocity block.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// budget sets the first tenant's daily cap; a GB message costs 5. With share the country may use it all.
func budget(e *testenv.Env, daily, share int) {
	e.T.Helper()
	e.Exec("UPDATE tg.budgets SET daily_cap_minor=$2, country_share_percent=$3 WHERE budget_id=$1",
		e.Tenants[0].TenantID, daily, share)
}

// globalCap sets a global cap below the tenants' caps together. The database refuses that (T05 and the startup
// check), so these tests go around the trigger to see what the reservation does when the global cap binds.
func globalCap(e *testenv.Env, daily int) {
	e.T.Helper()
	e.Exec("ALTER TABLE tg.budgets DISABLE TRIGGER budgets_global_covers")
	e.Exec("UPDATE tg.budgets SET daily_cap_minor=$1 WHERE budget_id='*'", daily)
}

// spent puts earlier spend on the books.
func spent(e *testenv.Env, tenant int, country string, amount int, ago time.Duration) {
	e.T.Helper()
	e.Exec(`INSERT INTO tg.spend (tenant_id, operation_id, country, amount_minor, state, at)
		VALUES ($1, gen_random_uuid(), $2, $3, 'spent', tg.clock() - make_interval(secs => $4))`,
		e.Tenants[tenant].TenantID, country, amount, ago.Seconds())
}

func total(e *testenv.Env, state string) int {
	e.T.Helper()
	return testenv.One[int](e, "SELECT coalesce(sum(amount_minor),0)::int FROM tg.spend WHERE state=$1", state)
}

func TestT05_HourAndDayCapsOfATenant(t *testing.T) {
	t.Run("1 h is a tenth of 24 h", func(t *testing.T) {
		e := env(t)
		budget(e, 100, 100) // 10 an hour: two messages
		start := e.Now()
		want(t, sendNew(e, 1, someone(1)), 200)
		e.Advance(time.Minute)
		want(t, sendNew(e, 2, someone(2)), 200) // exactly at the cap
		e.Advance(time.Minute)
		before := tally(e)
		limited(t, sendNew(e, 3, someone(3)), "tenant", start.Add(time.Hour).Sub(e.Now()))
		if after := tally(e); after != before {
			t.Errorf("a refusal reserved: %s, was %s", after, before)
		}
		e.Set(start.Add(time.Hour))
		want(t, sendNew(e, 3, someone(4)), 200)
	})
	t.Run("24 h", func(t *testing.T) {
		e := env(t)
		budget(e, 1000, 100)
		spent(e, 0, "GB", 990, 2*time.Hour)
		want(t, sendNew(e, 1, someone(1)), 200) // 995
		want(t, sendNew(e, 2, someone(2)), 200) // 1000, exactly
		limited(t, sendNew(e, 3, someone(3)), "tenant", 22*time.Hour)
		e.Advance(22 * time.Hour)
		want(t, sendNew(e, 3, someone(4)), 200)
	})
}

func TestT05_GlobalCapAcrossTenants(t *testing.T) {
	e := env(t)
	budget(e, 1000, 100)
	globalCap(e, 110)
	spent(e, 1, "GB", 100, 3*time.Hour) // the other tenant's
	want(t, sendNew(e, 1, someone(1)), 200)
	want(t, sendNew(e, 2, someone(2)), 200) // 110
	limited(t, sendNew(e, 3, someone(3)), "global", 21*time.Hour)
}

func TestT05_EachCountryGetsItsShare(t *testing.T) {
	e := env(t)
	budget(e, 200, 50) // 20 an hour, 10 of them for one country
	start := e.Now()
	spent(e, 0, "TW", 10, time.Minute) // another country's spend does not count against GB's share
	want(t, sendNew(e, 1, someone(1)), 200)
	want(t, sendNew(e, 2, someone(2)), 200)
	// 20 of the tenant's hour are used as well; the tenant's wait ends first, when TW's leaves the hour
	limited(t, sendNew(e, 3, someone(3)), "destination", time.Hour)
	e.Exec("DELETE FROM tg.spend WHERE country='TW'")
	limited(t, sendNew(e, 3, someone(3)), "destination", time.Hour)
	e.Set(start.Add(time.Hour))
	want(t, sendNew(e, 3, someone(3)), 200)
}

func TestT05_KillSwitches(t *testing.T) {
	for name, id := range map[string]string{"global": "*", "tenant": ""} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			if id == "" {
				id = e.Tenants[0].TenantID
			}
			e.Exec("UPDATE tg.budgets SET kill_switch = true WHERE budget_id=$1", id)
			want(t, sendNew(e, 1, someone(1)), 503, "code", "service_unavailable")
			if n := testenv.One[int](e, "SELECT (SELECT count(*) FROM tg.spend WHERE tenant_id <> '-') + (SELECT count(*) FROM mock.demo_messages)"); n != 0 {
				t.Error("something was reserved or sent")
			}
			if id == "*" { // every tenant
				k := e.Tenants[1].Keys[0].Key
				v := e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications", Key: k,
					Body: testenv.StartBody(phone(2), sms, nil)})
				want(t, e.Do(testenv.Request{Method: "POST", Path: "/v1/verifications/" + v.String("verification_id") + "/code",
					Key: k, Binding: testenv.Binding("browser"), Body: map[string]any{"channel": "sms"}}), 503)
			}
			e.Exec("UPDATE tg.budgets SET kill_switch = false")
			want(t, sendNew(e, 1, someone(2)), 200)
		})
	}
	t.Run("thrown between the reservation and the dispatch", func(t *testing.T) {
		e := env(t)
		e.Exec(`CREATE FUNCTION tg.kill() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER AS
			$$ BEGIN UPDATE tg.budgets SET kill_switch = true WHERE budget_id='*'; RETURN NULL; END $$`)
		e.Exec("CREATE TRIGGER kill AFTER INSERT ON tg.spend FOR EACH ROW EXECUTE FUNCTION tg.kill()")
		want(t, sendNew(e, 1, someone(1)), 503)
		if n := testenv.One[int](e, "SELECT count(*) FROM mock.demo_messages"); n != 0 || total(e, "released") != 5 {
			t.Errorf("%d messages, %d released", n, total(e, "released"))
		}
	})
}

// looks reads the books from inside the provider: the money is reserved before the message leaves.
type looks struct {
	sender
	e        *testenv.Env
	reserved []int
}

func (l *looks) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	var n int
	_ = l.e.Admin.QueryRow(ctx, "SELECT coalesce(sum(amount_minor),0)::int FROM tg.spend WHERE operation_id=$1 AND state='reserved'",
		op.OperationID).Scan(&n)
	l.reserved = append(l.reserved, n)
	return l.sender.Send(ctx, op)
}

type sender struct{ outcome provider.SendOutcome }

func (*sender) ID() string          { return "mock-second" }
func (*sender) Environment() string { return "mock" }
func (s *sender) Send(context.Context, provider.SendOp) provider.SendOutcome {
	return s.outcome
}

func TestT05_ReservedBeforeDispatchAndSettledByOutcome(t *testing.T) {
	for _, c := range []struct {
		outcome provider.SendOutcome
		state   string
		status  int
		events  bool // counted against the limits
	}{
		{provider.Accepted, "spent", 200, true},
		{provider.Rejected, "spent", 200, true},
		{provider.Ambiguous, "reserved", 200, true}, // it may have been charged
		{provider.NotSent, "released", 503, false},
	} {
		t.Run(string(c.outcome), func(t *testing.T) {
			e := env(t)
			l := &looks{sender: sender{c.outcome}, e: e}
			e.Svc.Providers.Senders["sms"] = []provider.CodeSender{l}
			want(t, sendNew(e, 1, someone(1)), c.status)
			if len(l.reserved) != 1 || l.reserved[0] != 5 {
				t.Errorf("reserved at dispatch: %v", l.reserved)
			}
			if total(e, c.state) != 5 {
				t.Errorf("not %s: %s", c.state, tally(e))
			}
			counted := testenv.One[int](e, "SELECT count(*) FROM tg.limit_events WHERE scope NOT LIKE 'start%' AND tenant_id <> '-'")
			if (counted > 0) != c.events {
				t.Errorf("%d events counted", counted)
			}
		})
	}
	t.Run("an unknown outcome holds the money against the cap", func(t *testing.T) {
		e := env(t)
		budget(e, 50, 100) // 5 an hour
		l := &looks{sender: sender{provider.Ambiguous}, e: e}
		e.Svc.Providers.Senders["sms"] = []provider.CodeSender{l}
		want(t, sendNew(e, 1, someone(1)), 200)
		limited(t, sendNew(e, 2, someone(2)), "tenant", time.Hour)
		if err := e.Svc.Sweep(context.Background()); err != nil || total(e, "reserved") != 5 {
			t.Error("the reservation was not kept", err)
		}
	})
}

func TestT05_UnknownPriceIsRefused(t *testing.T) {
	e := env(t)
	e.Exec("DELETE FROM tg.prices WHERE adapter_id='mock-sms' AND country='GB'")
	a := someone(1)
	vid := open(e, 1, a)
	want(t, sendAs(e, vid, a), 422, "code", "unsupported_number")
	if n := testenv.One[int](e, "SELECT (SELECT count(*) FROM tg.spend WHERE tenant_id <> '-') + (SELECT count(*) FROM tg.code_sends)"); n != 0 {
		t.Error("something was reserved or sent")
	}
}

func TestT05_AlarmsAt50And80Percent(t *testing.T) {
	e := env(t)
	budget(e, 1000, 100)
	globalCap(e, 1000)
	alarms := func() string {
		return testenv.One[string](e, "SELECT coalesce(string_agg((tenant_id = '*')::text || ':' || kind, ' ' ORDER BY tenant_id = '*', kind),'') FROM tg.alarms WHERE cleared_at IS NULL")
	}
	spent(e, 0, "GB", 490, 2*time.Hour)
	want(t, sendNew(e, 1, someone(1)), 200) // 495
	if a := alarms(); a != "" {
		t.Errorf("below half: %s", a)
	}
	want(t, sendNew(e, 2, someone(2)), 200) // 500, half
	if a := alarms(); a != "false:spend_24h_50 true:spend_24h_50" {
		t.Errorf("at half: %s", a)
	}
	spent(e, 0, "GB", 295, 2*time.Hour)
	e.Advance(time.Minute)
	want(t, sendNew(e, 3, someone(3)), 200) // 800
	if a := alarms(); a != "false:spend_24h_50 false:spend_24h_80 true:spend_24h_50 true:spend_24h_80" {
		t.Errorf("at 80%%: %s", a)
	}
	// the hour's cap is 100: fourteen messages from here
	for i := range 10 {
		e.Advance(time.Second)
		want(t, sendNew(e, 10+i, someone(10+i)), 200)
	}
	if a := alarms(); !strings.Contains(a, "false:spend_1h_50") {
		t.Errorf("no alarm on the hour's cap: %s", a)
	}
	if err := e.Svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.Logs.String(), `"msg":"alarm"`) {
		t.Error("no alarm was logged")
	}
	e.Advance(25 * time.Hour)
	if err := e.Svc.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := alarms(); a != "" {
		t.Errorf("not cleared: %s", a)
	}
}

func TestT05_RaceForTheLastMoney(t *testing.T) {
	e := env(t)
	budget(e, 1000, 100) // 100 an hour: twenty messages
	spent(e, 0, "GB", 95, time.Minute)
	ids := make([]string, 15)
	for i := range ids {
		ids[i] = open(e, i, someone(i))
		e.Advance(100 * time.Millisecond)
	}
	e.Advance(2 * time.Second)
	if n := race(15, 200, func(i int) testenv.Response { return sendAs(e, ids[i], someone(i)) }); n != 1 {
		t.Errorf("%d sends passed", n)
	}
	if n := testenv.One[int](e, "SELECT sum(amount_minor)::int FROM tg.spend WHERE state <> 'released'"); n != 100 {
		t.Errorf("%d spent of 100", n)
	}
}

// A provider's rejection of one number looks like a normal send, and no code of it is ever accepted.
func TestT07_ARejectedNumberLooksLikeASend(t *testing.T) {
	e := env(t)
	shape := func(outcome provider.SendOutcome, number int) []string {
		t.Helper()
		e.Svc.Providers.Senders["sms"] = []provider.CodeSender{&sender{outcome}}
		a := someone(number)
		vid := open(e, number, a)
		var out []string
		keep := func(r testenv.Response) {
			for _, k := range []string{"verification_id", "support_reference", "phone_masked", "request_id"} {
				delete(r.Body, k)
			}
			out = append(out, strings.TrimSpace(toJSON(r.Body)))
		}
		keep(sendAs(e, vid, a))
		keep(e.Do(testenv.Request{Method: "GET", Path: "/v1/verifications/" + vid, Binding: testenv.Binding(a.session)}))
		keep(sendAs(e, vid, a))
		keep(submitAs(e, vid, a, "000000"))
		return out
	}
	accepted, rejected := shape(provider.Accepted, 1), shape(provider.Rejected, 2)
	for i := range accepted {
		if accepted[i] != rejected[i] {
			t.Errorf("step %d differs:\n%s\n%s", i, accepted[i], rejected[i])
		}
	}
	// even the right code: nothing was delivered
	real := &looks{sender: sender{provider.Rejected}, e: e}
	var code string
	e.Svc.Providers.Senders["sms"] = []provider.CodeSender{&capture{real, &code}}
	a := someone(3)
	vid := open(e, 3, a)
	want(t, sendAs(e, vid, a), 200)
	want(t, submitAs(e, vid, a, code), 422, "code", "code_incorrect", "attempts_remaining", "4")
}

// another is a second provider: two of one channel never share an id.
type another struct{ *sender }

func (another) ID() string { return "mock-sms" }

// counted records how often a provider was asked.
type counted struct {
	provider.CodeSender
	asked int
}

func (c *counted) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	c.asked++
	return c.CodeSender.Send(ctx, op)
}

// A provider that refuses this number is not worked around with another one, and the caller sees a normal send
// (contract, "Anti-enumeration and SMS pumping"). Only a definite non-send fails over.
func TestT07_ARejectionDoesNotFailOver(t *testing.T) {
	e := env(t)
	for n, c := range []struct {
		first provider.SendOutcome
		asked int
	}{{provider.Rejected, 0}, {provider.Ambiguous, 0}, {provider.NotSent, 1}} {
		second := &counted{CodeSender: another{&sender{provider.Accepted}}}
		e.Svc.Providers.Senders["sms"] = []provider.CodeSender{&sender{c.first}, second}
		a := someone(40 + n)
		vid := open(e, 40+n, a)
		r := sendAs(e, vid, a)
		want(t, r, 200, "status", "code_sent")
		delivery := map[provider.SendOutcome]string{provider.Rejected: "accepted", provider.Ambiguous: "unknown",
			provider.NotSent: "accepted"}[c.first]
		if code, _ := r.Body["code"].(map[string]any); code["delivery"] != delivery {
			t.Errorf("%s: %s", c.first, r.Raw)
		}
		if second.asked != c.asked {
			t.Errorf("after %s the second provider was asked %d times, want %d", c.first, second.asked, c.asked)
		}
		if got := testenv.One[int](e, "SELECT count(*) FROM tg.code_sends WHERE verification_id=$1", vid); got != 1 {
			t.Errorf("%s: %d sends", c.first, got)
		}
	}
}

type capture struct {
	provider.CodeSender
	code *string
}

func (c *capture) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	*c.code = op.Code
	return c.CodeSender.Send(ctx, op)
}

func TestT05_DestinationVelocityBlock(t *testing.T) {
	t.Run("a sudden rise", func(t *testing.T) {
		e := env(t)
		e.Exec("UPDATE tg.tenants SET velocity_rise_floor = 3")
		for i := range 3 {
			want(t, sendNew(e, i, someone(i)), 200)
		}
		start := e.Now()
		limited(t, sendNew(e, 3, someone(3)), "destination", time.Hour)
		e.Advance(30 * time.Minute) // refusals do not make it longer
		limited(t, sendNew(e, 4, someone(4)), "destination", 30*time.Minute)
		if n := testenv.One[int](e, "SELECT count(*) FROM tg.alarms WHERE kind='destination_velocity'"); n != 1 {
			t.Errorf("%d alarms", n)
		}
		e.Set(start.Add(time.Hour))
		want(t, sendNew(e, 5, someone(5)), 200)
	})
	for name, used := range map[string]int{"codes nobody uses": 0, "codes that are used": 2} {
		t.Run(name, func(t *testing.T) {
			e := env(t)
			e.Exec("UPDATE tg.tenants SET velocity_min_sends = 4, velocity_min_completion_percent = 50")
			for i := range 4 {
				s := codeFor(e, i, someone(i))
				if i < used {
					want(t, submitAs(e, s.vid, s.actor, s.code), 200)
				}
			}
			e.Advance(5 * time.Minute) // the codes have run out
			r := sendNew(e, 10, someone(10))
			if used == 0 {
				limited(t, r, "destination", time.Hour)
			} else {
				want(t, r, 200)
			}
		})
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
