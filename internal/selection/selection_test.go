package selection

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

func TestLabelTokensSplitsDimensionAndValue(t *testing.T) {
	got := LabelTokens("Mode:Degraded")
	want := map[string]struct{}{"mode:degraded": {}, "mode": {}, "degraded": {}}
	if len(got) != len(want) {
		t.Fatalf("LabelTokens() = %v, want %v", got, want)
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Fatalf("LabelTokens() = %v, missing %q", got, k)
		}
	}
}

func TestSelectOrdersByPriorityThenAge(t *testing.T) {
	batch := []beads.Record{
		bead("tevel-c", withPriority(2), withCreatedAt("2026-01-01")),
		bead("tevel-a", withPriority(1), withCreatedAt("2026-03-01")),
		bead("tevel-b", withPriority(1), withCreatedAt("2026-01-01")),
	}
	result := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(scope([]string{"tevel-a", "tevel-b", "tevel-c"}))})
	got := beadIDs(result.Candidates)
	want := []string{"tevel-b", "tevel-a", "tevel-c"}
	assertIDsEqual(t, got, want)
}

func TestSelectSkipsBeadsThatAlreadyHaveARun(t *testing.T) {
	batch := []beads.Record{bead("tevel-a")}
	result := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(scope([]string{"tevel-a"})), ExcludeIDs: []string{"tevel-a"}})
	if len(result.Candidates) != 0 {
		t.Fatalf("Candidates = %v, want none", result.Candidates)
	}
	if result.Rejections[0].Reason != "already has a run" {
		t.Fatalf("Rejections[0].Reason = %q, want %q", result.Rejections[0].Reason, "already has a run")
	}
}

// -- molecules ----------------------------------------------------------------

func TestMoleculeIDsAreRecognised(t *testing.T) {
	for _, id := range []string{
		"tevel-mol-w620",                  // a poured root
		"tevel-mol-p4aw",                  // one of its steps
		"tevel-mol-p4aw.pkg-client.merge", // an arm bonded at runtime
		"tevel-mol-5ph",                   // a three-character suffix
		"tevel-mol",                       // the truncated form bead_id_pattern recovers
		"TEVEL-MOL-W620",
	} {
		t.Run(id, func(t *testing.T) {
			if !IsMoleculeID(id) {
				t.Fatalf("IsMoleculeID(%q) = false, want true", id)
			}
		})
	}
}

func TestOrdinaryBeadIDsAreNotMolecules(t *testing.T) {
	for _, id := range []string{"tevel-a1", "tevel-hy2h", "tevel-kj73.7", "tevel-molten", "tevel-4rr.9"} {
		t.Run(id, func(t *testing.T) {
			if IsMoleculeID(id) {
				t.Fatalf("IsMoleculeID(%q) = true, want false", id)
			}
		})
	}
}

func TestAMoleculeRootIsVetoedByItsIssueType(t *testing.T) {
	root := ParseBead(bead("tevel-a1", withIssueType("molecule")))
	if !IsMolecule(root) {
		t.Fatalf("IsMolecule() = false, want true")
	}
	reason := StructuralVeto(root, EpicNessApplies)
	if reason == "" || !strings.Contains(reason, "molecule") {
		t.Fatalf("Veto() = %q, want it to mention molecule", reason)
	}
}

func TestAMoleculeStepIsVetoedEvenWhenFullyLabelled(t *testing.T) {
	// The pane running that workflow owns its steps — labels do not
	// transfer it.
	step := bead("tevel-mol-p4aw", withLabels("auto", "domain:rust"), withPriority(1))
	reason := StructuralVeto(ParseBead(step), EpicNessApplies)
	if reason == "" || !strings.Contains(reason, "molecule") {
		t.Fatalf("Veto() = %q, want it to mention molecule", reason)
	}
}

func TestABeadParentedToAMoleculeIsVetoed(t *testing.T) {
	child := ParseBead(bead("tevel-a1", withParent("tevel-mol-w620")))
	if !IsMolecule(child) {
		t.Fatalf("IsMolecule() = false, want true")
	}
	if got := StructuralVeto(child, EpicNessApplies); got == "" {
		t.Fatalf("Veto() = %q, want a veto", got)
	}
}

func TestAnEpicChildIsNotMistakenForAMoleculeStep(t *testing.T) {
	child := ParseBead(bead("tevel-kj73.7", withParent("tevel-kj73")))
	if IsMolecule(child) {
		t.Fatalf("IsMolecule() = true, want false")
	}
	if got := StructuralVeto(child, EpicNessApplies); got != "" {
		t.Fatalf("Veto() = %q, want no veto", got)
	}
}

// -- the reported ignore list -------------------------------------------------

func TestAnIgnoredBeadIsRejectedWithItsOwnReason(t *testing.T) {
	// Distinct from "already has a run" so a tick can say which it was.
	batch := []beads.Record{bead("tevel-a1")}
	result := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(scope([]string{"tevel-a1"})), IgnoreIDs: []string{"tevel-a1"}})
	if len(result.Candidates) != 0 {
		t.Fatalf("Candidates = %v, want none", result.Candidates)
	}
	if !strings.Contains(result.Rejections[0].Reason, "ignore list") {
		t.Fatalf("Rejections[0].Reason = %q, want it to mention the ignore list", result.Rejections[0].Reason)
	}
}

func TestAnIgnoredBeadThatAlsoHasARunReportsTheRun(t *testing.T) {
	batch := []beads.Record{bead("tevel-a1")}
	result := Select(batch, config.DefaultSelection(), Options{Focuses: focusOn(scope([]string{"tevel-a1"})), ExcludeIDs: []string{"tevel-a1"}, IgnoreIDs: []string{"tevel-a1"}})
	if result.Rejections[0].Reason != "already has a run" {
		t.Fatalf("Rejections[0].Reason = %q, want %q", result.Rejections[0].Reason, "already has a run")
	}
}

// structuralShapes holds one raw bead per structural tell, plus an ordinary
// one. Both structural modes are asserted against this same list, so a tell
// added to one and not the other cannot pass.
func structuralShapes() []beads.Record {
	return []beads.Record{
		bead("tevel-mol-p4aw"),                         // molecule-shaped id
		bead("tevel-a1", withIssueType("molecule")),    // molecule root
		bead("tevel-a1", withParent("tevel-mol-w620")), // hung off a molecule
		bead("tevel-e1", withIssueType("epic")),        // a container
		bead("tevel-a1"),                               // nothing structural about it
	}
}

func TestTheTwoStructuralModesDifferByTheEpicTellAndNothingElse(t *testing.T) {
	// epicAdmissionBlock asks StructuralVeto "epic-ness aside" rather than
	// re-listing the tells it wants, so the two can never drift. Pin the
	// equivalence itself, not one example of it: a third tell added later
	// must apply to epic admission too, and re-implementing it in one
	// place only would fail here.
	for _, raw := range structuralShapes() {
		c := ParseBead(raw)
		t.Run(c.BeadID+"/"+c.IssueType+"/"+c.Parent, func(t *testing.T) {
			strict := StructuralVeto(c, EpicNessApplies)
			lenient := StructuralVeto(c, EpicNessAside)
			if strict == epicStructuralReason {
				if lenient != "" {
					t.Fatalf("lenient StructuralVeto() = %q, want none", lenient)
				}
			} else if lenient != strict {
				t.Fatalf("lenient StructuralVeto() = %q, want %q", lenient, strict)
			}
		})
	}
}

// ParseBead reads the typed Record field for field. A Record with only an id
// — what bd's JSON decodes to when every other field is absent or null — has
// the lowest priority (99) and NO labels (nil, not an empty slice).
func TestParseBead_ARecordWithOnlyAnIDHasPriority99AndNilLabels(t *testing.T) {
	c := ParseBead(beads.Record{ID: "a"})
	want := Candidate{BeadID: "a", Priority: 99}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("ParseBead(Record{ID: a}) = %+v, want %+v", c, want)
	}
	if c.Labels != nil {
		t.Fatalf("Labels = %#v, want nil", c.Labels)
	}
}

func TestParseBead_CopiesEveryField(t *testing.T) {
	three := 3
	raw := beads.Record{
		ID: "tevel-a1", Title: "T", Status: "open", IssueType: "task", Priority: &three,
		Labels: []string{"auto", "domain:rust"}, CreatedAt: "2026-01-01", Parent: "tevel-e1",
	}
	want := Candidate{
		BeadID: "tevel-a1", Title: "T", Status: "open", IssueType: "task", Priority: 3,
		Labels: []string{"auto", "domain:rust"}, CreatedAt: "2026-01-01", Parent: "tevel-e1",
	}
	c := ParseBead(raw)
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("ParseBead() = %+v, want %+v", c, want)
	}
	// The labels are COPIED: the Candidate must not alias the record.
	raw.Labels[0] = "mutated"
	if c.Labels[0] != "auto" {
		t.Fatalf("Candidate.Labels aliased the record's slice: %v", c.Labels)
	}
}

// A priority of 0 is a real priority (p0, the highest), not "absent".
func TestParseBead_PriorityZeroIsNotTreatedAsAbsent(t *testing.T) {
	zero := 0
	if got := ParseBead(beads.Record{ID: "a", Priority: &zero}).Priority; got != 0 {
		t.Fatalf("Priority = %d, want 0", got)
	}
}

func TestParseBeads_DropsCandidatesWithAnEmptyBeadID(t *testing.T) {
	raw := []beads.Record{
		{ID: "tevel-a0"},
		{}, // no id -> dropped
		{ID: "tevel-a1"},
	}
	got := parseBeads(raw)
	if len(got) != 2 {
		t.Fatalf("parseBeads() = %v, want 2 candidates (the empty-id one dropped)", got)
	}
	if got[0].BeadID != "tevel-a0" || got[1].BeadID != "tevel-a1" {
		t.Fatalf("parseBeads() = %v, want [tevel-a0, tevel-a1]", got)
	}
}

// -- test helpers used across this file and epic_test.go --------------------

func beadIDs(candidates []Candidate) []string {
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.BeadID
	}
	return out
}

func assertIDsEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
}

func rejectionReason(t *testing.T, rejections []Rejection, beadID string) string {
	t.Helper()
	for _, r := range rejections {
		if r.BeadID == beadID {
			return r.Reason
		}
	}
	t.Fatalf("no rejection found for %s in %v", beadID, rejections)
	return ""
}

// -- deploy beads: ordinary gates, plus the owned-deploy skip -----------------

// ownedBy stamps a deploy_run metadata object on r, the shape `bd` emits.
func ownedBy(r beads.Record, run string) beads.Record {
	r.Metadata = json.RawMessage(`{"deploy_run":"` + run + `"}`)
	return r
}

const ownedByRun1 = "deploy bead owned by active run tevel-run1"

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Deploy beads are dispatched under the ordinary gates
func TestAnOptedInDeployBeadIsACandidate(t *testing.T) {
	cfg := config.DefaultSelection()
	d := bead("tevel-d1", withLabels("auto", "deploy"), withDomain("infra"))
	sel := Select([]beads.Record{d}, cfg, Options{Domain: "infra", Focuses: focusOn(scope([]string{"tevel-d1", "tevel-t1"}))})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-d1"}) || len(sel.Rejections) != 0 {
		t.Fatalf("candidates=%v rejections=%+v, want tevel-d1 only", got, sel.Rejections)
	}
	if got := StructuralVeto(ParseBead(d), EpicNessApplies); got != "" {
		t.Fatalf("Veto() = %q, want none", got)
	}
}

func TestDeployTokenMatching(t *testing.T) {
	for _, label := range []string{"deploy", "DEPLOY", " deploy ", "kind:deploy", "deploy:true"} {
		t.Run("deploy "+label, func(t *testing.T) {
			c := ParseBead(bead("tevel-d1", withLabels("auto", label), withDomain("infra")))
			if !IsDeployBead(c) {
				t.Fatal("IsDeployBead = false")
			}
			if got := StructuralVeto(c, EpicNessApplies); got != "" {
				t.Fatalf("Veto() = %q, want none", got)
			}
		})
	}
	for _, label := range []string{"deployment", "no-deploy", "redeploy"} {
		t.Run("not deploy "+label, func(t *testing.T) {
			c := ParseBead(bead("tevel-d1", withLabels("auto", label), withDomain("infra")))
			if IsDeployBead(c) {
				t.Fatal("IsDeployBead = true")
			}
			if got := StructuralVeto(c, EpicNessApplies); got != "" {
				t.Fatalf("Veto() = %q, want none", got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A deploy-labelled epic admits no children
func TestADeployLabelledEpicAdmitsNoChildren(t *testing.T) {
	cfg := config.DefaultSelection()
	epicRec := bead("tevel-e1", withIssueType("epic"), withLabels("auto", "deploy"), withDomain("infra"))
	epic := ParseBead(epicRec)
	if got := StructuralVeto(epic, EpicNessApplies); got != epicStructuralReason {
		t.Fatalf("StructuralVeto(EpicNessApplies) = %q, want %q", got, epicStructuralReason)
	}
	if got := StructuralVeto(epic, EpicNessAside); got != "" {
		t.Fatalf("StructuralVeto(EpicNessAside) = %q, want none", got)
	}
	if EpicAdmitsChildren(epic, cfg, "infra") {
		t.Fatal("deploy-labelled epic admitted its children")
	}

}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A deploy-labelled epic admits no children
func TestAMoleculeStepLabelledDeployReportsTheMoleculeReason(t *testing.T) {
	c := ParseBead(bead("tevel-mol-x1", withLabels("auto", "deploy")))
	if got := StructuralVeto(c, EpicNessApplies); got != moleculeStructuralReason {
		t.Fatalf("StructuralVeto() = %q, want %q", got, moleculeStructuralReason)
	}
	if got := StructuralVeto(c, EpicNessApplies); got != moleculeStructuralReason {
		t.Fatalf("Veto() = %q, want %q", got, moleculeStructuralReason)
	}
	e := ParseBead(bead("tevel-mol-e1", withIssueType("epic"), withLabels("auto", "deploy")))
	if EpicAdmitsChildren(e, config.DefaultSelection(), "") {
		t.Fatal("molecule-shaped deploy epic admitted children")
	}
	if got := epicAdmissionBlock(e, config.DefaultSelection(), "", GlobalCutoff(config.DefaultSelection())); got != moleculeStructuralReason {
		t.Fatalf("epicAdmissionBlock() = %q, want %q", got, moleculeStructuralReason)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A deploy bead an active run owns is skipped
func TestAnOwnedDeployBeadIsRejectedNamingItsRun(t *testing.T) {
	cfg := config.DefaultSelection()
	d := ownedBy(bead("tevel-d1", withLabels("auto", "deploy"), withDomain("infra")), "tevel-run1")
	sel := Select([]beads.Record{d}, cfg, Options{Domain: "infra", Focuses: focusOn(scope([]string{"tevel-d1", "tevel-t1"})), ExcludeIDs: []string{"tevel-run1"}})
	if len(sel.Candidates) != 0 {
		t.Fatalf("candidates = %v, want none", candidateIDs(sel.Candidates))
	}
	if got := rejectionReason(t, sel.Rejections, "tevel-d1"); got != "deploy bead owned by active run tevel-run1" {
		t.Fatalf("reason = %q", got)
	}
	// fixture honesty: with the owner absent (or another run active) it is a candidate.
	for _, exclude := range [][]string{nil, {"tevel-other"}} {
		sel := Select([]beads.Record{d}, cfg, Options{Domain: "infra", Focuses: focusOn(scope([]string{"tevel-d1", "tevel-t1"})), ExcludeIDs: exclude})
		if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-d1"}) {
			t.Fatalf("exclude %v: candidates = %v, want tevel-d1", exclude, got)
		}
	}
}

func TestOwnershipOnlyAppliesToDeployBeads(t *testing.T) {
	d := ownedBy(bead("tevel-t1", withDomain("infra")), "tevel-run1")
	sel := Select([]beads.Record{d}, config.DefaultSelection(), Options{Domain: "infra", Focuses: focusOn(scope([]string{"tevel-d1", "tevel-t1"})), ExcludeIDs: []string{"tevel-run1"}})
	if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-t1"}) {
		t.Fatalf("candidates = %v, want tevel-t1", got)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#A deploy bead an active run owns is skipped
func TestUnownedMetadataShapesAreCandidates(t *testing.T) {
	for _, meta := range []string{``, `{"deploy_run":7}`, `"x"`, `{not json`} {
		t.Run(meta, func(t *testing.T) {
			d := bead("tevel-d1", withLabels("auto", "deploy"), withDomain("infra"))
			if meta != "" {
				d.Metadata = json.RawMessage(meta)
			}
			if got := ParseBead(d).DeployRun; got != "" {
				t.Fatalf("DeployRun = %q, want none", got)
			}
			sel := Select([]beads.Record{d}, config.DefaultSelection(),
				Options{Domain: "infra", Focuses: focusOn(scope([]string{"tevel-d1", "tevel-t1"})), ExcludeIDs: []string{"tevel-run1", "7"}})
			if got := candidateIDs(sel.Candidates); !slices.Equal(got, []string{"tevel-d1"}) {
				t.Fatalf("candidates = %v, want tevel-d1", got)
			}
		})
	}
}

// Control-bearing labels cannot silently match a legacy epic-close policy.
func TestControlBearingLabels(t *testing.T) {
	for _, tt := range []struct {
		label string
		want  bool
	}{
		{"blocked\x1c", true}, {"auto\x1f", true}, {"state:sched\u0085uled", true},
		{"x\u2028y", true}, {"\tauto\r\n", false},
	} {
		got := ControlBearingLabels([]string{tt.label})
		if (len(got) != 0) != tt.want {
			t.Errorf("ControlBearingLabels(%q) = %q", tt.label, got)
		}
	}
}
