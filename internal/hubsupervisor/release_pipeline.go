package hubsupervisor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Release pipeline names and defaults.
const (
	// ReleasePipelineFlowName is the flow name of the release pipeline
	// manager's wakes and the Host's run slot.
	ReleasePipelineFlowName = "release-pipeline"
	// WakeRCQualificationExhausted reports a plan whose RC failed on its last
	// allowed fix-retest cycle: the plan is needs_human and automated RC
	// cycles stop until a person fixes the head or an admin waives the RC.
	WakeRCQualificationExhausted = "rc-qualification-exhausted"
	// WakeRCQualificationFailed reports an RC failure whose repro-first bug
	// bead could not be filed.
	WakeRCQualificationFailed = "rc-qualification-failed"
	// WakeReleaseStagingBlocked reports a plan that requires Ring 0b staging
	// but has no staging adapter or deploy runner to run it.
	WakeReleaseStagingBlocked = "release-staging-blocked"
	// WakeReleasePlanBlocked reports an approved release-plan-approve card the
	// manager could not apply: the plan has a migration collision or the
	// release train is on hold.
	WakeReleasePlanBlocked = "release-plan-blocked"
	// WakeReleaseSoakFreeze is the urgent wake of a Ring 1 soak failure: the
	// release was rolled back, the train frozen, and a fix bead drained.
	WakeReleaseSoakFreeze = "release-soak-freeze"

	// DefaultReleasePipelineInterval is the manager's cadence.
	DefaultReleasePipelineInterval = 2 * time.Minute
	// DefaultRCQualifyWorkflow is the default workflow filename ingested for
	// versioned-artifact repositories when no rc_qualify_workflow is set.
	DefaultRCQualifyWorkflow = "rc_qualify.yml"
	// MaxRCCyclesCeiling is the hard ceiling on RC fix-retest cycles.
	MaxRCCyclesCeiling = 2

	// Audit actions of the manager.
	AuditActionReleasePlanTransition   = "release_plan.transition"
	AuditActionReleasePlanAutoApproved = "release_plan.auto_approved"
	AuditActionReleasePlanStaging      = "release_plan.staging"
	AuditActionReleaseQualFailed       = "release_qual.failed"
	AuditActionReleasePromoSoak        = "release_promo.soak"
	AuditActionReleasePromoSoakFail    = "release_promo.soak_failed"

	// WaitingReleaseOwnerPrefix starts a plan's WaitingReason when the manager
	// skips an automatic forward step because an admin owns the release. It is
	// cleared once ownership returns or the plan advances.
	WaitingReleaseOwnerPrefix = "waiting: release owned by "

	// Labels of the beads the manager files.
	labelRCRegression   = "rc-regression"
	labelSoakRegression = "soak-regression"
	labelReproRequired  = "defect:repro-required"
	labelDefect         = "defect"
)

// ReleasePipelineRepoPolicy is a repository's trusted release pipeline policy
// (--supervisor-config [release_pipeline] and
// [repos."<id>".release_pipeline]). The zero value is disabled.
type ReleasePipelineRepoPolicy struct {
	// Enabled turns the manager and the attestation gate on for the repo.
	Enabled bool
	// RequireAttestationForReleasePR makes AttestationGate hold a Release
	// Please PR until its exact head SHA holds a passing or waived
	// attestation.
	RequireAttestationForReleasePR bool
	// MaxRCCycles bounds RC fix-retest cycles; <= 0 or above
	// MaxRCCyclesCeiling is MaxRCCyclesCeiling.
	MaxRCCycles int
	// StagingAdapter names the trusted [deploy.adapters.<name>] that deploys
	// an RC to Ring 0b staging; "" when the repo has no staging.
	StagingAdapter string
	// ProdSoakAdapter names the trusted adapter whose lgw5 deploy soak is
	// the Ring 1 production soak (and whose rollback_command rolls it back).
	ProdSoakAdapter string
	// FreezeOnSoakFailure sets release_hold and patch-only and freezes the
	// repo's queued plans when Ring 1 soak fails.
	FreezeOnSoakFailure bool
	// AutoFileFixBead files and drains a repro-first fix bead on a Ring 1
	// soak failure.
	AutoFileFixBead bool
	// RCQualifyWorkflow is the Actions workflow file whose runs qualify main's
	// tip for release-controlled repositories (e.g. "rc_qualify.yml").
	RCQualifyWorkflow string
}

// DefaultReleasePipelineRepoPolicy is the policy of an enabled repository
// before its overrides: attestation required, two RC cycles, freeze and fix
// bead on soak failure.
func DefaultReleasePipelineRepoPolicy() ReleasePipelineRepoPolicy {
	return ReleasePipelineRepoPolicy{
		Enabled: true, RequireAttestationForReleasePR: true, MaxRCCycles: MaxRCCyclesCeiling,
		FreezeOnSoakFailure: true, AutoFileFixBead: true,
	}
}

// maxCycles is the effective cycle cap of a plan: the least of the hard
// ceiling, the policy's and the plan's own.
func (p ReleasePipelineRepoPolicy) maxCycles(planMax int) int {
	n := MaxRCCyclesCeiling
	if p.MaxRCCycles > 0 {
		n = min(n, p.MaxRCCycles)
	}
	if planMax > 0 {
		n = min(n, planMax)
	}
	return n
}

// ReleasePipelineStore is the part of the store the manager uses.
type ReleasePipelineStore interface {
	RepoStore
	ReleaseTrainReader
	ReleaseOwnerReader
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
	ApprovalStore
	hubstore.ReleasePipelineStore
	ListReleasePRs(ctx context.Context, f hubstore.ReleasePRFilter) ([]hubstore.ReleasePR, error)
	GetDeploySoak(ctx context.Context, soakID string) (hubstore.DeploySoak, error)
	ActiveDeploySoak(ctx context.Context, hubRepoID string) (hubstore.DeploySoak, bool, error)
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ ReleasePipelineStore = hubstore.Store(nil)

// ReleaseRollback rolls a breached production soak back through its lgw5
// adapter's rollback_command, re-verifies it and sets deploy_hold and
// release_hold; hubserver.PostDeploy implements it.
type ReleaseRollback interface {
	Rollback(ctx context.Context, soak hubstore.DeploySoak, reason string) (hubstore.DeploySoak, *hubdeploy.RollbackResult, error)
}

var _ ReleaseRollback = hubserver.PostDeploy{}

// ReleaseBeadFiler files a bead in a repository's tracker, idempotently on its
// defect-fp:<fp> label; *HubDefectsAdapter implements it.
type ReleaseBeadFiler interface {
	FileDefectBead(ctx context.Context, t supervisorflows.DefectsTarget, spec supervisorflows.DefectBeadSpec) (string, error)
}

var _ ReleaseBeadFiler = (*HubDefectsAdapter)(nil)

// ReleasePipelineForge is the narrow forge surface ReleasePipelineManager uses
// to ingest rc_qualify.yml runs and verify Release Please PR base commits.
type ReleasePipelineForge interface {
	hubserver.ReleasePRContentForge
	ListWorkflowFileRuns(ctx context.Context, repo hubstore.Repo, workflow string, q hubforge.WorkflowRunQuery) ([]github.WorkflowRun, error)
	ListRunJobs(ctx context.Context, repo hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error)
	ReadWorkflowArtifactFile(ctx context.Context, repo hubstore.Repo, runID int64, artifactName, entryName string) ([]byte, error)
}

var _ ReleasePipelineForge = (*hubforge.Client)(nil)

// ReleasePipelineManager drives the release plans of every repository whose
// policy enables the pipeline (hub_release_plans, hub_release_qualifications,
// hub_release_promotions):
//
//	draft -> awaiting_plan_approval -> active -> qualifying ->
//	awaiting_promotion_approval | promoting -> soaking -> released
//
// It admits patch plans and opens release-plan-approve cards for the others,
// follows each plan's RC qualifications (deploying a staging-required RC to
// the Ring 0b staging adapter through the DeployRunner, filing a repro-first
// bug bead on each failure and escalating needs_human once max_rc_cycles are
// spent), opens release-promote cards for solo plans, notices the #519
// ReleasePRManager's release of the qualified head to open the Ring 1 soak,
// and handles that soak's outcome: healthy opens Ring 2 and releases the
// plan; failed runs HandleSoakFailure. It is also the AttestationGate of the
// ReleasePRManager. A nil Policy or a disabled repository is untouched.
type ReleasePipelineManager struct {
	Store  ReleasePipelineStore
	Policy func(repo hubstore.Repo) ReleasePipelineRepoPolicy
	// Forge reads workflow runs, jobs, artifacts, and PR content for
	// base-commit verification and rc_qualify ingestion; nil fails closed.
	Forge ReleasePipelineForge
	// Beads files the repro-first RC and soak bug beads; nil files none and
	// wakes instead.
	Beads ReleaseBeadFiler
	// Deploy runs the Ring 0b staging adapter; nil leaves staging-required
	// plans blocked.
	Deploy *DeployRunner
	// Rollback rolls a failed Ring 1 soak back through lgw5; nil leaves the
	// rollback to a person (recorded rollback_failed, holds set).
	Rollback ReleaseRollback
	// Relay drains filed fix beads into the repository's scheduler; nil only
	// files them.
	Relay supervisorflows.ActionRelay
	// OnChange is called once per repo after its release pipeline rows
	// changed (the Hub's release-pipeline SSE update); OnApprovalsChange
	// after an approval card was created or withdrawn; OnReleaseTrainChange
	// after the release train changed.
	OnChange             func(hubRepoID string)
	OnApprovalsChange    func(hubRepoID string)
	OnReleaseTrainChange func(hubRepoID string)
	// Control is the release controller; for the repositories it controls
	// the run's attempts replace the RC cycle cap, a retried run carries its
	// promote approval over, the plan card binds the release contents and
	// only the controller's soak measurement passes a soak. Nil changes
	// nothing.
	Control ReleaseControlHooks
	// Actor is the audit and approval actor name; "" is DefaultActor.
	Actor string
	Now   func() time.Time
	Log   *slog.Logger
}

func (m *ReleasePipelineManager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *ReleasePipelineManager) actor() string {
	if a := strings.TrimSpace(m.Actor); a != "" {
		return a
	}
	return DefaultActor
}

// controlled reports whether release control runs repo's releases.
func (m *ReleasePipelineManager) controlled(repo hubstore.Repo) bool {
	return m != nil && m.Control != nil && m.Control.Controls(repo)
}

func waitingOwnerReason(ownerName string) string {
	return WaitingReleaseOwnerPrefix + ownerName
}

func isWaitingOwnerReason(reason string) bool {
	return strings.HasPrefix(reason, WaitingReleaseOwnerPrefix)
}

// policy is repo's policy; the zero (disabled) policy without a Policy func.
func (m *ReleasePipelineManager) policy(repo hubstore.Repo) ReleasePipelineRepoPolicy {
	if m == nil || m.Policy == nil {
		return ReleasePipelineRepoPolicy{}
	}
	return m.Policy(repo)
}

// livePlanStates are the plan states the manager reconciles.
var livePlanStates = []string{
	hubstore.ReleasePlanDraft, hubstore.ReleasePlanAwaitingPlanApproval, hubstore.ReleasePlanActive,
	hubstore.ReleasePlanQualifying, hubstore.ReleasePlanAwaitingPromotionApproval, hubstore.ReleasePlanPromoting,
	hubstore.ReleasePlanSoaking, hubstore.ReleasePlanNeedsHuman,
}

// Tick reconciles the live plans of every enabled repository once. A failing
// repository does not stop the others; the errors are joined.
func (m *ReleasePipelineManager) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	if m == nil || m.Policy == nil || m.Store == nil {
		return nil, nil
	}
	repos, err := m.Store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var wakes []supervisorflows.WakeException
	var errs []error
	for _, repo := range repos {
		pol := m.Policy(repo)
		if !pol.Enabled {
			continue
		}
		r := m.newRun(repo, pol)
		r.reconcile(ctx)
		r.notify()
		wakes = append(wakes, r.wakes...)
		if err := errors.Join(r.errs...); err != nil {
			errs = append(errs, fmt.Errorf("release pipeline %s: %w", repo.HubRepoID, err))
		}
	}
	return wakes, errors.Join(errs...)
}

// ReconcilePlanQualification applies the latest qualification to planID on repo
// once and returns any wakes it produced. Unlike Tick, it touches only planID
// and only when that plan is in a qualification-eligible state, leaving
// promotion, soak, and other plans to the periodic pass.
func (m *ReleasePipelineManager) ReconcilePlanQualification(ctx context.Context, repo hubstore.Repo, planID string) ([]supervisorflows.WakeException, error) {
	if m == nil || m.Policy == nil || m.Store == nil {
		return nil, nil
	}
	pol := m.Policy(repo)
	if !pol.Enabled {
		return nil, nil
	}
	r := m.newRun(repo, pol)
	r.ctx = ctx
	if err := r.loadOwner(); err != nil {
		return nil, err
	}
	p, err := m.Store.GetReleasePlan(ctx, planID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading release plan %s: %w", planID, err)
	}
	switch p.State {
	case hubstore.ReleasePlanActive, hubstore.ReleasePlanQualifying,
		hubstore.ReleasePlanAwaitingPromotionApproval, hubstore.ReleasePlanNeedsHuman:
		r.qualify(p)
		if r.owner == nil && isWaitingOwnerReason(p.WaitingReason) && !r.planUpdated[p.PlanID] {
			next := p
			next.WaitingReason = ""
			r.transition(p, next, releaseplan.EventRecordWaiting, "release ownership returned")
		}
	}
	r.notify()
	return r.wakes, errors.Join(r.errs...)
}

// plRun is one repository's pass.
type plRun struct {
	m   *ReleasePipelineManager
	ctx context.Context
	// repo, pol and owner are the repository, its policy, and any active admin
	// release owner (nil when the supervisor owns the release).
	repo  hubstore.Repo
	pol   ReleasePipelineRepoPolicy
	owner *hubstore.ReleaseOwner
	now   time.Time

	changed, approvalsChanged, trainChanged bool
	planUpdated                             map[string]bool
	wakes                                   []supervisorflows.WakeException
	errs                                    []error
}

func (m *ReleasePipelineManager) newRun(repo hubstore.Repo, pol ReleasePipelineRepoPolicy) *plRun {
	return &plRun{m: m, repo: repo, pol: pol, now: m.now()}
}

func (r *plRun) notify() {
	m, id := r.m, r.repo.HubRepoID
	if r.changed && m.OnChange != nil {
		m.OnChange(id)
	}
	if r.approvalsChanged && m.OnApprovalsChange != nil {
		m.OnApprovalsChange(id)
	}
	if r.trainChanged && m.OnReleaseTrainChange != nil {
		m.OnReleaseTrainChange(id)
	}
}

func (r *plRun) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

func (r *plRun) loadOwner() error {
	ownerRec, err := r.m.Store.GetReleaseOwner(r.ctx, r.repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("reading release owner: %w", err)
	case ownerRec.OwnerRole == hubserver.RoleAdmin:
		r.owner = &ownerRec
	}
	return nil
}

func (r *plRun) reconcile(ctx context.Context) {
	r.ctx = ctx
	if err := r.loadOwner(); err != nil {
		r.errs = append(r.errs, err)
		return
	}
	plans, err := r.m.Store.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: r.repo.HubRepoID, States: livePlanStates})
	if err != nil {
		r.fail("listing release plans: %w", err)
		return
	}
	// Oldest first, so a plan queued earlier is admitted earlier.
	slices.SortStableFunc(plans, func(a, b hubstore.ReleasePlan) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, p := range plans {
		r.plan(p)
		if r.owner == nil && isWaitingOwnerReason(p.WaitingReason) && !r.planUpdated[p.PlanID] {
			next := p
			next.WaitingReason = ""
			r.transition(p, next, releaseplan.EventRecordWaiting, "release ownership returned")
		}
	}
}

func (r *plRun) plan(p hubstore.ReleasePlan) {
	switch p.State {
	case hubstore.ReleasePlanDraft:
		r.admit(p)
	case hubstore.ReleasePlanAwaitingPlanApproval:
		card, err := r.m.Store.GetApproval(r.ctx, planApprovalID(p))
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotFound):
			r.openPlanCard(p)
		case err != nil:
			r.fail("plan %s: reading its approval card: %w", p.PlanID, err)
		default:
			r.applyPlanDecision(p, card)
		}
	case hubstore.ReleasePlanActive, hubstore.ReleasePlanQualifying,
		hubstore.ReleasePlanAwaitingPromotionApproval, hubstore.ReleasePlanNeedsHuman:
		r.qualify(p)
	case hubstore.ReleasePlanPromoting:
		r.promoting(p)
	case hubstore.ReleasePlanSoaking:
		r.soaking(p)
	}
}

// ---- persistence ----

// transition moves plan p (read as from) to next.State and persists every
// other change of next, unless the stored plan moved on since it was read
// (the Hub's routes write plans too). It reports whether next is stored.
func (r *plRun) transition(from, next hubstore.ReleasePlan, event releaseplan.Event, why string) bool {
	if event != "" && !r.allowPlan(from, next, event, nil) {
		return false // the table refused it; the reason is recorded
	}
	live, err := r.m.Store.GetReleasePlan(r.ctx, from.PlanID)
	if err != nil {
		r.fail("plan %s: re-reading: %w", from.PlanID, err)
		return false
	}
	if live.State != from.State || !live.UpdatedAt.Equal(from.UpdatedAt) {
		return false // another writer moved it; the next tick sees the new state
	}
	if isWaitingOwnerReason(next.WaitingReason) && (r.owner == nil || why != waitingOwnerReason(r.owner.OwnerName)) {
		next.WaitingReason = ""
	}
	next.UpdatedAt = r.now
	if err := r.m.Store.UpdateReleasePlanIfState(r.ctx, next, from.State); err != nil {
		if errors.Is(err, hubstore.ErrReleasePlanConflict) {
			return false // another writer moved it; the next tick sees the new state
		}
		r.fail("plan %s: recording %s: %w", from.PlanID, next.State, err)
		return false
	}
	r.changed = true
	if r.planUpdated == nil {
		r.planUpdated = map[string]bool{}
	}
	r.planUpdated[from.PlanID] = true
	if from.State != next.State {
		r.audit(AuditActionReleasePlanTransition, next.PlanID, hubstore.AuditOK, why,
			map[string]any{"from": from.State, "to": next.State, "head_sha": next.RCHeadSHA, "rc_cycles_used": next.RCCyclesUsed})
	}
	return true
}

// recordWaitingOnOwner persists the owner-wait reason on next (keeping any
// non-advancing field updates such as RCHeadSHA) without emitting redundant
// writes when already recorded.
func (r *plRun) recordWaitingOnOwner(from, next hubstore.ReleasePlan, event releaseplan.Event) {
	if r.owner == nil {
		return
	}
	want := waitingOwnerReason(r.owner.OwnerName)
	next.WaitingReason = want
	if from.State == next.State && from.WaitingReason == next.WaitingReason &&
		from.RCHeadSHA == next.RCHeadSHA && from.RCTag == next.RCTag {
		return
	}
	r.transition(from, next, event, want)
}

func (r *plRun) audit(action, target, outcome, reason string, detail map[string]any) {
	raw, _ := json.Marshal(detail)
	if _, err := r.m.Store.AppendAudit(r.ctx, hubstore.AuditEntry{
		At: r.now.UTC(), ActorRole: "system", ActorName: r.m.actor(), HubRepoID: r.repo.HubRepoID,
		Action: action, Target: target, Outcome: outcome, Reason: supervisorflows.Scrub(reason, 1024), DetailJSON: string(raw),
	}); err != nil {
		r.fail("auditing %s: %w", action, err)
	}
}

func (r *plRun) wake(kind string, sev supervisorflows.WakeSeverity, target, summary, dedupPart string, facts map[string]any) {
	r.wakes = append(r.wakes, supervisorflows.WakeException{
		Kind: kind, Severity: sev, Flow: ReleasePipelineFlowName, Repo: r.repo.HubRepoID, Target: target,
		Summary:  supervisorflows.Scrub(summary, 400),
		Facts:    facts,
		DedupKey: strings.Join([]string{ReleasePipelineFlowName, kind, r.repo.HubRepoID, target, dedupPart}, "|"),
	})
}

func isWaivedQual(q hubstore.ReleaseQualification) bool {
	return q.Status == hubstore.ReleaseQualWaived || q.WaivedBy != ""
}

func (r *plRun) putQual(q hubstore.ReleaseQualification) (hubstore.ReleaseQualification, bool) {
	q.UpdatedAt = r.now
	out, err := r.m.Store.UpsertReleaseQualification(r.ctx, q)
	if err != nil {
		r.fail("qualification %s: recording: %w", q.QualID, err)
		return q, false
	}
	if isWaivedQual(out) && !isWaivedQual(q) {
		// A human waived this qualification concurrently; keep the stored
		// waived row and stop transitioning it on this tick.
		return out, false
	}
	r.changed = true
	return out, true
}

func (r *plRun) writePromo(p hubstore.ReleasePromotion) (hubstore.ReleasePromotion, bool) {
	p.UpdatedAt = r.now
	if p.StartedAt.IsZero() {
		p.StartedAt = r.now
	}
	out, err := r.m.Store.UpsertReleasePromotion(r.ctx, p)
	if err != nil {
		r.fail("promotion %s: recording: %w", p.PromoID, err)
		return p, false
	}
	r.changed = true
	return out, true
}

// ---- admission ----

func planApprovalID(p hubstore.ReleasePlan) string {
	return cmp.Or(p.PlanApprovalID, releaseplan.PlanApprovalID(p.HubRepoID, p.PlanID))
}

// planBlocked is why an approved or auto-admitted plan may not become active:
// a migration collision or a release hold.
func (r *plRun) planBlocked(p hubstore.ReleasePlan) string {
	if p.CollisionError != "" {
		return "migration collision: " + p.CollisionError
	}
	rt, err := releaseTrain(r.ctx, r.m.Store, p.HubRepoID)
	if err != nil {
		return "release train unreadable: " + err.Error()
	}
	if rt.ReleaseHold {
		return "release hold is set"
	}
	return ""
}

// admit auto-admits a patch plan and opens the release-plan-approve card of
// any other. While an admin owns the release, a draft patch plan is not
// auto-admitted; it stays a draft with the waiting reason recorded.
func (r *plRun) admit(p hubstore.ReleasePlan) {
	if p.RequiresPlanApproval || p.TrainKind != hubstore.ReleaseTrainKindPatch {
		r.openPlanCard(p)
		return
	}
	if r.owner != nil {
		r.recordWaitingOnOwner(p, p, releaseplan.EventRecordWaiting)
		return
	}
	if r.planBlocked(p) != "" {
		return // a held patch plan waits in draft
	}
	next := p
	next.State = hubstore.ReleasePlanActive
	r.transition(p, next, releaseplan.EventAutoAdmit, "patch plan auto-admitted")
}

func (r *plRun) openPlanCard(p hubstore.ReleasePlan) {
	var reasons, items []string
	_ = json.Unmarshal([]byte(p.RiskReasonsJSON), &reasons)
	_ = json.Unmarshal([]byte(p.ItemsJSON), &items)
	kind := p.TrainKind
	if kind == hubstore.ReleaseTrainKindPatch {
		kind = hubstore.ReleaseTrainKindBatchable // a patch plan that asks for approval is approved like a batch
	}
	details, err := json.Marshal(releaseplan.PlanApprovalDetails{
		Repo: p.HubRepoID, PlanID: p.PlanID, TrainKind: kind, RiskScore: p.RiskScore, RiskReasons: reasons,
		Component: p.Component, TargetVersion: p.TargetVersion, Items: items,
	})
	if err != nil {
		r.fail("plan %s: marshaling approval details: %w", p.PlanID, err)
		return
	}
	if r.m.controlled(r.repo) {
		// The card shows and binds the release contents and their digest.
		extras, err := r.m.Control.PlanCardExtras(r.ctx, r.repo, p)
		if err != nil {
			r.fail("plan %s: reading its release contents: %w", p.PlanID, err)
			return
		}
		if len(extras) > 0 {
			var merged map[string]any
			_ = json.Unmarshal(details, &merged)
			for k, v := range extras {
				merged[k] = v
			}
			if details, err = json.Marshal(merged); err != nil {
				r.fail("plan %s: marshaling approval details: %w", p.PlanID, err)
				return
			}
		}
	}
	id := planApprovalID(p)
	_, err = r.m.Store.PutApproval(r.ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: p.HubRepoID, Kind: releaseplan.PlanApproveKind, TargetRef: p.PlanID,
		Summary:     supervisorflows.Scrub(fmt.Sprintf("Approve %s release plan %s (risk %d)", p.TrainKind, p.PlanID, p.RiskScore), 400),
		DetailsJSON: string(details), CreatedAt: r.now,
	})
	switch {
	case err == nil:
		r.approvalsChanged = true
	case errors.Is(err, hubstore.ErrApprovalExists):
	default:
		r.fail("plan %s: opening its approval card: %w", p.PlanID, err)
		return
	}
	if p.State == hubstore.ReleasePlanAwaitingPlanApproval && p.PlanApprovalID == id {
		return
	}
	next := p
	next.State, next.PlanApprovalID = hubstore.ReleasePlanAwaitingPlanApproval, id
	r.transition(p, next, releaseplan.EventRequestPlanApproval, "plan approval requested")
}

// applyPlanDecision applies a decided release-plan-approve card: approved
// activates the plan unless it is blocked; rejected cancels it.
func (r *plRun) applyPlanDecision(p hubstore.ReleasePlan, card hubstore.Approval) {
	switch card.Status {
	case hubstore.ApprovalApproved:
		if why := r.planBlocked(p); why != "" {
			r.wake(WakeReleasePlanBlocked, supervisorflows.WakeEscalate, p.PlanID,
				fmt.Sprintf("Release plan %s is approved but cannot become active: %s", p.PlanID, why), card.ApprovalID,
				map[string]any{
					"plan_id":                           p.PlanID,
					"approval_id":                       card.ApprovalID,
					"reason":                            why,
					supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
					supervisorflows.FactRecommendation:  fmt.Sprintf("Resolve the block (%s) so the approved release plan can activate, or cancel the plan.", why),
				})
			return
		}
		next := p
		next.State, next.PlanApprovalID = hubstore.ReleasePlanActive, card.ApprovalID
		r.transitionDecided(p, next, releaseplan.EventApprovePlan, card, "release-plan-approve approved by "+card.DecidedBy)
	case hubstore.ApprovalRejected:
		next := p
		next.State = hubstore.ReleasePlanCancelled
		r.transitionDecided(p, next, releaseplan.EventRejectPlan, card, "release-plan-approve rejected by "+card.DecidedBy)
	}
}

// ---- RC qualification ----

// latestQual is the plan's current qualification: the most recently started
// one not superseded (a fix commit's RC supersedes an older head's even at a
// lower cycle), then the highest cycle, then the most recently updated.
func (r *plRun) latestQual(p hubstore.ReleasePlan) (hubstore.ReleaseQualification, bool) {
	quals, err := r.m.Store.ListReleaseQualifications(r.ctx, hubstore.ReleaseQualificationFilter{HubRepoID: p.HubRepoID, PlanID: p.PlanID})
	if err != nil {
		r.fail("plan %s: listing qualifications: %w", p.PlanID, err)
		return hubstore.ReleaseQualification{}, false
	}
	var best hubstore.ReleaseQualification
	found := false
	for _, q := range quals {
		if q.Status == hubstore.ReleaseQualSuperseded || q.Component != p.Component {
			continue
		}
		if !found || newerQual(q, best) {
			best, found = q, true
		}
	}
	// An admin waiver holds for its exact head until an admin changes it: a
	// later non-admin row for the same head is recorded but never shadows it.
	if found && !releaseplan.AdminWaived(qualOf(best)) {
		for _, q := range quals {
			if q.Component == best.Component && strings.EqualFold(q.HeadSHA, best.HeadSHA) && releaseplan.AdminWaived(qualOf(q)) {
				return q, true
			}
		}
	}
	return best, found
}

// newerQual reports whether a is a newer qualification than b.
func newerQual(a, b hubstore.ReleaseQualification) bool {
	if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
		return c > 0
	}
	if a.Cycle != b.Cycle {
		return a.Cycle > b.Cycle
	}
	return a.UpdatedAt.After(b.UpdatedAt)
}

func (r *plRun) qualify(p hubstore.ReleasePlan) {
	q, ok := r.latestQual(p)
	if !ok {
		return
	}
	next := p
	if !strings.EqualFold(q.HeadSHA, p.RCHeadSHA) {
		next.RCHeadSHA, next.RCTag = q.HeadSHA, q.RCTag
	}
	stagingSkippedForOwner := false
	if r.stagingDue(p, q) {
		if r.owner != nil {
			stagingSkippedForOwner = true
		} else {
			var ok bool
			q, ok = r.stage(p, q)
			if !ok {
				return
			}
		}
	}
	switch q.Status {
	case hubstore.ReleaseQualQueued, hubstore.ReleaseQualRunning:
		if stagingSkippedForOwner {
			if p.State == hubstore.ReleasePlanActive || next.RCHeadSHA != p.RCHeadSHA {
				next.State = hubstore.ReleasePlanQualifying
			}
			r.recordWaitingOnOwner(p, next, releaseplan.EventQualificationRunning)
		} else if p.State == hubstore.ReleasePlanActive || next.RCHeadSHA != p.RCHeadSHA {
			next.State = hubstore.ReleasePlanQualifying
			r.transition(p, next, releaseplan.EventQualificationRunning, "RC "+shortSHA(q.HeadSHA)+" cycle "+fmt.Sprint(q.Cycle)+" qualifying")
		}
	case hubstore.ReleaseQualPassed, hubstore.ReleaseQualWaived:
		r.qualified(p, next, q)
	case hubstore.ReleaseQualFailed:
		r.rcFailed(p, next, q)
	}
}

// stagingSatisfied reports whether q meets plan p's Ring 0b requirement.
func stagingSatisfied(p hubstore.ReleasePlan, q hubstore.ReleaseQualification) bool {
	return !p.RequiresStaging || q.Status == hubstore.ReleaseQualWaived || q.StagingStatus == hubstore.ReleaseCheckPassed
}

// stagingDue reports whether q's RC should be deployed to Ring 0b now: the
// plan requires staging, the RC built and passed Layer 1 (or the whole
// qualification), and staging has not run for it.
func (r *plRun) stagingDue(p hubstore.ReleasePlan, q hubstore.ReleaseQualification) bool {
	if !p.RequiresStaging || q.Status == hubstore.ReleaseQualFailed || q.Status == hubstore.ReleaseQualWaived {
		return false
	}
	switch q.StagingStatus {
	case hubstore.ReleaseCheckPassed, hubstore.ReleaseCheckFailed:
		return false
	}
	return q.Layer1Status == hubstore.ReleaseCheckPassed || q.Status == hubstore.ReleaseQualPassed
}

// stage deploys q's RC through the Ring 0b staging adapter and records the
// outcome on the qualification and a ring0_staging promotion row. A failed
// staging deploy fails the qualification; a deploy the executor refused
// (deploy_hold, missing approval) leaves it open and wakes a person.
func (r *plRun) stage(p hubstore.ReleasePlan, q hubstore.ReleaseQualification) (hubstore.ReleaseQualification, bool) {
	if r.pol.StagingAdapter == "" || r.m.Deploy == nil {
		why := "no staging adapter is configured"
		if r.pol.StagingAdapter != "" {
			why = "no deploy runner is configured"
		}
		r.wake(WakeReleaseStagingBlocked, supervisorflows.WakeEscalate, p.PlanID,
			fmt.Sprintf("Release plan %s requires Ring 0b staging of %s but %s", p.PlanID, shortSHA(q.HeadSHA), why), q.HeadSHA,
			map[string]any{
				"plan_id":                           p.PlanID,
				"head_sha":                          q.HeadSHA,
				"rc_tag":                            q.RCTag,
				supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
				supervisorflows.FactRecommendation:  "Configure a Ring 0b staging adapter and deploy runner for this repository, or waive the RC qualification as an admin.",
			})
		return q, true
	}
	promo := hubstore.ReleasePromotion{
		PromoID: releasePromoID(p.HubRepoID, p.PlanID, q.HeadSHA, hubstore.ReleaseRing0Staging), HubRepoID: p.HubRepoID,
		PlanID: p.PlanID, ReleaseTag: cmp.Or(q.RCTag, p.RCTag, shortSHA(q.HeadSHA)), Component: p.Component,
		CommitSHA: q.HeadSHA, Ring: hubstore.ReleaseRing0Staging, Status: hubstore.ReleasePromoDeploying,
	}
	promo, _ = r.putPromo(promo, promoFacts{}, releaseplan.EventPromoOpen, releaseplan.EventPromoStaged)
	res, err := r.m.Deploy.RunStaging(r.ctx, StagingRequest{
		Adapter: r.pol.StagingAdapter, HubRepoID: p.HubRepoID, PlanID: p.PlanID, RCTag: q.RCTag, HeadSHA: q.HeadSHA,
		Approved: r.planApprovedByPerson(p),
	})
	if errors.Is(err, hubdeploy.ErrDeployHold) || errors.Is(err, hubdeploy.ErrApprovalRequired) {
		// The executor refused before running anything: staging did not
		// fail, so the qualification stays open and a person is woken.
		why := scrubError(err)
		promo.Status, promo.FailureReason = hubstore.ReleasePromoPending, why
		r.putPromo(promo, promoFacts{}, releaseplan.EventPromoStaged)
		r.wake(WakeReleaseStagingBlocked, supervisorflows.WakeEscalate, p.PlanID,
			fmt.Sprintf("Release plan %s requires Ring 0b staging of %s but the deploy was refused: %s", p.PlanID, shortSHA(q.HeadSHA), why), q.HeadSHA,
			map[string]any{
				"plan_id":                           p.PlanID,
				"head_sha":                          q.HeadSHA,
				"rc_tag":                            q.RCTag,
				"reason":                            why,
				supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
				supervisorflows.FactRecommendation:  "Lift deploy_hold or approve the Ring 0b staging deploy so qualification can proceed, or waive the RC qualification as an admin.",
			})
		return q, true
	}
	done := r.now
	promo.CompletedAt = &done
	if err == nil && res.OK() {
		q.StagingStatus = hubstore.ReleaseCheckPassed
		promo.Status = hubstore.ReleasePromoHealthy
		r.audit(AuditActionReleasePlanStaging, p.PlanID, hubstore.AuditOK, "staged "+shortSHA(q.HeadSHA)+" with "+r.pol.StagingAdapter,
			map[string]any{"adapter": r.pol.StagingAdapter, "head_sha": q.HeadSHA, "rc_tag": q.RCTag})
	} else {
		why := "staging adapter " + r.pol.StagingAdapter + " failed"
		if err != nil {
			why += ": " + scrubError(err)
		}
		q.StagingStatus, q.Status = hubstore.ReleaseCheckFailed, hubstore.ReleaseQualFailed
		if q.CompletedAt == nil {
			q.CompletedAt = &done
		}
		promo.Status, promo.FailureReason = hubstore.ReleasePromoFrozen, why
		r.audit(AuditActionReleasePlanStaging, p.PlanID, hubstore.AuditFailed, why,
			map[string]any{"adapter": r.pol.StagingAdapter, "head_sha": q.HeadSHA, "rc_tag": q.RCTag})
	}
	r.putPromo(promo, promoFacts{}, releaseplan.EventPromoStaged)
	return r.putQual(q)
}

// planApprovedByPerson reports whether a person approved the plan's
// release-plan-approve card: the Ring 0b deploy then counts as approved.
func (r *plRun) planApprovedByPerson(p hubstore.ReleasePlan) bool {
	if p.PlanApprovalID == "" {
		return false
	}
	card, err := r.m.Store.GetApproval(r.ctx, p.PlanApprovalID)
	return err == nil && card.Status == hubstore.ApprovalApproved && card.DecidedBy != "" && card.DecidedBy != r.m.actor()
}

// qualified moves a plan whose RC passed (or was waived) on to promotion: a
// promote-approval plan raises its release-promote card for the exact head,
// any other plan starts promoting.
func (r *plRun) qualified(p, next hubstore.ReleasePlan, q hubstore.ReleaseQualification) {
	if !releaseplan.AttestationSatisfied(qualOf(q), q.HeadSHA) || !stagingSatisfied(p, q) {
		if r.owner != nil && r.stagingDue(p, q) {
			if p.State == hubstore.ReleasePlanActive || next.RCHeadSHA != p.RCHeadSHA {
				next.State = hubstore.ReleasePlanQualifying
			}
			r.recordWaitingOnOwner(p, next, releaseplan.EventQualificationRunning)
			return
		}
		if p.State == hubstore.ReleasePlanActive || next.RCHeadSHA != p.RCHeadSHA {
			next.State = hubstore.ReleasePlanQualifying
			r.transition(p, next, releaseplan.EventQualificationRunning, "RC "+shortSHA(q.HeadSHA)+" awaiting staging")
		}
		return
	}
	if !p.RequiresPromoteApproval {
		if r.owner != nil {
			if p.State == hubstore.ReleasePlanActive || next.RCHeadSHA != p.RCHeadSHA {
				next.State = hubstore.ReleasePlanQualifying
			}
			r.recordWaitingOnOwner(p, next, releaseplan.EventQualificationRunning)
			return
		}
		next.State = hubstore.ReleasePlanPromoting
		r.transition(p, next, releaseplan.EventAutoPromote, "RC "+shortSHA(q.HeadSHA)+" qualified")
		return
	}
	if r.m.controlled(r.repo) {
		auth, err := r.m.Control.PromoteCarried(r.ctx, r.repo, p.PlanID, q.HeadSHA)
		if err != nil {
			r.fail("plan %s: reading the carried promote approval: %w", p.PlanID, err)
			return
		}
		if auth.Authorized {
			if r.owner != nil {
				r.recordWaitingOnOwner(p, next, releaseplan.EventQualificationRunning)
				return
			}
			msg := "RC " + shortSHA(q.HeadSHA) + " qualified; the release run's promote approval carried over"
			if auth.SingleGate {
				if pending, lerr := r.m.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
					HubRepoID: p.HubRepoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
				}); lerr == nil {
					for _, a := range pending {
						if a.TargetRef != p.PlanID {
							continue
						}
						if werr := r.m.Store.WithdrawApproval(r.ctx, a.ApprovalID, r.m.actor(), "authorized by single_gate plan approval", r.now); werr == nil {
							r.approvalsChanged = true
						}
					}
				}
				next.PromoteApprovalID = ""
				msg = "RC " + shortSHA(q.HeadSHA) + " qualified; authorized by single_gate plan approval " + auth.PlanApprovalID
			}
			next.State = hubstore.ReleasePlanPromoting
			if r.transition(p, next, releaseplan.EventCarryPromote, msg) && auth.SingleGate {
				r.audit(AuditActionReleasePlanAutoApproved, p.PlanID, hubstore.AuditOK, msg, map[string]any{
					"approval_mode":     ReleaseApprovalModeSingleGate,
					"auto_approved":     true,
					"gate":              releaseplan.PromoteKind,
					"grant_approval_id": auth.PlanApprovalID,
					"approved_by":       auth.ApprovedBy,
					"head_sha":          q.HeadSHA,
				})
				cmp.Or(r.m.Log, slog.Default()).Info("single-gate release promotion auto-approved",
					"repo", r.repo.HubRepoID, "plan_id", p.PlanID,
					"grant_approval_id", auth.PlanApprovalID, "approved_by", auth.ApprovedBy, "head_sha", q.HeadSHA)
			}
			return
		}
	}
	id := releaseplan.PromoteApprovalID(p.HubRepoID, p.PlanID, q.HeadSHA)
	card, ok := r.ensurePromoteCard(p, q, id)
	if !ok {
		return
	}
	next.PromoteApprovalID = id
	switch card.Status {
	case hubstore.ApprovalApproved:
		if p.State != hubstore.ReleasePlanAwaitingPromotionApproval || !strings.EqualFold(p.RCHeadSHA, q.HeadSHA) {
			// The approved card is applied only to a plan awaiting it at
			// exactly the card's head; record the awaiting state first.
			next.State = hubstore.ReleasePlanAwaitingPromotionApproval
			r.transition(p, next, releaseplan.EventQualificationPassed, "RC "+shortSHA(q.HeadSHA)+" qualified; promotion approval recorded")
			return
		}
		next.State = hubstore.ReleasePlanPromoting
		r.transitionDecided(p, next, releaseplan.EventApprovePromote, card, "release-promote approved by "+card.DecidedBy)
	case hubstore.ApprovalRejected:
		next.State = hubstore.ReleasePlanNeedsHuman
		if p.State != next.State || p.PromoteApprovalID != id {
			r.transitionDecided(p, next, releaseplan.EventRejectPromote, card, "release-promote rejected by "+card.DecidedBy)
		}
	default:
		next.State = hubstore.ReleasePlanAwaitingPromotionApproval
		if p.State != next.State || p.PromoteApprovalID != id || p.RCHeadSHA != next.RCHeadSHA {
			r.transition(p, next, releaseplan.EventQualificationPassed, "RC "+shortSHA(q.HeadSHA)+" qualified; promotion approval requested")
		}
	}
}

// ensurePromoteCard opens (or reads) the plan's release-promote card at q's
// head and withdraws the plan's pending cards for any other head.
func (r *plRun) ensurePromoteCard(p hubstore.ReleasePlan, q hubstore.ReleaseQualification, id string) (hubstore.Approval, bool) {
	pending, err := r.m.Store.ListApprovals(r.ctx, hubstore.ApprovalFilter{
		HubRepoID: p.HubRepoID, Kind: releaseplan.PromoteKind, Status: hubstore.ApprovalPending,
	})
	if err != nil {
		r.fail("plan %s: listing promote cards: %w", p.PlanID, err)
		return hubstore.Approval{}, false
	}
	for _, a := range pending {
		if a.TargetRef != p.PlanID || a.ApprovalID == id {
			continue
		}
		err := r.m.Store.WithdrawApproval(r.ctx, a.ApprovalID, r.m.actor(), "the RC head moved to "+shortSHA(q.HeadSHA), r.now)
		switch {
		case err == nil:
			r.approvalsChanged = true
		case errors.Is(err, hubstore.ErrApprovalNotPending):
		default:
			r.fail("plan %s: withdrawing %s: %w", p.PlanID, a.ApprovalID, err)
		}
	}
	details, err := json.Marshal(releaseplan.PromoteApprovalDetails{
		Repo: p.HubRepoID, PlanID: p.PlanID, HeadSHA: q.HeadSHA, TrainKind: p.TrainKind, RCTag: q.RCTag,
		Component: p.Component, TargetVersion: p.TargetVersion,
	})
	if err != nil {
		r.fail("plan %s: marshaling promote details: %w", p.PlanID, err)
		return hubstore.Approval{}, false
	}
	card, err := r.m.Store.PutApproval(r.ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: p.HubRepoID, Kind: releaseplan.PromoteKind, TargetRef: p.PlanID,
		Summary: supervisorflows.Scrub(fmt.Sprintf("Promote release plan %s at %s (%s)", p.PlanID, shortSHA(q.HeadSHA),
			cmp.Or(q.RCTag, p.TargetVersion)), 400),
		DetailsJSON: string(details), CreatedAt: r.now,
	})
	switch {
	case err == nil:
		r.approvalsChanged = true
		return card, true
	case errors.Is(err, hubstore.ErrApprovalExists):
		card, err = r.m.Store.GetApproval(r.ctx, id)
		if err != nil {
			r.fail("plan %s: reading promote card: %w", p.PlanID, err)
			return hubstore.Approval{}, false
		}
		return card, true
	default:
		r.fail("plan %s: opening promote card: %w", p.PlanID, err)
		return hubstore.Approval{}, false
	}
}

func qualOf(q hubstore.ReleaseQualification) releaseplan.Qualification {
	return releaseplan.Qualification{HeadSHA: q.HeadSHA, Status: q.Status, WaiverRole: q.WaiverRole, WaiverReason: q.WaiverReason}
}

// rcFailed counts a failed RC qualification once: it files the repro-first
// bug bead, then returns the plan to active for the fix, or, when the cycle
// was the last allowed one, escalates it needs_human.
func (r *plRun) rcFailed(p, next hubstore.ReleasePlan, q hubstore.ReleaseQualification) {
	// A counted failure leaves the plan active or needs_human on q's head; a
	// plan still qualifying (or awaiting promotion) on that head has not
	// counted it, whatever q's cycle number says.
	stillQualifying := p.State == hubstore.ReleasePlanQualifying || p.State == hubstore.ReleasePlanAwaitingPromotionApproval
	if strings.EqualFold(q.HeadSHA, p.RCHeadSHA) && p.RCCyclesUsed >= q.Cycle && !stillQualifying {
		return // this failure is already counted
	}
	maxCycles := r.pol.maxCycles(p.MaxRCCycles)
	next.RCCyclesUsed = max(p.RCCyclesUsed+1, q.Cycle)
	next.MaxRCCycles = maxCycles
	// With release control the run's attempts replace the cycle cap: the
	// release run counts this failure and decides when a person must.
	exhausted := next.RCCyclesUsed >= maxCycles && !r.m.controlled(r.repo)
	bead, ok := r.fileRCBead(p, q)
	if !ok {
		return
	}
	next.State = hubstore.ReleasePlanActive
	event := releaseplan.EventQualificationFailed
	why := fmt.Sprintf("RC %s failed cycle %d/%d", shortSHA(q.HeadSHA), next.RCCyclesUsed, maxCycles)
	if exhausted {
		next.State = hubstore.ReleasePlanNeedsHuman
		event = releaseplan.EventQualificationExhausted
		why += "; RC cycles exhausted"
	}
	if !r.transition(p, next, event, why) {
		return
	}
	r.audit(AuditActionReleaseQualFailed, q.QualID, hubstore.AuditFailed, why,
		map[string]any{"plan_id": p.PlanID, "head_sha": q.HeadSHA, "cycle": q.Cycle, "bead": bead})
	facts := map[string]any{
		"plan_id": p.PlanID, "qual_id": q.QualID, "head_sha": q.HeadSHA, "rc_tag": q.RCTag, "cycle": q.Cycle,
		"rc_cycles_used": next.RCCyclesUsed, "max_rc_cycles": maxCycles, "bead": bead,
		"layer1": q.Layer1Status, "layer2": q.Layer2Status, "staging": q.StagingStatus,
	}
	if exhausted {
		facts[supervisorflows.FactSuggestedAction] = supervisorflows.OwnerDecisionAction
		facts[supervisorflows.FactRecommendation] = "Inspect the failed RC qualification and fix main so a new RC qualifies, or waive the RC qualification as an admin."
		r.wake(WakeRCQualificationExhausted, supervisorflows.WakeEscalate, p.PlanID,
			fmt.Sprintf("Release plan %s RC %s failed its last allowed cycle (%d/%d); the plan needs a human", p.PlanID,
				shortSHA(q.HeadSHA), next.RCCyclesUsed, maxCycles), q.HeadSHA, facts)
		return
	}
	if bead == "" {
		r.wake(WakeRCQualificationFailed, supervisorflows.WakeActionable, p.PlanID,
			fmt.Sprintf("Release plan %s RC %s failed cycle %d/%d and no repro-first bug bead was filed", p.PlanID,
				shortSHA(q.HeadSHA), next.RCCyclesUsed, maxCycles), q.HeadSHA, facts)
	}
}

// fileRCBead files (idempotently) the repro-first bug bead of a failed RC,
// records it on the qualification and drains it; "" when none was filed.
func (r *plRun) fileRCBead(p hubstore.ReleasePlan, q hubstore.ReleaseQualification) (string, bool) {
	if r.m.Beads == nil {
		return "", true
	}
	fp := releaseFingerprint("rc", p.HubRepoID, p.PlanID, strings.ToLower(q.HeadSHA), fmt.Sprint(q.Cycle))
	meta, _ := json.Marshal(map[string]any{
		"release_qualification": map[string]any{
			"plan_id": p.PlanID, "qual_id": q.QualID, "head_sha": q.HeadSHA, "rc_tag": q.RCTag, "cycle": q.Cycle,
		},
	})
	desc := fmt.Sprintf(`RC qualification of release plan %s failed at %s (RC %s, cycle %d).

Layer 1: %s, Layer 2: %s, staging: %s, golden Tier A: %s, golden Tier B: %s.

Reproduce first: write a deterministic failing test of the regression before any production edit, then fix it on main so the next RC can qualify. On resolution scaffold a golden regression entry with lotan release golden scaffold.`,
		p.PlanID, q.HeadSHA, cmp.Or(q.RCTag, "(untagged)"), q.Cycle,
		q.Layer1Status, q.Layer2Status, q.StagingStatus, q.GoldenTierAStatus, q.GoldenTierBStatus)
	id, err := r.m.Beads.FileDefectBead(r.ctx, r.target(), supervisorflows.DefectBeadSpec{
		Title:       supervisorflows.Scrub(fmt.Sprintf("RC regression: %s failed qualification at %s", cmp.Or(q.RCTag, p.PlanID), shortSHA(q.HeadSHA)), 200),
		Description: desc, Type: "bug", Priority: 1,
		Labels:   []string{labelRCRegression, labelReproRequired, defects.FingerprintLabel(fp)},
		CausedBy: planEpics(p), Metadata: meta,
	})
	if err != nil {
		r.fail("plan %s: filing the RC bug bead: %w", p.PlanID, err)
		return "", true
	}
	var filed []string
	_ = json.Unmarshal([]byte(q.FiledBeadsJSON), &filed)
	if !slices.Contains(filed, id) {
		filed = append(filed, id)
		raw, _ := json.Marshal(filed)
		q.FiledBeadsJSON = string(raw)
		if _, ok := r.putQual(q); !ok {
			return "", false
		}
	}
	r.drain(id, "release pipeline: RC regression of "+p.PlanID)
	return id, true
}

func (r *plRun) target() supervisorflows.DefectsTarget {
	return supervisorflows.DefectsTarget{RepoID: r.repo.HubRepoID, ClientID: hubClientPrefix + r.repo.HubRepoID}
}

// drain admits bead into the repository's scheduler; false when it could not.
func (r *plRun) drain(bead, reason string) bool {
	if r.m.Relay == nil || bead == "" {
		return false
	}
	if err := r.m.Relay.DrainAdd(r.ctx, hubClientPrefix+r.repo.HubRepoID, bead, supervisorflows.Scrub(reason, 256)); err != nil {
		r.fail("draining %s: %w", bead, err)
		return false
	}
	return true
}

// planEpics are the plan items that are bead ids (the epics it releases).
func planEpics(p hubstore.ReleasePlan) []string {
	var items []string
	_ = json.Unmarshal([]byte(p.ItemsJSON), &items)
	var out []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if beads.ValidID(it) && !slices.Contains(out, it) {
			out = append(out, it)
		}
	}
	return out
}

// releaseFingerprint is a stable 16-hex defect fingerprint of parts.
func releaseFingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

// releasePromoID is the deterministic promo_id of a plan's ring at a commit.
func releasePromoID(repo, planID, sha, ring string) string {
	return "relpromo-" + releaseFingerprint(repo, planID, strings.ToLower(sha), ring)
}

// ---- promotion and soak ----

// promoting waits for the ReleasePRManager to release the qualified head,
// then opens the Ring 1 production soak (and a pending Ring 2).
func (r *plRun) promoting(p hubstore.ReleasePlan) {
	if p.RCHeadSHA == "" {
		return
	}
	rows, err := r.m.Store.ListReleasePRs(r.ctx, hubstore.ReleasePRFilter{HubRepoID: p.HubRepoID, States: []string{hubstore.ReleasePRReleased}})
	if err != nil {
		r.fail("plan %s: listing release PRs: %w", p.PlanID, err)
		return
	}
	matchedHead := p.RCHeadSHA
	row, viaBase, found := r.matchReleasePR(p.PlanID, rows, p.Component, p.RCHeadSHA)
	if !found && !p.RequiresPromoteApproval && p.PromoteApprovalID == "" {
		if q, ok := r.latestQual(p); ok && q.HeadSHA != "" && !strings.EqualFold(q.HeadSHA, p.RCHeadSHA) &&
			releaseplan.AttestationSatisfied(qualOf(q), q.HeadSHA) && stagingSatisfied(p, q) {
			if qRow, qViaBase, qFound := r.matchReleasePR(p.PlanID, rows, p.Component, q.HeadSHA); qFound {
				row, viaBase, found, matchedHead = qRow, qViaBase, true, q.HeadSHA
			}
		}
	}
	if !found {
		return
	}
	commit := cmp.Or(row.MergeSHA, row.HeadSHA)
	tag := cmp.Or(row.Version, p.TargetVersion)
	if tag != "" && !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	tag = cmp.Or(tag, shortSHA(commit))
	ring1 := hubstore.ReleasePromotion{
		PromoID: releasePromoID(p.HubRepoID, p.PlanID, commit, hubstore.ReleaseRing1ProdSoak), HubRepoID: p.HubRepoID,
		PlanID: p.PlanID, ReleaseTag: tag, Component: p.Component, CommitSHA: commit,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
	}
	if epics := planEpics(p); len(epics) > 0 {
		ring1.OriginEpic = epics[0]
	}
	ring1.SoakID = r.prodSoakID()
	if _, ok := r.putPromo(ring1, promoFacts{}, releaseplan.EventPromoOpen, releaseplan.EventPromoRecord); !ok {
		return
	}
	r.putPromo(hubstore.ReleasePromotion{
		PromoID: releasePromoID(p.HubRepoID, p.PlanID, commit, hubstore.ReleaseRing2Fleet), HubRepoID: p.HubRepoID,
		PlanID: p.PlanID, ReleaseTag: tag, Component: p.Component, CommitSHA: commit,
		Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending,
	}, promoFacts{}, releaseplan.EventPromoOpen, releaseplan.EventPromoRecord)
	next := p
	if viaBase {
		next.RCHeadSHA = matchedHead
	} else {
		next.RCHeadSHA = row.HeadSHA
	}
	next.State = hubstore.ReleasePlanSoaking
	r.transition(p, next, releaseplan.EventReleased, "released "+tag+"; Ring 1 soak open")
}

// matchReleasePR finds the release PR matching head directly (row.HeadSHA) or,
// failing that, via a forge-verified base commit (row.BaseSHA) whose PR diff
// touches only the version manifest and changelog. Forge errors fail closed.
func (r *plRun) matchReleasePR(planID string, rows []hubstore.ReleasePR, component, head string) (hubstore.ReleasePR, bool, bool) {
	if i := slices.IndexFunc(rows, func(row hubstore.ReleasePR) bool {
		return strings.EqualFold(row.HeadSHA, head) && (component == "" || row.Component == component)
	}); i >= 0 {
		return rows[i], false, true
	}
	if r.m.Forge == nil {
		return hubstore.ReleasePR{}, false, false
	}
	for _, row := range rows {
		if !strings.EqualFold(row.BaseSHA, head) || (component != "" && row.Component != component) {
			continue
		}
		ok, _, err := hubserver.VerifyReleasePRBaseCommit(r.ctx, r.m.Forge, r.repo, row.PRNumber, cmp.Or(component, row.Component), row.BaseRef, row.BaseSHA, false)
		if err != nil {
			r.fail("plan %s: verifying release PR #%d base commit: %w", planID, row.PRNumber, err)
			return hubstore.ReleasePR{}, false, false
		}
		if ok {
			return row, true, true
		}
	}
	return hubstore.ReleasePR{}, false, false
}

// prodSoakID is the repository's active lgw5 deploy soak of the prod soak
// adapter, or "".
func (r *plRun) prodSoakID() string {
	if r.pol.ProdSoakAdapter == "" {
		return ""
	}
	soak, ok, err := r.m.Store.ActiveDeploySoak(r.ctx, r.repo.HubRepoID)
	if err != nil {
		r.fail("reading the active deploy soak: %w", err)
		return ""
	}
	if !ok || soak.Adapter != r.pol.ProdSoakAdapter {
		return ""
	}
	return soak.SoakID
}

// ring1 is the plan's Ring 1 promotion row.
func (r *plRun) ring1(planID string) (hubstore.ReleasePromotion, bool) {
	rows, err := r.m.Store.ListReleasePromotions(r.ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: planID, Ring: hubstore.ReleaseRing1ProdSoak,
	})
	if err != nil {
		r.fail("plan %s: listing promotions: %w", planID, err)
		return hubstore.ReleasePromotion{}, false
	}
	if len(rows) == 0 {
		return hubstore.ReleasePromotion{}, false
	}
	return rows[0], true
}

// soaking follows the plan's Ring 1 soak through its linked lgw5 deploy
// soak: healthy releases the plan, a rollback by lgw5 is a soak failure.
func (r *plRun) soaking(p hubstore.ReleasePlan) {
	if r.m.controlled(r.repo) {
		return // the release controller measures the soak and records it
	}
	promo, ok := r.ring1(p.PlanID)
	if !ok {
		return
	}
	switch promo.Status {
	case hubstore.ReleasePromoHealthy:
		r.soakHealthy(p, promo)
		return
	case hubstore.ReleasePromoSoaking:
	default:
		return
	}
	if promo.SoakID == "" {
		if id := r.prodSoakID(); id != "" {
			promo.SoakID = id
			promo, _ = r.putPromo(promo, promoFacts{}, releaseplan.EventPromoRecord)
		}
		return
	}
	soak, err := r.m.Store.GetDeploySoak(r.ctx, promo.SoakID)
	if err != nil {
		r.fail("promotion %s: reading soak %s: %w", promo.PromoID, promo.SoakID, err)
		return
	}
	switch soak.Status {
	case string(defects.SoakHealthy):
		r.soakHealthy(p, promo)
	case string(defects.SoakRolledBack), string(defects.SoakRollbackFailed):
		r.soakFailed(promo, cmp.Or(soak.RollbackReason, "deploy soak "+soak.SoakID+" "+soak.Status))
	}
}

// soakHealthy records Ring 1 healthy, opens Ring 2 and releases the plan.
// While an admin owns the release, hub-initiated Ring 2 promotion is skipped
// and the plan records the waiting reason.
func (r *plRun) soakHealthy(p hubstore.ReleasePlan, promo hubstore.ReleasePromotion) {
	if r.owner != nil {
		r.recordWaitingOnOwner(p, p, releaseplan.EventRecordWaiting)
		return
	}
	// Only the current Ring 1 promotion opens Ring 2 and releases its plan,
	// including one already recorded healthy: a superseded promotion never
	// rolls an old tag out to the fleet.
	current, cerr := r.isCurrentRing1(promo)
	if cerr != nil {
		r.fail("checking current Ring 1 promotion: %w", cerr)
		return
	}
	if promo.Status == hubstore.ReleasePromoHealthy && !current {
		return
	}
	if promo.Status != hubstore.ReleasePromoHealthy {
		done := r.now
		promo.Status, promo.CompletedAt = hubstore.ReleasePromoHealthy, &done
		if _, ok := r.putPromo(promo, promoFacts{current: current}, releaseplan.EventPromoHealthy); !ok {
			return
		}
		r.audit(AuditActionReleasePromoSoak, promo.PromoID, hubstore.AuditOK, "Ring 1 soak of "+promo.ReleaseTag+" healthy",
			map[string]any{"plan_id": p.PlanID, "release_tag": promo.ReleaseTag, "soak_id": promo.SoakID})
	}
	rows, err := r.m.Store.ListReleasePromotions(r.ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: r.repo.HubRepoID, PlanID: p.PlanID, Ring: hubstore.ReleaseRing2Fleet, Status: hubstore.ReleasePromoPending,
	})
	if err != nil {
		r.fail("plan %s: listing Ring 2: %w", p.PlanID, err)
		return
	}
	for _, ring2 := range rows {
		ring2.Status = hubstore.ReleasePromoDeploying // open for the fleet rollout
		r.putPromo(ring2, promoFacts{}, releaseplan.EventPromoFleet)
	}
	if p.State != hubstore.ReleasePlanSoaking {
		return
	}
	next := p
	next.State = hubstore.ReleasePlanReleased
	r.transition(p, next, releaseplan.EventSoakHealthy, "Ring 1 soak of "+promo.ReleaseTag+" healthy; Ring 2 open")
}

// ErrSoakControlled refuses a soak result for a repository whose release
// runs under release control: only the controller's own measurement passes
// a soak, and a soak is failed through its release run.
var ErrSoakControlled = errors.New("release pipeline: the release controller measures this repository's soak")

// recordControlledSoak records the release controller's soak verdict on
// plan planID: healthy opens Ring 2 and releases the plan (a plan with no
// Ring 1 promotion, such as a continuous-gitops plan, is released directly);
// failed records the plan's Ring 1 promotion as frozen with reason.
func (m *ReleasePipelineManager) recordControlledSoak(ctx context.Context, repo hubstore.Repo, planID string, healthy bool, reason string) error {
	if m == nil || m.Store == nil {
		return nil
	}
	r := m.newRun(repo, m.policy(repo))
	r.ctx = ctx
	defer r.notify()
	if err := r.loadOwner(); err != nil {
		return err
	}
	p, err := m.planOf(ctx, repo, planID)
	if err != nil {
		return err
	}
	if healthy && (p.State == hubstore.ReleasePlanFrozen || p.State == hubstore.ReleasePlanCancelled) {
		return fmt.Errorf("release plan %s is %s", p.PlanID, p.State)
	}
	promo, ok := r.ring1(planID)
	switch {
	case healthy && ok:
		owner := r.owner
		r.owner = nil // the soak verdict is a recorded fact, not new work
		r.soakHealthy(p, promo)
		r.owner = owner
	case healthy && (p.State == hubstore.ReleasePlanPromoting || p.State == hubstore.ReleasePlanSoaking):
		next := p
		next.State = hubstore.ReleasePlanReleased
		r.transition(p, next, releaseplan.EventSoakHealthy, "the release controller's soak passed")
	case !healthy && ok && promo.Status != hubstore.ReleasePromoFrozen:
		done := r.now
		promo.Status, promo.CompletedAt, promo.FailureReason = hubstore.ReleasePromoFrozen, &done, supervisorflows.Scrub(reason, 512)
		r.putPromo(promo, promoFacts{}, releaseplan.EventPromoSoakFailed)
	}
	return errors.Join(r.errs...)
}

// SoakFailureOutcome is what HandleSoakFailure did.
type SoakFailureOutcome struct {
	// PromoID is the failed Ring 1 promotion.
	PromoID string
	// Status is the promotion's final status: rolled_back, or
	// rollback_failed when no rollback left a verified runtime.
	Status string
	// FrozenPlans is how many queued plans were frozen.
	FrozenPlans int
	// FixBeadID is the drained repro-first fix bead; "" when none was filed.
	FixBeadID string
	// Drained reports whether the fix bead was admitted to the scheduler.
	Drained bool
	// AlreadyHandled is set when the promotion's failure was handled before.
	AlreadyHandled bool
}

// HandleSoakFailure handles a failed Ring 1 production soak of promoID: it
// sets release_hold and patch-only and freezes the repository's queued plans
// first (fail closed), rolls the release back through lgw5 (unless lgw5
// already did), files and drains a repro-first fix bead caused-by the
// originating epic, records the promotion, audits release_promo.soak_failed
// and raises the urgent release-soak-freeze wake. It is idempotent: a
// promotion already rolled back (or rollback_failed) with its fix bead filed
// is not handled twice; an interrupted run resumes where it stopped.
func (m *ReleasePipelineManager) HandleSoakFailure(ctx context.Context, hubRepoID, promoID, reason string) (SoakFailureOutcome, []supervisorflows.WakeException, error) {
	r, promo, err := m.soakRun(ctx, hubRepoID, promoID)
	if err != nil {
		return SoakFailureOutcome{PromoID: promoID}, nil, err
	}
	if m.controlled(r.repo) {
		return SoakFailureOutcome{PromoID: promoID}, nil, ErrSoakControlled
	}
	out := r.soakFailed(promo, reason)
	r.notify()
	return out, r.wakes, errors.Join(r.errs...)
}

// HandleSoakHealthy records a healthy Ring 1 soak of promoID: Ring 2 opens
// and the plan is released. While an admin owns the release, Ring 2 promotion
// is skipped and the plan records the waiting reason. A promotion already
// rolled back, rollback_failed or frozen is refused unchanged: a late healthy
// report cannot undo a failure.
func (m *ReleasePipelineManager) HandleSoakHealthy(ctx context.Context, hubRepoID, promoID string) ([]supervisorflows.WakeException, error) {
	r, promo, err := m.soakRun(ctx, hubRepoID, promoID)
	if err != nil {
		return nil, err
	}
	if m.controlled(r.repo) {
		return nil, ErrSoakControlled
	}
	switch promo.Status {
	case hubstore.ReleasePromoRolledBack, hubstore.ReleasePromoRollbackFailed, hubstore.ReleasePromoFrozen:
		return nil, fmt.Errorf("release pipeline: promotion %q is %s; a healthy soak report cannot release it", promoID, promo.Status)
	}
	if err := r.loadOwner(); err != nil {
		return nil, fmt.Errorf("release pipeline: %w", err)
	}
	p, err := m.Store.GetReleasePlan(ctx, promo.PlanID)
	if err != nil {
		return nil, fmt.Errorf("release pipeline: plan %s: %w", promo.PlanID, err)
	}
	r.soakHealthy(p, promo)
	r.notify()
	return r.wakes, errors.Join(r.errs...)
}

// soakRun resolves the repository and its Ring 1 promotion for a soak
// result, refusing a disabled repository or a promotion of another
// repository or ring.
func (m *ReleasePipelineManager) soakRun(ctx context.Context, hubRepoID, promoID string) (*plRun, hubstore.ReleasePromotion, error) {
	if m == nil || m.Store == nil {
		return nil, hubstore.ReleasePromotion{}, errors.New("release pipeline: not configured")
	}
	repo, err := resolveRepo(ctx, m.Store, hubRepoID)
	if err != nil {
		return nil, hubstore.ReleasePromotion{}, fmt.Errorf("release pipeline: repository %q: %w", hubRepoID, err)
	}
	pol := m.policy(repo)
	if !pol.Enabled {
		return nil, hubstore.ReleasePromotion{}, fmt.Errorf("release pipeline: not enabled for %s", repo.HubRepoID)
	}
	promo, err := m.Store.GetReleasePromotion(ctx, promoID)
	if err != nil {
		return nil, hubstore.ReleasePromotion{}, fmt.Errorf("release pipeline: promotion %q: %w", promoID, err)
	}
	if promo.HubRepoID != repo.HubRepoID || promo.Ring != hubstore.ReleaseRing1ProdSoak {
		return nil, hubstore.ReleasePromotion{}, fmt.Errorf("release pipeline: promotion %q is not a Ring 1 soak of %s", promoID, repo.HubRepoID)
	}
	r := m.newRun(repo, pol)
	r.ctx = ctx
	return r, promo, nil
}

// isCurrentRing1 reports whether promo is the current Ring 1 promotion of its
// repository and component (see hubserver.IsCurrentRing1).
func (r *plRun) isCurrentRing1(promo hubstore.ReleasePromotion) (bool, error) {
	return hubserver.IsCurrentRing1(r.ctx, r.m.Store, promo)
}

func (r *plRun) soakFailed(promo hubstore.ReleasePromotion, reason string) SoakFailureOutcome {
	out := SoakFailureOutcome{PromoID: promo.PromoID, Status: promo.Status, FixBeadID: promo.FixBeadID}
	alreadyFailed := promo.Status == hubstore.ReleasePromoRolledBack ||
		promo.Status == hubstore.ReleasePromoRollbackFailed ||
		(promo.Status == hubstore.ReleasePromoFrozen && promo.FailureReason != "")
	if alreadyFailed && (promo.FixBeadID != "" || !r.pol.AutoFileFixBead) {
		out.AlreadyHandled = true
		return out
	}
	reason = supervisorflows.Scrub(cmp.Or(strings.TrimSpace(reason), "soak failed"), 512)
	holdReason := fmt.Sprintf("soak failure on %s: %s", promo.ReleaseTag, reason)

	// 0. Decide whether this is the current Ring 1 promotion before anything
	// is frozen: the bulk freeze below moves other plans, which must not
	// change the answer.
	eligibleStatus := promo.Status == hubstore.ReleasePromoSoaking || promo.Status == hubstore.ReleasePromoDeploying
	current := false
	if !alreadyFailed && eligibleStatus {
		var cerr error
		current, cerr = r.isCurrentRing1(promo)
		if cerr != nil {
			r.fail("checking current Ring 1 promotion: %w", cerr)
		}
	}

	// 1. Fail closed first: hold the train and freeze the queued plans.
	if r.pol.FreezeOnSoakFailure {
		r.holdTrain(holdReason)
		n, err := hubserver.FreezeQueuedPlans(r.ctx, r.m.Store, r.repo.HubRepoID, holdReason, releaseplan.ActorHub, r.now)
		if err != nil {
			r.fail("freezing queued plans: %w", err)
		}
		if n > 0 {
			r.changed = true
		}
		out.FrozenPlans = n
	}

	// 2. Automatic rollback runs only for the current Ring 1 promotion while
	// it is soaking or deploying and its own linked deploy soak is still
	// running. Any other promotion records the failure without changing what
	// is deployed.
	var (
		noSoakID         bool
		rollbackSkipped  bool
		rollbackExecuted bool
	)
	if !alreadyFailed {
		switch {
		case !eligibleStatus || !current:
			promo.Status = hubstore.ReleasePromoFrozen
			rollbackSkipped = true
		case promo.SoakID == "":
			promo.Status = hubstore.ReleasePromoRollbackFailed
			noSoakID = true
		default:
			status, skipped, executed := r.rollback(promo, reason)
			promo.Status = status
			rollbackSkipped = skipped
			rollbackExecuted = executed
		}
		done := r.now
		promo.CompletedAt, promo.FailureReason = &done, reason
		facts := promoFacts{current: current, rollbackRan: promo.Status == hubstore.ReleasePromoRolledBack}
		if p, ok := r.putPromo(promo, facts, releaseplan.EventPromoSoakFailed); ok {
			promo = p
		}
		if r.pol.FreezeOnSoakFailure && rollbackExecuted {
			// lgw5's rollback rewrote the hold reason; restore the freeze's.
			r.holdTrain(holdReason)
		}
	}
	out.Status = promo.Status

	// 3. File and drain the repro-first fix bead.
	if r.pol.AutoFileFixBead && promo.FixBeadID == "" {
		if id := r.fileSoakBead(promo, reason); id != "" {
			promo.FixBeadID = id
			if p, ok := r.putPromo(promo, promoFacts{}, releaseplan.EventPromoRecord); ok {
				promo = p
			}
			out.Drained = r.drain(id, "release pipeline: soak regression of "+promo.ReleaseTag)
		}
	}
	out.FixBeadID = promo.FixBeadID

	// 4. Audit and wake.
	r.audit(AuditActionReleasePromoSoakFail, promo.PromoID, hubstore.AuditFailed, holdReason, map[string]any{
		"plan_id": promo.PlanID, "release_tag": promo.ReleaseTag, "status": promo.Status, "soak_id": promo.SoakID,
		"frozen_plans": out.FrozenPlans, "fix_bead": promo.FixBeadID, "origin_epic": promo.OriginEpic,
	})
	summary := fmt.Sprintf("Ring 1 soak of %s failed (%s): rolled back, release_hold and patch-only set, %d queued plan(s) frozen", promo.ReleaseTag, reason, out.FrozenPlans)
	switch {
	case noSoakID:
		summary = fmt.Sprintf("Ring 1 soak of %s failed (%s) with no linked deploy soak id: no automatic rollback ran, holds stay set, %d queued plan(s) frozen; needs a human", promo.ReleaseTag, reason, out.FrozenPlans)
	case rollbackSkipped || promo.Status == hubstore.ReleasePromoFrozen:
		summary = fmt.Sprintf("Soak failure reported for non-active Ring 1 promotion %s (%s): no automatic rollback ran (nothing deployed changed); release_hold and patch-only set, %d queued plan(s) frozen; needs a human (use POST /rollback if a rollback is wanted)", promo.ReleaseTag, reason, out.FrozenPlans)
	case promo.Status == hubstore.ReleasePromoRollbackFailed:
		summary = fmt.Sprintf("Ring 1 soak of %s failed (%s) and the rollback did not leave a verified runtime; holds stay set, %d queued plan(s) frozen; needs a human", promo.ReleaseTag, reason, out.FrozenPlans)
	}
	if promo.FixBeadID != "" {
		summary += "; fix bead " + promo.FixBeadID
	}
	r.wake(WakeReleaseSoakFreeze, supervisorflows.WakeEscalate, promo.PromoID, summary, promo.ReleaseTag, map[string]any{
		"promo_id": promo.PromoID, "plan_id": promo.PlanID, "release_tag": promo.ReleaseTag, "commit_sha": promo.CommitSHA,
		"status": promo.Status, "soak_id": promo.SoakID, "frozen_plans": out.FrozenPlans, "fix_bead": promo.FixBeadID,
		"drained": out.Drained, "origin_epic": promo.OriginEpic, "reason": reason,
		// The train is held and its plans frozen: a stuck release that
		// blocks everything behind it, a sev1.
		supervisorflows.FactAtRisk:   []string{supervisorflows.AtRiskRelease},
		supervisorflows.FactBlocking: true,
		supervisorflows.FactImpact:   "the release train of " + promo.ReleaseTag + " is held and its queued plans frozen until a person acts",
	})
	return out
}

// holdTrain sets release_hold and patch-only with reason on the repository's
// release train. While either hold is already set, updated_by stays the
// existing hold's author so a person's hold never reads as the hub's.
func (r *plRun) holdTrain(reason string) {
	rt, err := releaseTrain(r.ctx, r.m.Store, r.repo.HubRepoID)
	if err != nil {
		r.fail("reading the release train: %w", err)
		return
	}
	prevDeployHold, prevReleaseHold := rt.DeployHold, rt.ReleaseHold
	rt.ReleaseHold, rt.Mode = true, hubstore.ModePatchOnly
	rt.HoldReason, rt.UpdatedAt = supervisorflows.Scrub(reason, 1024), r.now
	if !prevDeployHold && !prevReleaseHold {
		rt.UpdatedBy = r.m.actor()
	}
	if err := r.m.Store.UpsertReleaseTrain(r.ctx, rt); err != nil {
		r.fail("setting release_hold: %w", err)
		return
	}
	r.trainChanged = true
}

// rollback rolls promo's own linked lgw5 deploy soak back when that soak is
// still running (soaking or verifying) and returns the promotion's resulting
// status, whether rollback was skipped because the soak is no longer running,
// and whether the rollback runner was invoked. It never falls back to another
// soak id.
func (r *plRun) rollback(promo hubstore.ReleasePromotion, reason string) (status string, skipped bool, executed bool) {
	soakID := promo.SoakID
	if soakID == "" {
		return hubstore.ReleasePromoRollbackFailed, false, false
	}
	soak, err := r.m.Store.GetDeploySoak(r.ctx, soakID)
	if err != nil {
		r.fail("reading soak %s: %w", soakID, err)
		return hubstore.ReleasePromoRollbackFailed, false, false
	}
	if soak.HubRepoID != r.repo.HubRepoID {
		return hubstore.ReleasePromoRollbackFailed, false, false
	}
	switch soak.Status {
	case string(defects.SoakRolledBack):
		return hubstore.ReleasePromoRolledBack, false, false
	case string(defects.SoakRollbackFailed):
		return hubstore.ReleasePromoRollbackFailed, false, false
	case string(defects.SoakSoaking), string(defects.SoakVerifying):
		// Own deploy soak is still running; proceed with automatic rollback.
	default:
		// Soak already finished (e.g. healthy); do not change what is deployed.
		return hubstore.ReleasePromoFrozen, true, false
	}
	if r.m.Rollback == nil {
		return hubstore.ReleasePromoRollbackFailed, false, false
	}
	rolled, rr, err := r.m.Rollback.Rollback(r.ctx, soak, "release soak failure: "+reason)
	if err != nil {
		r.fail("rolling back soak %s: %w", soakID, err)
	}
	if rr == nil || rr.FailedRollback || rolled.Status == string(defects.SoakRollbackFailed) || !rr.RolledBack {
		return hubstore.ReleasePromoRollbackFailed, false, true
	}
	return hubstore.ReleasePromoRolledBack, false, true
}

// fileSoakBead files the P0 (rollback failed) or P1 repro-first fix bead of a
// soak failure, caused-by the originating epic; "" when none was filed.
func (r *plRun) fileSoakBead(promo hubstore.ReleasePromotion, reason string) string {
	if r.m.Beads == nil {
		return ""
	}
	prio := 1
	if promo.Status == hubstore.ReleasePromoRollbackFailed {
		prio = 0
	}
	var causedBy []string
	if beads.ValidID(promo.OriginEpic) {
		causedBy = []string{promo.OriginEpic}
	}
	fp := releaseFingerprint("soak", promo.HubRepoID, promo.PromoID)
	meta, _ := json.Marshal(map[string]any{
		"release_promotion": map[string]any{
			"promo_id": promo.PromoID, "plan_id": promo.PlanID, "release_tag": promo.ReleaseTag,
			"commit_sha": promo.CommitSHA, "soak_id": promo.SoakID, "origin_epic": promo.OriginEpic,
		},
	})
	desc := fmt.Sprintf(`The Ring 1 production soak of %s (commit %s) failed: %s

The release was rolled back (status %s), release_hold and patch-only are set and the queued release plans are frozen.

Reproduce first: write a deterministic failing test of the regression before any production edit, then land a forward fix on main (main is never reverted). On resolution scaffold a golden regression entry with lotan release golden scaffold.`,
		promo.ReleaseTag, promo.CommitSHA, reason, promo.Status)
	id, err := r.m.Beads.FileDefectBead(r.ctx, r.target(), supervisorflows.DefectBeadSpec{
		Title:       supervisorflows.Scrub("Soak regression: "+promo.ReleaseTag+" failed its production soak", 200),
		Description: desc, Type: "bug", Priority: prio,
		Labels:   []string{labelDefect, labelReproRequired, labelSoakRegression, defects.FingerprintLabel(fp)},
		CausedBy: causedBy, Metadata: meta,
	})
	if err != nil {
		r.fail("filing the soak fix bead: %w", err)
		return ""
	}
	return id
}

// ---- approval callbacks ----

// ApprovalDecided applies a decided release-plan-approve or release-promote
// card: an approved plan becomes active (unless a collision or release hold
// blocks it) and a rejected one is cancelled; an approved promotion of the
// plan's exact qualified head starts promoting, which unblocks the
// ReleasePRManager for that head. Other kinds and disabled repositories are
// ignored. It reports whether a release-promote approval took effect.
func (m *ReleasePipelineManager) ApprovalDecided(ctx context.Context, a hubstore.Approval) (promoted bool, wakes []supervisorflows.WakeException, err error) {
	if a.Kind != releaseplan.PlanApproveKind && a.Kind != releaseplan.PromoteKind {
		return false, nil, nil
	}
	if m == nil || m.Store == nil {
		return false, nil, nil
	}
	repo, err := resolveRepo(ctx, m.Store, a.HubRepoID)
	if err != nil {
		return false, nil, fmt.Errorf("release pipeline: repository %q: %w", a.HubRepoID, err)
	}
	pol := m.policy(repo)
	if !pol.Enabled {
		return false, nil, nil
	}
	card, err := m.Store.GetApproval(ctx, a.ApprovalID)
	if err != nil {
		return false, nil, fmt.Errorf("release pipeline: approval %s: %w", a.ApprovalID, err)
	}
	r := m.newRun(repo, pol)
	r.ctx = ctx
	defer r.notify()
	switch card.Kind {
	case releaseplan.PlanApproveKind:
		d, err := releaseplan.ParsePlanApprovalDetails(card.DetailsJSON)
		if err != nil {
			return false, nil, err
		}
		p, err := m.planOf(ctx, repo, d.PlanID)
		if err != nil {
			return false, nil, err
		}
		if p.State != hubstore.ReleasePlanAwaitingPlanApproval || planApprovalID(p) != card.ApprovalID {
			return false, nil, nil
		}
		r.applyPlanDecision(p, card)
	case releaseplan.PromoteKind:
		d, err := releaseplan.ParsePromoteApprovalDetails(card.DetailsJSON)
		if err != nil {
			return false, nil, err
		}
		p, err := m.planOf(ctx, repo, d.PlanID)
		if err != nil {
			return false, nil, err
		}
		if !strings.EqualFold(p.RCHeadSHA, d.HeadSHA) || card.ApprovalID != releaseplan.PromoteApprovalID(repo.HubRepoID, p.PlanID, d.HeadSHA) {
			return false, nil, nil
		}
		if p.State == hubstore.ReleasePlanPromoting && p.PromoteApprovalID == card.ApprovalID {
			// A tick already applied this approval: it still took effect.
			return card.Status == hubstore.ApprovalApproved, nil, nil
		}
		if p.State != hubstore.ReleasePlanAwaitingPromotionApproval {
			return false, nil, nil
		}
		q, ok := r.latestQual(p)
		if !ok || !strings.EqualFold(q.HeadSHA, d.HeadSHA) {
			return false, r.wakes, errors.Join(r.errs...)
		}
		before := len(r.errs)
		r.qualified(p, p, q)
		live, gerr := m.Store.GetReleasePlan(ctx, p.PlanID)
		promoted = len(r.errs) == before && gerr == nil && live.State == hubstore.ReleasePlanPromoting
	}
	return promoted, r.wakes, errors.Join(r.errs...)
}

// planOf is plan planID of repo.
func (m *ReleasePipelineManager) planOf(ctx context.Context, repo hubstore.Repo, planID string) (hubstore.ReleasePlan, error) {
	p, err := m.Store.GetReleasePlan(ctx, planID)
	if err != nil {
		return hubstore.ReleasePlan{}, fmt.Errorf("release pipeline: plan %s: %w", planID, err)
	}
	if p.HubRepoID != repo.HubRepoID {
		return hubstore.ReleasePlan{}, fmt.Errorf("release pipeline: plan %s is not a plan of %s", planID, repo.HubRepoID)
	}
	return p, nil
}

// ---- attestation gate ----

// AttestationVerdict is AttestationGate's decision on one Release Please PR.
type AttestationVerdict struct {
	// Satisfied is true when the PR may proceed to merging or its merge card.
	Satisfied bool
	// Reason is the hold reason when not satisfied.
	Reason string
	// Readiness is the gate hubcloseout.CheckMerge enforces at the merge;
	// nil when the repository does not require attestation.
	Readiness *releasetrain.ReadinessGate
}

// ReleasePRCheck identifies the Release Please pull request evaluated by
// AttestationGate.CheckReleasePR.
type ReleasePRCheck struct {
	Number    int
	Component string
	HeadSHA   string
	BaseRef   string
	BaseSHA   string
}

// AttestationGate decides whether a Release Please PR's head SHA (or its
// forge-verified base commit on main when changing only manifest and
// changelog) is qualified for release; *ReleasePipelineManager implements it.
type AttestationGate interface {
	CheckReleasePR(ctx context.Context, repo hubstore.Repo, pr ReleasePRCheck, class releasetrain.Classification, observedAt time.Time) (AttestationVerdict, error)
}

var _ AttestationGate = (*ReleasePipelineManager)(nil)

// CheckReleasePR implements AttestationGate. A repository that does not
// require attestation is always satisfied. Otherwise it resolves the effective
// qualified SHA: pr.HeadSHA first, or else pr.BaseSHA when it holds a
// non-superseded qualification and VerifyReleasePRBaseCommit confirms baseSHA
// matches baseRef's tip and the PR changes only the version manifest and
// changelog. Non-waived qualifications of the component pinned to any other
// head recorded at or before observedAt (when non-zero) are superseded ONLY
// when a qualified effective SHA exists (never against an unqualified Release
// Please PR head). The PR is satisfied only when that qualification passed
// (with Ring 0b staging when its plan requires it) or holds an admin waiver,
// its plan is not frozen or cancelled, and, for a solo plan or a major
// release, its release-promote card for effectiveSHA is approved (or an admin
// promoted the promote-approval plan at effectiveSHA directly). When consulting
// Control.PromoteCarried under single_gate, it may persist a grant revocation
// via evaluateSingleGate if live drift or an invalidating condition is
// observed.
func (m *ReleasePipelineManager) CheckReleasePR(ctx context.Context, repo hubstore.Repo, pr ReleasePRCheck, class releasetrain.Classification, observedAt time.Time) (AttestationVerdict, error) {
	pol := m.policy(repo)
	if !pol.Enabled || !pol.RequireAttestationForReleasePR {
		return AttestationVerdict{Satisfied: true}, nil
	}
	head := strings.ToLower(strings.TrimSpace(pr.HeadSHA))
	base := strings.ToLower(strings.TrimSpace(pr.BaseSHA))
	hold := AttestationVerdict{Reason: "awaiting RC qualification for " + shortSHA7(head), Readiness: &releasetrain.ReadinessGate{Required: true}}
	if head == "" {
		return hold, nil
	}
	q, qErr := m.Store.LatestQualificationForSHA(ctx, repo.HubRepoID, head, pr.Component)
	if qErr != nil && !errors.Is(qErr, hubstore.ErrNotFound) {
		return hold, fmt.Errorf("reading the attestation: %w", qErr)
	}
	if qErr == nil && q.Status == hubstore.ReleaseQualSuperseded {
		return hold, nil
	}
	var effectiveSHA string
	if qErr == nil {
		effectiveSHA = head
	} else if base != "" && m.Forge != nil {
		bq, bqErr := m.Store.LatestQualificationForSHA(ctx, repo.HubRepoID, base, pr.Component)
		if bqErr != nil && !errors.Is(bqErr, hubstore.ErrNotFound) {
			return hold, fmt.Errorf("reading the base attestation: %w", bqErr)
		}
		if bqErr == nil && bq.Status != hubstore.ReleaseQualSuperseded {
			ok, _, verr := hubserver.VerifyReleasePRBaseCommit(ctx, m.Forge, repo, pr.Number, pr.Component, pr.BaseRef, base, true)
			if verr != nil {
				return hold, fmt.Errorf("verifying release PR #%d base commit: %w", pr.Number, verr)
			}
			if ok {
				q, effectiveSHA = bq, base
			}
		}
	}
	if effectiveSHA == "" {
		return hold, nil
	}
	n, err := m.Store.SupersedeOldQualificationsBefore(ctx, repo.HubRepoID, pr.Component, effectiveSHA, observedAt, m.now())
	if err != nil {
		return hold, fmt.Errorf("superseding stale attestations: %w", err)
	}
	if n > 0 && m.OnChange != nil {
		m.OnChange(repo.HubRepoID)
	}
	var namedPlan *hubstore.ReleasePlan
	if q.PlanID != "" {
		p, err := m.Store.GetReleasePlan(ctx, q.PlanID)
		switch {
		case err == nil:
			namedPlan = &p
		case !errors.Is(err, hubstore.ErrNotFound):
			return hold, fmt.Errorf("reading plan %s: %w", q.PlanID, err)
		}
	}
	if hubserver.ReleasePlanHeld(namedPlan) {
		hold.Reason = "release plan " + namedPlan.PlanID + " is " + namedPlan.State
		return hold, nil
	}
	activePlan, plans, err := m.activeGatePlan(ctx, repo.HubRepoID, pr.Component)
	if err != nil {
		return hold, fmt.Errorf("listing release plans: %w", err)
	}
	if hubserver.ReleasePlanHeld(activePlan) {
		hold.Reason = "release plan " + activePlan.PlanID + " is " + activePlan.State
		return hold, nil
	}
	// The plan a person approved at effectiveSHA governs first, exactly as at
	// the hub's merge route, so the two gates cannot disagree about it.
	approvedPlan, err := hubserver.ApprovedReleasePlanForHead(ctx, m.Store, repo.HubRepoID, plans, effectiveSHA)
	if err != nil {
		return hold, fmt.Errorf("reading the promote approval: %w", err)
	}
	plan := activePlan
	switch {
	case approvedPlan != nil:
		plan = approvedPlan
	case plan == nil:
		plan = namedPlan
	case namedPlan != nil && isActiveGatePlanForComponent(*namedPlan, repo.HubRepoID, pr.Component) &&
		(!activePlan.RequiresPromoteApproval || namedPlan.RequiresPromoteApproval) &&
		(!activePlan.RequiresStaging || namedPlan.RequiresStaging ||
			namedPlan.State == hubstore.ReleasePlanPromoting || namedPlan.State == hubstore.ReleasePlanSoaking):
		plan = namedPlan
	}
	satisfied := q
	if plan != nil && !stagingSatisfied(*plan, q) {
		satisfied.Status = hubstore.ReleaseQualRunning // staging still owed: not an attestation yet
	}
	promotionRequired := plan != nil && plan.RequiresPromoteApproval
	approved := approvedPlan != nil
	if !approved && plan != nil && (promotionRequired || class == releasetrain.ClassReleaseMajor) {
		if approved, err = hubserver.ReleasePromoteApproved(ctx, m.Store, repo.HubRepoID, *plan, effectiveSHA); err != nil {
			return hold, fmt.Errorf("reading the promote approval: %w", err)
		}
	}
	if !approved && plan != nil && promotionRequired && class != releasetrain.ClassReleaseMajor && m.controlled(repo) {
		// A retried release run carries its promote approval to the new head,
		// or an intact single_gate plan approval authorizes promotion on attempt 1.
		auth, err := m.Control.PromoteCarried(ctx, repo, plan.PlanID, effectiveSHA)
		if err != nil {
			return hold, fmt.Errorf("reading the carried promote approval: %w", err)
		}
		approved = auth.Authorized
	}
	var gate *releasetrain.ReadinessGate
	if effectiveSHA != head {
		gate = releaseplan.NewBaseReadinessGate(new(qualOf(satisfied)), head, effectiveSHA, promotionRequired, approved)
	} else {
		gate = releaseplan.NewReadinessGate(new(qualOf(satisfied)), head, promotionRequired, approved)
	}
	ok, reason := releasetrain.CheckReadiness(gate, class, head)
	switch {
	case ok:
		return AttestationVerdict{Satisfied: true, Readiness: gate}, nil
	case reason == releasetrain.ReasonReleasePromoteApprovalRequired:
		return AttestationVerdict{Reason: "awaiting release-promote approval for " + shortSHA7(effectiveSHA), Readiness: gate}, nil
	}
	hold.Readiness = gate
	return hold, nil
}

// ---- hub-side rc_qualify.yml ingestion ----

const (
	rcQualifyJobLayer1        = "rc_sandbox_layer1"
	rcQualifyJobLayer2        = "rc_agentic_layer2"
	rcQualifyJobAttest        = "rc_attest"
	rcSandboxReportArtifact   = "rc-sandbox-report"
	rcSandboxReportEntry      = "lotan-rc-sandbox-report.json"
	rcDatabaseRollbackDefault = "unproven"
)

// SyncMainQualification ingests the latest qualifying workflow run (e.g.
// rc_qualify.yml) for mainTip on repo's default branch into
// hub_release_qualifications for plan. It is intended for release-controlled
// repositories only (returning false, nil if m.Control != nil and repo is not
// controlled), fails closed when forge/workflow/mainTip are missing or invalid,
// never overwrites admin-waived or waived rows, adopts any existing cycle-1
// row at (repo, mainTip, component) under its own QualID, and is idempotent.
func (m *ReleasePipelineManager) SyncMainQualification(ctx context.Context, f ReleasePipelineForge, repo hubstore.Repo, plan hubstore.ReleasePlan, workflow, mainTip string) (bool, error) {
	if f == nil {
		f = m.Forge
	}
	workflow = strings.TrimSpace(workflow)
	normTip, ok := normalizeFullCommitSHA(mainTip)
	if f == nil || workflow == "" || !ok {
		return false, nil
	}
	if m.Control != nil && !m.controlled(repo) {
		return false, nil
	}
	defaultBranch := cmp.Or(strings.TrimSpace(repo.DefaultBranch), "main")
	runs, err := f.ListWorkflowFileRuns(ctx, repo, workflow, hubforge.WorkflowRunQuery{
		Branch:  defaultBranch,
		HeadSHA: normTip,
	})
	if err != nil {
		return false, fmt.Errorf("listing %s runs for %s: %w", workflow, shortSHA7(normTip), err)
	}
	var candidates []github.WorkflowRun
	for _, run := range runs {
		if !strings.EqualFold(strings.TrimSpace(run.HeadSHA), normTip) {
			continue
		}
		if strings.TrimSpace(run.HeadBranch) != defaultBranch {
			continue
		}
		ev := strings.ToLower(strings.TrimSpace(run.Event))
		if ev != "push" && ev != "workflow_dispatch" {
			continue
		}
		candidates = append(candidates, run)
	}
	if len(candidates) == 0 {
		return false, nil
	}
	slices.SortFunc(candidates, func(a, b github.WorkflowRun) int {
		return cmp.Compare(b.DatabaseID, a.DatabaseID)
	})

	rows, err := m.Store.ListReleaseQualifications(ctx, hubstore.ReleaseQualificationFilter{
		HubRepoID: repo.HubRepoID,
		HeadSHA:   normTip,
	})
	if err != nil {
		return false, fmt.Errorf("listing release qualifications for %s: %w", shortSHA7(normTip), err)
	}
	var existing *hubstore.ReleaseQualification
	for i := range rows {
		row := rows[i]
		if row.Component != plan.Component {
			continue
		}
		if releaseplan.AdminWaived(qualOf(row)) {
			return false, nil
		}
		if row.Cycle == 1 {
			if row.Status == hubstore.ReleaseQualWaived || strings.TrimSpace(row.WaivedBy) != "" {
				return false, nil
			}
			if existing == nil {
				cp := row
				existing = &cp
			}
		}
	}
	qualID := "qual-" + releaseFingerprint(repo.HubRepoID, normTip, plan.Component, "1")
	var (
		existingRCTag      string
		existingStaging    string
		existingFiledBeads string
		existingAttJSON    string
	)
	if existing != nil {
		qualID = existing.QualID
		existingRCTag = existing.RCTag
		existingStaging = existing.StagingStatus
		existingFiledBeads = existing.FiledBeadsJSON
		existingAttJSON = existing.AttestationJSON
	}
	now := m.now()

	// A recorded pass for this commit and plan is preserved across re-runs:
	// starting a re-run (queued/in_progress) or seeing a subsequent failed
	// re-run must never clear or downgrade a recorded pass.
	if existing != nil && existing.Status == hubstore.ReleaseQualPassed && existing.PlanID == plan.PlanID {
		return false, nil
	}

	for _, run := range candidates {
		attempt := max(run.RunAttempt, 1)
		if !strings.EqualFold(strings.TrimSpace(run.Status), "completed") {
			if existing != nil {
				switch existing.Status {
				case hubstore.ReleaseQualPassed:
					// Never downgrade a recorded pass when someone starts a re-run.
					return false, nil
				case hubstore.ReleaseQualFailed:
					// Treat a higher attempt of the same run (or a newer run)
					// after a recorded failure as pending instead of keeping the
					// old failure.
					if !isNewerQualAttempt(existing, run.DatabaseID, attempt) {
						return false, nil
					}
				}
			}
			qualStatus := hubstore.ReleaseQualRunning
			layer1Status := hubstore.ReleaseCheckRunning
			switch strings.ToLower(strings.TrimSpace(run.Status)) {
			case "queued", "waiting", "pending", "requested":
				qualStatus = hubstore.ReleaseQualQueued
				layer1Status = hubstore.ReleaseCheckPending
			}
			if existing != nil && existing.Status == qualStatus && existing.PlanID == plan.PlanID {
				return false, nil
			}
			q := hubstore.ReleaseQualification{
				QualID:          qualID,
				HubRepoID:       repo.HubRepoID,
				PlanID:          plan.PlanID,
				HeadSHA:         normTip,
				RCTag:           existingRCTag,
				Component:       plan.Component,
				Cycle:           1,
				Status:          qualStatus,
				Layer1Status:    layer1Status,
				StagingStatus:   cmp.Or(existingStaging, hubstore.ReleaseCheckSkipped),
				AttestationJSON: existingAttJSON,
				FiledBeadsJSON:  existingFiledBeads,
				StartedAt:       cmpTime(run.CreatedAt, now),
				UpdatedAt:       now,
			}
			if _, err := m.Store.UpsertReleaseQualification(ctx, q); err != nil {
				return false, fmt.Errorf("recording %s qualification for %s: %w", qualStatus, shortSHA7(normTip), err)
			}
			if m.OnChange != nil {
				m.OnChange(repo.HubRepoID)
			}
			return true, nil
		}

		conc := strings.ToLower(strings.TrimSpace(run.Conclusion))
		switch conc {
		case "success":
			if sameTerminalQualRun(existing, plan.PlanID, run.DatabaseID, attempt) {
				return false, nil
			}
			jobsRes, err := f.ListRunJobs(ctx, repo, run.DatabaseID, attempt)
			if err != nil {
				return false, fmt.Errorf("listing jobs for run %d: %w", run.DatabaseID, err)
			}
			layer1Job, layer2Job, attestJob := findQualifyJobs(jobsRes.Jobs)
			if jobsRes.Throttled && (layer1Job == nil || attestJob == nil) {
				return false, fmt.Errorf("listing jobs for run %d was throttled before required jobs were found", run.DatabaseID)
			}
			if layer1Job == nil || attestJob == nil || !jobSucceeded(*layer1Job) || !jobSucceeded(*attestJob) {
				continue
			}

			verdict := releaseplan.StatusPassed
			dbRollback := rcDatabaseRollbackDefault
			rcTag := existingRCTag
			goldenTierA := ""
			layer1DurationMS := layer1Job.RunMS
			raw, aerr := f.ReadWorkflowArtifactFile(ctx, repo, run.DatabaseID, rcSandboxReportArtifact, rcSandboxReportEntry)
			if aerr != nil && !errors.Is(aerr, hubforge.ErrArtifactNotFound) {
				return false, fmt.Errorf("reading %s artifact for run %d: %w", rcSandboxReportArtifact, run.DatabaseID, aerr)
			}
			if aerr == nil {
				if report, perr := releaseplan.ParseSandboxReport(raw); perr == nil {
					dbRollback = report.DatabaseRollback
					if report.RCTag != "" {
						rcTag = report.RCTag
					}
					if report.GoldenTierA != "" {
						goldenTierA = report.GoldenTierA
					}
					if layer1DurationMS <= 0 && report.ElapsedS > 0 {
						layer1DurationMS = int64(report.ElapsedS) * 1000
					}
					if !strings.EqualFold(report.HeadSHA, normTip) || report.Verdict != releaseplan.StatusPassed {
						verdict = releaseplan.StatusFailed
					}
				}
			}
			if existing != nil && existing.Status == hubstore.ReleaseQualPassed && verdict != releaseplan.StatusPassed {
				return false, nil
			}
			layer2Status := hubstore.ReleaseCheckSkipped
			var layer2DurationMS int64
			if layer2Job != nil {
				layer2DurationMS = layer2Job.RunMS
				layer2Status = jobCheckStatus(*layer2Job)
			}
			goldenTierB := hubstore.ReleaseCheckSkipped
			switch layer2Status {
			case hubstore.ReleaseCheckPassed:
				goldenTierB = hubstore.ReleaseCheckPassed
			case hubstore.ReleaseCheckFailed:
				goldenTierB = hubstore.ReleaseCheckFailed
			}
			if !isValidGoldenStatus(goldenTierA) {
				goldenTierA = verdict
			}
			stagingStatus := cmp.Or(existingStaging, hubstore.ReleaseCheckSkipped)
			rd := releaseplan.Readiness{
				Schema:           releaseplan.ReadinessSchemaV1,
				HeadSHA:          normTip,
				RCTag:            rcTag,
				PlanID:           plan.PlanID,
				Component:        plan.Component,
				Cycle:            1,
				Layer1:           verdict,
				Layer1DurationMS: layer1DurationMS,
				Layer2:           layer2Status,
				Layer2DurationMS: layer2DurationMS,
				Staging:          stagingStatus,
				GoldenTierA:      goldenTierA,
				GoldenTierB:      goldenTierB,
				DatabaseRollback: dbRollback,
				WorkflowRunID:    run.DatabaseID,
				RunAttempt:       attempt,
				Verdict:          verdict,
			}
			attRaw, err := json.Marshal(rd)
			if err != nil {
				return false, fmt.Errorf("marshaling readiness for %s: %w", shortSHA7(normTip), err)
			}
			if _, err := m.Store.SupersedeOldQualifications(ctx, repo.HubRepoID, plan.Component, normTip, now); err != nil {
				return false, fmt.Errorf("superseding old qualifications for %s: %w", shortSHA7(normTip), err)
			}
			completedAt := cmpTime(run.UpdatedAt, now)
			q := hubstore.ReleaseQualification{
				QualID:            qualID,
				HubRepoID:         repo.HubRepoID,
				PlanID:            plan.PlanID,
				HeadSHA:           normTip,
				RCTag:             rcTag,
				Component:         plan.Component,
				Cycle:             1,
				Status:            verdict,
				Layer1Status:      verdict,
				Layer1DurationMS:  layer1DurationMS,
				Layer2Status:      layer2Status,
				Layer2DurationMS:  layer2DurationMS,
				StagingStatus:     stagingStatus,
				GoldenTierAStatus: goldenTierA,
				GoldenTierBStatus: goldenTierB,
				AttestationJSON:   string(attRaw),
				FiledBeadsJSON:    existingFiledBeads,
				StartedAt:         cmpTime(run.CreatedAt, now),
				CompletedAt:       &completedAt,
				UpdatedAt:         now,
			}
			if _, err := m.Store.UpsertReleaseQualification(ctx, q); err != nil {
				return false, fmt.Errorf("recording %s qualification for %s: %w", verdict, shortSHA7(normTip), err)
			}
			if m.OnChange != nil {
				m.OnChange(repo.HubRepoID)
			}
			return true, nil

		case "failure", "timed_out", "startup_failure":
			if existing != nil && existing.Status == hubstore.ReleaseQualPassed {
				// Never overwrite a recorded pass with a failed re-run.
				return false, nil
			}
			if sameTerminalQualRun(existing, plan.PlanID, run.DatabaseID, attempt) {
				return false, nil
			}
			dbRollback := rcDatabaseRollbackDefault
			rcTag := existingRCTag
			goldenTierA := ""
			var layer1DurationMS int64
			raw, aerr := f.ReadWorkflowArtifactFile(ctx, repo, run.DatabaseID, rcSandboxReportArtifact, rcSandboxReportEntry)
			if aerr != nil && !errors.Is(aerr, hubforge.ErrArtifactNotFound) {
				return false, fmt.Errorf("reading %s artifact for run %d: %w", rcSandboxReportArtifact, run.DatabaseID, aerr)
			}
			if aerr == nil {
				if report, perr := releaseplan.ParseSandboxReport(raw); perr == nil {
					dbRollback = report.DatabaseRollback
					if report.RCTag != "" {
						rcTag = report.RCTag
					}
					if report.GoldenTierA != "" {
						goldenTierA = report.GoldenTierA
					}
					if report.ElapsedS > 0 {
						layer1DurationMS = int64(report.ElapsedS) * 1000
					}
				}
			}
			if !isValidGoldenStatus(goldenTierA) {
				goldenTierA = hubstore.ReleaseCheckFailed
			}
			stagingStatus := cmp.Or(existingStaging, hubstore.ReleaseCheckSkipped)
			rd := releaseplan.Readiness{
				Schema:           releaseplan.ReadinessSchemaV1,
				HeadSHA:          normTip,
				RCTag:            rcTag,
				PlanID:           plan.PlanID,
				Component:        plan.Component,
				Cycle:            1,
				Layer1:           hubstore.ReleaseCheckFailed,
				Layer1DurationMS: layer1DurationMS,
				Layer2:           hubstore.ReleaseCheckSkipped,
				Staging:          stagingStatus,
				GoldenTierA:      goldenTierA,
				GoldenTierB:      hubstore.ReleaseCheckSkipped,
				DatabaseRollback: dbRollback,
				WorkflowRunID:    run.DatabaseID,
				RunAttempt:       attempt,
				Verdict:          releaseplan.StatusFailed,
			}
			attRaw, err := json.Marshal(rd)
			if err != nil {
				return false, fmt.Errorf("marshaling failed readiness for %s: %w", shortSHA7(normTip), err)
			}
			if _, err := m.Store.SupersedeOldQualifications(ctx, repo.HubRepoID, plan.Component, normTip, now); err != nil {
				return false, fmt.Errorf("superseding old qualifications for %s: %w", shortSHA7(normTip), err)
			}
			completedAt := cmpTime(run.UpdatedAt, now)
			q := hubstore.ReleaseQualification{
				QualID:            qualID,
				HubRepoID:         repo.HubRepoID,
				PlanID:            plan.PlanID,
				HeadSHA:           normTip,
				RCTag:             rcTag,
				Component:         plan.Component,
				Cycle:             1,
				Status:            hubstore.ReleaseQualFailed,
				Layer1Status:      hubstore.ReleaseCheckFailed,
				Layer1DurationMS:  layer1DurationMS,
				Layer2Status:      hubstore.ReleaseCheckSkipped,
				StagingStatus:     stagingStatus,
				GoldenTierAStatus: goldenTierA,
				GoldenTierBStatus: hubstore.ReleaseCheckSkipped,
				AttestationJSON:   string(attRaw),
				FiledBeadsJSON:    existingFiledBeads,
				StartedAt:         cmpTime(run.CreatedAt, now),
				CompletedAt:       &completedAt,
				UpdatedAt:         now,
			}
			if _, err := m.Store.UpsertReleaseQualification(ctx, q); err != nil {
				return false, fmt.Errorf("recording failed qualification for %s: %w", shortSHA7(normTip), err)
			}
			if m.OnChange != nil {
				m.OnChange(repo.HubRepoID)
			}
			return true, nil

		default:
			// skipped, cancelled, neutral, etc.: ignore and check older candidate runs.
			continue
		}
	}
	return false, nil
}

func sameTerminalQualRun(existing *hubstore.ReleaseQualification, planID string, runID int64, attempt int) bool {
	if existing == nil || existing.PlanID != planID {
		return false
	}
	if existing.Status != hubstore.ReleaseQualPassed && existing.Status != hubstore.ReleaseQualFailed {
		return false
	}
	rd, err := releaseplan.ParseReadiness([]byte(existing.AttestationJSON))
	if err != nil || rd.WorkflowRunID != runID {
		return false
	}
	// Missing run_attempt in older readiness documents means attempt 1.
	return max(rd.RunAttempt, 1) >= max(attempt, 1)
}

func isNewerQualAttempt(existing *hubstore.ReleaseQualification, runID int64, attempt int) bool {
	if existing == nil {
		return true
	}
	rd, err := releaseplan.ParseReadiness([]byte(existing.AttestationJSON))
	if err != nil || rd.WorkflowRunID <= 0 {
		return false
	}
	if runID > rd.WorkflowRunID {
		return true
	}
	return runID == rd.WorkflowRunID && max(attempt, 1) > max(rd.RunAttempt, 1)
}

func findQualifyJobs(jobs []forge.ActionsJob) (layer1, layer2, attest *forge.ActionsJob) {
	for i := range jobs {
		switch jobs[i].Name {
		case rcQualifyJobLayer1:
			layer1 = &jobs[i]
		case rcQualifyJobLayer2:
			layer2 = &jobs[i]
		case rcQualifyJobAttest:
			attest = &jobs[i]
		}
	}
	return layer1, layer2, attest
}

func jobSucceeded(j forge.ActionsJob) bool {
	return strings.EqualFold(strings.TrimSpace(j.Status), "completed") &&
		strings.EqualFold(strings.TrimSpace(j.Conclusion), "success")
}

func jobCheckStatus(j forge.ActionsJob) string {
	if !strings.EqualFold(strings.TrimSpace(j.Status), "completed") {
		return hubstore.ReleaseCheckSkipped
	}
	switch strings.ToLower(strings.TrimSpace(j.Conclusion)) {
	case "success":
		return hubstore.ReleaseCheckPassed
	case "failure", "timed_out", "startup_failure":
		return hubstore.ReleaseCheckFailed
	default:
		return hubstore.ReleaseCheckSkipped
	}
}

func isValidGoldenStatus(s string) bool {
	switch s {
	case hubstore.ReleaseCheckPending, hubstore.ReleaseCheckPassed, hubstore.ReleaseCheckFailed, hubstore.ReleaseCheckSkipped:
		return true
	}
	return false
}

func normalizeFullCommitSHA(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 40 && len(s) != 64 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return s, true
}

func cmpTime(t, fallback time.Time) time.Time {
	if !t.IsZero() {
		return t.UTC()
	}
	return fallback
}

// activeGatePlanStates mirrors hubserver's activeGatePlanStates: the plan
// states that actively gate release PR merges for a repository/component.
var activeGatePlanStates = []string{
	hubstore.ReleasePlanActive,
	hubstore.ReleasePlanQualifying,
	hubstore.ReleasePlanAwaitingPromotionApproval,
	hubstore.ReleasePlanPromoting,
	hubstore.ReleasePlanSoaking,
	hubstore.ReleasePlanFrozen,
	hubstore.ReleasePlanNeedsHuman,
}

// activeGatePlan returns the plan that gates component's release PR merges
// and every active-gate plan of the component (nil plans for no component
// match).
func (m *ReleasePipelineManager) activeGatePlan(ctx context.Context, hubRepoID, component string) (*hubstore.ReleasePlan, []hubstore.ReleasePlan, error) {
	all, err := m.Store.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{
		HubRepoID: hubRepoID,
		States:    activeGatePlanStates,
	})
	if err != nil {
		return nil, nil, err
	}
	plans := hubserver.ComponentReleasePlans(all, component)
	var active *hubstore.ReleasePlan
	for i := range plans {
		p := &plans[i]
		if active == nil || (active.TrainKind != hubstore.ReleaseTrainKindSolo && p.TrainKind == hubstore.ReleaseTrainKindSolo) {
			active = p
		}
	}
	return active, plans, nil
}

func isActiveGatePlanForComponent(p hubstore.ReleasePlan, hubRepoID, component string) bool {
	if p.HubRepoID != hubRepoID {
		return false
	}
	if p.Component != "" && p.Component != component {
		return false
	}
	return slices.Contains(activeGatePlanStates, p.State)
}

func shortSHA7(sha string) string {
	if sha == "" {
		return "(unknown)"
	}
	return sha[:min(len(sha), 7)]
}
