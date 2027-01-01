package hubsupervisor_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func rpSHA(n int) string { return fmt.Sprintf("%040x", n) }

// rpPR is a ready (green, clean, mergeable) Release Please PR of component cN.
func rpPR(n int, version string) supervisorforge.PRSummary {
	return supervisorforge.PRSummary{
		Number: n, Title: "chore(main): release " + version,
		HeadRef: fmt.Sprintf("release-please--branches--main--components--c%d", n), BaseRef: "main",
		HeadSHA: rpSHA(n), BaseSHA: shaB, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
		URL: fmt.Sprintf("https://example.test/pull/%d", n),
	}
}

var rpStart = time.Unix(1_700_000_000, 0)

func autoPolicy() hubsupervisor.ReleaseRepoPolicy {
	return hubsupervisor.ReleaseRepoPolicy{Mode: "release-please", ReleasePRMerge: "auto"}
}

func newReleaseManager(st hubstore.Store, f *fakeReleaseForge, c *clock, pol hubsupervisor.ReleaseRepoPolicy) *hubsupervisor.ReleasePRManager {
	return &hubsupervisor.ReleasePRManager{
		Store: st, Forge: f, Now: c.now, NudgeAfter: time.Minute,
		Policy: func(hubstore.Repo) hubsupervisor.ReleaseRepoPolicy { return pol },
	}
}

func tick(t *testing.T, m *hubsupervisor.ReleasePRManager) []supervisorflows.WakeException {
	t.Helper()
	wakes, err := m.Tick(context.Background())
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	return wakes
}

func releaseRow(t *testing.T, st hubstore.Store, n int) hubstore.ReleasePR {
	t.Helper()
	row, err := st.GetReleasePR(context.Background(), repoID, n)
	if err != nil {
		t.Fatalf("release PR #%d: %v", n, err)
	}
	return row
}

func wantState(t *testing.T, st hubstore.Store, n int, want string) hubstore.ReleasePR {
	t.Helper()
	row := releaseRow(t, st, n)
	if row.State != want {
		t.Fatalf("PR #%d state = %q (%s), want %q", n, row.State, row.LastError, want)
	}
	return row
}

func pendingCards(t *testing.T, st hubstore.Store) []hubstore.Approval {
	t.Helper()
	cards, err := st.ListApprovals(context.Background(), hubstore.ApprovalFilter{
		Kind: supervisorflows.ReleasePRMergeApprovalKind, Status: hubstore.ApprovalPending,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cards
}

func TestReleasePRsTrackOnlyManagedReleasePleasePRs(t *testing.T) {
	st := newStore(t)
	legacy := rpPR(1, "0.1.0")
	legacy.HeadRef = "release-bump/pkg/0.1.0"
	wrongBase := rpPR(2, "0.1.0")
	wrongBase.BaseRef = "dev"
	labeled := rpPR(3, "0.1.0")
	labeled.HeadRef, labeled.Labels, labeled.ChecksState = "bot/release", []string{"Autorelease: Pending"}, "PENDING"
	denied := rpPR(9, "0.1.0")
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{legacy, wrongBase, labeled, denied, rpPR(4, "0.1.0")}}
	pol := autoPolicy()
	pol.ComponentsDeny = []string{"c9"}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, pol)
	repoChanges := 0
	m.OnChange = func(string) { repoChanges++ }

	tick(t, m)
	if !slices.Equal(f.hydrated, []int{3, 4}) {
		t.Fatalf("hydrated = %v, want only the managed PRs 3 and 4", f.hydrated)
	}
	rows, err := st.ListReleasePRs(context.Background(), hubstore.ReleasePRFilter{HubRepoID: repoID})
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %+v, %v; want PRs 3 and 4 only", rows, err)
	}
	wantState(t, st, 3, hubstore.ReleasePRDiscovered)
	if row := releaseRow(t, st, 4); row.Component != "c4" || row.Version != "0.1.0" || row.BumpKind != "minor" {
		t.Fatalf("row 4 = %+v, want component c4, version 0.1.0, minor", row)
	}
	if repoChanges != 1 {
		t.Fatalf("OnChange calls = %d, want one per repo per tick", repoChanges)
	}

	// A repo without release-please mode costs no forge call.
	f.calls = nil
	pol.Mode = "none"
	if wakes := tick(t, newReleaseManager(st, f, c, pol)); len(wakes) != 0 || len(f.calls) != 0 {
		t.Fatalf("wakes = %v, calls = %v; want an untouched forge", wakes, f.calls)
	}
}

func TestReleasePRsMergeOneAtATimeThenVerify(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{
		open: []supervisorforge.PRSummary{rpPR(2, "0.2.1"), rpPR(1, "0.1.1")},
		got:  map[int]fakeGotPR{1: {sha: rpSHA(100), merged: true}},
		runs: map[string][]github.WorkflowRun{},
	}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())
	trains := 0
	m.OnReleaseTrainChange = func(string) { trains++ }

	// Both are ready; the older-numbered one merges and holds the slot.
	tick(t, m)
	if f.count("merge 1") != 1 || f.count("merge 2") != 0 {
		t.Fatalf("calls = %v, want exactly PR 1 merged", f.calls)
	}
	row := wantState(t, st, 1, hubstore.ReleasePRVerifyingRelease)
	if row.MergedAt == nil || row.MergeSHA != "" || trains != 1 {
		t.Fatalf("row 1 = %+v, train changes = %d; want merged_at, no merge_sha yet, one train change", row, trains)
	}
	if audit, _ := st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "release_pr.merge"}); len(audit) != 1 {
		t.Fatalf("release_pr.merge audit = %+v, want one row", audit)
	}

	// Verifying: the merge SHA is resolved first, then the workflow is read.
	c.t = c.t.Add(time.Minute)
	f.runs[rpSHA(100)] = []github.WorkflowRun{{DatabaseID: 7, WorkflowName: "release-please", Status: "in_progress"}}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRVerifyingRelease)
	if got := releaseRow(t, st, 1).MergeSHA; got != rpSHA(100) {
		t.Fatalf("merge_sha = %q, want it resolved via GetPR", got)
	}
	wantState(t, st, 2, hubstore.ReleasePRAwaitingCI)
	if f.count("merge 2") != 0 {
		t.Fatal("PR 2 merged while PR 1's release was still being verified")
	}

	// The release succeeds: PR 1 is released and PR 2 takes the slot.
	f.runs[rpSHA(100)] = []github.WorkflowRun{
		{DatabaseID: 7, WorkflowName: "release-please", Status: "completed", Conclusion: "failure", CreatedAt: rpStart},
		{DatabaseID: 8, WorkflowName: "release-please", Status: "completed", Conclusion: "success", URL: "https://example.test/run/8", CreatedAt: rpStart.Add(time.Second)},
		{DatabaseID: 9, WorkflowName: "other", Status: "completed", Conclusion: "failure", CreatedAt: rpStart.Add(time.Minute)},
	}
	tick(t, m)
	if row := wantState(t, st, 1, hubstore.ReleasePRReleased); row.ReleaseRunID != "8" || row.ReleaseRunURL != "https://example.test/run/8" {
		t.Fatalf("row 1 = %+v, want the newest release-please run recorded", row)
	}
	wantState(t, st, 2, hubstore.ReleasePRVerifyingRelease)
	if audit, _ := st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "release_pr.released"}); len(audit) != 1 {
		t.Fatalf("release_pr.released audit = %+v, want one row", audit)
	}
}

func TestReleasePRsVerificationFailsOnBadConclusionAndTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		runs  []github.WorkflowRun
		after time.Duration
	}{
		"bad conclusion": {runs: []github.WorkflowRun{{DatabaseID: 3, WorkflowName: "release-please", Status: "completed", Conclusion: "failure"}}},
		"timeout":        {after: 46 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			merged := rpStart
			if err := st.UpsertReleasePR(context.Background(), hubstore.ReleasePR{
				HubRepoID: repoID, PRNumber: 5, HeadRef: "release-please--branches--main", HeadSHA: rpSHA(5),
				State: hubstore.ReleasePRVerifyingRelease, MergeSHA: rpSHA(50), MergedAt: &merged, FirstSeenAt: rpStart,
			}); err != nil {
				t.Fatal(err)
			}
			f := &fakeReleaseForge{runs: map[string][]github.WorkflowRun{rpSHA(50): tc.runs}}
			c := &clock{t: rpStart.Add(tc.after)}
			wakes := tick(t, newReleaseManager(st, f, c, autoPolicy()))
			wantState(t, st, 5, hubstore.ReleasePRFailed)
			if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
				t.Fatalf("wakes = %+v, want one release-pr-failed", wakes)
			}
			if wakes = tick(t, newReleaseManager(st, f, c, autoPolicy())); len(wakes) != 0 {
				t.Fatalf("a failed release woke again: %+v", wakes)
			}
		})
	}
}

func TestReleasePRsReverifyMergedFailedAfterRerunAndPublishedRelease(t *testing.T) {
	t.Run("workflow rerun succeeds", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		merged := rpStart
		mergeSHA := rpSHA(51)
		if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 976, HeadRef: "release-please--branches--main", HeadSHA: rpSHA(9),
			Version: "0.30.0", State: hubstore.ReleasePRVerifyingRelease, MergeSHA: mergeSHA,
			MergedAt: &merged, FirstSeenAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		f := &fakeReleaseForge{
			runs: map[string][]github.WorkflowRun{
				mergeSHA: {{
					DatabaseID: 52928733335, WorkflowName: "release-please", HeadSHA: mergeSHA,
					Status: "completed", Conclusion: "failure", RunAttempt: 1,
					URL: "https://example.test/run/52928733335", CreatedAt: rpStart,
				}},
			},
		}
		c := &clock{t: rpStart.Add(time.Minute)}
		m := newReleaseManager(st, f, c, autoPolicy())

		// Attempt 1 fails -> ReleasePRFailed with one wake and one failed audit.
		if wakes := tick(t, m); len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
			t.Fatalf("attempt 1 wakes = %+v, want one release-pr-failed", wakes)
		}
		wantState(t, st, 976, hubstore.ReleasePRFailed)

		// While still failed, re-ticking emits no duplicate wake or failed audit.
		c.t = c.t.Add(2 * time.Minute)
		if wakes := tick(t, m); len(wakes) != 0 {
			t.Fatalf("repeat tick while failed woke again: %+v", wakes)
		}
		if audits, _ := st.ListAudit(ctx, hubstore.AuditFilter{Action: hubsupervisor.AuditActionReleasePRFailed}); len(audits) != 1 {
			t.Fatalf("release_pr.failed audits = %d, want 1", len(audits))
		}

		// Workflow rerun attempt 2 succeeds -> transitions cleanly to ReleasePRReleased and emits AuditActionReleasePRReleased.
		c.t = c.t.Add(2 * time.Minute)
		f.runs[mergeSHA] = []github.WorkflowRun{{
			DatabaseID: 52928733335, WorkflowName: "release-please", HeadSHA: mergeSHA,
			Status: "completed", Conclusion: "success", RunAttempt: 2,
			URL: "https://example.test/run/52928733335", CreatedAt: rpStart,
		}}
		if wakes := tick(t, m); len(wakes) != 0 {
			t.Fatalf("recovery wakes = %+v, want none", wakes)
		}
		row := wantState(t, st, 976, hubstore.ReleasePRReleased)
		if row.LastError != "" || row.ReleaseRunID != "52928733335" {
			t.Fatalf("recovered row = %+v, want empty last_error and run id 52928733335", row)
		}
		if audits, _ := st.ListAudit(ctx, hubstore.AuditFilter{Action: hubsupervisor.AuditActionReleasePRReleased}); len(audits) != 1 {
			t.Fatalf("release_pr.released audits = %+v, want 1", audits)
		}
	})

	t.Run("published release with assets recovers when no workflow run exists", func(t *testing.T) {
		ctx := context.Background()
		st := newStore(t)
		merged := rpStart
		mergeSHA := rpSHA(52)
		if err := st.UpsertReleasePR(ctx, hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 666, HeadRef: "release-please--branches--main", HeadSHA: rpSHA(6),
			Version: "0.2.9", State: hubstore.ReleasePRFailed, LastError: "release workflow timed out",
			MergeSHA: mergeSHA, MergedAt: &merged, FirstSeenAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
		f := &fakeReleaseForge{
			runs: map[string][]github.WorkflowRun{},
			releases: map[string]*supervisorforge.ReleaseView{
				"v0.2.9": {TagName: "v0.2.9", Draft: false, Assets: []supervisorforge.ReleaseAsset{{Name: "app.tar.gz"}}},
			},
		}
		c := &clock{t: rpStart.Add(time.Hour)}
		tick(t, newReleaseManager(st, f, c, autoPolicy()))
		row := wantState(t, st, 666, hubstore.ReleasePRReleased)
		if row.LastError != "" {
			t.Fatalf("recovered row last_error = %q, want empty", row.LastError)
		}
		if audits, _ := st.ListAudit(ctx, hubstore.AuditFilter{Action: hubsupervisor.AuditActionReleasePRReleased}); len(audits) != 1 {
			t.Fatalf("release_pr.released audits = %+v, want 1", audits)
		}
	})
}

func TestReleasePRsMajorAndHumanPolicyRaiseApprovalCards(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{
		open: []supervisorforge.PRSummary{rpPR(1, "1.0.0"), rpPR(2, "0.2.1"), rpPR(3, "0.3.1")},
		got:  map[int]fakeGotPR{},
	}
	pol := autoPolicy()
	pol.ComponentMerge = map[string]string{"c2": "human"}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, pol)
	approvals := 0
	m.OnApprovalsChange = func(string) { approvals++ }

	tick(t, m)
	tick(t, m) // a repeat tick must not duplicate cards
	if f.count("merge 1")+f.count("merge 2") != 0 || f.count("merge 3") != 1 {
		t.Fatalf("calls = %v, want only the patch PR 3 on auto policy merged", f.calls)
	}
	cards := pendingCards(t, st)
	if len(cards) != 2 || approvals != 1 {
		t.Fatalf("cards = %+v, approval changes = %d; want two cards, announced once", cards, approvals)
	}
	for _, n := range []int{1, 2} {
		row := wantState(t, st, n, hubstore.ReleasePRAwaitingApproval)
		if want := supervisorflows.ReleasePRApprovalID(repoID, n, rpSHA(n)); row.ApprovalID != want {
			t.Fatalf("PR #%d approval id = %q, want %q", n, row.ApprovalID, want)
		}
	}
	card, err := st.GetApproval(context.Background(), supervisorflows.ReleasePRApprovalID(repoID, 1, rpSHA(1)))
	if err != nil {
		t.Fatal(err)
	}
	d, err := supervisorflows.ParseReleasePRApprovalDetails(card.DetailsJSON)
	if err != nil || card.TargetRef != "#1" || d.Gate != "major-release" || d.HeadSHA != rpSHA(1) || d.MergeMethod != "squash" || d.BumpKind != "major" {
		t.Fatalf("card 1 = %+v, details %+v, %v; want a major-release card pinned to the head", card, d, err)
	}

	// PR 1 gets a new head: its old card is withdrawn and a new one raised.
	f.open[0].HeadSHA = rpSHA(11)
	tick(t, m)
	if _, err := st.GetApproval(context.Background(), supervisorflows.ReleasePRApprovalID(repoID, 1, rpSHA(11))); err != nil {
		t.Fatalf("no card for the new head: %v", err)
	}
	if old, _ := st.GetApproval(context.Background(), card.ApprovalID); old.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("stale card status = %q, want withdrawn", old.Status)
	}
	if len(pendingCards(t, st)) != 2 {
		t.Fatalf("pending cards = %+v, want one per PR", pendingCards(t, st))
	}

	// PR 1 closes unmerged, PR 2 is merged by hand: cards are withdrawn.
	f.open = f.open[:0]
	f.got[2] = fakeGotPR{sha: rpSHA(200), merged: true}
	tick(t, m)
	if cards := pendingCards(t, st); len(cards) != 0 {
		t.Fatalf("pending cards = %+v, want none after the PRs left", cards)
	}
	if _, err := st.GetReleasePR(context.Background(), repoID, 1); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("closed PR row err = %v, want deleted", err)
	}
	if row := wantState(t, st, 2, hubstore.ReleasePRVerifyingRelease); row.MergeSHA != rpSHA(200) {
		t.Fatalf("row 2 = %+v, want the hand-merged PR verified on its merge SHA", row)
	}
}

func TestReleasePRsNudgeOncePerHeadAcrossRestarts(t *testing.T) {
	st := newStore(t)
	pr := rpPR(1, "0.1.1")
	pr.ChecksState = ""
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
	f.onClose = func(n int) {
		if row := releaseRow(t, st, n); row.NudgeSHA != f.open[0].HeadSHA || row.State != hubstore.ReleasePRNudged {
			t.Errorf("row at close = %+v, want the nudge persisted before the forge call", row)
		}
	}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())

	tick(t, m)
	c.t = c.t.Add(30 * time.Second)
	tick(t, m)
	if f.count("close 1") != 0 {
		t.Fatal("nudged before the grace window")
	}
	c.t = c.t.Add(time.Minute)
	tick(t, m)
	if f.count("close 1") != 1 || f.count("reopen 1") != 1 {
		t.Fatalf("calls = %v, want one close and one reopen", f.calls)
	}
	if audit, _ := st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "release_pr.nudge"}); len(audit) != 1 || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("nudge audit = %+v, want one ok row", audit)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRAwaitingCI)
	c.t = c.t.Add(time.Hour)
	tick(t, newReleaseManager(st, f, c, autoPolicy())) // a restarted server
	if f.count("close 1") != 1 || f.count("merge 1") != 0 {
		t.Fatalf("calls = %v, want no second nudge and no merge without CI", f.calls)
	}

	// A new head earns one new nudge.
	f.open[0].HeadSHA = rpSHA(12)
	tick(t, m)
	c.t = c.t.Add(2 * time.Minute)
	tick(t, m)
	if f.count("close 1") != 2 {
		t.Fatalf("calls = %v, want one nudge for the new head", f.calls)
	}
}

// GitHub holds the runs of a bot's pull request for approval, which folds to
// FAILURE although no job ran: the manager starts CI once instead of failing.
func TestReleasePRsNudgeOnceWhenRunsAreHeldForApproval(t *testing.T) {
	for _, allowNoChecks := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow_no_checks=%v", allowNoChecks), func(t *testing.T) {
			st := newStore(t)
			pr := rpPR(1, "0.1.1")
			pr.ChecksState, pr.ChecksHeld = "FAILURE", true
			f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
			c := &clock{t: rpStart}
			pol := autoPolicy()
			pol.AllowNoChecks = allowNoChecks
			m := newReleaseManager(st, f, c, pol)

			for range 3 {
				tick(t, m)
				c.t = c.t.Add(2 * time.Minute)
			}
			if f.count("close 1") != 1 || f.count("reopen 1") != 1 || f.count("merge 1") != 0 {
				t.Fatalf("calls = %v, want one nudge and no merge while the runs are held", f.calls)
			}
			wantState(t, st, 1, hubstore.ReleasePRAwaitingCI)

			// The reopened PR's own runs are red: that is a real failure.
			f.open[0].ChecksHeld = false
			tick(t, m)
			wantState(t, st, 1, hubstore.ReleasePRFailed)
		})
	}
}

func TestReleasePRsAllowNoChecksMergesWithoutNudge(t *testing.T) {
	st := newStore(t)
	pr := rpPR(1, "0.1.1")
	pr.ChecksState = ""
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
	pol := autoPolicy()
	pol.AllowNoChecks = true
	m := newReleaseManager(st, f, &clock{t: rpStart}, pol)
	tick(t, m)
	if f.count("merge 1") != 1 || f.count("close 1") != 0 {
		t.Fatalf("calls = %v, want a merge and no nudge", f.calls)
	}
}

// A BEHIND Release Please PR is mergeable: the manager never updates its
// branch (ReleasePRForge has no UpdateBranch) and merges or raises its
// approval card directly, whether the row is new or a pre-upgrade syncing one.
func TestReleasePRsBehindMergesDirectlyOrRaisesApproval(t *testing.T) {
	st := newStore(t)
	patch, major, legacy := rpPR(1, "0.1.1"), rpPR(2, "1.0.0"), rpPR(3, "0.3.1")
	for _, pr := range []*supervisorforge.PRSummary{&patch, &major, &legacy} {
		pr.MergeStateStatus = "BEHIND"
	}
	if err := st.UpsertReleasePR(context.Background(), hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 3, HeadRef: legacy.HeadRef, HeadSHA: legacy.HeadSHA, Component: "c3", Version: "0.3.1",
		BumpKind: hubstore.ReleasePRBumpPatch, State: hubstore.ReleasePRSyncing, FirstSeenAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{patch, major, legacy}, base: shaB}
	m := newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy())

	if wakes := tick(t, m); len(wakes) != 0 {
		t.Fatalf("wakes = %+v, want none for BEHIND PRs", wakes)
	}
	// One merge per repo per tick: the first ready PR merges, the major one waits for its card.
	if f.count("merge 1") != 1 || f.count("merge 2") != 0 {
		t.Fatalf("calls = %v, want the BEHIND patch PR merged directly and the major one not", f.calls)
	}
	wantState(t, st, 2, hubstore.ReleasePRAwaitingApproval)
	if cards := pendingCards(t, st); len(cards) != 1 || cards[0].TargetRef != "#2" {
		t.Fatalf("cards = %+v, want one release-pr-merge card for the BEHIND major PR", cards)
	}
	if row := wantState(t, st, 3, hubstore.ReleasePRAwaitingCI); row.MergeStateStatus != "BEHIND" {
		t.Fatalf("row 3 = %+v, want the pre-upgrade syncing row to move on", row)
	}
}

func TestReleasePRsBehindNudgesWhenChecksAreUnknown(t *testing.T) {
	st := newStore(t)
	pr := rpPR(1, "0.1.1")
	pr.MergeStateStatus, pr.ChecksState = "BEHIND", ""
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}, base: shaB}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())

	tick(t, m)
	c.t = c.t.Add(2 * time.Minute)
	tick(t, m)
	if f.count("close 1") != 1 || f.count("reopen 1") != 1 || f.count("merge 1") != 0 {
		t.Fatalf("calls = %v, want one nudge and no merge while checks are unknown", f.calls)
	}
	wantState(t, st, 1, hubstore.ReleasePRAwaitingCI)

	f.open[0].ChecksState = "SUCCESS"
	tick(t, m)
	if f.count("merge 1") != 1 {
		t.Fatalf("calls = %v, want a direct merge once CI passed on the BEHIND PR", f.calls)
	}
}

func TestReleasePRsConflictFailsAndWakesOncePerPair(t *testing.T) {
	for name, edit := range map[string]func(*supervisorforge.PRSummary){
		"conflicting": func(pr *supervisorforge.PRSummary) { pr.Mergeable, pr.MergeStateStatus = "CONFLICTING", "BEHIND" },
		"dirty":       func(pr *supervisorforge.PRSummary) { pr.MergeStateStatus = "DIRTY" },
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			pr := rpPR(1, "0.1.1")
			edit(&pr)
			f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}, base: shaB}
			m := newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy())

			wakes := tick(t, m)
			if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRConflict {
				t.Fatalf("wakes = %+v, want one release-pr-conflict wake", wakes)
			}
			wantState(t, st, 1, hubstore.ReleasePRFailed)
			if wakes = tick(t, m); len(wakes) != 0 {
				t.Fatalf("wakes = %+v, want none for the same (head, base) pair", wakes)
			}

			f.base = "cccccccccccccccccccccccccccccccccccccccc" // the base moved: a new pair
			if wakes = tick(t, m); len(wakes) != 1 {
				t.Fatalf("wakes after base move = %+v, want one", wakes)
			}
			f.open[0].HeadSHA = rpSHA(21) // the head moved: a new pair
			if wakes = tick(t, m); len(wakes) != 1 {
				t.Fatalf("wakes after head move = %+v, want one", wakes)
			}
			if f.count("merge 1") != 0 {
				t.Fatalf("calls = %v, want no merge of a conflicting PR", f.calls)
			}
		})
	}
}

func TestReleasePRsCIFailureHoldAndRefusedMerge(t *testing.T) {
	st := newStore(t)
	red := rpPR(1, "0.1.1")
	red.ChecksState = "FAILURE"
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{red}}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())
	if wakes := tick(t, m); len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("wakes = %+v, want one release-pr-failed for red CI", wakes)
	}
	wantState(t, st, 1, hubstore.ReleasePRFailed)
	if wakes := tick(t, m); len(wakes) != 0 {
		t.Fatalf("red CI woke twice: %+v", wakes)
	}
	// Green again on the same head recovers the row.
	f.open[0].ChecksState = "PENDING"
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRAwaitingCI)

	// A release hold keeps a ready PR unmerged.
	if err := st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, ReleaseHold: true, UpdatedAt: rpStart}); err != nil {
		t.Fatal(err)
	}
	f.open[0].ChecksState = "SUCCESS"
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRHeld)
	if f.count("merge 1") != 0 {
		t.Fatal("merged under a release hold")
	}

	// A refused merge fails the row once and is not retried for that head.
	if err := st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, UpdatedAt: rpStart}); err != nil {
		t.Fatal(err)
	}
	f.mergeErr = errors.New("branch protection")
	if wakes := tick(t, m); len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("wakes = %+v, want one release-pr-failed for the refused merge", wakes)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRFailed)
	if f.count("merge 1") != 1 {
		t.Fatalf("calls = %v, want the refused merge tried once", f.calls)
	}
}

func TestReleasePRsRateLimitPausesManager(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{listErr: &supervisorforge.RateLimitError{RetryAfter: time.Minute}}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())
	tick(t, m)
	tick(t, m)
	if f.count("list") != 1 {
		t.Fatalf("list calls = %d, want the manager paused after a rate limit", f.count("list"))
	}
	c.t = c.t.Add(2 * time.Minute)
	f.listErr = nil
	tick(t, m)
	if f.count("list") != 2 {
		t.Fatalf("list calls = %d, want the manager resumed after the retry time", f.count("list"))
	}
}

func TestReleasePRsApprovalCardIsKeyedByHubRepoID(t *testing.T) {
	st := newStore(t)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "1.0.0")}}
	tick(t, newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy()))

	// The Hub's decide path requires details.repo to equal the card's HubRepoID.
	card, err := st.GetApproval(context.Background(), supervisorflows.ReleasePRApprovalID(repoID, 1, rpSHA(1)))
	if err != nil {
		t.Fatalf("no card under the HubRepoID-keyed id: %v", err)
	}
	if d, err := supervisorflows.ParseReleasePRApprovalDetails(card.DetailsJSON); err != nil || d.Repo != repoID {
		t.Fatalf("details = %+v, %v; want repo %q", d, err, repoID)
	}
}

func TestReleasePRsDoNotMergeOverAConcurrentHubMerge(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "0.1.1"), rpPR(2, "0.2.1")}}
	// After the manager's snapshot, the Hub merges PR 2 from its approval card.
	f.onList = func() {
		if err := st.UpsertReleasePR(context.Background(), hubstore.ReleasePR{
			HubRepoID: repoID, PRNumber: 2, HeadRef: "release-please--branches--main--components--c2", HeadSHA: rpSHA(2),
			State: hubstore.ReleasePRMerging, FirstSeenAt: rpStart, UpdatedAt: rpStart,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tick(t, newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy()))
	if f.count("merge 1") != 0 || f.count("merge 2") != 0 {
		t.Fatalf("calls = %v, want no second merge while the Hub's merge holds the slot", f.calls)
	}
	wantState(t, st, 1, hubstore.ReleasePRAwaitingCI)
	if row := wantState(t, st, 2, hubstore.ReleasePRMerging); row.UpdatedAt.IsZero() {
		t.Fatalf("row 2 = %+v, want the Hub's row untouched", row)
	}
}

func TestReleasePRsFailedDurabilityWriteBeforeForgeCall(t *testing.T) {
	t.Run("nudge", func(t *testing.T) {
		st := newStore(t)
		pr := rpPR(1, "0.1.1")
		pr.ChecksState = ""
		f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
		c := &clock{t: rpStart}
		m := newReleaseManager(failingReleaseStore{Store: st, failStates: map[string]bool{hubstore.ReleasePRNudged: true}}, f, c, autoPolicy())
		tick(t, m)
		c.t = c.t.Add(2 * time.Minute)
		if _, err := m.Tick(context.Background()); err == nil {
			t.Fatal("Tick succeeded despite a failed nudge write")
		}
		if f.count("close 1") != 0 {
			t.Fatalf("calls = %v, want no forge call without a durable nudge", f.calls)
		}
		if row := releaseRow(t, st, 1); row.NudgeSHA != "" || row.State == hubstore.ReleasePRNudged {
			t.Fatalf("row = %+v, want no nudge recorded", row)
		}
	})
	t.Run("merge", func(t *testing.T) {
		st := newStore(t)
		f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "0.1.1")}}
		m := newReleaseManager(failingReleaseStore{Store: st, failStates: map[string]bool{hubstore.ReleasePRMerging: true}}, f, &clock{t: rpStart}, autoPolicy())
		if _, err := m.Tick(context.Background()); err == nil {
			t.Fatal("Tick succeeded despite a failed merging write")
		}
		if f.count("merge 1") != 0 {
			t.Fatalf("calls = %v, want no merge without a durable merging row", f.calls)
		}
		if row := releaseRow(t, st, 1); row.State == hubstore.ReleasePRMerging {
			t.Fatalf("row = %+v, want no merging state", row)
		}
	})
}

func TestReleasePRsNudgeStateAfterCloseAndReopen(t *testing.T) {
	for name, tc := range map[string]struct {
		closeErr, reopenErr error
		want                string
	}{
		"close and reopen ok": {want: hubstore.ReleasePRAwaitingCI},
		"close failed":        {closeErr: errors.New("boom"), want: hubstore.ReleasePRAwaitingCI},
		"reopen failed":       {reopenErr: errors.New("boom"), want: hubstore.ReleasePRNudged},
	} {
		t.Run(name, func(t *testing.T) {
			st := newStore(t)
			pr := rpPR(1, "0.1.1")
			pr.ChecksState = ""
			f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}, closeErr: tc.closeErr, reopenErr: tc.reopenErr}
			c := &clock{t: rpStart}
			m := newReleaseManager(st, f, c, autoPolicy())
			tick(t, m)
			c.t = c.t.Add(2 * time.Minute)
			tick(t, m)
			if f.count("close 1") != 1 {
				t.Fatalf("calls = %v, want one nudge", f.calls)
			}
			wantState(t, st, 1, tc.want)
		})
	}
}

func TestReleasePRsFailedReopenRetryWakes(t *testing.T) {
	st := newStore(t)
	if err := st.UpsertReleasePR(context.Background(), hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 1, HeadRef: "release-please--branches--main", HeadSHA: rpSHA(1),
		State: hubstore.ReleasePRNudged, NudgeSHA: rpSHA(1), FirstSeenAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	f := &fakeReleaseForge{got: map[int]fakeGotPR{}, reopenErr: errors.New("boom")}
	wakes := tick(t, newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy()))
	wantState(t, st, 1, hubstore.ReleasePRFailed)
	if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleasePRFailed {
		t.Fatalf("wakes = %+v, want one release-pr-failed", wakes)
	}
}

func TestReleasePRHeldUntilItsExactHeadIsAttested(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	pr := rpPR(1, "0.1.1")
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{pr}}
	c := &clock{t: rpStart}
	m := newReleaseManager(rig.st, f, c, autoPolicy())
	m.Attestation = rig.m

	// Green and mergeable, but no attestation: held, not merged.
	tick(t, m)
	row := wantState(t, rig.st, 1, hubstore.ReleasePRHeld)
	if row.LastError != "awaiting RC qualification for "+rpSHA(1)[:7] || f.count("merge 1") != 0 {
		t.Fatalf("row = %q, calls = %v; want held awaiting RC qualification and unmerged", row.LastError, f.calls)
	}

	// An attestation of the old head lands, but the head moves first: the PR
	// stays held and the unqualified new head does not prematurely supersede
	// existing qualifications.
	old := putQual(t, rig.st, hubstore.ReleaseQualification{HeadSHA: rpSHA(1), Component: "c1", Cycle: 1, Status: hubstore.ReleaseQualPassed})
	f.open[0].HeadSHA = rpSHA(2)
	tick(t, m)
	row = wantState(t, rig.st, 1, hubstore.ReleasePRHeld)
	if row.LastError != "awaiting RC qualification for "+rpSHA(2)[:7] || f.count("merge 1") != 0 {
		t.Fatalf("row = %q, calls = %v; want the moved head held", row.LastError, f.calls)
	}
	if q, err := rig.st.GetReleaseQualification(ctx, old.QualID); err != nil || q.Status != hubstore.ReleaseQualPassed {
		t.Fatalf("old attestation = %q, %v; want passed until new head is qualified", q.Status, err)
	}

	// The exact new head passes: the old attestation is superseded and the PR merges.
	putQual(t, rig.st, hubstore.ReleaseQualification{HeadSHA: rpSHA(2), Component: "c1", Cycle: 1, Status: hubstore.ReleaseQualPassed})
	tick(t, m)
	if q, err := rig.st.GetReleaseQualification(ctx, old.QualID); err != nil || q.Status != hubstore.ReleaseQualSuperseded {
		t.Fatalf("old attestation after new head passed = %q, %v; want superseded", q.Status, err)
	}
	if f.count("merge 1") != 1 {
		t.Fatalf("calls = %v, want PR 1 merged once attested", f.calls)
	}
	wantState(t, rig.st, 1, hubstore.ReleasePRVerifyingRelease)
}

func TestReleasePRsRespectReleaseOwner(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if _, err := st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
		HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: rpStart,
	}); err != nil {
		t.Fatal(err)
	}

	ready := rpPR(1, "0.1.1")
	conflicted := rpPR(2, "0.2.1")
	conflicted.MergeStateStatus = "DIRTY"
	noCI := rpPR(3, "0.3.1")
	noCI.ChecksState = ""
	major := rpPR(4, "2.0.0")

	f := &fakeReleaseForge{
		open: []supervisorforge.PRSummary{ready, conflicted, noCI, major},
		got:  map[int]fakeGotPR{},
		runs: map[string][]github.WorkflowRun{},
	}
	c := &clock{t: rpStart}
	m := newReleaseManager(st, f, c, autoPolicy())

	// Tick 1: ready auto-merge PR #1 is held (not merged); conflicting PR #2
	// still fails with its conflict wake; major PR #4 still raises its
	// approval card.
	wakes := tick(t, m)
	if f.count("merge 1") != 0 {
		t.Fatalf("calls = %v, want PR #1 not merged while admin owns release", f.calls)
	}
	row1 := wantState(t, st, 1, hubstore.ReleasePRHeld)
	if row1.LastError != "release owned by aaron" {
		t.Fatalf("PR #1 last_error = %q, want owner reason", row1.LastError)
	}
	wantState(t, st, 2, hubstore.ReleasePRFailed)
	if !slices.ContainsFunc(wakes, func(w supervisorflows.WakeException) bool { return w.Kind == hubsupervisor.WakeReleasePRConflict }) {
		t.Fatalf("wakes = %+v, want a conflict wake for PR #2 while admin owns release", wakes)
	}
	wantState(t, st, 4, hubstore.ReleasePRAwaitingApproval)
	if cards := pendingCards(t, st); len(cards) != 1 {
		t.Fatalf("pending cards = %+v, want approval card for major PR #4", cards)
	}

	// Tick 2 (after nudge window): PR #3 with no CI still gets nudged.
	c.t = c.t.Add(2 * time.Minute)
	tick(t, m)
	if f.count("close 3") != 1 || f.count("reopen 3") != 1 {
		t.Fatalf("calls = %v, want CI nudge on PR #3 while admin owns release", f.calls)
	}
	if f.count("merge 1") != 0 {
		t.Fatalf("calls = %v, want PR #1 still not merged", f.calls)
	}

	// Out-of-band merge by the admin is still reconciled into verifying_release.
	f.open = []supervisorforge.PRSummary{conflicted, noCI, major}
	f.got[1] = fakeGotPR{sha: rpSHA(100), merged: true}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRVerifyingRelease)

	// Returning ownership lets ready auto-merge PRs merge again.
	f.runs[rpSHA(100)] = []github.WorkflowRun{{DatabaseID: 10, WorkflowName: "release-please", Status: "completed", Conclusion: "success", CreatedAt: c.t}}
	ready5 := rpPR(5, "0.5.1")
	f.open = []supervisorforge.PRSummary{ready5}
	if err := st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRReleased)
	if f.count("merge 5") != 1 {
		t.Fatalf("calls = %v, want PR #5 merged once ownership returns to supervisor", f.calls)
	}
	wantState(t, st, 5, hubstore.ReleasePRVerifyingRelease)
}
