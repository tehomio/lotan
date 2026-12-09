package scheduler

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

func proseTickWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-a1", "dependent",
		beads.WithField("description", "## Depends on\n- tevel-b1\n"))}
	w.ready(w.Beads.ReadyBeads...)
	w.Beads.ChildrenByParent = map[string][]beads.Record{
		"tevel-p0": {agenticBead("tevel-b1", "prereq", beads.WithStatus("in_progress"))},
	}
	return w
}

// S4: through Tick, a dependent whose prose prerequisite is in_progress (never
// in bd ready) is refused with selection's reason.
func TestTickProseBlockerRefusesDependentOfInProgressBead(t *testing.T) {
	w := proseTickWorld(t)
	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	want := map[string]string{"bead": "tevel-a1", "reason": `names unfinished prerequisite(s) ["tevel-b1"] in its description with no blocking dependency on them — add each with bd dep add`}
	found := false
	for _, r := range report.Rejections {
		if reflect.DeepEqual(r, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("Rejections = %v, want to contain %v", report.Rejections, want)
	}
}

// S4 twin: with the prerequisite closed the same bead is claimed.
func TestTickProseBlockerClaimsOncePrerequisiteClosed(t *testing.T) {
	w := proseTickWorld(t)
	if w.Beads.Statuses == nil {
		w.Beads.Statuses = map[string]string{}
	}
	w.Beads.Statuses["tevel-b1"] = "closed"
	w.tick()

	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-a1"}) {
		t.Errorf("Claimed = %v, want [tevel-a1]", w.Beads.Claimed)
	}
}

// S6: an epic the tick's own epic-close pass closes is still in the tick's
// cached unfinished listing; a ready dependent that is not its child and names
// it in prose must be claimed, because spawn drops the epics closed this tick
// from the listing before resolving prose blockers.
func TestTickProseBlockerIgnoresEpicClosedThisTick(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-a1", "dependent",
		beads.WithField("description", "## Depends on\n- tevel-e1\n"))}
	w.ready(w.Beads.ReadyBeads...)
	ecTree(w, []beads.Record{backlogEpic("tevel-e1")}, map[string][]beads.Record{
		"tevel-e1": {ecTask("tevel-e1.1")},
	})
	w.Beads.WorkerCloses("tevel-e1.1")
	w.Beads.Closed = nil

	report := w.tick()

	if !slices.Contains(w.Beads.Closed, "tevel-e1") {
		t.Fatalf("fixture: Closed = %v, want tevel-e1 closed this tick", w.Beads.Closed)
	}
	found := false
	for _, a := range report.Actions {
		if a.Kind == EpicClosedKind {
			found = true
		}
	}
	if !found {
		t.Errorf("fixture: actions = %v, want an epic-closed action", report.Actions)
	}
	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-a1"}) {
		t.Errorf("Claimed = %v, want [tevel-a1]", w.Beads.Claimed)
	}
}

const (
	unifiL61Desc = "## Depends on\n\n- #357 (dedicated read-only local account)\n"
	unifiGuwDesc = "## Depends on\n\n- #357, #358\n"
	unifiVggDesc = "## Dependencies\nBlocked by #367. The deletion is cutover-gated by #369.\n"
)

func unifiL61() beads.Record {
	return agenticBead("tevel-l61", "l61", beads.WithField("external_ref", "gh-358"),
		beads.WithField("description", unifiL61Desc))
}

// unifiGuw is not in bd ready while tevel-l61 is open (its blocks edge).
func unifiGuw() beads.Record {
	return agenticBead("tevel-guw", "guw", beads.WithField("external_ref", "gh-359"),
		beads.WithField("description", unifiGuwDesc), beads.WithBlockedBy("tevel-l61"))
}

func unifiVgg() beads.Record {
	return agenticBead("tevel-vgg.5", "vgg5", beads.WithField("external_ref", "gh-368"),
		beads.WithField("description", unifiVggDesc))
}

func proseRejectionsOf(report TickReport) []map[string]string {
	var out []map[string]string
	for _, r := range report.Rejections {
		if strings.Contains(r["reason"], "names unfinished prerequisite(s)") {
			out = append(out, r)
		}
	}
	return out
}

// AC2 at tick level: the unifi-mcp family names gh-357/#367/#369 etc., none of
// which is an unfinished bead, so nothing is refused for prose. tevel-guw is
// ready only once tevel-l61 has closed, so it is run in a second tick world.
func TestTickProseBlockerUnifiFamilyNotRefusedWhenPrerequisitesAbsent(t *testing.T) {
	// l61 and vgg.5 are ready; guw (blocked by l61) is only unfinished.
	w := newWorld(t)
	w.ready(unifiL61(), unifiVgg())
	w.Beads.ChildrenByParent = map[string][]beads.Record{"tevel-p0": {unifiGuw()}}
	report := w.tick()
	if got := proseRejectionsOf(report); len(got) != 0 {
		t.Errorf("prose rejections = %v, want none", got)
	}
	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-l61", "tevel-vgg.5"}) {
		t.Errorf("Claimed = %v, want [tevel-l61 tevel-vgg.5]; rejections %v", w.Beads.Claimed, report.Rejections)
	}

	// l61 closed: guw is ready (its other prerequisites are absent).
	w = newWorld(t)
	w.ready(unifiGuw(), unifiVgg())
	w.Beads.ChildrenByParent = map[string][]beads.Record{"tevel-p0": {unifiL61()}}
	w.Beads.Statuses = map[string]string{"tevel-l61": "closed"}
	report = w.tick()
	if got := proseRejectionsOf(report); len(got) != 0 {
		t.Errorf("prose rejections = %v, want none", got)
	}
	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-guw", "tevel-vgg.5"}) {
		t.Errorf("Claimed = %v, want [tevel-guw tevel-vgg.5]; rejections %v", w.Beads.Claimed, report.Rejections)
	}
}

// AC2 twin: with tevel-0lr (gh-357) unfinished, tevel-l61 is refused for prose,
// while tevel-vgg.5 (whose #367/#369 are still absent) is claimed.
func TestTickProseBlockerUnifiFamilyRefusedWhenPrerequisiteInProgress(t *testing.T) {
	w := newWorld(t)
	w.ready(unifiL61(), unifiVgg())
	w.Beads.ChildrenByParent = map[string][]beads.Record{"tevel-p0": {
		agenticBead("tevel-0lr", "0lr", beads.WithField("external_ref", "gh-357"), beads.WithStatus("in_progress")),
		unifiGuw(),
	}}
	report := w.tick()

	want := []map[string]string{{"bead": "tevel-l61", "reason": `names unfinished prerequisite(s) ["tevel-0lr"] in its description with no blocking dependency on them — add each with bd dep add`}}
	if got := proseRejectionsOf(report); !reflect.DeepEqual(got, want) {
		t.Errorf("prose rejections = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-vgg.5"}) {
		t.Errorf("Claimed = %v, want [tevel-vgg.5]", w.Beads.Claimed)
	}
}
