// Whole-tick suite for a drain with a priority ceiling (`focus EPIC
// --max-priority N`): which beads a ceiling drain's scope holds, the blockers
// it pulls in from anywhere but another drain, when it retires, and what its
// focuses payload says. The pure plan is pinned in
// internal/selection/focus_ceiling_test.go; this file covers the tick.
package scheduler

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
)

// ceilingEpic registers an open epic record (no children yet).
func ceilingEpic(w *world, epic string) {
	w.Beads.Records[epic] = beads.Bead(epic, "Epic "+epic,
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
}

// ceilingBead is an unlabelled bead at priority p, with optional blockers.
func ceilingBead(id string, p int, blockers ...string) beads.Record {
	return beads.Bead(id, "Bead "+id, beads.WithLabels(nil), beads.WithPriority(p), beads.WithBlockedBy(blockers...))
}

// ceilingSet journals a mode-add drain on epic with ceiling (nil for none).
// Mode add is the only focus.set that carries a ceiling (the legacy replace
// never reads max_priority), so every drain here joins the set.
func ceilingSet(w *world, epic string, ceiling *int) {
	data := map[string]any{"epic": epic, "set_by": "aaron", events.FocusSetModeKey: events.FocusSetModeAdd}
	if ceiling != nil {
		data[events.FocusSetMaxPriorityKey] = *ceiling
	}
	w.record(config.SchedulerRunID, events.FocusSet, data, events.ActorHuman)
}

// rejectionsByBead maps each rejected bead to its reason.
func rejectionsByBead(report TickReport) map[string]string {
	got := map[string]string{}
	for _, r := range report.Rejections {
		got[r["bead"]] = r["reason"]
	}
	return got
}

// onlyFocus returns the report's single focuses entry or fails the test.
func onlyFocus(t *testing.T, report TickReport) map[string]any {
	t.Helper()
	if len(report.Focuses) != 1 {
		t.Fatalf("report.Focuses = %v, want exactly one drain", report.Focuses)
	}
	return report.Focuses[0]
}

// scopesOf resolves the drains on the current board, failing on error.
func scopesOf(t *testing.T, w *world) []selection.FocusScope {
	t.Helper()
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	var report TickReport
	scopes, err := w.S.focusScopes(board, &report)
	if err != nil {
		t.Fatalf("focusScopes: %v", err)
	}
	return scopes
}

// memberIDs is a scope's members, sorted.
func memberIDs(scope selection.FocusScope) []string {
	ids := make([]string, 0, len(scope.Members))
	for id := range scope.Members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// TestFocusCeilingTickSelectsOnlyWithinCeilingAndPulledInBeads pins that a
// ceiling drain's scope holds epic+Within+PulledIn only, and that a P3 sibling
// with no within-ceiling dependent is never selected and is rejected with the
// ceiling wording.
func TestFocusCeilingTickSelectsOnlyWithinCeilingAndPulledInBeads(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		ceilingBead("tevel-e1.1", 2),
		ceilingBead("tevel-e1.2", 3),
	}
	w.Beads.ReadyBeads = []beads.Record{ceilingBead("tevel-e1.1", 2), ceilingBead("tevel-e1.2", 3)}
	ceilingSet(w, "tevel-e1", ptr(2))

	scopes := scopesOf(t, w)
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want one", scopes)
	}
	if got, want := memberIDs(scopes[0]), []string{"tevel-e1", "tevel-e1.1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-e1.1" {
		t.Errorf("claimed = %v, want [tevel-e1.1]", got)
	}
	if got, want := rejectionsByBead(report)["tevel-e1.2"], "above drain tevel-e1's ceiling P2"; got != want {
		t.Errorf("rejection for tevel-e1.2 = %q, want %q", got, want)
	}
}

// TestFocusCeilingTickPullsInOutsideEpicBlockerTransitively pins that a P2
// bead blocked by an in-epic P3 that is itself blocked by an outside-epic P4
// makes both blockers members ranked at 2, and that only the outside one is
// listed in pulled_in.
func TestFocusCeilingTickPullsInOutsideEpicBlockerTransitively(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		ceilingBead("tevel-e1.1", 2, "tevel-e1.2"),
		ceilingBead("tevel-e1.2", 3, "tevel-x.1"),
	}
	w.Beads.ChildrenByParent["tevel-x"] = []beads.Record{ceilingBead("tevel-x.1", 4)}
	w.Beads.ReadyBeads = []beads.Record{ceilingBead("tevel-x.1", 4)}
	ceilingSet(w, "tevel-e1", ptr(2))

	scopes := scopesOf(t, w)
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want one", scopes)
	}
	scope := scopes[0]
	if got, want := memberIDs(scope), []string{"tevel-e1", "tevel-e1.1", "tevel-e1.2", "tevel-x.1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	if want := map[string]int{"tevel-e1.2": 2, "tevel-x.1": 2}; !reflect.DeepEqual(scope.Rank, want) {
		t.Errorf("rank = %v, want %v", scope.Rank, want)
	}

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-x.1" {
		t.Errorf("claimed = %v, want the outside blocker [tevel-x.1]", got)
	}
	pulled, ok := onlyFocus(t, report)["pulled_in"].([]map[string]any)
	if !ok || len(pulled) != 1 || pulled[0]["id"] != "tevel-x.1" {
		t.Errorf("pulled_in = %v, want only tevel-x.1", onlyFocus(t, report)["pulled_in"])
	}
}

// TestFocusCeilingTickLeavesBlockerUnderAnotherDrainToThatDrain pins that a
// blocker inside another active drain's subtree is never this ceiling drain's
// member, whichever drain was set first, and is not in its pulled_in.
func TestFocusCeilingTickLeavesBlockerUnderAnotherDrainToThatDrain(t *testing.T) {
	for _, ceilingFirst := range []bool{true, false} {
		name := "ceiling drain set second"
		if ceilingFirst {
			name = "ceiling drain set first"
		}
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			ceilingEpic(w, "tevel-e1")
			ceilingEpic(w, "tevel-e2")
			w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{ceilingBead("tevel-e1.1", 2, "tevel-e2.1")}
			w.Beads.ChildrenByParent["tevel-e2"] = []beads.Record{ceilingBead("tevel-e2.1", 4)}
			w.Beads.ReadyBeads = []beads.Record{ceilingBead("tevel-e2.1", 4)}
			if ceilingFirst {
				ceilingSet(w, "tevel-e1", ptr(2))
				ceilingSet(w, "tevel-e2", nil)
			} else {
				ceilingSet(w, "tevel-e2", nil)
				ceilingSet(w, "tevel-e1", ptr(2))
			}

			for _, scope := range scopesOf(t, w) {
				_, in := scope.Members["tevel-e2.1"]
				if scope.Epic == "tevel-e1" && in {
					t.Errorf("tevel-e1 members = %v, want tevel-e2.1 left to tevel-e2", memberIDs(scope))
				}
				if scope.Epic == "tevel-e2" && !in {
					t.Errorf("tevel-e2 members = %v, want tevel-e2.1", memberIDs(scope))
				}
			}

			report := w.tick()
			for _, focus := range report.Focuses {
				if focus["epic"] != "tevel-e1" {
					continue
				}
				if pulled, ok := focus["pulled_in"].([]map[string]any); !ok || len(pulled) != 0 {
					t.Errorf("tevel-e1 pulled_in = %v, want []", focus["pulled_in"])
				}
				if got, ok := focus["unfinished"].(int); !ok || got != 1 {
					t.Errorf("tevel-e1 unfinished = %v, want 1", focus["unfinished"])
				}
			}
		})
	}
}

// TestFocusCeilingTickRetiresDrainWhenNoWithinCeilingWorkIsLeft pins that a
// ceiling drain with only above-ceiling beads left is ended, with the
// ceiling wording and count in the focus-cleared action, and the integer
// above_ceiling key in the journaled focus.cleared data.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling drain ends when its within-ceiling work is done
func TestFocusCeilingTickRetiresDrainWhenNoWithinCeilingWorkIsLeft(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		ceilingBead("tevel-e1.1", 3),
		ceilingBead("tevel-e1.2", 4),
		ceilingBead("tevel-e1.3", 1),
	}
	w.Beads.WorkerCloses("tevel-e1.3")
	ceilingSet(w, "tevel-e1", ptr(2))

	report := w.tick()

	if len(report.Focuses) != 0 {
		t.Errorf("report.Focuses = %v, want none", report.Focuses)
	}
	want := "nothing unfinished at or above P2 is left under it; 2 bead(s) above the ceiling left untouched; " +
		"the fleet is back on the ordinary backlog"
	if got := clearedDetails(report)["tevel-e1"]; got != want {
		t.Errorf("focus-cleared detail = %q, want %q", got, want)
	}
	rec := findEvent(w.journal(config.SchedulerRunID), events.FocusCleared)
	if rec == nil {
		t.Fatal("no focus.cleared journaled")
	}
	// The journal decodes numbers as json.Number, so "2" (not "2.0") is the
	// integer the contract names.
	if got, ok := rec.Data[events.FocusClearedAboveCeilingKey].(json.Number); !ok || got.String() != "2" {
		t.Errorf("focus.cleared %s = %v (%T), want integer 2", events.FocusClearedAboveCeilingKey,
			rec.Data[events.FocusClearedAboveCeilingKey], rec.Data[events.FocusClearedAboveCeilingKey])
	}
	board, err := w.Store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	if len(board.Focuses) != 0 {
		t.Errorf("board focuses = %+v, want none", board.Focuses)
	}
}

// TestFocusCeilingTickReportsCeilingKeysInFocusesPayload pins the ceiling
// drain's focuses entry: max_priority, above_ceiling, pulled_in entries and
// unfinished = Within + PulledIn.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#The tick report shows each drain's ceiling
func TestFocusCeilingTickReportsCeilingKeysInFocusesPayload(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		ceilingBead("tevel-e1.1", 1, "tevel-x.1"),
		ceilingBead("tevel-e1.2", 3),
		ceilingBead("tevel-e1.3", 4),
	}
	w.Beads.ChildrenByParent["tevel-x"] = []beads.Record{ceilingBead("tevel-x.1", 3)}
	ceilingSet(w, "tevel-e1", ptr(2))

	focus := onlyFocus(t, w.tick())

	if got, ok := focus["max_priority"].(int); !ok || got != 2 {
		t.Errorf("max_priority = %v (%T), want int 2", focus["max_priority"], focus["max_priority"])
	}
	if got, ok := focus["above_ceiling"].(int); !ok || got != 2 {
		t.Errorf("above_ceiling = %v (%T), want int 2", focus["above_ceiling"], focus["above_ceiling"])
	}
	if got, ok := focus["unfinished"].(int); !ok || got != 2 {
		t.Errorf("unfinished = %v (%T), want int 2 (one within, one pulled in)", focus["unfinished"], focus["unfinished"])
	}
	want := []map[string]any{{"id": "tevel-x.1", "title": "Bead tevel-x.1", "priority": 3, "rank": 1}}
	if got := focus["pulled_in"]; !reflect.DeepEqual(got, want) {
		t.Errorf("pulled_in = %v, want %v", got, want)
	}
}

// TestFocusCeilingTickCeilinglessDrainKeepsTodaysPayloadWithNullKeys pins
// that a drain without a ceiling keeps today's members, unfinished count and
// retirement reason, with the three new keys at null, 0 and [].
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A drain without a ceiling is unchanged
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#The tick report shows each drain's ceiling
func TestFocusCeilingTickCeilinglessDrainKeepsTodaysPayloadWithNullKeys(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{
		ceilingBead("tevel-e1.1", 2, "tevel-x.1"),
		ceilingBead("tevel-e1.2", 4),
	}
	w.Beads.ChildrenByParent["tevel-x"] = []beads.Record{ceilingBead("tevel-x.1", 3)}
	ceilingSet(w, "tevel-e1", nil)

	scopes := scopesOf(t, w)
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want one", scopes)
	}
	if got, want := memberIDs(scopes[0]), []string{"tevel-e1", "tevel-e1.1", "tevel-e1.2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	if scopes[0].Ceiling != nil || scopes[0].Rank != nil || scopes[0].Above != nil {
		t.Errorf("ceiling fields = %v/%v/%v, want all nil", scopes[0].Ceiling, scopes[0].Rank, scopes[0].Above)
	}

	focus := onlyFocus(t, w.tick())
	if got, ok := focus["unfinished"].(int); !ok || got != 2 {
		t.Errorf("unfinished = %v, want 2", focus["unfinished"])
	}
	if v, present := focus["max_priority"]; !present || v != nil {
		t.Errorf("max_priority = %v (present %v), want nil", v, present)
	}
	if got, ok := focus["above_ceiling"].(int); !ok || got != 0 {
		t.Errorf("above_ceiling = %v, want 0", focus["above_ceiling"])
	}
	if got, ok := focus["pulled_in"].([]map[string]any); !ok || got == nil || len(got) != 0 {
		t.Errorf("pulled_in = %#v, want an empty non-nil slice", focus["pulled_in"])
	}

	w.Beads.WorkerCloses("tevel-e1.1")
	w.Beads.WorkerCloses("tevel-e1.2")
	report := w.tick()
	if got, want := clearedDetails(report)["tevel-e1"],
		"nothing unfinished is left under it; the fleet is back on the ordinary backlog"; got != want {
		t.Errorf("focus-cleared detail = %q, want %q", got, want)
	}
	rec := findEvent(w.journal(config.SchedulerRunID), events.FocusCleared)
	if rec == nil {
		t.Fatal("no focus.cleared journaled")
	}
	if _, present := rec.Data[events.FocusClearedAboveCeilingKey]; present {
		t.Errorf("focus.cleared data = %v, want no %s key", rec.Data, events.FocusClearedAboveCeilingKey)
	}
}

// TestFocusCeilingTickNoAutoPulledInBlockerStillNeedsConsent pins that a
// no-auto blocker the ceiling pulls in is reported awaiting consent rather
// than started, and is started once allowed on the drain.
func TestFocusCeilingTickNoAutoPulledInBlockerStillNeedsConsent(t *testing.T) {
	w := newWorld(t)
	ceilingEpic(w, "tevel-e1")
	risky := beads.Bead("tevel-x.1", "Risky", beads.WithLabels([]any{"no-auto"}), beads.WithPriority(3))
	w.Beads.ChildrenByParent["tevel-e1"] = []beads.Record{ceilingBead("tevel-e1.1", 1, "tevel-x.1")}
	w.Beads.ChildrenByParent["tevel-x"] = []beads.Record{risky}
	w.Beads.ReadyBeads = []beads.Record{risky}
	ceilingSet(w, "tevel-e1", ptr(2))

	report := w.tick()
	if len(w.Beads.Claimed) != 0 {
		t.Fatalf("claimed = %v, want none before consent", w.Beads.Claimed)
	}
	awaiting, ok := onlyFocus(t, report)["awaiting_consent"].([]map[string]string)
	if !ok || len(awaiting) != 1 || awaiting[0]["bead"] != "tevel-x.1" {
		t.Fatalf("awaiting_consent = %v, want tevel-x.1", onlyFocus(t, report)["awaiting_consent"])
	}

	w.record(config.SchedulerRunID, events.FocusBeadAllowed,
		map[string]any{"bead": "tevel-x.1", "set_by": "aaron"}, events.ActorHuman)
	w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-x.1" {
		t.Errorf("claimed = %v, want [tevel-x.1]", got)
	}
}
