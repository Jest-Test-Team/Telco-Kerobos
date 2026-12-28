// Package config loads the deployment file and keeps v1 simulation-only (architecture §8).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Provider struct {
	ID      string `yaml:"id"`
	Mode    string `yaml:"mode"`
	Address string `yaml:"address"`
}

// SignIn is operator sign-in with one OpenID provider. v1 knows only the test provider, on this machine.
type SignIn struct {
	Issuer       string   `yaml:"issuer"`
	ClientID     string   `yaml:"client_id"`
	RedirectURIs []string `yaml:"redirect_uris"` // matched exactly
	ACRValues    []string `yaml:"acr_values"`    // the sign-in strengths accepted
	TestProvider bool     `yaml:"test_provider"`
}

type Config struct {
	Environment string `yaml:"environment"`
	Production  bool   `yaml:"production"`
	Listen      string `yaml:"listen"`
	Issuer      string `yaml:"issuer"`
	KeysDir     string `yaml:"keys_dir"`
	Providers   struct {
		Network Provider `yaml:"network"`
		SimSwap Provider `yaml:"sim_swap"`
		SMS     Senders  `yaml:"sms"`
		Voice   Senders  `yaml:"voice"`
		// TenantShare is the most of an adapter's slots one tenant holds, in percent; 0 means 50.
		TenantShare int `yaml:"tenant_share_percent"`
	} `yaml:"providers"`
	// AdapterTLSDir is what `telcoguard certs` writes: the core reads only its core/ part, each adapter is handed
	// only its own.
	AdapterTLSDir string `yaml:"adapter_tls_dir"`
	// without it there is no operator sign-in
	OperatorSignIn *SignIn `yaml:"operator_sign_in"`
	// TrustedProxies are the peers, as CIDRs, whose X-Forwarded-For names the caller. v1: loopback only.
	TrustedProxies []string `yaml:"trusted_proxies"`
}

// Proxies is trusted_proxies as prefixes; Parse has checked them.
func (c *Config) Proxies() []netip.Prefix {
	var out []netip.Prefix
	for _, p := range c.TrustedProxies {
		if x, err := netip.ParsePrefix(p); err == nil {
			out = append(out, x)
		}
	}
	return out
}

// loopbackRange accepts a CIDR only when every address in it is a loopback address.
func loopbackRange(cidr string) bool {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || p.Addr().Is4In6() || !p.Addr().IsLoopback() {
		return false
	}
	if p.Addr().Is4() {
		return p.Bits() >= 8
	}
	return p.Bits() == 128
}

// Inproc is the address of a simulated provider inside the core's own process, in demo builds only.
const Inproc = "inproc"

// Senders is the message providers of a channel in the order of preference: one, or a list.
type Senders []Provider

func (s *Senders) UnmarshalYAML(n *yaml.Node) error {
	nodes := []*yaml.Node{n}
	if n.Kind == yaml.SequenceNode {
		nodes = n.Content
	}
	*s = nil
	for _, one := range nodes {
		// this decoding does not know that unknown keys are refused, so they are refused here
		for i := 0; one.Kind == yaml.MappingNode && i < len(one.Content); i += 2 {
			if k := one.Content[i].Value; k != "id" && k != "mode" && k != "address" {
				return fmt.Errorf("line %d: field %s not found in a provider", one.Content[i].Line, k)
			}
		}
		var p Provider
		if err := one.Decode(&p); err != nil {
			return err
		}
		*s = append(*s, p)
	}
	return nil
}

// providers is every configured provider, named by its place.
func (c *Config) providers() map[string]Provider {
	out := map[string]Provider{"network": c.Providers.Network, "sim_swap": c.Providers.SimSwap}
	for name, list := range map[string]Senders{"sms": c.Providers.SMS, "voice": c.Providers.Voice} {
		for i, p := range list {
			if i > 0 {
				out[fmt.Sprintf("%s[%d]", name, i)] = p
				continue
			}
			out[name] = p
		}
	}
	return out
}

// Adapter is one adapter process of the deployment.
type Adapter struct{ ID, Listen string }

// Adapters is every adapter that is a process of its own, once each, in the order of their names.
func (c *Config) Adapters() []Adapter {
	var out []Adapter
	for _, p := range c.providers() {
		if u, err := url.Parse(p.Address); err == nil && p.Address != Inproc {
			out = append(out, Adapter{p.ID, u.Host})
		}
	}
	slices.SortFunc(out, func(a, b Adapter) int { return strings.Compare(a.ID, b.ID) })
	return slices.Compact(out)
}

// Allows refuses, at startup, what a build without the demo tag must not run with.
func (c *Config) Allows(demoBuild bool) error {
	if !demoBuild && c.OperatorSignIn != nil && c.OperatorSignIn.TestProvider {
		return errors.New("refusing to start: the test OpenID provider exists only in demo builds")
	}
	for _, p := range c.providers() {
		if !demoBuild && p.Address == Inproc {
			return errors.New("refusing to start: a provider inside this process (inproc) exists only in demo builds")
		}
	}
	return nil
}

func (s *SignIn) check() error {
	if !s.TestProvider {
		return errors.New("operator_sign_in: v1 has only the test provider; test_provider must be true")
	}
	u, err := url.Parse(s.Issuer)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !loopbackHost(u.Hostname()) || u.RawQuery != "" ||
		u.Fragment != "" || u.User != nil {
		return errors.New("operator_sign_in: issuer must be a loopback address")
	}
	if s.ClientID == "" || len(s.RedirectURIs) == 0 || len(s.ACRValues) == 0 {
		return errors.New("operator_sign_in: client_id, redirect_uris and acr_values are required")
	}
	for _, r := range s.RedirectURIs {
		u, err := url.Parse(r)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !loopbackHost(u.Hostname()) || u.Fragment != "" ||
			u.User != nil {
			return errors.New("operator_sign_in: every redirect_uri must be a loopback address without a fragment")
		}
	}
	return nil
}

// Load reads the file and refuses anything that is not a simulated, loopback-only deployment.
func Load(path string, getenv func(string) string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw, getenv)
}

func Parse(raw []byte, getenv func(string) string) (*Config, error) {
	var c Config
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true) // an unknown key, such as a provider credential, is refused
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("config: more than one document")
	}
	if err := c.check(getenv); err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	return &c, nil
}

func (c *Config) check(getenv func(string) string) error {
	if c.Production {
		return errors.New("the production flag is set; v1 is simulation-only")
	}
	for _, v := range []string{"TELCOGUARD_PRODUCTION", "TELCOGUARD_ENV"} {
		s := strings.ToLower(getenv(v))
		if s == "production" || s == "prod" || (v == "TELCOGUARD_PRODUCTION" && s != "" && s != "false" && s != "0") {
			return fmt.Errorf("%s asks for production; v1 is simulation-only", v)
		}
	}
	if c.Environment != "mock" {
		return fmt.Errorf("environment %q: only \"mock\" exists in v1", c.Environment)
	}
	if err := Loopback(c.Listen); err != nil {
		return fmt.Errorf("listen address: %w", err)
	}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("issuer must be an https URL")
	}
	if c.OperatorSignIn != nil {
		if err := c.OperatorSignIn.check(); err != nil {
			return err
		}
	}
	for _, p := range c.TrustedProxies {
		if !loopbackRange(p) {
			return fmt.Errorf("trusted_proxies: %q is not a CIDR inside the loopback range", p)
		}
	}
	if c.KeysDir == "" {
		return errors.New("keys_dir is empty")
	}
	for name, list := range map[string]Senders{"sms": c.Providers.SMS, "voice": c.Providers.Voice} {
		if len(list) == 0 {
			return fmt.Errorf("providers.%s is empty", name)
		}
		seen := map[string]bool{}
		for _, p := range list {
			if seen[p.ID] {
				return fmt.Errorf("providers.%s names %s twice", name, p.ID)
			}
			seen[p.ID] = true
		}
	}
	if c.Providers.TenantShare < 0 || c.Providers.TenantShare > 100 {
		return errors.New("providers.tenant_share_percent is not between 1 and 100")
	}
	addresses, ids := map[string]string{}, map[string]string{}
	for name, p := range c.providers() {
		if p.Mode != "mock" {
			return fmt.Errorf("provider %s: mode %q is a live provider setting; only \"mock\" is allowed", name, p.Mode)
		}
		if !idR.MatchString(p.ID) {
			return fmt.Errorf("provider %s: id %q is not a simulated provider", name, p.ID)
		}
		if other, ok := addresses[p.ID]; ok && other != p.Address {
			return fmt.Errorf("provider %s: adapter %s has two addresses", name, p.ID)
		}
		addresses[p.ID] = p.Address
		if p.Address == Inproc {
			continue
		}
		a, err := url.Parse(p.Address)
		if err != nil || a.Hostname() == "" || !loopbackHost(a.Hostname()) {
			return fmt.Errorf("provider %s: address is not loopback", name)
		}
		if a.Scheme != "https" || a.Port() == "" || a.Path != "" || a.RawQuery != "" || a.Fragment != "" || a.User != nil {
			return fmt.Errorf("provider %s: the address must be \"inproc\" or https://127.0.0.1:<port>", name)
		}
		if other, ok := ids[a.Host]; ok && other != p.ID {
			return fmt.Errorf("provider %s: adapters %s and %s share an address", name, p.ID, other)
		}
		ids[a.Host] = p.ID
		if c.AdapterTLSDir == "" {
			return errors.New("adapter_tls_dir is empty")
		}
	}
	return nil
}

var idR = regexp.MustCompile(`^mock-[a-z0-9-]{1,40}$`)

// Loopback accepts host:port only when the host is a loopback address.
func Loopback(hostport string) error {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return err
	}
	if !loopbackHost(host) {
		return fmt.Errorf("%q is not loopback", host)
	}
	return nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Unmap().IsLoopback()
}
