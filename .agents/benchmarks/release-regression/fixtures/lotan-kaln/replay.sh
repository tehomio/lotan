#!/usr/bin/env bash
# Tier A replay of lotan-kaln (escaped in v0.14.7): run.revived did not record drain_epic, so a
# revived worker launched without lotan.drain.epic although the observability spec derives it from
# the run's latest opening record.
#
# Writes a throwaway in-package probe into the checkout (the way the golden repo-01 grader does),
# runs it, and removes it again. It opens a run with a run.claimed carrying drain_epic, revives the
# lost run and requires the run.revived record to carry the same drain_epic.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"

probe=internal/scheduler/zz_replay_lotan_kaln_test.go
trap 'rm -f "$probe"' EXIT
cat > "$probe" <<'GO'
package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/telemetry"
)

func TestReplayLotanKalnReviveCarriesTheDrainEpic(t *testing.T) {
	s := mintScheduler(t)
	mintTree(t, s)
	mintStartBeadIn(t, s, "tevel-task", "tevel-cap")
	// The opening record of the session the revive replaces: a hub-dispatched claim names its drain epic.
	opening := map[string]any{
		"trace_id": telemetry.NewTraceID().String(), "epic": "tevel-cap", "epic_root": "tevel-root", "drain_epic": "tevel-cap",
	}
	if _, err := s.Store.Record("tevel-task", events.RunClaimed, opening, events.ActorScheduler); err != nil {
		t.Fatalf("record opening run.claimed: %v", err)
	}
	board := model.Board{Runs: map[string]model.RunState{"tevel-task": {
		RunID: "tevel-task", BeadID: "tevel-task", Title: "x",
		Lifecycle: model.LifecycleRunning, Lost: true, Worktree: "/existing/wt",
	}}}
	report := &TickReport{}
	if err := s.revive(board, singleTabPlacer(s, multiplexer.TabID("2")), report); err != nil {
		t.Fatalf("revive: %v", err)
	}
	revived := findEvent(readJournal(t, s, "tevel-task"), events.RunRevived)
	if revived == nil {
		t.Fatalf("no run.revived; report = %+v", report)
	}
	if got := revived.Data["drain_epic"]; got != "tevel-cap" {
		t.Fatalf("run.revived drain_epic = %v, want tevel-cap: a revived worker would launch without lotan.drain.epic", got)
	}
}
GO

log=$(mktemp "${TMPDIR:-/tmp}/lotan-kaln-replay-XXXXXX")
trap 'rm -f "$probe" "$log"' EXIT
name=TestReplayLotanKalnReviveCarriesTheDrainEpic
if ! go test -count=1 -v -run "^$name\$" ./internal/scheduler >"$log" 2>&1; then
  tail -n 40 "$log" >&2
  echo "replay FAILED: lotan-kaln escape is back (or the probe no longer compiles)" >&2
  exit 1
fi
grep -q -- "--- PASS: $name " "$log" || { echo "replay FAILED: lotan-kaln probe did not run and pass" >&2; exit 1; }
echo "replay ok: lotan-kaln"
