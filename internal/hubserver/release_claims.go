package hubserver

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// Operator steps in locked CI jobs (supervisor-release-control design §6):
// the hub dispatches a target's workflow with the step id and a one-time
// nonce, and the job claims its step and later reports its result with a
// GitHub Actions OIDC token. These two routes form the "oidc" auth tier:
// they accept only such a token, and every other route refuses it.

// GitHub Actions OIDC defaults.
const (
	// GitHubOIDCIssuer is the iss of every GitHub Actions OIDC token.
	GitHubOIDCIssuer = "https://token.actions.githubusercontent.com"
	// GitHubOIDCJWKSURL is where GitHub publishes the token signing keys.
	GitHubOIDCJWKSURL = GitHubOIDCIssuer + "/.well-known/jwks"
	// ReleaseOIDCAudience is the aud a job requests for the hub.
	ReleaseOIDCAudience = "lotan-hub"
	// ReleaseStepEvent is the only event_name that may claim a step.
	ReleaseStepEvent = "workflow_dispatch"
	// DefaultReleaseStepRef is the ref an operator workflow must run on when
	// its target names none.
	DefaultReleaseStepRef = "refs/heads/main"

	// RoleOIDC is the Principal role of a verified GitHub Actions OIDC token,
	// valid only on the release step routes.
	RoleOIDC = "oidc"

	defaultOIDCLeeway      = time.Minute
	defaultJWKSMinRefresh  = time.Minute
	maxJWKSBytes           = 1 << 20
	maxOIDCTokenBytes      = 16 * 1024
	maxPlanAddresses       = 1000
	maxPlanAddressBytes    = 512
	maxStepSummaryBytes    = 2048
	releaseNonceHashPrefix = "sha256:"

	actionReleaseStepClaim  = "release_step.claim"
	actionReleaseStepResult = "release_step.result"
)

// errOIDC is the 401 reason for a token that is not a valid GitHub Actions
// OIDC token for the hub; it never names the token.
var errOIDC = errors.New("release step routes accept only a valid GitHub Actions OIDC token for the hub")

// OIDCClaims are the verified claims of a GitHub Actions OIDC token.
type OIDCClaims struct {
	Issuer   string
	Subject  string
	Audience []string
	// Repository is owner/repo of the workflow run; Ref the ref it runs on
	// (refs/heads/main); WorkflowRef owner/repo/.github/workflows/<file>@<ref>.
	Repository  string
	Ref         string
	WorkflowRef string
	EventName   string
	// RunID is the workflow run id, stored as the step's external_ref.
	RunID      string
	RunAttempt string
	Actor      string
	ExpiresAt  time.Time
	NotBefore  time.Time
	IssuedAt   time.Time
}

// OIDCVerifier verifies a bearer token as a GitHub Actions OIDC token for the
// hub: signature, iss, aud, exp and nbf.
type OIDCVerifier interface {
	Verify(ctx context.Context, token string) (OIDCClaims, error)
}

// OIDCKeySource resolves a JWS key id to its RSA public key.
type OIDCKeySource interface {
	PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error)
}

// GitHubOIDC is the OIDCVerifier for GitHub Actions tokens: RS256 signatures
// checked against Keys, the GitHub issuer, the hub audience, and exp and nbf
// with a small leeway.
type GitHubOIDC struct {
	// Keys resolves signing keys; a *JWKSKeySet on GitHubOIDCJWKSURL in
	// production.
	Keys OIDCKeySource
	// Issuer defaults to GitHubOIDCIssuer; Audience to ReleaseOIDCAudience.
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

// oidcAudience decodes aud as a string or a list of strings.
type oidcAudience []string

func (a *oidcAudience) UnmarshalJSON(b []byte) error {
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

type oidcPayload struct {
	Iss         string       `json:"iss"`
	Sub         string       `json:"sub"`
	Aud         oidcAudience `json:"aud"`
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

// Verify implements OIDCVerifier.
func (g *GitHubOIDC) Verify(ctx context.Context, token string) (OIDCClaims, error) {
	if g == nil || g.Keys == nil {
		return OIDCClaims{}, errors.New("no OIDC signing keys are configured")
	}
	if len(token) > maxOIDCTokenBytes {
		return OIDCClaims{}, errors.New("token too large")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return OIDCClaims{}, errors.New("not a compact JWS")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return OIDCClaims{}, errors.New("malformed JWS header")
	}
	var h jwsHeader
	if err := json.Unmarshal(hb, &h); err != nil {
		return OIDCClaims{}, errors.New("malformed JWS header")
	}
	if h.Alg != "RS256" {
		return OIDCClaims{}, fmt.Errorf("unsupported JWS alg %q", h.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return OIDCClaims{}, errors.New("malformed JWS signature")
	}
	key, err := g.Keys.PublicKey(ctx, h.Kid)
	if err != nil {
		return OIDCClaims{}, fmt.Errorf("signing key %q: %w", h.Kid, err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return OIDCClaims{}, errors.New("bad JWS signature")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return OIDCClaims{}, errors.New("malformed JWS payload")
	}
	dec := json.NewDecoder(strings.NewReader(string(pb)))
	dec.UseNumber()
	var p oidcPayload
	if err := dec.Decode(&p); err != nil {
		return OIDCClaims{}, errors.New("malformed JWS payload")
	}
	issuer, audience := g.Issuer, g.Audience
	if issuer == "" {
		issuer = GitHubOIDCIssuer
	}
	if audience == "" {
		audience = ReleaseOIDCAudience
	}
	leeway := g.Leeway
	if leeway <= 0 {
		leeway = defaultOIDCLeeway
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
		return OIDCClaims{}, fmt.Errorf("issuer %q is not %q", p.Iss, issuer)
	case !slices.Contains(p.Aud, audience):
		return OIDCClaims{}, fmt.Errorf("audience is not %q", audience)
	case !hasExp:
		return OIDCClaims{}, errors.New("token has no exp")
	case !now.Before(exp.Add(leeway)):
		return OIDCClaims{}, errors.New("token expired")
	case hasNbf && now.Add(leeway).Before(nbf):
		return OIDCClaims{}, errors.New("token not yet valid")
	}
	return OIDCClaims{
		Issuer: p.Iss, Subject: p.Sub, Audience: p.Aud,
		Repository: p.Repository, Ref: p.Ref, WorkflowRef: p.WorkflowRef, EventName: p.EventName,
		RunID: p.RunID, RunAttempt: p.RunAttempt, Actor: p.Actor,
		ExpiresAt: exp, NotBefore: nbf, IssuedAt: iat,
	}, nil
}

// JWKSKeySet is an OIDCKeySource that fetches a JSON Web Key Set over HTTP
// and caches its RSA keys. An unknown key id refetches the set, at most once
// per MinRefresh, so a key rotation is picked up without a restart.
type JWKSKeySet struct {
	// URL is the JWKS location (GitHubOIDCJWKSURL).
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

// PublicKey implements OIDCKeySource.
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

// ReleaseOperatorTarget is the trusted configuration of one operator target
// (--supervisor-config operator_targets): the repository and workflow file
// whose workflow_dispatch run may claim the target's steps, on Ref.
type ReleaseOperatorTarget struct {
	Repository string
	Workflow   string
	// Ref defaults to DefaultReleaseStepRef.
	Ref string
}

func (t ReleaseOperatorTarget) ref() string {
	if r := strings.TrimSpace(t.Ref); r != "" {
		return r
	}
	return DefaultReleaseStepRef
}

// workflowRef is the workflow_ref claim a run of t carries.
func (t ReleaseOperatorTarget) workflowRef() string {
	return strings.TrimSpace(t.Repository) + "/.github/workflows/" + strings.TrimSpace(t.Workflow) + "@" + t.ref()
}

// workflowRefMatches reports whether ref is t's workflow_ref. Only the
// repository owner/name compares case-insensitively (GitHub treats it so);
// the workflow path and the ref compare exactly.
func (t ReleaseOperatorTarget) workflowRefMatches(ref string) bool {
	repo := strings.TrimSpace(t.Repository)
	if len(ref) < len(repo) || !strings.EqualFold(ref[:len(repo)], repo) {
		return false
	}
	want := t.workflowRef()
	return ref[len(repo):] == want[len(repo):]
}

// mismatch reports why claims are not a workflow_dispatch run of t on its
// ref, or "" when they are.
func (t ReleaseOperatorTarget) mismatch(c OIDCClaims) string {
	switch {
	case strings.TrimSpace(t.Repository) == "" || strings.TrimSpace(t.Workflow) == "":
		return "the operator target has no configured workflow"
	case !strings.EqualFold(c.Repository, strings.TrimSpace(t.Repository)):
		return fmt.Sprintf("repository %q is not the target's %q", c.Repository, t.Repository)
	case c.Ref != t.ref():
		return fmt.Sprintf("ref %q is not %q", c.Ref, t.ref())
	case !t.workflowRefMatches(c.WorkflowRef):
		return fmt.Sprintf("workflow_ref %q is not %q", c.WorkflowRef, t.workflowRef())
	case c.EventName != ReleaseStepEvent:
		return fmt.Sprintf("event_name %q is not %q", c.EventName, ReleaseStepEvent)
	}
	return ""
}

// Keys of an operator step's detail_json shared by the release controller
// (internal/hubsupervisor) and the claim and result routes. The controller
// owns every key but the three the routes write (claim, plan and result)
// and keeps those whenever it rewrites the detail.
const (
	// ReleaseStepNonceHashKey holds ReleaseNonceHash of the step's nonce; the
	// run view never shows it.
	ReleaseStepNonceHashKey = "nonce_hash"
	ReleaseStepClaimKey     = "claim"
	ReleaseStepClaimHeldKey = "claim_held"
	ReleaseStepPlanKey      = "plan"
	ReleaseStepResultKey    = "result"
)

// ReleaseStepDetail is the part of an operator step's hub_release_steps
// detail_json the claim and result routes read and write. The release
// controller writes Target, NonceHash (from NewReleaseStepNonce) and
// DispatchedAt when it saves the step as dispatched (before dispatching the
// workflow); the routes add Claim, Plan and Result. Other keys of
// detail_json are kept.
type ReleaseStepDetail struct {
	// Target names the operator target (from the approved plan).
	Target string `json:"target"`
	// NonceHash is ReleaseNonceHash of the one-time nonce sent with the
	// dispatch; the controller clears it to void the nonce.
	NonceHash    string    `json:"nonce_hash,omitempty"`
	DispatchedAt time.Time `json:"dispatched_at,omitzero"`
	// Claim records the run that claimed the step.
	Claim *ReleaseStepClaim `json:"claim,omitempty"`
	// Plan is a Terraform job's reported plan: counts and addresses only.
	Plan *ReleaseStepPlan `json:"plan,omitempty"`
	// Result is the job's reported outcome.
	Result *ReleaseStepResult `json:"result,omitempty"`
	// WorkflowRepo is the hub repository the controller dispatched the
	// target's workflow in; the claim checks its holds too.
	WorkflowRepo string `json:"workflow_repo,omitempty"`
}

// ReleaseStepClaim records who claimed an operator step.
type ReleaseStepClaim struct {
	RunID       string    `json:"runId"`
	RunAttempt  string    `json:"runAttempt,omitempty"`
	Repository  string    `json:"repository"`
	WorkflowRef string    `json:"workflowRef"`
	Actor       string    `json:"actor,omitempty"`
	ClaimedAt   time.Time `json:"claimedAt"`
}

// ReleaseStepPlan is a Terraform plan's counts and resource addresses; it
// never carries values.
type ReleaseStepPlan struct {
	Add       int      `json:"add"`
	Change    int      `json:"change"`
	Destroy   int      `json:"destroy"`
	Addresses []string `json:"addresses,omitempty"`
}

// ReleaseStepResult is a job's reported outcome.
type ReleaseStepResult struct {
	Status     string    `json:"status"`
	Summary    string    `json:"summary,omitempty"`
	ReportedAt time.Time `json:"reportedAt"`
}

// NewReleaseStepNonce returns a fresh one-time nonce for an operator step
// dispatch and its ReleaseNonceHash; the controller stores only the hash.
func NewReleaseStepNonce() (nonce, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	nonce = hex.EncodeToString(b[:])
	return nonce, ReleaseNonceHash(nonce), nil
}

// ReleaseNonceHash is "sha256:<hex>" of nonce.
func ReleaseNonceHash(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return releaseNonceHashPrefix + hex.EncodeToString(sum[:])
}

// ReadReleaseStepDetail decodes the ReleaseStepDetail of a step's
// detail_json; an empty detail is the zero value.
func ReadReleaseStepDetail(detailJSON string) (ReleaseStepDetail, error) {
	var d ReleaseStepDetail
	if strings.TrimSpace(detailJSON) == "" {
		return d, nil
	}
	if err := json.Unmarshal([]byte(detailJSON), &d); err != nil {
		return ReleaseStepDetail{}, err
	}
	return d, nil
}

// mergeStepDetail writes the given keys into detailJSON, keeping the others.
func mergeStepDetail(detailJSON string, set map[string]any) (string, error) {
	obj := map[string]json.RawMessage{}
	if strings.TrimSpace(detailJSON) != "" {
		if err := json.Unmarshal([]byte(detailJSON), &obj); err != nil {
			return "", err
		}
	}
	for k, v := range set {
		b, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		obj[k] = b
	}
	b, err := json.Marshal(obj)
	return string(b), err
}

// oidcClaimsKey carries the verified OIDCClaims of a release step request.
type oidcClaimsKey struct{}

func oidcClaimsFrom(ctx context.Context) (OIDCClaims, bool) {
	c, ok := ctx.Value(oidcClaimsKey{}).(OIDCClaims)
	return c, ok
}

// releaseStepRoute reports whether r targets POST
// /api/v1/release-steps/{stepId}/claim or /result: the oidc auth tier.
func releaseStepRoute(r *http.Request) (action string, ok bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, canonical := apiSegments(r)
	if !canonical || len(seg) != 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "release-steps" {
		return "", false
	}
	switch seg[4] {
	case "claim":
		return actionReleaseStepClaim, true
	case "result":
		return actionReleaseStepResult, true
	}
	return "", false
}

// authenticateOIDC is the oidc auth tier: the request must carry a GitHub
// Actions OIDC token that Options.ReleaseOIDC verifies. Hub tokens, session
// cookies and --insecure-no-auth never admit these routes. A refusal is
// audited as denied and answered 401 (503 when no verifier is configured).
func (s *Server) authenticateOIDC(w http.ResponseWriter, r *http.Request, action string) (*http.Request, bool) {
	target := r.PathValue("stepId")
	if seg, ok := apiSegments(r); ok && len(seg) == 5 {
		target = seg[3]
	}
	deny := func(reason string) {
		s.auditBestEffort(r, AuditEvent{Action: action, Target: target, Outcome: AuditDenied, Reason: reason})
	}
	if s.opts.ReleaseOIDC == nil {
		deny("no OIDC verifier is configured")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "release step claims are not configured on this hub")
		return r, false
	}
	tok, ok := bearer(r.Header.Get("Authorization"))
	if !ok || tok == "" {
		deny(errOIDC.Error())
		writeError(w, http.StatusUnauthorized, "unauthenticated", errOIDC.Error())
		return r, false
	}
	claims, err := s.opts.ReleaseOIDC.Verify(r.Context(), tok)
	if err != nil {
		deny(errOIDC.Error() + ": " + redact.Secrets(err.Error()))
		writeError(w, http.StatusUnauthorized, "unauthenticated", errOIDC.Error())
		return r, false
	}
	p := Principal{Role: RoleOIDC, Name: "github-actions:" + claims.Repository}
	ctx := context.WithValue(r.Context(), principalKey{}, p)
	ctx = context.WithValue(ctx, oidcClaimsKey{}, claims)
	return r.WithContext(ctx), true
}

type releaseStepClaimRequest struct {
	Nonce string `json:"nonce"`
}

type releaseStepClaimResponse struct {
	StepID      string `json:"stepId"`
	RunID       string `json:"runId"`
	HubRepoID   string `json:"hubRepoId"`
	Target      string `json:"target"`
	Repository  string `json:"repository"`
	Workflow    string `json:"workflow"`
	ExternalRef string `json:"externalRef"`
}

// releaseStepCtx is the step, its run and operator target a release step
// route acts on.
type releaseStepCtx struct {
	st     hubstore.Store
	step   hubstore.ReleaseStep
	run    hubstore.ReleaseRun
	detail ReleaseStepDetail
	target ReleaseOperatorTarget
	claims OIDCClaims
	ev     AuditEvent
}

// loadReleaseStep resolves the step of a release step route and checks that
// the caller's OIDC token is a workflow_dispatch run of its configured
// target. On failure it has audited and written the refusal.
func (s *Server) loadReleaseStep(w http.ResponseWriter, r *http.Request, action string) (releaseStepCtx, bool) {
	stepID := r.PathValue("stepId")
	c := releaseStepCtx{ev: AuditEvent{Action: action, Target: stepID}}
	claims, ok := oidcClaimsFrom(r.Context())
	if !ok {
		s.deny(w, r, c.ev, http.StatusUnauthorized, "unauthenticated", errOIDC.Error())
		return c, false
	}
	c.claims = claims
	c.ev.Detail = map[string]any{"repository": claims.Repository, "workflowRef": claims.WorkflowRef, "runId": claims.RunID, "eventName": claims.EventName}
	if s.opts.Store == nil {
		s.fail(w, r, c.ev, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
		return c, false
	}
	c.st = s.opts.Store
	step, err := c.st.GetReleaseStep(r.Context(), stepID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, c.ev, http.StatusNotFound, "release-step-not-found", "no such release step: "+stepID)
		return c, false
	case err != nil:
		s.failInternal(w, r, c.ev, err)
		return c, false
	}
	c.step = step
	run, err := c.st.GetReleaseRun(r.Context(), step.RunID)
	if err != nil {
		s.failInternal(w, r, c.ev, err)
		return c, false
	}
	c.run = run
	c.ev.Repo = run.HubRepoID
	if step.Kind != string(releasecontrol.StepOperator) {
		s.deny(w, r, c.ev, http.StatusConflict, "not-an-operator-step", fmt.Sprintf("release step %s is a %s step, not an operator step", stepID, step.Kind))
		return c, false
	}
	detail, err := ReadReleaseStepDetail(step.DetailJSON)
	if err != nil {
		s.failInternal(w, r, c.ev, fmt.Errorf("release step %s detail: %w", stepID, err))
		return c, false
	}
	c.detail = detail
	target, ok := s.operatorTarget(detail.Target)
	if !ok {
		s.deny(w, r, c.ev, http.StatusForbidden, "operator-target-unknown", fmt.Sprintf("operator target %q has no configured workflow", detail.Target))
		return c, false
	}
	c.target = target
	return c, true
}

// operatorTarget resolves a configured operator target.
func (s *Server) operatorTarget(name string) (ReleaseOperatorTarget, bool) {
	name = strings.TrimSpace(name)
	if name == "" || s.opts.ReleaseOperatorTargets == nil {
		return ReleaseOperatorTarget{}, false
	}
	return s.opts.ReleaseOperatorTargets(name)
}

// handleReleaseStepClaim serves POST /api/v1/release-steps/{stepId}/claim
// (oidc tier, design §6.3): a locked CI job claims its dispatched operator
// step with the step's one-time nonce. The hub checks the nonce hash in
// constant time, that the token is a workflow_dispatch run of the target's
// configured workflow on its ref, that the approved plan names the target,
// that the run is at this step and that no admin has taken over the release.
// It then moves the step from dispatched to running in one update, stores
// the token's run_id as external_ref and answers the target. A forged nonce
// is 401; any second claim is 409; every refusal is audited as denied.
func (s *Server) handleReleaseStepClaim(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadReleaseStep(w, r, actionReleaseStepClaim)
	if !ok {
		return
	}
	var body releaseStepClaimRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	nonce := strings.TrimSpace(body.Nonce)
	stored := strings.TrimSpace(c.detail.NonceHash)
	if nonce == "" || stored == "" ||
		subtle.ConstantTimeCompare([]byte(ReleaseNonceHash(nonce)), []byte(stored)) != 1 {
		s.deny(w, r, c.ev, http.StatusUnauthorized, "unauthenticated", "the step nonce does not match")
		return
	}
	if why := c.target.mismatch(c.claims); why != "" {
		s.deny(w, r, c.ev, http.StatusForbidden, "operator-workflow-mismatch", why)
		return
	}
	if strings.TrimSpace(c.claims.RunID) == "" {
		// Without a run_id the step would run with no run able to report it.
		s.deny(w, r, c.ev, http.StatusForbidden, "operator-workflow-mismatch", "the token carries no run_id")
		return
	}
	if c.step.Status != hubstore.ReleaseStepDispatched {
		s.deny(w, r, c.ev, http.StatusConflict, "release-step-claimed",
			fmt.Sprintf("release step %s is %s, not dispatched", c.step.StepID, c.step.Status))
		return
	}
	if !s.releaseRunAtStep(w, r, c) {
		return
	}
	now := s.auth.now()
	detail, err := mergeStepDetail(c.step.DetailJSON, map[string]any{ReleaseStepClaimKey: ReleaseStepClaim{
		RunID: c.claims.RunID, RunAttempt: c.claims.RunAttempt, Repository: c.claims.Repository,
		WorkflowRef: c.claims.WorkflowRef, Actor: c.claims.Actor, ClaimedAt: now,
	}})
	if err != nil {
		s.failInternal(w, r, c.ev, err)
		return
	}
	err = c.st.TransitionReleaseStepStatus(r.Context(), c.step.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepRunning, c.claims.RunID, detail, now)
	switch {
	case errors.Is(err, hubstore.ErrReleaseStepConflict):
		s.deny(w, r, c.ev, http.StatusConflict, "release-step-claimed", "release step "+c.step.StepID+" was claimed concurrently")
		return
	case err != nil:
		s.failInternal(w, r, c.ev, err)
		return
	}
	s.releaseStepReported(r.Context(), c.run, c.step.StepID)
	s.succeed(w, r, c.ev, http.StatusOK, releaseStepClaimResponse{
		StepID: c.step.StepID, RunID: c.run.RunID, HubRepoID: c.run.HubRepoID, Target: c.detail.Target,
		Repository: c.target.Repository, Workflow: c.target.Workflow, ExternalRef: c.claims.RunID,
	})
}

// releaseRunAtStep checks that c's run is current at c's step: its approved
// plan names the target, the run is in the state the plan's operator step
// runs in (the state of the step kind it follows), the step belongs to the
// run's attempt and is its earliest unfinished step, no admin owns the
// release, and no person's no stopped it since the dispatch
// (releaseClaimHeld). It fails closed: a run in any other state (rolling
// back, fixing, retrying, waiting for a person, finished, or at another step
// kind) is not at the step, so no target is released into a rollback
// (design §5).
func (s *Server) releaseRunAtStep(w http.ResponseWriter, r *http.Request, c releaseStepCtx) bool {
	control, err := releasecontrol.Parse([]byte(c.run.ControlJSON))
	if err != nil || strings.TrimSpace(c.run.ControlDigest) == "" || !control.CoversOperatorTarget(c.detail.Target) {
		s.deny(w, r, c.ev, http.StatusConflict, "operator-target-not-planned",
			fmt.Sprintf("the approved plan of release run %s does not name operator target %q", c.run.RunID, c.detail.Target))
		return false
	}
	if want, ok := control.OperatorStepState(c.detail.Target); !ok || c.run.State != string(want) {
		s.deny(w, r, c.ev, http.StatusConflict, "release-run-not-at-step",
			fmt.Sprintf("release run %s is %s, not executing the operator step for %q", c.run.RunID, c.run.State, c.detail.Target))
		return false
	}
	if c.step.Attempt != c.run.Attempt {
		s.deny(w, r, c.ev, http.StatusConflict, "release-run-not-at-step",
			fmt.Sprintf("release step %s belongs to attempt %d, the run is at attempt %d", c.step.StepID, c.step.Attempt, c.run.Attempt))
		return false
	}
	cur, err := c.st.FindUnfinishedReleaseStep(r.Context(), c.run.RunID, c.run.Attempt)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		s.failInternal(w, r, c.ev, err)
		return false
	}
	if err != nil || cur.StepID != c.step.StepID {
		s.deny(w, r, c.ev, http.StatusConflict, "release-run-not-at-step", fmt.Sprintf("release run %s is not at step %s", c.run.RunID, c.step.StepID))
		return false
	}
	owner, err := c.st.GetReleaseOwner(r.Context(), c.run.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		s.fail(w, r, c.ev, http.StatusServiceUnavailable, "unavailable", "release owner record is unreadable")
		return false
	case owner.OwnerRole == RoleAdmin:
		why := fmt.Sprintf("release for %s is owned by %s", c.run.HubRepoID, owner.OwnerName)
		s.recordClaimHeld(r.Context(), c, why)
		s.deny(w, r, c.ev, http.StatusConflict, codeReleaseOwnedByOther, why)
		return false
	}
	code, why, err := s.releaseClaimHeld(r.Context(), c)
	switch {
	case err != nil:
		s.fail(w, r, c.ev, http.StatusServiceUnavailable, "unavailable", "reading the release's holds and plans: "+err.Error())
		return false
	case why != "":
		s.recordClaimHeld(r.Context(), c, why)
		s.deny(w, r, c.ev, http.StatusConflict, code, why)
		return false
	}
	return true
}

// recordClaimHeld stamps ReleaseStepClaimHeldKey into c.step's detail_json while
// leaving the step dispatched, so the release controller knows the dispatched job's
// claim was refused under a hold and can reset and re-dispatch it once the hold lifts.
func (s *Server) recordClaimHeld(ctx context.Context, c releaseStepCtx, why string) {
	detail, err := mergeStepDetail(c.step.DetailJSON, map[string]any{ReleaseStepClaimHeldKey: why})
	if err != nil {
		return
	}
	_ = c.st.TransitionReleaseStepStatus(ctx, c.step.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepDispatched, c.step.ExternalRef, detail, s.auth.now())
}

// releaseClaimHeld is why a person's decision taken after the dispatch stops
// c's claim ("" when none), with the refusal code. It applies the release
// controller's own checks before an operator step: a deploy_hold on the
// run's repository or the workflow's repository; a release_hold on either,
// except the one the hub set for this run; the run's plan frozen or
// cancelled; or another open plan of the repository with an unresolved
// migration collision (a frozen one waits for the run and blocks nothing).
// The caller fails closed on err.
func (s *Server) releaseClaimHeld(ctx context.Context, c releaseStepCtx) (code, why string, err error) {
	seen := map[string]bool{}
	for _, id := range []string{c.run.HubRepoID, cmp.Or(strings.TrimSpace(c.detail.WorkflowRepo), strings.TrimSpace(c.step.TargetRepo))} {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		rt, err := c.st.GetReleaseTrain(ctx, id)
		switch {
		case errors.Is(err, hubstore.ErrNotFound):
			continue
		case err != nil:
			return "", "", fmt.Errorf("release train of %s: %w", id, err)
		}
		if rt.DeployHold {
			return "release-train-blocked", strings.TrimSuffix("deploy_hold is set for "+id+": "+rt.HoldReason, ": "), nil
		}
		hold, err := s.releaseHold(ctx, c.st, rt)
		if err != nil {
			return "", "", fmt.Errorf("release hold of %s: %w", id, err)
		}
		if ok, _ := releasetrain.CheckHold(hold, c.run.RunID); !ok {
			return "release-train-blocked", strings.TrimSuffix("release_hold is set for "+id+": "+rt.HoldReason, ": "), nil
		}
	}
	plan, err := c.st.GetReleasePlan(ctx, c.run.PlanID)
	if err != nil {
		return "", "", fmt.Errorf("release plan %s: %w", c.run.PlanID, err)
	}
	switch plan.State {
	case hubstore.ReleasePlanFrozen, hubstore.ReleasePlanCancelled:
		return codeReleasePlanHeld, "release plan " + plan.PlanID + " is " + plan.State, nil
	}
	plans, err := c.st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: c.run.HubRepoID})
	if err != nil {
		return "", "", fmt.Errorf("listing release plans: %w", err)
	}
	for _, p := range append([]hubstore.ReleasePlan{plan}, plans...) {
		switch {
		case strings.TrimSpace(p.CollisionError) == "",
			p.State == hubstore.ReleasePlanReleased, p.State == hubstore.ReleasePlanCancelled,
			p.State == hubstore.ReleasePlanFrozen && p.PlanID != plan.PlanID:
			continue
		}
		return codeReleasePlanHeld, "release plan " + p.PlanID + " has an unresolved migration collision: " + p.CollisionError, nil
	}
	return "", "", nil
}

// codeReleasePlanHeld refuses an operator step's claim while the run's plan
// is frozen or cancelled or an open plan has a migration collision.
const codeReleasePlanHeld = "release-plan-held"

// Operator step result statuses a job may report.
const (
	ReleaseStepReportPlanned   = "planned"
	ReleaseStepReportSucceeded = "succeeded"
	ReleaseStepReportFailed    = "failed"
)

type releaseStepResultRequest struct {
	// Status is planned (a Terraform plan's counts, the step keeps
	// running), succeeded or failed.
	Status  string           `json:"status"`
	Summary string           `json:"summary"`
	Plan    *ReleaseStepPlan `json:"plan"`
}

// handleReleaseStepResult serves POST /api/v1/release-steps/{stepId}/result
// (oidc tier, design §6.5-6.6): the job that claimed a step reports a
// Terraform plan's counts and addresses (planned) or its outcome (succeeded
// or failed). The token's run_id must equal the step's stored external_ref,
// so only the run that claimed the step can report it. A result is recorded
// even while an admin owns the release: the step in flight finishes and is
// recorded (design §3).
func (s *Server) handleReleaseStepResult(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadReleaseStep(w, r, actionReleaseStepResult)
	if !ok {
		return
	}
	var body releaseStepResultRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	status := strings.ToLower(strings.TrimSpace(body.Status))
	summary := redact.Secrets(strings.TrimSpace(body.Summary))
	switch {
	case status != ReleaseStepReportPlanned && status != ReleaseStepReportSucceeded && status != ReleaseStepReportFailed:
		writeError(w, http.StatusBadRequest, "bad-request", "status must be planned, succeeded or failed")
		return
	case status == ReleaseStepReportPlanned && body.Plan == nil:
		writeError(w, http.StatusBadRequest, "bad-request", "a planned report needs plan")
		return
	case len(summary) > maxStepSummaryBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("summary over %d bytes", maxStepSummaryBytes))
		return
	}
	if body.Plan != nil {
		p := body.Plan
		if p.Add < 0 || p.Change < 0 || p.Destroy < 0 || len(p.Addresses) > maxPlanAddresses ||
			slices.ContainsFunc(p.Addresses, func(a string) bool { return a == "" || len(a) > maxPlanAddressBytes }) {
			writeError(w, http.StatusBadRequest, "bad-request",
				fmt.Sprintf("plan counts must be non-negative with at most %d non-empty addresses of at most %d bytes", maxPlanAddresses, maxPlanAddressBytes))
			return
		}
	}
	if why := c.target.mismatch(c.claims); why != "" {
		s.deny(w, r, c.ev, http.StatusForbidden, "operator-workflow-mismatch", why)
		return
	}
	if c.step.Status != hubstore.ReleaseStepRunning {
		s.deny(w, r, c.ev, http.StatusConflict, "release-step-not-running",
			fmt.Sprintf("release step %s is %s, not running", c.step.StepID, c.step.Status))
		return
	}
	if c.claims.RunID == "" || c.claims.RunID != c.step.ExternalRef {
		s.deny(w, r, c.ev, http.StatusForbidden, "release-step-run-mismatch",
			fmt.Sprintf("workflow run %q did not claim release step %s", c.claims.RunID, c.step.StepID))
		return
	}
	now := s.auth.now()
	set := map[string]any{}
	if body.Plan != nil {
		set[ReleaseStepPlanKey] = body.Plan
	}
	next := hubstore.ReleaseStepRunning
	if status != ReleaseStepReportPlanned {
		next = status
		set[ReleaseStepResultKey] = ReleaseStepResult{Status: status, Summary: summary, ReportedAt: now}
	}
	detail, err := mergeStepDetail(c.step.DetailJSON, set)
	if err != nil {
		s.failInternal(w, r, c.ev, err)
		return
	}
	err = c.st.TransitionReleaseStepStatus(r.Context(), c.step.StepID, hubstore.ReleaseStepRunning, next, c.step.ExternalRef, detail, now)
	switch {
	case errors.Is(err, hubstore.ErrReleaseStepConflict):
		s.deny(w, r, c.ev, http.StatusConflict, "release-step-not-running", "release step "+c.step.StepID+" changed concurrently")
		return
	case err != nil:
		s.failInternal(w, r, c.ev, err)
		return
	}
	if m, ok := c.ev.Detail.(map[string]any); ok {
		m["status"] = status
		if body.Plan != nil {
			m["plan"] = map[string]int{"add": body.Plan.Add, "change": body.Plan.Change, "destroy": body.Plan.Destroy}
		}
	}
	s.releaseStepReported(r.Context(), c.run, c.step.StepID)
	s.succeed(w, r, c.ev, http.StatusOK, map[string]any{"stepId": c.step.StepID, "runId": c.run.RunID, "status": next})
}

// releaseStepReported tells the release controller that a step changed
// outside it, best effort.
func (s *Server) releaseStepReported(ctx context.Context, run hubstore.ReleaseRun, stepID string) {
	s.publish(ChangeReleaseRuns, run.HubRepoID)
	if s.opts.ReleaseRuns != nil {
		s.opts.ReleaseRuns.StepReported(context.WithoutCancel(ctx), run.RunID, stepID)
	}
}
