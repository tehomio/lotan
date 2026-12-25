package huboidc

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"
)

const (
	defaultJWKSMinRefresh = time.Minute
	maxJWKSBytes          = 1 << 20
)

// JWKSKeySet is a KeySource that fetches a JSON Web Key Set over HTTP and
// caches its RSA keys. An unknown key id refetches the set, at most once per
// MinRefresh, so a key rotation is picked up without a restart.
type JWKSKeySet struct {
	// URL is the JWKS location (GitHubJWKSURL).
	URL string
	// Client defaults to a client with a 10 second timeout.
	Client *http.Client
	// MinRefresh bounds refetches; zero means one minute.
	MinRefresh time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// PublicKey implements KeySource.
func (k *JWKSKeySet) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	now := time.Now
	if k.Now != nil {
		now = k.Now
	}
	minRefresh := k.MinRefresh
	if minRefresh <= 0 {
		minRefresh = defaultJWKSMinRefresh
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if key := k.keys[kid]; key != nil {
		return key, nil
	}
	if k.keys != nil && now().Sub(k.fetchedAt) < minRefresh {
		return nil, errors.New("unknown key id")
	}
	keys, err := k.fetch(ctx)
	k.fetchedAt = now()
	if err != nil {
		return nil, err
	}
	k.keys = keys
	if key := keys[kid]; key != nil {
		return key, nil
	}
	return nil, errors.New("unknown key id")
}

func (k *JWKSKeySet) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	client := k.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("jwks request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching jwks: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching jwks: HTTP %d", resp.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJWKSBytes)).Decode(&set); err != nil {
		return nil, fmt.Errorf("decoding jwks: %w", err)
	}
	out := map[string]*rsa.PublicKey{}
	for _, key := range set.Keys {
		if key.Kty != "RSA" || (key.Use != "" && key.Use != "sig") {
			continue
		}
		pub, err := rsaKey(key.N, key.E)
		if err != nil {
			continue
		}
		out[key.Kid] = pub
	}
	return out, nil
}

func rsaKey(n64, e64 string) (*rsa.PublicKey, error) {
	nb, err := base64.RawURLEncoding.DecodeString(n64)
	if err != nil || len(nb) == 0 {
		return nil, errors.New("bad modulus")
	}
	eb, err := base64.RawURLEncoding.DecodeString(e64)
	if err != nil || len(eb) == 0 || len(eb) > 4 {
		return nil, errors.New("bad exponent")
	}
	e := 0
	for _, b := range eb {
		e = e<<8 | int(b)
	}
	if e < 3 {
		return nil, errors.New("bad exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}, nil
}
