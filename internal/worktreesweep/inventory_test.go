package worktreesweep

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// Why real git: inventory's inputs are git's own answers — which trees
// `worktree list` registers and whether a path is still the checkout git
// registered there. The git-list failure alone is scripted.

// inventoryFixture is a primary checkout at <root>/repo whose sibling root is
// <root>, a state dir at <root>/state (itself a sibling that never matches
// name_template), and the store over it.
type inventoryFixture struct {
	root, repo, base string
	cfg              config.Config
	st               *store.Store
}

func newInventoryFixture(t *testing.T) inventoryFixture {
	t.Helper()
	requireGit(t)
	isolateGit(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	repo := filepath.Join(root, "repo")
	git(t, root, "init", "-q", "-b", "main", repo)
	git(t, repo, "config", "user.name", "fixture")
	git(t, repo, "config", "user.email", "fixture@example.com")
	git(t, repo, "config", "commit.gpgsign", "false")
	writeFile(t, filepath.Join(repo, "tracked.txt"), "base\n")
	writeFile(t, filepath.Join(repo, ".gitignore"), ".worktrees/\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")

	cfg := config.DefaultConfig(repo)
	cfg.StateDir = filepath.Join(root, "state")
	return inventoryFixture{
		root: root, repo: repo, base: git(t, repo, "rev-parse", "HEAD"),
		cfg: cfg, st: store.New(cfg, nil),
	}
}

// liveRun journals a claimed run of bead and, when path is set, its
// worktree_ready.
func (f inventoryFixture) liveRun(t *testing.T, runID, bead, path, branch string) {
	t.Helper()
	if _, err := f.st.Record(runID, events.RunClaimed, map[string]any{"bead": bead}, events.ActorScheduler); err != nil {
		t.Fatalf("record claim: %v", err)
	}
	if path == "" {
		return
	}
	data := map[string]any{"path": path, "branch": branch}
	if _, err := f.st.Record(runID, events.RunWorktreeReady, data, events.ActorScheduler); err != nil {
		t.Fatalf("record worktree_ready: %v", err)
	}
}

// archivedRun writes an archived run's summary.json naming path.
func (f inventoryFixture) archivedRun(t *testing.T, runID, bead, path, branch string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"run_id": runID, "bead_id": bead, "worktree": path, "branch": branch})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	writeFile(t, filepath.Join(f.cfg.ArchiveDir(), runID+"-20260101T000000Z", "summary.json"), string(body))
}

func (f inventoryFixture) run(t *testing.T) []candidate {
	t.Helper()
	got, err := inventory(&f.cfg, f.st, nil)
	if err != nil {
		t.Fatalf("inventory: %v", err)
	}
	return got
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
}

func diffCandidates(t *testing.T, got, want []candidate) {
	t.Helper()
	byPath := map[string]candidate{}
	for _, c := range got {
		byPath[c.Path] = c
	}
	for _, w := range want {
		g, ok := byPath[w.Path]
		if !ok {
			t.Errorf("missing %s", w.Path)
			continue
		}
		if g != w {
			t.Errorf("%s:\n got  %+v\n want %+v", w.Path, g, w)
		}
		delete(byPath, w.Path)
	}
	for path, c := range byPath {
		t.Errorf("unexpected %s: %+v", path, c)
	}
}

func TestInventoryListsEveryTreeAndDirInScopeOnce(t *testing.T) {
	f := newInventoryFixture(t)
	root, repo := f.root, f.repo
	wt := filepath.Join(repo, ".worktrees")

	// Live run tree.
	live := filepath.Join(root, "tevel-sched-live")
	git(t, repo, "worktree", "add", "-q", "-b", "sched/live", live, "main")
	f.liveRun(t, "tevel-live", "tevel-live", live, "sched/live")

	// Archived run tree, and an unregistered sibling an archived run names:
	// it takes its branch from the record.
	arch := filepath.Join(root, "tevel-sched-arch")
	git(t, repo, "worktree", "add", "-q", "-b", "sched/arch", arch, "main")
	f.archivedRun(t, "tevel-arch", "tevel-arch", arch, "sched/arch")
	stale := filepath.Join(root, "tevel-sched-stale")
	writeFile(t, filepath.Join(stale, "left.txt"), "x\n")
	f.archivedRun(t, "tevel-stale", "tevel-stale", stale, "sched/stale")

	// An unreadable summary (not JSON) is skipped, not fatal.
	writeFile(t, filepath.Join(f.cfg.ArchiveDir(), "tevel-bad-20260101T000000Z", "summary.json"), "{not json")

	// Detached registered tree: a run record names a branch, which it never takes.
	det := filepath.Join(root, "tevel-sched-det")
	git(t, repo, "worktree", "add", "-q", "--detach", det, "main")
	f.archivedRun(t, "tevel-det", "tevel-det", det, "sched/det")

	// Sibling dirs with no record, empty and not.
	empty := filepath.Join(root, "tevel-sched-empty")
	mkdir(t, empty)
	full := filepath.Join(root, "tevel-sched-full")
	writeFile(t, filepath.Join(full, "notes.txt"), "x\n")

	// Unrelated sibling dirs (state is one too): never listed.
	writeFile(t, filepath.Join(root, "other-project", "a.txt"), "x\n")
	mkdir(t, filepath.Join(root, "tevel-schedx"))

	// A directory recreated at a registered path.
	gone := filepath.Join(root, "tevel-sched-gone")
	git(t, repo, "worktree", "add", "-q", "-b", "sched/gone", gone, "main")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	writeFile(t, filepath.Join(gone, "recreated.txt"), "x\n")

	// A registered tree an interrupted pass quarantined maps as its base;
	// an unregistered dir of that name is unmapped.
	qBase := filepath.Join(root, "tevel-sched-q")
	quarantined := filepath.Join(root, ".shachar-sweep-tevel-sched-q")
	git(t, repo, "worktree", "add", "-q", "-b", "sched/q", qBase, "main")
	git(t, repo, "worktree", "move", qBase, quarantined)
	f.liveRun(t, "tevel-q", "tevel-q", qBase, "sched/q")
	strayQuarantine := filepath.Join(root, ".shachar-sweep-tevel-sched-z")
	mkdir(t, strayQuarantine)

	// Goal dir: a registered tree, scratch files, an unregistered .git child.
	goal := filepath.Join(wt, "tevel-goal1")
	build := filepath.Join(goal, "build-x")
	git(t, repo, "worktree", "add", "-q", "-b", "goal/build-x", build, "main")
	writeFile(t, filepath.Join(goal, "brief.md"), "x\n")
	writeFile(t, filepath.Join(goal, "plain", "a.txt"), "x\n")
	rogue := filepath.Join(goal, "rogue")
	writeFile(t, filepath.Join(rogue, ".git"), "gitdir: /nowhere\n")
	// A live run that names the goal bead, not a path.
	f.liveRun(t, "tevel-goal1", "tevel-goal1", "", "")

	// The recorded cfem7z.15 shape: a goal dir holding only stale scratch.
	cfem := filepath.Join(wt, "tevel-cfem7z.15")
	stalePersist := filepath.Join(cfem, "stale-native-persistence-ab12")
	writeFile(t, filepath.Join(stalePersist, "data", "db.bin"), "x\n")

	// Shared scratch: one candidate per top-level child.
	briefs := filepath.Join(wt, "_briefs")
	writeFile(t, filepath.Join(briefs, "a.md"), "x\n")
	writeFile(t, filepath.Join(briefs, "b.md"), "x\n")
	writeFile(t, filepath.Join(briefs, "sub", "c.md"), "x\n")

	got := f.run(t)

	for i := 1; i < len(got); i++ {
		if got[i-1].Path >= got[i].Path {
			t.Errorf("not sorted / duplicate at %d: %q then %q", i, got[i-1].Path, got[i].Path)
		}
	}
	for _, c := range got {
		if strings.HasPrefix(c.Path, filepath.Join(root, "other-project")) ||
			strings.HasPrefix(c.Path, filepath.Join(root, "state")) ||
			c.Path == filepath.Join(root, "tevel-schedx") || c.Path == repo {
			t.Errorf("out of scope listed: %+v", c)
		}
	}

	b := f.base
	diffCandidates(t, got, []candidate{
		{Kind: kindSchedulerTree, Path: live, BeadID: "tevel-live", RunID: "tevel-live", LiveRunID: "tevel-live",
			Branch: "sched/live", Head: b, Registered: true},
		{Kind: kindSchedulerTree, Path: arch, BeadID: "tevel-arch", RunID: "tevel-arch",
			Branch: "sched/arch", Head: b, Registered: true},
		{Kind: kindSchedulerTree, Path: stale, BeadID: "tevel-stale", RunID: "tevel-stale", Branch: "sched/stale"},
		{Kind: kindSchedulerTree, Path: det, BeadID: "tevel-det", RunID: "tevel-det", Head: b,
			Registered: true, Detached: true},
		{Kind: kindUnmappedDir, Path: empty, Detail: detailNoRunRecord, Empty: true},
		{Kind: kindUnmappedDir, Path: full, Detail: detailNoRunRecord},
		{Kind: kindUnmappedDir, Path: gone, Detail: detailIdentityMismatch, Branch: "sched/gone", Head: b,
			Registered: true, BlocksGoal: true},
		{Kind: kindSchedulerTree, Path: quarantined, BeadID: "tevel-q", RunID: "tevel-q", LiveRunID: "tevel-q",
			Branch: "sched/q", Head: b, Registered: true},
		{Kind: kindUnmappedDir, Path: strayQuarantine, Detail: detailUnregisteredQuarantine, Empty: true},
		{Kind: kindGoalDir, Path: goal, BeadID: "tevel-goal1", LiveRunID: "tevel-goal1"},
		{Kind: kindWorkflowTree, Path: build, BeadID: "tevel-goal1", LiveRunID: "tevel-goal1",
			Branch: "goal/build-x", Head: b, Registered: true},
		{Kind: kindScratch, Path: filepath.Join(goal, "brief.md"), BeadID: "tevel-goal1", LiveRunID: "tevel-goal1",
			Detail: detailGoalScratch},
		{Kind: kindScratch, Path: filepath.Join(goal, "plain"), BeadID: "tevel-goal1", LiveRunID: "tevel-goal1",
			Detail: detailGoalScratch},
		{Kind: kindUnmappedDir, Path: rogue, BeadID: "tevel-goal1", LiveRunID: "tevel-goal1",
			Detail: detailUnregisteredWorktree, BlocksGoal: true},
		{Kind: kindGoalDir, Path: cfem, BeadID: "tevel-cfem7z.15"},
		{Kind: kindScratch, Path: stalePersist, BeadID: "tevel-cfem7z.15", Detail: detailGoalScratch},
		{Kind: kindScratch, Path: filepath.Join(briefs, "a.md"), Detail: detailSharedScratch},
		{Kind: kindScratch, Path: filepath.Join(briefs, "b.md"), Detail: detailSharedScratch},
		{Kind: kindScratch, Path: filepath.Join(briefs, "sub"), Detail: detailSharedScratch},
	})
}

func TestInventoryUnregisteredQuarantineInsideGoalDirBlocksGoal(t *testing.T) {
	f := newInventoryFixture(t)
	goal := filepath.Join(f.repo, ".worktrees", "tevel-goal2")
	quarantine := filepath.Join(goal, ".shachar-sweep-build-y")
	writeFile(t, filepath.Join(quarantine, "left.txt"), "x\n")

	diffCandidates(t, f.run(t), []candidate{
		{Kind: kindGoalDir, Path: goal, BeadID: "tevel-goal2"},
		{Kind: kindUnmappedDir, Path: quarantine, BeadID: "tevel-goal2",
			Detail: detailUnregisteredQuarantine, BlocksGoal: true},
	})
}

// TestInventoryKeepsListingLegacyNamesUnderANewTemplate pins the Expand
// dual-read: after name_template moves on, sibling trees named by the legacy
// tevel-sched-{slug} template and both quarantine prefixes are still listed.
func TestInventoryKeepsListingLegacyNamesUnderANewTemplate(t *testing.T) {
	f := newInventoryFixture(t)
	f.cfg.Worktree.NameTemplate = "lotan-{slug}"
	current := filepath.Join(f.root, "lotan-new")
	legacy := filepath.Join(f.root, "tevel-sched-old")
	quarantined := filepath.Join(f.root, quarantinePrefix+"lotan-q")
	legacyQuarantined := filepath.Join(f.root, legacyQuarantinePrefix+"tevel-sched-z")
	for _, dir := range []string{current, legacy, quarantined, legacyQuarantined, filepath.Join(f.root, "unrelated")} {
		mkdir(t, dir)
	}

	diffCandidates(t, f.run(t), []candidate{
		{Kind: kindUnmappedDir, Path: current, Detail: detailNoRunRecord, Empty: true},
		{Kind: kindUnmappedDir, Path: legacy, Detail: detailNoRunRecord, Empty: true},
		{Kind: kindUnmappedDir, Path: quarantined, Detail: detailUnregisteredQuarantine, Empty: true},
		{Kind: kindUnmappedDir, Path: legacyQuarantined, Detail: detailUnregisteredQuarantine, Empty: true},
	})
}

func TestInventoryFailsWhenGitCannotListWorktrees(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", cfg.RepoRoot, "worktree", "list"}, "", 128)

	got, err := inventory(&cfg, store.New(cfg, nil), runner)
	if err == nil || !strings.Contains(err.Error(), "list registered worktrees") {
		t.Fatalf("inventory = %+v, %v; want the git-list failure", got, err)
	}
	if got != nil {
		t.Errorf("got candidates %+v alongside the error", got)
	}
}

func TestInventoryFailsWhenTheBoardCannotLoad(t *testing.T) {
	f := newInventoryFixture(t)
	// A discovered run id that is not a safe name makes LoadBoard refuse.
	writeFile(t, filepath.Join(f.cfg.RunsDir(), "bad\x07id", "journal.jsonl"), "")

	got, err := inventory(&f.cfg, f.st, nil)
	if err == nil || !strings.Contains(err.Error(), "load board") {
		t.Fatalf("inventory = %+v, %v; want the board-load failure", got, err)
	}
}

func TestInventoryNameTemplatePattern(t *testing.T) {
	cases := []struct {
		tmpl, name string
		want       bool
	}{
		{"tevel-sched-{slug}", "tevel-sched-abc", true},
		{"tevel-sched-{slug}", "tevel-sched-", false},
		{"tevel-sched-{slug}", "xtevel-sched-abc", false},
		{"tevel-sched-{slug}", "tevel", false},
		{"{bead}.wt", "tevel-1.wt", true},
		{"{bead}.wt", "tevel-1xwt", false},
		{"w{{{slug}}}", "w{a}", true},
		{"tevel-sched-{external_slug}", "tevel-sched-proj-1", true},
		{"{external_ref}.wt", "PROJ-1.wt", true},
		{"tevel-sched-{external_slug}", "tevel-sched-", false},
	}
	for _, tc := range cases {
		re, err := templatePattern(tc.tmpl)
		if err != nil {
			t.Fatalf("templatePattern(%q): %v", tc.tmpl, err)
		}
		if got := re.MatchString(tc.name); got != tc.want {
			t.Errorf("templatePattern(%q) on %q = %v, want %v", tc.tmpl, tc.name, got, tc.want)
		}
	}
	for _, bad := range []string{"x-{beed}", "x-{slug", "x-}"} {
		if _, err := templatePattern(bad); err == nil {
			t.Errorf("templatePattern(%q) accepted", bad)
		}
	}
}
