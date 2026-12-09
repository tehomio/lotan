// A bead beneath two drains (an overlap that slipped past the CLI) belongs to
// the earliest-set one; fair share only orders the interleave.
package scheduler

import (
	"maps"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
)

// overlapWorld builds drain tevel-ea (holding two active runs) whose subtree
// contains the sub-epic tevel-eb and its no-auto bead tevel-eb.1, then journals
// tevel-eb as a second drain, allows the bead under allowEpic and ticks. The
// later-journaled drain has fewer runs, so fair share sorts it FIRST.
func overlapWorld(t *testing.T, allowEpic string) (*world, map[string]any) {
	t.Helper()
	w := newWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4; c.Guardrails.MaxSpawnsPerTick = 4 }))
	a := drainsEpic(w, "tevel-ea", 2)
	sub := beads.Bead("tevel-eb", "Epic tevel-eb",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	w.Beads.Records["tevel-eb"] = sub
	w.Beads.ChildrenByParent["tevel-ea"] = append(w.Beads.ChildrenByParent["tevel-ea"], sub)
	x := beads.Bead("tevel-eb.1", "Shared", beads.WithLabels([]any{"no-auto"}))
	w.Beads.ChildrenByParent["tevel-eb"] = []beads.Record{x}

	drainsSet(w, "tevel-ea", false)
	w.Beads.ReadyBeads = a
	w.tick()
	if len(w.Beads.Claimed) != 2 {
		t.Fatalf("fixture: claimed = %v, want A's two beads", w.Beads.Claimed)
	}

	drainsSet(w, "tevel-eb", true)
	w.Beads.ReadyBeads = []beads.Record{x}
	w.record(config.SchedulerRunID, events.FocusBeadAllowed,
		map[string]any{"bead": "tevel-eb.1", events.FocusAllowedEpicKey: allowEpic}, events.ActorHuman)
	for _, epic := range []string{"tevel-ea", "tevel-eb"} {
		sub, err := w.Beads.Subtree(epic)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, r := range sub {
			found = found || r.ID == "tevel-eb.1"
		}
		if !found {
			t.Fatalf("fixture: %s subtree lacks tevel-eb.1", epic)
		}
	}
	report := w.tick()
	doc := decodeDocument(t, report)
	list, _ := doc["focuses"].([]any)
	if len(list) != 2 {
		t.Fatalf("focuses = %v, want two", doc["focuses"])
	}
	first, second := list[0].(map[string]any), list[1].(map[string]any)
	if first["epic"] != "tevel-ea" || first["active"] != float64(2) ||
		second["epic"] != "tevel-eb" || second["active"] != float64(0) {
		t.Fatalf("fixture: focuses = %v, want ea(2 active) then eb(0): fair share must disagree with journal order", list)
	}
	return w, doc
}

func consentOf(t *testing.T, doc map[string]any, i int) []any {
	t.Helper()
	e := doc["focuses"].([]any)[i].(map[string]any)
	got, ok := e["awaiting_consent"].([]any)
	if !ok {
		t.Fatalf("focus %d awaiting_consent = %v, want a list", i, e["awaiting_consent"])
	}
	return got
}

func TestOverlapAllowanceFollowsTheEarliestSetDrain(t *testing.T) {
	t.Run("allowance under the earlier drain applies", func(t *testing.T) {
		w, doc := overlapWorld(t, "tevel-ea")
		if len(w.Beads.Claimed) != 3 || w.Beads.Claimed[2] != "tevel-eb.1" {
			t.Errorf("claimed = %v, want the shared bead as the third", w.Beads.Claimed)
		}
		if got := consentOf(t, doc, 0); len(got) != 0 {
			t.Errorf("ea awaiting_consent = %v, want empty", got)
		}
	})
	t.Run("allowance under the later drain does not apply", func(t *testing.T) {
		w, doc := overlapWorld(t, "tevel-eb")
		if len(w.Beads.Claimed) != 2 {
			t.Errorf("claimed = %v, want the shared bead withheld", w.Beads.Claimed)
		}
		got := consentOf(t, doc, 0)
		if len(got) != 1 {
			t.Fatalf("ea awaiting_consent = %v, want exactly the shared bead", got)
		}
		if b, _ := got[0].(map[string]any); b["bead"] != "tevel-eb.1" {
			t.Errorf("ea awaiting_consent[0] = %v, want bead tevel-eb.1", got[0])
		}
		if got := consentOf(t, doc, 1); len(got) != 0 {
			t.Errorf("eb awaiting_consent = %v, want empty", got)
		}
	})
}

func set(ids ...string) map[string]struct{} {
	s := map[string]struct{}{}
	for _, id := range ids {
		s[id] = struct{}{}
	}
	return s
}

func TestClaimMembers(t *testing.T) {
	claimed := map[string]struct{}{}
	steps := []struct{ in, want map[string]struct{} }{
		{set("a", "b"), set("a", "b")},
		{set("c"), set("c")},
		{set("b", "d"), set("d")},
		{set("a", "c", "d"), set()},
	}
	for i, st := range steps {
		got := claimMembers(st.in, claimed)
		if !maps.Equal(got, st.want) {
			t.Errorf("step %d: got %v, want %v", i, got, st.want)
		}
	}
	if !maps.Equal(claimed, set("a", "b", "c", "d")) {
		t.Errorf("claimed = %v, want a-d", claimed)
	}
}
