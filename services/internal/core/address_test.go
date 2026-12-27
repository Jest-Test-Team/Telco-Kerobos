package core_test

import (
	"net/netip"
	"testing"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestAddressKey(t *testing.T) {
	key := func(a string) string { return core.AddressKey(netip.MustParseAddr(a)) }
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"203.0.113.7", "203.0.113.7", true},
		{"203.0.113.7", "203.0.113.8", false},
		{"203.0.113.7", "::ffff:203.0.113.7", true},
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff:ffff:ffff:ffff", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"::ffff:203.0.113.7", "::ffff:203.0.113.8", false},
	} {
		if (key(c.a) == key(c.b)) != c.same {
			t.Errorf("%s (%s) and %s (%s): same = %v", c.a, key(c.a), c.b, key(c.b), !c.same)
		}
	}
}

// What is stored for end_user_ip is the prefix's hash, so every share that reads it counts per /64.
func TestEndUserAddressIsStoredPerPrefix(t *testing.T) {
	e := env(t)
	for i, ip := range []string{"2001:db8:1:2::1", "2001:db8:1:2:9::7", "2001:db8:1:3::1", "203.0.113.9", "::ffff:203.0.113.9"} {
		if r := e.Start(testenv.Number(10+i), sms, map[string]any{"end_user_ip": ip}); r.Status != 201 {
			t.Fatalf("%s: %s", ip, r.Raw)
		}
	}
	if n := testenv.One[int](e, "SELECT count(DISTINCT end_user_ip_hmac) FROM tg.verifications"); n != 3 {
		t.Errorf("%d distinct address hashes, want 3", n)
	}
}
