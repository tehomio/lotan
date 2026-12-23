// Whole-tick suite for the operator pause: a paused fleet admits nothing —
// no claim, no resume-first, no drain pick, no ready read at all — while
// revive, reap and the drains' own ending carry on, and the pause is
// reported on the tick and its --json document.
package scheduler

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// readyCounting wraps the fake beads client and counts Ready calls, so a row
// can prove a paused tick never even asked `bd ready`.
type readyCounting struct {
	beads.Client
	ready int
}

func (r *readyCounting) Ready() ([]beads.Record, error) {
	r.ready++
	return r.Client.Ready()
}

// pauseSet journals a pause on the _scheduler journal; an empty domain is a
// pause on every fleet.
func pauseSet(w *world, domain, note string) {
	data := map[string]any{"set_by": "aaron", "note": note}
	if domain != "" {
		data[events.PauseDomainKey] = domain
	}
	w.record(config.SchedulerRunID, events.PauseSet, data, events.ActorHuman)
}

// pauseCleared journals a clear; an empty domain lifts every pause.
func pauseCleared(w *world, domain string) {
	data := map[string]any{"reason": "resume"}
	if domain != "" {
		data[events.PauseDomainKey] = domain
	}
	w.record(config.SchedulerRunID, events.PauseCleared, data, events.ActorHuman)
}

// assertPausedScope fails unless report carries exactly one pause entry of
// the given scope and the paused workable reason.
func assertPausedScope(t *testing.T, report TickReport, scope string) {
	t.Helper()
	if len(report.Pauses) != 1 || report.Pauses[0]["scope"] != scope {
		t.Errorf("pauses = %v, want one %s entry", report.Pauses, scope)
	}
	if report.WorkableUnevaluated != workablePaused {
		t.Errorf("WorkableUnevaluated = %q, want %q", report.WorkableUnevaluated, workablePaused)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause closes admission for a fleet
func TestTickPausedSpawnsNothing(t *testing.T) {
	w := newWorld(t, worldHeadless(), worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 2 }))
	counting := &readyCounting{Client: w.S.Beads}
	w.S.Beads = counting
	w.Beads.ReadyBeads = []beads.Record{infraBead("tevel-a"), infraBead("tevel-b")}
	pauseSet(w, "", "")

	report := w.tickAs(headlessContext(), nil)

	if countKind(report, SpawnedKind) != 0 {
		t.Errorf("a paused tick spawned: %v", report.Actions)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want none", w.Beads.Claimed)
	}
	assertPausedScope(t, report, "global")
	if len(report.Rejections) != 0 {
		t.Errorf("rejections = %v, want none: selection never ran", report.Rejections)
	}
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0", report.ReadyCandidates)
	}
	if counting.ready != 0 {
		t.Errorf("Ready called %d time(s), want 0", counting.ready)
	}
}

func TestTickNilContextHonoursGlobalPause(t *testing.T) {
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "Work")}...)
	pauseSet(w, "", "")

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want none", w.Beads.Claimed)
	}
	assertPausedScope(t, report, "global")

	// Positive control: the same entry shape spawns once the pause lifts.
	pauseCleared(w, "")
	next := w.tick()
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("after the clear: claimed = %v, want [tevel-a1]", got)
	}
	if len(next.Pauses) != 0 {
		t.Errorf("after the clear: pauses = %v, want none", next.Pauses)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause closes admission for a fleet
func TestTickPausedWithholdsResumeFirst(t *testing.T) {
	w := newWorld(t, worldHeadless())
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	w.Beads.ReadyBeads = []beads.Record{infraBead("tevel-b")}
	pauseSet(w, "", "")

	w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: []string{"tevel-b"}}), nil)

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want the resume-owed bead held back", w.Beads.Claimed)
	}
	if len(led.resumed) != 0 {
		t.Errorf("resumed = %v, want no handoff.resumed", led.resumed)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause closes admission for a fleet
func TestTickPauseClearedResumesSpawningNextTick(t *testing.T) {
	w := newWorld(t, worldHeadless())
	w.ready([]beads.Record{infraBead("tevel-a")}...)
	pauseSet(w, "", "")

	first := w.tickAs(headlessContext(), nil)
	if countKind(first, SpawnedKind) != 0 || len(w.Beads.Claimed) != 0 {
		t.Fatalf("paused tick spawned: actions %v claimed %v", first.Actions, w.Beads.Claimed)
	}

	pauseCleared(w, "")
	second := w.tickAs(headlessContext(), nil)

	if countKind(second, SpawnedKind) != 1 {
		t.Errorf("the tick after the clear spawned %d, want 1: %v", countKind(second, SpawnedKind), second.Actions)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause closes admission for a fleet
func TestTickPausedStillRevivesALostRun(t *testing.T) {
	t.Run("revived while paused", func(t *testing.T) {
		w, _, pane := throttledWorld(t)
		pauseSet(w, "", "")
		w.Zellij.RemovePane(pane) // the agent exited; its run is still live

		report := w.tickAs(throttleCtx(ThrottleOrders{Level: "none"}), nil)

		if countKind(report, "revived") != 1 {
			t.Errorf("revived = %d, want 1: %v", countKind(report, "revived"), report.Actions)
		}
		assertPausedScope(t, report, "global")
	})
	t.Run("usage halt still skips the revive", func(t *testing.T) {
		w, _, pane := throttledWorld(t)
		pauseSet(w, "", "")
		w.Zellij.RemovePane(pane)

		report := w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, Halted: true, GraceSeconds: 30}), nil)

		if countKind(report, "revived") != 0 {
			t.Errorf("revived under a usage halt: %v", report.Actions)
		}
		skipped := false
		for _, a := range report.Actions {
			skipped = skipped || (a.Kind == "revive-skipped" && a.RunID == headlessBead && a.Detail == ReviveHaltedDetail)
		}
		if !skipped {
			t.Errorf("no revive-skipped %q: %v", ReviveHaltedDetail, report.Actions)
		}
	})
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause closes admission for a fleet
func TestTickPausedStillReaps(t *testing.T) {
	w := newHeadlessWorld(t)
	paneID := headlessSpawn(t, w, headlessBead)
	pauseSet(w, "", "")

	w.Beads.WorkerCloses(headlessBead)
	report := w.tickAs(headlessContext(), nil)

	if !hasAction(report, "pane-released") {
		t.Errorf("no pane-released action while paused: %v", report.Actions)
	}
	if _, still := w.Zellij.Pane(paneID); still {
		t.Errorf("pane %s survived the reap", paneID)
	}
	assertPausedScope(t, report, "global")
}

// focusClearedEvents is every focus.cleared on the _scheduler journal.
func focusClearedEvents(w *world) []events.Event {
	var out []events.Event
	for _, event := range w.journal(config.SchedulerRunID) {
		if event.Event == events.FocusCleared {
			out = append(out, event)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause freezes drains without ending them
func TestTickPausedFreezesDrains(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = drainsEpic(w, "tevel-ea", 3)
	drainsSet(w, "tevel-ea", false)
	pauseSet(w, "", "")

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want none", w.Beads.Claimed)
	}
	if len(report.Focuses) != 1 || report.Focuses[0]["epic"] != "tevel-ea" {
		t.Errorf("focuses = %v, want the drain on tevel-ea still reported", report.Focuses)
	}
	if got := focusClearedEvents(w); len(got) != 0 {
		t.Errorf("focus.cleared journaled while paused: %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#A pause freezes drains without ending them
func TestTickPausedStillEndsADrainedDrain(t *testing.T) {
	w := newWorld(t)
	drainsEpic(w, "tevel-ea", 1)
	drainsSet(w, "tevel-ea", false)
	w.Beads.Statuses["tevel-ea"] = beads.StatusClosed
	pauseSet(w, "", "")

	report := w.tick()

	cleared := focusClearedEvents(w)
	if len(cleared) != 1 || cleared[0].Data["epic"] != "tevel-ea" || cleared[0].Data["kind"] != "drained" {
		t.Fatalf("focus.cleared = %v, want one drained clear of tevel-ea", cleared)
	}
	if !hasAction(report, "focus-cleared") {
		t.Errorf("no focus-cleared action: %v", report.Actions)
	}
}

func TestTickReportDocumentPausesList(t *testing.T) {
	if got, ok := decodeDocument(t, TickReport{})["pauses"].([]any); !ok || len(got) != 0 {
		t.Errorf("bare report pauses = %v, want []", got)
	}

	w := newWorld(t)
	pauseSet(w, "", "maintenance")
	report := w.tick()

	raw, err := json.Marshal(report.Document())
	if err != nil {
		t.Fatal(err)
	}
	keys := topLevelKeys(t, raw)
	at := slices.Index(keys, "focuses")
	if at < 0 || at+1 >= len(keys) || keys[at+1] != "pauses" {
		t.Fatalf("document key order = %v, want pauses directly after focuses", keys)
	}
	list, ok := decodeDocument(t, report)["pauses"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("pauses = %v, want one entry", list)
	}
	entry := list[0].(map[string]any)
	want := map[string]any{"scope": "global", "domain": "", "set_by": "aaron", "note": "maintenance"}
	if len(entry) != 5 {
		t.Errorf("entry keys = %v, want five", entry)
	}
	for key, value := range want {
		if entry[key] != value {
			t.Errorf("entry[%q] = %v, want %v", key, entry[key], value)
		}
	}
	if setAt, _ := entry["set_at"].(string); setAt == "" {
		t.Errorf("entry set_at = %v, want the journal stamp", entry["set_at"])
	}
}

// @spec-ref: openspec/specs/lotan/admission/spec.md#Pauses fold from the scheduler journal
func TestPausesFoldFromSchedulerJournal(t *testing.T) {
	w := newWorld(t)
	pauseSet(w, "", "first")
	pauseSet(w, "", "second")
	pauseSet(w, "Infra", "domain-note")

	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	if len(board.Pauses) != 2 {
		t.Fatalf("pauses = %+v, want 2 (global + infra)", board.Pauses)
	}
	if board.Pauses[0].Note != "first" {
		t.Errorf("repeated global pause overwrote first record: %+v", board.Pauses[0])
	}
	if len(board.PausesFor("infra")) != 2 {
		t.Errorf("infra should be paused by global + case-insensitive domain pause: %+v", board.PausesFor("infra"))
	}

	// Named clear drops only infra's pause; global pause still holds infra.
	pauseCleared(w, "infra")
	board, err = w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard after named clear: %v", err)
	}
	if len(board.Pauses) != 1 || len(board.PausesFor("infra")) != 1 {
		t.Fatalf("after named clear: pauses = %+v, want global pause still active", board.Pauses)
	}

	// Bare clear ends every pause.
	pauseCleared(w, "")
	board, err = w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard after bare clear: %v", err)
	}
	if len(board.Pauses) != 0 || len(board.PausesFor("infra")) != 0 {
		t.Fatalf("after bare clear: pauses = %+v, want none", board.Pauses)
	}
}
