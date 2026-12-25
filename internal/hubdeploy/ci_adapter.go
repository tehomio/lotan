package hubdeploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/huboidc"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Adapter kinds (DeployAdapterConfig.Kind).
const (
	// AdapterKindLocal runs the adapter's Command on the hub (the default; an
	// empty Kind means the same).
	AdapterKindLocal = "local"
	// AdapterKindGitHubWorkflow dispatches a GitHub Actions workflow that
	// claims the job through GitHub OIDC; the hub runs nothing itself and
	// never mints a Vault credential for it.
	AdapterKindGitHubWorkflow = "github_workflow"
)

// DefaultWorkflowRef is the WorkflowRef an unset value stands for.
const DefaultWorkflowRef = "main"

// DefaultClaimWindow is how long a dispatched job's nonce stays claimable.
const DefaultClaimWindow = 15 * time.Minute

// MinLockTTL is the floor of the default LockTTL, which is
// max(Timeout+lockTTLMargin, MinLockTTL).
const MinLockTTL = 15 * time.Minute

const lockTTLMargin = 2 * time.Minute

// LockOwnerDeploy is the LockOwner.Kind of a lock held by a deploy run or job.
const LockOwnerDeploy = "deploy"

// ErrLockHeld means the adapter's lock_key is held by another live owner. A
// caller maps it to 409 lock-held; the error is a *LockHeldError naming the
// holder.
var ErrLockHeld = errors.New("hubdeploy: deploy lock is held")

var (
	lockKeyPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)
	workflowFilePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+\.ya?ml$`)
	repoPartPattern     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	workflowRefPattern  = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	targetPattern       = regexp.MustCompile(`^[A-Za-z0-9._/:-]{1,128}$`)
)

// LockOwner identifies who holds a lock (e.g. {"deploy", job id} or
// {"lease", lease id}).
type LockOwner struct {
	Kind, ID string
}

func (o LockOwner) String() string { return o.Kind + ":" + o.ID }

// LockRequest asks for one hub_locks row: Key held by Owner for TTL, scoped
// to HubRepoID (the repo-scoped lock listing and repo deletion use it).
type LockRequest struct {
	Key       string
	HubRepoID string
	Owner     LockOwner
	TTL       time.Duration
}

// LockManager is the narrow TTL-backed mutual-exclusion store a lock_key
// adapter needs (hub_locks behind a thin adapter).
type LockManager interface {
	// AcquireLock takes req.Key for req.Owner until req.TTL elapses. When
	// another live owner holds it, it returns that holder and acquired false
	// (no error).
	AcquireLock(ctx context.Context, req LockRequest) (holder LockOwner, acquired bool, err error)
	// ReleaseLock drops key when owner holds it; releasing a lock owner no
	// longer holds is not an error.
	ReleaseLock(ctx context.Context, key string, owner LockOwner) error
}

// WorkflowDispatcher starts a GitHub Actions workflow (hubforge behind a thin
// adapter). repo is owner/repo, workflowFile a file under .github/workflows.
type WorkflowDispatcher interface {
	DispatchWorkflow(ctx context.Context, repo, workflowFile, ref string, inputs map[string]string) error
}

// LockHeldError is the ErrLockHeld refusal naming the current holder.
type LockHeldError struct {
	Key    string
	Holder LockOwner
}

func (e *LockHeldError) Error() string {
	return fmt.Sprintf("hubdeploy: deploy lock %q is held by %s", e.Key, e.Holder)
}

// Is makes errors.Is(err, ErrLockHeld) match.
func (e *LockHeldError) Is(target error) bool { return target == ErrLockHeld }

// DeployJob is a dispatched github_workflow deploy, awaiting its OIDC claim.
// The caller persists it (Executor.RecordJob) before the workflow starts; the
// raw nonce travels only in the workflow inputs.
type DeployJob struct {
	ID        string
	Adapter   string
	HubRepoID string
	Bead      string
	DeploySHA string
	// NonceHash is huboidc.NonceHash of the single-use nonce.
	NonceHash string
	// Repo, Workflow and Ref are the run a claim's OIDC token must be:
	// WorkflowRepo's WorkflowFile on WorkflowRef.
	Repo, Workflow, Ref string
	Target              string
	// LockKey, when set, stays held by {LockOwnerDeploy, ID} until the job's
	// result, its claim deadline or LockTTL releases it.
	LockKey       string
	LockTTL       time.Duration
	DispatchedAt  time.Time
	ClaimDeadline time.Time
}

// IsWorkflow reports whether the adapter is CI-brokered (github_workflow).
func (c DeployAdapterConfig) IsWorkflow() bool { return c.Kind == AdapterKindGitHubWorkflow }

func (c DeployAdapterConfig) workflowRef() string {
	if c.WorkflowRef == "" {
		return DefaultWorkflowRef
	}
	return c.WorkflowRef
}

func (c DeployAdapterConfig) lockTTL() time.Duration {
	if c.LockTTL > 0 {
		return c.LockTTL
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	return max(timeout+lockTTLMargin, MinLockTTL)
}

// validateKind applies the per-kind rules: a local adapter needs a Command
// and names no workflow; a github_workflow adapter names a safe workflow and
// target and neither a Command nor a VaultPolicy.
func (c DeployAdapterConfig) validateKind() error {
	switch c.Kind {
	case "", AdapterKindLocal:
		if c.WorkflowRepo != "" || c.WorkflowFile != "" || c.WorkflowRef != "" || c.WorkflowTarget != "" {
			return errors.New("workflow_repo, workflow_file, workflow_ref and workflow_target need kind = \"github_workflow\"")
		}
		if len(c.Command) == 0 {
			return errors.New("command is empty")
		}
		return validateArgv("command", c.Command)
	case AdapterKindGitHubWorkflow:
		return c.validateWorkflow()
	default:
		return fmt.Errorf("kind %q must be %q or %q", c.Kind, AdapterKindLocal, AdapterKindGitHubWorkflow)
	}
}

func (c DeployAdapterConfig) validateWorkflow() error {
	if len(c.Command) > 0 {
		return errors.New("a github_workflow adapter must not set command")
	}
	if c.VaultPolicy != "" {
		return errors.New("a github_workflow adapter must not set vault_policy; the workflow logs into Vault itself")
	}
	owner, name, ok := strings.Cut(c.WorkflowRepo, "/")
	if !ok || !validRepoPart(owner) || !validRepoPart(name) {
		return fmt.Errorf("workflow_repo %q must be owner/repo", c.WorkflowRepo)
	}
	if !workflowFilePattern.MatchString(c.WorkflowFile) || strings.HasPrefix(c.WorkflowFile, ".") {
		return fmt.Errorf("workflow_file %q must be a .yml or .yaml file name", c.WorkflowFile)
	}
	if ref := c.WorkflowRef; ref != "" && !validWorkflowRef(ref) {
		return fmt.Errorf("workflow_ref %q is not a branch name", ref)
	}
	if !targetPattern.MatchString(c.WorkflowTarget) {
		return fmt.Errorf("workflow_target %q must be 1-128 of [A-Za-z0-9._/:-]", c.WorkflowTarget)
	}
	return nil
}

// validRepoPart is one owner or repository name: no leading '.' or '-'.
func validRepoPart(s string) bool {
	return repoPartPattern.MatchString(s) && !strings.HasPrefix(s, ".") && !strings.HasPrefix(s, "-")
}

// validWorkflowRef is a short branch name (not a refs/ path) that cannot read
// as an option and has no empty, "." or ".." segment.
func validWorkflowRef(ref string) bool {
	if !workflowRefPattern.MatchString(ref) || strings.Contains(ref, "..") ||
		strings.HasPrefix(ref, "-") || strings.HasPrefix(ref, "refs/") {
		return false
	}
	for seg := range strings.SplitSeq(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func (c DeployAdapterConfig) validateLock() error {
	if c.LockKey != "" && !lockKeyPattern.MatchString(c.LockKey) {
		return fmt.Errorf("lock_key %q must match %s", c.LockKey, lockKeyPattern)
	}
	if c.LockTTL < 0 {
		return errors.New("lock_ttl is negative")
	}
	return nil
}

// checkApproval is the approval floor. A deploy needs approval when the
// adapter says require_approval or never_blanket, the changed files are
// high-blast-radius, or the deploy bead carries a never_unattended token. A
// live blanket grant on a request naming a bead satisfies it, except for a
// never_blanket adapter or a never_unattended bead: those need a per-run
// approved record.
func checkApproval(cfg DeployAdapterConfig, req Request, blast supervisorflows.DeployBlastRadius) error {
	floor := cfg.NeverBlanket || req.NeverBlanket
	needs := cfg.RequireApproval || blast.Dangerous || floor
	if !needs || req.Approval == ApprovalApproved {
		return nil
	}
	if req.BlanketAuth && strings.TrimSpace(req.Bead) != "" && !floor {
		return nil
	}
	var why string
	switch {
	case cfg.NeverBlanket:
		why = "never_blanket: requires per-run RoleAdmin approval"
	case req.NeverBlanket:
		why = "never_unattended: requires per-run RoleAdmin approval"
	case cfg.RequireApproval:
		why = "adapter requires approval"
	default:
		why = blast.Callout
	}
	return fmt.Errorf("%w (%s; approval is %q)", ErrApprovalRequired, why, req.Approval)
}

// acquireLock takes cfg.LockKey for owner, returning a release func (a no-op
// when the adapter names no lock_key).
func (e *Executor) acquireLock(ctx context.Context, req Request, cfg DeployAdapterConfig, owner LockOwner) (func(), error) {
	if cfg.LockKey == "" {
		return func() {}, nil
	}
	if e.Locks == nil {
		return nil, fmt.Errorf("hubdeploy: adapter %s names lock_key %q but no lock manager is configured", req.Adapter, cfg.LockKey)
	}
	holder, ok, err := e.Locks.AcquireLock(ctx, LockRequest{
		Key: cfg.LockKey, HubRepoID: req.HubRepoID, Owner: owner, TTL: cfg.lockTTL(),
	})
	if err != nil {
		return nil, fmt.Errorf("hubdeploy: acquire lock %q for %s: %w", cfg.LockKey, req.Adapter, err)
	}
	if !ok {
		return nil, &LockHeldError{Key: cfg.LockKey, Holder: holder}
	}
	return func() { _ = e.Locks.ReleaseLock(context.WithoutCancel(ctx), cfg.LockKey, owner) }, nil
}

// dispatch starts a github_workflow job: it takes the lock for the new job,
// records the job (nonce hash only), then dispatches the workflow with the
// raw nonce. The lock stays held on success and any failure before the job is
// recorded releases it. A failed dispatch after that is ambiguous (GitHub may
// have queued the run), so it fails closed: the job is voided (VoidJob) so its
// nonce can no longer be claimed, and only a successful void releases the
// lock. When voiding fails too, the lock stays held until the job's claim
// deadline or LockTTL, and the Result carries the job.
func (e *Executor) dispatch(ctx context.Context, req Request, cfg DeployAdapterConfig, blast supervisorflows.DeployBlastRadius) (Result, error) {
	if e.Workflows == nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: adapter %s is a github_workflow but no workflow dispatcher is configured", req.Adapter)
	}
	if e.RecordJob == nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: adapter %s is a github_workflow but no job recorder is configured", req.Adapter)
	}
	if e.VoidJob == nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: adapter %s is a github_workflow but no job voider is configured", req.Adapter)
	}
	id, err := newID("dj-")
	if err != nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: job id: %w", err)
	}
	release, err := e.acquireLock(ctx, req, cfg, LockOwner{Kind: LockOwnerDeploy, ID: id})
	if err != nil {
		return Result{BlastRadius: blast}, err
	}
	ok := false
	defer func() {
		if !ok {
			release()
		}
	}()
	nonce, hash, err := huboidc.NewNonce()
	if err != nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: job nonce: %w", err)
	}
	now := time.Now().UTC()
	job := DeployJob{
		ID: id, Adapter: req.Adapter, HubRepoID: req.HubRepoID, Bead: req.Bead, DeploySHA: req.DeploySHA,
		NonceHash: hash, Repo: cfg.WorkflowRepo, Workflow: cfg.WorkflowFile, Ref: cfg.workflowRef(),
		Target: cfg.WorkflowTarget, LockKey: cfg.LockKey, DispatchedAt: now, ClaimDeadline: now.Add(DefaultClaimWindow),
	}
	if cfg.LockKey != "" {
		job.LockTTL = cfg.lockTTL()
	}
	if err := e.RecordJob(ctx, job); err != nil {
		return Result{BlastRadius: blast}, fmt.Errorf("hubdeploy: record job for %s: %w", req.Adapter, err)
	}
	inputs := map[string]string{"job_id": id, "nonce": nonce, "target": cfg.WorkflowTarget, "deploy_sha": req.DeploySHA}
	if err := e.Workflows.DispatchWorkflow(ctx, job.Repo, job.Workflow, job.Ref, inputs); err != nil {
		dispatchErr := fmt.Errorf("hubdeploy: dispatch %s for %s (job %s): %w", job.Workflow, req.Adapter, id, scrub(err.Error(), nonce))
		if voidErr := e.VoidJob(context.WithoutCancel(ctx), id); voidErr != nil {
			// The run may still claim the nonce: keep the lock for it.
			ok = true
			return Result{Adapter: req.Adapter, BlastRadius: blast, Job: &job},
				fmt.Errorf("%w; void job %s: %w (its lock stays held until the claim deadline or lock TTL)", dispatchErr, id, voidErr)
		}
		return Result{BlastRadius: blast}, dispatchErr
	}
	ok = true
	return Result{Adapter: req.Adapter, BlastRadius: blast, Job: &job}, nil
}

func newID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
