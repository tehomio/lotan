// Package hubdeploy is the Hub's trusted deploy executor. It runs one deploy
// adapter declared in the server's own --supervisor-config; an adapter is
// never read from a repository checkout, a pull-request branch or a bare
// mirror, so a repo cannot choose what lotan-server executes.
//
// The Executor takes everything environmental as narrow inputs (the
// deploy_hold flag, the approval state of the deploy, the changed files, a
// Vault token minter), so it neither opens the Hub store nor depends on the
// HTTP layer; the caller maps hub_release_train and hub_approvals onto a
// Request and records the outcome in hub_action_audit.
//
// An execution is refused, before anything runs, while deploy_hold is set or
// while the deploy needs approval and has none. It needs approval when the
// adapter says require_approval or when the changed files reach a
// high-blast-radius path (internal/blastradius). The adapter's argv is run
// directly, never through a shell, under a scrubbed environment (an
// allowlist of ambient variables, the adapter's own env and, when the adapter
// names a vault_policy, a short-lived token minted for this run), and the
// output handed back is bounded and scrubbed of that token.
//
// A github_workflow adapter (ci_adapter.go) runs nothing on the hub: after the
// same refusals the executor records a deploy job carrying a single-use nonce
// hash and dispatches the adapter's GitHub Actions workflow, which claims the
// job through GitHub OIDC and logs into Vault itself. A never_blanket adapter
// or never_unattended deploy bead always needs a per-run approved record; a
// blanket deploy grant never stands in for it. An adapter naming a lock_key
// holds that lock around its run (or, for a dispatched job, until the job's
// result releases it) and is refused with ErrLockHeld while another owner
// holds it.
package hubdeploy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/blastradius"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// DefaultTimeout bounds an adapter whose Timeout is unset.
const DefaultTimeout = 10 * time.Minute

// DefaultMaxOutputBytes bounds each of stdout and stderr in a Result when the
// Executor's MaxOutputBytes is unset.
const DefaultMaxOutputBytes = 16 << 10

// DefaultVerifyTimeout bounds an adapter whose VerifyTimeout is unset.
const DefaultVerifyTimeout = 2 * time.Minute

// DefaultRollbackTimeout bounds an adapter whose RollbackTimeout is unset.
const DefaultRollbackTimeout = 5 * time.Minute

// DefaultSoakErrorThreshold is the SoakErrorThreshold an unset (zero) value
// stands for.
const DefaultSoakErrorThreshold = 1

// MinSoakWindow and MaxSoakWindow bound a non-zero SoakWindow.
const (
	MinSoakWindow = 30 * time.Second
	MaxSoakWindow = 24 * time.Hour
)

// MaxSoakErrorThreshold is the largest accepted SoakErrorThreshold.
const MaxSoakErrorThreshold = 100

// tokenTTLMargin is how long past the adapter's timeout a minted Vault token
// stays valid, so a command killed at its deadline never outlives its token.
const tokenTTLMargin = time.Minute

// ambientEnv is the only part of the server's own environment an adapter
// inherits. Credentials the server holds (GH_TOKEN, VAULT_TOKEN, ...) are not
// on it; an adapter that needs more says so in its own Env.
var ambientEnv = []string{"PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "TZ"}

// Refusals. A caller maps each to 409 Conflict (ErrUnknownAdapter to 404).
var (
	// ErrDeployHold means deploy_hold is set for the repo.
	ErrDeployHold = errors.New("hubdeploy: deploy_hold is set")
	// ErrApprovalRequired means the deploy needs an approved record and has none.
	ErrApprovalRequired = errors.New("hubdeploy: deploy requires an approved approval")
	// ErrUnknownAdapter means the named adapter is not in the server config.
	ErrUnknownAdapter = errors.New("hubdeploy: unknown deploy adapter")
	// ErrCommitNotOnDefaultBranch means the deploy's commit is missing or not
	// on the repository's default branch.
	ErrCommitNotOnDefaultBranch = errors.New("hubdeploy: commit is not on the default branch")
)

// DeployAdapterConfig is one [deploy.adapters.<name>] table of the trusted
// server config.
type DeployAdapterConfig struct {
	// Kind is AdapterKindLocal (the default when empty) or
	// AdapterKindGitHubWorkflow.
	Kind string
	// WorkflowRepo (owner/repo), WorkflowFile (a .yml/.yaml file name under
	// .github/workflows), WorkflowRef (the branch dispatched and pinned in the
	// OIDC check; empty is DefaultWorkflowRef) and WorkflowTarget (the logical
	// target passed as the workflow's target input) describe a github_workflow
	// adapter; a local adapter sets none of them.
	WorkflowRepo   string
	WorkflowFile   string
	WorkflowRef    string
	WorkflowTarget string
	// NeverBlanket makes every run need a per-run approved record: a blanket
	// deploy authorization grant never waives it.
	NeverBlanket bool
	// LockKey, when set, is the hub lock held around a run or dispatched job.
	LockKey string
	// LockTTL bounds a held LockKey; zero is max(Timeout+2m, MinLockTTL).
	LockTTL time.Duration
	// Command is the explicit argv: Command[0] is an absolute path to the
	// program, run directly with the rest as its arguments.
	Command []string
	// Timeout kills the command when it runs longer; zero is DefaultTimeout.
	Timeout time.Duration
	// RequireApproval demands an approved record before every run. When
	// false, a run still needs one if the changed files are high-blast-radius.
	RequireApproval bool
	// VaultPolicy, when set, has the executor mint a token carrying that one
	// policy for the run and pass it as VAULT_TOKEN.
	VaultPolicy string
	// BlastPatterns are trusted operator globs added to blastradius's
	// built-in high-risk rules.
	BlastPatterns []string
	// Env is extra trusted environment for the command (KUBECONFIG, ...).
	Env map[string]string
	// VerifyCommand, when set, is the post-deploy smoke check: an absolute
	// non-shell argv like Command. Exit zero means the deploy is healthy.
	VerifyCommand []string
	// VerifyTimeout kills the verify command; zero is DefaultVerifyTimeout.
	VerifyTimeout time.Duration
	// RollbackCommand, when set, restores LOTAN_ROLLBACK_TARGET_SHA after a
	// failed verify or soak: an absolute non-shell argv like Command.
	RollbackCommand []string
	// RollbackTimeout kills the rollback command; zero is
	// DefaultRollbackTimeout.
	RollbackTimeout time.Duration
	// SoakWindow is how long after a deploy correlated errors trigger a
	// rollback: zero (no soak) or MinSoakWindow..MaxSoakWindow. A soak needs
	// a RollbackCommand.
	SoakWindow time.Duration
	// SoakErrorThreshold is how many correlated errors inside the soak
	// window trigger the rollback: 1..MaxSoakErrorThreshold, with zero
	// (unset) standing for DefaultSoakErrorThreshold.
	SoakErrorThreshold int
}

// WithDefaults returns c with every unset optional knob filled in
// (VerifyTimeout, RollbackTimeout and SoakErrorThreshold; Timeout stays zero
// because Execute resolves it against the caller's deadline). Validate works
// on a value, so a caller that wants the effective settings applies this.
func (c DeployAdapterConfig) WithDefaults() DeployAdapterConfig {
	if c.VerifyTimeout == 0 {
		c.VerifyTimeout = DefaultVerifyTimeout
	}
	if c.RollbackTimeout == 0 {
		c.RollbackTimeout = DefaultRollbackTimeout
	}
	if c.SoakErrorThreshold == 0 {
		c.SoakErrorThreshold = DefaultSoakErrorThreshold
	}
	if c.IsWorkflow() {
		c.WorkflowRef = c.workflowRef()
	}
	if c.LockKey != "" {
		c.LockTTL = c.lockTTL()
	}
	return c
}

// Validate refuses an adapter that cannot be run safely: an empty argv, a
// relative program (which would be looked up on PATH), an empty argument, a
// shell as the program (a deploy script belongs in its own file, not a
// string for `sh -c`) or a negative timeout. The same argv rules apply to
// VerifyCommand and RollbackCommand when set. It also refuses a SoakWindow
// outside 0 or MinSoakWindow..MaxSoakWindow, a SoakWindow without a
// RollbackCommand, and a SoakErrorThreshold below zero or above
// MaxSoakErrorThreshold (zero means unset; see WithDefaults).
//
// A github_workflow adapter instead needs WorkflowRepo (owner/repo), a safe
// WorkflowFile, an optional branch WorkflowRef and a WorkflowTarget, and
// refuses Command and VaultPolicy; a local adapter refuses the workflow
// fields. Any adapter refuses an unknown Kind, a LockKey outside
// ^[a-z0-9][a-z0-9._:-]{0,63}$ and a negative LockTTL.
func (c DeployAdapterConfig) Validate() error {
	if err := c.validateKind(); err != nil {
		return err
	}
	if err := c.validateLock(); err != nil {
		return err
	}
	if len(c.VerifyCommand) > 0 {
		if err := validateArgv("verify_command", c.VerifyCommand); err != nil {
			return err
		}
	}
	if len(c.RollbackCommand) > 0 {
		if err := validateArgv("rollback_command", c.RollbackCommand); err != nil {
			return err
		}
	}
	if c.Timeout < 0 {
		return errors.New("timeout is negative")
	}
	if c.VerifyTimeout < 0 {
		return errors.New("verify_timeout is negative")
	}
	if c.RollbackTimeout < 0 {
		return errors.New("rollback_timeout is negative")
	}
	if c.SoakWindow != 0 && (c.SoakWindow < MinSoakWindow || c.SoakWindow > MaxSoakWindow) {
		return fmt.Errorf("soak_window %s must be 0 or between %s and %s", c.SoakWindow, MinSoakWindow, MaxSoakWindow)
	}
	if c.SoakWindow > 0 && len(c.RollbackCommand) == 0 {
		return errors.New("soak_window needs a rollback_command")
	}
	if c.SoakErrorThreshold < 0 || c.SoakErrorThreshold > MaxSoakErrorThreshold {
		return fmt.Errorf("soak_error_threshold %d must be between 1 and %d (0 means the default)", c.SoakErrorThreshold, MaxSoakErrorThreshold)
	}
	for name := range c.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fmt.Errorf("env name %q is invalid", name)
		}
	}
	return nil
}

// validateArgv applies the absolute, non-shell argv rules to one command.
func validateArgv(field string, argv []string) error {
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

// ApprovalState is the state of the hub_approvals record for one deploy.
type ApprovalState string

// The approval states a Request can carry. Only ApprovalApproved (or an
// active Request.BlanketAuth on a request naming a Bead) satisfies a deploy that needs approval; the zero
// value is no record at all.
const (
	ApprovalNone     ApprovalState = ""
	ApprovalPending  ApprovalState = "pending"
	ApprovalApproved ApprovalState = "approved"
	ApprovalRejected ApprovalState = "rejected"
)

// VaultToken is a minted short-lived Vault token.
type VaultToken struct {
	// Token is the raw secret; it reaches only the adapter's environment.
	Token     string
	Accessor  string
	Address   string
	Namespace string
}

// VaultMinter mints and revokes the per-run Vault token (hubvault.Client
// behind a thin adapter).
type VaultMinter interface {
	// Mint returns a token carrying exactly policy, valid for about ttl.
	Mint(ctx context.Context, policy, displayName string, ttl time.Duration) (VaultToken, error)
	// Revoke ends the token behind accessor; the executor calls it when the
	// run ends and ignores a failure (the TTL is the backstop).
	Revoke(ctx context.Context, accessor string) error
}

// Request is one deploy to run.
type Request struct {
	// Adapter names a key of Executor.Adapters.
	Adapter string
	// HubRepoID is the hub repo the deploy belongs to (informational; not in
	// the token's display name). Bead identifies the deploy in that name.
	HubRepoID string
	Bead      string
	// ChangedFiles are the repo-relative paths the deploy ships, evaluated
	// for blast radius.
	ChangedFiles []string
	// DeployHold is hub_release_train.deploy_hold for the repo.
	DeployHold bool
	// Approval is the state of the deploy's hub_approvals record.
	Approval ApprovalState
	// BlanketAuth reports that a live repo-level blanket deploy authorization
	// grant authorizes this deploy (waiving RequireApproval and dangerous
	// blast radius, but never DeployHold). It is ignored for a request naming
	// no Bead: a grant never stands in for a person on an unidentified deploy.
	BlanketAuth bool
	// BlanketGrantID names the active blanket deploy authorization grant when
	// BlanketAuth is true (informational provenance for callers and audit).
	BlanketGrantID string
	// NeverBlanket reports that the deploy bead carries a never_unattended
	// guardrail token: the deploy needs a per-run approved record and
	// BlanketAuth never waives it.
	NeverBlanket bool
	// DeploySHA is the commit being deployed (LOTAN_DEPLOY_SHA); for a
	// rollback it is the failed deploy (also LOTAN_FAILED_DEPLOY_SHA).
	DeploySHA string
	// PreviousDeploySHA is the commit deployed before DeploySHA
	// (LOTAN_PREVIOUS_DEPLOY_SHA); for a rollback it is the target to restore
	// (also LOTAN_ROLLBACK_TARGET_SHA).
	PreviousDeploySHA string
}

// Result is the outcome of a run that started.
type Result struct {
	Adapter string
	// BlastRadius is the evaluation of Request.ChangedFiles.
	BlastRadius supervisorflows.DeployBlastRadius
	ExitCode    int
	// Stdout and Stderr are bounded to MaxOutputBytes each, keeping the end
	// (where a failure is reported), with a marker when cut.
	Stdout, Stderr string
	Truncated      bool
	// TimedOut is set when the adapter was killed at its timeout.
	TimedOut bool
	Duration time.Duration
	// Job is the dispatched deploy job of a github_workflow adapter (nil for
	// a local run). Its outcome arrives later through the job's result.
	Job *DeployJob
}

// OK reports whether a local adapter ran and exited zero. A dispatched
// github_workflow job (Job set) is not OK yet: it has not finished.
func (r Result) OK() bool { return r.Job == nil && r.ExitCode == 0 && !r.TimedOut }

// FailedError is returned with a populated Result when an adapter ran and
// failed (non-zero exit, timeout).
type FailedError struct {
	Adapter string
	// Phase names the failed command ("verify" or "rollback"); empty for the
	// deploy command itself.
	Phase  string
	Result Result
}

func (e *FailedError) Error() string {
	what := "adapter " + e.Adapter
	if e.Phase != "" {
		what += " " + e.Phase
	}
	if e.Result.TimedOut {
		return fmt.Sprintf("hubdeploy: %s timed out", what)
	}
	return fmt.Sprintf("hubdeploy: %s exited %d", what, e.Result.ExitCode)
}

// Executor runs trusted deploy adapters. The zero value of every optional
// field is usable.
type Executor struct {
	// Adapters is the server config's adapters, by name.
	Adapters map[string]DeployAdapterConfig
	// Vault mints per-run tokens; required only by adapters with a
	// VaultPolicy.
	Vault VaultMinter
	// Runner runs the command; nil is process.Default.
	Runner process.Runner
	// MaxOutputBytes bounds each output stream; zero is DefaultMaxOutputBytes.
	MaxOutputBytes int
	// VerifyCommit, when set, verifies that req.DeploySHA is on hubRepoID's
	// default branch before the approval check or adapter execution.
	VerifyCommit func(ctx context.Context, hubRepoID, commit string) error
	// Locks holds adapters' LockKey; required only by adapters with one.
	Locks LockManager
	// Workflows dispatches github_workflow adapters; required only by them.
	Workflows WorkflowDispatcher
	// RecordJob persists a github_workflow DeployJob before its workflow is
	// dispatched, so the run's claim finds it; required only by those
	// adapters.
	RecordJob func(ctx context.Context, job DeployJob) error
	// VoidJob makes a recorded job's nonce unclaimable after its dispatch
	// failed; only a nil return lets the job's lock go. Required alongside
	// RecordJob.
	VoidJob func(ctx context.Context, jobID string) error
}

// Execute runs req's adapter. It checks, in order: the adapter, deploy_hold,
// the commit (VerifyCommit), the approval floor and the adapter's lock_key,
// and refuses (ErrUnknownAdapter, ErrDeployHold, ErrApprovalRequired,
// ErrLockHeld) before running anything. Once a local adapter ran it returns
// its Result; a failed run also returns a *FailedError. A github_workflow
// adapter is dispatched instead and comes back with Result.Job set and its
// lock still held for the job.
func (e *Executor) Execute(ctx context.Context, req Request) (Result, error) {
	cfg, err := e.adapter(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if req.DeployHold {
		return Result{}, ErrDeployHold
	}
	if e.VerifyCommit != nil {
		commit := strings.TrimSpace(req.DeploySHA)
		if commit == "" {
			return Result{}, fmt.Errorf("%w: deploy request names no commit", ErrCommitNotOnDefaultBranch)
		}
		if err := e.VerifyCommit(ctx, req.HubRepoID, commit); err != nil {
			return Result{}, err
		}
	}
	blast := blastradius.Evaluate(req.ChangedFiles, cfg.BlastPatterns)
	if err := checkApproval(cfg, req, blast); err != nil {
		return Result{BlastRadius: blast}, err
	}
	if cfg.IsWorkflow() {
		return e.dispatch(ctx, req, cfg, blast)
	}
	runID, err := newID("run-")
	if err != nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: run id: %w", err)
	}
	release, err := e.acquireLock(ctx, req, cfg, LockOwner{Kind: LockOwnerDeploy, ID: runID})
	if err != nil {
		return Result{BlastRadius: blast}, err
	}
	defer release()

	return e.runCommand(ctx, req, cfg, command{
		kind: "deploy", argv: cfg.Command, timeout: cfg.Timeout, defaultTimeout: DefaultTimeout,
	}, blast)
}

// command is one argv of an adapter to run under the adapter's environment.
type command struct {
	// kind is "deploy", "verify" or "rollback"; it names the Vault token.
	kind           string
	argv           []string
	timeout        time.Duration
	defaultTimeout time.Duration
	// env is added on top of the scrubbed environment.
	env map[string]string
}

// runCommand runs c under the scrubbed environment, minting and revoking the
// adapter's Vault token around it. A command that ran and failed returns its
// Result with a *FailedError.
func (e *Executor) runCommand(ctx context.Context, req Request, cfg DeployAdapterConfig, c command, blast supervisorflows.DeployBlastRadius) (Result, error) {
	timeout := c.timeout
	if timeout == 0 {
		timeout = c.defaultTimeout
	}
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < timeout {
			timeout = max(left, time.Millisecond)
		}
	}
	env := scrubbedEnv(cfg, req)
	for k, v := range c.env {
		if v != "" {
			env[k] = v
		}
	}
	phase := ""
	if c.kind != "deploy" {
		phase = c.kind
	}
	var secret string
	if cfg.VaultPolicy != "" {
		if e.Vault == nil {
			return Result{}, fmt.Errorf("hubdeploy: adapter %s names vault_policy %q but no Vault is configured", req.Adapter, cfg.VaultPolicy)
		}
		tok, err := e.Vault.Mint(ctx, cfg.VaultPolicy, displayName(c.kind, req), timeout+tokenTTLMargin)
		if err != nil {
			return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: mint vault token for %s: %w", req.Adapter, err)
		}
		defer func() {
			if tok.Accessor != "" {
				_ = e.Vault.Revoke(context.WithoutCancel(ctx), tok.Accessor)
			}
		}()
		secret = tok.Token
		env["VAULT_TOKEN"] = tok.Token
		if tok.Address != "" {
			env["VAULT_ADDR"] = tok.Address
		}
		if tok.Namespace != "" {
			env["VAULT_NAMESPACE"] = tok.Namespace
		}
	}

	runner := e.Runner
	if runner == nil {
		runner = process.Default
	}
	start := time.Now()
	cr, err := runner.Run(append([]string(nil), c.argv...), process.Options{Env: env, Timeout: timeout, NoCheck: true})
	if err != nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: run %s: %w", req.Adapter, scrub(err.Error(), secret))
	}
	limit := e.MaxOutputBytes
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	stdout, cutOut := bound(scrubText(cr.Stdout, secret), limit)
	stderr, cutErr := bound(scrubText(cr.Stderr, secret), limit)
	res := Result{
		Adapter: req.Adapter, BlastRadius: blast, ExitCode: cr.ReturnCode,
		Stdout: stdout, Stderr: stderr, Truncated: cutOut || cutErr,
		TimedOut: cr.TimedOutAfter > 0, Duration: time.Since(start),
	}
	if !res.OK() {
		return res, &FailedError{Adapter: req.Adapter, Phase: phase, Result: res}
	}
	return res, nil
}

func displayName(kind string, req Request) string {
	name := "lotan-" + kind + "-" + req.Adapter
	if req.Bead != "" {
		name += "-" + req.Bead
	}
	return name
}

// scrubbedEnv is the ambient allowlist, the adapter's own env and the deploy
// context the executor vouches for (LOTAN_DEPLOY_SHA, LOTAN_PREVIOUS_DEPLOY_SHA,
// LOTAN_DEPLOY_BEAD, LOTAN_HUB_REPO_ID; each only when known). Every
// executor-vouched key (those and the rollback keys LOTAN_ROLLBACK_TARGET_SHA
// and LOTAN_FAILED_DEPLOY_SHA) is first removed from the adapter's Env, so an
// adapter cannot spoof one, even one the executor leaves unset.
// vouchedEnv are the variables only the executor may set.
var vouchedEnv = []string{
	"LOTAN_DEPLOY_SHA", "LOTAN_PREVIOUS_DEPLOY_SHA", "LOTAN_DEPLOY_BEAD", "LOTAN_HUB_REPO_ID",
	"LOTAN_ROLLBACK_TARGET_SHA", "LOTAN_FAILED_DEPLOY_SHA",
}

func scrubbedEnv(cfg DeployAdapterConfig, req Request) map[string]string {
	env := map[string]string{}
	for _, name := range ambientEnv {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	for k, v := range cfg.Env {
		env[k] = v
	}
	for _, k := range vouchedEnv {
		delete(env, k)
	}
	for k, v := range map[string]string{
		"LOTAN_DEPLOY_SHA":          req.DeploySHA,
		"LOTAN_PREVIOUS_DEPLOY_SHA": req.PreviousDeploySHA,
		"LOTAN_DEPLOY_BEAD":         req.Bead,
		"LOTAN_HUB_REPO_ID":         req.HubRepoID,
	} {
		if v != "" {
			env[k] = v
		}
	}
	return env
}

func scrub(msg, secret string) error { return errors.New(scrubText(msg, secret)) }

// scrubText replaces every occurrence of secret in s.
func scrubText(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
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
