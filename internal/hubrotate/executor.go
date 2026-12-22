// Package hubrotate is the Hub's trusted credential-rotation executor. It
// runs one rotation rule declared in the server's own --supervisor-config
// ([security.rotation.adapters.<name>] and [security.rotation.rules.<name>]);
// a rule or adapter is never read from a repository checkout, a pull-request
// branch or a bare mirror, so a repo cannot choose what lotan-server rotates
// or executes.
//
// Like internal/hubdeploy, the Executor takes everything environmental as
// narrow inputs (when the rule last ran, the approval state of the rotation,
// whether an admin forced it, the Vault client), so it neither opens the Hub
// store nor depends on the HTTP layer or the approval-card flow: the caller
// maps hub_approvals and the rotation history onto a Request and records the
// Result.Status it gets back.
//
// A rotation is refused, before anything runs, while the rule's cooldown
// (rotation_cooldown, 5m..168h, default 1h) has not elapsed since its last
// run (ErrRotationCooldown, status "cooldown_blocked"), unless the caller
// vouches an admin forced it, and while the rule is not auto_rotate and the
// rotation has no approved approval (ErrApprovalRequired); a force never
// stands in for an approval. A rule rotates through pure-Go Vault primitives
// (internal/hubvault: KV v2 key, AppRole secret id, lease revocation) or
// through a trusted adapter command, then runs the adapter's verify_command.
// An AppRole's previous secret-id accessor is destroyed only once that
// verification passes.
//
// Adapter argv is run directly, never through a shell, under a scrubbed
// environment (an allowlist of ambient variables, the adapter's own env, the
// LOTAN_* rotation context and, when the adapter names a vault_policy, a
// short-lived token minted for this run and revoked when it ends). The output
// handed back is bounded and scrubbed of that token and of any rotated secret.
package hubrotate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/process"
)

// DefaultTimeout bounds an adapter whose Timeout is unset.
const DefaultTimeout = 10 * time.Minute

// DefaultMaxOutputBytes bounds each of stdout and stderr in a Result when the
// Executor's MaxOutputBytes is unset.
const DefaultMaxOutputBytes = 16 << 10

// Cooldown bounds: a rule's rotation_cooldown must lie in
// [MinCooldown, MaxCooldown]; zero means DefaultCooldown.
const (
	MinCooldown     = 5 * time.Minute
	MaxCooldown     = 168 * time.Hour
	DefaultCooldown = time.Hour
)

// tokenTTLMargin is how long past the commands' timeouts a minted Vault token
// stays valid, so a command killed at its deadline never outlives its token.
const tokenTTLMargin = time.Minute

// ambientEnv is the only part of the server's own environment an adapter
// inherits. Credentials the server holds (GH_TOKEN, VAULT_TOKEN, ...) are not
// on it; an adapter that needs more says so in its own Env.
var ambientEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "TZ"}

// Environment variables the executor sets for the adapter's commands.
const (
	EnvRule    = "LOTAN_ROTATION_RULE"
	EnvRepo    = "LOTAN_HUB_REPO_ID"
	EnvTrigger = "LOTAN_ROTATION_TRIGGER"
	EnvFinding = "LOTAN_FINDING_ID"
	// EnvRotatedSecret carries the new secret a Vault-native backend just
	// generated (KV value, AppRole secret id) to the adapter's command and
	// verify_command, so a propagation or login check can use it. It is
	// scrubbed from everything the Executor returns.
	EnvRotatedSecret = "LOTAN_ROTATED_SECRET"
)

// Refusals. A caller maps ErrRotationCooldown and ErrApprovalRequired to 409
// Conflict (ErrUnknownRule and ErrUnknownAdapter to 404, ErrInvalidRequest to
// 400).
var (
	// ErrRotationCooldown means the rule ran more recently than its cooldown.
	ErrRotationCooldown = errors.New("hubrotate: rotation cooldown has not elapsed")
	// ErrApprovalRequired means the rule is not auto_rotate and the rotation
	// has no approved approval.
	ErrApprovalRequired = errors.New("hubrotate: rotation requires an approved approval")
	// ErrUnknownRule means the named rule is not in the server config.
	ErrUnknownRule = errors.New("hubrotate: unknown rotation rule")
	// ErrUnknownAdapter means the rule's adapter is not in the server config.
	ErrUnknownAdapter = errors.New("hubrotate: unknown rotation adapter")
	// ErrInvalidRequest means a Request field cannot be passed safely.
	ErrInvalidRequest = errors.New("hubrotate: invalid rotation request")
)

// Backend is how a rule rotates its credential.
type Backend string

// The rotation backends.
const (
	// BackendKVv2 replaces one key of a Vault KV v2 secret.
	BackendKVv2 Backend = "vault_kv_v2"
	// BackendAppRole generates a new AppRole secret id.
	BackendAppRole Backend = "vault_approle"
	// BackendLease revokes the Vault lease named by Request.LeaseID (a leaked
	// dynamic credential).
	BackendLease Backend = "vault_lease_revoke"
	// BackendAdapter has the adapter's command do the rotation itself.
	BackendAdapter Backend = "adapter"
)

// Status is the recorded outcome of an Execute.
type Status string

// The statuses a Result carries: a subset of the hub_security_rotations.status
// enum (the caller records "running" itself while an Execute is in flight). A
// failed verification is StatusFailed with Result.VerifyPassed false.
const (
	StatusSucceeded       Status = "succeeded"
	StatusFailed          Status = "failed"
	StatusCooldownBlocked Status = "cooldown_blocked"
	StatusApprovalNeeded  Status = "pending_approval"
	StatusRejected        Status = "rejected"
)

// RotationAdapterConfig is one [security.rotation.adapters.<name>] table of
// the trusted server config.
type RotationAdapterConfig struct {
	// Command is the explicit argv: Command[0] is an absolute path to the
	// program, run directly with the rest as its arguments. For BackendAdapter
	// rules it performs the rotation; for Vault-native rules it propagates the
	// rotated secret (an ESO sync, ...) after Vault changed.
	Command []string
	// VerifyCommand, when set, is an argv of the same shape run after the
	// rotation; a non-zero exit fails the rotation (StatusFailed with Result.VerifyPassed false).
	VerifyCommand []string
	// Timeout bounds each command; zero is DefaultTimeout.
	Timeout time.Duration
	// VaultPolicy, when set, has the executor mint a token carrying that one
	// policy for the run and pass it as VAULT_TOKEN.
	VaultPolicy string
	// Env is extra trusted environment for the commands (KUBECONFIG, ...).
	Env map[string]string
}

// Validate refuses an adapter that cannot be run safely: an empty or relative
// or shell-wrapped argv (for Command and VerifyCommand), an empty argument, a
// negative timeout, a vault_policy with whitespace or control characters, or
// an invalid env name.
func (c RotationAdapterConfig) Validate() error {
	if err := validateArgv("command", c.Command); err != nil {
		return err
	}
	if len(c.VerifyCommand) > 0 {
		if err := validateArgv("verify_command", c.VerifyCommand); err != nil {
			return err
		}
	}
	if c.Timeout < 0 {
		return errors.New("timeout is negative")
	}
	if strings.ContainsFunc(c.VaultPolicy, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("vault_policy has whitespace or control characters")
	}
	for name := range c.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fmt.Errorf("env name %q is invalid", name)
		}
	}
	return nil
}

func validateArgv(field string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%s is empty", field)
	}
	for i, arg := range argv {
		if arg == "" || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("%s[%d] is empty or contains NUL", field, i)
		}
	}
	if !filepath.IsAbs(argv[0]) {
		return fmt.Errorf("%s[0] %q must be an absolute path", field, argv[0])
	}
	switch filepath.Base(argv[0]) {
	case "sh", "bash", "dash", "zsh", "ash", "ksh", "fish", "csh", "tcsh":
		return fmt.Errorf("%s[0] %q is a shell; name the program itself", field, argv[0])
	}
	return nil
}

// RotationRuleConfig is one [security.rotation.rules.<name>] table of the
// trusted server config.
type RotationRuleConfig struct {
	// Backend selects how the credential rotates. Required.
	Backend Backend
	// Adapter names a key of Executor.Adapters. Required for BackendAdapter
	// and BackendAppRole (whose verify_command gates destroying the old
	// accessor); optional otherwise, where it propagates and verifies.
	Adapter string
	// Mount, Path and Key locate the KV v2 secret field (BackendKVv2); Mount
	// and Role locate the AppRole (BackendAppRole).
	Mount, Path, Key, Role string
	// Bytes and Encoding shape a generated KV value (hubvault.KVv2Rotation);
	// zero values mean its defaults.
	Bytes    int
	Encoding string
	// AutoRotate lets the rule run without an approved approval. Default false.
	AutoRotate bool
	// Cooldown is rotation_cooldown; zero is DefaultCooldown.
	Cooldown time.Duration
	// RotateInterval is the preventive rotation period the flow's tick checks
	// (now - lastSucceeded >= RotateInterval); zero is no schedule. The
	// Executor does not act on it.
	RotateInterval time.Duration
	// Repos optionally restricts which repositories (hub_repo_id or owner/repo,
	// matched case-insensitively) may invoke this rule. Empty means all repos.
	Repos []string
}

// EffectiveCooldown is Cooldown, or DefaultCooldown when unset.
func (c RotationRuleConfig) EffectiveCooldown() time.Duration {
	if c.Cooldown == 0 {
		return DefaultCooldown
	}
	return c.Cooldown
}

// Validate refuses a rule that cannot be run safely.
func (c RotationRuleConfig) Validate() error {
	if c.Cooldown != 0 && (c.Cooldown < MinCooldown || c.Cooldown > MaxCooldown) {
		return fmt.Errorf("cooldown %s is outside %s..%s", c.Cooldown, MinCooldown, MaxCooldown)
	}
	if c.RotateInterval < 0 {
		return errors.New("rotate_interval is negative")
	}
	switch c.Backend {
	case BackendKVv2:
		if err := hubvault.ValidateVaultPath(c.Mount); err != nil {
			return fmt.Errorf("mount: %w", err)
		}
		if err := hubvault.ValidateVaultPath(c.Path); err != nil {
			return fmt.Errorf("path: %w", err)
		}
		if c.Key == "" {
			return errors.New("key is empty")
		}
		if c.Bytes != 0 && (c.Bytes < hubvault.MinSecretBytes || c.Bytes > hubvault.MaxSecretBytes) {
			return fmt.Errorf("bytes must be %d..%d", hubvault.MinSecretBytes, hubvault.MaxSecretBytes)
		}
		if !slices.Contains([]string{"", hubvault.SecretEncodingBase64URL, hubvault.SecretEncodingHex}, c.Encoding) {
			return fmt.Errorf("encoding %q is not base64url or hex", c.Encoding)
		}
	case BackendAppRole:
		if err := hubvault.ValidateVaultPath(c.Mount); err != nil {
			return fmt.Errorf("mount: %w", err)
		}
		if err := hubvault.ValidateVaultPath(c.Role); err != nil || strings.Contains(c.Role, "/") {
			return errors.New("role is not a single valid path segment")
		}
		if c.Adapter == "" {
			return errors.New("a vault_approle rule needs an adapter with a verify_command")
		}
	case BackendLease:
	case BackendAdapter:
		if c.Adapter == "" {
			return errors.New("an adapter rule needs an adapter")
		}
	default:
		return fmt.Errorf("backend %q is not one of %s, %s, %s, %s", c.Backend, BackendKVv2, BackendAppRole, BackendLease, BackendAdapter)
	}
	return nil
}

// Vault is the slice of *hubvault.Client the Executor uses: the per-run token
// broker and the rotation primitives.
type Vault interface {
	MintLeaseToken(ctx context.Context, req hubvault.MintRequest) (hubvault.LeaseToken, error)
	RevokeAccessor(ctx context.Context, accessor string) error
	RevokeLeaseID(ctx context.Context, leaseID string) error
	RotateAppRoleSecretID(ctx context.Context, mount, role string) (hubvault.AppRoleSecretID, error)
	DestroyAppRoleSecretIDAccessor(ctx context.Context, mount, role, accessor string) error
	RotateKVv2Secret(ctx context.Context, req hubvault.KVv2Rotation) (hubvault.RotatedKVv2Secret, error)
}

var _ Vault = (*hubvault.Client)(nil)

// ApprovalState is the state of the hub_approvals record for one rotation.
type ApprovalState string

// The approval states a Request can carry. Only ApprovalApproved satisfies a
// rule that is not auto_rotate; the zero value is no record at all.
const (
	ApprovalNone     ApprovalState = ""
	ApprovalPending  ApprovalState = "pending"
	ApprovalApproved ApprovalState = "approved"
	ApprovalRejected ApprovalState = "rejected"
)

// Request is one rotation to run.
type Request struct {
	// Rule names a key of Executor.Rules.
	Rule string
	// HubRepoID, Trigger (manual, schedule, secret-leak, ...) and FindingID
	// are passed to the adapter as LOTAN_* variables and into the minted
	// token's display name. Each must be free of control characters.
	HubRepoID, Trigger, FindingID string
	// LeaseID is the Vault lease to revoke (BackendLease).
	LeaseID string
	// PreviousAccessor is the AppRole secret-id accessor the rotation
	// replaces; it is destroyed after verification passes (BackendAppRole).
	PreviousAccessor string
	// LastRun is when the rule last ran (the caller's rotation history; zero
	// when never). The cooldown counts from it.
	LastRun time.Time
	// Force lifts the cooldown. The caller sets it only for a verified admin
	// (`--force`); it never satisfies the approval gate.
	Force bool
	// Approval is the state of the rotation's hub_approvals record.
	Approval ApprovalState
}

// Result is the outcome of an Execute that got far enough to have one: a
// refusal carries Status and the Rule only.
type Result struct {
	Rule    string
	Backend Backend
	Status  Status
	// Rotated reports that the credential changed in Vault or at the adapter
	// (a later step may still have failed).
	Rotated bool
	// VerifyPassed is the verify_command's outcome; nil when none ran (no
	// verify_command, or the rotation failed before it).
	VerifyPassed *bool
	// NewAccessor is the generated AppRole secret-id accessor and KVVersion the
	// written KV v2 version; neither is secret.
	NewAccessor string
	KVVersion   int64
	// CooldownEndsAt is set with StatusCooldownBlocked.
	CooldownEndsAt time.Time
	// ExitCode, Stdout and Stderr are the rotation command's (when one ran);
	// the Verify* fields are the verify_command's. Output is bounded to
	// MaxOutputBytes per stream, keeping the end, with a marker when cut.
	ExitCode                   int
	Stdout, Stderr             string
	VerifyExitCode             int
	VerifyStdout, VerifyStderr string
	Truncated, TimedOut        bool
	Duration                   time.Duration
}

// OK reports whether the rotation fully succeeded.
func (r Result) OK() bool { return r.Status == StatusSucceeded }

// FailedError is returned with a populated Result when a rotation started and
// failed. Stage is "rotate", "command", "verify" or "destroy_accessor". Its
// message never carries secret bytes.
type FailedError struct {
	Rule   string
	Stage  string
	Result Result
	err    error
}

func (e *FailedError) Error() string {
	switch {
	case e.Result.TimedOut:
		return fmt.Sprintf("hubrotate: rule %s %s timed out", e.Rule, e.Stage)
	case e.err != nil:
		return fmt.Sprintf("hubrotate: rule %s %s failed: %v", e.Rule, e.Stage, e.err)
	}
	code := e.Result.ExitCode
	if e.Stage == "verify" {
		code = e.Result.VerifyExitCode
	}
	return fmt.Sprintf("hubrotate: rule %s %s exited %d", e.Rule, e.Stage, code)
}

// Unwrap exposes the underlying (scrubbed) cause, e.g. hubvault.ErrReauth.
func (e *FailedError) Unwrap() error { return e.err }

// Executor runs trusted rotation rules. The zero value of every optional field
// is usable.
type Executor struct {
	// Adapters and Rules are the server config's, by name.
	Adapters map[string]RotationAdapterConfig
	Rules    map[string]RotationRuleConfig
	// Vault runs the Vault-native backends and mints per-run tokens; required
	// by them and by adapters with a VaultPolicy.
	Vault Vault
	// Runner runs the commands; nil is process.Default.
	Runner process.Runner
	// MaxOutputBytes bounds each output stream; zero is DefaultMaxOutputBytes.
	MaxOutputBytes int
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Validate checks every configured adapter and rule, and that each rule's
// adapter exists (and, for BackendAppRole, has a verify_command). Server
// startup calls it so a bad config fails closed before any rotation.
func (e *Executor) Validate() error {
	var errs []error
	for _, name := range sortedKeys(e.Adapters) {
		if err := e.Adapters[name].Validate(); err != nil {
			errs = append(errs, fmt.Errorf("adapter %s: %w", name, err))
		}
	}
	for _, name := range sortedKeys(e.Rules) {
		if _, _, err := e.resolve(name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// resolve returns the validated rule and its adapter (nil when the rule has
// none).
func (e *Executor) resolve(name string) (RotationRuleConfig, *RotationAdapterConfig, error) {
	rule, ok := e.Rules[name]
	if !ok {
		return rule, nil, fmt.Errorf("%w: %q", ErrUnknownRule, name)
	}
	if err := rule.Validate(); err != nil {
		return rule, nil, fmt.Errorf("hubrotate: rule %s: %w", name, err)
	}
	if rule.Adapter == "" {
		return rule, nil, nil
	}
	ad, ok := e.Adapters[rule.Adapter]
	if !ok {
		return rule, nil, fmt.Errorf("%w: rule %s names %q", ErrUnknownAdapter, name, rule.Adapter)
	}
	if err := ad.Validate(); err != nil {
		return rule, nil, fmt.Errorf("hubrotate: adapter %s: %w", rule.Adapter, err)
	}
	if rule.Backend == BackendAppRole && len(ad.VerifyCommand) == 0 {
		return rule, nil, fmt.Errorf("hubrotate: rule %s: adapter %s has no verify_command, which gates destroying the old accessor", name, rule.Adapter)
	}
	return rule, &ad, nil
}

func (e *Executor) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// AllowsRepo reports whether ruleName is permitted to run for a repository
// identified by any of repoRefs (such as hub_repo_id and owner/repo). An
// unknown rule returns true so Execute can report ErrUnknownRule; a rule with
// an empty Repos list allows every repository.
func (e *Executor) AllowsRepo(ruleName string, repoRefs ...string) bool {
	rule, ok := e.Rules[ruleName]
	if !ok || len(rule.Repos) == 0 {
		return true
	}
	for _, allowed := range rule.Repos {
		for _, ref := range repoRefs {
			if ref != "" && strings.EqualFold(allowed, ref) {
				return true
			}
		}
	}
	return false
}

// Execute runs req's rule. It refuses (ErrUnknownRule, ErrUnknownAdapter,
// ErrInvalidRequest, ErrRotationCooldown, ErrApprovalRequired) before changing
// anything. Once the rotation started it returns its Result; a failed one also
// returns a *FailedError.
func (e *Executor) Execute(ctx context.Context, req Request) (Result, error) {
	start := time.Now()
	res, err := e.execute(ctx, req)
	res.Duration = time.Since(start)
	var failed *FailedError
	if errors.As(err, &failed) {
		failed.Result.Duration = res.Duration
	}
	return res, err
}

func (e *Executor) execute(ctx context.Context, req Request) (Result, error) {
	rule, ad, err := e.resolve(req.Rule)
	if err != nil {
		return Result{}, err
	}
	if err := validateRequest(rule, req); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	res := Result{Rule: req.Rule, Backend: rule.Backend}

	now := e.now()
	if !req.Force && !req.LastRun.IsZero() {
		if end := req.LastRun.Add(rule.EffectiveCooldown()); now.Before(end) {
			res.Status, res.CooldownEndsAt = StatusCooldownBlocked, end
			return res, fmt.Errorf("%w (rule %s until %s)", ErrRotationCooldown, req.Rule, end.UTC().Format(time.RFC3339))
		}
	}
	if !rule.AutoRotate && req.Approval != ApprovalApproved {
		res.Status = StatusApprovalNeeded
		if req.Approval == ApprovalRejected {
			res.Status = StatusRejected
		}
		return res, fmt.Errorf("%w (rule %s is not auto_rotate; approval is %q)", ErrApprovalRequired, req.Rule, req.Approval)
	}
	vaultNative := rule.Backend != BackendAdapter
	if (vaultNative || (ad != nil && ad.VaultPolicy != "")) && e.Vault == nil {
		return res, fmt.Errorf("hubrotate: rule %s needs Vault but none is configured", req.Rule)
	}

	timeout := DefaultTimeout
	if ad != nil && ad.Timeout != 0 {
		timeout = ad.Timeout
	}
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < timeout {
			timeout = max(left, time.Millisecond)
		}
	}
	rn := &run{e: e, req: req, timeout: timeout, env: scrubbedEnv(ad, req)}

	if ad != nil && ad.VaultPolicy != "" {
		steps := 1
		if len(ad.VerifyCommand) > 0 {
			steps = 2
		}
		tok, err := e.Vault.MintLeaseToken(ctx, hubvault.MintRequest{
			Policy: ad.VaultPolicy, TTL: time.Duration(steps)*timeout + tokenTTLMargin, DisplayName: displayName(req),
		})
		if err != nil {
			res.Status = StatusFailed
			return res, fmt.Errorf("hubrotate: mint vault token for %s: %w", req.Rule, err)
		}
		defer func() {
			if tok.Accessor != "" {
				_ = e.Vault.RevokeAccessor(context.WithoutCancel(ctx), tok.Accessor)
			}
		}()
		rn.secrets = append(rn.secrets, tok.Token)
		rn.env["VAULT_TOKEN"] = tok.Token
		if tok.Address != "" {
			rn.env["VAULT_ADDR"] = tok.Address
		}
		if tok.Namespace != "" {
			rn.env["VAULT_NAMESPACE"] = tok.Namespace
		}
	}

	if err := rn.rotate(ctx, rule, &res); err != nil {
		res.Status = StatusFailed
		return res, &FailedError{Rule: req.Rule, Stage: "rotate", Result: res, err: err}
	}
	if ad != nil {
		stage, err := rn.commands(ctx, rule, ad, &res)
		if err != nil {
			return res, err
		}
		if stage != "" {
			return res, &FailedError{Rule: req.Rule, Stage: stage, Result: res}
		}
	}
	if rule.Backend == BackendAppRole && req.PreviousAccessor != "" {
		if err := e.Vault.DestroyAppRoleSecretIDAccessor(ctx, rule.Mount, rule.Role, req.PreviousAccessor); err != nil {
			res.Status = StatusFailed
			return res, &FailedError{Rule: req.Rule, Stage: "destroy_accessor", Result: res, err: rn.scrub(err)}
		}
	}
	res.Status = StatusSucceeded
	return res, nil
}

func validateRequest(rule RotationRuleConfig, req Request) error {
	for _, f := range []struct{ name, v string }{
		{"hub repo id", req.HubRepoID}, {"trigger", req.Trigger}, {"finding id", req.FindingID},
	} {
		if strings.ContainsFunc(f.v, unicode.IsControl) {
			return fmt.Errorf("%w: %s has control characters", ErrInvalidRequest, f.name)
		}
	}
	if rule.Backend == BackendLease {
		if err := hubvault.ValidateVaultPath(req.LeaseID); err != nil {
			return fmt.Errorf("%w: lease id: %w", ErrInvalidRequest, err)
		}
	}
	if req.PreviousAccessor != "" {
		if err := hubvault.ValidateVaultPath(req.PreviousAccessor); err != nil || strings.Contains(req.PreviousAccessor, "/") {
			return fmt.Errorf("%w: previous accessor", ErrInvalidRequest)
		}
	}
	return nil
}

// run is the state of one Execute: the commands' environment and every secret
// to scrub from what is returned.
type run struct {
	e       *Executor
	req     Request
	timeout time.Duration
	env     map[string]string
	secrets []string
}

// rotate performs the rule's Vault-native rotation (BackendAdapter does it in
// its command).
func (r *run) rotate(ctx context.Context, rule RotationRuleConfig, res *Result) error {
	v := r.e.Vault
	switch rule.Backend {
	case BackendKVv2:
		got, err := v.RotateKVv2Secret(ctx, hubvault.KVv2Rotation{
			Mount: rule.Mount, Path: rule.Path, Key: rule.Key, Bytes: rule.Bytes, Encoding: rule.Encoding,
		})
		if err != nil {
			return r.scrub(err)
		}
		r.addSecret(got.Value)
		res.Rotated, res.KVVersion = true, got.Version
	case BackendAppRole:
		got, err := v.RotateAppRoleSecretID(ctx, rule.Mount, rule.Role)
		if err != nil {
			return r.scrub(err)
		}
		r.addSecret(got.SecretID)
		res.Rotated, res.NewAccessor = true, got.Accessor
	case BackendLease:
		if err := v.RevokeLeaseID(ctx, r.req.LeaseID); err != nil {
			return r.scrub(err)
		}
		res.Rotated = true
	}
	return nil
}

func (r *run) addSecret(s string) {
	if s == "" {
		return
	}
	r.secrets = append(r.secrets, s)
	r.env[EnvRotatedSecret] = s
}

// commands runs the adapter's command and then its verify_command. It returns
// the failed stage ("command", "verify") or "" and a non-nil error only when
// the runner itself failed.
func (r *run) commands(ctx context.Context, rule RotationRuleConfig, ad *RotationAdapterConfig, res *Result) (string, error) {
	out, err := r.runArgv(ad.Command, r.timeout)
	if err != nil {
		res.Status = StatusFailed
		return "", &FailedError{Rule: r.req.Rule, Stage: "command", Result: *res, err: err}
	}
	res.ExitCode, res.Stdout, res.Stderr = out.code, out.stdout, out.stderr
	res.Truncated, res.TimedOut = out.truncated, out.timedOut
	if rule.Backend == BackendAdapter {
		res.Rotated = out.ok()
	}
	if !out.ok() {
		res.Status = StatusFailed
		return "command", nil
	}
	if len(ad.VerifyCommand) == 0 {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		res.Status = StatusFailed
		return "", &FailedError{Rule: r.req.Rule, Stage: "verify", Result: *res, err: err}
	}
	vout, err := r.runArgv(ad.VerifyCommand, r.remaining(ctx))
	if err != nil {
		res.Status, res.VerifyPassed = StatusFailed, boolPtr(false)
		return "", &FailedError{Rule: r.req.Rule, Stage: "verify", Result: *res, err: err}
	}
	res.VerifyExitCode, res.VerifyStdout, res.VerifyStderr = vout.code, vout.stdout, vout.stderr
	res.Truncated = res.Truncated || vout.truncated
	res.TimedOut = res.TimedOut || vout.timedOut
	res.VerifyPassed = boolPtr(vout.ok())
	if !vout.ok() {
		res.Status = StatusFailed
		return "verify", nil
	}
	return "", nil
}

func boolPtr(b bool) *bool { return &b }

// remaining is the run's timeout, cut to what is left of ctx's deadline.
func (r *run) remaining(ctx context.Context) time.Duration {
	timeout := r.timeout
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < timeout {
			timeout = max(left, time.Millisecond)
		}
	}
	return timeout
}

type output struct {
	code                int
	stdout, stderr      string
	truncated, timedOut bool
}

func (o output) ok() bool { return o.code == 0 && !o.timedOut }

func (r *run) runArgv(argv []string, timeout time.Duration) (output, error) {
	runner := r.e.Runner
	if runner == nil {
		runner = process.Default
	}
	cr, err := runner.Run(append([]string(nil), argv...), process.Options{Env: r.env, Timeout: timeout, NoCheck: true})
	if err != nil {
		return output{}, r.scrub(err)
	}
	limit := r.e.MaxOutputBytes
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	stdout, cutOut := bound(scrubText(cr.Stdout, r.secrets), limit)
	stderr, cutErr := bound(scrubText(cr.Stderr, r.secrets), limit)
	return output{code: cr.ReturnCode, stdout: stdout, stderr: stderr, truncated: cutOut || cutErr, timedOut: cr.TimedOutAfter > 0}, nil
}

func (r *run) scrub(err error) error {
	msg := err.Error()
	if clean := scrubText(msg, r.secrets); clean != msg {
		return errors.New(clean)
	}
	return err
}

func displayName(req Request) string {
	name := "lotan-rotate-" + req.Rule
	if req.FindingID != "" {
		name += "-" + req.FindingID
	}
	return name
}

// scrubbedEnv is the ambient allowlist, the adapter's own env and the rotation
// context (set last so an adapter cannot override it).
func scrubbedEnv(ad *RotationAdapterConfig, req Request) map[string]string {
	env := map[string]string{}
	for _, name := range ambientEnv {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	if ad != nil {
		for k, v := range ad.Env {
			env[k] = v
		}
	}
	env[EnvRule] = req.Rule
	env[EnvRepo] = req.HubRepoID
	env[EnvTrigger] = req.Trigger
	env[EnvFinding] = req.FindingID
	return env
}

// scrubText replaces every occurrence of each secret in s.
func scrubText(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

const truncationMarker = "[... output truncated ...]\n"

// bound keeps the last limit bytes of s (on a rune boundary) behind a marker.
func bound(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	tail := s[len(s)-limit:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return truncationMarker + tail, true
}
