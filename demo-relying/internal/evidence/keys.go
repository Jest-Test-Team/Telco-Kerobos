package evidence

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Cache and refetch limits of evidence spec sections 4 and 6.
const (
	maxKeyAge       = 60 * time.Second
	unknownKSPause  = 10 * time.Second
	maxKeyDocument  = 256 << 10
	keyFetchTimeout = 2 * time.Second
)

type publicKey struct {
	alg string
	key crypto.PublicKey
}

type keySet struct {
	profile, es256Kid, mldsaKid, status string
	notBefore, notAfter                 int64
}

type keyDocument struct {
	keys map[string]publicKey
	sets map[string]keySet
}

// KeyCache holds the published key set of the one configured issuer.
type KeyCache struct {
	URL    string
	Client *http.Client
	Now    func() time.Time

	mu         sync.Mutex
	doc        *keyDocument
	fetchedAt  time.Time // when the request that returned doc was sent
	lastUnknow time.Time
}

func (c *KeyCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// lookup returns the key set tgks from status information at most 60 s old.
func (c *KeyCache) lookup(ctx context.Context, tgks string) (*keyDocument, keySet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	if c.doc == nil || now.Sub(c.fetchedAt) >= maxKeyAge {
		if err := c.fetch(ctx); err != nil {
			return nil, keySet{}, fmt.Errorf("key status is older than 60 s and cannot be refreshed: %w", err)
		}
	}
	if set, ok := c.doc.sets[tgks]; ok {
		return c.doc, set, nil
	}
	if now.Sub(c.lastUnknow) >= unknownKSPause {
		c.lastUnknow = now
		if err := c.fetch(ctx); err != nil {
			return nil, keySet{}, fmt.Errorf("refetching keys: %w", err)
		}
		if set, ok := c.doc.sets[tgks]; ok {
			return c.doc, set, nil
		}
	}
	return nil, keySet{}, errors.New("key set is not published by the configured issuer")
}

func (c *KeyCache) fetch(ctx context.Context) error {
	sent := c.now()
	ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
	if err != nil {
		return err
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("key endpoint answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyDocument+1))
	if err != nil {
		return err
	}
	if len(body) > maxKeyDocument {
		return errors.New("key document is too large")
	}
	doc, err := parseKeyDocument(body)
	if err != nil {
		return fmt.Errorf("key document: %w", err)
	}
	c.doc, c.fetchedAt = doc, sent
	return nil
}

func parseKeyDocument(body []byte) (*keyDocument, error) {
	v, err := parseStrict(body)
	if err != nil {
		return nil, err
	}
	root, _ := v.(map[string]any)
	keys, ok1 := root["keys"].([]any)
	sets, ok2 := root["tg_key_sets"].([]any)
	if !ok1 || !ok2 {
		return nil, errors.New("keys or tg_key_sets is missing")
	}
	doc := &keyDocument{keys: map[string]publicKey{}, sets: map[string]keySet{}}
	seen := map[string]bool{}
	for _, raw := range keys {
		var bad error
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New("a key is not an object")
		}
		o := object{name: "key", m: m, err: &bad}
		kid := o.str("kid")
		if bad != nil {
			return nil, bad
		}
		if seen[kid] {
			return nil, errors.New("two keys share a kid")
		}
		seen[kid] = true
		// A key of an unknown or unusable kind is left out, so that only
		// evidence naming it fails.
		if use, ok := m["use"].(string); !ok || use != "sig" {
			continue
		}
		switch {
		case m["kty"] == "EC" && m["crv"] == "P-256" && m["alg"] == "ES256":
			x, errX := base64.RawURLEncoding.Strict().DecodeString(o.str("x"))
			y, errY := base64.RawURLEncoding.Strict().DecodeString(o.str("y"))
			if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
				continue
			}
			point := append(append([]byte{4}, x...), y...)
			pk, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
			if err != nil {
				continue
			}
			doc.keys[kid] = publicKey{"ES256", pk}
		case m["kty"] == "AKP" && m["alg"] == "ML-DSA-65":
			pub, err := base64.RawURLEncoding.Strict().DecodeString(o.str("pub"))
			if err != nil {
				continue
			}
			pk, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pub)
			if err != nil {
				continue
			}
			doc.keys[kid] = publicKey{"ML-DSA-65", pk}
		}
	}
	for _, raw := range sets {
		var bad error
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, errors.New("a key set is not an object")
		}
		o := object{name: "key set", m: m, err: &bad}
		id := o.str("tg_ks")
		set := keySet{
			profile: o.str("crypto_profile"), es256Kid: o.str("es256_kid"), mldsaKid: o.str("mldsa65_kid"),
			status: o.str("status"), notBefore: o.integer("not_before"), notAfter: o.integer("not_after"),
		}
		if bad != nil {
			return nil, bad
		}
		if _, dup := doc.sets[id]; dup {
			return nil, errors.New("two key sets share a tg_ks")
		}
		doc.sets[id] = set
	}
	return doc, nil
}
