#!/usr/bin/env bash
# Tier A replay of lotan-kaln (escaped in v0.14.7): run.revived did not record drain_epic, so a
# revived worker launched without lotan.drain.epic although the observability spec derives it from
# the run's latest opening record.
#
# Drives the exported scheduler contract only: an external-package probe builds a scheduler with
# scheduler.New over the zellij/beads/github fakes and a real journal store, ticks it so a drained bead
# is claimed (run.claimed carries drain_epic), removes the worker's pane so the run is lost, ticks again
# so it is revived, and requires the run.revived record to carry the same drain_epic. The probe is
# injected with `go test -overlay` from a private $TMPDIR directory, so the checkout is never written to
# (a SIGKILL on timeout bypasses EXIT traps, and must not leave a stray test file in the tree).
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"

tmp=$(mktemp -d "${TMPDIR:-/tmp}/lotan-kaln-replay-XXXXXX")
trap 'rm -rf "$tmp"' EXIT
probe=$tmp/zz_replay_lotan_kaln_test.go
cat > "$probe" <<'GO'
package scheduler_test

import (
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

func TestReplayLotanKalnReviveCarriesTheDrainEpic(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	cfg := config.DefaultConfig(repo)
	cfg.Zellij.MaxPanes = 2
	cfg.Selection.Mode = config.SelectionModeDrains
	cfg.Selection.Domain, cfg.Selection.RequireDomain, cfg.Selection.IncludeLabels = "", false, nil
	cfg.Worker.Command = []string{"pi", "/build {bead}"}
	cfg.Worktree.Enabled = false
	cfg.Guardrails.RequireWorktree = false
	cfg.Guardrails.MaxSpawnsPerTick = 10
	cfg.Tracker.CommitIntervalSeconds = 0

	st := store.New(cfg, nil)
	zf := zellij.NewFake()
	bf := beads.NewFake()
	bf.Records = map[string]beads.Record{
		"tevel-root": {ID: "tevel-root", Title: "root", IssueType: "epic"},
		"tevel-cap":  {ID: "tevel-cap", Title: "cap", IssueType: "epic", Parent: "tevel-root"},
		"tevel-task": {ID: "tevel-task", Title: "task", IssueType: "task", Parent: "tevel-cap"},
	}
	bf.ChildrenByParent = map[string][]beads.Record{"tevel-cap": {bf.Records["tevel-task"]}}
	bf.ReadyBeads = []beads.Record{bf.Records["tevel-task"]}
	s := scheduler.New(scheduler.Options{
		Config: cfg, Mux: zellij.Adapt(zf), Beads: bf, Github: github.NewFake(), Store: st,
		Runner: &process.RecordingRunner{}, Sleep: func(float64) {}, MuxEndpoint: "session:replay",
	})
	// The operator drains the epic; the hub-dispatched claim of its child names it.
	if _, err := st.Record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-cap", "set_by": "aaron", events.FocusSetModeKey: events.FocusSetModeAdd}, events.ActorHuman); err != nil {
		t.Fatalf("record focus.set: %v", err)
	}

	first, err := s.Tick(nil, nil)
	if err != nil {
		t.Fatalf("first tick: %v", err)
	}
	read := func() []events.Event {
		recs, err := journal.Read(st.JournalPath("tevel-task"))
		if err != nil {
			t.Fatalf("read journal: %v", err)
		}
		return recs
	}
	find := func(kind string) *events.Event {
		for _, r := range read() {
			if r.Event == kind {
				return &r
			}
		}
		return nil
	}
	claimed := find(events.RunClaimed)
	if claimed == nil || claimed.Data["drain_epic"] != "tevel-cap" {
		t.Fatalf("run.claimed = %+v, want one carrying drain_epic tevel-cap (the probe's own precondition); actions=%v errors=%v", claimed, first.Actions, first.Errors)
	}
	run, err := st.LoadRun("tevel-task")
	if err != nil || run.PaneID == nil {
		t.Fatalf("run after the first tick = %+v, %v; want a spawned pane", run, err)
	}
	bf.ReadyBeads = nil
	zf.RemovePane(*run.PaneID)

	report, err := s.Tick(nil, nil)
	if err != nil {
		t.Fatalf("second tick: %v", err)
	}
	revived := find(events.RunRevived)
	if revived == nil {
		t.Fatalf("no run.revived after the pane was lost; actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got := revived.Data["drain_epic"]; got != "tevel-cap" {
		t.Fatalf("run.revived drain_epic = %v, want tevel-cap: a revived worker would launch without lotan.drain.epic", got)
	}
}
GO
gofmt -l "$probe" || true
overlay=$tmp/overlay.json
printf '{"Replace":{"%s":"%s"}}\n' "$repo/internal/scheduler/zz_replay_lotan_kaln_test.go" "$probe" > "$overlay"

log=$tmp/test.log
name=TestReplayLotanKalnReviveCarriesTheDrainEpic
if ! go test -count=1 -v -overlay "$overlay" -run "^$name\$" ./internal/scheduler >"$log" 2>&1; then
  tail -n 40 "$log" >&2
  echo "replay FAILED: lotan-kaln escape is back (or the probe no longer compiles)" >&2
  exit 1
fi
grep -q -- "--- PASS: $name " "$log" || { echo "replay FAILED: lotan-kaln probe did not run and pass" >&2; exit 1; }
echo "replay ok: lotan-kaln"
