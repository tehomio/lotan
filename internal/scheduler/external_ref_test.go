package scheduler

import (
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/worker"
)

// A bead's external_ref is journalled on its claim, names its worktree through
// {external_slug} and {external_ref}, reaches the wrapper as --external-ref
// (and a worker template as {external_ref}), and survives a revive.
func TestExternalRefReachesTheClaimWorktreeAndWorkerArgv(t *testing.T) {
	w := newWorld(t)
	w.S.Config.Worktree.BranchTemplate = "feat/{external_ref}"
	w.S.Config.Worker.Command = []string{"pi", "{bead}", "{external_ref}"}
	w.Beads.Records["tevel-b1"] = beads.Bead("tevel-b1", "Fix login", beads.WithLabels(nil), beads.WithField("external_ref", "PROJ-123"))
	w.ready(w.Beads.Records["tevel-b1"])

	report := w.tick()
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	claimed := findEvent(w.journal("tevel-b1"), events.RunClaimed)
	if claimed == nil || claimed.Data[events.RunClaimedExternalRefKey] != "PROJ-123" {
		t.Fatalf("run.claimed = %v, want external_ref PROJ-123", claimed)
	}
	if got := w.run("tevel-b1").ExternalRef; got != "PROJ-123" {
		t.Errorf("RunState.ExternalRef = %q, want PROJ-123", got)
	}
	add := w.Runner.CallsMatching("git", "-C", w.S.Config.RepoRoot, "worktree", "add")
	if len(add) != 1 || !slices.Contains(add[0], "feat/PROJ-123") {
		t.Errorf("worktree add = %q, want branch feat/PROJ-123", add)
	}
	argv := paneArgv(t, w, paneOrEmpty(w.run("tevel-b1").PaneID))
	if got := flagValue(argv, worker.FlagExternalRef); got != "PROJ-123" {
		t.Errorf("spawn --%s = %q, want PROJ-123 (argv %q)", worker.FlagExternalRef, got, argv)
	}
	if i := slices.Index(argv, "--"); i < 0 || argv[len(argv)-1] != "PROJ-123" {
		t.Errorf("agent argv %q does not end with the expanded {external_ref}", argv)
	}

	w.Beads.ReadyBeads = nil
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-b1").PaneID))
	if report = w.tick(); !hasAction(report, "revived") {
		t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := flagValue(paneArgv(t, w, paneOrEmpty(w.run("tevel-b1").PaneID)), worker.FlagExternalRef); got != "PROJ-123" {
		t.Errorf("revive --%s = %q, want PROJ-123", worker.FlagExternalRef, got)
	}
}

func TestExternalRefIsOmittedForABeadWithoutOne(t *testing.T) {
	w := newWorld(t)
	w.Beads.Records["tevel-b1"] = beads.Bead("tevel-b1", "No ticket", beads.WithLabels(nil))
	w.ready(w.Beads.Records["tevel-b1"])

	if report := w.tick(); !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if claimed := findEvent(w.journal("tevel-b1"), events.RunClaimed); claimed == nil || claimed.Data[events.RunClaimedExternalRefKey] != nil {
		t.Errorf("run.claimed = %v, want no external_ref key", claimed)
	}
	if argv := paneArgv(t, w, paneOrEmpty(w.run("tevel-b1").PaneID)); slices.Contains(argv, "--"+worker.FlagExternalRef) {
		t.Errorf("argv %q carries --%s, want none", argv, worker.FlagExternalRef)
	}
}
