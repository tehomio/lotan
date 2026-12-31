package hubsupervisor_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeSyncForge scripts the open PRs and the base branch head. BranchSyncForge
// has no UpdateBranch, so the syncer cannot call update-branch at all; heads
// counts the base-branch reads that only a conflicting PR needs.
type fakeSyncForge struct {
	prs      []supervisorforge.PRSummary
	base     string
	headsErr error
	heads    int
}

var _ hubsupervisor.BranchSyncForge = (*fakeSyncForge)(nil)

func (f *fakeSyncForge) ListOpenPRs(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return f.prs, nil
}

func (f *fakeSyncForge) BranchHeadSHA(context.Context, hubstore.Repo, string) (string, error) {
	f.heads++
	return f.base, f.headsErr
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func behindPR(number int, title, author, headRef string) supervisorforge.PRSummary {
	return supervisorforge.PRSummary{
		Number: number, Title: title, Author: author, HeadRef: headRef, BaseRef: "main",
		HeadSHA: shaA, BaseSHA: shaB, Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND",
	}
}

func conflictingPR(number int, title, author, headRef string) supervisorforge.PRSummary {
	pr := behindPR(number, title, author, headRef)
	pr.Mergeable, pr.MergeStateStatus = "CONFLICTING", "DIRTY"
	return pr
}

func newSyncer(st hubstore.Store, f *fakeSyncForge, c *clock) *hubsupervisor.BranchSyncer {
	return &hubsupervisor.BranchSyncer{Store: st, Forge: f, Deps: releasetrain.DefaultDepMatcher(), Now: c.now}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side continuous branch sync for held pull requests
func TestBranchSyncWatchesOnlyHeldPRs(t *testing.T) {
	ctx := context.Background()
	st := newStore(t) // no release-train row: patch-only
	draft := conflictingPR(5, "feat: draft", "alice", "feat/draft")
	draft.Draft = true
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{
		conflictingPR(1, "feat: widget", "alice", "feat/widget"),
		conflictingPR(2, "fix: typo", "alice", "fix/typo"),
		conflictingPR(3, "Update dependency x to v2", "renovate[bot]", "renovate/x"),
		conflictingPR(4, "chore(main): release 1.0.0", "bot", "release-please--branches--main"),
		draft,
		behindPR(6, "feat: behind", "alice", "feat/behind"),
	}}
	changed := 0
	s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})
	s.OnChange = func(string) { changed++ }

	wakes, err := s.Tick(ctx)
	if err != nil || len(wakes) != 1 || wakes[0].Target != "#1" || wakes[0].Kind != hubsupervisor.WakeBranchSyncConflict {
		t.Fatalf("Tick = %v, %v; want one branch-sync-conflict wake for the held feat PR 1", wakes, err)
	}
	if f.heads != 1 {
		t.Fatalf("base reads = %d, want one (only PR 1 conflicts and is eligible)", f.heads)
	}
	if state, err := st.GetPRSyncState(ctx, repoID, 1); err != nil || state.Status != hubstore.PRSyncConflict {
		t.Fatalf("PR 1 sync state = %+v, %v; want conflict", state, err)
	}
	for _, n := range []int{2, 3, 4, 5, 6} {
		if _, err := st.GetPRSyncState(ctx, repoID, n); !errors.Is(err, hubstore.ErrNotFound) {
			t.Fatalf("PR %d sync state err = %v, want none (skipped or merely behind)", n, err)
		}
	}
	if audit, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: hubsupervisor.AuditActionPRSync}); err != nil || len(audit) != 0 {
		t.Fatalf("pr.sync audit = %+v, %v; want none", audit, err)
	}
	if changed == 0 {
		t.Fatal("OnChange not called after the conflict was recorded")
	}
}

func TestBranchSyncSkipsAutoMergeablePRsOutsidePatchOnly(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	needsHuman := conflictingPR(2, "feat: gated", "alice", "feat/gated")
	needsHuman.Labels = []string{"Needs-Human"}
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget"), needsHuman}}
	wakes, err := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)}).Tick(ctx)
	if err != nil || len(wakes) != 1 || wakes[0].Target != "#2" {
		t.Fatalf("Tick = %v, %v; want one wake for the needs-human PR 2 only", wakes, err)
	}
	if _, err := st.GetPRSyncState(ctx, repoID, 1); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("auto-mergeable PR 1 sync state err = %v, want none", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side continuous branch sync for held pull requests
func TestBranchSyncConflictWakesOncePerPair(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget")}}
	s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})

	wakes, err := s.Tick(ctx)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeBranchSyncConflict {
		t.Fatalf("Tick = %v, %v; want one branch-sync-conflict wake", wakes, err)
	}
	if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status != hubstore.PRSyncConflict || state.ConflictNotified == "" {
		t.Fatalf("sync state = %+v, want a notified conflict", state)
	}
	if wakes, err = s.Tick(ctx); err != nil || len(wakes) != 0 {
		t.Fatalf("second Tick = %v, %v; want no wake for the same pair", wakes, err)
	}

	f.base = "cccccccccccccccccccccccccccccccccccccccc" // the base moved: a new pair
	if wakes, err = s.Tick(ctx); err != nil || len(wakes) != 1 {
		t.Fatalf("Tick after base move = %v, %v; want a new wake", wakes, err)
	}
	f.prs[0].HeadSHA = shaB // the head moved: a new pair
	if wakes, err = s.Tick(ctx); err != nil || len(wakes) != 1 {
		t.Fatalf("Tick after head move = %v, %v; want a new wake", wakes, err)
	}
}

func TestBranchSyncConflictDoesNotRewakeAfterTransientClear(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget")}}
	s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})

	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 1 {
		t.Fatalf("initial conflict Tick = %v, %v; want one wake", wakes, err)
	}

	// Transiently clears to MERGEABLE/BEHIND at the same (headSha, baseSha).
	f.prs[0].Mergeable, f.prs[0].MergeStateStatus = "MERGEABLE", "BEHIND"
	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 0 {
		t.Fatalf("cleared Tick = %v, %v; want no wake", wakes, err)
	}
	if state, err := st.GetPRSyncState(ctx, repoID, 1); err != nil || state.Status != hubstore.PRSyncSynced {
		t.Fatalf("cleared sync state = %+v, %v; want synced", state, err)
	}

	// Returns to CONFLICTING at the unchanged (headSha, baseSha): state reverts
	// to conflict without emitting a duplicate wake.
	f.prs[0].Mergeable, f.prs[0].MergeStateStatus = "CONFLICTING", "DIRTY"
	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 0 {
		t.Fatalf("re-conflict Tick at same pair = %v, %v; want no duplicate wake", wakes, err)
	}
	if state, err := st.GetPRSyncState(ctx, repoID, 1); err != nil || state.Status != hubstore.PRSyncConflict {
		t.Fatalf("re-conflict sync state = %+v, %v; want conflict", state, err)
	}

	// Moving the base branch forms a new pair and wakes again.
	f.base = "cccccccccccccccccccccccccccccccccccccccc"
	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 1 {
		t.Fatalf("Tick after base move = %v, %v; want a new wake", wakes, err)
	}
}

func TestBranchSyncMatchesConflictStatusCaseInsensitively(t *testing.T) {
	ctx := context.Background()
	for name, edit := range map[string]func(*supervisorforge.PRSummary){
		"conflicting": func(pr *supervisorforge.PRSummary) { pr.Mergeable = " conflicting " },
		"dirty":       func(pr *supervisorforge.PRSummary) { pr.MergeStateStatus = "dirty" },
	} {
		t.Run(name, func(t *testing.T) {
			pr := behindPR(1, "feat: widget", "alice", "feat/widget")
			edit(&pr)
			f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{pr}}
			wakes, err := newSyncer(newStore(t), f, &clock{t: time.Unix(1_700_000_000, 0)}).Tick(ctx)
			if err != nil || len(wakes) != 1 {
				t.Fatalf("Tick = %v, %v; want one wake", wakes, err)
			}
		})
	}
}

func TestBranchSyncClearsResolvedConflictWhenMergeable(t *testing.T) {
	ctx := context.Background()
	for _, resolved := range []string{"CLEAN", "BEHIND"} {
		t.Run(resolved, func(t *testing.T) {
			st := newStore(t)
			f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget")}}
			s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})
			if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 1 {
				t.Fatalf("Tick = %v, %v; want one wake", wakes, err)
			}
			if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status != hubstore.PRSyncConflict {
				t.Fatalf("sync state = %+v, want conflict", state)
			}

			f.prs[0].Mergeable, f.prs[0].MergeStateStatus = "mergeable", resolved
			heads := f.heads
			if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 0 {
				t.Fatalf("Tick = %v, %v; want no wake", wakes, err)
			}
			if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status != hubstore.PRSyncSynced {
				t.Fatalf("sync state = %+v, want the resolved conflict cleared", state)
			}
			if f.heads != heads {
				t.Fatal("a mergeable PR read the base branch")
			}
		})
	}
}

func TestBranchSyncRateLimitPausesUntilRetryAfter(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, headsErr: &supervisorforge.RateLimitError{RetryAfter: 10 * time.Minute},
		prs: []supervisorforge.PRSummary{
			conflictingPR(1, "feat: a", "alice", "feat/a"),
			conflictingPR(2, "feat: b", "alice", "feat/b"),
		}}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s := newSyncer(st, f, c)

	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 0 {
		t.Fatalf("Tick = %v, %v; want a clean stop", wakes, err)
	}
	if f.heads != 1 {
		t.Fatalf("base reads = %d, want the tick to stop at the rate limit", f.heads)
	}
	if _, err := st.GetPRSyncState(ctx, repoID, 1); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("a rate-limited PR must not be recorded, got %v", err)
	}

	c.t = c.t.Add(5 * time.Minute)
	if _, err := s.Tick(ctx); err != nil || f.heads != 1 {
		t.Fatalf("Tick during backoff read the forge %d times (err %v)", f.heads, err)
	}
	c.t = c.t.Add(6 * time.Minute)
	f.headsErr = nil
	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 2 {
		t.Fatalf("Tick after backoff = %v, %v; want both conflicts woken", wakes, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side continuous branch sync for held pull requests
func TestHostRunsBranchSyncAndRoutesConflictWake(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget")}}
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{Sink: sink, BranchSync: newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})})

	if err := h.SyncBranches(ctx); err != nil {
		t.Fatal(err)
	}
	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetFlow() != hubsupervisor.BranchSyncFlowName || wakes[0].GetKind() != hubsupervisor.WakeBranchSyncConflict {
		t.Fatalf("wakes = %v, want one branch-sync conflict wake", wakes)
	}
}

func TestHostRunFiresShortSyncIntervalPromptly(t *testing.T) {
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "feat/widget")}}
	ran := make(chan struct{}, 1)
	s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})
	s.OnChange = func(string) {
		select {
		case ran <- struct{}{}:
		default:
		}
	}
	h := newHost(t, hubsupervisor.Options{BranchSync: s, BranchSyncInterval: 60 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	select {
	case <-ran:
	case <-ctx.Done():
		t.Fatal("the branch syncer did not run within a short interval; the default 15s tick was not clamped")
	}
	cancel()
	<-done
}

// A release run's failed soak holds the train for that run: closeout merges
// the run's own fix pull request through ServerForge like the hub server's
// merge route does, and every other pull request stays held.
func TestServerForgeMergesOnlyTheRunsOwnFixPRThroughItsHold(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	forge := supervisorforge.NewFakeClient()
	forge.PRs = []supervisorforge.PRSummary{
		{Number: 7, Title: "fix: soak regression", HeadRef: "fix/soak", HeadSHA: shaA, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 8, Title: "fix: unrelated", HeadRef: "fix/other", HeadSHA: shaB, ChecksState: "SUCCESS", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
	}
	plan := approvedPlan()
	plan.FixPRs = []int{7}
	plan.FixPRHeads = map[int]string{7: shaA}
	sf := hubsupervisor.ServerForge{Forges: fakeForges{forge}, Trains: st, Holds: st, Repos: st, Plans: &fakePlanSource{plan: plan}}
	if held, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", time.Now()); err != nil || !held {
		t.Fatalf("SetRunHold = %v, %v; want the hub's run hold set", held, err)
	}

	if err := sf.MergePR(ctx, repoID, 8, shaB, supervisorforge.MergeSquash); !errors.Is(err, hubcloseout.ErrMergeBlocked) {
		t.Fatalf("unrelated PR merge error = %v, want it held by the release hold", err)
	}
	if err := sf.MergePR(ctx, repoID, 7, shaA, supervisorforge.MergeSquash); err != nil {
		t.Fatalf("the run's fix PR merge error = %v, want it merged through its run's hold", err)
	}
	if len(forge.Merges) != 1 || forge.Merges[0].Number != 7 {
		t.Fatalf("merges = %+v, want only the run's fix PR #7", forge.Merges)
	}
}

func TestServerForgeGatesReleasePleasePRsByBump(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	forge := supervisorforge.NewFakeClient()
	for i, title := range []string{"chore(main): release 0.14.1", "chore(main): release 0.14.0", "chore(main): release 1.0.0"} {
		forge.PRs = append(forge.PRs, supervisorforge.PRSummary{
			Number: i + 1, Title: title, HeadRef: "release-please--branches--main", HeadSHA: shaA,
			Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		})
	}
	sf := hubsupervisor.ServerForge{Forges: fakeForges{forge}, Trains: st}
	for number, wantBlocked := range map[int]bool{1: false, 2: false, 3: true} {
		err := sf.MergePR(ctx, repoID, number, shaA, supervisorforge.MergeSquash)
		if blocked := err != nil; blocked != wantBlocked {
			t.Fatalf("release PR #%d merge error = %v, want blocked=%v", number, err, wantBlocked)
		}
	}
	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	if err := sf.MergePR(ctx, repoID, 3, shaA, supervisorforge.MergeSquash); err == nil {
		t.Fatal("a major Release Please PR merged automatically in accepting-capabilities")
	}
}
