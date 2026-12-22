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
}

// Validate refuses an adapter that cannot be run safely: an empty argv, a
// relative program (which would be looked up on PATH), an empty argument, a
// shell as the program (a deploy script belongs in its own file, not a
// string for `sh -c`) or a negative timeout.
func (c DeployAdapterConfig) Validate() error {
	if len(c.Command) == 0 {
		return errors.New("command is empty")
	}
	for i, arg := range c.Command {
		if arg == "" || strings.ContainsRune(arg, 0) {
			return fmt.Errorf("command[%d] is empty or contains NUL", i)
		}
	}
	if !filepath.IsAbs(c.Command[0]) {
		return fmt.Errorf("command[0] %q must be an absolute path", c.Command[0])
	}
	switch filepath.Base(c.Command[0]) {
	case "sh", "bash", "dash", "zsh", "ash", "ksh", "fish", "csh", "tcsh":
		return fmt.Errorf("command[0] %q is a shell; name the deploy program itself", c.Command[0])
	}
	if c.Timeout < 0 {
		return errors.New("timeout is negative")
	}
	for name := range c.Env {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fmt.Errorf("env name %q is invalid", name)
		}
	}
	return nil
}

// ApprovalState is the state of the hub_approvals record for one deploy.
type ApprovalState string

// The approval states a Request can carry. Only ApprovalApproved satisfies a
// deploy that needs approval; the zero value is no record at all.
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
	// DeploySHA is the commit being deployed.
	DeploySHA string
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
}

// OK reports whether the adapter exited zero.
func (r Result) OK() bool { return r.ExitCode == 0 && !r.TimedOut }

// FailedError is returned with a populated Result when an adapter ran and
// failed (non-zero exit, timeout).
type FailedError struct {
	Adapter string
	Result  Result
}

func (e *FailedError) Error() string {
	if e.Result.TimedOut {
		return fmt.Sprintf("hubdeploy: adapter %s timed out", e.Adapter)
	}
	return fmt.Sprintf("hubdeploy: adapter %s exited %d", e.Adapter, e.Result.ExitCode)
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
}

// Execute runs req's adapter. It refuses (ErrUnknownAdapter, ErrDeployHold,
// ErrApprovalRequired) before running anything. Once the adapter ran it
// returns its Result; a failed run also returns a *FailedError.
func (e *Executor) Execute(ctx context.Context, req Request) (Result, error) {
	cfg, ok := e.Adapters[req.Adapter]
	if !ok {
		return Result{}, fmt.Errorf("%w: %q", ErrUnknownAdapter, req.Adapter)
	}
	if err := cfg.Validate(); err != nil {
		return Result{}, fmt.Errorf("hubdeploy: adapter %s: %w", req.Adapter, err)
	}
	if err := ctx.Err(); err != nil {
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
	if (cfg.RequireApproval || blast.Dangerous) && req.Approval != ApprovalApproved {
		why := "adapter requires approval"
		if !cfg.RequireApproval {
			why = blast.Callout
		}
		return Result{BlastRadius: blast}, fmt.Errorf("%w (%s; approval is %q)", ErrApprovalRequired, why, req.Approval)
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < timeout {
			timeout = max(left, time.Millisecond)
		}
	}
	env := scrubbedEnv(cfg)
	var secret string
	if cfg.VaultPolicy != "" {
		if e.Vault == nil {
			return Result{}, fmt.Errorf("hubdeploy: adapter %s names vault_policy %q but no Vault is configured", req.Adapter, cfg.VaultPolicy)
		}
		tok, err := e.Vault.Mint(ctx, cfg.VaultPolicy, displayName(req), timeout+tokenTTLMargin)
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
	cr, err := runner.Run(append([]string(nil), cfg.Command...), process.Options{Env: env, Timeout: timeout, NoCheck: true})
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
		return res, &FailedError{Adapter: req.Adapter, Result: res}
	}
	return res, nil
}

func displayName(req Request) string {
	name := "lotan-deploy-" + req.Adapter
	if req.Bead != "" {
		name += "-" + req.Bead
	}
	return name
}

// scrubbedEnv is the ambient allowlist plus the adapter's own env.
func scrubbedEnv(cfg DeployAdapterConfig) map[string]string {
	env := map[string]string{}
	for _, name := range ambientEnv {
		if v, ok := os.LookupEnv(name); ok {
			env[name] = v
		}
	}
	for k, v := range cfg.Env {
		env[k] = v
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
