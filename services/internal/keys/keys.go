// Package keys holds every secret the service uses. They live in files outside the database (architecture §9).
// File keys are for the simulation only.
package keys

import (
	"bytes"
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
	"slices"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type storedSet struct {
	ID          string `json:"tg_ks"`
	Status      string `json:"status"`
	NotBefore   int64  `json:"not_before"`
	NotAfter    int64  `json:"not_after"`
	PublishedAt int64  `json:"published_at,omitempty"`
	RetiredAt   int64  `json:"retired_at,omitempty"`
	RevokedAt   int64  `json:"revoked_at,omitempty"`
	ES256Public []byte `json:"es256_public,omitempty"` // 0x04 || X || Y
	MLDSAPublic []byte `json:"mldsa65_public,omitempty"`
	// the private keys, only in a file that no key command has changed yet; otherwise in private/<tg_ks>.json
	ES256 []byte `json:"es256_pkcs8,omitempty"`
	MLDSA []byte `json:"mldsa65_seed,omitempty"`
}

type privateKeys struct {
	ES256 []byte `json:"es256_pkcs8"`
	MLDSA []byte `json:"mldsa65_seed"`
}

type stored struct {
	Master []byte      `json:"master"`
	Sets   []storedSet `json:"key_sets"`
	// changes the database does not have yet: written with the change itself, taken out once it has them
	Unrecorded []Pending `json:"unrecorded,omitempty"`
}

// publicSet is a key set as read: what is published, and the private keys where the file holds them inline.
type publicSet struct {
	storedSet
	ec *ecdsa.PublicKey
	pq *mldsa.PublicKey
}

// Ring holds the keys. One made from a directory reads keys.json again at every use, so that a key command takes
// effect in every running copy at its next request. The master secret is read once and never changes.
type Ring struct {
	dir    string // "": the ring lives in memory (tests)
	master []byte

	mu     sync.Mutex
	raw    []byte // keys.json as last parsed
	sets   []publicSet
	signer *evidence.SigningKeys // the loaded private keys of one set
}

// ErrNoSigner is that no key set may sign.
var ErrNoSigner = errors.New("no active signing key set")

func newSet(now time.Time, status string) (storedSet, error) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return storedSet{}, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		return storedSet{}, err
	}
	pq, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return storedSet{}, err
	}
	id := make([]byte, 6)
	rand.Read(id)
	return storedSet{ID: fmt.Sprintf("ks_%x", id), Status: status,
		NotBefore: now.Add(-24 * time.Hour).Unix(), NotAfter: now.AddDate(1, 0, 0).Unix(),
		ES256: der, MLDSA: pq.Bytes()}, nil
}

// generate makes a new ring with one active key set, usable from a day before now.
func generate(now time.Time) (stored, error) {
	set, err := newSet(now, "active")
	if err != nil {
		return stored{}, err
	}
	master := make([]byte, 32)
	rand.Read(master)
	return stored{Master: master, Sets: []storedSet{set}}, nil
}

// New builds an in-memory ring (tests).
func New(now time.Time) (*Ring, error) {
	s, err := generate(now)
	if err != nil {
		return nil, err
	}
	sets, err := publics(s.Sets)
	if err != nil {
		return nil, err
	}
	return &Ring{master: s.Master, sets: sets}, nil
}

// Exists says whether dir holds a key file.
func Exists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "keys.json"))
	return !errors.Is(err, fs.ErrNotExist)
}

// LoadOrCreate reads dir/keys.json, creating it (mode 0600) the first time. A caller that has a database first
// makes sure that it does not already belong to another key file.
func LoadOrCreate(dir string) (*Ring, error) {
	if !Exists(dir) {
		if err := create(dir); err != nil {
			return nil, err
		}
	}
	return Load(dir)
}

// Load reads an existing dir/keys.json.
func Load(dir string) (*Ring, error) {
	s, raw, err := read(dir)
	if err != nil {
		return nil, err
	}
	sets, err := publics(s.Sets)
	if err != nil {
		return nil, err
	}
	return &Ring{dir: dir, master: s.Master, raw: raw, sets: sets}, nil
}

func create(dir string) error {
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
	tmp, err := temporary(dir, raw)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	// Link fails if another process created the file first; then theirs is used.
	if err := os.Link(tmp, filepath.Join(dir, "keys.json")); err != nil && !Exists(dir) {
		return err
	}
	return syncDir(dir)
}

// syncDir makes a rename or a delete in dir last through a power cut.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// temporary writes raw to a new file (mode 0600) in dir.
func temporary(dir string, raw []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, "keys-*")
	if err != nil {
		return "", err
	}
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// replace puts raw at path, all of it or nothing.
func replace(path string, raw []byte) error {
	tmp, err := temporary(filepath.Dir(path), raw)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func read(dir string) (stored, []byte, error) {
	var s stored
	raw, err := os.ReadFile(filepath.Join(dir, "keys.json"))
	if err != nil {
		return s, nil, err
	}
	if err := json.Unmarshal(raw, &s); err != nil || len(s.Master) != 32 || len(s.Sets) == 0 {
		return s, nil, errors.New("key file is damaged or incomplete")
	}
	return s, raw, nil
}

func parsePrivate(es256, seed []byte) (*ecdsa.PrivateKey, *mldsa.PrivateKey, error) {
	k, err := x509.ParsePKCS8PrivateKey(es256)
	if err != nil {
		return nil, nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("not an ECDSA key")
	}
	pq, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	return ec, pq, err
}

func publics(sets []storedSet) ([]publicSet, error) {
	out := make([]publicSet, 0, len(sets))
	for _, set := range sets {
		p := publicSet{storedSet: set}
		var err error
		if len(set.ES256Public) > 0 {
			if p.ec, err = ecdsa.ParseUncompressedPublicKey(elliptic.P256(), set.ES256Public); err != nil {
				return nil, err
			}
			if p.pq, err = mldsa.NewPublicKey(mldsa.MLDSA65(), set.MLDSAPublic); err != nil {
				return nil, err
			}
		} else {
			ec, pq, err := parsePrivate(set.ES256, set.MLDSA)
			if err != nil {
				return nil, err
			}
			p.ec, p.pq = &ec.PublicKey, pq.PublicKey()
		}
		out = append(out, p)
	}
	return out, nil
}

// refresh reads keys.json again. A file that cannot be read or parsed, or that names another master secret, is an
// error: what was read before is not trusted in its place. The caller holds r.mu.
func (r *Ring) refresh() error {
	if r.dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(r.dir, "keys.json"))
	if err != nil {
		return fmt.Errorf("key file cannot be read: %w", err)
	}
	if bytes.Equal(raw, r.raw) {
		return nil
	}
	var s stored
	if err := json.Unmarshal(raw, &s); err != nil || !bytes.Equal(s.Master, r.master) || len(s.Sets) == 0 {
		return errors.New("key file is damaged or was replaced")
	}
	sets, err := publics(s.Sets)
	if err != nil {
		return fmt.Errorf("key file is damaged: %w", err)
	}
	r.raw, r.sets, r.signer = raw, sets, nil
	return nil
}

// SetStatus changes a key set's state in an in-memory ring (tests).
func (r *Ring) SetStatus(id, status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sets {
		if r.sets[i].ID == id {
			r.sets[i].Status = status
		}
	}
}

// private gives the signing keys of one set.
func (r *Ring) private(set publicSet) (evidence.SigningKeys, error) {
	if r.signer != nil && r.signer.KeySet == set.ID {
		return *r.signer, nil
	}
	p := privateKeys{set.ES256, set.MLDSA}
	if len(p.ES256) == 0 {
		raw, err := os.ReadFile(privatePath(r.dir, set.ID))
		if err != nil {
			return evidence.SigningKeys{}, err
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return evidence.SigningKeys{}, errors.New("private key file is damaged")
		}
	}
	ec, pq, err := parsePrivate(p.ES256, p.MLDSA)
	if err != nil {
		return evidence.SigningKeys{}, err
	}
	if !ec.PublicKey.Equal(set.ec) || !pq.PublicKey().Equal(set.pq) {
		return evidence.SigningKeys{}, errors.New("private keys are not the published ones")
	}
	r.signer = &evidence.SigningKeys{KeySet: set.ID, ES256: ec, MLDSA: pq}
	return *r.signer, nil
}

func privatePath(dir, id string) string {
	return filepath.Join(dir, "private", filepath.Base(id)+".json")
}

// Sign signs claims with the active set, unless it is among the revoked ones. Only picking the keys holds the
// ring's lock: signatures are made side by side.
func (r *Ring) Sign(c evidence.Claims, revoked []string) (evidence.Token, error) {
	k, err := r.signingKeys(c.Iat, revoked)
	if err != nil {
		return evidence.Token{}, err
	}
	return evidence.Sign(c, k)
}

func (r *Ring) signingKeys(iat int64, revoked []string) (k evidence.SigningKeys, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// twice: a command may have deleted the private file between the two reads of one rotation
	for attempt := 0; attempt < 2; attempt++ {
		if err = r.refresh(); err != nil {
			return k, err
		}
		err = ErrNoSigner
		for _, s := range r.sets {
			if s.Status != "active" || slices.Contains(revoked, s.ID) || iat < s.NotBefore || iat > s.NotAfter {
				continue
			}
			if k, err = r.private(s); err == nil {
				return k, nil
			}
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	return k, err
}

// Published is the public key document. A set named in revoked is revoked whatever the file says.
func (r *Ring) Published(revoked []string) (evidence.KeySetDocument, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	doc := evidence.KeySetDocument{Keys: []evidence.JWK{}, KeySets: []evidence.KeySet{}}
	if err := r.refresh(); err != nil {
		return doc, err
	}
	for _, s := range r.sets {
		ecJWK, pqJWK := evidence.PublicJWKs(s.ID, s.ec, s.pq)
		doc.Keys = append(doc.Keys, ecJWK, pqJWK)
		status := s.Status
		if slices.Contains(revoked, s.ID) {
			status = "revoked"
		}
		doc.KeySets = append(doc.KeySets, evidence.KeySet{ID: s.ID, Profile: evidence.Profile, ES256Kid: ecJWK.Kid,
			MLDSAKid: pqJWK.Kid, Status: status, NotBefore: s.NotBefore, NotAfter: s.NotAfter})
	}
	return doc, nil
}

// Fingerprint names the master secret without giving it away.
func (r *Ring) Fingerprint() []byte { return r.MAC("installation") }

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
