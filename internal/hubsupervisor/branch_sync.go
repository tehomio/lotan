package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Branch-sync names and defaults.
const (
	// BranchSyncFlowName is the flow name of the branch syncer's wakes and
	// the Host's run slot.
	BranchSyncFlowName = "branch-sync"
	// WakeBranchSyncConflict reports a held pull request whose branch cannot
	// take its base.
	WakeBranchSyncConflict = "branch-sync-conflict"
	// DefaultBranchSyncInterval is the syncer's cadence.
	DefaultBranchSyncInterval = 5 * time.Minute
	// DefaultBranchSyncMaxUpdatesPerRepo is retained for config compatibility;
	// the syncer no longer calls update-branch.
	DefaultBranchSyncMaxUpdatesPerRepo = 5
	// DefaultBranchSyncCooldown is retained for config compatibility; the
	// syncer no longer calls update-branch.
	DefaultBranchSyncCooldown = 2 * time.Minute

	// AuditActionPRSync is the audit action of a branch-sync attempt (kept
	// for audit-log compatibility; the manual update-branch endpoint writes it).
	AuditActionPRSync = "pr.sync"

	maxSyncErrorBytes = 512
)

// BranchSyncStore is the part of the store the syncer uses.
type BranchSyncStore interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ReleaseTrainReader
	ListPRSyncStates(ctx context.Context, hubRepoID string) ([]hubstore.PRSyncState, error)
	UpsertPRSyncState(ctx context.Context, st hubstore.PRSyncState) error
	PrunePRSyncStates(ctx context.Context, hubRepoID string, keepNumbers []int) error
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ BranchSyncStore = hubstore.Store(nil)

// BranchSyncForge is the read-only forge the syncer watches through;
// *hubforge.PullRequestsAdapter implements it.
type BranchSyncForge interface {
	ListOpenPRs(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
	BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)
}

// BranchSyncer watches held pull requests for merge conflicts. A pull request
// is held when the release train would not auto-merge it (patch-only for a
// capability or unclassified change, or a release_hold) or carries the
// needs-human label. Drafts, Release Please PRs and dependency-update PRs
// (Deps) are never touched.
//
// With release control (Plans), a pull request the approved release plan
// names, as an item or as one of its run's fix PRs, is watched too, draft or
// not. Its conflict is not left to a person: Fixes files and drains a
// conflict fix bead per try and the syncer wakes a person only after
// MaxReleaseConflictTries tries did not resolve it.
//
// It never updates a branch: a BEHIND branch with no conflict is left alone,
// since GitHub squash-merges it directly. A CONFLICTING or DIRTY branch is
// recorded in hub_pr_sync_state for its (head, base) pair and wakes once per
// pair. A conflict that has since resolved (the PR is MERGEABLE, whether CLEAN
// or BEHIND) is cleared. A rate limit pauses the whole syncer until the
// forge's retry time. The manual update-branch endpoint is unaffected.
type BranchSyncer struct {
	Store BranchSyncStore
	Forge BranchSyncForge
	// Deps matches the dependency-update PRs the syncer leaves alone.
	Deps     releasetrain.DepMatcher
	OnChange func(hubRepoID string)
	// Plans resolves each repository's release plan authorization; nil
	// means release control is off.
	Plans ReleasePlanSource
	// Fixes files the conflict fix beads of planned pull requests; nil
	// wakes a person for them as for any held pull request.
	Fixes *ReleaseFixBeads
	// MaxUpdatesPerRepo, Cooldown and Actor are retained so existing wiring
	// keeps compiling; the syncer no longer calls update-branch, so it reads
	// none of them.
	MaxUpdatesPerRepo int
	Cooldown          time.Duration
	Actor             string
	Now               func() time.Time
	Log               *slog.Logger

	mu         sync.Mutex
	retryAfter time.Time
}

func (b *BranchSyncer) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *BranchSyncer) backingOff(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Before(b.retryAfter)
}

func (b *BranchSyncer) backOff(until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.retryAfter) {
		b.retryAfter = until
	}
}

func (b *BranchSyncer) changed(hubRepoID string) {
	if b.OnChange != nil {
		b.OnChange(hubRepoID)
	}
}

// errStopTick ends a tick after a forge rate limit.
var errStopTick = errors.New("branch sync: rate limited")

// Tick syncs every repository once. A failing repository does not stop the
// others; the errors are joined. A rate-limited forge ends the tick cleanly
// and pauses the syncer until its retry time.
func (b *BranchSyncer) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	now := b.now()
	if b.backingOff(now) {
		return nil, nil
	}
	repos, err := b.Store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var wakes []supervisorflows.WakeException
	var errs []error
	for _, repo := range repos {
		w, err := b.repo(ctx, repo, now)
		wakes = append(wakes, w...)
		stop := errors.Is(err, errStopTick)
		if err = dropStop(err); err != nil {
			errs = append(errs, fmt.Errorf("branch sync %s: %w", repo.HubRepoID, err))
		}
		if stop {
			break
		}
	}
	return wakes, errors.Join(errs...)
}

// dropStop is err without errStopTick, which only ends a tick.
func dropStop(err error) error {
	if err == nil || !errors.Is(err, errStopTick) {
		return err
	}
	var kept []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			if !errors.Is(e, errStopTick) {
				kept = append(kept, e)
			}
		}
	}
	return errors.Join(kept...)
}

// syncRun is one repository's pass.
type syncRun struct {
	b       *BranchSyncer
	repo    hubstore.Repo
	now     time.Time
	states  map[int]hubstore.PRSyncState
	baseSHA map[string]string
	plan    *releasetrain.PlanAuthorization
	wakes   []supervisorflows.WakeException
	errs    []error
}

func (b *BranchSyncer) repo(ctx context.Context, repo hubstore.Repo, now time.Time) ([]supervisorflows.WakeException, error) {
	rt, err := releaseTrain(ctx, b.Store, repo.HubRepoID)
	if err != nil {
		return nil, err
	}
	plan, err := releasePlan(ctx, b.Plans, repo)
	if err != nil {
		return nil, err
	}
	prs, err := b.Forge.ListOpenPRs(ctx, repo)
	if err != nil {
		return nil, b.forgeError(err, now)
	}
	open := make([]int, 0, len(prs))
	for _, pr := range prs {
		open = append(open, pr.Number)
	}
	if err := b.Store.PrunePRSyncStates(ctx, repo.HubRepoID, open); err != nil {
		return nil, fmt.Errorf("pruning sync state: %w", err)
	}
	list, err := b.Store.ListPRSyncStates(ctx, repo.HubRepoID)
	if err != nil {
		return nil, fmt.Errorf("reading sync state: %w", err)
	}
	run := &syncRun{b: b, repo: repo, now: now, states: map[int]hubstore.PRSyncState{}, baseSHA: map[string]string{}, plan: plan}
	for _, st := range list {
		run.states[st.PRNumber] = st
	}

	var needAction []supervisorforge.PRSummary
	for _, pr := range prs {
		if !b.eligible(rt, plan, pr) {
			continue
		}
		if conflicting(pr) {
			needAction = append(needAction, pr)
			continue
		}
		if strings.EqualFold(strings.TrimSpace(pr.Mergeable), "MERGEABLE") {
			run.clearResolved(ctx, pr)
		}
	}
	for _, pr := range needAction {
		if err := run.act(ctx, pr); err != nil {
			if errors.Is(err, errStopTick) {
				return run.wakes, errors.Join(append(run.errs, err)...)
			}
			run.errs = append(run.errs, err)
		}
	}
	return run.wakes, errors.Join(run.errs...)
}

func conflicting(pr supervisorforge.PRSummary) bool {
	return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
		strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
}

// eligible reports whether the syncer looks after pr: a PR the release plan
// names as an item or fix, or a non-draft PR that is not Release Please's nor
// a dependency bump, and that the release train holds or a person must merge.
func (b *BranchSyncer) eligible(rt hubstore.ReleaseTrain, plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary) bool {
	if planned(plan, pr) {
		return true
	}
	if pr.Draft || releasetrain.IsReleasePleasePR(pr.HeadRef, pr.Labels) || b.Deps.Matches(pr.Author, pr.Labels) {
		return false
	}
	class := releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels})
	if ok, _ := releasetrain.AllowsMerge(releasetrain.Mode(rt.Mode), rt.ReleaseHold, class); !ok {
		return true
	}
	return slices.ContainsFunc(pr.Labels, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), "needs-human") })
}

// clearResolved marks a stored conflict or failure of a now mergeable PR synced,
// preserving ConflictNotified so a transient CONFLICTING -> MERGEABLE -> CONFLICTING
// flicker at the same (head, base) pair does not emit a duplicate wake.
func (r *syncRun) clearResolved(ctx context.Context, pr supervisorforge.PRSummary) {
	prev, ok := r.states[pr.Number]
	if !ok || (prev.Status == hubstore.PRSyncSynced && prev.HeadSHA == pr.HeadSHA) {
		return
	}
	if prev.Status == hubstore.PRSyncConflict && r.b.Fixes != nil && r.plan != nil && plannedRole(r.plan, pr) {
		// Reset even while the approval is briefly invalid: tries belong to
		// the conflict, not to the approval.
		// The conflict is resolved: its tries no longer count.
		if err := r.b.Fixes.ConflictResolved(ctx, r.repo.HubRepoID, r.plan.PlanID, pr.Number); err != nil {
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", pr.Number, err))
			return
		}
	}
	baseSHA := pr.BaseSHA
	if baseSHA == "" {
		baseSHA = prev.BaseSHA
	}
	st := hubstore.PRSyncState{
		HubRepoID: r.repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: baseSHA,
		Status: hubstore.PRSyncSynced, ConflictNotified: prev.ConflictNotified,
		LastAttemptAt: prev.LastAttemptAt, LastSyncedAt: prev.LastSyncedAt,
	}
	if r.save(ctx, st) {
		r.b.changed(r.repo.HubRepoID)
	}
}

func (r *syncRun) save(ctx context.Context, st hubstore.PRSyncState) bool {
	if err := r.b.Store.UpsertPRSyncState(ctx, st); err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: recording sync state: %w", st.PRNumber, err))
		return false
	}
	r.states[st.PRNumber] = st
	return true
}

// base is the head commit of pr's base branch, read once per base ref per
// tick; a read that fails falls back to what the PR list reported for pr.
func (r *syncRun) base(ctx context.Context, pr supervisorforge.PRSummary) (string, error) {
	if sha, ok := r.baseSHA[pr.BaseRef]; ok {
		if sha != "" {
			return sha, nil
		}
		return pr.BaseSHA, nil
	}
	sha, err := r.b.Forge.BranchHeadSHA(ctx, r.repo, pr.BaseRef)
	if err != nil {
		if rl := rateLimit(err); rl != nil {
			return "", r.b.forgeError(err, r.now)
		}
		r.baseSHA[pr.BaseRef] = ""
		return pr.BaseSHA, nil
	}
	r.baseSHA[pr.BaseRef] = sha
	return sha, nil
}

// planned reports whether plan, whose approval still stands, names pr as an
// item or one of its run's fixes.
func planned(plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary) bool {
	return plan.ApprovalValid() && plannedRole(plan, pr)
}

// plannedRole reports whether plan names pr as an item or one of its run's
// fixes, whether or not its approval still stands.
func plannedRole(plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary) bool {
	switch plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels) {
	case releasetrain.PlanRoleItem, releasetrain.PlanRoleFix:
		return true
	}
	return false
}

func (r *syncRun) act(ctx context.Context, pr supervisorforge.PRSummary) error {
	baseSHA, err := r.base(ctx, pr)
	if err != nil {
		return err
	}
	prev := r.states[pr.Number]
	if r.b.Fixes != nil && planned(r.plan, pr) {
		return r.plannedConflict(ctx, pr, prev, baseSHA)
	}
	r.conflict(ctx, pr, prev, baseSHA, pr.HeadSHA+":"+baseSHA, "")
	return nil
}

// plannedConflict hands a planned PR's conflict to a conflict fix bead and
// records it; a conflict the beads did not resolve wakes a person once per
// (head, base) pair.
func (r *syncRun) plannedConflict(ctx context.Context, pr supervisorforge.PRSummary, prev hubstore.PRSyncState, baseSHA string) error {
	out, err := r.b.Fixes.Conflict(ctx, r.repo, r.plan, pr, baseSHA)
	if err != nil {
		if rateLimit(err) != nil {
			return r.b.forgeError(err, r.now)
		}
		return fmt.Errorf("#%d: %w", pr.Number, err)
	}
	pair := pr.HeadSHA + ":" + baseSHA
	if out.Escalate {
		msg := fmt.Sprintf("merge conflict with %s; %d conflict fix beads did not resolve it", pr.BaseRef, out.Try)
		r.conflictWith(ctx, pr, prev, baseSHA, pair, msg, r.escalation(pr, baseSHA, out.Try))
		return nil
	}
	msg := fmt.Sprintf("merge conflict with %s; conflict fix bead %s (try %d of %d)", pr.BaseRef, out.BeadID, out.Try, MaxReleaseConflictTries)
	st := hubstore.PRSyncState{
		HubRepoID: r.repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: baseSHA,
		Status: hubstore.PRSyncConflict, ErrorMessage: msg, ConflictNotified: carry(prev, pr.HeadSHA, baseSHA),
		LastAttemptAt: r.now, LastSyncedAt: prev.LastSyncedAt,
	}
	if prev.Status == st.Status && prev.HeadSHA == st.HeadSHA && prev.BaseSHA == st.BaseSHA && prev.ErrorMessage == msg {
		return nil
	}
	if r.save(ctx, st) {
		r.b.changed(r.repo.HubRepoID)
	}
	if out.Filed {
		r.audit(ctx, AuditActionReleaseConflictBead, pr, hubstore.AuditOK, msg, map[string]any{
			"plan_id": r.plan.PlanID, "run_id": r.plan.RunID, "bead": out.BeadID, "try": out.Try,
			"drained": out.Drained, "head_sha": pr.HeadSHA, "base_sha": baseSHA,
		})
	}
	return nil
}

func (r *syncRun) audit(ctx context.Context, action string, pr supervisorforge.PRSummary, outcome, reason string, detail map[string]any) {
	detail["number"] = pr.Number
	raw, _ := json.Marshal(detail)
	if _, err := r.b.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: r.now.UTC(), ActorRole: "system", ActorName: cmp.Or(r.b.Actor, DefaultActor), HubRepoID: r.repo.HubRepoID,
		Action: action, Target: "#" + strconv.Itoa(pr.Number), Outcome: outcome, Reason: reason, DetailJSON: string(raw),
	}); err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: auditing %s: %w", pr.Number, action, err))
	}
}

// escalation is the wake of a planned PR whose conflict fix beads did not
// resolve its conflict.
func (r *syncRun) escalation(pr supervisorforge.PRSummary, baseSHA string, tries int) supervisorflows.WakeException {
	target := "#" + strconv.Itoa(pr.Number)
	return supervisorflows.WakeException{
		Kind: WakeReleaseConflictEscalated, Severity: supervisorflows.WakeEscalate, Repo: r.repo.HubRepoID, Target: target,
		Summary: fmt.Sprintf("Planned PR %s (%s) of release plan %s still conflicts with %s after %d conflict fix beads; resolve it by hand",
			target, pr.HeadRef, r.plan.PlanID, pr.BaseRef, tries),
		Facts: map[string]any{
			"number": pr.Number, "head_ref": pr.HeadRef, "base_ref": pr.BaseRef, "head_sha": pr.HeadSHA, "base_sha": baseSHA,
			"plan_id": r.plan.PlanID, "run_id": r.plan.RunID, "tries": tries,
		},
		DedupKey: strings.Join([]string{BranchSyncFlowName, WakeReleaseConflictEscalated, r.repo.HubRepoID, target, pr.HeadSHA, baseSHA}, "|"),
	}
}

// carry keeps the notified marker while the (head, base) pair is unchanged.
func carry(prev hubstore.PRSyncState, head, base string) string {
	pair := head + ":" + base
	if prev.ConflictNotified == pair {
		return prev.ConflictNotified
	}
	if prev.HeadSHA == head && prev.BaseSHA == base {
		return prev.ConflictNotified
	}
	return ""
}

// conflict records a conflicting pair and wakes once per pair.
func (r *syncRun) conflict(ctx context.Context, pr supervisorforge.PRSummary, prev hubstore.PRSyncState, baseSHA, pair, msg string) {
	r.conflictWith(ctx, pr, prev, baseSHA, pair, msg, r.wake(pr, baseSHA))
}

// conflictWith records a conflicting pair and wakes with wake once per pair.
func (r *syncRun) conflictWith(ctx context.Context, pr supervisorforge.PRSummary, prev hubstore.PRSyncState, baseSHA, pair, msg string, wake supervisorflows.WakeException) {
	notified := carry(prev, pr.HeadSHA, baseSHA)
	if prev.Status == hubstore.PRSyncConflict && prev.HeadSHA == pr.HeadSHA && prev.BaseSHA == baseSHA && notified == pair {
		return // already recorded and announced
	}
	if msg == "" {
		msg = "merge conflict with " + pr.BaseRef
	}
	st := hubstore.PRSyncState{
		HubRepoID: r.repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: baseSHA,
		Status: hubstore.PRSyncConflict, ErrorMessage: msg, ConflictNotified: notified,
		LastAttemptAt: r.now, LastSyncedAt: prev.LastSyncedAt,
	}
	shouldWake := notified != pair
	if shouldWake {
		st.ConflictNotified = pair
	}
	if !r.save(ctx, st) {
		return
	}
	if shouldWake {
		r.wakes = append(r.wakes, wake)
	}
	r.b.changed(r.repo.HubRepoID)
}

func (r *syncRun) wake(pr supervisorforge.PRSummary, baseSHA string) supervisorflows.WakeException {
	target := "#" + strconv.Itoa(pr.Number)
	return supervisorflows.WakeException{
		Kind: WakeBranchSyncConflict, Severity: supervisorflows.WakeActionable, Repo: r.repo.HubRepoID, Target: target,
		Summary: fmt.Sprintf("PR %s (%s) conflicts with %s; resolve it by hand", target, pr.HeadRef, pr.BaseRef),
		Facts: map[string]any{
			"number": pr.Number, "head_ref": pr.HeadRef, "base_ref": pr.BaseRef, "head_sha": pr.HeadSHA, "base_sha": baseSHA,
		},
		DedupKey: strings.Join([]string{BranchSyncFlowName, "conflict", r.repo.HubRepoID, target, pr.HeadSHA, baseSHA}, "|"),
	}
}

func rateLimit(err error) *supervisorforge.RateLimitError {
	var rl *supervisorforge.RateLimitError
	if errors.As(err, &rl) {
		return rl
	}
	return nil
}

// forgeError pauses the syncer on a rate limit (and reports errStopTick) and
// returns any other error unchanged.
func (b *BranchSyncer) forgeError(err error, now time.Time) error {
	rl := rateLimit(err)
	if rl == nil {
		return err
	}
	b.backOff(now.Add(rl.RetryAfter))
	if b.Log != nil {
		b.Log.Warn("branch sync paused by a forge rate limit", "retry_after", rl.RetryAfter)
	}
	return errStopTick
}

func scrubError(err error) string {
	return supervisorflows.Scrub(redact.Secrets(err.Error()), maxSyncErrorBytes)
}
