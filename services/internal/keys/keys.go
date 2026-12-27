// Package keys holds every secret the service uses. They live in files outside the database (architecture §9).
// File keys are for the simulation only.
package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type storedSet struct {
	ID        string `json:"tg_ks"`
	Status    string `json:"status"`
	NotBefore int64  `json:"not_before"`
	NotAfter  int64  `json:"not_after"`
	ES256     []byte `json:"es256_pkcs8"`
	MLDSA     []byte `json:"mldsa65_seed"`
}

type stored struct {
	Master []byte      `json:"master"`
	Sets   []storedSet `json:"key_sets"`
}

type signingSet struct {
	storedSet
	ec *ecdsa.PrivateKey
	pq *mldsa.PrivateKey
}

type Ring struct {
	master []byte
	mu     sync.RWMutex
	sets   []*signingSet
}

// Generate makes a new ring with one active key set, usable from a day before now.
func generate(now time.Time) (stored, error) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return stored{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		return stored{}, err
	}
	pq, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return stored{}, err
	}
	master := make([]byte, 32)
	rand.Read(master)
	id := make([]byte, 6)
	rand.Read(id)
	return stored{Master: master, Sets: []storedSet{{
		ID: fmt.Sprintf("ks_%x", id), Status: "active",
		NotBefore: now.Add(-24 * time.Hour).Unix(), NotAfter: now.AddDate(1, 0, 0).Unix(),
		ES256: der, MLDSA: pq.Bytes(),
	}}}, nil
}

// New builds an in-memory ring (tests).
func New(now time.Time) (*Ring, error) {
	s, err := generate(now)
	if err != nil {
		return nil, err
	}
	return build(s)
}

// LoadOrCreate reads dir/keys.json, creating it (mode 0600) the first time.
func LoadOrCreate(dir string) (*Ring, error) {
	path := filepath.Join(dir, "keys.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := create(dir, path); err != nil {
			return nil, err
		}
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	var s stored
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, errors.New("key file is damaged")
	}
	return build(s)
}

func create(dir, path string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	s, err := generate(time.Now())
	if err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// Link fails if another process created the file first; then theirs is used.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

func build(s stored) (*Ring, error) {
	if len(s.Master) != 32 || len(s.Sets) == 0 {
		return nil, errors.New("key file is incomplete")
	}
	r := &Ring{master: s.Master}
	for _, set := range s.Sets {
		k, err := x509.ParsePKCS8PrivateKey(set.ES256)
		if err != nil {
			return nil, err
		}
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("not an ECDSA key")
		}
		pq, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), set.MLDSA)
		if err != nil {
			return nil, err
		}
		r.sets = append(r.sets, &signingSet{set, ec, pq})
	}
	return r, nil
}

// SetStatus changes a key set's state in this process (next, active, retired, revoked).
func (r *Ring) SetStatus(id, status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sets {
		if s.ID == id {
			s.Status = status
		}
	}
}

// Sign signs claims with the active set.
func (r *Ring) Sign(c evidence.Claims) (evidence.Token, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.sets {
		if s.Status == "active" && c.Iat >= s.NotBefore && c.Iat <= s.NotAfter {
			return evidence.Sign(c, evidence.SigningKeys{KeySet: s.ID, ES256: s.ec, MLDSA: s.pq})
		}
	}
	return evidence.Token{}, errors.New("no active signing key set")
}

// Published is the public key document.
func (r *Ring) Published() evidence.KeySetDocument {
	r.mu.RLock()
	defer r.mu.RUnlock()
	doc := evidence.KeySetDocument{Keys: []evidence.JWK{}, KeySets: []evidence.KeySet{}}
	for _, s := range r.sets {
		ecJWK, pqJWK := evidence.PublicJWKs(s.ID, &s.ec.PublicKey, s.pq.PublicKey())
		doc.Keys = append(doc.Keys, ecJWK, pqJWK)
		doc.KeySets = append(doc.KeySets, evidence.KeySet{ID: s.ID, Profile: evidence.Profile, ES256Kid: ecJWK.Kid,
			MLDSAKid: pqJWK.Kid, Status: s.Status, NotBefore: s.NotBefore, NotAfter: s.NotAfter})
	}
	return doc
}

func (r *Ring) derive(label string) []byte {
	k, err := hkdf.Key(sha256.New, r.master, nil, "telcoguard/v1/"+label, 32)
	if err != nil {
		panic(err) // only possible for an absurd length
	}
	return k
}

// MAC is HMAC-SHA-256 under a purpose-specific key, over length-prefixed parts.
func (r *Ring) MAC(purpose string, parts ...string) []byte {
	m := hmac.New(sha256.New, r.derive("mac/"+purpose))
	var n [8]byte
	for _, p := range parts {
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		m.Write(n[:])
		m.Write([]byte(p))
	}
	return m.Sum(nil)
}

func (r *Ring) aead(purpose string) cipher.AEAD {
	b, err := aes.NewCipher(r.derive("enc/" + purpose))
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCMWithRandomNonce(b)
	if err != nil {
		panic(err)
	}
	return g
}

func (r *Ring) Seal(purpose string, plain []byte, associated string) []byte {
	return r.aead(purpose).Seal(nil, nil, plain, []byte(associated))
}

func (r *Ring) Open(purpose string, sealed []byte, associated string) ([]byte, error) {
	return r.aead(purpose).Open(nil, nil, sealed, []byte(associated))
}
