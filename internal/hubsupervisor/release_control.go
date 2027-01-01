package hubsupervisor

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release control (supervisor-release-control design §3, §5 and §9): the
// ReleaseController runs the steps of an approved release plan as a
// persisted run (hub_release_runs, hub_release_steps) for the
// versioned-artifact, staged-monorepo and continuous-gitops repository
// types. It saves each step's intent before it acts and its result after,
// looks an unfinished step's outside result up after a restart or a returned
// release before it acts again, starts no new step while an admin owns the
// release, rolls a failed rollout back with one revert pull request, freezes
// the other plans behind a run-scoped hold, and retries a failed release up
// to three attempts before a person decides.

// Release control names and defaults.
const (
	// ReleaseRunFlowName is the flow name of the release controller's wakes
	// and the Host's run slot.
	ReleaseRunFlowName = supervisorflows.ReleaseRunFlowName

	// The release-run wakes (design §10).
	WakeReleasePlanNeeded   = "release-plan-needed"
	WakeReleaseReviewNeeded = "release-review-needed"
	WakeReleaseStepFailed   = "release-step-failed"
	WakeReleaseSoakCheck    = releasesoak.WakeKindSoakCheck
	WakeReleaseNeedsHuman   = "release-needs-human"
	WakeReleaseResumed      = "release-resumed"
	// WakeReleaseState syncs release-run rollout and terminal state transitions
	// to connected supervisors without waking the LLM or opening an escalation.
	WakeReleaseState = "release-run-state"

	// ReleaseControlApproveKind is the approval card that binds a release
	// run to the digest of its plan contents when the plan approval did not
	// cover that digest, or when the contents changed after it (design §2).
	ReleaseControlApproveKind = releasecontrol.ApproveKind

	// Release control approval modes ([repos."<id>".release_control].approval_mode).
	ReleaseApprovalModePerStep    = "per_step"
	ReleaseApprovalModeSingleGate = "single_gate"

	// ReleaseFixLabelPrefix starts the label that marks a pull request as a
	// fix pull request of one release run: "release-run:<run id>".
	ReleaseFixLabelPrefix = "release-run:"

	// DefaultReleaseControlInterval is the controller's cadence.
	DefaultReleaseControlInterval = time.Minute
	// ReleaseRolloutVerifyTimeout is how long a merged rollout may take to
	// run the new version before the attempt fails (design §5).
	ReleaseRolloutVerifyTimeout = 20 * time.Minute
	// ReleaseOperatorClaimTimeout is how long a dispatched operator step may
	// wait for its job's claim (design §6).
	ReleaseOperatorClaimTimeout = 15 * time.Minute
	// ReleaseOperatorResultGrace is how long a finished operator job may take
	// to report its result before the step fails.
	ReleaseOperatorResultGrace = 5 * time.Minute
	// ReleaseFleetUpdateTimeout is how long a live host may take to reach the
	// fleet target before the run escalates (design §7).
	ReleaseFleetUpdateTimeout = 2 * time.Hour
	// ReleaseMergeWaitTimeout is how long the run waits for a rollout or
	// rollback pull request to become mergeable and merge at one head
	// before it stops for a person; red checks stop it at once.
	ReleaseMergeWaitTimeout = time.Hour
	// ReleaseFluxChecksGrace is how long a verified tag-only Flux rollout PR
	// may wait with no check runs before the hub pushes one empty commit to
	// trigger pull_request workflows.
	ReleaseFluxChecksGrace = time.Minute
	// ReleaseFrozenWaitTimeout is how long a healthy soak waits while its
	// release plan stays frozen or cancelled before escalating to a person.
	ReleaseFrozenWaitTimeout = 2 * time.Hour
	// ReleaseSupervisorWait is how long a needed review or diagnosis waits
	// for the supervisor before it escalates (design §12).
	ReleaseSupervisorWait = 30 * time.Minute
	// ReleaseCINoJobsGrace is how long main CI may report no run at all
	// before it counts as a run with no jobs.
	ReleaseCINoJobsGrace = 10 * time.Minute

	// Audit actions of the controller.
	AuditActionReleaseRunTransition   = "release_run.transition"
	AuditActionReleaseRunStep         = "release_run.step"
	AuditActionReleaseRunApproved     = "release_run.approved"
	AuditActionReleaseRunMerge        = "release_run.merge"
	AuditActionReleaseRunRollback     = "release_run.rollback"
	AuditActionReleaseRunHold         = "release_run.hold"
	AuditActionReleaseRunGrantRevoked = "release_run.grant_revoked"

	// approvalGrantStepSeq is the fixed seq for the attempt-1 approval_grant
	// bookkeeping step; forward steps use 1..N, fix/rollback use maxSeq+1 >= 1,
	// and ci_rerun uses -1, so -2 never collides.
	approvalGrantStepSeq = -2

	// stepKindFix is the bookkeeping step of a failed attempt: the failure,
	// the plans it froze and the run's fix pull requests.
	stepKindFix = "fix"

	stopConflictEscalated releasecontrol.StopCode = "conflict-escalated"
	stopPromoteRejected   releasecontrol.StopCode = "promote-rejected"
	stopPlanClosed        releasecontrol.StopCode = "planned-pr-closed"
	stopNotApprovable     releasecontrol.StopCode = "control-not-approvable"
	// stopMergeStuck stops a run whose rollout or rollback pull request
	// has red checks or did not merge within ReleaseMergeWaitTimeout.
	stopMergeStuck releasecontrol.StopCode = "merge-stuck"
	// stopPlanFrozen stops a run whose healthy soak waited on a frozen or
	// cancelled plan past ReleaseFrozenWaitTimeout.
	stopPlanFrozen releasecontrol.StopCode = "plan-frozen"
)

// ReleaseOperatorTarget is one trusted operator target
// ([repos."<id>".release_control.operator_targets."<target>"]).
type ReleaseOperatorTarget struct {
	// Repo is the owner/name repository whose workflow runs the step; ""
	// is the plan's repository.
	Repo string
	// Workflow is the workflow file dispatched on Ref; "" pauses the run
	// for a person to run the step and confirm it.
	Workflow string
	// Ref is the branch the workflow is dispatched on; "" is "main".
	Ref string
}

// ReleaseProbe is one trusted soak and rollout probe
// ([repos."<id>".release_control.probes."<name>"]). Exactly one of URL or
// Workflow is set.
type ReleaseProbe struct {
	// URL is an http(s) endpoint probed with GET; a 2xx response passes.
	URL string
	// Workflow is a GitHub Actions workflow filename whose latest run on Ref
	// in Repo must have completed with conclusion "success".
	Workflow string
	// Repo is the owner/name repository for Workflow; "" is the plan's
	// repository.
	Repo string
	// Ref is the branch for Workflow; "" is "main".
	Ref string
}

// ReleaseControlRepoPolicy is a repository's trusted release control policy
// ([repos."<id>".release_control] in --supervisor-config). The zero value is
// disabled. Enabled requires the repository's release pipeline.
type ReleaseControlRepoPolicy struct {
	Enabled bool
	// ApprovalMode is "per_step" (default when "") or "single_gate".
	ApprovalMode string
	// MaxAttempts is 1..3; 0 is 3.
	MaxAttempts int
	// SoakMinutes and SoakMinutesHighRisk are the configured soak lengths
	// (0 takes 60 and 120); a plan can only lengthen them.
	SoakMinutes         int
	SoakMinutesHighRisk int
	// GatePaths are the gate_paths globs: a fix that changes one asks.
	GatePaths []string
	// RiskPaths extend the risk paths that require a combined-change review.
	RiskPaths releaseplan.RiskPaths
	// RolloutRepo, RolloutFile and RolloutMarker name the GitOps file and the
	// line ($imagepolicy marker) that carries the released image tag of a
	// versioned-artifact repository. RolloutBranch is the rollout
	// repository's default branch ("" is "main").
	RolloutRepo   string
	RolloutFile   string
	RolloutMarker string
	RolloutBranch string
	// RolloutWorkflows are the workflow files that apply a staged-monorepo
	// or continuous-gitops rollout; "" takes the type's defaults.
	RolloutWorkflows []string
	// InstancePinPrefix is the head ref prefix of a staged-monorepo's
	// generated instance pin pull request ("" is "release-pin/").
	InstancePinPrefix string
	// Fleet adds the fleet update (versioned-artifact only).
	Fleet bool
	// OperatorTargets are the configured operator targets by name.
	OperatorTargets map[string]ReleaseOperatorTarget
	// RequireProbes overrides whether probes are required for this repository:
	// true requires probes for every archetype, false opts out, and nil
	// follows the run's archetype (required for staged-monorepo and
	// continuous-gitops). Missing or unreadable probes never pass rollout or soak.
	RequireProbes *bool
	// Probes are the configured URL or workflow probes by name.
	Probes map[string]ReleaseProbe
	// Soak are the repository's soak signal readers and SoakConfig its thresholds.
	Soak       releasesoak.Sources
	SoakConfig releasesoak.Config
	// ReleaseWorkflow is the post-merge release workflow name verified for
	// step 6 ("" is DefaultReleaseWorkflowName).
	ReleaseWorkflow string
}

func (p ReleaseControlRepoPolicy) releaseWorkflow() string {
	return cmp.Or(p.ReleaseWorkflow, DefaultReleaseWorkflowName)
}

// EffectiveApprovalMode returns the configured approval mode, defaulting ""
// to ReleaseApprovalModePerStep.
func (p ReleaseControlRepoPolicy) EffectiveApprovalMode() string {
	return cmp.Or(p.ApprovalMode, ReleaseApprovalModePerStep)
}

// SingleGate reports whether release control is enabled in single_gate mode.
func (p ReleaseControlRepoPolicy) SingleGate() bool {
	return p.Enabled && p.ApprovalMode == ReleaseApprovalModeSingleGate
}

// ProbesRequired reports whether probes are required for a run of archetype a.
// An explicit RequireProbes value wins; otherwise staged-monorepo and
// continuous-gitops require probes.
func (p ReleaseControlRepoPolicy) ProbesRequired(a releasecontrol.Archetype) bool {
	if p.RequireProbes != nil {
		return *p.RequireProbes
	}
	return a == releasecontrol.ArchetypeStagedMonorepo || a == releasecontrol.ArchetypeContinuousGitOps
}

func (p ReleaseControlRepoPolicy) rolloutBranch() string { return cmp.Or(p.RolloutBranch, "main") }

func (p ReleaseControlRepoPolicy) rolloutWorkflows(a releasecontrol.Archetype) []string {
	if len(p.RolloutWorkflows) > 0 {
		return p.RolloutWorkflows
	}
	switch a {
	case releasecontrol.ArchetypeStagedMonorepo:
		return []string{"asherah_deploy.yml"}
	case releasecontrol.ArchetypeContinuousGitOps:
		return []string{"infra_deploy_safe.yml", "hosts_apply.yml"}
	}
	return nil
}

func (p ReleaseControlRepoPolicy) operatorTargetNames() []string {
	out := make([]string, 0, len(p.OperatorTargets))
	for name := range p.OperatorTargets {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ReleaseControlStore is the part of the store the controller uses.
type ReleaseControlStore interface {
	RepoStore
	ReleaseTrainReader
	ReleaseOwnerReader
	ApprovalStore
	hubstore.ReleaseRunStore
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
	GetReleasePlan(ctx context.Context, planID string) (hubstore.ReleasePlan, error)
	GetReleasePlanFreezeState(ctx context.Context, planID string) (string, error)
	ListReleasePlans(ctx context.Context, f hubstore.ReleasePlanFilter) ([]hubstore.ReleasePlan, error)
	UpdateReleasePlanIfState(ctx context.Context, p hubstore.ReleasePlan, expectedState string) error
	ListReleaseQualifications(ctx context.Context, f hubstore.ReleaseQualificationFilter) ([]hubstore.ReleaseQualification, error)
	UpsertReleaseQualification(ctx context.Context, q hubstore.ReleaseQualification) (hubstore.ReleaseQualification, error)
	ListReleasePromotions(ctx context.Context, f hubstore.ReleasePromotionFilter) ([]hubstore.ReleasePromotion, error)
	ListReleasePRs(ctx context.Context, f hubstore.ReleasePRFilter) ([]hubstore.ReleasePR, error)
	UpsertReleasePR(ctx context.Context, pr hubstore.ReleasePR) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ ReleaseControlStore = hubstore.Store(nil)

// ReleaseControlForge is the forge the controller acts through;
// *hubforge.Client implements it for every repository the hub's credential
// may reach, including a rollout repository the hub does not manage.
type ReleaseControlForge interface {
	GetPR(ctx context.Context, repo hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error)
	ListOpenPRs(ctx context.Context, repo hubstore.Repo, authors, labels []string) ([]supervisorforge.PRSummary, error)
	PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error)
	MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error
	ClosePR(ctx context.Context, repo hubstore.Repo, number int, comment string) error
	BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)
	WorkflowRunsForSHA(ctx context.Context, repo hubstore.Repo, sha string) ([]github.WorkflowRun, error)
	ListWorkflowFileRuns(ctx context.Context, repo hubstore.Repo, workflow string, q hubforge.WorkflowRunQuery) ([]github.WorkflowRun, error)
	ListRunJobs(ctx context.Context, repo hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error)
	ReadWorkflowArtifactFile(ctx context.Context, repo hubstore.Repo, runID int64, artifactName, entryName string) ([]byte, error)
	DispatchWorkflow(ctx context.Context, repo hubstore.Repo, workflow, ref string, inputs map[string]string) error
	RerunWorkflowRun(ctx context.Context, repo hubstore.Repo, runID int64) error
	RerunFailedJobs(ctx context.Context, repo hubstore.Repo, runID int64) error
	GetFile(ctx context.Context, repo hubstore.Repo, ref, path string) (*hubforge.RepoFile, error)
	ReadRepoFile(ctx context.Context, repo hubstore.Repo, ref, path string) ([]byte, bool, error)
	CommitFile(ctx context.Context, repo hubstore.Repo, branch, path, message string, content []byte, blobSHA string) (string, error)
	CreateEmptyCommit(ctx context.Context, repo hubstore.Repo, branch, expectedHeadSHA, message string) (string, error)
	OpenRevertPR(ctx context.Context, repo hubstore.Repo, rev hubforge.CommitReverter, req hubforge.RevertPRRequest) (*hubforge.CreatedPR, error)
	ViewRelease(ctx context.Context, repo hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error)
}

var (
	_ ReleaseControlForge             = (*hubforge.Client)(nil)
	_ hubserver.ReleasePRContentForge = ReleaseControlForge(nil)
	_ ReleasePipelineForge            = ReleaseControlForge(nil)
)

// ReleaseRuntimeReading is the hub's own process as it runs now.
type ReleaseRuntimeReading struct {
	// Version is the running lotan-server version, without a leading "v".
	Version string
	// Healthy is the hub's own /healthz verdict.
	Healthy bool
	// BootID and StartedAt identify the process, so a restart shows.
	BootID    string
	StartedAt time.Time
}

// ReleaseRuntime reads the hub's own running version and health: a
// versioned-artifact rollout of the hub itself is verified from inside the
// new process, with no cluster access.
type ReleaseRuntime interface {
	ReadRuntime(ctx context.Context) (ReleaseRuntimeReading, error)
}

// ReleaseFleetTarget is the version hosts of one group follow (design §7).
type ReleaseFleetTarget struct {
	// Version is the release version without a leading "v" (the hub
	// refuses one).
	Version string
	// Rollback moves hosts back to Version from their own snapshots.
	Rollback bool
	// Group is the host group; "" is every group (hubserver's
	// SetFleetTargetAll), so a group whose first host registers later
	// follows it too.
	Group string
	// Early marks the plan's early host group target.
	Early bool
	// Settings are the plan's host settings: written after an upgrade and
	// removed before a rollback below their MinVersion.
	Settings []releasecontrol.HostSetting
	// MinGeneration, when set, is the lowest generation the target may be
	// published at. Hub targets live in memory: after a hub restart the
	// controller republishes a stored target at its stored generation, and
	// floors a new one above the generations hosts already acted on (a host
	// ignores a generation at or below its own).
	MinGeneration uint32
}

// ReleaseFleetProgress is how far live hosts are on one generation. It
// uses hubserver.FleetStatus's terms: OnTarget are live hosts on the
// target, live hosts not on it lag behind (Live minus OnTarget), and
// Offline hosts are listed but never block.
type ReleaseFleetProgress struct {
	// Live are the live hosts; OnTarget those of them on the generation.
	Live     []string
	OnTarget []string
	// Offline are offline hosts not on the target; they never block.
	Offline []string
}

// ReleaseFleet stores and reads the fleet version target the hub sends to
// hosts (implemented by the hub server's fleet target store).
type ReleaseFleet interface {
	// CurrentFleetTarget is group's stored target and generation; ok is
	// false when none is stored.
	CurrentFleetTarget(ctx context.Context, hubRepoID, group string) (t ReleaseFleetTarget, generation uint32, ok bool, err error)
	// PublishFleetTarget stores a new target and returns its generation.
	PublishFleetTarget(ctx context.Context, hubRepoID string, t ReleaseFleetTarget) (uint32, error)
	FleetProgress(ctx context.Context, hubRepoID string, generation uint32) (ReleaseFleetProgress, error)
}

// ReleaseImageChecker reports whether the container image of a released
// version is published.
type ReleaseImageChecker interface {
	ImagePublished(ctx context.Context, repo hubstore.Repo, version string) (bool, error)
}

// ReleaseChangedSides lists what each side of a planned pull request changed
// since their merge base; *hubcloseout.Mirrors implements it.
type ReleaseChangedSides interface {
	ChangedSides(ctx context.Context, repo hubstore.Repo, baseRef, headRef string) (hubcloseout.ChangedSides, error)
}

var _ ReleaseChangedSides = (*hubcloseout.Mirrors)(nil)

// ReleaseMergedChange is one change that landed on the default branch.
type ReleaseMergedChange struct {
	// PR is the pull request number, 0 for a commit pushed without one.
	PR      int
	Subject string
}

// ReleaseHistory lists what landed on the default branch between two
// commits, oldest first, so a retry sees everything merged since the last
// attempt.
type ReleaseHistory interface {
	MergedBetween(ctx context.Context, repo hubstore.Repo, fromSHA, toSHA string) ([]ReleaseMergedChange, error)
}

// ReleaseItemRisk scores the planned pull requests for the plan digest: the
// risk class and migrations of each (design §2).
type ReleaseItemRisk interface {
	ItemRisks(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan, c releasecontrol.Control) ([]releasecontrol.ItemRisk, error)
}

// ReleaseMergeAcceptance resolves the epic acceptance gate of a planned pull
// request: whether it applies and the epic's recorded acceptance state.
type ReleaseMergeAcceptance interface {
	MergeAcceptance(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) (required bool, st *acceptance.State, err error)
}

// ReleaseClientVersions is the hub dispatcher's per-repository minimum client
// version (supervisor-release-control design §7); *hubdispatch.Dispatcher
// implements it. The version is held in memory only, so the controller reads
// it and applies it again on every pass.
type ReleaseClientVersions interface {
	// SetMinClientVersion makes the repository's beads lease only to workers
	// at version or later; "" clears the minimum.
	SetMinClientVersion(hubRepoID, version string) error
	// MinClientVersion is the repository's minimum now, "" for none.
	MinClientVersion(hubRepoID string) string
}

// ReleaseControllerOptions configures a ReleaseController. Store, Forge and
// Policy are required; every other dependency is required only by the
// repositories and steps that use it, which fail closed without it.
type ReleaseControllerOptions struct {
	Store ReleaseControlStore
	Forge ReleaseControlForge
	// Reverter pushes the revert branch of a rollback pull request.
	Reverter hubforge.CommitReverter
	// Policy is each repository's release control policy.
	Policy func(repo hubstore.Repo) ReleaseControlRepoPolicy
	// Pipeline is the release pipeline manager; the controller records the
	// soak verdict on its plans and promotions.
	Pipeline *ReleasePipelineManager
	// FixBeads files the conflict and combined-change review fix beads.
	FixBeads *ReleaseFixBeads
	// Sides lists both sides of a planned pull request for the
	// combined-change review rule; nil requires the review only after a
	// conflicted sync.
	Sides ReleaseChangedSides
	// History lists what landed between attempts; nil checks only the
	// run's own fix pull requests before a retry.
	History ReleaseHistory
	// ItemRisk scores planned pull requests for the digest; nil binds the
	// digest to the plan contents, risk class and migrations alone.
	ItemRisk ReleaseItemRisk
	// Acceptance resolves the epic acceptance gate of planned pull requests.
	Acceptance ReleaseMergeAcceptance
	// Runtime verifies the hub's own rollout (versioned-artifact).
	Runtime ReleaseRuntime
	// Fleet publishes the fleet version target (versioned-artifact with
	// fleet).
	Fleet ReleaseFleet
	// Images checks the released image; nil relies on the release assets.
	Images ReleaseImageChecker
	// Relay drains filed fix beads.
	Relay supervisorflows.ActionRelay
	// ClientVersions is the dispatcher the plan items' minClientVersion is
	// applied to once their rollout is verified live on the hub; nil applies
	// none.
	ClientVersions ReleaseClientVersions
	// InstanceID names this server in step row locks; "" is random.
	InstanceID string
	// Actor is the audit name; "" is the hub's own actor.
	Actor string
	// OnChange is called once per repository after its runs changed.
	OnChange func(hubRepoID string)
	// OnStepReported is called when the hub's claim or result route
	// changed a step of run runID (StepReported), or a control document
	// was attached to it (AttachControl), so the host can run the
	// controller early; it must not block.
	OnStepReported func(hubRepoID, runID string)
	// ReconcileQualification applies a newly synced qualification to planID
	// through the host's ReleasePipelineFlowName run slot so its wakes are
	// routed and it never overlaps a pipeline pass; nil leaves reconciliation
	// to the periodic pipeline tick.
	ReconcileQualification func(ctx context.Context, repo hubstore.Repo, planID string) error
	// DeployHoldChanged is called after a run set or lifted its release
	// hold, so the host pushes the repository's deploy authorization (whose
	// effective state reads release_hold) to the dashboard and connected
	// workers; nil pushes nothing.
	DeployHoldChanged func(ctx context.Context, hubRepoID string)
	// LockReleaseState takes the hub server's per-repository release-state
	// lock and returns its unlock: a run's read and rewrite of the release
	// train row (its hold) holds it, so a hold or mode another writer sets
	// meanwhile is never erased. nil locks nothing (no server in process).
	LockReleaseState func(hubRepoID string) func()
	Now              func() time.Time
	Log              *slog.Logger
}

// ReleaseController runs approved release plans as persisted release runs.
// Its PlanAuthorization is the ReleasePlanSource of closeout, the branch
// syncer and the release PR manager, and its hooks change three release
// pipeline rules for repositories it controls.
type ReleaseController struct {
	o ReleaseControllerOptions

	mu sync.Mutex
	// adopted holds runs looked up since this process started.
	adopted map[string]bool
	// owned is each repository's admin ownership at the last tick.
	owned map[string]bool
	// lastState is each run's state at the last tick.
	lastState map[string]string
	// reraised holds the runs whose stored escalations this process raised
	// again (rcRun.reraise).
	reraised map[string]bool
	// minApplied is the minimum client version this controller applied to
	// each repository's dispatcher, so one it stops controlling is cleared.
	minApplied map[string]string
	// pendingWakes holds state-sync wakes emitted by API actions (Cancel,
	// Resume) outside TickReport, drained on the next TickReport.
	pendingWakes []supervisorflows.WakeException
}

// NewReleaseController validates o and builds a controller.
func NewReleaseController(o ReleaseControllerOptions) (*ReleaseController, error) {
	switch {
	case o.Store == nil:
		return nil, errors.New("release control: a store is required")
	case o.Forge == nil:
		return nil, errors.New("release control: a forge is required")
	case o.Policy == nil:
		return nil, errors.New("release control: a policy is required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if strings.TrimSpace(o.InstanceID) == "" {
		var b [8]byte
		_, _ = rand.Read(b[:])
		o.InstanceID = "hub-" + hex.EncodeToString(b[:])
	}
	if o.FixBeads != nil && o.FixBeads.Now == nil {
		o.FixBeads.Now = o.Now
	}
	return &ReleaseController{o: o, adopted: map[string]bool{}, owned: map[string]bool{}, lastState: map[string]string{}, reraised: map[string]bool{}, minApplied: map[string]string{}}, nil
}

func (c *ReleaseController) actor() string {
	return cmp.Or(strings.TrimSpace(c.o.Actor), hubstore.DefaultHubActor)
}

func (c *ReleaseController) policy(repo hubstore.Repo) ReleaseControlRepoPolicy {
	if c == nil || c.o.Policy == nil {
		return ReleaseControlRepoPolicy{}
	}
	return c.o.Policy(repo)
}

// Controls reports whether release control is enabled for repo.
func (c *ReleaseController) Controls(repo hubstore.Repo) bool { return c.policy(repo).Enabled }

// liveRunStates are the run states the controller drives.
var liveRunStates = []string{
	hubstore.ReleaseRunPreparing, hubstore.ReleaseRunMerging, hubstore.ReleaseRunQualifying,
	hubstore.ReleaseRunAwaitingPromotion, hubstore.ReleaseRunReleasing, hubstore.ReleaseRunRollingOut,
	hubstore.ReleaseRunSoaking, hubstore.ReleaseRunUpdatingFleet, hubstore.ReleaseRunRollingBack,
	hubstore.ReleaseRunRetrying, hubstore.ReleaseRunNeedsHuman,
}

// openRunStates are the run states of a run that has not ended: the live
// ones and fixing, which the v13 schema stores but no transition enters, so
// the controller never drives it and only an admin's cancel ends it. A plan
// has at most one open run: a run found in fixing is never joined by a
// second one.
var openRunStates = append(slices.Clone(liveRunStates), hubstore.ReleaseRunFixing)

// approvedPlanStates are the plan states after the plan's approval.
var approvedPlanStates = []string{
	hubstore.ReleasePlanActive, hubstore.ReleasePlanQualifying, hubstore.ReleasePlanAwaitingPromotionApproval,
	hubstore.ReleasePlanPromoting, hubstore.ReleasePlanSoaking, hubstore.ReleasePlanNeedsHuman,
}

// Tick drives every live release run of every controlled repository once.
// A failing repository does not stop the others; the errors are joined.
func (c *ReleaseController) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	rep, err := c.TickReport(ctx)
	return rep.Wakes, err
}

// ReleaseRunLevelKinds are the escalation kinds of a release run that close
// once the run no longer stands behind them (TickReport): its needs-human
// and train-freeze sev1s.
var ReleaseRunLevelKinds = []string{WakeReleaseNeedsHuman, WakeReleaseStepFailed}

// TickReport is Tick with the pass's level report: every key it emitted, and
// the keys and key prefixes its runs still stand behind (FlowReport.Standing)
// although they raised them once, on an earlier pass. A run stands behind
// its needs-human escalations while it needs a human; its freeze while it
// retries or rolls back; the needs-human escalation of its missing
// diagnosis while it retries with no fix pull request (raised again once its
// last fix pull request closes unmerged); that of a combined
// review nobody posted while the review is still missing; and that of an
// operator step while the step waits for its confirmation. A released,
// cancelled or resumed run stands behind none of those, so level pruning
// (ReleaseRunLevelKinds) closes them as cause_gone. A repository whose pass
// failed is reported unobserved, so nothing of it is closed.
func (c *ReleaseController) TickReport(ctx context.Context) (supervisorflows.FlowReport, error) {
	if c == nil {
		return supervisorflows.FlowReport{}, nil
	}
	rep := supervisorflows.FlowReport{Emitted: map[string]bool{}}
	c.mu.Lock()
	pending := c.pendingWakes
	c.pendingWakes = nil
	c.mu.Unlock()
	for _, w := range pending {
		rep.Wakes = append(rep.Wakes, w)
		rep.Emitted[w.DedupKey] = true
	}
	repos, err := c.o.Store.ListRepos(ctx)
	if err != nil {
		rep.Unobserved = map[string]bool{"": true}
		return rep, err
	}
	var errs []error
	unobserved := func(repo string) {
		if rep.Unobserved == nil {
			rep.Unobserved = map[string]bool{}
		}
		rep.Unobserved[repo] = true
	}
	for _, repo := range repos {
		pol := c.policy(repo)
		if !pol.Enabled {
			// Not looked at: its runs' escalations are left alone.
			unobserved(repo.HubRepoID)
			if err := c.releaseMinClientVersion(repo.HubRepoID); err != nil {
				errs = append(errs, fmt.Errorf("release control %s: %w", repo.HubRepoID, err))
			}
			continue
		}
		r := c.newRepoRun(ctx, repo, pol)
		r.reconcile()
		if r.changed && c.o.OnChange != nil {
			c.o.OnChange(repo.HubRepoID)
		}
		rep.Wakes = append(rep.Wakes, r.wakes...)
		for _, w := range r.wakes {
			rep.Emitted[w.DedupKey] = true
		}
		for _, k := range r.standing {
			if k.prefix {
				rep.Standing = append(rep.Standing, k.key)
			} else {
				rep.Emitted[k.key] = true
			}
		}
		if err := errors.Join(r.errs...); err != nil {
			unobserved(repo.HubRepoID)
			errs = append(errs, fmt.Errorf("release control %s: %w", repo.HubRepoID, err))
		}
	}
	return rep, errors.Join(errs...)
}

// rcRepo is one repository's pass.
type rcRepo struct {
	c     *ReleaseController
	ctx   context.Context
	repo  hubstore.Repo
	pol   ReleaseControlRepoPolicy
	now   time.Time
	owner *hubstore.ReleaseOwner
	// returned is set when the release came back from an admin since the
	// last tick: every run looks the outside state up again.
	returned bool
	// minClient is the highest minClientVersion of the runs whose rollout is
	// verified live on the hub; minUnsure is set when a run's contents or
	// steps could not be read, so the minimum is neither lowered nor cleared
	// this pass.
	minClient string
	minUnsure bool

	changed bool
	wakes   []supervisorflows.WakeException
	// standing are the escalation keys the pass's runs still stand behind.
	standing []rcStandingKey
	errs     []error
}

// rcStandingKey is one escalation key a run stands behind: an exact dedup
// key, or with prefix every key that starts with it.
type rcStandingKey struct {
	key    string
	prefix bool
}

func (c *ReleaseController) newRepoRun(ctx context.Context, repo hubstore.Repo, pol ReleaseControlRepoPolicy) *rcRepo {
	return &rcRepo{c: c, ctx: ctx, repo: repo, pol: pol, now: c.o.Now()}
}

func (r *rcRepo) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

func (r *rcRepo) loadOwner() error {
	rec, err := r.c.o.Store.GetReleaseOwner(r.ctx, r.repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		return fmt.Errorf("reading release owner: %w", err)
	case rec.OwnerRole == hubserver.RoleAdmin:
		r.owner = &rec
	}
	r.c.mu.Lock()
	r.returned = r.c.owned[r.repo.HubRepoID] && r.owner == nil
	r.c.owned[r.repo.HubRepoID] = r.owner != nil
	r.c.mu.Unlock()
	return nil
}

func (r *rcRepo) reconcile() {
	if err := r.loadOwner(); err != nil {
		r.errs = append(r.errs, err)
		return
	}
	runs, err := r.c.o.Store.ListReleaseRuns(r.ctx, hubstore.ReleaseRunFilter{HubRepoID: r.repo.HubRepoID, States: liveRunStates})
	if err != nil {
		r.fail("listing release runs: %w", err)
		return
	}
	withRun := map[string]bool{}
	slices.SortStableFunc(runs, func(a, b hubstore.ReleaseRun) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, run := range runs {
		withRun[run.PlanID] = true
		// The run as the pass left it: bound by this pass's approval, or
		// ended by its last step.
		if final := r.drive(run); slices.Contains(liveRunStates, final.State) {
			r.noteMinClientVersion(final)
		}
	}
	r.applyMinClientVersion()
	plans, err := r.c.o.Store.ListReleasePlans(r.ctx, hubstore.ReleasePlanFilter{HubRepoID: r.repo.HubRepoID, States: approvedPlanStates})
	if err != nil {
		r.fail("listing release plans: %w", err)
		return
	}
	for _, p := range plans {
		if withRun[p.PlanID] {
			continue
		}
		if done, err := r.c.o.Store.ListReleaseRuns(r.ctx, hubstore.ReleaseRunFilter{HubRepoID: r.repo.HubRepoID, PlanID: p.PlanID, Limit: 1}); err != nil {
			r.fail("plan %s: listing its runs: %w", p.PlanID, err)
			continue
		} else if len(done) > 0 {
			continue // a released or cancelled run already ran this plan
		}
		r.wake(WakeReleasePlanNeeded, supervisorflows.WakeActionable, p.PlanID,
			fmt.Sprintf("Release plan %s of %s is approved but has no release control document: propose its %s contents", p.PlanID, r.repo.HubRepoID, releasecontrol.SchemaV1),
			p.PlanID, map[string]any{"plan_id": p.PlanID, "state": p.State})
	}
}

// noteMinClientVersion folds the minClientVersion of run's items into the
// repository's minimum once the run's rollout is verified live on the hub
// (from the rollout's verification step on) and lifts it as soon as the run
// rolls back or ends. A run still before rollout verification restricts no
// worker, so a plan whose minimum equals its own version never deadlocks its
// own preparation, conflict resolution or retry.
func (r *rcRepo) noteMinClientVersion(run hubstore.ReleaseRun) {
	if r.c.o.ClientVersions == nil || strings.TrimSpace(run.ControlDigest) == "" {
		return
	}
	control, err := releasecontrol.Parse([]byte(run.ControlJSON))
	if err != nil {
		r.minUnsure = true // drive reports it
		return
	}
	hasMin := false
	for _, it := range control.Items {
		if strings.TrimSpace(it.MinClientVersion) != "" {
			hasMin = true
			break
		}
	}
	if !hasMin {
		return
	}
	live, err := r.rolloutVerifiedLive(run)
	if err != nil {
		r.fail("run %s: reading steps for minimum client version: %w", run.RunID, err)
		r.minUnsure = true
		return
	}
	if !live {
		return
	}
	for _, it := range control.Items {
		v := strings.TrimSpace(it.MinClientVersion)
		if v == "" {
			continue
		}
		if r.minClient == "" {
			r.minClient = v
			continue
		}
		order, ok := hubversion.Compare(v, r.minClient)
		if !ok {
			r.fail("run %s: item %s has minClientVersion %q that does not compare with %q", run.RunID, it.Name(), v, r.minClient)
			r.minUnsure = true
			continue
		}
		if order > 0 {
			r.minClient = v
		}
	}
}

// rolloutVerifiedLive reports whether run's current attempt has verified its
// rollout live on the hub and has not begun rolling back.
func (r *rcRepo) rolloutVerifiedLive(run hubstore.ReleaseRun) (bool, error) {
	switch run.State {
	case hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunRetrying:
		return false, nil
	}
	steps, err := r.c.o.Store.ListReleaseSteps(r.ctx, run.RunID, run.Attempt)
	if err != nil {
		return false, err
	}
	verified := false
	for _, s := range steps {
		switch s.Kind {
		case string(releasecontrol.StepRollout):
			if s.Status == hubstore.ReleaseStepSucceeded {
				verified = true
			}
		case string(releasecontrol.StepRollback):
			return false, nil
		}
	}
	return verified, nil
}

// applyMinClientVersion makes the dispatcher's minimum client version of the
// repository the one its approved runs call for, and clears it once none is
// live. The dispatcher keeps it in memory only, so every pass reads it and
// applies it again after a restart.
func (r *rcRepo) applyMinClientVersion() {
	if r.c.o.ClientVersions == nil || r.minUnsure {
		return
	}
	if err := r.c.setMinClientVersion(r.repo.HubRepoID, r.minClient); err != nil {
		r.errs = append(r.errs, err)
	}
}

// releaseMinClientVersion clears the minimum this controller applied to a
// repository it no longer controls.
func (c *ReleaseController) releaseMinClientVersion(hubRepoID string) error {
	c.mu.Lock()
	applied := c.minApplied[hubRepoID]
	c.mu.Unlock()
	if applied == "" || c.o.ClientVersions == nil {
		return nil
	}
	return c.setMinClientVersion(hubRepoID, "")
}

func (c *ReleaseController) setMinClientVersion(hubRepoID, version string) error {
	cv := c.o.ClientVersions
	if cv.MinClientVersion(hubRepoID) != version {
		if err := cv.SetMinClientVersion(hubRepoID, version); err != nil {
			return fmt.Errorf("applying the minimum client version %q: %w", version, err)
		}
		if version == "" {
			c.o.Log.Info("release control: cleared the minimum client version", "repo", hubRepoID)
		} else {
			c.o.Log.Info("release control: applied the minimum client version", "repo", hubRepoID, "version", version)
		}
	}
	c.mu.Lock()
	if version == "" {
		delete(c.minApplied, hubRepoID)
	} else {
		c.minApplied[hubRepoID] = version
	}
	c.mu.Unlock()
	return nil
}

func (r *rcRepo) wake(kind string, sev supervisorflows.WakeSeverity, target, summary, dedupPart string, facts map[string]any) {
	r.wakes = append(r.wakes, supervisorflows.WakeException{
		Kind: kind, Severity: sev, Flow: ReleaseRunFlowName, Repo: r.repo.HubRepoID, Target: target,
		Summary:  supervisorflows.Scrub(summary, 400),
		Facts:    facts,
		DedupKey: r.wakeKey(kind, target, dedupPart),
	})
}

// wakeKey is the dedup key of the repository's wake of kind about target,
// bounded as the stored key is so a standing key matches it.
func (r *rcRepo) wakeKey(kind, target, dedupPart string) string {
	return supervisorflows.Scrub(strings.Join([]string{ReleaseRunFlowName, kind, r.repo.HubRepoID, target, dedupPart}, "|"), supervisorflows.MaxWakeDedupKeyBytes)
}

// stands records that a run still stands behind the escalation of kind about
// target with dedupPart, or, with prefix, behind every one about target.
func (r *rcRepo) stands(kind, target, dedupPart string, prefix bool) {
	r.standing = append(r.standing, rcStandingKey{key: r.wakeKey(kind, target, dedupPart), prefix: prefix})
}

func (r *rcRepo) audit(action, target, outcome, reason string, detail map[string]any) {
	raw, _ := json.Marshal(detail)
	if _, err := r.c.o.Store.AppendAudit(r.ctx, hubstore.AuditEntry{
		At: r.now.UTC(), ActorRole: "system", ActorName: r.c.actor(), HubRepoID: r.repo.HubRepoID,
		Action: action, Target: target, Outcome: outcome, Reason: supervisorflows.Scrub(reason, 1024), DetailJSON: string(raw),
	}); err != nil {
		r.fail("auditing %s: %w", action, err)
	}
}

// ---- one run ----

// rcRun is one run's pass.
type rcRun struct {
	*rcRepo
	run     hubstore.ReleaseRun
	plan    hubstore.ReleasePlan
	control releasecontrol.Control
	// relookup is set after a restart, a returned release or a resume.
	relookup bool
	// open caches each repository's open pull requests for one pass.
	open map[string][]supervisorforge.PRSummary
}

func (r *rcRun) archetype() releasecontrol.Archetype {
	return releasecontrol.Archetype(cmp.Or(strings.TrimSpace(r.plan.Archetype), string(releasecontrol.ArchetypeVersionedArtifact)))
}

func (r *rcRun) maxAttempts() int {
	n, err := releasecontrol.MaxAttempts(r.pol.MaxAttempts)
	if err != nil {
		return releasecontrol.MaxAttemptLimit
	}
	return n
}

// drive runs one pass of run and returns the run as the pass left it.
func (r *rcRepo) drive(run hubstore.ReleaseRun) hubstore.ReleaseRun {
	plan, err := r.c.o.Store.GetReleasePlan(r.ctx, run.PlanID)
	if err != nil {
		r.fail("run %s: reading plan %s: %w", run.RunID, run.PlanID, err)
		return run
	}
	control, err := releasecontrol.Parse([]byte(run.ControlJSON))
	if err != nil {
		r.fail("run %s: %w", run.RunID, err)
		return run
	}
	rr := &rcRun{rcRepo: r, run: run, plan: plan, control: control}
	r.c.mu.Lock()
	rr.relookup = !r.c.adopted[run.RunID] || r.returned
	last := r.c.lastState[run.RunID]
	r.c.mu.Unlock()
	if last == hubstore.ReleaseRunNeedsHuman && run.State != hubstore.ReleaseRunNeedsHuman {
		// A person resumed the run: look everything up again and say so.
		rr.relookup = true
		r.wake(WakeReleaseResumed, supervisorflows.WakeActionable, run.RunID,
			fmt.Sprintf("Release run %s of plan %s was resumed at %s", run.RunID, run.PlanID, run.State), run.State+":"+run.UpdatedAt.UTC().Format(time.RFC3339),
			map[string]any{"run_id": run.RunID, "plan_id": run.PlanID, "state": run.State, "attempt": run.Attempt})
	}
	rr.step()
	n := len(rr.errs)
	rr.standBehind()
	if len(rr.errs) == n {
		// Only once the run's standing escalations are known (reraise).
		rr.reraise()
	}
	r.c.mu.Lock()
	if len(rr.errs) == 0 {
		r.c.adopted[run.RunID] = true
	}
	r.c.lastState[run.RunID] = rr.run.State
	r.c.mu.Unlock()
	return rr.run
}

// standBehind records the escalations the run still stands behind in its
// state after this pass (ReleaseController.TickReport).
func (r *rcRun) standBehind() {
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return
	}
	switch r.run.State {
	case hubstore.ReleaseRunNeedsHuman:
		// Every needs-human escalation of the run, whatever stopped it.
		r.stands(WakeReleaseNeedsHuman, r.run.RunID, "", true)
	case hubstore.ReleaseRunRetrying, hubstore.ReleaseRunRollingBack:
		r.stands(WakeReleaseStepFailed, r.run.RunID, fmt.Sprintf("freeze:%d", r.run.Attempt), false)
		if f := fixStep(steps); r.run.State == hubstore.ReleaseRunRetrying && f != nil && f.detail.EscalatedAt != nil && len(f.detail.FixPRs) == 0 {
			r.stands(WakeReleaseNeedsHuman, r.run.RunID, fmt.Sprintf("diagnosis:%d", r.run.Attempt), false)
		}
	}
	for _, s := range steps {
		switch {
		case s.kind() == releasecontrol.StepPrepare:
			for key, req := range s.detail.Requests {
				if !req.Required || !req.Escalated || slices.ContainsFunc(s.detail.Reviews, func(v rcReview) bool {
					return prKey(v.PR) == key && strings.EqualFold(v.HeadSHA, req.HeadSHA)
				}) {
					continue
				}
				r.stands(WakeReleaseNeedsHuman, "#"+key, "review:"+strings.ToLower(req.HeadSHA), false)
			}
		case s.kind() == releasecontrol.StepOperator && s.row.Status == hubstore.ReleaseStepWaiting:
			r.stands(WakeReleaseNeedsHuman, s.row.StepID, "confirm", false)
		}
	}
}

func (r *rcRun) step() {
	if strings.TrimSpace(r.run.ControlDigest) == "" {
		r.bindApproval()
		return
	}
	if !r.digestStands() {
		return
	}
	switch r.run.State {
	case hubstore.ReleaseRunRollingBack:
		r.rollingBack()
	case hubstore.ReleaseRunRetrying:
		r.retrying()
	case hubstore.ReleaseRunNeedsHuman:
		r.closeHeldFluxPRs()
		r.ensureNeedsHumanCard()
	default:
		r.walk()
	}
}

// ---- persistence ----

// saveRun stores next unless the stored run moved on since r.run was read
// (the hub's routes write runs too); it reports whether next is stored.
func (r *rcRun) saveRun(next hubstore.ReleaseRun, event releasecontrol.RunEvent, why string) bool {
	if next.State != r.run.State {
		if _, err := releasecontrol.CheckRun(releasecontrol.RunRequest{
			From: releasecontrol.RunState(r.run.State), To: releasecontrol.RunState(next.State), Event: event,
			Actor: releaseplan.ActorHub, Owned: r.owner != nil,
		}); err != nil {
			r.audit(AuditActionReleaseRunTransition, r.run.RunID, hubstore.AuditDenied, "skipped: "+err.Error(), nil)
			return false
		}
	}
	live, err := r.c.o.Store.GetReleaseRun(r.ctx, r.run.RunID)
	if err != nil {
		r.fail("run %s: re-reading: %w", r.run.RunID, err)
		return false
	}
	if live.State != r.run.State || !live.UpdatedAt.Equal(r.run.UpdatedAt) {
		return false // another writer moved it; the next tick sees the new state
	}
	next.UpdatedAt = laterThan(r.now, r.run.UpdatedAt)
	if err := r.c.o.Store.UpdateReleaseRunIfState(r.ctx, next, r.run.State, r.run.UpdatedAt); err != nil {
		if !errors.Is(err, hubstore.ErrReleaseRunConflict) {
			r.fail("run %s: recording %s: %w", r.run.RunID, next.State, err)
		}
		return false
	}
	prev := r.run.State
	if next.State != prev {
		r.audit(AuditActionReleaseRunTransition, r.run.RunID, hubstore.AuditOK, why,
			map[string]any{"from": prev, "to": next.State, "attempt": next.Attempt, "plan_id": r.run.PlanID})
	}
	stored, err := r.c.o.Store.GetReleaseRun(r.ctx, r.run.RunID)
	if err != nil {
		stored = next
	}
	r.run = stored
	r.changed = true
	if next.State != prev && shouldEmitStateWake(prev, next.State) {
		r.emitStateWake("", "", "", 0)
	}
	return true
}

func isRolloutWatchState(state string) bool {
	return state == hubstore.ReleaseRunRollingOut || state == hubstore.ReleaseRunSoaking
}

func isTerminalRunState(state string) bool {
	return state == hubstore.ReleaseRunReleased || state == hubstore.ReleaseRunCancelled
}

func shouldEmitStateWake(prev, next string) bool {
	return next == hubstore.ReleaseRunRollingOut ||
		isTerminalRunState(next) ||
		(isRolloutWatchState(prev) && !isRolloutWatchState(next))
}

func releaseStateWake(hubRepoID string, run hubstore.ReleaseRun, rolloutRepo, mergeSHA, mergeMethod string, rolloutPR int) supervisorflows.WakeException {
	if !hubcloseout.IsValidCommitSHA(mergeSHA) {
		mergeSHA = ""
	}
	facts := map[string]any{
		"run_id":  run.RunID,
		"state":   run.State,
		"attempt": run.Attempt,
	}
	if rolloutRepo != "" {
		facts["rollout_repo"] = rolloutRepo
	}
	if mergeSHA != "" {
		facts["rollout_merge_sha"] = mergeSHA
	}
	if mergeMethod != "" {
		facts["rollout_merge_method"] = mergeMethod
	}
	if rolloutPR > 0 {
		facts["rollout_pr"] = rolloutPR
	}
	dedupPart := fmt.Sprintf("%d:%s:%s", run.Attempt, run.State, mergeSHA)
	return supervisorflows.WakeException{
		Kind:     WakeReleaseState,
		Severity: supervisorflows.WakeActionable,
		Flow:     ReleaseRunFlowName,
		Repo:     hubRepoID,
		Target:   run.RunID,
		Summary:  supervisorflows.Scrub(fmt.Sprintf("Release run %s state: %s", run.RunID, run.State), 400),
		Facts:    facts,
		DedupKey: supervisorflows.Scrub(strings.Join([]string{ReleaseRunFlowName, WakeReleaseState, hubRepoID, run.RunID, dedupPart}, "|"), supervisorflows.MaxWakeDedupKeyBytes),
	}
}

func (r *rcRun) emitStateWake(rolloutRepo, mergeSHA, mergeMethod string, rolloutPR int) {
	if rolloutRepo == "" && r.run.State == hubstore.ReleaseRunRollingOut {
		rolloutRepo = cmp.Or(r.pol.RolloutRepo, r.repo.HubRepoID)
	}
	r.wakes = append(r.wakes, releaseStateWake(r.repo.HubRepoID, r.run, rolloutRepo, mergeSHA, mergeMethod, rolloutPR))
}

func (c *ReleaseController) enqueueStateWake(hubRepoID string, run hubstore.ReleaseRun, rolloutRepo string) {
	w := releaseStateWake(hubRepoID, run, rolloutRepo, "", "", 0)
	c.mu.Lock()
	c.pendingWakes = append(c.pendingWakes, w)
	c.mu.Unlock()
}

// rcStep is one stored step with its decoded detail. stored is the status
// the store held when the step was read or last written: every write is a
// compare-and-set on it, so a claim, result or confirmation another writer
// recorded meanwhile is never overwritten.
type rcStep struct {
	row    hubstore.ReleaseStep
	detail rcDetail
	stored string
}

func newRCStep(row hubstore.ReleaseStep) rcStep {
	var d rcDetail
	if strings.TrimSpace(row.DetailJSON) != "" {
		_ = json.Unmarshal([]byte(row.DetailJSON), &d)
	}
	return rcStep{row: row, detail: d, stored: row.Status}
}

func (s rcStep) kind() releasecontrol.StepKind { return releasecontrol.StepKind(s.row.Kind) }

// rcStatus maps a stored step status to the core's.
func rcStatus(status string) releasecontrol.StepStatus {
	switch status {
	case hubstore.ReleaseStepPending:
		return releasecontrol.StepPending
	case hubstore.ReleaseStepDispatched:
		return releasecontrol.StepDispatched
	case hubstore.ReleaseStepRunning:
		return releasecontrol.StepRunning
	case hubstore.ReleaseStepWaiting:
		return releasecontrol.StepAwaitingConfirmation
	case hubstore.ReleaseStepSucceeded:
		return releasecontrol.StepSucceeded
	case hubstore.ReleaseStepSkipped:
		return releasecontrol.StepSkipped
	case hubstore.ReleaseStepFailed, hubstore.ReleaseStepCancelled:
		return releasecontrol.StepFailed
	}
	return releasecontrol.StepStatus(status) // unknown: in flight
}

func (r *rcRun) steps(attempt int) ([]rcStep, error) {
	rows, err := r.c.o.Store.ListReleaseSteps(r.ctx, r.run.RunID, attempt)
	if err != nil {
		return nil, err
	}
	out := make([]rcStep, 0, len(rows))
	for _, row := range rows {
		out = append(out, newRCStep(row))
	}
	return out, nil
}

// putStep records s's status, external ref and detail, only while the
// stored status is still the one s was read with. When another writer (an
// operator job's claim or result, a person's confirmation) moved the step
// meanwhile, s takes the stored row instead and putStep reports false.
//
// The detail keys the hub's claim and result routes own
// (hubserver.ReleaseStepClaimKey, ReleaseStepPlanKey and
// ReleaseStepResultKey) are taken from the stored row, so a plan an
// operator job reported while the step stays running is not lost.
func (r *rcRun) putStep(s *rcStep) bool {
	expected := cmp.Or(s.stored, s.row.Status)
	live, err := r.c.o.Store.GetReleaseStep(r.ctx, s.row.StepID)
	if err != nil {
		r.fail("step %s: re-reading: %w", s.row.StepID, err)
		return false
	}
	if live.Status != expected {
		*s = newRCStep(live)
		r.changed = true
		return false
	}
	s.detail.keepRouteKeys(live.DetailJSON)
	raw, err := json.Marshal(s.detail)
	if err != nil {
		r.fail("step %s: encoding detail: %w", s.row.StepID, err)
		return false
	}
	err = r.c.o.Store.TransitionReleaseStepStatus(r.ctx, s.row.StepID, expected, s.row.Status, s.row.ExternalRef, string(raw), r.now)
	switch {
	case errors.Is(err, hubstore.ErrReleaseStepConflict):
		if row, gerr := r.c.o.Store.GetReleaseStep(r.ctx, s.row.StepID); gerr == nil {
			*s = newRCStep(row)
		} else {
			r.fail("step %s: re-reading: %w", s.row.StepID, gerr)
		}
		r.changed = true
		return false
	case err != nil:
		r.fail("step %s: recording %s: %w", s.row.StepID, s.row.Status, err)
		return false
	}
	s.row.DetailJSON, s.row.UpdatedAt, s.stored = string(raw), r.now, s.row.Status
	r.changed = true
	return true
}

// rcDetail is the detail_json of every step kind; each kind uses its fields.
type rcDetail struct {
	StartedAt *time.Time `json:"started_at,omitempty"`
	Waiting   string     `json:"waiting,omitempty"`
	// Failure, Stops and HandledAt record a failed step and when the run
	// handled it; NeedsHuman sends the failure straight to a person.
	Failure    string                `json:"failure,omitempty"`
	Stops      []releasecontrol.Stop `json:"stops,omitempty"`
	NeedsHuman bool                  `json:"needs_human,omitempty"`
	HandledAt  *time.Time            `json:"handled_at,omitempty"`
	ResumedAt  *time.Time            `json:"resumed_at,omitempty"`

	// prepare and merge
	ItemPRs     map[string]int         `json:"item_prs,omitempty"`
	Conflicts   map[string]int         `json:"conflicts,omitempty"`
	Reviews     []rcReview             `json:"reviews,omitempty"`
	Requests    map[string]rcReviewReq `json:"review_requests,omitempty"`
	Merged      map[string]string      `json:"merged,omitempty"`
	MergedHeads map[string]string      `json:"merged_heads,omitempty"`
	Merging     *rcMergeIntent         `json:"merging,omitempty"`
	LastMerge   string                 `json:"last_merge,omitempty"`

	// main CI
	HeadSHA    string `json:"head_sha,omitempty"`
	Reruns     int    `json:"reruns,omitempty"`
	RerunRunID int64  `json:"rerun_run_id,omitempty"`
	DiagWokeAt string `json:"diagnosis_woken_at,omitempty"`

	// qualification and promote
	QualID       string `json:"qual_id,omitempty"`
	ApprovedBy   string `json:"approved_by,omitempty"`
	AutoApproved bool   `json:"auto_approved,omitempty"`

	// approval_grant
	Grant *rcSingleGateGrant `json:"grant,omitempty"`

	// release
	Version   string `json:"version,omitempty"`
	Tag       string `json:"tag,omitempty"`
	ReleasePR int    `json:"release_pr,omitempty"`

	// rollout and rollback
	RolloutRepo            string     `json:"rollout_repo,omitempty"`
	RolloutPR              int        `json:"rollout_pr,omitempty"`
	RolloutHead            string     `json:"rollout_head,omitempty"`
	RolloutMergeSHA        string     `json:"rollout_merge_sha,omitempty"`
	SupersededMergeSHA     string     `json:"superseded_merge_sha,omitempty"`
	RolloutMergeMethod     string     `json:"rollout_merge_method,omitempty"`
	MergedAt               *time.Time `json:"merged_at,omitempty"`
	VerifySince            *time.Time `json:"verify_since,omitempty"`
	ProbeSince             *time.Time `json:"probe_since,omitempty"`
	PreviousVersion        string     `json:"previous_version,omitempty"`
	FluxClosed             []int      `json:"flux_closed,omitempty"`
	FluxChecksTriggeredPR  int        `json:"flux_checks_triggered_pr,omitempty"`
	FluxChecksTriggeredSHA string     `json:"flux_checks_triggered_sha,omitempty"`
	VerifiedBoot           string     `json:"verified_boot,omitempty"`
	VerifiedStart          *time.Time `json:"verified_started_at,omitempty"`
	RevertBranch           string     `json:"revert_branch,omitempty"`
	Note                   string     `json:"note,omitempty"`

	// operator
	Target       string     `json:"target,omitempty"`
	Workflow     string     `json:"workflow,omitempty"`
	WorkflowRepo string     `json:"workflow_repo,omitempty"`
	NonceHash    string     `json:"nonce_hash,omitempty"`
	DispatchedAt *time.Time `json:"dispatched_at,omitempty"`
	NonceVoided  bool       `json:"nonce_voided,omitempty"`
	JobDoneAt    *time.Time `json:"job_done_at,omitempty"`
	// Claim, ClaimHeld, Plan and Result are written by the hub's claim and
	// result routes (hubserver.ReleaseStepClaimKey, ReleaseStepClaimHeldKey,
	// ReleaseStepPlanKey and ReleaseStepResultKey); the controller only keeps them.
	Claim     json.RawMessage `json:"claim,omitempty"`
	ClaimHeld string          `json:"claim_held,omitempty"`
	Plan      json.RawMessage `json:"plan,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`

	// soak and fleet
	EarlyGeneration uint32     `json:"early_generation,omitempty"`
	Generation      uint32     `json:"generation,omitempty"`
	PublishedAt     *time.Time `json:"published_at,omitempty"`
	Offline         []string   `json:"offline,omitempty"`
	ReverifyRuntime bool       `json:"reverify_runtime,omitempty"`
	ReverifySince   *time.Time `json:"reverify_since,omitempty"`
	FrozenWaitSince *time.Time `json:"frozen_wait_since,omitempty"`

	// Raised are the escalations the step raised (raise), kept so the
	// first pass after a restart raises them again (reraise).
	Raised []json.RawMessage `json:"raised,omitempty"`
	// MergeHead and MergeSince are the head of the rollout or rollback pull
	// request the step waits to merge and when it first waited on it
	// (mergeStuck).
	MergeHead  string     `json:"merge_head,omitempty"`
	MergeSince *time.Time `json:"merge_since,omitempty"`
	// FluxWaitSince is when the rollout first waited for Flux's pull
	// request of its tag (rolloutPRNumber).
	FluxWaitSince *time.Time `json:"flux_wait_since,omitempty"`
	// PinWaitSince is when a staged-monorepo rollout first waited for its
	// instance pin pull request (rolloutInstancePin).
	PinWaitSince *time.Time `json:"pin_wait_since,omitempty"`

	// fix
	FailedStep  string            `json:"failed_step,omitempty"`
	FailedAt    *time.Time        `json:"failed_at,omitempty"`
	BaseSHA     string            `json:"base_sha,omitempty"`
	FixPRs      []int             `json:"fix_prs,omitempty"`
	FixPRHeads  map[string]string `json:"fix_pr_heads,omitempty"`
	RefusedPRs  []int             `json:"refused_fix_prs,omitempty"`
	FrozenPlans []rcFrozenPlan    `json:"frozen_plans,omitempty"`
	HeldVersion string            `json:"held_version,omitempty"`
	EscalatedAt *time.Time        `json:"escalated_at,omitempty"`
	// Rank numbers the run's failures across its attempts (failureRank).
	Rank    int             `json:"rank,omitempty"`
	Changes []rcFixChange   `json:"changes,omitempty"`
	Extra   json.RawMessage `json:"extra,omitempty"`
}

// keepRouteKeys takes the route-owned keys of the stored detail_json.
func (d *rcDetail) keepRouteKeys(stored string) {
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(stored), &obj) != nil {
		return
	}
	for key, dst := range map[string]*json.RawMessage{
		hubserver.ReleaseStepClaimKey: &d.Claim, hubserver.ReleaseStepPlanKey: &d.Plan, hubserver.ReleaseStepResultKey: &d.Result,
	} {
		if v, ok := obj[key]; ok {
			*dst = v
		}
	}
	if v, ok := obj[hubserver.ReleaseStepClaimHeldKey]; ok {
		var held string
		if json.Unmarshal(v, &held) == nil && held != "" {
			d.ClaimHeld = held
		}
	}
}

// rcReview is one combined-change review verdict, pinned to a head.
type rcReview struct {
	PR      int       `json:"pr"`
	HeadSHA string    `json:"head_sha"`
	Verdict string    `json:"verdict"`
	Finding string    `json:"finding,omitempty"`
	By      string    `json:"by,omitempty"`
	At      time.Time `json:"at"`
}

// rcReviewReq is whether a planned pull request needs a review at a head.
type rcReviewReq struct {
	HeadSHA     string    `json:"head_sha"`
	Required    bool      `json:"required"`
	Why         []string  `json:"why,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
	Escalated   bool      `json:"escalated,omitempty"`
}

type rcMergeIntent struct {
	PR      int    `json:"pr"`
	HeadSHA string `json:"head_sha"`
}

// rcFrozenPlan is a plan a run's failed soak froze and the state it had.
type rcFrozenPlan struct {
	PlanID string `json:"plan_id"`
	From   string `json:"from"`
}

type rcFixChange struct {
	PR   int    `json:"pr"`
	Kind string `json:"kind"`
}

// rcSingleGateGrant is the persisted single-gate plan-approval grant stored on
// hub_release_steps (attempt 1, seq -2, kind "approval_grant").
type rcSingleGateGrant struct {
	PlanApprovalID  string            `json:"plan_approval_id"`
	ApprovedBy      string            `json:"approved_by"`
	ApprovedAt      time.Time         `json:"approved_at"`
	ControlDigest   string            `json:"control_digest"`
	ApprovedHeadSHA string            `json:"approved_head_sha,omitempty"`
	ApprovedMainSHA string            `json:"approved_main_sha,omitempty"`
	ItemHeads       map[string]string `json:"item_heads,omitempty"`
	RevokedReason   string            `json:"revoked_reason,omitempty"`
	RevokedAt       *time.Time        `json:"revoked_at,omitempty"`
}

// SingleGateDecision is the live evaluation outcome of a run's single-gate grant.
type SingleGateDecision struct {
	Authorized      bool
	PlanApprovalID  string
	ApprovedBy      string
	ApprovedHeadSHA string
	ApprovedMainSHA string
	RevokedReason   string
}

// PromoteAuthority is the result of ReleaseControlHooks.PromoteCarried: either
// an attempt-1 single-gate grant or a retry-attempt carried human promote approval.
type PromoteAuthority struct {
	Authorized      bool
	SingleGate      bool
	PlanApprovalID  string
	ApprovedBy      string
	ApprovedHeadSHA string
	RevokedReason   string
}

func approvalGrantStepID(runID string) string { return runID + ":grant" }

func prKey(pr int) string { return fmt.Sprint(pr) }

// lockStep takes s's row lock for this server; false when another server
// holds it (two servers during a rolling update, design §12).
func (r *rcRun) lockStep(s rcStep) bool {
	_, err := r.c.o.Store.AcquireReleaseStepLock(r.ctx, s.row.StepID, r.c.o.InstanceID, r.now, hubstore.DefaultReleaseStepLockTTL)
	switch {
	case err == nil:
		return true
	case errors.Is(err, hubstore.ErrReleaseStepLocked):
		return false
	}
	r.fail("step %s: locking: %w", s.row.StepID, err)
	return false
}

func (r *rcRun) unlockStep(s rcStep) {
	if err := r.c.o.Store.ReleaseReleaseStepLock(r.ctx, s.row.StepID, r.c.o.InstanceID, r.c.o.Now()); err != nil &&
		!errors.Is(err, hubstore.ErrReleaseStepLocked) {
		r.fail("step %s: unlocking: %w", s.row.StepID, err)
	}
}

// ---- approval binding (design §2) ----

// digestInput is what the approval of r's plan contents covers now.
func (r *rcRun) digestInput() (releasecontrol.DigestInput, error) {
	var migrations []int
	_ = json.Unmarshal([]byte(r.plan.MigrationVersionsJSON), &migrations)
	in := releasecontrol.DigestInput{Control: r.control, RiskClass: r.plan.TrainKind, MigrationVersions: migrations}
	if r.c.o.ItemRisk != nil {
		items, err := r.c.o.ItemRisk.ItemRisks(r.ctx, r.repo, r.plan, r.control)
		if err != nil {
			return in, fmt.Errorf("scoring planned pull requests: %w", err)
		}
		in.Items = items
	}
	return in, nil
}

func (r *rcRun) controlOptions() releasecontrol.Options {
	return releasecontrol.Options{
		Archetype:       r.archetype(),
		Fleet:           r.pol.Fleet,
		OperatorTargets: r.pol.operatorTargetNames(),
		PlanVersion:     strings.TrimSpace(r.plan.TargetVersion),
	}
}

// controlCardID is the release-control-approve card of run at digest.
func controlCardID(hubRepoID, runID, digest string) string {
	return "relctl-" + releaseFingerprint(hubRepoID, runID, digest)
}

// releaseControlCard is the payload of a plan or control approval card that
// binds the contents digest.
type releaseControlCard struct {
	RunID         string                      `json:"run_id,omitempty"`
	PlanID        string                      `json:"plan_id,omitempty"`
	Repo          string                      `json:"repo,omitempty"`
	Control       json.RawMessage             `json:"control,omitempty"`
	ControlDigest string                      `json:"control_digest,omitempty"`
	DigestInput   *releasecontrol.DigestInput `json:"digest_input,omitempty"`
	Changes       []string                    `json:"changes,omitempty"`
}

func parseControlCard(raw string) releaseControlCard {
	var c releaseControlCard
	_ = json.Unmarshal([]byte(raw), &c)
	return c
}

// personDecided reports a card a person approved.
func (c *ReleaseController) personDecided(a hubstore.Approval) bool {
	by := strings.TrimSpace(a.DecidedBy)
	return a.Status == hubstore.ApprovalApproved && by != "" && !slices.Contains(ReleaseHoldActors(c.o.Actor), by)
}

// bindApproval records the digest an approval covers on a run whose plan
// was approved: the plan's own card when it pinned the current digest, an
// auto-admitted patch plan of planned, unguarded patch items that names
// nothing outside its repository (patchBindable), or a
// release-control-approve card a person approved for the current digest.
func (r *rcRun) bindApproval() {
	if !slices.Contains(approvedPlanStates, r.plan.State) && r.plan.State != hubstore.ReleasePlanReleased {
		return // the plan itself is not approved yet
	}
	in, err := r.digestInput()
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return
	}
	digest := releasecontrol.Digest(in)
	if err := releasecontrol.CheckApprovable(r.control, r.controlOptions()); err != nil {
		r.wake(WakeReleaseNeedsHuman, supervisorflows.WakeEscalate, r.run.RunID,
			fmt.Sprintf("Release run %s of plan %s cannot be approved: %v", r.run.RunID, r.plan.PlanID, err), digest,
			releaseBlocked(map[string]any{
				"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "stop": stopNotApprovable, "reason": err.Error(),
				supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
				supervisorflows.FactRecommendation:  fmt.Sprintf("Update the release control document or cancel release run %s.", r.run.RunID),
			},
				"release run "+r.run.RunID+" cannot start until a person changes its release contents", 0))
		return
	}
	by := ""
	singleGateAuto := false
	var grantInfo *rcSingleGateGrant
	card, err := r.c.o.Store.GetApproval(r.ctx, planApprovalID(r.plan))
	pinned := ""
	if err == nil {
		pinned = parseControlCard(card.DetailsJSON).ControlDigest
	}
	switch {
	case err == nil && r.c.personDecided(card) && pinned == digest:
		by = card.DecidedBy
		if r.pol.SingleGate() {
			ok, err := r.singleGateBindablePreconditions(digest)
			if err != nil {
				r.c.o.Log.Warn("single-gate grant creation failed; falling back to per_step",
					"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
			} else if ok {
				grant, err := r.createSingleGateGrant(card, digest)
				if err != nil {
					r.c.o.Log.Warn("single-gate grant creation failed; falling back to per_step",
						"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
				} else {
					grantInfo = grant
				}
			}
		}
	case errors.Is(err, hubstore.ErrApprovalNotFound) || err == nil:
		if err == nil && r.c.personDecided(card) && pinned == "" && r.pol.SingleGate() {
			ok, err := r.singleGateBindablePreconditions(digest)
			if err != nil {
				r.c.o.Log.Warn("single-gate grant creation failed; falling back to per_step",
					"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
			} else if ok && r.planCoversControlItems() {
				grant, err := r.createSingleGateGrant(card, digest)
				if err != nil {
					r.c.o.Log.Warn("single-gate grant creation failed; falling back to per_step",
						"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
				} else if grant != nil {
					by = card.DecidedBy
					singleGateAuto = true
					grantInfo = grant
				}
			}
		}
		if by == "" {
			ok, err := r.patchBindable(in)
			if err != nil {
				r.fail("run %s: %w", r.run.RunID, err)
				return
			}
			if ok {
				by = r.c.actor() + " (patch plan)"
			}
		}
	default:
		r.fail("run %s: reading the plan card: %w", r.run.RunID, err)
		return
	}
	if by == "" {
		card, ok := r.controlCard(in, digest, releasecontrol.DigestInput{}, false)
		if !ok || !r.c.personDecided(card) {
			return
		}
		by = card.DecidedBy
	}
	next := r.run
	next.ControlDigest = digest
	if r.saveRun(next, "", "") {
		detail := map[string]any{"plan_id": r.plan.PlanID, "control_digest": digest, "approved_by": by}
		if grantInfo != nil {
			detail["approval_mode"] = ReleaseApprovalModeSingleGate
			detail["grant_approval_id"] = grantInfo.PlanApprovalID
			detail["approved_head_sha"] = grantInfo.ApprovedHeadSHA
			if singleGateAuto {
				detail["auto_approved"] = true
				detail["gate"] = ReleaseControlApproveKind
				r.c.o.Log.Info("single-gate release control auto-approved",
					"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID,
					"grant_approval_id", grantInfo.PlanApprovalID, "approved_by", by)
			}
		}
		r.audit(AuditActionReleaseRunApproved, r.run.RunID, hubstore.AuditOK, "release contents approved by "+by, detail)
	}
}

// releaseGuardedLabels hold a pull request for a person: an unpinned plan or
// patch plan whose item carries one is never bound without a card.
var releaseGuardedLabels = []string{"needs-human", "claim-replication-halted"}

func controlHasExtraContents(c releasecontrol.Control) bool {
	return len(c.Companions) > 0 || len(c.OperatorSteps) > 0 || len(c.HostSettings) > 0
}

func hasGuardedLabel(labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool {
		return slices.ContainsFunc(releaseGuardedLabels, func(g string) bool {
			return strings.EqualFold(strings.TrimSpace(l), g)
		})
	})
}

// patchBindable reports whether the run's contents may be bound without a
// person: an auto-admitted patch plan that names nothing outside its
// repository, whose every item is a pull request the plan itself lists (by
// number, or by its epic for the epic's own branch), scores patch with no
// migration and carries no guarded label, and whose contents no person
// rejected. Anything else opens the contents card.
func (r *rcRun) patchBindable(in releasecontrol.DigestInput) (bool, error) {
	if r.plan.RequiresPlanApproval || r.plan.TrainKind != hubstore.ReleaseTrainKindPatch || len(r.control.Items) == 0 ||
		controlHasExtraContents(r.control) {
		return false, nil
	}
	rejected, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{HubRepoID: r.repo.HubRepoID, Kind: ReleaseControlApproveKind, Status: hubstore.ApprovalRejected})
	if err != nil {
		return false, fmt.Errorf("listing rejected control cards: %w", err)
	}
	if slices.ContainsFunc(rejected, func(a hubstore.Approval) bool { return a.TargetRef == r.run.RunID }) {
		return false, nil // a person said no to this run's contents: only a person binds them now
	}
	var planned []string
	_ = json.Unmarshal([]byte(r.plan.ItemsJSON), &planned)
	for _, it := range r.control.Items {
		i := slices.IndexFunc(in.Items, func(x releasecontrol.ItemRisk) bool { return it.PR > 0 && x.PR == it.PR })
		if i < 0 || in.Items[i].RiskClass != hubstore.ReleaseTrainKindPatch || len(in.Items[i].MigrationVersions) > 0 {
			return false, nil
		}
		pr, _, _, err := r.c.o.Forge.GetPR(r.ctx, r.repo, it.PR)
		if err != nil {
			return false, fmt.Errorf("reading planned #%d: %w", it.PR, err)
		}
		if hasGuardedLabel(pr.Labels) {
			return false, nil
		}
		if !slices.ContainsFunc(planned, func(p string) bool { return planListsItem(p, it, pr.HeadRef) }) {
			return false, nil
		}
	}
	return true, nil
}

// planListsItem reports whether the plan item entry (as hub_release_plans
// items_json stores it: "#12", "pr#12", "pr:12", "12" or an epic id) names
// it: its pull request number, or its epic when the pull request is the
// epic's own branch.
func planListsItem(entry string, it releasecontrol.Item, headRef string) bool {
	entry = strings.TrimSpace(entry)
	n := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(entry), "pr#"), "pr:"), "#")
	if v, err := strconv.Atoi(n); err == nil {
		return v > 0 && v == it.PR
	}
	return entry != "" && strings.EqualFold(entry, strings.TrimSpace(it.Epic)) && strings.EqualFold(headRef, "epic/"+entry)
}

// controlCard opens (or reads) the release-control-approve card of digest,
// withdrawing the run's pending cards for other digests. withDiff shows
// what changed since the approved input.
func (r *rcRun) controlCard(in releasecontrol.DigestInput, digest string, approved releasecontrol.DigestInput, withDiff bool) (hubstore.Approval, bool) {
	id := controlCardID(r.repo.HubRepoID, r.run.RunID, digest)
	pending, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{HubRepoID: r.repo.HubRepoID, Kind: ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil {
		r.fail("run %s: listing control cards: %w", r.run.RunID, err)
		return hubstore.Approval{}, false
	}
	for _, a := range pending {
		if a.TargetRef == r.run.RunID && a.ApprovalID != id {
			if err := r.c.o.Store.WithdrawApproval(r.ctx, a.ApprovalID, r.c.actor(), "the release contents changed again", r.now); err != nil &&
				!errors.Is(err, hubstore.ErrApprovalNotPending) {
				r.fail("run %s: withdrawing %s: %w", r.run.RunID, a.ApprovalID, err)
			}
		}
	}
	card, err := r.c.o.Store.GetApproval(r.ctx, id)
	if err == nil {
		return card, true
	}
	if !errors.Is(err, hubstore.ErrApprovalNotFound) {
		r.fail("run %s: reading control card: %w", r.run.RunID, err)
		return hubstore.Approval{}, false
	}
	raw, _ := releasecontrol.Marshal(r.control)
	details := releaseControlCard{RunID: r.run.RunID, PlanID: r.plan.PlanID, Repo: r.repo.HubRepoID, Control: raw, ControlDigest: digest, DigestInput: &in}
	summary := fmt.Sprintf("Approve the release contents of plan %s (run %s)", r.plan.PlanID, r.run.RunID)
	if withDiff {
		details.Changes = releasecontrol.Diff(approved, in)
		summary = fmt.Sprintf("Re-approve plan %s (run %s): %s", r.plan.PlanID, r.run.RunID, strings.Join(details.Changes, "; "))
	}
	body, _ := json.Marshal(details)
	card, err = r.c.o.Store.PutApproval(r.ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: r.repo.HubRepoID, Kind: ReleaseControlApproveKind, TargetRef: r.run.RunID,
		Summary: supervisorflows.Scrub(summary, 400), DetailsJSON: string(body), CreatedAt: r.now,
	})
	switch {
	case err == nil:
		r.changed = true
		return card, true
	case errors.Is(err, hubstore.ErrApprovalExists):
		card, err = r.c.o.Store.GetApproval(r.ctx, id)
		return card, err == nil
	}
	r.fail("run %s: opening control card: %w", r.run.RunID, err)
	return hubstore.Approval{}, false
}

// approvedInput is the digest input the run's approval covered, read from
// the card that approved it.
func (r *rcRun) approvedInput() releasecontrol.DigestInput {
	for _, id := range []string{controlCardID(r.repo.HubRepoID, r.run.RunID, r.run.ControlDigest), planApprovalID(r.plan)} {
		card, err := r.c.o.Store.GetApproval(r.ctx, id)
		if err != nil {
			continue
		}
		if d := parseControlCard(card.DetailsJSON); d.ControlDigest == r.run.ControlDigest && d.DigestInput != nil {
			return *d.DigestInput
		}
	}
	return releasecontrol.DigestInput{}
}

// digestStands reports whether the run's approval still covers its plan
// contents. When it does not, the run starts no step, the merge gate refuses
// its pull requests, and a new card shows the change; once a person approves
// that card, it binds the new digest.
func (r *rcRun) digestStands() bool {
	in, err := r.digestInput()
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	digest := releasecontrol.Digest(in)
	if digest == r.run.ControlDigest {
		return true
	}
	r.revokeSingleGate("release control digest changed after approval")
	if err := releasecontrol.CheckApprovable(r.control, r.controlOptions()); err != nil {
		r.wake(WakeReleaseNeedsHuman, supervisorflows.WakeEscalate, r.run.RunID,
			fmt.Sprintf("Release run %s: the changed release contents cannot be approved: %v", r.run.RunID, err), digest,
			releaseBlocked(map[string]any{
				"run_id": r.run.RunID, "stop": stopNotApprovable, "reason": err.Error(),
				supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
				supervisorflows.FactRecommendation:  fmt.Sprintf("Update the changed release control document or cancel release run %s.", r.run.RunID),
			},
				"release run "+r.run.RunID+" cannot go on until a person changes its release contents", 0))
		return false
	}
	card, ok := r.controlCard(in, digest, r.approvedInput(), true)
	if !ok || !r.c.personDecided(card) {
		return false
	}
	next := r.run
	next.ControlDigest = digest
	if r.saveRun(next, "", "") {
		r.audit(AuditActionReleaseRunApproved, r.run.RunID, hubstore.AuditOK, "changed release contents approved by "+card.DecidedBy,
			map[string]any{"plan_id": r.plan.PlanID, "control_digest": digest, "approved_by": card.DecidedBy})
	}
	return false // the next tick continues under the new approval
}

// ---- the plan authorization other managers use ----

// activeRun is repo's live run that other managers follow: the oldest
// approved one (the run the controller drives first), else the oldest
// draft. A draft attached later never displaces an approved run.
func (c *ReleaseController) activeRun(ctx context.Context, hubRepoID string) (hubstore.ReleaseRun, bool, error) {
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: hubRepoID, States: liveRunStates})
	if err != nil {
		return hubstore.ReleaseRun{}, false, err
	}
	if len(runs) == 0 {
		return hubstore.ReleaseRun{}, false, nil
	}
	approved := func(r hubstore.ReleaseRun) bool { return strings.TrimSpace(r.ControlDigest) != "" }
	slices.SortStableFunc(runs, func(a, b hubstore.ReleaseRun) int {
		if aa, ba := approved(a), approved(b); aa != ba {
			if aa {
				return -1
			}
			return 1
		}
		return a.CreatedAt.Compare(b.CreatedAt)
	})
	return runs[0], true, nil
}

// PlanAuthorization implements ReleasePlanSource: what the approved plan of
// repo's live release run authorizes, nil when release control is off or no
// run is live. The approval stands only while the run's approved digest
// matches its contents now.
func (c *ReleaseController) PlanAuthorization(ctx context.Context, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	if c == nil || !c.Controls(repo) {
		return nil, nil
	}
	run, ok, err := c.activeRun(ctx, repo.HubRepoID)
	if err != nil || !ok {
		return nil, err
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, run.PlanID)
	if err != nil {
		return nil, fmt.Errorf("plan %s: %w", run.PlanID, err)
	}
	control, err := releasecontrol.Parse([]byte(run.ControlJSON))
	if err != nil {
		return nil, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run, plan: plan, control: control}
	return r.planAuthorization()
}

// planAuthorization is what r's run authorizes now.
func (r *rcRun) planAuthorization() (*releasetrain.PlanAuthorization, error) {
	return r.planAuthorizationOf(false)
}

// planAuthorizationOf is what r's run authorizes now; rollback is set for
// the run's own revert, which no migration collision stops (planHeld).
func (r *rcRun) planAuthorizationOf(rollback bool) (*releasetrain.PlanAuthorization, error) {
	run, plan, control := r.run, r.plan, r.control
	in, err := r.digestInput()
	if err != nil {
		return nil, err
	}
	// A plan a person froze or cancelled, or a migration collision, takes
	// the approval away from every merge the plan covers.
	held, err := r.planHeld(rollback)
	if err != nil {
		return nil, err
	}
	a := &releasetrain.PlanAuthorization{
		PlanID: plan.PlanID, RunID: run.RunID, Component: plan.Component,
		Approved:       strings.TrimSpace(run.ControlDigest) != "" && held == "",
		ApprovedDigest: run.ControlDigest, CurrentDigest: releasecontrol.Digest(in),
	}
	for _, it := range control.Items {
		if it.PR > 0 {
			a.PRs = append(a.PRs, it.PR)
		}
		if it.Epic != "" {
			a.Epics = append(a.Epics, it.Epic)
		}
	}
	var grantStep *rcStep
	qualFailed, soakFailed, hasRollback := false, false, false
	for attempt := 1; attempt <= run.Attempt; attempt++ {
		steps, err := r.steps(attempt)
		if err != nil {
			return nil, err
		}
		for _, s := range steps {
			switch {
			case attempt == 1 && s.row.Kind == string(releasecontrol.StepApprovalGrant):
				cp := s
				grantStep = &cp
			case s.row.Kind == string(releasecontrol.StepQualification) && s.row.Status == hubstore.ReleaseStepFailed:
				qualFailed = true
			case s.row.Kind == string(releasecontrol.StepSoak) && s.row.Status == hubstore.ReleaseStepFailed:
				soakFailed = true
			case s.row.Kind == string(releasecontrol.StepRollback):
				hasRollback = true
			case s.row.Kind == string(releasecontrol.StepPrepare):
				a.Reviews = append(a.Reviews, s.detail.combinedReviews()...)
			case s.row.Kind == stepKindFix:
				for _, pr := range s.detail.FixPRs {
					if slices.Contains(s.detail.RefusedPRs, pr) {
						continue
					}
					if !slices.Contains(a.FixPRs, pr) {
						a.FixPRs = append(a.FixPRs, pr)
					}
					if sha := strings.TrimSpace(s.detail.FixPRHeads[prKey(pr)]); sha != "" {
						if a.FixPRHeads == nil {
							a.FixPRHeads = map[int]string{}
						}
						a.FixPRHeads[pr] = sha
					}
				}
			case attempt == run.Attempt && s.row.Kind == string(releasecontrol.StepRelease):
				a.ReleaseStep = rcStatus(s.row.Status).InFlight()
			}
		}
	}
	// Strictly read-only single-gate grant inspection: zero forge calls, zero
	// store writes, and never returns an error for grant/soak parsing.
	if r.pol.SingleGate() {
		if grantStep != nil && grantStep.detail.Grant != nil {
			g := grantStep.detail.Grant
			soakBreached := false
			if strings.TrimSpace(run.SoakJSON) != "" {
				if st, err := releasesoak.UnmarshalState(run.SoakJSON); err == nil &&
					(st.Outcome == releasesoak.OutcomeFailed || st.Outcome == releasesoak.OutcomeEscalate) {
					soakBreached = true
				}
			}
			switch {
			case grantStep.row.Status != hubstore.ReleaseStepSucceeded || strings.TrimSpace(g.RevokedReason) != "":
				a.SingleGateRevokedReason = cmp.Or(strings.TrimSpace(g.RevokedReason), "single-gate grant revoked")
			case run.Attempt > 1:
				a.SingleGateRevokedReason = fmt.Sprintf("release run is on attempt %d", run.Attempt)
			case run.ControlDigest != g.ControlDigest || a.ApprovedDigest != a.CurrentDigest:
				a.SingleGateRevokedReason = "release control digest changed after approval"
			case plan.RCCyclesUsed > 0 || qualFailed:
				a.SingleGateRevokedReason = "RC qualification failed"
			case soakFailed || hasRollback || soakBreached:
				a.SingleGateRevokedReason = "soak failure or rollback occurred"
			default:
				rejectedPR, err := r.hasRejectedReleasePRMergeCard(g.ApprovedAt)
				if err != nil {
					r.c.o.Log.Warn("single-gate rejected release-pr-merge card check unavailable; failing closed without revoking",
						"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
					a.SingleGate = true
					break
				}
				if rejectedPR {
					a.SingleGateRevokedReason = "release-pr-merge card was rejected"
					break
				}
				a.SingleGate = true
				a.SingleGateMainSHA = strings.ToLower(strings.TrimSpace(g.ApprovedMainSHA))
				a.SingleGatePlanApprovalID = g.PlanApprovalID
				a.SingleGateApprovedBy = g.ApprovedBy
			}
		} else if reason, err := r.planSingleGateRevokedReason(); err != nil {
			r.c.o.Log.Warn("single-gate plan revocation check unavailable; failing closed without revoking",
				"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
			a.SingleGate = true
		} else if reason != "" {
			a.SingleGateRevokedReason = reason
		}
	}
	return a, nil
}

// planSingleGateRevokedReason inspects every release run of r.plan for a
// cancelled or revoked approval_grant step. Read-only: store reads only, no
// forge calls and no writes.
func (r *rcRun) planSingleGateRevokedReason() (string, error) {
	planRuns, err := r.c.o.Store.ListReleaseRuns(r.ctx, hubstore.ReleaseRunFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID,
	})
	if err != nil {
		return "", fmt.Errorf("listing release runs for plan %s: %w", r.plan.PlanID, err)
	}
	for _, pr := range planRuns {
		step, err := r.c.o.Store.GetReleaseStep(r.ctx, approvalGrantStepID(pr.RunID))
		if errors.Is(err, hubstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading single-gate grant for run %s: %w", pr.RunID, err)
		}
		var reason string
		if g := newRCStep(step).detail.Grant; g != nil {
			reason = strings.TrimSpace(g.RevokedReason)
		}
		if step.Status == hubstore.ReleaseStepCancelled || reason != "" {
			return cmp.Or(reason, "single-gate grant revoked"), nil
		}
	}
	return "", nil
}

// combinedReviews are the review states a prepare step recorded.
func (d rcDetail) combinedReviews() []releasetrain.CombinedReview {
	var out []releasetrain.CombinedReview
	for key, req := range d.Requests {
		var pr int
		if _, err := fmt.Sscan(key, &pr); err != nil || !req.Required {
			continue
		}
		out = append(out, releasetrain.CombinedReview{PR: pr, Required: true})
	}
	for _, v := range d.Reviews {
		out = append(out, releasetrain.CombinedReview{PR: v.PR, HeadSHA: v.HeadSHA, Verdict: v.Verdict})
	}
	return out
}

// PromoteCarried implements ReleaseControlHooks: whether the release run of
// plan planID authorizes promotion to headSHA without a new human card — either
// on attempt 1 via an intact single_gate plan-approval grant, or on a retry
// attempt whose earlier attempt had its promotion approved by a person (never
// carrying an attempt-1 single-gate auto-promote onto attempt 2+). On attempt 1
// under single_gate, it may persist a grant revocation via evaluateSingleGate
// if live drift or an invalidating condition is observed.
func (c *ReleaseController) PromoteCarried(ctx context.Context, repo hubstore.Repo, planID, headSHA string) (PromoteAuthority, error) {
	if c == nil || !c.Controls(repo) || strings.TrimSpace(headSHA) == "" {
		return PromoteAuthority{}, nil
	}
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, PlanID: planID, States: liveRunStates})
	if err != nil || len(runs) == 0 {
		return PromoteAuthority{}, err
	}
	run := runs[0]
	if strings.TrimSpace(run.ControlDigest) == "" {
		return PromoteAuthority{}, nil
	}
	pol := c.policy(repo)
	if run.Attempt <= 1 && !pol.SingleGate() {
		return PromoteAuthority{}, nil
	}
	switch run.State {
	case hubstore.ReleaseRunNeedsHuman, hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunRetrying:
		return PromoteAuthority{}, nil // the run is not going ahead: nothing carries over
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, run.PlanID)
	if err != nil {
		if run.Attempt <= 1 && pol.SingleGate() {
			c.o.Log.Warn("single-gate promote evaluation unavailable; falling back to per_step card",
				"repo", repo.HubRepoID, "run_id", run.RunID, "plan_id", planID, "err", err)
			return PromoteAuthority{}, nil
		}
		return PromoteAuthority{}, err
	}
	control, err := releasecontrol.Parse([]byte(run.ControlJSON))
	if err != nil {
		if run.Attempt <= 1 && pol.SingleGate() {
			c.o.Log.Warn("single-gate promote evaluation unavailable; falling back to per_step card",
				"repo", repo.HubRepoID, "run_id", run.RunID, "plan_id", planID, "err", err)
			return PromoteAuthority{}, nil
		}
		return PromoteAuthority{}, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, pol), run: run, plan: plan, control: control}
	if run.Attempt <= 1 {
		rejected, err := c.o.Store.ListApprovals(ctx, hubstore.ApprovalFilter{
			HubRepoID: repo.HubRepoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalRejected,
		})
		if err != nil {
			c.o.Log.Warn("single-gate promote evaluation unavailable; falling back to per_step card",
				"repo", repo.HubRepoID, "run_id", run.RunID, "plan_id", planID, "err", err)
			return PromoteAuthority{}, nil
		}
		if slices.ContainsFunc(rejected, func(a hubstore.Approval) bool { return a.TargetRef == planID }) {
			const why = "release-promote card was rejected"
			r.revokeSingleGate(why)
			return PromoteAuthority{RevokedReason: why}, nil
		}
		dec := r.evaluateSingleGate(headSHA, true)
		if !dec.Authorized {
			return PromoteAuthority{RevokedReason: dec.RevokedReason}, nil
		}
		return PromoteAuthority{
			Authorized: true, SingleGate: true,
			PlanApprovalID: dec.PlanApprovalID, ApprovedBy: dec.ApprovedBy, ApprovedHeadSHA: dec.ApprovedHeadSHA,
		}, nil
	}
	in, err := r.digestInput()
	if err != nil {
		return PromoteAuthority{}, err
	}
	if releasecontrol.Digest(in) != run.ControlDigest {
		return PromoteAuthority{}, nil // the approval no longer covers the plan's contents
	}
	for attempt := 1; attempt < run.Attempt; attempt++ {
		steps, err := r.steps(attempt)
		if err != nil {
			return PromoteAuthority{}, err
		}
		for _, s := range steps {
			if s.kind() == releasecontrol.StepPromote && s.row.Status == hubstore.ReleaseStepSucceeded && s.detail.ApprovedBy != "" && !s.detail.AutoApproved {
				return PromoteAuthority{Authorized: true, ApprovedBy: s.detail.ApprovedBy}, nil
			}
		}
	}
	return PromoteAuthority{}, nil
}

// PlanCardExtras implements ReleaseControlHooks: the release contents and
// their digest the plan approval card of p shows and binds, when p's run
// already carries them, plus approval_mode when single_gate is configured.
func (c *ReleaseController) PlanCardExtras(ctx context.Context, repo hubstore.Repo, p hubstore.ReleasePlan) (map[string]any, error) {
	if c == nil || !c.Controls(repo) {
		return nil, nil
	}
	pol := c.policy(repo)
	var out map[string]any
	if pol.SingleGate() {
		out = map[string]any{"approval_mode": ReleaseApprovalModeSingleGate}
	}
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, PlanID: p.PlanID, States: liveRunStates})
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return out, nil
	}
	control, err := releasecontrol.Parse([]byte(runs[0].ControlJSON))
	if err != nil {
		return nil, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, pol), run: runs[0], plan: p, control: control}
	in, err := r.digestInput()
	if err != nil {
		return nil, err
	}
	raw, _ := releasecontrol.Marshal(control)
	if out == nil {
		out = map[string]any{}
	}
	out["run_id"] = runs[0].RunID
	out["control"] = json.RawMessage(raw)
	out["control_digest"] = releasecontrol.Digest(in)
	out["digest_input"] = in
	return out, nil
}

// ReleaseControlHooks are the release pipeline rules release control
// changes (design §9, proposal "Changes to lotan-xc5p6"); *ReleaseController
// implements them.
type ReleaseControlHooks interface {
	// Controls reports whether release control is enabled for repo: the
	// run's attempts replace the RC cycle cap, and only the controller's
	// soak measurement passes a soak.
	Controls(repo hubstore.Repo) bool
	// PromoteCarried reports whether the release run authorizes promotion to
	// headSHA without a new human card (attempt-1 single_gate grant or a
	// retried run carrying an earlier human promote approval).
	PromoteCarried(ctx context.Context, repo hubstore.Repo, planID, headSHA string) (PromoteAuthority, error)
	// PlanCardExtras are the release contents a plan approval card shows
	// and binds.
	PlanCardExtras(ctx context.Context, repo hubstore.Repo, p hubstore.ReleasePlan) (map[string]any, error)
}

// ---- single-gate plan-approval grant lifecycle ----

func (r *rcRun) getSingleGateGrant() (rcStep, bool, error) {
	row, err := r.c.o.Store.GetReleaseStep(r.ctx, approvalGrantStepID(r.run.RunID))
	if errors.Is(err, hubstore.ErrNotFound) {
		return rcStep{}, false, nil
	}
	if err != nil {
		return rcStep{}, false, err
	}
	return newRCStep(row), true, nil
}

func (r *rcRun) hasRejectedReleasePRMergeCard(since time.Time) (bool, error) {
	rejected, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID,
		Kind:      supervisorflows.ReleasePRMergeApprovalKind,
		Status:    hubstore.ApprovalRejected,
	})
	if err != nil {
		return false, fmt.Errorf("listing rejected release-pr-merge cards: %w", err)
	}
	wantComp := strings.TrimSpace(r.plan.Component)
	for _, a := range rejected {
		at := a.CreatedAt
		if a.ResolvedAt != nil && !a.ResolvedAt.IsZero() {
			at = *a.ResolvedAt
		}
		if !since.IsZero() && at.Before(since) {
			continue
		}
		var d supervisorflows.ReleasePRApprovalDetails
		if err := json.Unmarshal([]byte(a.DetailsJSON), &d); err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(d.Component), wantComp) {
			return true, nil
		}
	}
	return false, nil
}

func (r *rcRun) singleGateBindablePreconditions(digest string) (bool, error) {
	if r.run.Attempt != 1 {
		return false, nil
	}
	planRuns, err := r.c.o.Store.ListReleaseRuns(r.ctx, hubstore.ReleaseRunFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID,
	})
	if err != nil {
		return false, fmt.Errorf("listing release runs for plan %s: %w", r.plan.PlanID, err)
	}
	for _, pr := range planRuns {
		if pr.RunID != r.run.RunID {
			return false, nil
		}
		step, err := r.c.o.Store.GetReleaseStep(r.ctx, approvalGrantStepID(pr.RunID))
		if errors.Is(err, hubstore.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("reading single-gate grant for run %s: %w", pr.RunID, err)
		}
		if step.Status == hubstore.ReleaseStepCancelled {
			return false, nil
		}
		if g := newRCStep(step).detail.Grant; g != nil && strings.TrimSpace(g.RevokedReason) != "" {
			return false, nil
		}
	}
	pendingCtl, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID, Kind: ReleaseControlApproveKind, Status: hubstore.ApprovalPending,
	})
	if err != nil {
		return false, fmt.Errorf("listing pending control cards: %w", err)
	}
	if slices.ContainsFunc(pendingCtl, func(a hubstore.Approval) bool {
		d := parseControlCard(a.DetailsJSON)
		return d.PlanID != "" && d.PlanID == r.plan.PlanID && len(d.Changes) > 0
	}) {
		return false, nil
	}
	rejected, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID, Kind: ReleaseControlApproveKind, Status: hubstore.ApprovalRejected,
	})
	if err != nil {
		return false, fmt.Errorf("listing rejected control cards: %w", err)
	}
	if slices.ContainsFunc(rejected, func(a hubstore.Approval) bool {
		if a.TargetRef == r.run.RunID {
			return true
		}
		d := parseControlCard(a.DetailsJSON)
		if d.PlanID != "" && d.PlanID == r.plan.PlanID {
			return true
		}
		return digest != "" && d.ControlDigest != "" && d.ControlDigest == digest
	}) {
		return false, nil
	}
	rejectedPromos, err := r.c.o.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalRejected,
	})
	if err != nil {
		return false, fmt.Errorf("listing rejected promote cards: %w", err)
	}
	if slices.ContainsFunc(rejectedPromos, func(a hubstore.Approval) bool { return a.TargetRef == r.plan.PlanID }) {
		return false, nil
	}
	if rejectedPR, err := r.hasRejectedReleasePRMergeCard(r.plan.CreatedAt); err != nil {
		return false, err
	} else if rejectedPR {
		return false, nil
	}
	if r.plan.RCCyclesUsed > 0 {
		return false, nil
	}
	quals, err := r.c.o.Store.ListReleaseQualifications(r.ctx, hubstore.ReleaseQualificationFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID,
	})
	if err != nil {
		return false, fmt.Errorf("listing qualifications: %w", err)
	}
	if slices.ContainsFunc(quals, func(q hubstore.ReleaseQualification) bool { return q.Status == hubstore.ReleaseQualFailed }) {
		return false, nil
	}
	if strings.TrimSpace(r.run.SoakJSON) != "" {
		if st, err := releasesoak.UnmarshalState(r.run.SoakJSON); err == nil &&
			(st.Outcome == releasesoak.OutcomeFailed || st.Outcome == releasesoak.OutcomeEscalate) {
			return false, nil
		}
	}
	promos, err := r.c.o.Store.ListReleasePromotions(r.ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID, Ring: hubstore.ReleaseRing1ProdSoak,
	})
	if err != nil {
		return false, fmt.Errorf("listing promotions: %w", err)
	}
	if slices.ContainsFunc(promos, func(p hubstore.ReleasePromotion) bool {
		return p.Status == hubstore.ReleasePromoRolledBack || p.Status == hubstore.ReleasePromoRollbackFailed || p.Status == hubstore.ReleasePromoFrozen
	}) {
		return false, nil
	}
	return true, nil
}

func (r *rcRun) planCoversControlItems() bool {
	if controlHasExtraContents(r.control) || strings.TrimSpace(r.control.EarlyHostGroup) != "" {
		return false
	}
	var planned []string
	if err := json.Unmarshal([]byte(r.plan.ItemsJSON), &planned); err != nil || len(planned) == 0 || len(r.control.Items) == 0 {
		return false
	}
	var openPRs []supervisorforge.PRSummary
	openLoaded := false
	for _, it := range r.control.Items {
		switch {
		case it.PR > 0:
			epic := strings.TrimSpace(it.Epic)
			listedByPR := slices.ContainsFunc(planned, func(entry string) bool { return planListsItem(entry, it, "") })
			listedByEpic := epic != "" && slices.ContainsFunc(planned, func(entry string) bool {
				return strings.EqualFold(strings.TrimSpace(entry), epic)
			})
			if !listedByPR && !listedByEpic {
				return false
			}
			pr, _, _, err := r.c.o.Forge.GetPR(r.ctx, r.repo, it.PR)
			if err != nil {
				return false
			}
			if hasGuardedLabel(pr.Labels) {
				return false
			}
			if !listedByPR && !slices.ContainsFunc(planned, func(entry string) bool { return planListsItem(entry, it, pr.HeadRef) }) {
				return false
			}
		case strings.TrimSpace(it.Epic) != "":
			if !slices.ContainsFunc(planned, func(entry string) bool {
				return strings.EqualFold(strings.TrimSpace(entry), strings.TrimSpace(it.Epic))
			}) {
				return false
			}
			if !openLoaded {
				var err error
				openPRs, err = r.c.o.Forge.ListOpenPRs(r.ctx, r.repo, nil, nil)
				if err != nil {
					return false
				}
				openLoaded = true
			}
			for _, pr := range openPRs {
				if strings.EqualFold(pr.HeadRef, "epic/"+strings.TrimSpace(it.Epic)) && hasGuardedLabel(pr.Labels) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func (r *rcRun) createSingleGateGrant(card hubstore.Approval, digest string) (*rcSingleGateGrant, error) {
	if existing, ok, err := r.getSingleGateGrant(); err != nil {
		return nil, err
	} else if ok {
		if existing.row.Status != hubstore.ReleaseStepSucceeded {
			return nil, nil
		}
		return existing.detail.Grant, nil
	}
	approvedAt := r.now
	if card.ResolvedAt != nil && !card.ResolvedAt.IsZero() {
		approvedAt = *card.ResolvedAt
	}
	grant := rcSingleGateGrant{
		PlanApprovalID: card.ApprovalID,
		ApprovedBy:     card.DecidedBy,
		ApprovedAt:     approvedAt,
		ControlDigest:  digest,
		ItemHeads:      map[string]string{},
	}
	allMerged := len(r.control.Items) > 0
	var openPRs []supervisorforge.PRSummary
	openLoaded := false
	for _, it := range r.control.Items {
		switch {
		case it.PR > 0:
			pr, _, merged, err := r.c.o.Forge.GetPR(r.ctx, r.repo, it.PR)
			if err != nil {
				return nil, fmt.Errorf("reading planned #%d: %w", it.PR, err)
			}
			if !merged {
				allMerged = false
			}
			if sha := strings.ToLower(strings.TrimSpace(pr.HeadSHA)); sha != "" {
				grant.ItemHeads[prKey(it.PR)] = sha
			}
		case strings.TrimSpace(it.Epic) != "":
			allMerged = false
			if !openLoaded {
				var err error
				openPRs, err = r.c.o.Forge.ListOpenPRs(r.ctx, r.repo, nil, nil)
				if err != nil {
					return nil, fmt.Errorf("listing open PRs for %s: %w", it.Name(), err)
				}
				openLoaded = true
			}
			for _, pr := range openPRs {
				if strings.EqualFold(pr.HeadRef, "epic/"+it.Epic) {
					if sha := strings.ToLower(strings.TrimSpace(pr.HeadSHA)); sha != "" {
						grant.ItemHeads[prKey(pr.Number)] = sha
					}
					break
				}
			}
		default:
			allMerged = false
		}
	}
	if len(grant.ItemHeads) == 0 {
		grant.ItemHeads = nil
	}
	mainTip, err := r.c.o.Forge.BranchHeadSHA(r.ctx, r.repo, r.defaultBranch())
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", r.defaultBranch(), err)
	}
	tip := strings.ToLower(strings.TrimSpace(mainTip))
	if tip == "" {
		return nil, fmt.Errorf("reading %s: empty head SHA", r.defaultBranch())
	}
	grant.ApprovedMainSHA = tip
	if rcHead := strings.ToLower(strings.TrimSpace(r.plan.RCHeadSHA)); rcHead != "" {
		grant.ApprovedHeadSHA = rcHead
	} else if allMerged {
		grant.ApprovedHeadSHA = tip
	}
	raw, err := json.Marshal(rcDetail{Grant: &grant})
	if err != nil {
		return nil, err
	}
	_, err = r.c.o.Store.CreateReleaseStep(r.ctx, hubstore.ReleaseStep{
		StepID:      approvalGrantStepID(r.run.RunID),
		RunID:       r.run.RunID,
		Attempt:     1,
		Seq:         approvalGrantStepSeq,
		Kind:        string(releasecontrol.StepApprovalGrant),
		Status:      hubstore.ReleaseStepSucceeded,
		ExternalRef: card.ApprovalID,
		DetailJSON:  string(raw),
		CreatedAt:   r.now,
		UpdatedAt:   r.now,
	})
	if errors.Is(err, hubstore.ErrReleaseStepExists) {
		existing, ok, gerr := r.getSingleGateGrant()
		if gerr != nil {
			return nil, gerr
		}
		if ok {
			return existing.detail.Grant, nil
		}
		return &grant, nil
	}
	if err != nil {
		return nil, err
	}
	r.changed = true
	return &grant, nil
}

// updateSingleGateGrant atomically updates an intact single-gate grant via CAS
// (expected = succeeded, new = succeeded). If the grant is absent or already
// revoked (or concurrently revoked during the write), it returns (false, nil)
// without retrying or overwriting.
func (r *rcRun) updateSingleGateGrant(mutate func(g *rcSingleGateGrant) bool) (bool, error) {
	row, err := r.c.o.Store.GetReleaseStep(r.ctx, approvalGrantStepID(r.run.RunID))
	if errors.Is(err, hubstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Status != hubstore.ReleaseStepSucceeded {
		return false, nil
	}
	s := newRCStep(row)
	if s.detail.Grant == nil || strings.TrimSpace(s.detail.Grant.RevokedReason) != "" {
		return false, nil
	}
	if !mutate(s.detail.Grant) {
		return true, nil
	}
	raw, err := json.Marshal(s.detail)
	if err != nil {
		return false, err
	}
	err = r.c.o.Store.TransitionReleaseStepStatus(r.ctx, row.StepID, hubstore.ReleaseStepSucceeded, hubstore.ReleaseStepSucceeded, row.ExternalRef, string(raw), r.now)
	if errors.Is(err, hubstore.ErrReleaseStepConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.changed = true
	return true, nil
}

// revokeRunSingleGate atomically revokes runID's single-gate grant
// (succeeded -> cancelled) and audits release_run.grant_revoked once.
func (c *ReleaseController) revokeRunSingleGate(ctx context.Context, hubRepoID, runID, planID, reason string) bool {
	stepID := approvalGrantStepID(runID)
	row, err := c.o.Store.GetReleaseStep(ctx, stepID)
	if err != nil || row.Status != hubstore.ReleaseStepSucceeded {
		return false
	}
	s := newRCStep(row)
	now := c.o.Now()
	if s.detail.Grant == nil {
		s.detail.Grant = &rcSingleGateGrant{}
	}
	s.detail.Grant.RevokedReason = reason
	s.detail.Grant.RevokedAt = &now
	raw, err := json.Marshal(s.detail)
	if err != nil {
		return false
	}
	if err := c.o.Store.TransitionReleaseStepStatus(ctx, stepID, hubstore.ReleaseStepSucceeded, hubstore.ReleaseStepCancelled, row.ExternalRef, string(raw), now); err != nil {
		return false
	}
	detail := map[string]any{
		"plan_id":           planID,
		"grant_approval_id": s.detail.Grant.PlanApprovalID,
		"approved_head_sha": s.detail.Grant.ApprovedHeadSHA,
		"approved_main_sha": s.detail.Grant.ApprovedMainSHA,
		"reason":            reason,
	}
	detailJSON, _ := json.Marshal(detail)
	_, _ = c.o.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At:         now.UTC(),
		ActorRole:  "system",
		ActorName:  c.actor(),
		HubRepoID:  hubRepoID,
		Action:     AuditActionReleaseRunGrantRevoked,
		Target:     runID,
		Outcome:    hubstore.AuditDenied,
		Reason:     supervisorflows.Scrub(reason, 1024),
		DetailJSON: string(detailJSON),
	})
	c.o.Log.Warn("single-gate release approval grant revoked",
		"repo", hubRepoID, "run_id", runID, "plan_id", planID,
		"grant_approval_id", s.detail.Grant.PlanApprovalID, "reason", reason)
	return true
}

func (r *rcRun) revokeSingleGate(reason string) {
	if r.c.revokeRunSingleGate(r.ctx, r.repo.HubRepoID, r.run.RunID, r.plan.PlanID, reason) {
		r.changed = true
	}
}

// evaluateSingleGate performs live fail-closed evaluation of r's single-gate
// plan-approval grant. Any invalidation condition (checks 4-7) atomically
// revokes the grant. Transient forge or store read errors never revoke and
// never fail the tick: they log a warning and return an unauthorized decision
// so callers fall back to the per_step human-card path.
func (r *rcRun) evaluateSingleGate(candidateHeadSHA string, checkLiveMain bool) SingleGateDecision {
	if !r.pol.SingleGate() {
		return SingleGateDecision{}
	}
	warnUnavailable := func(step string, err error) SingleGateDecision {
		r.c.o.Log.Warn("single-gate evaluation unavailable; falling back to per_step",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "step", step, "err", err)
		return SingleGateDecision{}
	}
	grantStep, ok, err := r.getSingleGateGrant()
	if err != nil {
		return warnUnavailable("get_grant", err)
	}
	if !ok || grantStep.detail.Grant == nil {
		return SingleGateDecision{}
	}
	grant := grantStep.detail.Grant
	if grantStep.row.Status != hubstore.ReleaseStepSucceeded || strings.TrimSpace(grant.RevokedReason) != "" {
		return SingleGateDecision{RevokedReason: cmp.Or(strings.TrimSpace(grant.RevokedReason), "single-gate grant revoked")}
	}
	// Check 3: plan card still human-approved, plan not frozen/cancelled, no collision.
	card, err := r.c.o.Store.GetApproval(r.ctx, planApprovalID(r.plan))
	if err != nil {
		if errors.Is(err, hubstore.ErrApprovalNotFound) {
			const why = "plan approval card missing"
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
		return warnUnavailable("get_plan_approval", err)
	}
	if !r.c.personDecided(card) || card.ApprovalID != grant.PlanApprovalID {
		const why = "plan approval card no longer valid"
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	if r.plan.State == hubstore.ReleasePlanFrozen || r.plan.State == hubstore.ReleasePlanCancelled {
		return SingleGateDecision{RevokedReason: "release plan is " + r.plan.State}
	}
	if held, err := r.planHeld(false); err != nil {
		return warnUnavailable("plan_held", err)
	} else if held != "" {
		return SingleGateDecision{RevokedReason: held}
	}
	// Check 4: attempt 1, healthy state, control digest intact.
	if r.run.Attempt != 1 {
		why := fmt.Sprintf("release run is on attempt %d", r.run.Attempt)
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	switch r.run.State {
	case hubstore.ReleaseRunNeedsHuman, hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunRetrying,
		hubstore.ReleaseRunCancelled, hubstore.ReleaseRunFixing:
		why := "release run entered state " + r.run.State
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	in, err := r.digestInput()
	if err != nil {
		return warnUnavailable("digest_input", err)
	}
	currentDigest := releasecontrol.Digest(in)
	if r.run.ControlDigest == "" || r.run.ControlDigest != grant.ControlDigest || currentDigest != grant.ControlDigest {
		const why = "release control digest changed after approval"
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	// Check 4b: rejected release-pr-merge card for this plan's component.
	if rejectedPR, err := r.hasRejectedReleasePRMergeCard(grant.ApprovedAt); err != nil {
		return warnUnavailable("rejected_release_pr_card", err)
	} else if rejectedPR {
		const why = "release-pr-merge card was rejected"
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	// Check 5: RC qualification failure check.
	if r.plan.RCCyclesUsed > 0 {
		const why = "RC qualification failed"
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	quals, err := r.c.o.Store.ListReleaseQualifications(r.ctx, hubstore.ReleaseQualificationFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID,
	})
	if err != nil {
		return warnUnavailable("list_qualifications", err)
	}
	if slices.ContainsFunc(quals, func(q hubstore.ReleaseQualification) bool { return q.Status == hubstore.ReleaseQualFailed }) {
		const why = "RC qualification failed"
		r.revokeSingleGate(why)
		return SingleGateDecision{RevokedReason: why}
	}
	steps, err := r.steps(1)
	if err != nil {
		return warnUnavailable("list_steps", err)
	}
	for _, s := range steps {
		switch {
		case s.kind() == releasecontrol.StepQualification && s.row.Status == hubstore.ReleaseStepFailed:
			const why = "RC qualification failed"
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		case s.kind() == releasecontrol.StepSoak && s.row.Status == hubstore.ReleaseStepFailed:
			const why = "soak failed"
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		case s.kind() == releasecontrol.StepRollback:
			const why = "rollback occurred"
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	// Check 6: soak breach check.
	if strings.TrimSpace(r.run.SoakJSON) != "" {
		if st, err := releasesoak.UnmarshalState(r.run.SoakJSON); err == nil &&
			(st.Outcome == releasesoak.OutcomeFailed || st.Outcome == releasesoak.OutcomeEscalate) {
			why := "soak breach: " + cmp.Or(strings.TrimSpace(st.Reason), string(st.Outcome))
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	promos, err := r.c.o.Store.ListReleasePromotions(r.ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID, Ring: hubstore.ReleaseRing1ProdSoak,
	})
	if err != nil {
		return warnUnavailable("list_promotions", err)
	}
	for _, p := range promos {
		if p.Status == hubstore.ReleasePromoRolledBack || p.Status == hubstore.ReleasePromoRollbackFailed || p.Status == hubstore.ReleasePromoFrozen {
			why := "Ring 1 promotion " + p.Status
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	// Check 7: Head SHA drift check.
	mergeStep := findStep(steps, releasecontrol.StepMerge)
	releaseStep := findStep(steps, releasecontrol.StepRelease)
	for prKeyStr, pinnedSHA := range grant.ItemHeads {
		pinnedSHA = strings.TrimSpace(pinnedSHA)
		if pinnedSHA == "" {
			continue
		}
		prNum, err := strconv.Atoi(prKeyStr)
		if err != nil || prNum <= 0 {
			continue
		}
		mergeKey := r.repo.HubRepoID + "#" + prKeyStr
		if mergeStep != nil && mergeStep.detail.MergedHeads[mergeKey] != "" {
			if !strings.EqualFold(strings.TrimSpace(mergeStep.detail.MergedHeads[mergeKey]), pinnedSHA) {
				why := fmt.Sprintf("new commit on planned PR #%d invalidated approved head SHA", prNum)
				r.revokeSingleGate(why)
				return SingleGateDecision{RevokedReason: why}
			}
			continue
		}
		if mergeStep != nil && mergeStep.detail.Merged[mergeKey] != "" {
			continue
		}
		pr, _, _, err := r.c.o.Forge.GetPR(r.ctx, r.repo, prNum)
		if err != nil {
			return warnUnavailable("get_pr", err)
		}
		actual := strings.TrimSpace(pr.HeadSHA)
		if actual != "" && !strings.EqualFold(actual, pinnedSHA) {
			why := fmt.Sprintf("new commit on planned PR #%d invalidated approved head SHA", prNum)
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	approvedHead := strings.TrimSpace(grant.ApprovedHeadSHA)
	if approvedHead == "" && mergeStep != nil {
		approvedHead = strings.TrimSpace(mergeStep.detail.LastMerge)
	}
	if approvedHead == "" && r.archetype() == releasecontrol.ArchetypeContinuousGitOps && len(grant.ItemHeads) == 1 {
		for _, sha := range grant.ItemHeads {
			approvedHead = strings.TrimSpace(sha)
		}
	}
	if cand := strings.TrimSpace(candidateHeadSHA); cand != "" {
		if approvedHead == "" || !strings.EqualFold(cand, approvedHead) {
			why := fmt.Sprintf("head SHA drifted from %s to %s", shortSHA(approvedHead), shortSHA(cand))
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	if checkLiveMain && strings.TrimSpace(grant.ApprovedMainSHA) != "" && (releaseStep == nil || releaseStep.row.Status != hubstore.ReleaseStepSucceeded) {
		tip, err := r.c.o.Forge.BranchHeadSHA(r.ctx, r.repo, r.defaultBranch())
		if err != nil {
			return warnUnavailable("branch_head_sha", err)
		}
		if !strings.EqualFold(strings.TrimSpace(tip), strings.TrimSpace(grant.ApprovedMainSHA)) {
			why := fmt.Sprintf("new commit %s on %s invalidated approved head SHA %s", shortSHA(tip), r.defaultBranch(), shortSHA(grant.ApprovedMainSHA))
			r.revokeSingleGate(why)
			return SingleGateDecision{RevokedReason: why}
		}
	}
	return SingleGateDecision{
		Authorized:      true,
		PlanApprovalID:  grant.PlanApprovalID,
		ApprovedBy:      grant.ApprovedBy,
		ApprovedHeadSHA: approvedHead,
		ApprovedMainSHA: strings.TrimSpace(grant.ApprovedMainSHA),
	}
}

var _ ReleaseControlHooks = (*ReleaseController)(nil)
