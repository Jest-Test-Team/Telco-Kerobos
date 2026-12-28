// Package certs makes and loads the certificates of the core and its adapters. There is one private CA, whose
// key is never stored: to renew, make everything again. Each side checks the chain and the other's name.
package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Core is the core's name and directory.
const Core = "core"

const coreName = "tg-core"

var idR = regexp.MustCompile(`^mock-[a-z0-9-]{1,40}$`)

func adapterName(id string) string { return "tg-adapter:" + id }

// Make writes dir/core and one directory for each adapter, each with ca.pem, cert.pem and key.pem. A process is
// handed its own directory only.
func Make(dir string, adapters []string, now time.Time) error {
	for _, id := range adapters {
		if !idR.MatchString(id) {
			return fmt.Errorf("adapter id %q is not a simulated provider's", id)
		}
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	ca := template("tg-ca", now)
	ca.IsCA, ca.BasicConstraintsValid, ca.KeyUsage = true, true, x509.KeyUsageCertSign
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	leaf := func(sub string, t *x509.Certificate) error {
		der, keyDER, err := issue(t, ca, caKey)
		if err != nil {
			return err
		}
		return write(filepath.Join(dir, sub), caDER, der, keyDER)
	}
	core := template(coreName, now)
	core.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	if err := leaf(Core, core); err != nil {
		return err
	}
	for _, id := range adapters {
		t := template(adapterName(id), now)
		t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		t.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
		t.DNSNames = []string{"localhost"}
		if err := leaf(id, t); err != nil {
			return err
		}
		// what the simulated provider signs its callbacks with; only this adapter's directory has it
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return err
		}
		if err := replace(filepath.Join(dir, id, CallbackKey), []byte(hex.EncodeToString(secret))); err != nil {
			return err
		}
	}
	return nil
}

// issue signs one certificate with a new key.
func issue(t, ca *x509.Certificate, caKey *ecdsa.PrivateKey) (der, keyDER []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	t.KeyUsage = x509.KeyUsageDigitalSignature
	if der, err = x509.CreateCertificate(rand.Reader, t, ca, &key.PublicKey, caKey); err != nil {
		return nil, nil, err
	}
	keyDER, err = x509.MarshalPKCS8PrivateKey(key)
	return der, keyDER, err
}

func write(dir string, ca, cert, key []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, block := range map[string]*pem.Block{
		"ca.pem":   {Type: "CERTIFICATE", Bytes: ca},
		"cert.pem": {Type: "CERTIFICATE", Bytes: cert},
		"key.pem":  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := replace(filepath.Join(dir, name), pem.EncodeToMemory(block)); err != nil {
			return err
		}
	}
	return nil
}

func replace(path string, content []byte) error {
	// a file that is there keeps its mode when written over, so it is removed first
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, content, 0o600)
}

// CallbackKey is the file in an adapter's directory that holds its callback secret, in hex.
const CallbackKey = "callback.key"

func template(name string, now time.Time) *x509.Certificate {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err) // the system has no randomness
	}
	return &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0)}
}

func load(dir string, now time.Time) (tls.Certificate, *x509.CertPool, error) {
	var none tls.Certificate
	raw, err := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err != nil {
		return none, nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return none, nil, fmt.Errorf("%s holds no certificate", dir)
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return none, nil, err
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		return none, nil, err
	}
	for _, c := range []*x509.Certificate{ca, pair.Leaf} {
		if now.After(c.NotAfter) {
			return none, nil, fmt.Errorf("the certificates in %s expired on %s: make new ones with telcoguard certs",
				dir, c.NotAfter.Format(time.DateOnly))
		}
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pair, pool, nil
}

func peer(want string) func(tls.ConnectionState) error {
	return func(s tls.ConnectionState) error {
		if len(s.PeerCertificates) == 0 || s.PeerCertificates[0].Subject.CommonName != want {
			return errors.New("the peer is not " + want)
		}
		return nil
	}
}

// Client is the core's side of a connection to one adapter; dir is the core's own.
func Client(dir, adapter string, now time.Time) (*tls.Config, error) {
	pair, pool, err := load(dir, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, RootCAs: pool,
		VerifyConnection: peer(adapterName(adapter))}, nil
}

// Server is an adapter's side; dir is the adapter's own. Only the core is let in.
func Server(dir, adapter string, now time.Time) (*tls.Config, error) {
	pair, pool, err := load(dir, now)
	if err != nil {
		return nil, err
	}
	if got := pair.Leaf.Subject.CommonName; got != adapterName(adapter) {
		return nil, fmt.Errorf("%s holds the certificate of %s, not of adapter %s", dir, got, adapter)
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientCAs: pool,
		ClientAuth: tls.RequireAndVerifyClientCert, VerifyConnection: peer(coreName)}, nil
}
