package hubsupervisor_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeSyncForge scripts the open PRs, the base branch head and the
// update-branch answer per PR, and records every update-branch call.
type fakeSyncForge struct {
	prs     []supervisorforge.PRSummary
	base    string
	updates map[int]error
	calls   []int
	heads   int
}

func (f *fakeSyncForge) ListOpenPRs(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return f.prs, nil
}

func (f *fakeSyncForge) BranchHeadSHA(context.Context, hubstore.Repo, string) (string, error) {
	f.heads++
	return f.base, nil
}

func (f *fakeSyncForge) UpdateBranch(_ context.Context, _ hubstore.Repo, number int, _ string) error {
	f.calls = append(f.calls, number)
	return f.updates[number]
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func behindPR(number int, title, author, headRef string) supervisorforge.PRSummary {
	return supervisorforge.PRSummary{
		Number: number, Title: title, Author: author, HeadRef: headRef, BaseRef: "main",
		HeadSHA: shaA, BaseSHA: shaB, Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND",
	}
}

func newSyncer(st hubstore.Store, f *fakeSyncForge, c *clock) *hubsupervisor.BranchSyncer {
	return &hubsupervisor.BranchSyncer{Store: st, Forge: f, Deps: releasetrain.DefaultDepMatcher(), Now: c.now}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests
func TestBranchSyncUpdatesOnlyHeldPRs(t *testing.T) {
	ctx := context.Background()
	st := newStore(t) // no release-train row: patch-only
	draft := behindPR(5, "feat: draft", "alice", "feat/draft")
	draft.Draft = true
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{
		behindPR(1, "feat: widget", "alice", "feat/widget"),
		behindPR(2, "fix: typo", "alice", "fix/typo"),
		behindPR(3, "Update dependency x to v2", "renovate[bot]", "renovate/x"),
		behindPR(4, "chore(main): release 1.0.0", "bot", "release-please--branches--main"),
		draft,
	}}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	changed := 0
	s := newSyncer(st, f, c)
	s.OnChange = func(string) { changed++ }

	wakes, err := s.Tick(ctx)
	if err != nil || len(wakes) != 0 {
		t.Fatalf("Tick = %v, %v; want no wakes and no error", wakes, err)
	}
	if !slices.Equal(f.calls, []int{1}) {
		t.Fatalf("update-branch calls = %v, want only the held feat PR 1", f.calls)
	}
	state, err := st.GetPRSyncState(ctx, repoID, 1)
	if err != nil || state.Status != hubstore.PRSyncSynced || state.LastSyncedAt == nil {
		t.Fatalf("sync state = %+v, %v; want synced", state, err)
	}
	audit, err := st.ListAudit(ctx, hubstore.AuditFilter{Action: "pr.sync"})
	if err != nil || len(audit) != 1 || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("pr.sync audit = %+v, %v; want one ok row", audit, err)
	}
	if changed == 0 {
		t.Fatal("OnChange not called after the update")
	}
}

func TestBranchSyncSkipsAutoMergeablePRsOutsidePatchOnly(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	setMode(t, st, hubstore.ModeAcceptingCapabilities)
	needsHuman := behindPR(2, "feat: gated", "alice", "feat/gated")
	needsHuman.Labels = []string{"Needs-Human"}
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{behindPR(1, "feat: widget", "alice", "feat/widget"), needsHuman}}
	if _, err := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.calls, []int{2}) {
		t.Fatalf("update-branch calls = %v, want only the needs-human PR 2", f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests
func TestBranchSyncConflictBacksOffAndWakesOncePerPair(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, updates: map[int]error{1: supervisorforge.ErrUpdateBranchConflict},
		prs: []supervisorforge.PRSummary{behindPR(1, "feat: widget", "alice", "feat/widget")}}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s := newSyncer(st, f, c)

	wakes, err := s.Tick(ctx)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeBranchSyncConflict {
		t.Fatalf("Tick = %v, %v; want one branch-sync-conflict wake", wakes, err)
	}
	if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status != hubstore.PRSyncConflict || state.ConflictNotified == "" {
		t.Fatalf("sync state = %+v, want a notified conflict", state)
	}

	c.t = c.t.Add(time.Hour)
	wakes, err = s.Tick(ctx)
	if err != nil || len(wakes) != 0 || len(f.calls) != 1 {
		t.Fatalf("second Tick = %v, %v with %d calls; want backoff: no wake, no new call", wakes, err, len(f.calls))
	}

	// The base moved: the pair is new, so the sync is tried again and, still
	// conflicting, wakes again.
	f.base = "cccccccccccccccccccccccccccccccccccccccc"
	wakes, err = s.Tick(ctx)
	if err != nil || len(wakes) != 1 || len(f.calls) != 2 {
		t.Fatalf("Tick after base move = %v, %v with %d calls; want a retry and a new wake", wakes, err, len(f.calls))
	}
}

func TestBranchSyncRecordsListedConflictWithoutCallingGitHub(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	pr := behindPR(1, "feat: widget", "alice", "feat/widget")
	pr.Mergeable, pr.MergeStateStatus = "CONFLICTING", "DIRTY"
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{pr}}
	s := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)})
	for i, want := range []int{1, 0} {
		wakes, err := s.Tick(ctx)
		if err != nil || len(wakes) != want {
			t.Fatalf("Tick %d = %v, %v; want %d wakes", i, wakes, err, want)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("update-branch called %v for a conflicting PR", f.calls)
	}

	// The conflict resolves: a clean PR clears the stored conflict.
	f.prs[0].Mergeable, f.prs[0].MergeStateStatus = "MERGEABLE", "CLEAN"
	if _, err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status != hubstore.PRSyncSynced {
		t.Fatalf("sync state = %+v, want the resolved conflict cleared", state)
	}
}

func TestBranchSyncCooldownAndHeadMismatch(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, updates: map[int]error{},
		prs: []supervisorforge.PRSummary{behindPR(1, "feat: widget", "alice", "feat/widget")}}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s := newSyncer(st, f, c)

	for _, step := range []struct {
		advance time.Duration
		calls   int
	}{{0, 1}, {time.Minute, 1}, {2 * time.Minute, 2}} {
		c.t = c.t.Add(step.advance)
		if _, err := s.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if len(f.calls) != step.calls {
			t.Fatalf("after +%s: %d calls, want %d (cooldown)", step.advance, len(f.calls), step.calls)
		}
	}

	// A moved head is retried later and never recorded as a conflict.
	f.prs[0].HeadSHA = shaB
	f.updates[1] = supervisorforge.ErrUpdateBranchHeadMismatch
	wakes, err := s.Tick(ctx)
	if err != nil || len(wakes) != 0 {
		t.Fatalf("Tick = %v, %v; want no wake on a head mismatch", wakes, err)
	}
	if state, _ := st.GetPRSyncState(ctx, repoID, 1); state.Status == hubstore.PRSyncConflict {
		t.Fatalf("sync state = %+v, head mismatch must not record a conflict", state)
	}
}

func TestBranchSyncRateLimitPausesUntilRetryAfter(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, updates: map[int]error{1: &supervisorforge.RateLimitError{RetryAfter: 10 * time.Minute}},
		prs: []supervisorforge.PRSummary{
			behindPR(1, "feat: a", "alice", "feat/a"),
			behindPR(2, "feat: b", "alice", "feat/b"),
		}}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s := newSyncer(st, f, c)

	if wakes, err := s.Tick(ctx); err != nil || len(wakes) != 0 {
		t.Fatalf("Tick = %v, %v; want a clean stop", wakes, err)
	}
	if !slices.Equal(f.calls, []int{1}) {
		t.Fatalf("calls = %v, want the tick to stop at the rate limit", f.calls)
	}
	if _, err := st.GetPRSyncState(ctx, repoID, 1); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("a rate-limited PR must not be recorded, got %v", err)
	}

	c.t = c.t.Add(5 * time.Minute)
	if _, err := s.Tick(ctx); err != nil || len(f.calls) != 1 {
		t.Fatalf("Tick during backoff made calls %v (err %v)", f.calls, err)
	}
	c.t = c.t.Add(6 * time.Minute)
	f.updates = map[int]error{}
	if _, err := s.Tick(ctx); err != nil || !slices.Equal(f.calls, []int{1, 1, 2}) {
		t.Fatalf("calls after backoff = %v (err %v), want syncing to resume", f.calls, err)
	}
}

func TestBranchSyncCapsUpdatesPerRepo(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB}
	for n := 1; n <= 8; n++ {
		f.prs = append(f.prs, behindPR(n, "feat: x", "alice", "feat/x"))
	}
	if _, err := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)}).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != hubsupervisor.DefaultBranchSyncMaxUpdatesPerRepo {
		t.Fatalf("calls = %v, want %d per repo per tick", f.calls, hubsupervisor.DefaultBranchSyncMaxUpdatesPerRepo)
	}
}

func TestBranchSyncSkipsBaseLookupWhenNothingIsBehind(t *testing.T) {
	st := newStore(t)
	pr := behindPR(1, "feat: widget", "alice", "feat/widget")
	pr.MergeStateStatus = "CLEAN"
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{pr}}
	if _, err := newSyncer(st, f, &clock{t: time.Unix(1_700_000_000, 0)}).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.heads != 0 || len(f.calls) != 0 {
		t.Fatalf("base lookups = %d, updates = %v; want none for a clean PR", f.heads, f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Server-side continuous branch sync for held pull requests
func TestHostRunsBranchSyncAndRoutesConflictWake(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeSyncForge{base: shaB, updates: map[int]error{1: supervisorforge.ErrUpdateBranchConflict},
		prs: []supervisorforge.PRSummary{behindPR(1, "feat: widget", "alice", "feat/widget")}}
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
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{behindPR(1, "feat: widget", "alice", "feat/widget")}}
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
