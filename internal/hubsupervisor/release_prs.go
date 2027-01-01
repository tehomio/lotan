package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release PR manager names and defaults.
const (
	// ReleasePRsFlowName is the flow name of the release PR manager's wakes
	// and the Host's run slot.
	ReleasePRsFlowName = "release-prs"
	// WakeReleasePRConflict reports a Release Please PR whose branch cannot
	// take its base.
	WakeReleasePRConflict = "release-pr-conflict"
	// WakeReleasePRFailed reports a Release Please PR that failed: red CI, a
	// refused merge or a failed or timed-out release workflow.
	WakeReleasePRFailed = "release-pr-failed"

	// DefaultReleasePRsInterval is the manager's cadence.
	DefaultReleasePRsInterval = 2 * time.Minute
	// DefaultReleasePRNudgeAfter is how long a PR with no CI signal waits
	// before its one close/reopen nudge.
	DefaultReleasePRNudgeAfter = 60 * time.Second
	// DefaultReleasePRSyncCooldown is retained for config compatibility; the
	// manager no longer calls update-branch.
	DefaultReleasePRSyncCooldown = 2 * time.Minute
	// DefaultReleaseWorkflowName is the release workflow verified after a merge.
	DefaultReleaseWorkflowName = "release-please"
	// DefaultReleaseTimeoutMinutes bounds the post-merge release workflow.
	DefaultReleaseTimeoutMinutes = 45

	// ReleaseModeReleasePlease is the policy mode that enables the manager
	// for a repository.
	ReleaseModeReleasePlease = "release-please"
	// ReleasePRMergeAuto and ReleasePRMergeHuman are the merge policies.
	ReleasePRMergeAuto  = "auto"
	ReleasePRMergeHuman = "human"

	// Audit actions of the manager.
	AuditActionReleasePRSync     = "release_pr.sync"
	AuditActionReleasePRNudge    = "release_pr.nudge"
	AuditActionReleasePRMerge    = "release_pr.merge"
	AuditActionReleasePRReleased = "release_pr.released"
	AuditActionReleasePRFailed   = "release_pr.failed"

	// releasePRMergingStale is how long a row may sit in merging before the
	// manager assumes the merge call died and treats it as retryable.
	releasePRMergingStale = 5 * time.Minute
	// releasePRMergeFailedPrefix starts the last_error of a refused merge; the
	// row stays failed until its head moves.
	releasePRMergeFailedPrefix = "merge failed: "

	releasePRNudgeComment = "Closing and reopening once to trigger CI (GITHUB_TOKEN pushes start no workflows)."
	releasePendingLabel   = "autorelease: pending"
	releasePleasePrefix   = "release-please--"
	releaseBumpPrefix     = "release-bump/"
)

// ReleaseRepoPolicy is a repository's trusted Release Please policy
// (--supervisor-config [repos."<id>".release]).
type ReleaseRepoPolicy struct {
	// Mode enables the manager when it is "release-please".
	Mode string
	// WorkflowName is the release workflow verified after a merge; ""
	// is DefaultReleaseWorkflowName.
	WorkflowName string
	// ReleasePRMerge is "auto" or "human"; anything else is "human".
	ReleasePRMerge string
	// AllowNoChecks lets a PR without any CI signal merge.
	AllowNoChecks bool
	// MergeMethod is "squash", "merge" or "rebase"; "" is squash.
	MergeMethod string
	// TimeoutMinutes bounds the post-merge release workflow; <= 0 is
	// DefaultReleaseTimeoutMinutes.
	TimeoutMinutes int
	// ComponentsAllow limits the managed components (empty: all);
	// ComponentsDeny takes precedence.
	ComponentsAllow []string
	ComponentsDeny  []string
	// ComponentMerge overrides ReleasePRMerge per component.
	ComponentMerge map[string]string
}

func (p ReleaseRepoPolicy) workflow() string {
	if p.WorkflowName != "" {
		return p.WorkflowName
	}
	return DefaultReleaseWorkflowName
}

func (p ReleaseRepoPolicy) timeout() time.Duration {
	if p.TimeoutMinutes > 0 {
		return time.Duration(p.TimeoutMinutes) * time.Minute
	}
	return DefaultReleaseTimeoutMinutes * time.Minute
}

func (p ReleaseRepoPolicy) method() supervisorforge.MergeMethod {
	switch m := supervisorforge.MergeMethod(p.MergeMethod); m {
	case supervisorforge.MergeMerge, supervisorforge.MergeRebase:
		return m
	}
	return supervisorforge.MergeSquash
}

// managed reports whether the policy leaves component to the manager.
func (p ReleaseRepoPolicy) managed(component string) bool {
	if slices.Contains(p.ComponentsDeny, component) {
		return false
	}
	return len(p.ComponentsAllow) == 0 || slices.Contains(p.ComponentsAllow, component)
}

// mergeMode is "auto" only when the component's (else the repo's) policy says
// so; everything else is "human".
func (p ReleaseRepoPolicy) mergeMode(component string) string {
	mode := p.ReleasePRMerge
	if v, ok := p.ComponentMerge[component]; ok {
		mode = v
	}
	if mode == ReleasePRMergeAuto {
		return ReleasePRMergeAuto
	}
	return ReleasePRMergeHuman
}

// ReleasePRStore is the part of the store the manager uses.
type ReleasePRStore interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ReleaseTrainReader
	ReleaseHoldReader
	ReleaseOwnerReader
	ApprovalStore
	ListReleasePRs(ctx context.Context, f hubstore.ReleasePRFilter) ([]hubstore.ReleasePR, error)
	GetReleasePR(ctx context.Context, hubRepoID string, prNumber int) (hubstore.ReleasePR, error)
	UpsertReleasePR(ctx context.Context, pr hubstore.ReleasePR) error
	DeleteReleasePR(ctx context.Context, hubRepoID string, prNumber int) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ ReleasePRStore = hubstore.Store(nil)

// ReleasePRForge is the forge the manager reads and acts through;
// *hubforge.PullRequestsAdapter implements it.
type ReleasePRForge interface {
	ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
	HydratePRs(ctx context.Context, repo hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error)
	// GetPR is the pull request, its merge commit (when merged) and whether
	// it was merged.
	GetPR(ctx context.Context, repo hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error)
	BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)
	ClosePR(ctx context.Context, repo hubstore.Repo, number int, comment string) error
	ReopenPR(ctx context.Context, repo hubstore.Repo, number int) error
	MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error
	WorkflowRunsForSHA(ctx context.Context, repo hubstore.Repo, sha string) ([]github.WorkflowRun, error)
}

// ReleasePRManager drives every Release Please PR of the repositories whose
// policy mode is "release-please" through hub_release_prs:
//
//	discovered -> syncing -> nudged -> awaiting_ci -> awaiting_approval |
//	merging -> verifying_release -> released
//
// plus failed and held (a syncing row from before the manager stopped
// updating branches moves on at its next tick). A BEHIND branch is left alone
// and merges directly once green; a CONFLICTING or DIRTY one fails with one
// wake per (head, base) pair. A PR with no CI signal gets one durable close/reopen
// nudge per head SHA; a major bump or a human policy raises a deterministic
// release-pr-merge approval card; anything else merges unattended, one PR per
// repository at a time, and is verified through the release workflow's run on
// the merge commit. With an Attestation gate, a ready PR is held (last_error
// "awaiting RC qualification for <sha7>") until its exact head SHA is
// qualified, before either path. A rate limit pauses the whole manager until
// the forge's retry time.
type ReleasePRManager struct {
	Store  ReleasePRStore
	Forge  ReleasePRForge
	Policy func(repo hubstore.Repo) ReleaseRepoPolicy
	// OnChange is called once per repo after its hub_release_prs rows
	// changed (the Hub's release-prs SSE update); OnApprovalsChange after an
	// approval card was created or withdrawn; OnReleaseTrainChange after a
	// merge.
	OnChange             func(hubRepoID string)
	OnApprovalsChange    func(hubRepoID string)
	OnReleaseTrainChange func(hubRepoID string)
	// NudgeAfter is how long a PR without CI signal waits before its nudge;
	// <= 0 is DefaultReleasePRNudgeAfter.
	NudgeAfter time.Duration
	// SyncCooldown is retained so existing configs keep loading; the manager
	// no longer calls update-branch and reads it not.
	SyncCooldown time.Duration
	// Attestation, when set, holds every Release Please PR until its exact
	// head SHA holds a passing or waived RC qualification (and, for a solo
	// plan or a major release, an approved release-promote card) before it
	// merges or raises its merge card; nil is the ungated #519 behavior.
	Attestation AttestationGate
	// Plans resolves the approved release plan of each repository with
	// release control; nil means none has it. The run's own patch or minor
	// Release Please PR then merges on the plan's authority, without a
	// release-pr-merge card even under release_pr_merge = "human", and
	// passes the hold its run's failed soak set; a major release still
	// raises its card.
	Plans ReleasePlanSource
	// Actor is the audit and approval actor name; "" is DefaultActor.
	Actor string
	Now   func() time.Time
	Log   *slog.Logger

	mu         sync.Mutex
	retryAfter time.Time
}

func (m *ReleasePRManager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *ReleasePRManager) nudgeAfter() time.Duration {
	if m.NudgeAfter > 0 {
		return m.NudgeAfter
	}
	return DefaultReleasePRNudgeAfter
}

func (m *ReleasePRManager) actor() string {
	if m.Actor != "" {
		return m.Actor
	}
	return DefaultActor
}

func (m *ReleasePRManager) backingOff(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return now.Before(m.retryAfter)
}

func (m *ReleasePRManager) backOff(until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if until.After(m.retryAfter) {
		m.retryAfter = until
	}
}

// forgeError pauses the manager on a rate limit (and reports errStopTick) and
// returns any other error unchanged.
func (m *ReleasePRManager) forgeError(err error, now time.Time) error {
	rl := rateLimit(err)
	if rl == nil {
		return err
	}
	m.backOff(now.Add(rl.RetryAfter))
	if m.Log != nil {
		m.Log.Warn("release PR manager paused by a forge rate limit", "retry_after", rl.RetryAfter)
	}
	return errStopTick
}

// Tick runs every release-please repository once. A failing repository does
// not stop the others; the errors are joined. A rate-limited forge ends the
// tick cleanly and pauses the manager until its retry time.
func (m *ReleasePRManager) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	now := m.now()
	if m.backingOff(now) {
		return nil, nil
	}
	repos, err := m.Store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var wakes []supervisorflows.WakeException
	var errs []error
	for _, repo := range repos {
		if m.Policy == nil {
			break
		}
		pol := m.Policy(repo)
		if pol.Mode != ReleaseModeReleasePlease {
			continue
		}
		w, err := m.repo(ctx, repo, pol, now)
		wakes = append(wakes, w...)
		stop := errors.Is(err, errStopTick)
		if err = dropStop(err); err != nil {
			errs = append(errs, fmt.Errorf("release PRs %s: %w", repo.HubRepoID, err))
		}
		if stop {
			break
		}
	}
	return wakes, errors.Join(errs...)
}

// prRun is one repository's pass.
type prRun struct {
	m          *ReleasePRManager
	repo       hubstore.Repo
	pol        ReleaseRepoPolicy
	rt         hubstore.ReleaseTrain
	hold       releasetrain.Hold
	plan       *releasetrain.PlanAuthorization
	owner      *hubstore.ReleaseOwner
	now        time.Time
	observedAt time.Time

	rows     map[int]hubstore.ReleasePR
	baseSHA  map[string]string
	inflight bool // a row of the repo is merging or verifying_release

	changed, approvalsChanged, trainChanged bool
	wakes                                   []supervisorflows.WakeException
	errs                                    []error
}

func (m *ReleasePRManager) repo(ctx context.Context, repo hubstore.Repo, pol ReleaseRepoPolicy, now time.Time) ([]supervisorflows.WakeException, error) {
	r := &prRun{m: m, repo: repo, pol: pol, now: now, rows: map[int]hubstore.ReleasePR{}, baseSHA: map[string]string{}}
	if err := r.refresh(ctx); err != nil {
		return nil, err
	}
	rows, err := m.Store.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repo.HubRepoID})
	if err != nil {
		return nil, fmt.Errorf("reading release PRs: %w", err)
	}
	for _, row := range rows {
		r.rows[row.PRNumber] = row
	}
	defer r.notify()
	err = r.run(ctx)
	return r.wakes, errors.Join(append(r.errs, err)...)
}

// refresh (re-)reads what a person may decide at any time: the release
// train and its hold, the release plan authorization and an admin's
// ownership of the release.
func (r *prRun) refresh(ctx context.Context) error {
	m, repo := r.m, r.repo
	rt, err := releaseTrain(ctx, m.Store, repo.HubRepoID)
	if err != nil {
		return err
	}
	hold, err := trainHold(ctx, m.Store, rt, m.Actor)
	if err != nil {
		return err
	}
	plan, err := releasePlan(ctx, m.Plans, repo)
	if err != nil {
		return err
	}
	var owner *hubstore.ReleaseOwner
	ownerRec, err := m.Store.GetReleaseOwner(ctx, repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		return fmt.Errorf("reading release owner: %w", err)
	case ownerRec.OwnerRole == hubserver.RoleAdmin:
		owner = &ownerRec
	}
	r.rt, r.hold, r.plan, r.owner = rt, hold, plan, owner
	return nil
}

// stillAllowed re-reads, directly before a merge under a release plan, what
// a person may have decided since the pass took its snapshot, and reports
// "" when the merge of pr may still go ahead, otherwise why it is held.
// openCard is true when a single_gate invalidation or base-SHA mismatch
// requires failing closed to an explicit human release-pr-merge card. A pass
// without a plan keeps its snapshot (release control off: unchanged).
func (r *prRun) stillAllowed(ctx context.Context, pr supervisorforge.PRSummary, class releasetrain.Classification) (why string, openCard bool, err error) {
	if r.plan == nil {
		return "", false, nil
	}
	before := r.plan
	role := before.RoleOf(pr.Number, pr.HeadRef, pr.Labels)
	if err := r.refresh(ctx); err != nil {
		return "", false, err
	}
	switch {
	case r.owner != nil:
		return "release owned by " + r.owner.OwnerName, false, nil
	case r.plan == nil || r.plan.PlanID != before.PlanID || r.plan.RunID != before.RunID:
		return "release plan " + before.PlanID + " changed since this pass began", false, nil
	}
	if ok, _ := releasetrain.CheckHold(r.hold, r.plan.RunIDFor(r.plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels))); !ok {
		return "release hold is set", false, nil
	}
	component := releasetrain.ReleasePleaseComponent(pr.HeadRef)
	if class != releasetrain.ClassReleaseMajor && strings.TrimSpace(r.plan.SingleGateRevokedReason) != "" &&
		(role == releasetrain.PlanRoleRelease || strings.EqualFold(component, strings.TrimSpace(r.plan.Component))) {
		return "single-gate invalidated: " + r.plan.SingleGateRevokedReason, true, nil
	}
	if role == releasetrain.PlanRoleRelease && class != releasetrain.ClassReleaseMajor {
		if r.plan.SingleGate {
			liveBase, err := r.m.Forge.BranchHeadSHA(ctx, r.repo, pr.BaseRef)
			if err != nil {
				cmp.Or(r.m.Log, slog.Default()).Warn("single-gate base verification unavailable before merge; falling back to release-pr-merge card",
					"repo", r.repo.HubRepoID, "pr", pr.Number, "plan_id", r.plan.PlanID, "err", err)
				return "single-gate base verification unavailable: " + scrubError(err), true, nil
			}
			if strings.TrimSpace(pr.BaseSHA) == "" ||
				!strings.EqualFold(strings.TrimSpace(liveBase), strings.TrimSpace(pr.BaseSHA)) ||
				!strings.EqualFold(strings.TrimSpace(pr.BaseSHA), strings.TrimSpace(r.plan.SingleGateMainSHA)) {
				r.revokeSingleGateOnBaseDrift(ctx, pr, liveBase)
				return "single-gate base SHA mismatch", true, nil
			}
		}
		if _, ok, reason := releasetrain.CheckPlanAuthorization(r.plan, r.planPR(pr, class)); !ok {
			needCard := reason == releasetrain.ReasonSingleGateRevoked || reason == releasetrain.ReasonSingleGateHeadMismatch
			return "release plan " + r.plan.PlanID + ": " + reason, needCard, nil
		}
	}
	return "", false, nil
}

func (r *prRun) notify() {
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

func (r *prRun) run(ctx context.Context) error {
	// 1. Verify the releases of merged PRs first, including merged rows that
	// previously failed so a later successful workflow rerun or published
	// release transitions them cleanly to released.
	for _, row := range r.sortedRows() {
		if !verifiableRelease(row) {
			continue
		}
		if err := r.verify(ctx, row); err != nil {
			if errors.Is(err, errStopTick) {
				return err
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", row.PRNumber, err))
		}
	}

	// 2. Discover: list cheaply, hydrate only the matches. Capture observedAt
	// before listing so an in-flight tick with a stale head SHA never
	// supersedes qualifications recorded after this observation.
	r.observedAt = r.m.now()
	listed, err := r.m.Forge.ListOpenPRSummaries(ctx, r.repo)
	if err != nil {
		return r.m.forgeError(err, r.now)
	}
	openAny := map[int]bool{}
	var matched []supervisorforge.PRSummary
	for _, pr := range listed {
		openAny[pr.Number] = true
		if r.matches(pr) {
			matched = append(matched, pr)
		}
	}
	if len(matched) > 0 {
		matched, err = r.m.Forge.HydratePRs(ctx, r.repo, matched)
		if err != nil {
			return r.m.forgeError(err, r.now)
		}
	}
	open := map[int]supervisorforge.PRSummary{}
	for _, pr := range matched {
		open[pr.Number] = pr
	}

	// 3. Reconcile tracked rows whose PR left the open list.
	for _, row := range r.sortedRows() {
		if _, ok := open[row.PRNumber]; ok || openAny[row.PRNumber] || !reconcilable(row) {
			continue
		}
		if err := r.reconcile(ctx, row); err != nil {
			if errors.Is(err, errStopTick) {
				return err
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", row.PRNumber, err))
		}
	}

	// 4. One-at-a-time: is any release of the repo still in flight?
	for _, row := range r.rows {
		if r.inFlight(row) {
			r.inflight = true
		}
	}

	// 5. Drive every open Release Please PR, oldest first.
	sort.Slice(matched, func(i, j int) bool {
		a, b := r.firstSeen(matched[i]), r.firstSeen(matched[j])
		if !a.Equal(b) {
			return a.Before(b)
		}
		return matched[i].Number < matched[j].Number
	})
	for _, pr := range matched {
		if err := r.handle(ctx, pr); err != nil {
			if errors.Is(err, errStopTick) {
				return err
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", pr.Number, err))
		}
	}
	return nil
}

func (r *prRun) sortedRows() []hubstore.ReleasePR {
	out := make([]hubstore.ReleasePR, 0, len(r.rows))
	for _, row := range r.rows {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PRNumber < out[j].PRNumber })
	return out
}

func (r *prRun) firstSeen(pr supervisorforge.PRSummary) time.Time {
	if row, ok := r.rows[pr.Number]; ok && row.HeadSHA == pr.HeadSHA {
		return row.FirstSeenAt
	}
	return r.now
}

// inFlight reports whether row holds the repository's single release slot.
func (r *prRun) inFlight(row hubstore.ReleasePR) bool {
	switch row.State {
	case hubstore.ReleasePRVerifyingRelease:
		return true
	case hubstore.ReleasePRMerging:
		return r.now.Sub(row.UpdatedAt) < releasePRMergingStale
	}
	return false
}

// verifiableRelease reports whether row is a merged release PR whose release
// workflow (or published release) should be verified.
func verifiableRelease(row hubstore.ReleasePR) bool {
	return row.State == hubstore.ReleasePRVerifyingRelease ||
		(row.State == hubstore.ReleasePRFailed && row.MergedAt != nil)
}

// reconcilable reports whether a row's PR might still merge or close behind
// the manager's back.
func reconcilable(row hubstore.ReleasePR) bool {
	switch row.State {
	case hubstore.ReleasePRVerifyingRelease, hubstore.ReleasePRReleased:
		return false
	case hubstore.ReleasePRFailed:
		return row.MergedAt == nil
	}
	return true
}

// matches reports whether the manager looks after pr: a Release Please PR into
// the default branch that the component policy allows. Legacy release-bump/*
// branches are never matched.
func (r *prRun) matches(pr supervisorforge.PRSummary) bool {
	def := r.repo.DefaultBranch
	if def == "" {
		def = "main"
	}
	if pr.BaseRef != def {
		return false
	}
	head := strings.TrimSpace(pr.HeadRef)
	if strings.HasPrefix(head, releaseBumpPrefix) {
		return false
	}
	if !strings.HasPrefix(head, releasePleasePrefix) &&
		!slices.ContainsFunc(pr.Labels, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), releasePendingLabel) }) {
		return false
	}
	return r.pol.managed(releasetrain.ReleasePleaseComponent(pr.HeadRef))
}

// ---- persistence ----

// put persists next when it differs from the stored row and reports whether
// next is now durable (written, or already stored as is).
func (r *prRun) put(ctx context.Context, next hubstore.ReleasePR) bool {
	prev, had := r.rows[next.PRNumber]
	if had {
		next.UpdatedAt = prev.UpdatedAt
		if reflect.DeepEqual(prev, next) {
			return true
		}
	}
	next.UpdatedAt = r.now
	if err := r.m.Store.UpsertReleasePR(ctx, next); err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: recording release PR: %w", next.PRNumber, err))
		return false
	}
	r.rows[next.PRNumber] = next
	r.changed = true
	return true
}

func (r *prRun) audit(ctx context.Context, action string, number int, outcome, reason string, detail map[string]any) {
	if detail == nil {
		detail = map[string]any{}
	}
	detail["number"] = number
	raw, _ := json.Marshal(detail)
	if _, err := r.m.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: r.now.UTC(), ActorRole: "system", ActorName: r.m.actor(), HubRepoID: r.repo.HubRepoID,
		Action: action, Target: "#" + strconv.Itoa(number), Outcome: outcome, Reason: reason, DetailJSON: string(raw),
	}); err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: auditing %s: %w", number, action, err))
	}
}

func (r *prRun) wake(kind string, row hubstore.ReleasePR, summary, dedupPart string) {
	target := "#" + strconv.Itoa(row.PRNumber)
	r.wakes = append(r.wakes, supervisorflows.WakeException{
		Kind: kind, Severity: supervisorflows.WakeActionable, Repo: r.repo.HubRepoID, Target: target,
		Summary: supervisorflows.Scrub(summary, 400),
		Facts: map[string]any{
			"number": row.PRNumber, "head_ref": row.HeadRef, "head_sha": row.HeadSHA, "component": row.Component,
			"version": row.Version, "url": row.URL, "error": row.LastError,
		},
		DedupKey: strings.Join([]string{ReleasePRsFlowName, kind, r.repo.HubRepoID, target, dedupPart}, "|"),
	})
}

// fail records row as failed and wakes once per transition into it.
func (r *prRun) fail(ctx context.Context, row hubstore.ReleasePR, msg, dedupPart string, notify bool) hubstore.ReleasePR {
	row.State, row.LastError = hubstore.ReleasePRFailed, msg
	if r.put(ctx, row) && notify {
		r.wake(WakeReleasePRFailed, row, fmt.Sprintf("Release PR #%d (%s) failed: %s", row.PRNumber, row.HeadRef, msg), dedupPart)
		r.audit(ctx, AuditActionReleasePRFailed, row.PRNumber, hubstore.AuditFailed, msg, nil)
	}
	return row
}

// ---- verification of merged releases ----

type releasePRViewForge interface {
	ViewRelease(ctx context.Context, repo hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error)
}

func releasePRTag(row hubstore.ReleasePR) string {
	version := strings.TrimPrefix(strings.TrimSpace(row.Version), "v")
	if version == "" {
		return ""
	}
	if row.Component != "" {
		return row.Component + "-v" + version
	}
	return "v" + version
}

func (r *prRun) verify(ctx context.Context, row hubstore.ReleasePR) error {
	wasFailed := row.State == hubstore.ReleasePRFailed
	if row.MergeSHA == "" {
		_, sha, merged, err := r.m.Forge.GetPR(ctx, r.repo, row.PRNumber)
		if err != nil {
			return r.m.forgeError(err, r.now)
		}
		if merged && sha != "" {
			row.MergeSHA = sha
			r.put(ctx, row)
		}
	}
	hasRun := false
	if row.MergeSHA != "" {
		runs, err := r.m.Forge.WorkflowRunsForSHA(ctx, r.repo, row.MergeSHA)
		if err != nil {
			return r.m.forgeError(err, r.now)
		}
		if run, ok := newestRun(runs, r.pol.workflow()); ok {
			hasRun = true
			if strings.EqualFold(run.Status, "completed") {
				row.ReleaseRunID = strconv.FormatInt(run.DatabaseID, 10)
				row.ReleaseRunURL = run.URL
				if strings.EqualFold(run.Conclusion, "success") {
					row.State, row.LastError = hubstore.ReleasePRReleased, ""
					if r.put(ctx, row) {
						r.audit(ctx, AuditActionReleasePRReleased, row.PRNumber, hubstore.AuditOK, "release workflow succeeded",
							map[string]any{"run_url": run.URL, "merge_sha": row.MergeSHA})
					}
					return nil
				}
				if !wasFailed {
					r.fail(ctx, row, "release workflow "+r.pol.workflow()+" concluded "+scrubText(run.Conclusion), "run-"+row.ReleaseRunID, true)
				}
				return nil
			}
		}
	}
	if wasFailed && !hasRun {
		if viewer, ok := r.m.Forge.(releasePRViewForge); ok {
			if tag := releasePRTag(row); tag != "" {
				rel, err := viewer.ViewRelease(ctx, r.repo, tag)
				if err != nil {
					if rateLimit(err) != nil {
						return r.m.forgeError(err, r.now)
					}
				} else if rel != nil && !rel.Draft && len(rel.Assets) > 0 {
					row.State, row.LastError = hubstore.ReleasePRReleased, ""
					if r.put(ctx, row) {
						r.audit(ctx, AuditActionReleasePRReleased, row.PRNumber, hubstore.AuditOK, "published release and assets verified",
							map[string]any{"tag": tag, "merge_sha": row.MergeSHA})
					}
					return nil
				}
			}
		}
	}
	if !wasFailed && row.MergedAt != nil && r.now.Sub(*row.MergedAt) >= r.pol.timeout() {
		r.fail(ctx, row, fmt.Sprintf("release workflow %s did not finish within %s", r.pol.workflow(), r.pol.timeout()), "timeout", true)
	}
	return nil
}

// newestRun is the newest run of the named workflow.
func newestRun(runs []github.WorkflowRun, workflow string) (github.WorkflowRun, bool) {
	var best github.WorkflowRun
	found := false
	for _, run := range runs {
		if !strings.EqualFold(run.WorkflowName, workflow) {
			continue
		}
		if !found || run.CreatedAt.After(best.CreatedAt) || (run.CreatedAt.Equal(best.CreatedAt) && run.DatabaseID > best.DatabaseID) {
			best, found = run, true
		}
	}
	return best, found
}

// ---- reconciliation of PRs that left the open list ----

func (r *prRun) reconcile(ctx context.Context, row hubstore.ReleasePR) error {
	pr, mergeSHA, merged, err := r.m.Forge.GetPR(ctx, r.repo, row.PRNumber)
	if err != nil {
		return r.m.forgeError(err, r.now)
	}
	switch {
	case merged:
		at := r.now
		row.State, row.MergeSHA, row.MergedAt, row.ApprovalID, row.LastError = hubstore.ReleasePRVerifyingRelease, mergeSHA, &at, "", ""
		r.put(ctx, row)
		r.trainChanged = true
		r.withdraw(ctx, row.PRNumber, "")
	case pr.Mergeable != "":
		// Hydrated, so still open (the list was incomplete): leave it be.
	case row.State == hubstore.ReleasePRNudged:
		// A nudge closed the PR and its reopen failed: retry it once, then
		// let the next tick judge the PR as any other.
		if err := r.m.Forge.ReopenPR(ctx, r.repo, row.PRNumber); err != nil {
			if rateLimit(err) != nil {
				return r.m.forgeError(err, r.now)
			}
			r.fail(ctx, row, "reopen after nudge failed: "+scrubError(err), "reopen:"+row.HeadSHA, true)
			return nil
		}
		row.State, row.LastError = hubstore.ReleasePRAwaitingCI, ""
		r.put(ctx, row)
	default:
		r.withdraw(ctx, row.PRNumber, "")
		if err := r.m.Store.DeleteReleasePR(ctx, r.repo.HubRepoID, row.PRNumber); err != nil {
			return fmt.Errorf("deleting release PR: %w", err)
		}
		delete(r.rows, row.PRNumber)
		r.changed = true
	}
	return nil
}

// withdraw withdraws the pending release-pr-merge cards of PR number except
// keepID.
func (r *prRun) withdraw(ctx context.Context, number int, keepID string) {
	pending, err := r.m.Store.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID, Kind: supervisorflows.ReleasePRMergeApprovalKind, Status: hubstore.ApprovalPending,
	})
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: listing approvals: %w", number, err))
		return
	}
	target := "#" + strconv.Itoa(number)
	for _, a := range pending {
		if a.TargetRef != target || a.ApprovalID == keepID {
			continue
		}
		err := r.m.Store.WithdrawApproval(ctx, a.ApprovalID, r.m.actor(), "PR closed, merged, or updated to a new head SHA", r.now)
		switch {
		case err == nil:
			r.approvalsChanged = true
		case errors.Is(err, hubstore.ErrApprovalNotPending):
		default:
			r.errs = append(r.errs, fmt.Errorf("#%d: withdrawing approval %s: %w", number, a.ApprovalID, err))
		}
	}
}

// claimedElsewhere reports whether the live row of PR number moved to a merge
// state (merging, verifying_release, released) that this run did not itself
// record: the Hub's approval-triggered merge can do so mid-tick, and this
// run's stale view must not overwrite it. A failed read also reports true.
func (r *prRun) claimedElsewhere(ctx context.Context, number int) bool {
	live, err := r.m.Store.GetReleasePR(ctx, r.repo.HubRepoID, number)
	if errors.Is(err, hubstore.ErrNotFound) {
		return false
	}
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: re-reading release PR: %w", number, err))
		return true
	}
	switch live.State {
	case hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease, hubstore.ReleasePRReleased:
		return r.rows[number].State != live.State
	}
	return false
}

// ---- one open Release Please PR ----

func ciState(checks string) string {
	switch strings.ToUpper(strings.TrimSpace(checks)) {
	case "SUCCESS":
		return "success"
	case "FAILURE":
		return "failure"
	case "PENDING":
		return "pending"
	}
	return "unknown"
}

func bumpKind(c releasetrain.Classification) string {
	switch c {
	case releasetrain.ClassReleasePatch:
		return hubstore.ReleasePRBumpPatch
	case releasetrain.ClassReleaseMinor:
		return hubstore.ReleasePRBumpMinor
	}
	return hubstore.ReleasePRBumpMajor
}

var releasePRVersion = regexp.MustCompile(`^v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)$`)

// titleVersion is the first semver token of a Release Please title.
func titleVersion(title string) string {
	for _, tok := range strings.FieldsFunc(title, func(c rune) bool { return strings.ContainsRune(" \t,;()[]/:", c) }) {
		if m := releasePRVersion.FindStringSubmatch(tok); m != nil {
			return m[1]
		}
	}
	return ""
}

func (r *prRun) base(ctx context.Context, pr supervisorforge.PRSummary) (string, error) {
	if sha, ok := r.baseSHA[pr.BaseRef]; ok {
		if sha != "" {
			return sha, nil
		}
		return pr.BaseSHA, nil
	}
	sha, err := r.m.Forge.BranchHeadSHA(ctx, r.repo, pr.BaseRef)
	if err != nil {
		if rateLimit(err) != nil {
			return "", r.m.forgeError(err, r.now)
		}
		r.baseSHA[pr.BaseRef] = ""
		return pr.BaseSHA, nil
	}
	r.baseSHA[pr.BaseRef] = sha
	return sha, nil
}

func (r *prRun) approvalID(pr supervisorforge.PRSummary) string {
	// The hub's decide path and the Renovate adapter key a card by HubRepoID.
	return supervisorflows.ReleasePRApprovalID(r.repo.HubRepoID, pr.Number, pr.HeadSHA)
}

type singleGateRevoker interface {
	revokeRunSingleGate(ctx context.Context, hubRepoID, runID, planID, reason string) bool
}

func (r *prRun) revokeSingleGateIfNeeded(ctx context.Context) {
	if r.plan == nil || r.plan.RunID == "" || strings.TrimSpace(r.plan.SingleGateRevokedReason) == "" {
		return
	}
	if revoker, ok := r.m.Plans.(singleGateRevoker); ok {
		revoker.revokeRunSingleGate(ctx, r.repo.HubRepoID, r.plan.RunID, r.plan.PlanID, r.plan.SingleGateRevokedReason)
	}
}

// revokeSingleGateOnBaseDrift persists the single_gate revocation when the
// live default-branch tip (or the Release PR's base) has moved off the
// grant's approved main SHA: a new commit landed there after approval. It is
// called only after BranchHeadSHA succeeded, so a transient forge error never
// revokes; a stale or missing PR base on an unmoved tip opens the card
// without revoking. revokeRunSingleGate is a succeeded->cancelled CAS, so the
// revocation is persisted and audited once and stays sticky for the plan.
func (r *prRun) revokeSingleGateOnBaseDrift(ctx context.Context, pr supervisorforge.PRSummary, liveBase string) {
	if r.plan == nil || r.plan.RunID == "" {
		return
	}
	approved := strings.TrimSpace(r.plan.SingleGateMainSHA)
	if approved == "" {
		return
	}
	tip := strings.TrimSpace(liveBase)
	if tip == "" || strings.EqualFold(tip, approved) {
		tip = strings.TrimSpace(pr.BaseSHA)
	}
	if tip == "" || strings.EqualFold(tip, approved) {
		return
	}
	revoker, ok := r.m.Plans.(singleGateRevoker)
	if !ok {
		return
	}
	reason := fmt.Sprintf("new commit %s on %s invalidated approved head SHA %s", shortSHA(tip), pr.BaseRef, shortSHA(approved))
	if revoker.revokeRunSingleGate(ctx, r.repo.HubRepoID, r.plan.RunID, r.plan.PlanID, reason) {
		r.trainChanged = true
	}
}

func (r *prRun) handle(ctx context.Context, pr supervisorforge.PRSummary) error {
	prev, tracked := r.rows[pr.Number]
	if tracked {
		switch prev.State {
		case hubstore.ReleasePRVerifyingRelease, hubstore.ReleasePRReleased:
			return nil // merged; the open list is stale
		case hubstore.ReleasePRMerging:
			if r.inFlight(prev) {
				return nil // a merge call is in progress
			}
		case hubstore.ReleasePRFailed:
			// A merge the forge refused stays refused until the head moves.
			if prev.HeadSHA == pr.HeadSHA && strings.HasPrefix(prev.LastError, releasePRMergeFailedPrefix) {
				return nil
			}
		}
	}
	component := releasetrain.ReleasePleaseComponent(pr.HeadRef)
	class := releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels})
	next := prev
	next.HubRepoID, next.PRNumber = r.repo.HubRepoID, pr.Number
	headMoved := tracked && prev.HeadSHA != "" && prev.HeadSHA != pr.HeadSHA
	switch {
	case !tracked:
		next.State, next.FirstSeenAt = hubstore.ReleasePRDiscovered, r.now
	case headMoved:
		// New content: restart the clocks and forget the old approval.
		next.FirstSeenAt, next.State, next.ApprovalID, next.LastError = r.now, hubstore.ReleasePRDiscovered, "", ""
		r.withdraw(ctx, pr.Number, r.approvalID(pr))
	}
	next.HeadRef, next.BaseRef, next.Component, next.Version = pr.HeadRef, pr.BaseRef, component, titleVersion(pr.Title)
	next.BumpKind, next.Title, next.URL, next.HeadSHA, next.BaseSHA = bumpKind(class), pr.Title, pr.URL, pr.HeadSHA, pr.BaseSHA
	next.CIState, next.Mergeable, next.MergeStateStatus = ciState(pr.ChecksState), pr.Mergeable, pr.MergeStateStatus
	if pr.ChecksHeld {
		next.CIState = "unknown" // held for approval: no job has run
	}
	// Whatever the checks below decide is persisted on the way out; the ones
	// that touch the forge persist first.
	defer func() {
		if r.claimedElsewhere(ctx, pr.Number) {
			return
		}
		r.put(ctx, next)
	}()

	status := strings.ToUpper(strings.TrimSpace(pr.MergeStateStatus))
	mergeable := strings.ToUpper(strings.TrimSpace(pr.Mergeable))

	// Branch conflicts: a BEHIND branch is mergeable and needs no update.
	if mergeable == "CONFLICTING" || status == "DIRTY" {
		return r.conflict(ctx, pr, &next, "")
	}

	// CI.
	if next.CIState == "unknown" && (pr.ChecksHeld || !r.pol.AllowNoChecks) &&
		r.now.Sub(next.FirstSeenAt) >= r.m.nudgeAfter() && next.NudgeSHA != pr.HeadSHA {
		return r.nudge(ctx, pr, &next)
	}
	if next.CIState == "failure" {
		next = r.fail(ctx, next, "required checks are failing", "ci:"+pr.HeadSHA, next.State != hubstore.ReleasePRFailed)
		return nil
	}
	// Only the release PR of the run whose failed soak set the hold passes it.
	role := r.plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels)
	if ok, _ := releasetrain.CheckHold(r.hold, r.plan.RunIDFor(role)); !ok {
		next.State, next.LastError = hubstore.ReleasePRHeld, "release hold is set"
		return nil
	}
	if ready, _, _ := releasetrain.CheckMergeReadinessWithOptions(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus, r.pol.AllowNoChecks); !ready {
		next.State, next.LastError = hubstore.ReleasePRAwaitingCI, ""
		if !tracked || headMoved {
			next.State = hubstore.ReleasePRDiscovered
		}
		return nil
	}
	next.LastError = ""

	// Persist any single_gate revocation or live default-branch tip drift
	// before r.attest can hold the PR, so drift observed on an unrebased
	// Release PR is always durably revoked.
	if r.plan != nil && strings.TrimSpace(r.plan.SingleGateRevokedReason) != "" &&
		(role == releasetrain.PlanRoleRelease || strings.EqualFold(component, strings.TrimSpace(r.plan.Component))) {
		r.revokeSingleGateIfNeeded(ctx)
	}
	var (
		liveBase        string
		liveBaseErr     error
		liveBaseChecked bool
	)
	if r.plan != nil && role == releasetrain.PlanRoleRelease && class != releasetrain.ClassReleaseMajor && r.plan.SingleGate {
		liveBase, liveBaseErr = r.m.Forge.BranchHeadSHA(ctx, r.repo, pr.BaseRef)
		liveBaseChecked = true
		if liveBaseErr == nil &&
			(strings.TrimSpace(pr.BaseSHA) == "" ||
				!strings.EqualFold(strings.TrimSpace(liveBase), strings.TrimSpace(pr.BaseSHA)) ||
				!strings.EqualFold(strings.TrimSpace(pr.BaseSHA), strings.TrimSpace(r.plan.SingleGateMainSHA))) {
			r.revokeSingleGateOnBaseDrift(ctx, pr, liveBase)
		}
	}

	// Pre-release qualification: the exact head must be attested.
	readiness, held, err := r.attest(ctx, pr, &next, component, class)
	if held {
		return err
	}

	// Post-revocation fail-closed: once a single_gate grant is invalidated,
	// persist the revocation if still pending and require an explicit human
	// card for every non-major Release PR for that plan even under
	// release_pr_merge = "auto".
	if r.plan != nil && strings.TrimSpace(r.plan.SingleGateRevokedReason) != "" &&
		(role == releasetrain.PlanRoleRelease || strings.EqualFold(component, strings.TrimSpace(r.plan.Component))) {
		r.revokeSingleGateIfNeeded(ctx)
		if class != releasetrain.ClassReleaseMajor {
			return r.requestApproval(ctx, pr, &next, "single-gate-invalidated")
		}
	}

	// The release run's own release PR merges on its approved plan's
	// authority, card or not; a major release still asks a person.
	if role == releasetrain.PlanRoleRelease && class != releasetrain.ClassReleaseMajor {
		if r.plan.SingleGate {
			if !liveBaseChecked {
				liveBase, liveBaseErr = r.m.Forge.BranchHeadSHA(ctx, r.repo, pr.BaseRef)
			}
			if liveBaseErr != nil {
				cmp.Or(r.m.Log, slog.Default()).Warn("single-gate base verification unavailable; falling back to release-pr-merge card",
					"repo", r.repo.HubRepoID, "pr", pr.Number, "plan_id", r.plan.PlanID, "err", liveBaseErr)
				return r.requestApproval(ctx, pr, &next, "single-gate-invalidated")
			}
			if strings.TrimSpace(pr.BaseSHA) == "" ||
				!strings.EqualFold(strings.TrimSpace(liveBase), strings.TrimSpace(pr.BaseSHA)) ||
				!strings.EqualFold(strings.TrimSpace(pr.BaseSHA), strings.TrimSpace(r.plan.SingleGateMainSHA)) {
				r.revokeSingleGateOnBaseDrift(ctx, pr, liveBase)
				return r.requestApproval(ctx, pr, &next, "single-gate-invalidated")
			}
		}
		_, planOK, planReason := releasetrain.CheckPlanAuthorization(r.plan, r.planPR(pr, class))
		if !planOK {
			if planReason == releasetrain.ReasonSingleGateRevoked || planReason == releasetrain.ReasonSingleGateHeadMismatch {
				return r.requestApproval(ctx, pr, &next, "single-gate-invalidated")
			}
			next.State, next.LastError = hubstore.ReleasePRHeld, "release plan "+r.plan.PlanID+": "+planReason
			return nil
		}
		if r.owner != nil {
			next.State, next.LastError = hubstore.ReleasePRHeld, "release owned by "+r.owner.OwnerName
			return nil
		}
		return r.merge(ctx, pr, &next, class, readiness)
	}

	// Ready: a person or the manager merges.
	if class == releasetrain.ClassReleaseMajor || r.pol.mergeMode(component) != ReleasePRMergeAuto {
		gate := "human-policy"
		if class == releasetrain.ClassReleaseMajor {
			gate = "major-release"
		}
		return r.requestApproval(ctx, pr, &next, gate)
	}
	if r.owner != nil {
		next.State, next.LastError = hubstore.ReleasePRHeld, "release owned by "+r.owner.OwnerName
		return nil
	}
	return r.merge(ctx, pr, &next, class, readiness)
}

// attest consults the attestation gate: held is true (the row recorded held
// with the reason) unless pr's exact head is qualified. readiness is the gate
// the merge request carries so CheckMerge enforces it too.
func (r *prRun) attest(ctx context.Context, pr supervisorforge.PRSummary, next *hubstore.ReleasePR, component string, class releasetrain.Classification) (readiness *releasetrain.ReadinessGate, held bool, err error) {
	if r.m.Attestation == nil {
		return nil, false, nil
	}
	v, err := r.m.Attestation.CheckReleasePR(ctx, r.repo, ReleasePRCheck{
		Number:    pr.Number,
		Component: component,
		HeadSHA:   pr.HeadSHA,
		BaseRef:   pr.BaseRef,
		BaseSHA:   pr.BaseSHA,
	}, class, r.observedAt)
	if err != nil {
		next.State, next.LastError = hubstore.ReleasePRHeld, "RC attestation unavailable: "+scrubError(err)
		return nil, true, err
	}
	if !v.Satisfied {
		next.State, next.LastError = hubstore.ReleasePRHeld, scrubText(v.Reason)
		return nil, true, nil
	}
	return v.Readiness, false, nil
}

// conflict records a branch that cannot take its base: failed, one wake per
// (head, base) pair.
func (r *prRun) conflict(ctx context.Context, pr supervisorforge.PRSummary, next *hubstore.ReleasePR, msg string) error {
	baseSHA, err := r.base(ctx, pr)
	if err != nil {
		return err
	}
	if r.plan != nil && r.plan.SingleGate &&
		r.plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels) == releasetrain.PlanRoleRelease {
		r.revokeSingleGateOnBaseDrift(ctx, pr, baseSHA)
	}
	pair := pr.HeadSHA + ":" + baseSHA
	if msg == "" {
		msg = "merge conflict with " + pr.BaseRef
	}
	announce := next.State != hubstore.ReleasePRFailed || next.SyncPair != pair
	next.SyncPair = pair
	next.State, next.LastError = hubstore.ReleasePRFailed, msg
	if announce && r.put(ctx, *next) {
		r.wake(WakeReleasePRConflict, *next, fmt.Sprintf("Release PR #%d (%s) conflicts with %s; resolve it by hand", pr.Number, pr.HeadRef, pr.BaseRef), pair)
	}
	return nil
}

// nudge closes and reopens a PR with no CI signal, once per head SHA. The
// nudge is persisted before the forge is touched, so a restart or a failed
// reopen never repeats it.
func (r *prRun) nudge(ctx context.Context, pr supervisorforge.PRSummary, next *hubstore.ReleasePR) error {
	at := r.now
	staged := *next
	staged.NudgeSHA, staged.NudgedAt, staged.State, staged.LastError = pr.HeadSHA, &at, hubstore.ReleasePRNudged, ""
	if !r.put(ctx, staged) {
		return nil // not durable: do not touch the forge, keep the old state
	}
	*next = staged
	if err := r.m.Forge.ClosePR(ctx, r.repo, pr.Number, releasePRNudgeComment); err != nil {
		// The PR stays open: the nudge is spent, nothing to reopen.
		next.State = hubstore.ReleasePRAwaitingCI
		if rateLimit(err) != nil {
			return r.m.forgeError(err, r.now)
		}
		next.LastError = "nudge close failed: " + scrubError(err)
		r.audit(ctx, AuditActionReleasePRNudge, pr.Number, hubstore.AuditFailed, next.LastError, map[string]any{"head_sha": pr.HeadSHA})
		return nil
	}
	if err := r.m.Forge.ReopenPR(ctx, r.repo, pr.Number); err != nil {
		if rateLimit(err) != nil {
			return r.m.forgeError(err, r.now)
		}
		// Stays nudged: reconcile retries the reopen of the closed PR.
		next.LastError = "nudge reopen failed: " + scrubError(err)
		r.audit(ctx, AuditActionReleasePRNudge, pr.Number, hubstore.AuditFailed, next.LastError, map[string]any{"head_sha": pr.HeadSHA})
		return nil
	}
	next.State = hubstore.ReleasePRAwaitingCI
	r.audit(ctx, AuditActionReleasePRNudge, pr.Number, hubstore.AuditOK, "closed and reopened once to trigger CI", map[string]any{"head_sha": pr.HeadSHA})
	return nil
}

// requestApproval ensures the PR's deterministic release-pr-merge card.
func (r *prRun) requestApproval(ctx context.Context, pr supervisorforge.PRSummary, next *hubstore.ReleasePR, gate string) error {
	id := r.approvalID(pr)
	details, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
		Repo: r.repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, MergeMethod: string(r.pol.method()),
		Component: next.Component, Version: next.Version, BumpKind: next.BumpKind, URL: pr.URL, Gate: gate,
	})
	if err != nil {
		return fmt.Errorf("marshaling approval details: %w", err)
	}
	summary := fmt.Sprintf("Merge Release Please PR #%d (%s): %s", pr.Number, gate, supervisorflows.Scrub(pr.Title, 160))
	_, err = r.m.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: r.repo.HubRepoID, Kind: supervisorflows.ReleasePRMergeApprovalKind,
		TargetRef: "#" + strconv.Itoa(pr.Number), Summary: summary, DetailsJSON: string(details), CreatedAt: r.now,
	})
	switch {
	case err == nil:
		r.approvalsChanged = true
	case errors.Is(err, hubstore.ErrApprovalExists):
	default:
		return fmt.Errorf("raising approval card: %w", err)
	}
	next.State, next.ApprovalID = hubstore.ReleasePRAwaitingApproval, id
	return nil
}

// readyChecks is the checks state of a PR that passed
// CheckMergeReadinessWithOptions under the repository's policy: green, also
// when allow_no_checks admitted a PR without checks.
const readyChecks = "SUCCESS"

// planPR is pr, ready to merge, as the release plan authorization checks it.
func (r *prRun) planPR(pr supervisorforge.PRSummary, class releasetrain.Classification) releasetrain.PlanPR {
	return releasetrain.PlanPR{
		Number: pr.Number, HeadRef: pr.HeadRef, Labels: pr.Labels, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Class: class, ChecksState: readyChecks,
	}
}

// merge merges a ready PR unattended unless another release of the repository
// is still in flight.
func (r *prRun) merge(ctx context.Context, pr supervisorforge.PRSummary, next *hubstore.ReleasePR, class releasetrain.Classification, readiness *releasetrain.ReadinessGate) error {
	if r.inflight {
		next.State = hubstore.ReleasePRAwaitingCI
		return nil
	}
	// The snapshot is older than the forge reads: a person may have held,
	// taken or frozen the release since.
	why, openCard, err := r.stillAllowed(ctx, pr, class)
	if err != nil {
		return fmt.Errorf("re-reading the release's holds, plan and owner: %w", err)
	}
	if openCard {
		r.revokeSingleGateIfNeeded(ctx)
		return r.requestApproval(ctx, pr, next, "single-gate-invalidated")
	}
	if why != "" {
		next.State, next.LastError = hubstore.ReleasePRHeld, why
		return nil
	}
	req := hubcloseout.MergeRequest{
		Number: pr.Number, HeadSHA: pr.HeadSHA, Method: r.pol.method(), Title: pr.Title, PRLabels: pr.Labels,
		HeadRef: pr.HeadRef, BaseRef: pr.BaseRef, BaseSHA: pr.BaseSHA,
		Mode: releasetrain.Mode(r.rt.Mode), ReleaseHold: r.rt.ReleaseHold,
		HoldRunID: r.hold.RunID, HoldSetByHub: r.hold.SetByHub,
		Plan: r.plan, ChecksState: readyChecks,
		ReleaseReadiness: readiness,
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		next.State, next.LastError = hubstore.ReleasePRHeld, scrubError(err)
		return nil
	}
	// The Hub's approval-triggered merge may have claimed the slot since
	// the snapshot too.
	live, err := r.m.Store.ListReleasePRs(ctx, hubstore.ReleasePRFilter{
		HubRepoID: r.repo.HubRepoID,
		States:    []string{hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease},
	})
	if err != nil {
		return fmt.Errorf("re-reading in-flight release PRs: %w", err)
	}
	if slices.ContainsFunc(live, r.inFlight) {
		r.inflight = true
		next.State = hubstore.ReleasePRAwaitingCI
		return nil
	}
	staged := *next
	staged.State, staged.LastError = hubstore.ReleasePRMerging, ""
	if !r.put(ctx, staged) {
		return nil // not durable: do not merge, keep the old state
	}
	*next = staged
	r.inflight = true
	err = r.m.Forge.MergePR(ctx, r.repo, req)
	switch {
	case err == nil:
		at := r.now
		next.State, next.MergedAt, next.MergeSHA, next.ApprovalID = hubstore.ReleasePRVerifyingRelease, &at, "", ""
		// A card raised before the plan took the PR over must not outlive
		// the merge: verifying_release rows are never reconciled.
		r.withdraw(ctx, pr.Number, "")
		r.trainChanged = true
		detail := map[string]any{"head_sha": pr.HeadSHA}
		if r.plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels) == releasetrain.PlanRoleRelease {
			detail["authority"], detail["plan_id"], detail["run_id"] = "release-plan", r.plan.PlanID, r.plan.RunID
			if r.plan.SingleGate {
				detail["authority"] = "release-plan-single-gate"
				detail["approval_mode"] = ReleaseApprovalModeSingleGate
				detail["auto_approved"] = true
				detail["grant_approval_id"] = r.plan.SingleGatePlanApprovalID
				detail["approved_by"] = r.plan.SingleGateApprovedBy
				detail["approved_main_sha"] = r.plan.SingleGateMainSHA
				cmp.Or(r.m.Log, slog.Default()).Info("single-gate release PR auto-merged",
					"repo", r.repo.HubRepoID, "pr", pr.Number, "plan_id", r.plan.PlanID,
					"grant_approval_id", r.plan.SingleGatePlanApprovalID, "approved_by", r.plan.SingleGateApprovedBy,
					"approved_main_sha", r.plan.SingleGateMainSHA)
			}
		}
		r.audit(ctx, AuditActionReleasePRMerge, pr.Number, hubstore.AuditOK, "merged "+class.String(), detail)
	case errors.Is(err, hubcloseout.ErrMergeBlocked):
		r.inflight = false
		next.State, next.LastError = hubstore.ReleasePRHeld, scrubError(err)
	case rateLimit(err) != nil:
		r.inflight = false
		next.State = hubstore.ReleasePRAwaitingCI
		return r.m.forgeError(err, r.now)
	default:
		r.inflight = false
		msg := releasePRMergeFailedPrefix + scrubError(err)
		r.audit(ctx, AuditActionReleasePRMerge, pr.Number, hubstore.AuditFailed, msg, map[string]any{"head_sha": pr.HeadSHA})
		*next = r.fail(ctx, *next, msg, "merge:"+pr.HeadSHA, true)
	}
	return nil
}

// scrubText is s without secrets or control characters, bounded.
func scrubText(s string) string {
	return supervisorflows.Scrub(redact.Secrets(s), maxSyncErrorBytes)
}
