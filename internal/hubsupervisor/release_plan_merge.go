package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release plan merge authority (supervisor-release-control design §3, §4
// and §9): the seam through which the release controller tells closeout,
// the branch syncer and the release PR manager what an approved plan
// authorizes, the run-scoped hold, and the conflict and review fix beads of
// planned pull requests.

const (
	// MaxReleaseConflictTries is how many conflict fix beads a planned pull
	// request gets before the conflict escalates to a person.
	MaxReleaseConflictTries = 2
	// WakeReleaseConflictEscalated reports a planned pull request that still
	// conflicts with its base after MaxReleaseConflictTries fix beads.
	WakeReleaseConflictEscalated = "release-conflict-escalated"
	// AuditActionReleaseConflictBead records a filed conflict fix bead.
	AuditActionReleaseConflictBead = "release.conflict_bead"

	labelReleaseConflict = "release-conflict"
	labelReleaseReview   = "release-combined-review"
)

// ReleasePlanSource resolves what the approved release plan of a
// repository's active release run authorizes. The release controller
// implements it; a nil source, or a nil authorization for a repository,
// means release control is off there and nothing changes.
type ReleasePlanSource interface {
	PlanAuthorization(ctx context.Context, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error)
}

// releasePlan is repo's plan authorization, nil when src is nil.
func releasePlan(ctx context.Context, src ReleasePlanSource, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	if src == nil {
		return nil, nil
	}
	a, err := src.PlanAuthorization(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("reading the release plan authorization: %w", err)
	}
	return a, nil
}

// ReleaseHoldReader reads hub_release_train.hold_run_id.
type ReleaseHoldReader interface {
	GetReleaseTrainHoldRunID(ctx context.Context, hubRepoID string) (string, error)
}

var _ ReleaseHoldReader = hubstore.Store(nil)

// ReleaseHoldActors are the updated_by names the hub itself writes to
// hub_release_train: the server's own actor, the supervisor flows' default
// and actor, when set. Only a hold last written by one of them keeps its
// run-scoped exception.
func ReleaseHoldActors(actor string) []string {
	out := []string{hubstore.DefaultHubActor, DefaultActor}
	if a := strings.TrimSpace(actor); a != "" {
		out = append(out, a)
	}
	return out
}

// trainHold is rt's release hold with its run-scoped exception (hold_run_id
// and whether the hub wrote the row last). A train without a hold reads no
// hold_run_id.
func trainHold(ctx context.Context, r ReleaseHoldReader, rt hubstore.ReleaseTrain, actor string) (releasetrain.Hold, error) {
	if !rt.ReleaseHold {
		return releasetrain.Hold{}, nil
	}
	runID, err := r.GetReleaseTrainHoldRunID(ctx, rt.HubRepoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return releasetrain.Hold{}, fmt.Errorf("reading hold_run_id: %w", err)
	}
	return releasetrain.NewHold(true, runID, rt.UpdatedBy, ReleaseHoldActors(actor)...), nil
}

const maxReleaseTrainCASAttempts = 5

// RunHoldStore is the part of the store SetRunHold writes.
type RunHoldStore interface {
	ReleaseTrainReader
	UpsertReleaseTrainRunHold(ctx context.Context, rt hubstore.ReleaseTrain, runID string) error
	UpsertReleaseTrainRunHoldIfUpdatedAt(ctx context.Context, rt hubstore.ReleaseTrain, runID string, expectedUpdatedAt time.Time) error
}

var _ RunHoldStore = hubstore.Store(nil)

// SetRunHold is the freeze of a release run's failed soak (design §9): it
// sets release_hold and patch-only with reason as the hub's own actor and
// names runID in hold_run_id, so only that run's fix and release pull
// requests pass the hold. Both are one write: a hold never stands without
// its run, where it would read as a person's.
//
// A person's hold always wins: when release_hold is set and the row was
// last written by anyone but the hub (actor and ReleaseHoldActors), the row
// is left unchanged and SetRunHold reports false, so the run never takes
// the hold over and never lifts it later.
//
// SetRunHold uses conditional compare-and-set on hub_release_train.updated_at
// with bounded retry so concurrent writers across hub processes cannot clobber
// a person's hold or deploy_hold.
func SetRunHold(ctx context.Context, st RunHoldStore, hubRepoID, runID, reason, actor string, now time.Time) (bool, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return false, errors.New("release hold: a run id is required")
	}
	for attempt := 0; attempt < maxReleaseTrainCASAttempts; attempt++ {
		rt, err := releaseTrain(ctx, st, hubRepoID)
		if err != nil {
			return false, fmt.Errorf("release hold: reading the release train: %w", err)
		}
		if rt.ReleaseHold && !releasetrain.NewHold(true, "", rt.UpdatedBy, ReleaseHoldActors(actor)...).SetByHub {
			return false, nil
		}
		expectedUpdatedAt := rt.UpdatedAt
		rt.ReleaseHold, rt.Mode = true, hubstore.ModePatchOnly
		rt.HoldReason, rt.UpdatedBy, rt.UpdatedAt = supervisorflows.Scrub(reason, 1024), hubstore.DefaultHubActor, laterThan(now, expectedUpdatedAt)
		err = st.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, rt, runID, expectedUpdatedAt)
		if errors.Is(err, hubstore.ErrReleaseTrainConflict) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("release hold: setting release_hold for run %s: %w", runID, err)
		}
		return true, nil
	}
	return false, fmt.Errorf("release hold: setting release_hold for run %s: %w", runID, hubstore.ErrReleaseTrainConflict)
}

// ReleaseFixBeadTracker files fix beads and finds an unfinished one by
// label; *HubDefectsAdapter implements it.
type ReleaseFixBeadTracker interface {
	ReleaseBeadFiler
	// UnfinishedWithLabel returns the id of an unfinished bead of the
	// repository carrying label, "" when none.
	UnfinishedWithLabel(ctx context.Context, hubRepoID, label string) (string, error)
}

var _ ReleaseFixBeadTracker = (*HubDefectsAdapter)(nil)

// ReleaseFixBeads files and drains the fix beads of a release plan's pull
// requests: one conflict fix bead per try for a planned pull request that
// cannot take its base, escalating after MaxReleaseConflictTries, and one
// fix bead for a failing combined-change review verdict. Every bead carries
// the label dedup:release:<plan>:<pr>:<kind>:<n>, so it is filed once.
type ReleaseFixBeads struct {
	Beads ReleaseFixBeadTracker
	// Relay drains each filed bead into the repository's scheduler; nil
	// only files it.
	Relay supervisorflows.ActionRelay
	// Counters count the conflict beads of each planned pull request and
	// its failed tries since its last conflict was resolved.
	Counters ReleaseConflictCounters
	Now      func() time.Time
}

func (f *ReleaseFixBeads) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// ReleaseConflictCounters is the counter store of the conflict tries;
// hubstore.Store implements it.
type ReleaseConflictCounters interface {
	CounterStore
	ResetCounter(ctx context.Context, scopeKey string, now time.Time) error
}

var _ ReleaseConflictCounters = hubstore.Store(nil)

// ReleaseConflictDedupKey is the dedup key of a planned pull request's seq-th
// conflict fix bead (1-based, counting every conflict of the pull request,
// so each bead's key is unique).
func ReleaseConflictDedupKey(planID string, pr, seq int) string {
	return fmt.Sprintf("release:%s:%d:conflict:%d", strings.TrimSpace(planID), pr, seq)
}

// ReleaseReviewDedupKey is the dedup key of the fix bead of a failing
// combined-change review of a planned pull request at headSHA.
func ReleaseReviewDedupKey(planID string, pr int, headSHA string) string {
	return fmt.Sprintf("release:%s:%d:review:%s", strings.TrimSpace(planID), pr, strings.ToLower(shortSHA(strings.TrimSpace(headSHA))))
}

func conflictCounterKey(hubRepoID, planID string, pr int) string {
	return "release-conflict:" + hubRepoID + ":" + strings.TrimSpace(planID) + ":" + strconv.Itoa(pr)
}

// conflictFailedKey counts the tries since the pull request's last conflict
// was resolved; ConflictResolved resets it.
func conflictFailedKey(hubRepoID, planID string, pr int) string {
	return "release-conflict-tries:" + hubRepoID + ":" + strings.TrimSpace(planID) + ":" + strconv.Itoa(pr)
}

// ConflictResolved records that planned pull request pr takes its base
// again: the tries spent on that conflict no longer count toward an
// escalation, and a later conflict starts at try 1 with a new bead.
func (f *ReleaseFixBeads) ConflictResolved(ctx context.Context, hubRepoID, planID string, pr int) error {
	if f == nil || f.Counters == nil {
		return errors.New("release fix beads: counters are required")
	}
	return f.Counters.ResetCounter(ctx, conflictFailedKey(hubRepoID, planID, pr), f.now())
}

// ConflictTries is how many conflict fix beads were ever filed for planned pull
// request pr of plan planID. A positive count means a merge of the base
// into the branch had conflicts, which requires a combined-change review
// (releasetrain.CombinedChange.SyncConflicted).
func (f *ReleaseFixBeads) ConflictTries(ctx context.Context, hubRepoID, planID string, pr int) (int, error) {
	if f == nil || f.Counters == nil {
		return 0, errors.New("release fix beads: counters are required")
	}
	return f.Counters.GetCounter(ctx, conflictCounterKey(hubRepoID, planID, pr))
}

// ConflictOutcome is what Conflict did for one conflicting planned pull request.
type ConflictOutcome struct {
	// Try is the conflict try in progress or just filed (1-based), or the
	// tries used when Escalate.
	Try int
	// BeadID is the try's fix bead.
	BeadID string
	// Filed reports a bead filed by this call; Drained that it was drained.
	Filed, Drained bool
	// Escalate reports MaxReleaseConflictTries fix beads that did not
	// resolve the conflict: a person must.
	Escalate bool
}

// Conflict handles a planned pull request of plan that cannot take its
// base. While the latest fix bead is unfinished it waits; otherwise it files
// and drains the next try's bead, on the epic branch when the head is an
// epic integration branch, or reports Escalate once MaxReleaseConflictTries
// beads in a row did not resolve this conflict. Tries spent on an earlier
// conflict that was resolved (ConflictResolved) do not count. A bead is filed before
// the try is counted, and filing is idempotent on its fingerprint, so a
// crash between the two never files a try twice.
func (f *ReleaseFixBeads) Conflict(ctx context.Context, repo hubstore.Repo, plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary, baseSHA string) (ConflictOutcome, error) {
	if f == nil || f.Beads == nil || f.Counters == nil {
		return ConflictOutcome{}, errors.New("release fix beads: beads and counters are required")
	}
	if plan == nil || strings.TrimSpace(plan.PlanID) == "" {
		return ConflictOutcome{}, errors.New("release fix beads: a release plan is required")
	}
	if !plan.ApprovalValid() {
		return ConflictOutcome{}, errors.New("release fix beads: the plan's approval does not stand")
	}
	seq, err := f.ConflictTries(ctx, repo.HubRepoID, plan.PlanID, pr.Number)
	if err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: reading conflict beads: %w", err)
	}
	tries, err := f.Counters.GetCounter(ctx, conflictFailedKey(repo.HubRepoID, plan.PlanID, pr.Number))
	if err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: reading conflict tries: %w", err)
	}
	if seq > 0 {
		open, err := f.Beads.UnfinishedWithLabel(ctx, repo.HubRepoID, dedupLabel(ReleaseConflictDedupKey(plan.PlanID, pr.Number, seq)))
		if err != nil {
			return ConflictOutcome{}, fmt.Errorf("release fix beads: %w", err)
		}
		if open != "" {
			// The counted bead drained before it was counted: never drain
			// it again (a drain re-ranks it and undoes a manual removal).
			return ConflictOutcome{Try: max(tries, 1), BeadID: open}, nil
		}
	}
	if tries >= MaxReleaseConflictTries {
		return ConflictOutcome{Try: tries, Escalate: true}, nil
	}
	try, next := tries+1, seq+1
	key := ReleaseConflictDedupKey(plan.PlanID, pr.Number, next)
	meta, _ := json.Marshal(map[string]any{"release_conflict": map[string]any{
		"plan_id": plan.PlanID, "run_id": plan.RunID, "pr": pr.Number, "head_ref": pr.HeadRef,
		"head_sha": pr.HeadSHA, "base_ref": pr.BaseRef, "base_sha": baseSHA, "try": try, "seq": next,
	}})
	desc := fmt.Sprintf(`Pull request #%d (%s) is planned in release plan %s and conflicts with %s (base %s).

Merge origin/%s into %s, resolve every conflict so both sides keep their behavior, run the tests and push the merge to %s. Never rebase or force-push.

This is conflict try %d of %d; after that the release run asks a person. A merge with conflicts needs a combined-change review before the pull request merges.`,
		pr.Number, pr.HeadRef, plan.PlanID, pr.BaseRef, shortSHA(baseSHA), pr.BaseRef, pr.HeadRef, pr.HeadRef, try, MaxReleaseConflictTries)
	spec := supervisorflows.DefectBeadSpec{
		Title:       supervisorflows.Scrub(fmt.Sprintf("Resolve merge conflict of planned PR #%d with %s (try %d of %d)", pr.Number, pr.BaseRef, try, MaxReleaseConflictTries), 200),
		Description: desc, Type: "task", Priority: 1,
		Labels: []string{labelReleaseConflict, dedupLabel(key),
			defects.FingerprintLabel(releaseFingerprint("release-conflict", repo.HubRepoID, plan.PlanID, strconv.Itoa(pr.Number), strconv.Itoa(next)))},
		Parent: epicOf(pr.HeadRef), Metadata: meta,
	}
	id, err := f.Beads.FileDefectBead(ctx, fixTarget(repo), spec)
	if err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: filing conflict try %d: %w", try, err)
	}
	// Drain before counting: a failed drain leaves the counters where they
	// were, so the next tick files the same bead again (idempotent on its
	// fingerprint) and retries the drain.
	out := ConflictOutcome{Try: try, BeadID: id, Filed: true}
	if out.Drained, err = f.drain(ctx, repo, id, fmt.Sprintf("release plan %s: conflict of PR #%d (try %d)", plan.PlanID, pr.Number, try)); err != nil {
		return out, err
	}
	// The bead count goes first: it names the bead to wait on, so a crash
	// before the try count costs at most one extra try, never a second bead.
	if _, err := f.Counters.IncrementCounter(ctx, conflictCounterKey(repo.HubRepoID, plan.PlanID, pr.Number), f.now()); err != nil {
		return out, fmt.Errorf("release fix beads: counting conflict bead %d: %w", next, err)
	}
	if _, err := f.Counters.IncrementCounter(ctx, conflictFailedKey(repo.HubRepoID, plan.PlanID, pr.Number), f.now()); err != nil {
		return out, fmt.Errorf("release fix beads: counting conflict try %d: %w", try, err)
	}
	return out, nil
}

// ReviewFailed files and drains the fix bead of a failing combined-change
// review of planned pull request pr at headSHA with the reviewer's finding,
// once per head: a bead already filed for that head is returned.
func (f *ReleaseFixBeads) ReviewFailed(ctx context.Context, repo hubstore.Repo, plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary, headSHA, finding string) (string, error) {
	if f == nil || f.Beads == nil {
		return "", errors.New("release fix beads: beads are required")
	}
	if plan == nil || strings.TrimSpace(plan.PlanID) == "" {
		return "", errors.New("release fix beads: a release plan is required")
	}
	if strings.TrimSpace(headSHA) == "" {
		return "", errors.New("release fix beads: a review verdict is pinned to a head")
	}
	key := ReleaseReviewDedupKey(plan.PlanID, pr.Number, headSHA)
	if !plan.ApprovalValid() {
		return "", errors.New("release fix beads: the plan's approval does not stand")
	}
	reason := fmt.Sprintf("release plan %s: combined-change review of PR #%d failed", plan.PlanID, pr.Number)
	if open, err := f.Beads.UnfinishedWithLabel(ctx, repo.HubRepoID, dedupLabel(key)); err != nil || open != "" {
		if err != nil {
			return "", err
		}
		// Retry only a drain that never succeeded.
		return open, f.drainOnce(ctx, repo, open, reason)
	}
	finding = supervisorflows.Scrub(strings.TrimSpace(finding), 2000)
	meta, _ := json.Marshal(map[string]any{"release_combined_review": map[string]any{
		"plan_id": plan.PlanID, "run_id": plan.RunID, "pr": pr.Number, "head_ref": pr.HeadRef, "head_sha": headSHA,
	}})
	desc := fmt.Sprintf(`The combined-change review of pull request #%d (%s) at %s failed: together with its base the change does something neither side does alone.

Finding:
%s

Fix it on %s so the combined result is safe, with a test that fails before the fix. The pull request merges only after a passing review of its new head.`,
		pr.Number, pr.HeadRef, shortSHA(headSHA), finding, pr.HeadRef)
	id, err := f.Beads.FileDefectBead(ctx, fixTarget(repo), supervisorflows.DefectBeadSpec{
		Title:       supervisorflows.Scrub(fmt.Sprintf("Fix combined change of planned PR #%d: review failed at %s", pr.Number, shortSHA(headSHA)), 200),
		Description: desc, Type: "bug", Priority: 1,
		Labels: []string{labelReleaseReview, dedupLabel(key),
			defects.FingerprintLabel(releaseFingerprint("release-review", repo.HubRepoID, plan.PlanID, strconv.Itoa(pr.Number), strings.ToLower(headSHA)))},
		Parent: epicOf(pr.HeadRef), Metadata: meta,
	})
	if err != nil {
		return "", fmt.Errorf("release fix beads: filing the review fix bead: %w", err)
	}
	return id, f.drainOnce(ctx, repo, id, reason)
}

func reviewDrainedKey(hubRepoID, beadID string) string {
	return "release-review-drained:" + hubRepoID + ":" + beadID
}

// drainOnce drains bead id unless an earlier call already drained it, and
// records the drain only once it succeeded, so a failed drain is retried
// and a drained bead is never drained again (which would re-rank it and
// undo a manual removal).
func (f *ReleaseFixBeads) drainOnce(ctx context.Context, repo hubstore.Repo, id, reason string) error {
	if f.Counters == nil {
		return errors.New("release fix beads: counters are required")
	}
	key := reviewDrainedKey(repo.HubRepoID, id)
	done, err := f.Counters.GetCounter(ctx, key)
	if err != nil {
		return fmt.Errorf("release fix beads: reading the drain of %s: %w", id, err)
	}
	if done > 0 {
		return nil
	}
	drained, err := f.drain(ctx, repo, id, reason)
	if err != nil || !drained {
		return err
	}
	if _, err := f.Counters.IncrementCounter(ctx, key, f.now()); err != nil {
		return fmt.Errorf("release fix beads: recording the drain of %s: %w", id, err)
	}
	return nil
}

func (f *ReleaseFixBeads) drain(ctx context.Context, repo hubstore.Repo, id, reason string) (bool, error) {
	if f.Relay == nil || id == "" {
		return false, nil
	}
	if err := f.Relay.DrainAdd(ctx, hubClientPrefix+repo.HubRepoID, id, supervisorflows.Scrub(reason, 256)); err != nil {
		return false, fmt.Errorf("release fix beads: draining %s: %w", id, err)
	}
	return true, nil
}

func fixTarget(repo hubstore.Repo) supervisorflows.DefectsTarget {
	return supervisorflows.DefectsTarget{RepoID: repo.HubRepoID, ClientID: hubClientPrefix + repo.HubRepoID}
}

func dedupLabel(key string) string { return "dedup:" + key }

// epicOf is the epic of an epic/<id> head ref, "" for any other branch.
func epicOf(headRef string) string {
	id, ok := strings.CutPrefix(strings.TrimSpace(headRef), "epic/")
	if !ok || !beads.ValidID(id) {
		return ""
	}
	return id
}
