package hubcloseout

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
)

func initBareUpstream(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	bare := filepath.Join(t.TempDir(), "upstream.git")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(src, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(src, "add", "README.md")
	runGit(src, "commit", "-m", "init")
	runGit(src, "clone", "--bare", src, bare)
	return bare
}

type maintRunner struct {
	mu      sync.Mutex
	inner   process.Runner
	argvs   [][]string
	onMatch func(argv []string)
}

func (r *maintRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	cp := slices.Clone(argv)
	r.mu.Lock()
	r.argvs = append(r.argvs, cp)
	cb := r.onMatch
	r.mu.Unlock()
	if cb != nil {
		cb(cp)
	}
	inner := r.inner
	if inner == nil {
		inner = process.Default
	}
	return inner.Run(argv, opts)
}

func (r *maintRunner) recorded() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.argvs))
	copy(out, r.argvs)
	return out
}

func TestMaintainPreservesActiveWorktreeRemovesAgedOrphansAndSerializesPerMirror(t *testing.T) {
	upstream := initBareUpstream(t)
	wsDir := t.TempDir()

	repoA := hubstore.Repo{HubRepoID: "repo-a", GitRemoteURL: upstream}
	repoB := hubstore.Repo{HubRepoID: "repo-b", GitRemoteURL: upstream}
	// Ensure repoB sorts before repoA in os.ReadDir order so Pass 2 reaches
	// repoB while repoA's lock is still held by WithWorktree.
	if mirrorDirName(repoB.HubRepoID) > mirrorDirName(repoA.HubRepoID) {
		repoA, repoB = repoB, repoA
	}

	// Seed both mirrors so both exist on disk.
	seed := &Mirrors{Dir: wsDir}
	for _, repo := range []hubstore.Repo{repoA, repoB} {
		if err := seed.With(repo, func(string, process.Runner) error { return nil }); err != nil {
			t.Fatalf("seed mirror %s: %v", repo.HubRepoID, err)
		}
	}

	pathA := seed.Path(repoA.HubRepoID)
	pathB := seed.Path(repoB.HubRepoID)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	repoBMaintStarted := make(chan struct{})
	var repoBOnce sync.Once
	var repoAMaintStartedDuringWorktree bool
	var mu sync.Mutex
	worktreeActive := false

	rec := &maintRunner{
		inner: process.Default,
		onMatch: func(argv []string) {
			if slices.Contains(argv, pathB) && slices.Contains(argv, "worktree") && slices.Contains(argv, "prune") {
				repoBOnce.Do(func() { close(repoBMaintStarted) })
			}
			if slices.Contains(argv, pathA) && (slices.Contains(argv, "gc") || (slices.Contains(argv, "worktree") && slices.Contains(argv, "prune"))) {
				mu.Lock()
				if worktreeActive {
					repoAMaintStartedDuringWorktree = true
				}
				mu.Unlock()
			}
		},
	}
	mirrors := &Mirrors{Dir: wsDir, Runner: rec}

	entered := make(chan string, 1)
	release := make(chan struct{})
	wtErr := make(chan error, 1)
	go func() {
		wtErr <- mirrors.WithWorktree(context.Background(), repoA, "origin/main", func(w *Worktree) error {
			mu.Lock()
			worktreeActive = true
			mu.Unlock()
			entered <- filepath.Dir(w.Dir())
			<-release
			mu.Lock()
			worktreeActive = false
			mu.Unlock()
			return nil
		})
	}()

	activeParent := <-entered

	// Age the active worktree beyond 1h to prove preservation relies on
	// activeWorktrees tracking, not just mtime.
	twoHoursAgo := now.Add(-2 * time.Hour)
	if err := os.Chtimes(activeParent, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}

	// Create an aged orphan (> 1h) and a fresh orphan (< 1h).
	oldOrphan := filepath.Join(wsDir, "worktree-old-orphan")
	if err := os.MkdirAll(oldOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldOrphan, "stale.txt"), []byte("orphan payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(oldOrphan, twoHoursAgo, twoHoursAgo); err != nil {
		t.Fatal(err)
	}

	freshOrphan := filepath.Join(wsDir, "worktree-fresh-orphan")
	if err := os.MkdirAll(freshOrphan, 0o755); err != nil {
		t.Fatal(err)
	}
	thirtyMinAgo := now.Add(-30 * time.Minute)
	if err := os.Chtimes(freshOrphan, thirtyMinAgo, thirtyMinAgo); err != nil {
		t.Fatal(err)
	}

	activeIDs := map[string]struct{}{
		repoA.HubRepoID: {},
		repoB.HubRepoID: {},
	}
	type maintOutcome struct {
		res MirrorGCResult
		err error
	}
	maintDone := make(chan maintOutcome, 1)
	go func() {
		res, err := mirrors.Maintain(context.Background(), activeIDs, MirrorGCOptions{
			Now: func() time.Time { return now },
		})
		maintDone <- maintOutcome{res: res, err: err}
	}()

	// Wait until Pass 1 finished and Pass 2 reached repoB's git worktree prune,
	// while repoA is still inside WithWorktree.
	select {
	case <-repoBMaintStarted:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("timed out waiting for repoB maintenance to start")
	}

	// While WithWorktree is still active:
	if _, err := os.Stat(activeParent); err != nil {
		t.Errorf("active worktree %s was removed while in flight: %v", activeParent, err)
	}
	if _, err := os.Stat(oldOrphan); !os.IsNotExist(err) {
		t.Errorf("aged orphan worktree %s still exists: %v", oldOrphan, err)
	}
	if _, err := os.Stat(freshOrphan); err != nil {
		t.Errorf("fresh orphan worktree %s was removed prematurely: %v", freshOrphan, err)
	}

	// Release WithWorktree so repoA's lock is freed and Maintain completes.
	close(release)
	if err := <-wtErr; err != nil {
		t.Fatalf("WithWorktree: %v", err)
	}
	out := <-maintDone
	if out.err != nil {
		t.Fatalf("Maintain: %v", out.err)
	}
	if out.res.RemovedWorktrees != 1 {
		t.Errorf("RemovedWorktrees = %d, want 1", out.res.RemovedWorktrees)
	}
	if out.res.ReclaimedBytes <= 0 {
		t.Errorf("ReclaimedBytes = %d, want > 0", out.res.ReclaimedBytes)
	}
	if out.res.MaintainedMirrors != 2 {
		t.Errorf("MaintainedMirrors = %d, want 2", out.res.MaintainedMirrors)
	}

	mu.Lock()
	raced := repoAMaintStartedDuringWorktree
	mu.Unlock()
	if raced {
		t.Error("repoA maintenance ran concurrently with WithWorktree instead of waiting on per-mirror mutex")
	}

	// Verify activeWorktrees was deregistered when WithWorktree returned.
	if mirrors.isActiveWorktree(activeParent) {
		t.Errorf("activeParent %s still registered in activeWorktrees after WithWorktree exited", activeParent)
	}

	// Verify git commands: both mirrors ran `worktree prune` and `gc --auto --cruft`, never `--prune=now`.
	var sawPruneA, sawGCA, sawPruneB, sawGCB bool
	for _, argv := range rec.recorded() {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "--prune=now") {
			t.Errorf("forbidden --prune=now in git command: %v", argv)
		}
		if slices.Contains(argv, pathA) {
			if slices.Contains(argv, "worktree") && slices.Contains(argv, "prune") {
				sawPruneA = true
			}
			if slices.Contains(argv, "gc") && slices.Contains(argv, "--auto") && slices.Contains(argv, "--cruft") {
				sawGCA = true
			}
		}
		if slices.Contains(argv, pathB) {
			if slices.Contains(argv, "worktree") && slices.Contains(argv, "prune") {
				sawPruneB = true
			}
			if slices.Contains(argv, "gc") && slices.Contains(argv, "--auto") && slices.Contains(argv, "--cruft") {
				sawGCB = true
			}
		}
	}
	if !sawPruneA || !sawGCA || !sawPruneB || !sawGCB {
		t.Errorf("missing expected maintenance commands: pruneA=%v gcA=%v pruneB=%v gcB=%v", sawPruneA, sawGCA, sawPruneB, sawGCB)
	}
}

func TestMaintainOrphanMirrorEvictionAndNilRepoSetFailSafe(t *testing.T) {
	upstream := initBareUpstream(t)
	wsDir := t.TempDir()

	activeRepo := hubstore.Repo{HubRepoID: "org/active", GitRemoteURL: upstream}
	orphanOld := hubstore.Repo{HubRepoID: "org/orphan-old", GitRemoteURL: upstream}
	orphanFresh := hubstore.Repo{HubRepoID: "org/orphan-fresh", GitRemoteURL: upstream}

	mirrors := &Mirrors{Dir: wsDir}
	for _, repo := range []hubstore.Repo{activeRepo, orphanOld, orphanFresh} {
		if err := mirrors.With(repo, func(string, process.Runner) error { return nil }); err != nil {
			t.Fatalf("seed mirror %s: %v", repo.HubRepoID, err)
		}
	}

	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	ageMirror := func(repo hubstore.Repo, age time.Duration) {
		t.Helper()
		ts := now.Add(-age)
		if err := os.Chtimes(mirrors.Path(repo.HubRepoID), ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	ageMirror(activeRepo, 48*time.Hour)
	ageMirror(orphanOld, 25*time.Hour)
	ageMirror(orphanFresh, 12*time.Hour)

	// Fail-safe: nil activeHubRepoIDs (e.g. ListRepos failed) must never evict any mirror.
	resNil, err := mirrors.Maintain(context.Background(), nil, MirrorGCOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Maintain(nil): %v", err)
	}
	if resNil.RemovedMirrors != 0 {
		t.Errorf("Maintain(nil) RemovedMirrors = %d, want 0", resNil.RemovedMirrors)
	}
	if resNil.MaintainedMirrors != 3 {
		t.Errorf("Maintain(nil) MaintainedMirrors = %d, want 3", resNil.MaintainedMirrors)
	}
	if _, err := os.Stat(mirrors.Path(orphanOld.HubRepoID)); err != nil {
		t.Fatalf("Maintain(nil) evicted orphanOld mirror: %v", err)
	}

	// Re-stamp ages in case git maintenance touched directory mtimes.
	ageMirror(activeRepo, 48*time.Hour)
	ageMirror(orphanOld, 25*time.Hour)
	ageMirror(orphanFresh, 12*time.Hour)

	// With authoritative active set, only unreferenced mirrors > 24h are evicted.
	res, err := mirrors.Maintain(context.Background(), map[string]struct{}{
		activeRepo.HubRepoID: {},
	}, MirrorGCOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Maintain(active): %v", err)
	}
	if res.RemovedMirrors != 1 {
		t.Errorf("RemovedMirrors = %d, want 1", res.RemovedMirrors)
	}
	if res.ReclaimedBytes <= 0 {
		t.Errorf("ReclaimedBytes = %d, want > 0", res.ReclaimedBytes)
	}
	if res.MaintainedMirrors != 2 {
		t.Errorf("MaintainedMirrors = %d, want 2", res.MaintainedMirrors)
	}
	if _, err := os.Stat(mirrors.Path(orphanOld.HubRepoID)); !os.IsNotExist(err) {
		t.Errorf("orphanOld mirror still exists after eviction: %v", err)
	}
	if _, err := os.Stat(mirrors.Path(activeRepo.HubRepoID)); err != nil {
		t.Errorf("activeRepo mirror was evicted: %v", err)
	}
	if _, err := os.Stat(mirrors.Path(orphanFresh.HubRepoID)); err != nil {
		t.Errorf("orphanFresh mirror (< 24h) was evicted prematurely: %v", err)
	}
}
