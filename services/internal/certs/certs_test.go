package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// handshake runs one TLS handshake and returns the server's verdict and the client's.
func handshake(t *testing.T, client, server *tls.Config) (error, error) {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			got <- err
			return
		}
		defer c.Close()
		got <- c.(*tls.Conn).Handshake()
		_, _ = c.Write([]byte("x"))
	}()
	cfg := client.Clone()
	cfg.ServerName = "127.0.0.1"
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", l.Addr().String(), cfg)
	if err == nil {
		defer c.Close()
		_, err = c.Read(make([]byte, 1))
	}
	return <-got, err
}

func TestEachSideAcceptsOnlyTheOther(t *testing.T) {
	now := time.Now()
	dir, other := t.TempDir(), t.TempDir()
	for _, d := range []string{dir, other} {
		if err := Make(d, []string{"mock-sms", "mock-voice"}, now); err != nil {
			t.Fatal(err)
		}
	}
	must := func(c *tls.Config, err error) *tls.Config {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	core := filepath.Join(dir, Core)
	client := must(Client(core, "mock-sms", now))
	server := must(Server(filepath.Join(dir, "mock-sms"), "mock-sms", now))
	if s, c := handshake(t, client, server); s != nil || c != nil {
		t.Fatal(s, c)
	}
	refused := func(name string, client, server *tls.Config) {
		t.Helper()
		if s, c := handshake(t, client, server); s == nil && c == nil {
			t.Error(name + " was accepted")
		}
	}
	none := client.Clone()
	none.Certificates = nil
	refused("no client certificate", none, server)
	foreign := client.Clone()
	foreign.Certificates = must(Client(filepath.Join(other, Core), "mock-sms", now)).Certificates
	refused("a core of another CA", foreign, server)
	refused("an adapter of another CA", client, must(Server(filepath.Join(other, "mock-sms"), "mock-sms", now)))
	refused("another adapter of the same CA", client, must(Server(filepath.Join(dir, "mock-voice"), "mock-voice", now)))

	// signed by the right CA and fit for a client, but not the core
	ca, caKey := newCA(t, now)
	stranger := template("tg-somebody", now)
	stranger.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	der, keyDER, err := issue(stranger, ca, caKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.ParsePKCS8PrivateKey(keyDER)
	if err != nil {
		t.Fatal(err)
	}
	trusting := server.Clone()
	trusting.ClientCAs = x509.NewCertPool()
	trusting.ClientCAs.AddCert(ca)
	named := client.Clone()
	named.Certificates = []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}
	refused("a client of the right CA that is not tg-core", named, trusting)

	if _, err := Server(filepath.Join(dir, "mock-voice"), "mock-sms", now); err == nil {
		t.Error("an adapter started with another adapter's certificate")
	}
	later := now.AddDate(1, 0, 1)
	if _, err := Server(filepath.Join(dir, "mock-sms"), "mock-sms", later); err == nil ||
		!strings.Contains(err.Error(), "telcoguard certs") {
		t.Error(err)
	}
	for sub, files := range map[string]int{Core: 3, "mock-sms": 4} { // an adapter has its callback secret too
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil || len(entries) != files {
			t.Fatal(entries, err)
		}
		info, err := os.Stat(filepath.Join(dir, sub, "key.pem"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Error(sub, info.Mode(), err)
		}
	}
	for _, bad := range []string{"core", "../mock-x", "mock-a/b", "sms"} {
		if Make(t.TempDir(), []string{bad}, now) == nil {
			t.Error("made a certificate for " + bad)
		}
	}
}

func newCA(t *testing.T, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := template("tg-ca", now)
	ca.IsCA, ca.BasicConstraintsValid, ca.KeyUsage = true, true, x509.KeyUsageCertSign
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if ca, err = x509.ParseCertificate(der); err != nil {
		t.Fatal(err)
	}
	return ca, key
}
