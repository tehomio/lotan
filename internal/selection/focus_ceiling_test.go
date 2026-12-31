package selection

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

// The ceiling half of focus: PlanCeiling's within / pull-in / rank /
// above-ceiling plan, CeilingScope, and how selectFocused and FocusVeto read a
// ceiling scope. Fixtures carry their blockers in the `bd list --json`
// dependency shape, and edges come from the real beads.BlockingEdges, so the
// plan is exercised on what the tick will actually hand it.

const ceilingEpic = "E"

// blockedBy adds list-shape `blocks` dependencies on blockers to r.
func blockedBy(r beads.Record, blockers ...string) beads.Record {
	deps := slices.Clone(r.Dependencies)
	for _, b := range blockers {
		deps = append(deps, beads.Dependency{IssueID: r.ID, DependsOnID: b, Type: beads.BlockingDependency})
	}
	r.Dependencies = deps
	return r
}

// child is a bead parented under the drained epic.
func child(id string, opts ...beadOpt) beads.Record {
	return bead(id, append([]beadOpt{withParent(ceilingEpic)}, opts...)...)
}

// planFor runs PlanCeiling the way the tick will: subtree and edges are both
// derived from the one unfinished listing.
func planFor(ceiling int, unfinished []beads.Record, elsewhere ...string) CeilingPlan {
	subtree := beads.SubtreeOf(unfinished, ceilingEpic)
	return PlanCeiling(ceilingEpic, ceiling, subtree, unfinished, beads.BlockingEdges(unfinished), set(elsewhere...))
}

// ceilingScopeFor builds the scope through CeilingScope, as scheduler-drain does.
func ceilingScopeFor(ceiling int, unfinished []beads.Record, allowed ...string) FocusScope {
	subtree := beads.SubtreeOf(unfinished, ceilingEpic)
	plan := PlanCeiling(ceilingEpic, ceiling, subtree, unfinished, beads.BlockingEdges(unfinished), set())
	return CeilingScope(ceilingEpic, ceiling, plan, subtree, set(allowed...))
}

func assertIDs(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// -- PlanCeiling ---------------------------------------------------------------

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A drain may carry a priority ceiling
func TestPlanCeilingWithinByOwnPriority(t *testing.T) {
	plan := planFor(2, []beads.Record{
		child("c1", withPriority(1)), child("c3", withPriority(3)),
		child("c2", withPriority(2)), child("c0", withPriority(0)),
		bead("stray", withPriority(0)),
	})

	assertIDs(t, "Within", plan.Within, []string{"c1", "c2", "c0"})
	assertIDs(t, "PulledIn", plan.PulledIn, []string{})
	assertIDs(t, "Outside", plan.Outside, []string{})
	if plan.AboveCeiling != 1 {
		t.Fatalf("AboveCeiling = %d, want 1", plan.AboveCeiling)
	}
	if len(plan.Rank) != 0 {
		t.Fatalf("Rank = %v, want empty", plan.Rank)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A drain may carry a priority ceiling
func TestPlanCeilingSubEpicPriorityIgnored(t *testing.T) {
	plan := planFor(2, []beads.Record{
		child("S4", withPriority(4), withIssueType("epic")),
		bead("s4.hi", withPriority(1), withParent("S4")),
		child("S0", withPriority(0), withIssueType("epic")),
		bead("s0.lo", withPriority(4), withParent("S0")),
	})

	assertIDs(t, "Within", plan.Within, []string{"s4.hi"})
	if plan.AboveCeiling != 1 {
		t.Fatalf("AboveCeiling = %d, want 1 (s0.lo only; containers never count)", plan.AboveCeiling)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A drain may carry a priority ceiling
func TestPlanCeilingNilPriorityIsAboveCeiling(t *testing.T) {
	none := child("none")
	none.Priority = nil
	plan := planFor(4, []beads.Record{none, child("c4", withPriority(4))})

	assertIDs(t, "Within", plan.Within, []string{"c4"})
	if plan.AboveCeiling != 1 {
		t.Fatalf("AboveCeiling = %d, want 1", plan.AboveCeiling)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling drain pulls in the blockers of its work
func TestPlanCeilingTransitivePullIn(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "a"),
		blockedBy(child("a", withPriority(3)), "x"),
		bead("x", withPriority(4)),
	})

	assertIDs(t, "Within", plan.Within, []string{"w"})
	assertIDs(t, "PulledIn", plan.PulledIn, []string{"a", "x"})
	assertIDs(t, "Outside", plan.Outside, []string{"x"})
	if want := map[string]int{"a": 1, "x": 1}; !maps.Equal(plan.Rank, want) {
		t.Fatalf("Rank = %v, want %v", plan.Rank, want)
	}
	if plan.AboveCeiling != 0 {
		t.Fatalf("AboveCeiling = %d, want 0 (a is pulled in)", plan.AboveCeiling)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling drain pulls in the blockers of its work
func TestPlanCeilingPullsOutsideEpicBlocker(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "zz-out", "aa-out"),
		bead("zz-out", withPriority(3)),
		bead("aa-out", withPriority(3)),
	})

	assertIDs(t, "PulledIn", plan.PulledIn, []string{"zz-out", "aa-out"})
	assertIDs(t, "Outside", plan.Outside, []string{"aa-out", "zz-out"})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Another drain's beads are never pulled in
func TestPlanCeilingStopsAtOtherDrain(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "o", "free"),
		blockedBy(bead("o", withPriority(3)), "q"),
		bead("q", withPriority(3)),
		bead("free", withPriority(3)),
	}, "o")

	assertIDs(t, "PulledIn", plan.PulledIn, []string{"free"})
	if _, ok := plan.Rank["o"]; ok {
		t.Fatalf("Rank = %v, must not rank a bead under another drain", plan.Rank)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling drain pulls in the blockers of its work
func TestPlanCeilingMissingBlockerIsSatisfied(t *testing.T) {
	unfinished := []beads.Record{blockedBy(child("w", withPriority(1)), "gone")}
	subtree := beads.SubtreeOf(unfinished, ceilingEpic)

	// BlockingEdges already drops "gone"; hand PlanCeiling an edge to it
	// anyway, to prove the plan itself treats an absent blocker as satisfied.
	edges := map[string][]string{"w": {"gone"}}
	plan := PlanCeiling(ceilingEpic, 2, subtree, unfinished, edges, set())

	assertIDs(t, "PulledIn", plan.PulledIn, []string{})
	assertIDs(t, "Outside", plan.Outside, []string{})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A ceiling drain pulls in the blockers of its work
func TestPlanCeilingCycleSafe(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "a"),
		blockedBy(bead("a", withPriority(3)), "b"),
		blockedBy(bead("b", withPriority(3)), "a", "w"),
	})

	assertIDs(t, "PulledIn", plan.PulledIn, []string{"a", "b"})
	if want := map[string]int{"a": 1, "b": 1}; !maps.Equal(plan.Rank, want) {
		t.Fatalf("Rank = %v, want %v", plan.Rank, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A pulled-in blocker ranks by the work it unblocks
func TestPlanCeilingRankIsMinOfOwnAndInherited(t *testing.T) {
	noPrio := bead("nil-out")
	noPrio.Priority = nil
	plan := planFor(2, []beads.Record{
		blockedBy(child("w2", withPriority(2)), "p0-out", "nil-out", "shared"),
		blockedBy(child("w1", withPriority(1)), "p3-out", "shared"),
		bead("p0-out", withPriority(0)),
		bead("p3-out", withPriority(3)),
		noPrio,
		bead("shared", withPriority(4)),
	})

	want := map[string]int{"p0-out": 0, "p3-out": 1, "nil-out": 2, "shared": 1}
	if !maps.Equal(plan.Rank, want) {
		t.Fatalf("Rank = %v, want %v", plan.Rank, want)
	}
}

// TestPlanCeilingRankInheritsThroughWithin pins the design's "every Within bead
// it transitively unblocks": an outside blocker of a P2 Within bead that itself
// blocks a P0 Within bead ranks 0.
func TestPlanCeilingRankInheritsThroughWithin(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w0", withPriority(0)), "w2"),
		blockedBy(child("w2", withPriority(2)), "x"),
		bead("x", withPriority(4)),
	})

	assertIDs(t, "PulledIn", plan.PulledIn, []string{"x"})
	if want := map[string]int{"x": 0}; !maps.Equal(plan.Rank, want) {
		t.Fatalf("Rank = %v, want %v", plan.Rank, want)
	}
}

func TestPlanCeilingAboveCeilingExcludesPulledInAndContainers(t *testing.T) {
	plan := planFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "a"),
		child("a", withPriority(3)),
		child("b", withPriority(4)),
		child("S", withPriority(4), withIssueType("epic")),
		bead("s1", withPriority(3), withParent("S")),
	})

	if plan.AboveCeiling != 2 {
		t.Fatalf("AboveCeiling = %d, want 2 (b and s1)", plan.AboveCeiling)
	}
}

func TestPlanCeilingEmptyWithinWhenAllAbove(t *testing.T) {
	plan := planFor(1, []beads.Record{
		blockedBy(child("c3", withPriority(3)), "x"),
		child("c4", withPriority(4)),
		bead("x", withPriority(0)),
	})

	if len(plan.Within) != 0 || len(plan.PulledIn) != 0 || len(plan.Outside) != 0 {
		t.Fatalf("plan = %+v, want nothing within and nothing pulled in", plan)
	}
	if plan.AboveCeiling != 2 {
		t.Fatalf("AboveCeiling = %d, want 2", plan.AboveCeiling)
	}
}

// -- CeilingScope ----------------------------------------------------------------

func TestCeilingScopeMembersRankAbove(t *testing.T) {
	scope := ceilingScopeFor(2, []beads.Record{
		blockedBy(child("w", withPriority(1)), "a"),
		blockedBy(child("a", withPriority(3)), "x"),
		bead("x", withPriority(4)),
		child("b", withPriority(4)),
		child("S", withPriority(4), withIssueType("epic")),
	}, "x")

	if scope.Epic != ceilingEpic {
		t.Fatalf("Epic = %q, want %q", scope.Epic, ceilingEpic)
	}
	if want := set(ceilingEpic, "w", "a", "x"); !maps.Equal(scope.Members, want) {
		t.Fatalf("Members = %v, want %v", scope.Members, want)
	}
	if want := map[string]int{"a": 1, "x": 1}; !maps.Equal(scope.Rank, want) {
		t.Fatalf("Rank = %v, want %v", scope.Rank, want)
	}
	if want := set("b"); !maps.Equal(scope.Above, want) {
		t.Fatalf("Above = %v, want %v", scope.Above, want)
	}
	if scope.Ceiling == nil || *scope.Ceiling != 2 {
		t.Fatalf("Ceiling = %v, want 2", scope.Ceiling)
	}
	if want := set("x"); !maps.Equal(scope.Allowed, want) {
		t.Fatalf("Allowed = %v, want %v", scope.Allowed, want)
	}
}

// -- selectFocused and FocusVeto on a ceiling scope ------------------------------

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A pulled-in blocker ranks by the work it unblocks
func TestSelectFocusedCeilingRankOverridesPriority(t *testing.T) {
	scope := ceilingScopeFor(2, []beads.Record{
		blockedBy(child("w1", withPriority(2)), "x"),
		child("w2", withPriority(2), withCreatedAt("2026-01-05")),
		bead("x", withPriority(4), withCreatedAt("2026-01-01")),
	})

	ready := []beads.Record{
		child("w2", withPriority(2), withCreatedAt("2026-01-05")),
		bead("x", withPriority(4), withCreatedAt("2026-01-01")),
	}
	got := selectFocused(parseBeads(ready), focusOn(scope), set(), set())

	assertIDs(t, "candidates", candidateIDs(got.Candidates), []string{"x", "w2"})
	if got.Candidates[0].Priority != 2 {
		t.Fatalf("x Priority = %d, want its rank 2", got.Candidates[0].Priority)
	}
	if got.Candidates[0].FocusEpic != ceilingEpic {
		t.Fatalf("x FocusEpic = %q, want %q", got.Candidates[0].FocusEpic, ceilingEpic)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Every focus floor holds for a pulled-in bead
func TestSelectFocusedCeilingPulledInNoAutoNeedsConsent(t *testing.T) {
	x := bead("x", withPriority(4), withLabels("no-auto"))
	scope := ceilingScopeFor(2, []beads.Record{blockedBy(child("w", withPriority(1)), "x"), x})

	got := selectFocused(parseBeads([]beads.Record{x}), focusOn(scope), set(), set())
	if len(got.Candidates) != 0 {
		t.Fatalf("candidates = %v, want none", candidateIDs(got.Candidates))
	}
	if len(got.NeedsConsent) != 1 || got.NeedsConsent[0].BeadID != "x" ||
		got.NeedsConsent[0].FocusEpic != ceilingEpic || got.NeedsConsent[0].Priority != 1 {
		t.Fatalf("NeedsConsent = %+v, want x under %s ranked 1", got.NeedsConsent, ceilingEpic)
	}
}

func TestSelectFocusedCeilingAllowedClearsPulledIn(t *testing.T) {
	x := bead("x", withPriority(4), withLabels("no-auto"))
	scope := ceilingScopeFor(2, []beads.Record{blockedBy(child("w", withPriority(1)), "x"), x}, "x")

	got := selectFocused(parseBeads([]beads.Record{x}), focusOn(scope), set(), set())
	assertIDs(t, "candidates", candidateIDs(got.Candidates), []string{"x"})
	if len(got.NeedsConsent) != 0 {
		t.Fatalf("NeedsConsent = %v, want none", candidateIDs(got.NeedsConsent))
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Every focus floor holds for a pulled-in bead
func TestSelectFocusedCeilingPulledInFloorsHold(t *testing.T) {
	owned := bead("owned", withPriority(4), withLabels("deploy"))
	owned.Metadata = json.RawMessage(`{"deploy_run":"tevel-run1"}`)
	pulled := []beads.Record{
		bead("taken", withPriority(4)),
		bead("ignored", withPriority(4)),
		owned,
		bead("spec", withPriority(4), withLabels("needs-spec")),
		bead("blk", withPriority(4), withStatus("blocked")),
		bead("done", withPriority(4), withStatus("closed")),
		bead("cont", withPriority(4), withIssueType("epic")),
	}
	ids := make([]string, len(pulled))
	for i, r := range pulled {
		ids[i] = r.ID
	}
	unfinished := append([]beads.Record{blockedBy(child("w", withPriority(1)), ids...)}, pulled...)
	scope := ceilingScopeFor(2, unfinished)
	for _, id := range ids {
		if _, ok := scope.Members[id]; !ok {
			t.Fatalf("%s is not a member of %v; the floors would be untested", id, scope.Members)
		}
	}

	got := selectFocused(parseBeads(pulled), focusOn(scope), set("taken", "tevel-run1"), set("ignored"))
	if len(got.Candidates) != 0 || len(got.NeedsConsent) != 0 {
		t.Fatalf("candidates = %v, needs consent = %v; want every floor to hold",
			candidateIDs(got.Candidates), candidateIDs(got.NeedsConsent))
	}
	want := map[string]string{
		"taken":   "already has a run",
		"ignored": "on the ignore list",
		"owned":   ownedByRun1,
		"spec":    "awaiting a published specification",
		"blk":     `status "blocked"`,
		"done":    `status "closed"`,
		"cont":    epicPrefix,
	}
	if len(got.Rejections) != len(want) {
		t.Fatalf("rejections = %+v, want one per floor", got.Rejections)
	}
	for _, r := range got.Rejections {
		if !strings.HasPrefix(r.Reason, want[r.BeadID]) {
			t.Errorf("%s rejected %q, want prefix %q", r.BeadID, r.Reason, want[r.BeadID])
		}
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A bead above the ceiling is refused by name
func TestFocusVetoAboveCeilingWording(t *testing.T) {
	unfinished := []beads.Record{child("w", withPriority(1)), child("hi", withPriority(3))}
	ceil := ceilingScopeFor(2, unfinished)
	const wording = "above drain E's ceiling P2"

	if got := FocusVeto(ParseBead(unfinished[1]), ceil); got != wording {
		t.Fatalf("FocusVeto = %q, want %q", got, wording)
	}
	sel := selectFocused(parseBeads(unfinished), focusOn(ceil), set(), set())
	assertIDs(t, "candidates", candidateIDs(sel.Candidates), []string{"w"})
	if want := []Rejection{{"hi", wording}}; !slices.Equal(sel.Rejections, want) {
		t.Fatalf("rejections = %+v, want %+v", sel.Rejections, want)
	}

	// A later ceiling drain's wording wins over the plain not-focused one.
	plain := scope([]string{"p1"}, withEpic("tevel-ea"))
	sel = selectFocused(parseBeads(unfinished[1:]), []FocusScope{plain, ceil}, set(), set())
	if want := []Rejection{{"hi", wording}}; !slices.Equal(sel.Rejections, want) {
		t.Fatalf("two-drain rejections = %+v, want %+v", sel.Rejections, want)
	}
}

// TestCeilinglessScopeIgnoresRankAndAbove proves a nil Ceiling keeps today's
// behaviour even when Rank and Above happen to be populated.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A drain without a ceiling is unchanged
func TestCeilinglessScopeIgnoresRankAndAbove(t *testing.T) {
	plain := scope([]string{"x"})
	plain.Rank = map[string]int{"x": 0}
	plain.Above = set("hi")

	sel := selectFocused(
		parseBeads([]beads.Record{bead("x", withPriority(4)), bead("hi", withPriority(3))}),
		focusOn(plain), set(), set())
	if len(sel.Candidates) != 1 || sel.Candidates[0].Priority != 4 {
		t.Fatalf("candidates = %+v, want x at its own priority 4", sel.Candidates)
	}
	if want := []Rejection{{"hi", "not in the focused epic tevel-e1"}}; !slices.Equal(sel.Rejections, want) {
		t.Fatalf("rejections = %+v, want %+v", sel.Rejections, want)
	}
	if got := FocusVeto(ParseBead(bead("hi")), plain); got != "not in the focused epic tevel-e1" {
		t.Fatalf("FocusVeto = %q, want the not-focused wording", got)
	}
}
