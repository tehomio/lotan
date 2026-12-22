package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release PR manager names and defaults.
const (
	// ReleasePRsFlowName is the flow name of the manager's wakes and the
	// Host's run slot.
	ReleasePRsFlowName = "release-prs"
	// WakeReleasePRConflict reports a Release Please PR whose branch cannot
	// take its base.
	WakeReleasePRConflict = "release-pr-conflict"
	// WakeReleasePRFailed reports a Release Please PR that failed its CI, its
	// branch update, its merge or its post-merge release workflow.
	WakeReleasePRFailed = "release-pr-failed"

	// DefaultReleasePRsInterval is the manager's cadence.
	DefaultReleasePRsInterval = 2 * time.Minute
	// DefaultReleaseNudgeAfter is how long a PR without checks waits before
	// its one close/reopen nudge.
	DefaultReleaseNudgeAfter = time.Minute
	// DefaultReleaseSyncCooldown is the least gap between update-branch calls
	// for one PR at one (head, base) pair.
	DefaultReleaseSyncCooldown = 2 * time.Minute
	// DefaultReleaseWorkflowName is the release workflow verified after a
	// merge when the policy names none.
	DefaultReleaseWorkflowName = "release-please"
	// DefaultReleaseTimeoutMinutes bounds the post-merge release workflow.
	DefaultReleaseTimeoutMinutes = 45

	// ReleaseModeReleasePlease is the policy mode the manager acts on.
	ReleaseModeReleasePlease = "release-please"
	// ReleaseMergeAuto and ReleaseMergeHuman are the effective merge modes.
	ReleaseMergeAuto  = "auto"
	ReleaseMergeHuman = "human"

	// Audit actions of the manager.
	AuditActionReleasePRSync     = "release_pr.sync"
	AuditActionReleasePRNudge    = "release_pr.nudge"
	AuditActionReleasePRMerge    = "release_pr.merge"
	AuditActionReleasePRReleased = "release_pr.released"
	AuditActionReleasePRFailed   = "release_pr.failed"

	// maxReleaseUpdatesPerTick caps update-branch calls per repo per tick.
	maxReleaseUpdatesPerTick = 3
	// releaseMergingStaleAfter is how long a row may sit in merging while its
	// PR is still open before the merge is treated as lost.
	releaseMergingStaleAfter = 10 * time.Minute
	// reopenAttempts bounds the retries that reopen a nudged PR.
	reopenAttempts = 3

	// reopenFailedPrefix starts the last_error of a row whose nudge closed the
	// PR but could not reopen it; reconcile retries the reopen for such rows.
	reopenFailedPrefix = "nudge reopen failed"
	// conflictPrefix starts the last_error of a row whose PR conflicts with
	// its base.
	conflictPrefix = "merge-conflict"

	releaseNudgeComment = "Closing and reopening once to trigger CI (GITHUB_TOKEN pushes start no workflows)."
)

// ReleaseRepoPolicy is one repository's trusted Release Please policy from
// --supervisor-config. A repository is managed only when Mode is
// "release-please".
type ReleaseRepoPolicy struct {
	Mode string
	// WorkflowName is the release workflow verified after a merge; "" is
	// DefaultReleaseWorkflowName.
	WorkflowName string
	// ReleasePRMerge is the default merge mode, "auto" or "human"; anything
	// but "auto" is human (fail closed).
	ReleasePRMerge string
	AllowNoChecks  bool
	// MergeMethod is squash, merge or rebase; "" is squash.
	MergeMethod string
	// TimeoutMinutes bounds the post-merge workflow; <= 0 is
	// DefaultReleaseTimeoutMinutes.
	TimeoutMinutes int
	// ComponentsAllow, when non-empty, restricts the managed components;
	// ComponentsDeny wins over it.
	ComponentsAllow []string
	ComponentsDeny  []string
	// ComponentMerge overrides ReleasePRMerge per component.
	ComponentMerge map[string]string
}

func (p ReleaseRepoPolicy) workflowName() string {
	if w := strings.TrimSpace(p.WorkflowName); w != "" {
		return w
	}
	return DefaultReleaseWorkflowName
}

func (p ReleaseRepoPolicy) timeout() time.Duration {
	if p.TimeoutMinutes > 0 {
		return time.Duration(p.TimeoutMinutes) * time.Minute
	}
	return DefaultReleaseTimeoutMinutes * time.Minute
}

func (p ReleaseRepoPolicy) mergeMethod() supervisorforge.MergeMethod {
	switch m := supervisorforge.MergeMethod(strings.TrimSpace(p.MergeMethod)); m {
	case supervisorforge.MergeMerge, supervisorforge.MergeRebase, supervisorforge.MergeSquash:
		return m
	}
	return supervisorforge.MergeSquash
}

// manages reports whether the policy leaves component to the manager.
func (p ReleaseRepoPolicy) manages(component string) bool {
	if slices.Contains(p.ComponentsDeny, component) {
		return false
	}
	return len(p.ComponentsAllow) == 0 || slices.Contains(p.ComponentsAllow, component)
}

// mergeMode is the configured merge mode for component: the component
// override, else the repository default; anything but "auto" is "human".
func (p ReleaseRepoPolicy) mergeMode(component string) string {
	mode := p.ReleasePRMerge
	if v, ok := p.ComponentMerge[component]; ok {
		mode = v
	}
	if strings.EqualFold(strings.TrimSpace(mode), ReleaseMergeAuto) {
		return ReleaseMergeAuto
	}
	return ReleaseMergeHuman
}

// ReleasePRStore is the part of the store the manager uses.
type ReleasePRStore interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ReleaseTrainReader
	GetReleasePR(ctx context.Context, hubRepoID string, prNumber int) (hubstore.ReleasePR, error)
	ListReleasePRs(ctx context.Context, f hubstore.ReleasePRFilter) ([]hubstore.ReleasePR, error)
	UpsertReleasePR(ctx context.Context, pr hubstore.ReleasePR) error
	DeleteReleasePR(ctx context.Context, hubRepoID string, prNumber int) error
	ApprovalStore
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ ReleasePRStore = hubstore.Store(nil)

// ReleasePRForge is the forge the manager reads and writes through;
// *hubforge.PullRequestsAdapter implements it.
type ReleasePRForge interface {
	ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
	HydratePRs(ctx context.Context, repo hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error)
	GetPR(ctx context.Context, repo hubstore.Repo, number int) (pr supervisorforge.PRSummary, mergeSHA string, merged bool, err error)
	BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error)
	UpdateBranch(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error
	ClosePR(ctx context.Context, repo hubstore.Repo, number int, comment string) error
	ReopenPR(ctx context.Context, repo hubstore.Repo, number int) error
	MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error
	WorkflowRunsForSHA(ctx context.Context, repo hubstore.Repo, sha string) ([]github.WorkflowRun, error)
}

// ReleasePRManager runs the lifecycle of Release Please PRs on repositories
// whose trusted policy says mode "release-please": it tracks each PR in
// hub_release_prs, brings a BEHIND branch current, nudges CI once per head
// SHA, merges a green patch or minor PR when policy allows it (one PR per
// repository at a time), raises a release-pr-merge approval card for human
// gated or major PRs, and verifies the release workflow after the merge.
//
// Legacy release-bump/* PRs and every PR outside the policy's components are
// never touched. A rate limit pauses the manager until the forge's retry time.
type ReleasePRManager struct {
	Store ReleasePRStore
	Forge ReleasePRForge
	// Policy is the trusted release policy of a repository.
	Policy func(repo hubstore.Repo) ReleaseRepoPolicy
	// OnChange publishes a hub_release_prs change (ChangeReleasePRs).
	OnChange func(hubRepoID string)
	// OnApprovalsChange publishes a release-pr-merge card created or
	// withdrawn (ChangeApprovals).
	OnApprovalsChange func(hubRepoID string)
	// OnReleaseTrainChange publishes a merge (ChangeReleaseTrain).
	OnReleaseTrainChange func(hubRepoID string)
	// NudgeAfter is how long a PR without checks waits before its nudge;
	// <= 0 is DefaultReleaseNudgeAfter.
	NudgeAfter time.Duration
	// SyncCooldown is the least gap between update-branch calls at an
	// unchanged (head, base) pair; <= 0 is DefaultReleaseSyncCooldown.
	SyncCooldown time.Duration
	// Actor is the audit and decided_by actor; "" is DefaultActor.
	Actor string
	Now   func() time.Time
	Log   *slog.Logger

	mu         sync.Mutex
	retryAfter time.Time
}

func (m *ReleasePRManager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

func (m *ReleasePRManager) nudgeAfter() time.Duration {
	if m.NudgeAfter > 0 {
		return m.NudgeAfter
	}
	return DefaultReleaseNudgeAfter
}

func (m *ReleasePRManager) syncCooldown() time.Duration {
	if m.SyncCooldown > 0 {
		return m.SyncCooldown
	}
	return DefaultReleaseSyncCooldown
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

// Tick manages every release-please repository once. A failing repository
// does not stop the others; the errors are joined. A rate-limited forge ends
// the tick cleanly and pauses the manager until its retry time.
func (m *ReleasePRManager) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	now := m.now()
	if m.backingOff(now) || m.Policy == nil {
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

// errRowMoved reports that a row is now merging, verifying or released in the
// store (a concurrent Hub action moved it), so this pass leaves it alone.
var errRowMoved = errors.New("release PR row moved by a concurrent action")

// settledOrFlying reports whether state is one the manager must never
// overwrite from a stale snapshot.
func settledOrFlying(state string) bool {
	return state == hubstore.ReleasePRMerging || state == hubstore.ReleasePRVerifyingRelease || state == hubstore.ReleasePRReleased
}

// releaseRun is one repository's pass.
type releaseRun struct {
	m       *ReleasePRManager
	repo    hubstore.Repo
	pol     ReleaseRepoPolicy
	rt      hubstore.ReleaseTrain
	now     time.Time
	rows    map[int]hubstore.ReleasePR
	bases   map[string]string // base ref -> head commit; "" when the read failed
	wakes   []supervisorflows.WakeException
	errs    []error
	updates int
}

func (m *ReleasePRManager) repo(ctx context.Context, repo hubstore.Repo, pol ReleaseRepoPolicy, now time.Time) ([]supervisorflows.WakeException, error) {
	rt, err := releaseTrain(ctx, m.Store, repo.HubRepoID)
	if err != nil {
		return nil, err
	}
	list, err := m.Store.ListReleasePRs(ctx, hubstore.ReleasePRFilter{HubRepoID: repo.HubRepoID})
	if err != nil {
		return nil, fmt.Errorf("reading release PRs: %w", err)
	}
	r := &releaseRun{m: m, repo: repo, pol: pol, rt: rt, now: now, rows: map[int]hubstore.ReleasePR{}, bases: map[string]string{}}
	for _, row := range list {
		r.rows[row.PRNumber] = row
	}
	if err := r.run(ctx); err != nil {
		return r.wakes, errors.Join(append(r.errs, err)...)
	}
	return r.wakes, errors.Join(r.errs...)
}

func (r *releaseRun) defaultBranch() string {
	if b := strings.TrimSpace(r.repo.DefaultBranch); b != "" {
		return b
	}
	return "main"
}

// matches reports whether the manager owns pr: it targets the default branch
// and is a Release Please PR by head ref or label. Legacy release-bump/* PRs
// carry neither and are never matched.
func (r *releaseRun) matches(pr supervisorforge.PRSummary) bool {
	if pr.BaseRef != r.defaultBranch() {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(pr.HeadRef), "release-please--") {
		return true
	}
	return slices.ContainsFunc(pr.Labels, func(l string) bool {
		return strings.EqualFold(strings.TrimSpace(l), "autorelease: pending")
	})
}

func (r *releaseRun) run(ctx context.Context) error {
	if err := r.verifyReleases(ctx); err != nil {
		return err
	}
	summaries, err := r.m.Forge.ListOpenPRSummaries(ctx, r.repo)
	if err != nil {
		return r.m.forgeError(err, r.now)
	}
	open := map[int]bool{}
	var matched []supervisorforge.PRSummary
	for _, pr := range summaries {
		open[pr.Number] = true
		if r.matches(pr) && r.pol.manages(releasetrain.ReleasePleaseComponent(pr.HeadRef)) {
			matched = append(matched, pr)
		}
	}
	if len(matched) > 0 {
		if matched, err = r.m.Forge.HydratePRs(ctx, r.repo, matched); err != nil {
			return r.m.forgeError(err, r.now)
		}
	}
	if err := r.reconcile(ctx, open); err != nil {
		return err
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := r.seenAt(matched[i]), r.seenAt(matched[j])
		if !a.Equal(b) {
			return a.Before(b)
		}
		return matched[i].Number < matched[j].Number
	})
	keep := map[string]bool{}
	for _, pr := range matched {
		keep[supervisorflows.ReleasePRApprovalID(r.repo.HubRepoID, pr.Number, pr.HeadSHA)] = true
		err := r.handle(ctx, pr)
		if errors.Is(err, errStopTick) {
			return err
		}
		if err != nil && !errors.Is(err, errRowMoved) {
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", pr.Number, err))
		}
		if settledOrFlying(r.rows[pr.Number].State) {
			// A merge is under way or done: its card must not stay pending.
			delete(keep, supervisorflows.ReleasePRApprovalID(r.repo.HubRepoID, pr.Number, pr.HeadSHA))
		}
	}
	r.withdrawStale(ctx, keep)
	return nil
}

// seenAt is when pr was first seen: its row's first_seen_at, or now.
func (r *releaseRun) seenAt(pr supervisorforge.PRSummary) time.Time {
	if row, ok := r.rows[pr.Number]; ok && !row.FirstSeenAt.IsZero() {
		return row.FirstSeenAt
	}
	return r.now
}

// ---- persistence, audit, wakes ----

// rowKey is the comparable content of a row; full adds the bookkeeping that
// is persisted but not shown.
func rowKey(p hubstore.ReleasePR, full bool) string {
	t := func(v *time.Time) string {
		if v == nil {
			return ""
		}
		return strconv.FormatInt(v.UnixNano(), 10)
	}
	parts := []string{
		p.HeadRef, p.BaseRef, p.Component, p.Version, p.BumpKind, p.Title, p.URL, p.HeadSHA, p.BaseSHA, p.State,
		p.CIState, p.Mergeable, p.MergeStateStatus, p.ApprovalID, p.MergeSHA, p.ReleaseRunID, p.ReleaseRunURL,
		p.ReleaseTag, p.LastError,
	}
	if full {
		parts = append(parts, strconv.FormatInt(p.FirstSeenAt.UnixNano(), 10), p.NudgeSHA, t(p.NudgedAt), p.SyncPair,
			strconv.Itoa(p.SyncAttempts), t(p.LastSyncAt), t(p.MergedAt))
	}
	return strings.Join(parts, "\x00")
}

// save writes row when it differs from what is stored and publishes the
// change when something the Hub shows moved.
func (r *releaseRun) save(ctx context.Context, row hubstore.ReleasePR) error {
	prev, had := r.rows[row.PRNumber]
	if had && rowKey(prev, true) == rowKey(row, true) {
		return nil
	}
	if !had || !settledOrFlying(prev.State) {
		// The snapshot may be stale: never overwrite a live merge or a
		// finished release written since it was read.
		if err := r.reload(ctx, row.PRNumber); err != nil {
			return err
		}
		if cur, ok := r.rows[row.PRNumber]; ok && settledOrFlying(cur.State) {
			return errRowMoved
		}
		prev, had = r.rows[row.PRNumber]
	}
	row.UpdatedAt = r.now
	if err := r.m.Store.UpsertReleasePR(ctx, row); err != nil {
		return fmt.Errorf("recording release PR #%d: %w", row.PRNumber, err)
	}
	r.rows[row.PRNumber] = row
	if !had || rowKey(prev, false) != rowKey(row, false) {
		r.m.changed(r.repo.HubRepoID)
	}
	return nil
}

// reload refreshes the snapshot of one row from the store.
func (r *releaseRun) reload(ctx context.Context, number int) error {
	row, err := r.m.Store.GetReleasePR(ctx, r.repo.HubRepoID, number)
	switch {
	case err == nil:
		r.rows[number] = row
	case errors.Is(err, hubstore.ErrNotFound):
		delete(r.rows, number)
	default:
		return fmt.Errorf("reading release PR #%d: %w", number, err)
	}
	return nil
}

func (m *ReleasePRManager) changed(hubRepoID string) {
	if m.OnChange != nil {
		m.OnChange(hubRepoID)
	}
}

func (r *releaseRun) approvalsChanged() {
	if r.m.OnApprovalsChange != nil {
		r.m.OnApprovalsChange(r.repo.HubRepoID)
	}
}

func (r *releaseRun) audit(ctx context.Context, action string, row hubstore.ReleasePR, outcome, reason string, extra map[string]any) {
	detail := map[string]any{"number": row.PRNumber, "head_sha": row.HeadSHA, "component": row.Component, "version": row.Version}
	for k, v := range extra {
		detail[k] = v
	}
	raw, _ := json.Marshal(detail)
	if _, err := r.m.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: r.now, ActorRole: "system", ActorName: r.m.actor(), HubRepoID: r.repo.HubRepoID,
		Action: action, Target: "#" + strconv.Itoa(row.PRNumber), Outcome: outcome, Reason: reason, DetailJSON: string(raw),
	}); err != nil {
		r.errs = append(r.errs, fmt.Errorf("#%d: auditing %s: %w", row.PRNumber, action, err))
	}
}

func (r *releaseRun) wake(kind string, row hubstore.ReleasePR, summary string, dedup ...string) {
	target := "#" + strconv.Itoa(row.PRNumber)
	r.wakes = append(r.wakes, supervisorflows.WakeException{
		Kind: kind, Severity: supervisorflows.WakeActionable, Repo: r.repo.HubRepoID, Target: target,
		Summary: summary,
		Facts: map[string]any{
			"number": row.PRNumber, "head_ref": row.HeadRef, "head_sha": row.HeadSHA, "component": row.Component,
			"version": row.Version, "state": row.State, "error": row.LastError,
		},
		DedupKey: strings.Join(append([]string{ReleasePRsFlowName, kind, r.repo.HubRepoID, target}, dedup...), "|"),
	})
}

// fail records row as failed, audits it and wakes once.
func (r *releaseRun) fail(ctx context.Context, row hubstore.ReleasePR, msg string, dedup ...string) error {
	row.State = hubstore.ReleasePRFailed
	row.LastError = msg
	if err := r.save(ctx, row); err != nil {
		return err
	}
	r.audit(ctx, AuditActionReleasePRFailed, row, hubstore.AuditFailed, msg, nil)
	r.wake(WakeReleasePRFailed, row, fmt.Sprintf("Release PR #%d (%s) failed: %s", row.PRNumber, row.HeadRef, msg), dedup...)
	return nil
}

// ---- post-merge verification ----

func (r *releaseRun) sorted(states ...string) []hubstore.ReleasePR {
	var out []hubstore.ReleasePR
	for _, row := range r.rows {
		if slices.Contains(states, row.State) {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PRNumber < out[j].PRNumber })
	return out
}

// verifyReleases settles every row in verifying_release: it resolves the merge
// commit when unknown, then reads the release workflow's newest run on it.
func (r *releaseRun) verifyReleases(ctx context.Context) error {
	for _, row := range r.sorted(hubstore.ReleasePRVerifyingRelease) {
		if err := r.verify(ctx, row); err != nil {
			if errors.Is(err, errStopTick) {
				return err
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: %w", row.PRNumber, err))
		}
	}
	return nil
}

func (r *releaseRun) verify(ctx context.Context, row hubstore.ReleasePR) error {
	if row.MergeSHA == "" {
		_, sha, merged, err := r.m.Forge.GetPR(ctx, r.repo, row.PRNumber)
		if err != nil {
			if rateLimit(err) != nil {
				return r.m.forgeError(err, r.now)
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: resolving merge commit: %w", row.PRNumber, err))
		} else if merged && sha != "" {
			row.MergeSHA = sha
			if err := r.save(ctx, row); err != nil {
				return err
			}
		}
	}
	if row.MergeSHA != "" {
		runs, err := r.m.Forge.WorkflowRunsForSHA(ctx, r.repo, row.MergeSHA)
		if err != nil {
			if rateLimit(err) != nil {
				return r.m.forgeError(err, r.now)
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: reading release workflow runs: %w", row.PRNumber, err))
		} else if run, ok := newestRun(runs, r.pol.workflowName()); ok && run.Status == "completed" {
			row.ReleaseRunID = strconv.FormatInt(run.DatabaseID, 10)
			row.ReleaseRunURL = run.URL
			if run.Conclusion == "success" {
				row.State = hubstore.ReleasePRReleased
				row.LastError = ""
				if err := r.save(ctx, row); err != nil {
					return err
				}
				r.audit(ctx, AuditActionReleasePRReleased, row, hubstore.AuditOK, "release workflow succeeded", map[string]any{"run_url": run.URL})
				return nil
			}
			return r.fail(ctx, row, fmt.Sprintf("release workflow %q concluded %s", run.WorkflowName, run.Conclusion), row.MergeSHA)
		}
	}
	started := row.UpdatedAt
	if row.MergedAt != nil {
		started = *row.MergedAt
	}
	if r.now.Sub(started) >= r.pol.timeout() {
		return r.fail(ctx, row, fmt.Sprintf("release workflow %q did not complete within %d minutes", r.pol.workflowName(), int(r.pol.timeout()/time.Minute)), row.MergeSHA)
	}
	return nil
}

// newestRun is the highest-id run of the workflow named name.
func newestRun(runs []github.WorkflowRun, name string) (github.WorkflowRun, bool) {
	var best github.WorkflowRun
	found := false
	for _, run := range runs {
		if !strings.EqualFold(strings.TrimSpace(run.WorkflowName), name) {
			continue
		}
		if !found || run.DatabaseID > best.DatabaseID {
			best, found = run, true
		}
	}
	return best, found
}

// ---- reconciliation of PRs that left the open list ----

// reconcile settles tracked rows whose PR is no longer open: a merged PR moves
// to verifying_release, a closed one is dropped.
func (r *releaseRun) reconcile(ctx context.Context, open map[int]bool) error {
	for _, row := range r.sorted(hubstore.ReleasePRDiscovered, hubstore.ReleasePRSyncing, hubstore.ReleasePRNudged,
		hubstore.ReleasePRAwaitingCI, hubstore.ReleasePRAwaitingApproval, hubstore.ReleasePRMerging,
		hubstore.ReleasePRFailed, hubstore.ReleasePRHeld) {
		if open[row.PRNumber] || (row.State == hubstore.ReleasePRFailed && row.MergedAt != nil) {
			continue
		}
		_, sha, merged, err := r.m.Forge.GetPR(ctx, r.repo, row.PRNumber)
		if err != nil {
			if rateLimit(err) != nil {
				return r.m.forgeError(err, r.now)
			}
			r.errs = append(r.errs, fmt.Errorf("#%d: reading closed PR: %w", row.PRNumber, err))
			continue
		}
		if merged {
			now := r.now
			row.State = hubstore.ReleasePRVerifyingRelease
			row.MergeSHA = sha
			row.MergedAt = &now
			row.LastError = ""
			if err := r.save(ctx, row); err != nil {
				if !errors.Is(err, errRowMoved) {
					r.errs = append(r.errs, err)
				}
				continue
			}
			r.audit(ctx, AuditActionReleasePRMerge, row, hubstore.AuditOK, "merged outside the manager", nil)
			if r.m.OnReleaseTrainChange != nil {
				r.m.OnReleaseTrainChange(r.repo.HubRepoID)
			}
			continue
		}
		if row.State == hubstore.ReleasePRFailed && strings.HasPrefix(row.LastError, reopenFailedPrefix) {
			// The nudge closed this PR and could not reopen it: keep the row
			// (it holds nudge_sha) and retry the reopen.
			if err := r.recoverReopen(ctx, row); err != nil {
				if errors.Is(err, errStopTick) {
					return err
				}
				// The failure was announced once; do not repeat it every tick.
				if r.m.Log != nil {
					r.m.Log.Warn("release PR reopen retry failed", "pr", row.PRNumber, "err", err)
				}
			}
			continue
		}
		if err := r.m.Store.DeleteReleasePR(ctx, r.repo.HubRepoID, row.PRNumber); err != nil {
			r.errs = append(r.errs, fmt.Errorf("#%d: pruning closed PR: %w", row.PRNumber, err))
			continue
		}
		delete(r.rows, row.PRNumber)
		r.m.changed(r.repo.HubRepoID)
	}
	return nil
}

// recoverReopen retries the reopen of a PR a nudge closed; on success the row
// goes back to nudged so the PR flows on once its CI runs.
func (r *releaseRun) recoverReopen(ctx context.Context, row hubstore.ReleasePR) error {
	if err := r.m.Forge.ReopenPR(ctx, r.repo, row.PRNumber); err != nil {
		if rateLimit(err) != nil {
			return r.m.forgeError(err, r.now)
		}
		return fmt.Errorf("reopening nudged PR: %w", err)
	}
	row.State, row.LastError = hubstore.ReleasePRNudged, ""
	if err := r.save(ctx, row); err != nil {
		if errors.Is(err, errRowMoved) {
			return nil
		}
		return err
	}
	r.audit(ctx, AuditActionReleasePRNudge, row, hubstore.AuditOK, "reopened after a failed nudge", nil)
	return nil
}

// withdrawStale withdraws every pending release-pr-merge card of the repo that
// is not in keep: its PR closed, merged or moved to a new head SHA.
func (r *releaseRun) withdrawStale(ctx context.Context, keep map[string]bool) {
	pending, err := r.m.Store.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: r.repo.HubRepoID, Kind: supervisorflows.ReleasePRMergeApprovalKind, Status: hubstore.ApprovalPending,
	})
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("listing release-pr-merge cards: %w", err))
		return
	}
	changed := false
	for _, a := range pending {
		if keep[a.ApprovalID] {
			continue
		}
		err := r.m.Store.WithdrawApproval(ctx, a.ApprovalID, r.m.actor(), "PR closed, merged, or updated to a new head SHA", r.now)
		if errors.Is(err, hubstore.ErrApprovalNotPending) {
			continue
		}
		if err != nil {
			r.errs = append(r.errs, fmt.Errorf("withdrawing %s: %w", a.ApprovalID, err))
			continue
		}
		changed = true
	}
	if changed {
		r.approvalsChanged()
	}
}

// ---- per-PR lifecycle ----

var versionToken = regexp.MustCompile(`v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)`)

func bumpKind(c releasetrain.Classification) string {
	switch c {
	case releasetrain.ClassReleasePatch:
		return hubstore.ReleasePRBumpPatch
	case releasetrain.ClassReleaseMinor:
		return hubstore.ReleasePRBumpMinor
	}
	return hubstore.ReleasePRBumpMajor
}

func ciState(checks string) string {
	if c := strings.ToLower(strings.TrimSpace(checks)); c != "" {
		return c
	}
	return "unknown"
}

func ciUnknown(checks string) bool {
	c := strings.ToUpper(strings.TrimSpace(checks))
	return c == "" || c == "UNKNOWN"
}

// handle advances one open Release Please PR by at most one lifecycle step.
func (r *releaseRun) handle(ctx context.Context, pr supervisorforge.PRSummary) error {
	if err := r.reload(ctx, pr.Number); err != nil {
		return err
	}
	row, tracked := r.rows[pr.Number]
	switch row.State {
	case hubstore.ReleasePRReleased, hubstore.ReleasePRVerifyingRelease:
		return nil
	case hubstore.ReleasePRMerging:
		if r.now.Sub(row.UpdatedAt) < releaseMergingStaleAfter {
			return nil
		}
		return r.fail(ctx, row, "merge did not complete", row.HeadSHA)
	}
	headMoved := tracked && row.HeadSHA != "" && row.HeadSHA != pr.HeadSHA
	// A failure sticks to its head SHA, except a CI failure that has cleared.
	ciCleared := row.CIState == "failure" && !strings.EqualFold(pr.ChecksState, "FAILURE")
	reopened := strings.HasPrefix(row.LastError, reopenFailedPrefix)
	if tracked && !headMoved && row.State == hubstore.ReleasePRFailed && !ciCleared && !reopened {
		return nil
	}
	if !tracked {
		row = hubstore.ReleasePR{HubRepoID: r.repo.HubRepoID, PRNumber: pr.Number, State: hubstore.ReleasePRDiscovered, FirstSeenAt: r.now}
	}
	if headMoved {
		row.FirstSeenAt = r.now
		row.State = hubstore.ReleasePRDiscovered
		row.ApprovalID = ""
		row.LastError = ""
	}
	if tracked && row.State == hubstore.ReleasePRFailed && (ciCleared || reopened) {
		// A cleared CI failure, or a PR reopened by hand after a failed nudge,
		// is live again.
		row.State = hubstore.ReleasePRDiscovered
		if reopened {
			row.State = hubstore.ReleasePRNudged
		}
		row.LastError = ""
	}
	class := releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels})
	row.HeadRef, row.BaseRef, row.Title, row.URL = pr.HeadRef, pr.BaseRef, pr.Title, pr.URL
	row.HeadSHA, row.BaseSHA = pr.HeadSHA, pr.BaseSHA
	row.Component = releasetrain.ReleasePleaseComponent(pr.HeadRef)
	row.Version = ""
	if m := versionToken.FindStringSubmatch(pr.Title); m != nil {
		row.Version = m[1]
	}
	row.BumpKind = bumpKind(class)
	row.CIState, row.Mergeable, row.MergeStateStatus = ciState(pr.ChecksState), pr.Mergeable, pr.MergeStateStatus

	if strings.EqualFold(pr.Mergeable, "CONFLICTING") || strings.EqualFold(pr.MergeStateStatus, "DIRTY") {
		return r.conflict(ctx, row)
	}
	if strings.EqualFold(pr.MergeStateStatus, "BEHIND") {
		return r.sync(ctx, row, pr)
	}
	if ciUnknown(pr.ChecksState) && !r.pol.AllowNoChecks && row.NudgeSHA != pr.HeadSHA &&
		r.now.Sub(row.FirstSeenAt) >= r.m.nudgeAfter() {
		return r.nudge(ctx, row)
	}
	if strings.EqualFold(pr.ChecksState, "FAILURE") {
		if row.State == hubstore.ReleasePRFailed {
			return nil
		}
		return r.fail(ctx, row, "required checks are failing", row.HeadSHA)
	}
	row.LastError = ""
	if r.rt.ReleaseHold {
		row.State = hubstore.ReleasePRHeld
		return r.save(ctx, row)
	}
	if ok, code, _ := releasetrain.CheckMergeReadinessWithOptions(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus, r.pol.AllowNoChecks); !ok {
		row.State = hubstore.ReleasePRAwaitingCI
		if code == "ci-unknown" {
			row.State = hubstore.ReleasePRDiscovered
			if row.NudgeSHA == pr.HeadSHA {
				row.State = hubstore.ReleasePRNudged
			}
		}
		return r.save(ctx, row)
	}
	major := class == releasetrain.ClassReleaseMajor
	if major || r.pol.mergeMode(row.Component) != ReleaseMergeAuto {
		return r.requestApproval(ctx, row, pr, major)
	}
	if ok, reason := releasetrain.AllowsMerge(releasetrain.Mode(r.rt.Mode), r.rt.ReleaseHold, class); !ok {
		row.State = hubstore.ReleasePRHeld
		row.LastError = reason
		return r.save(ctx, row)
	}
	return r.merge(ctx, row, pr)
}

// conflict records a PR whose branch conflicts with its base as failed and
// wakes once per head SHA; update-branch cannot fix it.
func (r *releaseRun) conflict(ctx context.Context, row hubstore.ReleasePR) error {
	msg := fmt.Sprintf("%s: %s conflicts with %s; resolve it by hand", conflictPrefix, row.HeadRef, row.BaseRef)
	row.State, row.LastError = hubstore.ReleasePRFailed, msg
	if err := r.save(ctx, row); err != nil {
		return err
	}
	r.audit(ctx, AuditActionReleasePRFailed, row, hubstore.AuditFailed, conflictPrefix, nil)
	r.wake(WakeReleasePRConflict, row,
		fmt.Sprintf("Release PR #%d (%s) conflicts with %s; resolve it by hand", row.PRNumber, row.HeadRef, row.BaseRef),
		row.HeadSHA)
	return nil
}

// base is the head commit of baseRef, read once per ref per tick; a failed
// read is remembered as "" and each PR falls back to what its own listing
// reported.
func (r *releaseRun) base(ctx context.Context, baseRef, fallback string) (string, error) {
	if sha, ok := r.bases[baseRef]; ok {
		if sha != "" {
			return sha, nil
		}
		return fallback, nil
	}
	sha, err := r.m.Forge.BranchHeadSHA(ctx, r.repo, baseRef)
	if err != nil {
		if rateLimit(err) != nil {
			return "", r.m.forgeError(err, r.now)
		}
		r.bases[baseRef] = ""
		return fallback, nil
	}
	r.bases[baseRef] = sha
	return sha, nil
}

// sync brings a BEHIND branch current: one update-branch call per (head, base)
// pair, spaced by the cooldown and capped per repository per tick.
func (r *releaseRun) sync(ctx context.Context, row hubstore.ReleasePR, pr supervisorforge.PRSummary) error {
	baseSHA, err := r.base(ctx, pr.BaseRef, pr.BaseSHA)
	if err != nil {
		return err
	}
	pair := pr.HeadSHA + ":" + baseSHA
	if row.SyncPair == pair {
		if row.State == hubstore.ReleasePRFailed || row.SyncAttempts >= 1 ||
			(row.LastSyncAt != nil && r.now.Sub(*row.LastSyncAt) < r.m.syncCooldown()) {
			return r.save(ctx, row)
		}
	} else {
		row.SyncPair, row.SyncAttempts = pair, 0
	}
	if r.updates >= maxReleaseUpdatesPerTick {
		return r.save(ctx, row)
	}
	r.updates++
	err = r.m.Forge.UpdateBranch(ctx, r.repo, pr.Number, pr.HeadSHA)
	now := r.now
	row.SyncAttempts++
	row.LastSyncAt = &now
	switch {
	case err == nil:
		row.State = hubstore.ReleasePRSyncing
		row.LastError = ""
		if err := r.save(ctx, row); err != nil {
			return err
		}
		r.audit(ctx, AuditActionReleasePRSync, row, hubstore.AuditOK, "branch updated", map[string]any{"pair": pair})
	case errors.Is(err, supervisorforge.ErrUpdateBranchConflict):
		row.State = hubstore.ReleasePRFailed
		row.LastError = scrubError(err)
		if err := r.save(ctx, row); err != nil {
			return err
		}
		r.audit(ctx, AuditActionReleasePRSync, row, hubstore.AuditFailed, "merge-conflict", map[string]any{"pair": pair})
		r.wake(WakeReleasePRConflict, row,
			fmt.Sprintf("Release PR #%d (%s) conflicts with %s; resolve it by hand", row.PRNumber, row.HeadRef, row.BaseRef),
			row.HeadSHA, baseSHA)
	case errors.Is(err, supervisorforge.ErrUpdateBranchHeadMismatch):
		// The head moved under the call; the next tick reads the new one.
		row.SyncAttempts--
		row.LastSyncAt = nil
		return r.save(ctx, row)
	case rateLimit(err) != nil:
		return r.m.forgeError(err, r.now)
	default:
		msg := scrubError(err)
		if err := r.fail(ctx, row, "branch update failed: "+msg, row.HeadSHA, baseSHA); err != nil {
			return err
		}
		r.audit(ctx, AuditActionReleasePRSync, row, hubstore.AuditFailed, msg, map[string]any{"pair": pair})
	}
	return nil
}

// nudge closes and reopens a PR once per head SHA so its CI starts (pushes by
// GITHUB_TOKEN start no workflows). The nudge is recorded before the forge is
// called, so a restart or a failed reopen never repeats it for the same head.
func (r *releaseRun) nudge(ctx context.Context, row hubstore.ReleasePR) error {
	now := r.now
	row.NudgeSHA, row.NudgedAt, row.State = row.HeadSHA, &now, hubstore.ReleasePRNudged
	if err := r.save(ctx, row); err != nil {
		return err
	}
	err := r.m.Forge.ClosePR(ctx, r.repo, row.PRNumber, releaseNudgeComment)
	if err != nil {
		return r.nudgeFailed(ctx, row, err)
	}
	for attempt := 1; ; attempt++ {
		if err = r.m.Forge.ReopenPR(ctx, r.repo, row.PRNumber); err == nil {
			break
		}
		if rateLimit(err) != nil || attempt >= reopenAttempts {
			return r.reopenFailed(ctx, row, err)
		}
	}
	r.audit(ctx, AuditActionReleasePRNudge, row, hubstore.AuditOK, "closed and reopened to start CI", nil)
	return nil
}

// reopenFailed records a PR the nudge closed and could not reopen: failed with
// the nudge kept (nudge_sha), one wake, and a reopen retry by reconcile.
func (r *releaseRun) reopenFailed(ctx context.Context, row hubstore.ReleasePR, err error) error {
	r.audit(ctx, AuditActionReleasePRNudge, row, hubstore.AuditFailed, scrubError(err), nil)
	msg := reopenFailedPrefix + ": " + scrubError(err)
	if ferr := r.fail(ctx, row, msg, row.HeadSHA, "reopen"); ferr != nil {
		return ferr
	}
	if rateLimit(err) != nil {
		return r.m.forgeError(err, r.now)
	}
	return nil
}

func (r *releaseRun) nudgeFailed(ctx context.Context, row hubstore.ReleasePR, err error) error {
	r.audit(ctx, AuditActionReleasePRNudge, row, hubstore.AuditFailed, scrubError(err), nil)
	return r.m.forgeError(err, r.now)
}

// requestApproval raises the deterministic release-pr-merge card of a human
// gated or major PR. A card already stored for this head SHA, whatever its
// status, is never reopened.
func (r *releaseRun) requestApproval(ctx context.Context, row hubstore.ReleasePR, pr supervisorforge.PRSummary, major bool) error {
	id := supervisorflows.ReleasePRApprovalID(r.repo.HubRepoID, pr.Number, pr.HeadSHA)
	gate := "human-policy"
	if major {
		gate = "major-release"
	}
	details, err := json.Marshal(supervisorflows.ReleasePRApprovalDetails{
		Repo: r.repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, MergeMethod: string(r.pol.mergeMethod()),
		Component: row.Component, Version: row.Version, BumpKind: row.BumpKind, URL: pr.URL, Gate: gate,
	})
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("Merge Release Please PR #%d", pr.Number)
	if row.Component != "" || row.Version != "" {
		summary += fmt.Sprintf(" (%s)", strings.TrimSpace(row.Component+" "+row.Version))
	}
	_, err = r.m.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID: id, HubRepoID: r.repo.HubRepoID, Kind: supervisorflows.ReleasePRMergeApprovalKind,
		TargetRef: "#" + strconv.Itoa(pr.Number), Summary: summary, DetailsJSON: string(details), CreatedAt: r.now,
	})
	created := err == nil
	switch {
	case created:
	case errors.Is(err, hubstore.ErrApprovalExists):
		if card, gerr := r.m.Store.GetApproval(ctx, id); gerr == nil {
			switch card.Status {
			case hubstore.ApprovalRejected, hubstore.ApprovalWithdrawn:
				row.LastError = "approval " + card.Status + " for this head SHA; waiting for a new commit"
			}
		}
	default:
		return fmt.Errorf("creating release-pr-merge card: %w", err)
	}
	row.State, row.ApprovalID = hubstore.ReleasePRAwaitingApproval, id
	if err := r.save(ctx, row); err != nil {
		return err
	}
	if created {
		r.approvalsChanged()
	}
	return nil
}

// inFlight reports whether a PR of the repository is merging or verifying its
// release: at most one at a time may be.
func (r *releaseRun) inFlight() bool {
	for _, row := range r.rows {
		if row.State == hubstore.ReleasePRMerging || row.State == hubstore.ReleasePRVerifyingRelease {
			return true
		}
	}
	return false
}

// inFlightStored reports whether a PR other than number is merging or
// verifying its release, per the store.
func (r *releaseRun) inFlightStored(ctx context.Context, number int) (bool, error) {
	if r.inFlight() {
		return true, nil
	}
	rows, err := r.m.Store.ListReleasePRs(ctx, hubstore.ReleasePRFilter{
		HubRepoID: r.repo.HubRepoID,
		States:    []string{hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease},
	})
	if err != nil {
		return false, fmt.Errorf("reading in-flight release PRs: %w", err)
	}
	for _, other := range rows {
		if other.PRNumber != number {
			return true, nil
		}
	}
	return false, nil
}

// merge merges a ready PR when no other PR of the repository is in flight.
func (r *releaseRun) merge(ctx context.Context, row hubstore.ReleasePR, pr supervisorforge.PRSummary) error {
	// The snapshot predates the forge calls of this pass: re-read what a
	// concurrent Hub action may have changed before merging.
	busy, err := r.inFlightStored(ctx, row.PRNumber)
	if err != nil {
		return err
	}
	if busy {
		row.State = hubstore.ReleasePRAwaitingCI
		return r.save(ctx, row)
	}
	rt, err := releaseTrain(ctx, r.m.Store, r.repo.HubRepoID)
	if err != nil {
		return err
	}
	r.rt = rt
	if rt.ReleaseHold {
		row.State = hubstore.ReleasePRHeld
		return r.save(ctx, row)
	}
	if ok, reason := releasetrain.AllowsMerge(releasetrain.Mode(rt.Mode), rt.ReleaseHold, releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels})); !ok {
		row.State, row.LastError = hubstore.ReleasePRHeld, reason
		return r.save(ctx, row)
	}
	waiting := row
	row.State = hubstore.ReleasePRMerging
	if err := r.save(ctx, row); err != nil {
		return err
	}
	err = r.m.Forge.MergePR(ctx, r.repo, hubcloseout.MergeRequest{
		Number: pr.Number, HeadSHA: pr.HeadSHA, Method: r.pol.mergeMethod(), Title: pr.Title, PRLabels: pr.Labels,
		HeadRef: pr.HeadRef, Mode: releasetrain.Mode(r.rt.Mode), ReleaseHold: r.rt.ReleaseHold,
	})
	switch {
	case err == nil:
	case rateLimit(err) != nil:
		if serr := r.save(ctx, waiting); serr != nil {
			r.errs = append(r.errs, serr)
		}
		return r.m.forgeError(err, r.now)
	case errors.Is(err, hubcloseout.ErrMergeBlocked):
		waiting.State, waiting.LastError = hubstore.ReleasePRHeld, scrubError(err)
		return r.save(ctx, waiting)
	default:
		msg := "merge failed: " + scrubError(err)
		r.audit(ctx, AuditActionReleasePRMerge, row, hubstore.AuditFailed, msg, nil)
		return r.fail(ctx, row, msg, row.HeadSHA)
	}
	now := r.now
	row.State, row.MergedAt, row.MergeSHA, row.LastError = hubstore.ReleasePRVerifyingRelease, &now, "", ""
	if err := r.save(ctx, row); err != nil {
		return err
	}
	r.audit(ctx, AuditActionReleasePRMerge, row, hubstore.AuditOK, "merged", map[string]any{"method": string(r.pol.mergeMethod())})
	if r.m.OnReleaseTrainChange != nil {
		r.m.OnReleaseTrainChange(r.repo.HubRepoID)
	}
	return nil
}
