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
	"strings"

	"go.yaml.in/yaml/v3"
)

type Provider struct {
	ID      string `yaml:"id"`
	Mode    string `yaml:"mode"`
	Address string `yaml:"address"`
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
		SMS     Provider `yaml:"sms"`
		Voice   Provider `yaml:"voice"`
	} `yaml:"providers"`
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
	if c.KeysDir == "" {
		return errors.New("keys_dir is empty")
	}
	for name, p := range map[string]Provider{"network": c.Providers.Network, "sim_swap": c.Providers.SimSwap,
		"sms": c.Providers.SMS, "voice": c.Providers.Voice} {
		if p.Mode != "mock" {
			return fmt.Errorf("provider %s: mode %q is a live provider setting; only \"mock\" is allowed", name, p.Mode)
		}
		if !strings.HasPrefix(p.ID, "mock-") {
			return fmt.Errorf("provider %s: id %q is not a simulated provider", name, p.ID)
		}
		if p.Address == "inproc" {
			continue
		}
		a, err := url.Parse(p.Address)
		if err != nil || a.Hostname() == "" || !loopbackHost(a.Hostname()) {
			return fmt.Errorf("provider %s: address is not loopback", name)
		}
		return fmt.Errorf("provider %s: this build has only \"inproc\" simulated providers", name)
	}
	return nil
}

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
