// Epic integration branches: a child an epic drain admits branches from and
// targets epic/<id> (across revives too), a single-bead drain keeps
// [worktree] base_ref, and a finished drain epic whose epic/<id> has not
// landed is held open behind one integration pull request until it merges.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/worker"
)

// paneArgv is the argv the zellij fake spawned pane paneID with.
func paneArgv(t *testing.T, w *world, paneID string) []string {
	t.Helper()
	for _, spawn := range w.Zellij.Spawns {
		if spawn.PaneID == paneID {
			return spawn.Argv
		}
	}
	t.Fatalf("no pane %q", paneID)
	return nil
}

// flagValue is the value after --name in argv, or "" when absent.
func flagValue(argv []string, name string) string {
	if i := slices.Index(argv, "--"+name); i >= 0 && i+1 < len(argv) {
		return argv[i+1]
	}
	return ""
}

func TestEpicDrainChildBranchesFromAndTargetsTheEpicBranchAcrossARevive(t *testing.T) {
	w := focusTickFocused(t)

	report := w.tick()
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	// EnsureEpicBranch asked the remote for epic/<id>, and the worktree was
	// cut from its tracking ref.
	if calls := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "ls-remote"); len(calls) == 0 {
		t.Error("no ls-remote for the epic branch")
	}
	add := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "worktree", "add")
	if len(add) != 1 || add[0][len(add[0])-1] != "origin/epic/tevel-e1" {
		t.Errorf("worktree add = %q, want one off origin/epic/tevel-e1", add)
	}
	ready := findEvent(w.journal("tevel-e1.1"), events.RunWorktreeReady)
	if ready == nil || ready.Data[events.RunWorktreeReadyBaseRefKey] != "origin/epic/tevel-e1" ||
		ready.Data[events.RunWorktreeReadyTargetBranchKey] != "epic/tevel-e1" {
		t.Fatalf("run.worktree_ready = %v, want base_ref/target_branch for epic/tevel-e1", ready)
	}
	run := w.run("tevel-e1.1")
	if got := flagValue(paneArgv(t, w, paneOrEmpty(run.PaneID)), worker.FlagTargetBranch); got != "epic/tevel-e1" {
		t.Errorf("spawn --%s = %q, want epic/tevel-e1", worker.FlagTargetBranch, got)
	}

	w.Beads.ReadyBeads = nil
	w.Zellij.RemovePane(paneOrEmpty(run.PaneID))
	report = w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
	}
	revived := w.run("tevel-e1.1")
	if got := flagValue(paneArgv(t, w, paneOrEmpty(revived.PaneID)), worker.FlagTargetBranch); got != "epic/tevel-e1" {
		t.Errorf("revive --%s = %q, want epic/tevel-e1", worker.FlagTargetBranch, got)
	}
}

func TestSingleBeadDrainTargetsTheBaseRef(t *testing.T) {
	w := newWorld(t)
	w.Beads.Records["tevel-b1"] = beads.Bead("tevel-b1", "One bead", beads.WithLabels(nil))
	w.ready(beads.Bead("tevel-b1", "One bead", beads.WithLabels(nil)))

	report := w.tick()
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if calls := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "ls-remote"); len(calls) != 0 {
		t.Errorf("ls-remote calls = %q, want none for a single-bead drain", calls)
	}
	add := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "worktree", "add")
	if len(add) != 1 || add[0][len(add[0])-1] != w.S.Config.Worktree.BaseRef {
		t.Errorf("worktree add = %q, want one off %s", add, w.S.Config.Worktree.BaseRef)
	}
	argv := paneArgv(t, w, paneOrEmpty(w.run("tevel-b1").PaneID))
	if slices.Contains(argv, "--"+worker.FlagTargetBranch) {
		t.Errorf("argv %q carries --%s, want none", argv, worker.FlagTargetBranch)
	}
}

// integrationWorld is a drain on the childless epic tevel-e whose remote
// epic/tevel-e answers lsRemote (stdout, exit) and is ahead commits ahead of
// base_ref.
func integrationWorld(t *testing.T, lsStdout string, lsExit int, ahead string) *world {
	t.Helper()
	w := newWorld(t)
	ecTree(w, []beads.Record{ecEpic("tevel-e")}, nil)
	repo := w.S.Config.RepoRoot
	w.Runner.Register([]string{"git", "-C", repo, "ls-remote"}, lsStdout, lsExit)
	w.Runner.Register([]string{"git", "-C", repo, "rev-list", "--count"}, ahead, 0)
	return w
}

func TestFinishedDrainEpicIsHeldBehindOneIntegrationPRUntilItMerges(t *testing.T) {
	w := integrationWorld(t, "abc123\trefs/heads/epic/tevel-e\n", 0, "2\n")
	board := ecDrains("tevel-e")

	for pass := 1; pass <= 2; pass++ {
		out, report := ecDrainPass(t, w, board)
		if len(w.Beads.Closed) != 0 {
			t.Fatalf("pass %d: Closed = %v, want the epic held open", pass, w.Beads.Closed)
		}
		if _, deferred := out.deferred["tevel-e"]; !deferred {
			t.Fatalf("pass %d: deferred = %v, want tevel-e", pass, out.deferred)
		}
		if !hasAction(*report, EpicIntegrationKind) {
			t.Errorf("pass %d: actions = %v, want an %s action", pass, report.Actions, EpicIntegrationKind)
		}
		// The held drain stays live rather than ending over an open epic.
		scopes, err := w.S.resolveDrains(board, beads.NewListing(w.Beads), out, report)
		if err != nil || len(scopes) != 1 {
			t.Fatalf("pass %d: resolveDrains = %v, %v; want the drain kept", pass, scopes, err)
		}
	}
	if len(w.Github.Created) != 1 {
		t.Fatalf("Created = %+v, want exactly one integration PR", w.Github.Created)
	}
	created := w.Github.Created[0]
	if created.Head != "epic/tevel-e" || created.Base != "main" || created.Title != "feat(e): Epic tevel-e" {
		t.Errorf("created = %+v, want epic/tevel-e -> main titled feat(e): Epic tevel-e", created)
	}

	pr := w.Github.ByBranch["epic/tevel-e"]
	pr.State = model.PrMerged
	w.Github.ByBranch["epic/tevel-e"] = pr
	ecDrainPass(t, w, board)
	if !slices.Equal(w.Beads.Closed, []string{"tevel-e"}) {
		t.Errorf("Closed = %v, want tevel-e once its integration PR merged", w.Beads.Closed)
	}
}

func TestFinishedDrainEpicClosesOnlyWithNothingLeftToIntegrate(t *testing.T) {
	for name, w := range map[string]*world{
		"no epic branch": integrationWorld(t, "", 2, "2\n"),
		"nothing ahead":  integrationWorld(t, "abc123\trefs/heads/epic/tevel-e\n", 0, "0\n"),
	} {
		t.Run(name, func(t *testing.T) {
			ecDrainPass(t, w, ecDrains("tevel-e"))
			if !slices.Equal(w.Beads.Closed, []string{"tevel-e"}) || len(w.Github.Created) != 0 {
				t.Errorf("Closed = %v, Created = %+v; want tevel-e closed and no PR", w.Beads.Closed, w.Github.Created)
			}
		})
	}

	t.Run("an unanswerable remote holds the epic", func(t *testing.T) {
		w := integrationWorld(t, "", 128, "2\n")
		_, report := ecDrainPass(t, w, ecDrains("tevel-e"))
		if len(w.Beads.Closed) != 0 || !strings.Contains(strings.Join(report.Errors, "\n"), "held open") {
			t.Errorf("Closed = %v, errors = %v; want held open with an error", w.Beads.Closed, report.Errors)
		}
	})
}

// postMergeTickWorld is focusTickFocused with its ready child tevel-e1.1
// labelled post-merge (tevel-e1.2 stays pre-merge and open) and, when
// integrated, the drain epic's closeout already in model.CloseoutPostMerge.
func postMergeTickWorld(t *testing.T, integrated bool) *world {
	t.Helper()
	w := focusTickFocused(t)
	child := beads.Bead("tevel-e1.1", "First", beads.WithLabels([]string{"phase:post-merge"}))
	w.Beads.ChildrenByParent["tevel-e1"][0] = child
	w.Beads.ReadyBeads = []beads.Record{child}
	if integrated {
		w.record(config.SchedulerRunID, events.EpicCloseoutUpdated, map[string]any{
			"epic": "tevel-e1", "stage": string(model.CloseoutPostMerge), "pr_number": 7, "merge_sha": "m1",
		}, events.ActorScheduler)
	}
	return w
}

func TestPostMergeChildWaitsForIntegrationThenBranchesFromTheBaseRef(t *testing.T) {
	t.Run("withheld before integration", func(t *testing.T) {
		w := postMergeTickWorld(t, false)
		report := w.tick()
		if hasAction(report, SpawnedKind) || len(w.Beads.Claimed) != 0 {
			t.Fatalf("claimed = %v, actions = %v; want the post-merge child withheld", w.Beads.Claimed, report.Actions)
		}
	})

	t.Run("integrated drain targets the base ref", func(t *testing.T) {
		w := postMergeTickWorld(t, true)
		report := w.tick()
		if !hasAction(report, SpawnedKind) {
			t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
		}
		if calls := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "ls-remote"); len(calls) != 0 {
			t.Errorf("ls-remote calls = %q, want none: epic/tevel-e1 is never ensured after integration", calls)
		}
		add := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "worktree", "add")
		if len(add) != 1 || add[0][len(add[0])-1] != w.S.Config.Worktree.BaseRef {
			t.Errorf("worktree add = %q, want one off %s", add, w.S.Config.Worktree.BaseRef)
		}
		argv := paneArgv(t, w, paneOrEmpty(w.run("tevel-e1.1").PaneID))
		if slices.Contains(argv, "--"+worker.FlagTargetBranch) {
			t.Errorf("argv %q carries --%s, want none", argv, worker.FlagTargetBranch)
		}
	})
}
