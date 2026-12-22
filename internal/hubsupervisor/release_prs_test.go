package hubsupervisor_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// rpPR is a green, clean Release Please patch PR for component comp.
func rpPR(number int, comp, version, head string) supervisorforge.PRSummary {
	ref := "release-please--branches--main"
	if comp != "" {
		ref += "--components--" + comp
	}
	return supervisorforge.PRSummary{
		Number: number, HeadRef: ref, BaseRef: "main", HeadSHA: head, BaseSHA: shaB,
		Title:  fmt.Sprintf("chore(main): release %s %s", comp, version),
		Labels: []string{"autorelease: pending"}, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		URL: fmt.Sprintf("https://github.com/o/r/pull/%d", number),
	}
}

func autoPolicy() hubsupervisor.ReleaseRepoPolicy {
	return hubsupervisor.ReleaseRepoPolicy{Mode: "release-please", ReleasePRMerge: "auto", WorkflowName: "release-please"}
}

type releaseHarness struct {
	t       *testing.T
	st      hubstore.Store
	f       *fakeReleaseForge
	c       *clock
	pol     hubsupervisor.ReleaseRepoPolicy
	changes int
	cards   int
	trains  int
}

func newReleaseHarness(t *testing.T, pol hubsupervisor.ReleaseRepoPolicy, prs ...supervisorforge.PRSummary) *releaseHarness {
	t.Helper()
	return &releaseHarness{
		t: t, st: newStore(t), f: &fakeReleaseForge{open: prs, base: shaB}, pol: pol,
		c: &clock{t: time.Unix(1_700_000_000, 0)},
	}
}

// manager builds a fresh manager over the same store, as after a restart.
func (h *releaseHarness) manager() *hubsupervisor.ReleasePRManager {
	return &hubsupervisor.ReleasePRManager{
		Store: h.st, Forge: h.f, Now: h.c.now,
		Policy:               func(hubstore.Repo) hubsupervisor.ReleaseRepoPolicy { return h.pol },
		OnChange:             func(string) { h.changes++ },
		OnApprovalsChange:    func(string) { h.cards++ },
		OnReleaseTrainChange: func(string) { h.trains++ },
	}
}

func (h *releaseHarness) tick(m *hubsupervisor.ReleasePRManager) []supervisorflows.WakeException {
	h.t.Helper()
	wakes, err := m.Tick(context.Background())
	if err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
	return wakes
}

func (h *releaseHarness) row(n int) hubstore.ReleasePR {
	h.t.Helper()
	row, err := h.st.GetReleasePR(context.Background(), repoID, n)
	if err != nil {
		h.t.Fatalf("GetReleasePR(%d): %v", n, err)
	}
	return row
}

func TestReleasePRsIgnoreLegacyBranchesAndBehindSyncIsBounded(t *testing.T) {
	legacy := rpPR(2, "pkg", "0.1.0", shaA)
	legacy.HeadRef, legacy.Labels = "release-bump/pkg/0.1.0", nil
	behind := rpPR(1, "", "0.14.8", shaA)
	behind.MergeStateStatus = "BEHIND"
	h := newReleaseHarness(t, autoPolicy(), behind, legacy)
	m := h.manager()

	h.tick(m)
	if !slices.Equal(h.f.hydrated, []int{1}) || !slices.Equal(h.f.updates, []int{1}) {
		t.Fatalf("hydrated %v, updates %v; want only the Release Please PR 1", h.f.hydrated, h.f.updates)
	}
	if row := h.row(1); row.State != hubstore.ReleasePRSyncing || row.SyncAttempts != 1 || row.SyncPair != shaA+":"+shaB {
		t.Fatalf("row = %+v; want syncing after one attempt at the pair", row)
	}
	if _, err := h.st.GetReleasePR(context.Background(), repoID, 2); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("legacy PR tracked: %v", err)
	}
	h.c.t = h.c.t.Add(time.Hour)
	h.tick(m)
	if len(h.f.updates) != 1 {
		t.Fatalf("update-branch calls = %v; want one per (head, base) pair", h.f.updates)
	}
	audit, _ := h.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "release_pr.sync"})
	if len(audit) != 1 || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("sync audit = %+v; want one ok row", audit)
	}
}

func TestReleasePRsSyncConflictFailsAndWakesOnce(t *testing.T) {
	behind := rpPR(1, "", "0.14.8", shaA)
	behind.MergeStateStatus = "BEHIND"
	h := newReleaseHarness(t, autoPolicy(), behind)
	h.f.updateErr = map[int]error{1: supervisorforge.ErrUpdateBranchConflict}
	m := h.manager()

	wakes := h.tick(m)
	if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRConflict {
		t.Fatalf("wakes = %+v; want one release-pr-conflict", wakes)
	}
	if row := h.row(1); row.State != hubstore.ReleasePRFailed || row.LastError == "" {
		t.Fatalf("row = %+v; want failed with an error", row)
	}
	h.c.t = h.c.t.Add(time.Hour)
	if wakes := h.tick(m); len(wakes) != 0 || len(h.f.updates) != 1 {
		t.Fatalf("second tick wakes %v updates %v; want neither", wakes, h.f.updates)
	}
}

func TestReleasePRsNudgeOncePerHeadSurvivesRestart(t *testing.T) {
	pr := rpPR(1, "", "0.14.8", shaA)
	pr.ChecksState, pr.MergeStateStatus = "", "UNSTABLE"
	h := newReleaseHarness(t, autoPolicy(), pr)

	h.tick(h.manager())
	if len(h.f.closes) != 0 || h.row(1).State != hubstore.ReleasePRDiscovered {
		t.Fatalf("closes %v state %s; want no nudge inside the grace window", h.f.closes, h.row(1).State)
	}
	h.c.t = h.c.t.Add(2 * time.Minute)
	h.tick(h.manager())
	if row := h.row(1); !slices.Equal(h.f.closes, []int{1}) || !slices.Equal(h.f.reopens, []int{1}) ||
		row.State != hubstore.ReleasePRNudged || row.NudgeSHA != shaA || row.NudgedAt == nil {
		t.Fatalf("closes %v reopens %v row %+v; want one durable nudge", h.f.closes, h.f.reopens, row)
	}
	h.c.t = h.c.t.Add(time.Hour)
	h.tick(h.manager()) // a restarted manager
	if len(h.f.closes) != 1 || len(h.f.merges) != 0 {
		t.Fatalf("closes %v merges %v; want no second nudge and no merge without checks", h.f.closes, h.f.merges)
	}
	// A new head earns one more nudge.
	h.f.setHead(1, shaB)
	h.tick(h.manager())
	h.c.t = h.c.t.Add(2 * time.Minute)
	h.tick(h.manager())
	if len(h.f.closes) != 2 {
		t.Fatalf("closes = %v; want one more nudge for the new head", h.f.closes)
	}
}

func TestReleasePRsAllowNoChecksMergesWithoutNudge(t *testing.T) {
	pr := rpPR(1, "", "0.14.8", shaA)
	pr.ChecksState, pr.MergeStateStatus = "", "UNSTABLE"
	pol := autoPolicy()
	pol.AllowNoChecks = true
	h := newReleaseHarness(t, pol, pr)
	h.c.t = h.c.t.Add(time.Hour)
	// UNSTABLE is not BLOCKED/BEHIND; readiness only needs MERGEABLE.
	h.tick(h.manager())
	if len(h.f.closes) != 0 || !slices.Equal(h.f.merges, []int{1}) {
		t.Fatalf("closes %v merges %v; want a merge and no nudge", h.f.closes, h.f.merges)
	}
}

func TestReleasePRsSerializeMergesAndVerifyRelease(t *testing.T) {
	ctx := context.Background()
	h := newReleaseHarness(t, autoPolicy(),
		rpPR(2, "b", "0.2.3", shaB), rpPR(1, "a", "0.3.4", shaA), rpPR(3, "c", "1.0.1", shaA))
	m := h.manager()

	h.tick(m)
	// Both ordered by first_seen then number: PR 1 merges, the others wait.
	if !slices.Equal(h.f.merges, []int{1}) {
		t.Fatalf("merges = %v; want only PR 1", h.f.merges)
	}
	if row := h.row(1); row.State != hubstore.ReleasePRVerifyingRelease || row.MergedAt == nil || row.MergeSHA != "" || h.trains == 0 {
		t.Fatalf("row = %+v trains %d; want verifying_release awaiting its merge sha", row, h.trains)
	}
	if h.row(2).State != hubstore.ReleasePRAwaitingCI {
		t.Fatalf("PR 2 state = %s; want it to wait", h.row(2).State)
	}

	// The release workflow is still running: nothing else merges.
	mergeSHA := h.f.gone[1].sha
	h.f.runs = map[string][]github.WorkflowRun{mergeSHA: {{DatabaseID: 7, WorkflowName: "release-please", Status: "in_progress"}}}
	h.c.t = h.c.t.Add(time.Minute)
	h.tick(m)
	if row := h.row(1); row.MergeSHA != mergeSHA || row.State != hubstore.ReleasePRVerifyingRelease || len(h.f.merges) != 1 {
		t.Fatalf("row %+v merges %v; want merge sha resolved and PR 1 still verifying", row, h.f.merges)
	}

	h.f.runs[mergeSHA] = []github.WorkflowRun{
		{DatabaseID: 7, WorkflowName: "release-please", Status: "completed", Conclusion: "failure"},
		{DatabaseID: 9, WorkflowName: "release-please", Status: "completed", Conclusion: "success", URL: "https://run/9"},
		{DatabaseID: 10, WorkflowName: "other", Status: "completed", Conclusion: "failure"},
	}
	h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRReleased || row.ReleaseRunID != "9" || row.ReleaseRunURL != "https://run/9" {
		t.Fatalf("row = %+v; want released by the newest matching run", row)
	}
	h.tick(m)
	if !slices.Equal(h.f.merges, []int{1, 2}) {
		t.Fatalf("merges = %v; want PR 2 merged after PR 1 released", h.f.merges)
	}
	audit, _ := h.st.ListAudit(ctx, hubstore.AuditFilter{Action: "release_pr.released"})
	if len(audit) != 1 {
		t.Fatalf("released audit = %+v; want one row", audit)
	}
}

func TestReleasePRsVerifyFailsOnBadConclusionAndTimeout(t *testing.T) {
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "", "0.1.1", shaA))
	m := h.manager()
	h.tick(m)
	h.tick(m) // resolves the merge sha
	sha := h.f.gone[1].sha
	h.f.runs = map[string][]github.WorkflowRun{sha: {{DatabaseID: 3, WorkflowName: "release-please", Status: "completed", Conclusion: "failure"}}}
	wakes := h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRFailed || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("row %+v wakes %+v; want failed with a release-pr-failed wake", row, wakes)
	}

	h2 := newReleaseHarness(t, autoPolicy(), rpPR(1, "", "0.1.1", shaA))
	m2 := h2.manager()
	h2.tick(m2)
	h2.c.t = h2.c.t.Add(46 * time.Minute)
	wakes = h2.tick(m2)
	if row := h2.row(1); row.State != hubstore.ReleasePRFailed || !strings.Contains(row.LastError, "did not complete") || len(wakes) != 1 {
		t.Fatalf("row %+v wakes %+v; want a timed-out failure", row, wakes)
	}
}

func TestReleasePRsHumanAndMajorPRsGetOneCardAndWithdrawOnNewHead(t *testing.T) {
	ctx := context.Background()
	pol := autoPolicy()
	pol.ComponentMerge = map[string]string{"gated": "human"}
	h := newReleaseHarness(t, pol,
		rpPR(1, "gated", "0.2.0", shaA), rpPR(2, "major", "2.0.0", shaA), rpPR(3, "auto", "0.2.1", shaA))
	m := h.manager()

	h.tick(m)
	if !slices.Equal(h.f.merges, []int{3}) {
		t.Fatalf("merges = %v; want only the auto patch PR", h.f.merges)
	}
	cards, _ := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: supervisorflows.ReleasePRMergeApprovalKind, Status: hubstore.ApprovalPending})
	if len(cards) != 2 || h.cards == 0 {
		t.Fatalf("cards = %+v; want two pending", cards)
	}
	byTarget := map[string]hubstore.Approval{}
	for _, c := range cards {
		byTarget[c.TargetRef] = c
	}
	d, err := supervisorflows.ParseReleasePRApprovalDetails(byTarget["#2"].DetailsJSON)
	if err != nil || d.Gate != "major-release" || d.HeadSHA != shaA || d.MergeMethod != "squash" || d.BumpKind != "major" || d.Version != "2.0.0" {
		t.Fatalf("details = %+v, %v", d, err)
	}
	if d, _ := supervisorflows.ParseReleasePRApprovalDetails(byTarget["#1"].DetailsJSON); d.Gate != "human-policy" {
		t.Fatalf("details = %+v; want human-policy gate", d)
	}
	if row := h.row(1); row.State != hubstore.ReleasePRAwaitingApproval || row.ApprovalID != byTarget["#1"].ApprovalID {
		t.Fatalf("row = %+v; want awaiting_approval linked to its card", row)
	}
	h.tick(m)
	if again, _ := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: supervisorflows.ReleasePRMergeApprovalKind}); len(again) != 2 {
		t.Fatalf("cards after a second tick = %d; want no duplicates", len(again))
	}

	// A rejected card is never reopened for the same head.
	if err := h.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: byTarget["#1"].ApprovalID, Status: hubstore.ApprovalRejected, DecidedBy: "admin", Now: h.c.t}); err != nil {
		t.Fatal(err)
	}
	h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRAwaitingApproval || row.LastError == "" || len(h.f.merges) != 1 {
		t.Fatalf("row %+v merges %v; want a rejected card to leave the PR unmerged", row, h.f.merges)
	}

	// A new head withdraws the stale card of PR 2 and mints a new one.
	h.f.setHead(2, shaB)
	h.tick(m)
	old, _ := h.st.GetApproval(ctx, byTarget["#2"].ApprovalID)
	if old.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("old card status = %s; want withdrawn", old.Status)
	}
	if row := h.row(2); row.ApprovalID == old.ApprovalID || row.ApprovalID != supervisorflows.ReleasePRApprovalID(repoID, 2, shaB) {
		t.Fatalf("row = %+v; want the card of the new head", row)
	}
}

func TestReleasePRsHoldAndFailingChecksNeverMerge(t *testing.T) {
	failing := rpPR(2, "b", "0.1.1", shaA)
	failing.ChecksState = "FAILURE"
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "a", "0.1.1", shaA), failing)
	m := h.manager()
	if err := h.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, ReleaseHold: true, UpdatedAt: h.c.t}); err != nil {
		t.Fatal(err)
	}
	wakes := h.tick(m)
	if len(h.f.merges) != 0 || h.row(1).State != hubstore.ReleasePRHeld {
		t.Fatalf("merges %v state %s; want held", h.f.merges, h.row(1).State)
	}
	if row := h.row(2); row.State != hubstore.ReleasePRFailed || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("row %+v wakes %+v; want failed CI with one wake", row, wakes)
	}
	if wakes := h.tick(m); len(wakes) != 0 {
		t.Fatalf("second tick wakes = %+v; want the failure announced once", wakes)
	}
}

func TestReleasePRsMergeFailureFailsAndComponentFilterSkips(t *testing.T) {
	pol := autoPolicy()
	pol.ComponentsDeny = []string{"denied"}
	h := newReleaseHarness(t, pol, rpPR(1, "denied", "0.1.1", shaA), rpPR(2, "ok", "0.1.1", shaA))
	h.f.mergeErr = errors.New("boom")
	wakes := h.tick(h.manager())
	if !slices.Equal(h.f.hydrated, []int{2}) {
		t.Fatalf("hydrated = %v; want the denied component left alone", h.f.hydrated)
	}
	if row := h.row(2); row.State != hubstore.ReleasePRFailed || !strings.Contains(row.LastError, "merge failed") || len(wakes) != 1 {
		t.Fatalf("row %+v wakes %+v; want a failed merge", row, wakes)
	}
}

func TestReleasePRsReconcileClosedAndManuallyMergedPRs(t *testing.T) {
	ctx := context.Background()
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "a", "1.0.0", shaA), rpPR(2, "b", "1.0.0", shaA), rpPR(3, "c", "0.1.1", shaA))
	h.f.open[2].ChecksState = "PENDING"
	m := h.manager()
	h.tick(m)
	if cards, _ := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending}); len(cards) != 2 {
		t.Fatalf("cards = %d; want two pending major cards", len(cards))
	}

	h.f.open = h.f.open[2:]
	h.f.gone = map[int]fakeGonePR{1: {merged: true, sha: shaB}, 2: {}}
	h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRVerifyingRelease || row.MergeSHA != shaB {
		t.Fatalf("row = %+v; want a manual merge to move to verifying_release", row)
	}
	if _, err := h.st.GetReleasePR(ctx, repoID, 2); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("closed PR row still tracked: %v", err)
	}
	if cards, _ := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending}); len(cards) != 0 {
		t.Fatalf("pending cards = %+v; want both withdrawn", cards)
	}
}

func TestReleasePRsRateLimitPausesManager(t *testing.T) {
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "", "0.1.1", shaA))
	h.f.listErr = &supervisorforge.RateLimitError{RetryAfter: 10 * time.Minute}
	m := h.manager()
	if wakes, err := m.Tick(context.Background()); err != nil || len(wakes) != 0 {
		t.Fatalf("Tick = %v, %v; want a clean stop", wakes, err)
	}
	h.f.listErr = nil
	h.c.t = h.c.t.Add(time.Minute)
	h.tick(m)
	if len(h.f.merges) != 0 {
		t.Fatalf("merges = %v; want the manager paused", h.f.merges)
	}
	h.c.t = h.c.t.Add(10 * time.Minute)
	h.tick(m)
	if !slices.Equal(h.f.merges, []int{1}) {
		t.Fatalf("merges = %v; want a merge after the pause", h.f.merges)
	}
}

func TestReleasePRsUnconfiguredRepoIsUntouched(t *testing.T) {
	h := newReleaseHarness(t, hubsupervisor.ReleaseRepoPolicy{Mode: "none"}, rpPR(1, "", "0.1.1", shaA))
	h.tick(h.manager())
	if len(h.f.hydrated)+len(h.f.merges) != 0 {
		t.Fatalf("forge touched for an unconfigured repo: %+v", h.f)
	}
}

// putRow stores a row a concurrent Hub action leaves in the store.
func (h *releaseHarness) putRow(n int, state, head string) {
	h.t.Helper()
	now := h.c.now()
	err := h.st.UpsertReleasePR(context.Background(), hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: n, HeadSHA: head, State: state, FirstSeenAt: now, UpdatedAt: now, MergedAt: &now,
	})
	if err != nil {
		h.t.Fatalf("UpsertReleasePR: %v", err)
	}
}

func TestReleasePRsConcurrentMergeInFlightBlocksSecondMerge(t *testing.T) {
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "a", "0.1.1", shaA), rpPR(2, "b", "0.1.1", shaA))
	h.f.onHydrate = func() { h.putRow(2, hubstore.ReleasePRVerifyingRelease, shaA) }
	h.tick(h.manager())
	if len(h.f.merges) != 0 {
		t.Fatalf("merges = %v; want none while PR 2 verifies its release", h.f.merges)
	}
	if h.row(1).State != hubstore.ReleasePRAwaitingCI || h.row(2).State != hubstore.ReleasePRVerifyingRelease {
		t.Fatalf("rows = %s / %s; want PR 1 waiting and PR 2 untouched", h.row(1).State, h.row(2).State)
	}
}

func TestReleasePRsConcurrentHoldStopsMerge(t *testing.T) {
	h := newReleaseHarness(t, autoPolicy(), rpPR(1, "", "0.1.1", shaA))
	h.f.onHydrate = func() {
		rt := hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, ReleaseHold: true, UpdatedAt: h.c.now()}
		if err := h.st.UpsertReleaseTrain(context.Background(), rt); err != nil {
			t.Fatal(err)
		}
	}
	h.tick(h.manager())
	if len(h.f.merges) != 0 || h.row(1).State != hubstore.ReleasePRHeld {
		t.Fatalf("merges %v state %s; want held, no merge", h.f.merges, h.row(1).State)
	}
}

func TestReleasePRsDoNotOverwriteConcurrentMergingRow(t *testing.T) {
	ctx := context.Background()
	pol := autoPolicy()
	pol.ReleasePRMerge = "human"
	h := newReleaseHarness(t, pol, rpPR(1, "", "0.1.1", shaA))
	h.f.onHydrate = func() { h.putRow(1, hubstore.ReleasePRMerging, shaA) }
	h.tick(h.manager())
	if got := h.row(1).State; got != hubstore.ReleasePRMerging {
		t.Fatalf("state = %s; want the live merging row kept", got)
	}
	if cards, _ := h.st.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending}); len(cards) != 0 {
		t.Fatalf("cards = %+v; want none for a PR being merged", cards)
	}
}

func TestReleasePRsFailedReopenIsRecordedAndRecovered(t *testing.T) {
	pr := rpPR(1, "", "0.14.8", shaA)
	pr.ChecksState, pr.MergeStateStatus = "", "UNSTABLE"
	h := newReleaseHarness(t, autoPolicy(), pr)
	h.f.reopenErr = errors.New("boom")
	m := h.manager()
	h.tick(m)
	h.c.t = h.c.t.Add(2 * time.Minute)
	wakes := h.tick(m)
	if row := h.row(1); len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed ||
		row.State != hubstore.ReleasePRFailed || row.NudgeSHA != shaA || !strings.Contains(row.LastError, "reopen") {
		t.Fatalf("row %+v wakes %+v; want failed, nudge kept, one wake", row, wakes)
	}
	// The PR is still closed: the row is kept and the reopen retried.
	if wakes := h.tick(m); len(wakes) != 0 || h.row(1).NudgeSHA != shaA {
		t.Fatalf("wakes %+v row %+v; want the row kept and no repeat wake", wakes, h.row(1))
	}
	h.f.reopenErr = nil
	h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRNudged || row.LastError != "" || row.NudgeSHA != shaA {
		t.Fatalf("row = %+v; want nudged again after the reopen recovered", row)
	}
	if len(h.f.closes) != 1 {
		t.Fatalf("closes = %v; want no second nudge", h.f.closes)
	}
}

func TestReleasePRsClearedCIFailureResumes(t *testing.T) {
	failing := rpPR(1, "", "0.1.1", shaA)
	failing.ChecksState = "FAILURE"
	h := newReleaseHarness(t, autoPolicy(), failing)
	m := h.manager()
	h.tick(m)
	if h.row(1).State != hubstore.ReleasePRFailed {
		t.Fatalf("state = %s; want failed", h.row(1).State)
	}
	// CI clears on the same head while the PR is behind its base: the row must
	// leave failed even though the pass only syncs.
	h.f.open[0].ChecksState, h.f.open[0].MergeStateStatus = "SUCCESS", "BEHIND"
	h.tick(m)
	if row := h.row(1); row.State != hubstore.ReleasePRSyncing || row.LastError != "" {
		t.Fatalf("row = %+v; want syncing with the failure cleared", row)
	}
}

func TestReleasePRsConflictingPRFailsAndWakesOncePerHead(t *testing.T) {
	pr := rpPR(1, "", "0.1.1", shaA)
	pr.Mergeable, pr.MergeStateStatus = "CONFLICTING", "DIRTY"
	h := newReleaseHarness(t, autoPolicy(), pr)
	m := h.manager()
	wakes := h.tick(m)
	if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRConflict {
		t.Fatalf("wakes = %+v; want one release-pr-conflict", wakes)
	}
	if row := h.row(1); row.State != hubstore.ReleasePRFailed || !strings.Contains(row.LastError, "merge-conflict") {
		t.Fatalf("row = %+v; want failed with merge-conflict", row)
	}
	if wakes := h.tick(m); len(wakes) != 0 || len(h.f.updates) != 0 || len(h.f.merges) != 0 {
		t.Fatalf("second tick wakes %v updates %v merges %v; want none", wakes, h.f.updates, h.f.merges)
	}
	h.f.setHead(1, shaB)
	if wakes := h.tick(m); len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRConflict {
		t.Fatalf("wakes = %+v; want one more conflict wake for the new head", wakes)
	}
}
