package config

import (
	"os"
	"strings"
	"testing"
)

func TestDemoConfigStartsAndUnsafeSettingsAreRefused(t *testing.T) {
	raw, err := os.ReadFile("../../config/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	if _, err := Parse(raw, none); err != nil {
		t.Fatalf("demo config refused: %v", err)
	}
	cases := []struct{ name, old, new, want string }{
		{"production flag", "production: false", "production: true", "production flag"},
		{"production environment", "environment: mock", "environment: production", "only \"mock\""},
		{"live provider mode", "id: mock-sms,    mode: mock", "id: mock-sms,    mode: live", "live provider"},
		{"real provider id", "id: mock-sms", "id: twilio", "not a simulated"},
		{"credential key", "address: inproc }\n  voice", "address: inproc, api_key: x }\n  voice", "field api_key"},
		{"remote provider", "id: mock-voice,  mode: mock, address: inproc", "id: mock-voice,  mode: mock, address: \"https://api.example.com\"", "not loopback"},
		{"private provider", "id: mock-voice,  mode: mock, address: inproc", "id: mock-voice,  mode: mock, address: \"http://10.0.0.5:80\"", "not loopback"},
		{"loopback http provider", "id: mock-voice,  mode: mock, address: inproc", "id: mock-voice,  mode: mock, address: \"http://127.0.0.1:9\"", "or https://"},
		{"all interfaces", "listen: 127.0.0.1:8080", "listen: 0.0.0.0:8080", "not loopback"},
		{"empty host", "listen: 127.0.0.1:8080", "listen: \":8080\"", "not loopback"},
		{"public address", "listen: 127.0.0.1:8080", "listen: 192.0.2.10:8080", "not loopback"},
	}
	for _, c := range cases {
		changed := strings.Replace(string(raw), c.old, c.new, 1)
		if changed == string(raw) {
			t.Fatalf("%s: the replacement did not apply", c.name)
		}
		if _, err := Parse([]byte(changed), none); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	for _, env := range [][2]string{{"TELCOGUARD_PRODUCTION", "1"}, {"TELCOGUARD_ENV", "production"}} {
		get := func(k string) string {
			if k == env[0] {
				return env[1]
			}
			return ""
		}
		if _, err := Parse(raw, get); err == nil {
			t.Errorf("%s=%s accepted", env[0], env[1])
		}
	}
}

func TestTrustedProxiesMustBeLoopback(t *testing.T) {
	base, err := os.ReadFile("../../config/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for cidr, ok := range map[string]bool{
		"127.0.0.1/32": true, "127.0.0.0/8": true, "::1/128": true,
		"0.0.0.0/0": false, "::/0": false, "127.0.0.0/7": false, "10.0.0.1/32": false, "192.168.0.0/16": false,
		"::ffff:127.0.0.1/128": false, "::1/64": false, "127.0.0.1": false, "localhost/32": false,
	} {
		_, err := Parse(append(append([]byte{}, base...), []byte("\ntrusted_proxies: [\""+cidr+"\"]\n")...),
			func(string) string { return "" })
		if (err == nil) != ok {
			t.Errorf("%s: %v", cidr, err)
		}
	}
}

func TestAdapterProcesses(t *testing.T) {
	raw, err := os.ReadFile("../../config/demo-adapters.yaml")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	c, err := Parse(raw, none)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Adapters(); len(got) != 3 || got[0] != (Adapter{"mock-camara", "127.0.0.1:8091"}) {
		t.Error(got)
	}
	if err := c.Allows(true); err != nil {
		t.Error(err)
	}
	plain, err := os.ReadFile("../../config/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	inproc, err := Parse(plain, none)
	if err != nil {
		t.Fatal(err)
	}
	inproc.OperatorSignIn = nil
	if err := inproc.Allows(false); err == nil || !strings.Contains(err.Error(), "inproc") {
		t.Error("a build without the demo tag runs providers inside itself:", err)
	}
	for name, change := range map[string][2]string{
		"another machine":  {"https://127.0.0.1:8092", "https://192.0.2.1:8092"},
		"a name":           {"https://127.0.0.1:8092", "https://example.invalid:8092"},
		"without TLS":      {"https://127.0.0.1:8092", "http://127.0.0.1:8092"},
		"without a port":   {"https://127.0.0.1:8092", "https://127.0.0.1"},
		"with a path":      {"https://127.0.0.1:8092", "https://127.0.0.1:8092/v1"},
		"a shared address": {"https://127.0.0.1:8092", "https://127.0.0.1:8093"},
		"two addresses":    {"https://127.0.0.1:8091", "https://127.0.0.1:8094"},
		"no certificates":  {"adapter_tls_dir: .local/certs", ""},
		"a path for an id": {"id: mock-sms,", "id: mock-../x,"},
	} {
		if _, err := Parse([]byte(strings.Replace(string(raw), change[0], change[1], 1)), none); err == nil {
			t.Error("accepted: " + name)
		}
	}
}

func TestSenderLists(t *testing.T) {
	raw, err := os.ReadFile("../../config/demo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	none := func(string) string { return "" }
	one := "sms:      { id: mock-sms,    mode: mock, address: inproc }"
	with := func(list string) (*Config, error) {
		changed := strings.Replace(string(raw), one, "sms: "+list, 1)
		if changed == string(raw) {
			t.Fatal("the replacement did not apply")
		}
		return Parse([]byte(changed), none)
	}
	a := "{ id: mock-sms, mode: mock, address: inproc }"
	b := "{ id: mock-sms-2, mode: mock, address: inproc }"
	c, err := with("[" + a + ", " + b + "]")
	if err != nil || len(c.Providers.SMS) != 2 || c.Providers.SMS[1].ID != "mock-sms-2" || len(c.Providers.Voice) != 1 {
		t.Fatal(c, err)
	}
	for name, list := range map[string]string{
		"empty":            "[]",
		"twice":            "[" + a + ", " + a + "]",
		"an unknown field": "[" + a + ", { id: mock-sms-2, mode: mock, address: inproc, api_key: x }]",
		"a live one":       "[" + a + ", { id: mock-sms-2, mode: live, address: inproc }]",
		"not a provider":   "[mock-sms]",
	} {
		if _, err := with(list); err == nil {
			t.Error("accepted: " + name)
		}
	}
	if _, err := Parse([]byte(strings.Replace(string(raw), "providers:", "providers:\n  tenant_share_percent: 101", 1)), none); err == nil {
		t.Error("accepted a share over 100")
	}
}
