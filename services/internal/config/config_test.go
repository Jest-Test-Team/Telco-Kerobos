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
		{"loopback http provider", "id: mock-voice,  mode: mock, address: inproc", "id: mock-voice,  mode: mock, address: \"http://127.0.0.1:9\"", "only \"inproc\""},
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
