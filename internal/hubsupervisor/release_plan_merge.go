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

// RunHoldStore is the part of the store SetRunHold writes.
type RunHoldStore interface {
	ReleaseTrainReader
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
	SetReleaseTrainHoldRunID(ctx context.Context, hubRepoID, runID string) error
}

var _ RunHoldStore = hubstore.Store(nil)

// SetRunHold is the freeze of a release run's failed soak (design §9): it
// sets release_hold and patch-only with reason as the hub's own actor and
// then names runID in hold_run_id, so only that run's fix and release pull
// requests pass the hold. The hold is written first: if naming the run
// fails, the hold stands without an exception.
func SetRunHold(ctx context.Context, st RunHoldStore, hubRepoID, runID, reason string, now time.Time) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return errors.New("release hold: a run id is required")
	}
	rt, err := releaseTrain(ctx, st, hubRepoID)
	if err != nil {
		return fmt.Errorf("release hold: reading the release train: %w", err)
	}
	rt.ReleaseHold, rt.Mode = true, hubstore.ModePatchOnly
	rt.HoldReason, rt.UpdatedBy, rt.UpdatedAt = supervisorflows.Scrub(reason, 1024), hubstore.DefaultHubActor, now
	if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
		return fmt.Errorf("release hold: setting release_hold: %w", err)
	}
	if err := st.SetReleaseTrainHoldRunID(ctx, hubRepoID, runID); err != nil {
		return fmt.Errorf("release hold: naming run %s: %w", runID, err)
	}
	return nil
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
	// Counters count the conflict tries of each planned pull request.
	Counters CounterStore
	Now      func() time.Time
}

func (f *ReleaseFixBeads) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// ReleaseConflictDedupKey is the dedup key of a planned pull request's
// conflict fix bead for one try.
func ReleaseConflictDedupKey(planID string, pr, try int) string {
	return fmt.Sprintf("release:%s:%d:conflict:%d", strings.TrimSpace(planID), pr, try)
}

// ReleaseReviewDedupKey is the dedup key of the fix bead of a failing
// combined-change review of a planned pull request at headSHA.
func ReleaseReviewDedupKey(planID string, pr int, headSHA string) string {
	return fmt.Sprintf("release:%s:%d:review:%s", strings.TrimSpace(planID), pr, strings.ToLower(shortSHA(strings.TrimSpace(headSHA))))
}

func conflictCounterKey(hubRepoID, planID string, pr int) string {
	return "release-conflict:" + hubRepoID + ":" + strings.TrimSpace(planID) + ":" + strconv.Itoa(pr)
}

// ConflictTries is how many conflict fix beads were filed for planned pull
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
// base. While the current try's fix bead is unfinished it waits; otherwise
// it files and drains the next try's bead, on the epic branch when the head
// is an epic integration branch, or reports Escalate once
// MaxReleaseConflictTries beads did not resolve it. A bead is filed before
// the try is counted, and filing is idempotent on its fingerprint, so a
// crash between the two never files a try twice.
func (f *ReleaseFixBeads) Conflict(ctx context.Context, repo hubstore.Repo, plan *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary, baseSHA string) (ConflictOutcome, error) {
	if f == nil || f.Beads == nil || f.Counters == nil {
		return ConflictOutcome{}, errors.New("release fix beads: beads and counters are required")
	}
	if plan == nil || strings.TrimSpace(plan.PlanID) == "" {
		return ConflictOutcome{}, errors.New("release fix beads: a release plan is required")
	}
	tries, err := f.ConflictTries(ctx, repo.HubRepoID, plan.PlanID, pr.Number)
	if err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: reading conflict tries: %w", err)
	}
	if tries > 0 {
		open, err := f.Beads.UnfinishedWithLabel(ctx, repo.HubRepoID, dedupLabel(ReleaseConflictDedupKey(plan.PlanID, pr.Number, tries)))
		if err != nil {
			return ConflictOutcome{}, fmt.Errorf("release fix beads: %w", err)
		}
		if open != "" {
			return ConflictOutcome{Try: tries, BeadID: open}, nil
		}
	}
	if tries >= MaxReleaseConflictTries {
		return ConflictOutcome{Try: tries, Escalate: true}, nil
	}
	try := tries + 1
	key := ReleaseConflictDedupKey(plan.PlanID, pr.Number, try)
	meta, _ := json.Marshal(map[string]any{"release_conflict": map[string]any{
		"plan_id": plan.PlanID, "run_id": plan.RunID, "pr": pr.Number, "head_ref": pr.HeadRef,
		"head_sha": pr.HeadSHA, "base_ref": pr.BaseRef, "base_sha": baseSHA, "try": try,
	}})
	desc := fmt.Sprintf(`Pull request #%d (%s) is planned in release plan %s and conflicts with %s (base %s).

Merge origin/%s into %s, resolve every conflict so both sides keep their behavior, run the tests and push the merge to %s. Never rebase or force-push.

This is conflict try %d of %d; after that the release run asks a person. A merge with conflicts needs a combined-change review before the pull request merges.`,
		pr.Number, pr.HeadRef, plan.PlanID, pr.BaseRef, shortSHA(baseSHA), pr.BaseRef, pr.HeadRef, pr.HeadRef, try, MaxReleaseConflictTries)
	spec := supervisorflows.DefectBeadSpec{
		Title:       supervisorflows.Scrub(fmt.Sprintf("Resolve merge conflict of planned PR #%d with %s (try %d of %d)", pr.Number, pr.BaseRef, try, MaxReleaseConflictTries), 200),
		Description: desc, Type: "task", Priority: 1,
		Labels: []string{labelReleaseConflict, dedupLabel(key),
			defects.FingerprintLabel(releaseFingerprint("release-conflict", repo.HubRepoID, plan.PlanID, strconv.Itoa(pr.Number), strconv.Itoa(try)))},
		Parent: epicOf(pr.HeadRef), Metadata: meta,
	}
	id, err := f.Beads.FileDefectBead(ctx, fixTarget(repo), spec)
	if err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: filing conflict try %d: %w", try, err)
	}
	if _, err := f.Counters.IncrementCounter(ctx, conflictCounterKey(repo.HubRepoID, plan.PlanID, pr.Number), f.now()); err != nil {
		return ConflictOutcome{}, fmt.Errorf("release fix beads: counting conflict try %d: %w", try, err)
	}
	out := ConflictOutcome{Try: try, BeadID: id, Filed: true}
	out.Drained, err = f.drain(ctx, repo, id, fmt.Sprintf("release plan %s: conflict of PR #%d (try %d)", plan.PlanID, pr.Number, try))
	return out, err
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
	if open, err := f.Beads.UnfinishedWithLabel(ctx, repo.HubRepoID, dedupLabel(key)); err != nil || open != "" {
		return open, err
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
	_, err = f.drain(ctx, repo, id, fmt.Sprintf("release plan %s: combined-change review of PR #%d failed", plan.PlanID, pr.Number))
	return id, err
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
