// Package oidcrptest provides a fake OpenID Connect provider for tests: a
// loopback HTTP server with discovery, a JSON Web Key Set, an authorization
// endpoint that signs the configured user in at once, and a token endpoint
// that checks the client, the redirect URL and the PKCE verifier. Its ID
// tokens can be forged on purpose (wrong issuer, audience, nonce, signing key
// or expiry) to exercise a relying party's refusals.
package oidcrptest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"
)

const keyID = "fake-key"

// User is who the fake provider signs in.
type User struct {
	Subject  string
	Username string
	Email    string
	Groups   []string
	AMR      []string
	ACR      string
}

// Forgery alters the next ID tokens so a relying party must refuse them.
// The zero value issues honest tokens.
type Forgery struct {
	// Issuer replaces the "iss" claim.
	Issuer string
	// Audience replaces the "aud" claim.
	Audience string
	// Nonce replaces the "nonce" claim.
	Nonce string
	// ForeignKey signs with a key that is not in the published key set.
	ForeignKey bool
	// Expired issues a token that expired an hour ago.
	Expired bool
}

// Provider is a running fake OIDC provider.
type Provider struct {
	srv          *httptest.Server
	key, foreign *rsa.PrivateKey
	clientID     string
	clientSecret string

	mu      sync.Mutex
	user    User
	forgery Forgery
	down    bool
	// tokenErrorBody, when set, is answered by the token endpoint with 400.
	tokenErrorBody string
	// omitAuthTime leaves the "auth_time" claim out of ID tokens.
	omitAuthTime bool
	grants       map[string]grant
	// now is the provider's clock for iat, exp and auth_time.
	now func() time.Time
}

type grant struct {
	nonce, challenge, redirectURI string
	user                          User
}

// New starts a fake provider for one client. An empty clientSecret accepts
// a public client. Close it when done.
func New(clientID, clientSecret string) (*Provider, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	foreign, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	p := &Provider{key: key, foreign: foreign, clientID: clientID, clientSecret: clientSecret, grants: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /keys", p.keys)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		down := p.down
		p.mu.Unlock()
		if down {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	return p, nil
}

// Issuer returns the provider's issuer URL.
func (p *Provider) Issuer() string { return p.srv.URL }

// Close stops the provider.
func (p *Provider) Close() { p.srv.Close() }

// SetUser sets who the next sign-ins authenticate as.
func (p *Provider) SetUser(u User) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.user = u
}

// SetClock makes the provider stamp iat, exp and auth_time from now, so a
// relying party with its own test clock sees sign-ins happen at that time.
func (p *Provider) SetClock(now func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = now
}

// SetOmitAuthTime makes the ID tokens issued from now on carry no
// "auth_time" claim, as a provider does when it was not asked for one.
func (p *Provider) SetOmitAuthTime(omit bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.omitAuthTime = omit
}

// SetForgery alters the ID tokens issued from now on.
func (p *Provider) SetForgery(f Forgery) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.forgery = f
}

// SetDown makes every endpoint answer 503 while down is true.
func (p *Provider) SetDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
}

// SetTokenError makes the token endpoint answer 400 with body (an OAuth
// error JSON document, or anything else); empty restores normal answers.
func (p *Provider) SetTokenError(body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokenErrorBody = body
}

// Authorize plays the browser at the provider: it requests authURL and
// returns the callback URL the provider redirects to, carrying code and
// state.
func (p *Provider) Authorize(authURL string) (*url.URL, error) {
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Get(authURL) //nolint:noctx // test helper against a loopback server
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusFound {
		return nil, fmt.Errorf("authorize: %s", resp.Status)
	}
	return url.Parse(resp.Header.Get("Location"))
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                p.srv.URL,
		"authorization_endpoint":                p.srv.URL + "/authorize",
		"token_endpoint":                        p.srv.URL + "/token",
		"jwks_uri":                              p.srv.URL + "/keys",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (p *Provider) keys(w http.ResponseWriter, _ *http.Request) {
	pub := p.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "kid": keyID, "use": "sig", "alg": "RS256",
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, err := url.Parse(q.Get("redirect_uri"))
	switch {
	case q.Get("client_id") != p.clientID:
		http.Error(w, "unknown client", http.StatusBadRequest)
		return
	case err != nil || redirect.Host == "":
		http.Error(w, "bad redirect_uri", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "":
		http.Error(w, "code flow with S256 PKCE required", http.StatusBadRequest)
		return
	}
	code := randomString()
	p.mu.Lock()
	p.grants[code] = grant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirectURI: redirect.String(), user: p.user}
	p.mu.Unlock()
	cb := *redirect
	cq := cb.Query()
	cq.Set("code", code)
	cq.Set("state", q.Get("state"))
	cb.RawQuery = cq.Encode()
	http.Redirect(w, r, cb.String(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		oauthError(w, "invalid_request")
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != p.clientID || subtle.ConstantTimeCompare([]byte(secret), []byte(p.clientSecret)) != 1 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		return
	}
	p.mu.Lock()
	errBody := p.tokenErrorBody
	g, found := p.grants[r.PostForm.Get("code")]
	delete(p.grants, r.PostForm.Get("code"))
	forgery := p.forgery
	clock := p.now
	omitAuthTime := p.omitAuthTime
	p.mu.Unlock()
	if errBody != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(errBody))
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !found || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != g.redirectURI ||
		b64(sum[:]) != g.challenge {
		oauthError(w, "invalid_grant")
		return
	}
	idToken, err := p.signIDToken(g, forgery, clock, omitAuthTime)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": randomString(), "token_type": "Bearer", "expires_in": 300, "id_token": idToken,
	})
}

func (p *Provider) signIDToken(g grant, f Forgery, clock func() time.Time, omitAuthTime bool) (string, error) {
	now := time.Now()
	if clock != nil {
		now = clock()
	}
	claims := map[string]any{
		"iss": p.srv.URL, "aud": p.clientID, "sub": g.user.Subject, "nonce": g.nonce,
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "auth_time": now.Unix(),
	}
	if omitAuthTime {
		delete(claims, "auth_time")
	}
	if g.user.Username != "" {
		claims["preferred_username"] = g.user.Username
	}
	if g.user.Email != "" {
		claims["email"] = g.user.Email
	}
	if g.user.Groups != nil {
		claims["groups"] = g.user.Groups
	}
	if g.user.AMR != nil {
		claims["amr"] = g.user.AMR
	}
	if g.user.ACR != "" {
		claims["acr"] = g.user.ACR
	}
	for k, v := range map[string]string{"iss": f.Issuer, "aud": f.Audience, "nonce": f.Nonce} {
		if v != "" {
			claims[k] = v
		}
	}
	if f.Expired {
		claims["iat"], claims["exp"] = now.Add(-2*time.Hour).Unix(), now.Add(-time.Hour).Unix()
	}
	key := p.key
	if f.ForeignKey {
		key = p.foreign
	}
	return signRS256(key, claims)
}

// signRS256 encodes claims as a compact JWS signed with RS256.
func signRS256(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": keyID})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("sign: " + err.Error())
	}
	return signing + "." + b64(sig), nil
}

func oauthError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randomString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return b64(b)
}
