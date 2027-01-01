package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// behindProxy starts a service that trusts this machine as a proxy, with small rates and a frozen clock.
func behindProxy(t *testing.T, caller, proxy int, trusted ...string) *testenv.Env {
	e := testenv.New(t)
	e.Cfg.TrustedProxies = trusted
	e.Restart()
	e.Svc.Rates = core.Rates{Tenant: core.Rate{PerSecond: 1, Burst: 1000}, Caller: core.Rate{PerSecond: 1, Burst: caller},
		Proxy: core.Rate{PerSecond: 1, Burst: proxy}}
	return e
}

// ask sends a public request with these X-Forwarded-For lines and other headers, and gives the status.
func ask(t *testing.T, e *testenv.Env, lines []string, extra ...string) int {
	t.Helper()
	req, err := http.NewRequest("GET", e.URL+"/.well-known/telcoguard/jwks.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range lines {
		req.Header.Add("X-Forwarded-For", l)
	}
	for _, h := range extra {
		name, value, _ := strings.Cut(h, ": ")
		req.Header.Set(name, value)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

// Every case leaves one request per caller, so the second request of the same caller is refused: two chains that
// are counted as one caller give 200 then 429.
func TestForwardedAddress(t *testing.T) {
	long := strings.Repeat("127.0.0.1, ", 32)
	for name, c := range map[string]struct {
		lines []string
		same  string // the address this chain has to be counted as; "" is the proxy itself
	}{
		"one address":                 {[]string{"203.0.113.7"}, "203.0.113.7"},
		"made up on the left":         {[]string{"198.51.100.1, 203.0.113.8"}, "203.0.113.8"},
		"several lines":               {[]string{"198.51.100.1", "203.0.113.9, 127.0.0.1"}, "203.0.113.9"},
		"IPv6 by its /64":             {[]string{"2001:db8:1:2::1"}, "2001:db8:1:2:ffff::9"},
		"IPv4 written as IPv6":        {[]string{"::ffff:203.0.113.10"}, "203.0.113.10"},
		"bad entry left of answer":    {[]string{"nonsense, 203.0.113.11"}, "203.0.113.11"},
		"no header":                   {nil, ""},
		"trusted throughout":          {[]string{"127.0.0.1, 127.0.0.2"}, ""},
		"bad entry right of answer":   {[]string{"203.0.113.12, nonsense"}, ""},
		"a port":                      {[]string{"203.0.113.12:443"}, ""},
		"a zone":                      {[]string{"fe80::1%en0"}, ""},
		"empty":                       {[]string{""}, ""},
		"33 entries":                  {[]string{long + "203.0.113.13"}, ""},
		"32 entries":                  {[]string{"203.0.113.14" + strings.Repeat(", 127.0.0.1", 31)}, "203.0.113.14"},
		"trusted ::1 is skipped over": {[]string{"203.0.113.15, ::1"}, "203.0.113.15"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := behindProxy(t, 1, 1000, "127.0.0.0/8", "::1/128")
			if got := ask(t, e, c.lines); got != 200 {
				t.Fatalf("first: %d", got)
			}
			var same []string
			if c.same != "" {
				same = []string{c.same}
			}
			if got := ask(t, e, same); got != 429 {
				t.Errorf("counted apart from %q: %d", c.same, got)
			}
			if got := ask(t, e, []string{"192.0.2.250"}); got != 200 {
				t.Errorf("another caller: %d", got)
			}
		})
	}
}

func TestOtherHeadersAndUntrustedPeersAreNotRead(t *testing.T) {
	t.Parallel()
	e := behindProxy(t, 1, 1000, "127.0.0.0/8")
	if ask(t, e, nil, "Forwarded: for=203.0.113.1", "X-Real-IP: 203.0.113.1") != 200 ||
		ask(t, e, nil, "Forwarded: for=203.0.113.2", "X-Real-IP: 203.0.113.2") != 429 {
		t.Error("Forwarded or X-Real-IP was read")
	}
	for _, trusted := range [][]string{nil, {"127.0.0.2/32"}} {
		e := behindProxy(t, 1, 1000, trusted...)
		if ask(t, e, []string{"203.0.113.3"}) != 200 || ask(t, e, []string{"203.0.113.4"}) != 429 {
			t.Errorf("an untrusted peer's header was read with %v", trusted)
		}
	}
}

// A new made-up address on every request does not get past the proxy's own limit.
func TestProxyLimitStopsChangingAddresses(t *testing.T) {
	t.Parallel()
	e := behindProxy(t, 100, 5, "127.0.0.1/32")
	var answers []int
	for i := range 8 {
		answers = append(answers, ask(t, e, []string{fmt.Sprintf("203.0.113.%d", i+1)}))
	}
	if fmt.Sprint(answers) != "[200 200 200 200 200 429 429 429]" {
		t.Error(answers)
	}
}

// A request one limit refuses takes nothing from the other: a caller over its own limit leaves the proxy's.
func TestARefusedCallerTakesNothingFromTheProxy(t *testing.T) {
	t.Parallel()
	e := behindProxy(t, 1, 3, "127.0.0.1/32")
	noisy, quiet := []string{"203.0.113.1"}, []string{"203.0.113.2"}
	ask(t, e, noisy)
	for range 10 {
		ask(t, e, noisy)
	}
	if ask(t, e, quiet) != 200 || ask(t, e, []string{"203.0.113.3"}) != 200 || ask(t, e, []string{"203.0.113.4"}) != 429 {
		t.Error("the refused requests were counted against the proxy")
	}
}

func TestIdleRateBucketsAreRemoved(t *testing.T) {
	t.Parallel()
	e := behindProxy(t, 5, 5, "127.0.0.1/32")
	ask(t, e, []string{"203.0.113.1"})
	count := func() int { return testenv.One[int](e, "SELECT count(*) FROM tg.rate_buckets") }
	for _, step := range []struct {
		after time.Duration
		rows  int
	}{{4 * time.Minute, 2}, {2 * time.Minute, 0}} {
		e.Advance(step.after)
		if err := e.Svc.Retain(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != step.rows {
			t.Errorf("after %s more: %d rows", step.after, got)
		}
	}
}
