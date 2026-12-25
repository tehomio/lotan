package huboidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// GitHub Actions OIDC defaults.
const (
	// GitHubIssuer is the iss of every GitHub Actions OIDC token.
	GitHubIssuer = "https://token.actions.githubusercontent.com"
	// GitHubJWKSURL is where GitHub publishes the token signing keys.
	GitHubJWKSURL = GitHubIssuer + "/.well-known/jwks"
	// HubAudience is the aud a job requests for the hub.
	HubAudience = "lotan-hub"

	defaultLeeway = time.Minute
	maxTokenBytes = 16 * 1024
)

// Claims are the verified claims of a GitHub Actions OIDC token.
type Claims struct {
	Issuer   string
	Subject  string
	Audience []string
	// Repository is owner/repo of the workflow run; Ref the ref it runs on
	// (refs/heads/main); WorkflowRef owner/repo/.github/workflows/<file>@<ref>.
	Repository  string
	Ref         string
	WorkflowRef string
	EventName   string
	// RunID is the workflow run id.
	RunID      string
	RunAttempt string
	Actor      string
	ExpiresAt  time.Time
	NotBefore  time.Time
	IssuedAt   time.Time
}

// Verifier verifies a bearer token as a GitHub Actions OIDC token for the
// hub: signature, iss, aud, exp and nbf.
type Verifier interface {
	Verify(ctx context.Context, token string) (Claims, error)
}

// KeySource resolves a JWS key id to its RSA public key.
type KeySource interface {
	PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error)
}

// GitHubVerifier is the Verifier for GitHub Actions tokens: RS256 signatures
// checked against Keys, the GitHub issuer, the hub audience, and exp and nbf
// with a small leeway.
type GitHubVerifier struct {
	// Keys resolves signing keys; a *JWKSKeySet on GitHubJWKSURL in
	// production.
	Keys KeySource
	// Issuer defaults to GitHubIssuer; Audience to HubAudience.
	Issuer   string
	Audience string
	// Leeway is the clock skew allowed on exp and nbf; zero means one minute.
	Leeway time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

// audience decodes aud as a string or a list of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

type payload struct {
	Iss         string       `json:"iss"`
	Sub         string       `json:"sub"`
	Aud         audience     `json:"aud"`
	Exp         *json.Number `json:"exp"`
	Nbf         *json.Number `json:"nbf"`
	Iat         *json.Number `json:"iat"`
	Repository  string       `json:"repository"`
	Ref         string       `json:"ref"`
	WorkflowRef string       `json:"workflow_ref"`
	EventName   string       `json:"event_name"`
	RunID       string       `json:"run_id"`
	RunAttempt  string       `json:"run_attempt"`
	Actor       string       `json:"actor"`
}

func numericDate(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// Verify implements Verifier.
func (g *GitHubVerifier) Verify(ctx context.Context, token string) (Claims, error) {
	if g == nil || g.Keys == nil {
		return Claims{}, errors.New("no OIDC signing keys are configured")
	}
	if len(token) > maxTokenBytes {
		return Claims{}, errors.New("token too large")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, errors.New("not a compact JWS")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Claims{}, errors.New("malformed JWS header")
	}
	var h jwsHeader
	if err := json.Unmarshal(hb, &h); err != nil {
		return Claims{}, errors.New("malformed JWS header")
	}
	if h.Alg != "RS256" {
		return Claims{}, fmt.Errorf("unsupported JWS alg %q", h.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return Claims{}, errors.New("malformed JWS signature")
	}
	key, err := g.Keys.PublicKey(ctx, h.Kid)
	if err != nil {
		return Claims{}, fmt.Errorf("signing key %q: %w", h.Kid, err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return Claims{}, errors.New("bad JWS signature")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Claims{}, errors.New("malformed JWS payload")
	}
	dec := json.NewDecoder(strings.NewReader(string(pb)))
	dec.UseNumber()
	var p payload
	if err := dec.Decode(&p); err != nil {
		return Claims{}, errors.New("malformed JWS payload")
	}
	issuer, aud := g.Issuer, g.Audience
	if issuer == "" {
		issuer = GitHubIssuer
	}
	if aud == "" {
		aud = HubAudience
	}
	leeway := g.Leeway
	if leeway <= 0 {
		leeway = defaultLeeway
	}
	now := time.Now()
	if g.Now != nil {
		now = g.Now()
	}
	exp, hasExp := numericDate(p.Exp)
	nbf, hasNbf := numericDate(p.Nbf)
	iat, _ := numericDate(p.Iat)
	switch {
	case p.Iss != issuer:
		return Claims{}, fmt.Errorf("issuer %q is not %q", p.Iss, issuer)
	case !slices.Contains(p.Aud, aud):
		return Claims{}, fmt.Errorf("audience is not %q", aud)
	case !hasExp:
		return Claims{}, errors.New("token has no exp")
	case !now.Before(exp.Add(leeway)):
		return Claims{}, errors.New("token expired")
	case hasNbf && now.Add(leeway).Before(nbf):
		return Claims{}, errors.New("token not yet valid")
	}
	return Claims{
		Issuer: p.Iss, Subject: p.Sub, Audience: p.Aud,
		Repository: p.Repository, Ref: p.Ref, WorkflowRef: p.WorkflowRef, EventName: p.EventName,
		RunID: p.RunID, RunAttempt: p.RunAttempt, Actor: p.Actor,
		ExpiresAt: exp, NotBefore: nbf, IssuedAt: iat,
	}, nil
}
