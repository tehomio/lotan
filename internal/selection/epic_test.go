package selection

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// Epic containers remain structural vetoes; transitional epic-close
// eligibility is retained for the scheduler completion sweep.

// -- epics: structural veto ---------------------------------------------------

func TestAFullyLabelledEpicIsVetoed(t *testing.T) {
	epic := ParseBead(bead("tevel-e1", withIssueType("epic"), withLabels("auto", "domain:rust"), withPriority(1)))
	reason := StructuralVeto(epic, EpicNessApplies)
	if reason == "" || !strings.Contains(reason, "epic") {
		t.Fatalf("Veto() = %q, want it to mention epic", reason)
	}
}

func TestATaskCarryingALiteralEpicLabelIsOrdinaryWork(t *testing.T) {
	// Only issue_type identifies an epic — a label never does (tevel-298v.8).
	task := ParseBead(bead("tevel-298v.8", withIssueType("task"), withLabels("auto:true", "epic", "infra", "minecraft")))
	if IsEpic(task) {
		t.Fatalf("IsEpic() = true, want false")
	}
	if got := StructuralVeto(task, EpicNessApplies); got != "" {
		t.Fatalf("Veto() = %q, want no veto", got)
	}
}

// -- epics: admission ---------------------------------------------------------

func TestEpicAdmitsChildrenWhenItWouldPassEveryFilter(t *testing.T) {
	epic := ParseBead(bead("tevel-e1", withIssueType("epic"), withLabels("auto", "domain:rust"), withPriority(1)))
	if !EpicAdmitsChildren(epic, config.DefaultSelection(), "rust") {
		t.Fatalf("EpicAdmitsChildren() = false, want true")
	}
}

func TestEpicAdmitsChildrenIsFalseWithoutTheOptIn(t *testing.T) {
	epic := ParseBead(bead("tevel-e1", withIssueType("epic"), withLabels("domain:rust")))
	if EpicAdmitsChildren(epic, config.DefaultSelection(), "rust") {
		t.Fatalf("EpicAdmitsChildren() = true, want false")
	}
}

func TestEpicAdmitsChildrenIsFalseForANonEpic(t *testing.T) {
	task := ParseBead(bead("tevel-a1", withLabels("auto", "domain:rust")))
	if EpicAdmitsChildren(task, config.DefaultSelection(), "rust") {
		t.Fatalf("EpicAdmitsChildren() = true, want false")
	}
}

func TestEpicAdmitsChildrenIsFalseForAMoleculeShapedParent(t *testing.T) {
	// The other molecule tell: an epic hung off a molecule under an id
	// `bd` did not mint itself (parent, not id, is molecule-shaped) — see
	// the comment at IsMolecule. Regression test for the defect where
	// epic_admits_children called _policy_veto directly and skipped
	// structural_veto/is_molecule entirely, letting such an epic admit
	// (and promote) its children.
	epic := ParseBead(bead("tevel-e1",
		withIssueType("epic"), withParent("tevel-mol-zzz.step"), withLabels("auto", "domain:rust")))
	if EpicAdmitsChildren(epic, config.DefaultSelection(), "rust") {
		t.Fatalf("EpicAdmitsChildren() = true, want false")
	}
}

// The transitional completion sweep must still fail closed on malformed labels.
func TestEpicCloseAdmissionRejectsControlBearingLabels(t *testing.T) {
	for _, label := range []string{"blocked\x1c", "auto\x1f", "state:sched\u0085uled", "x\u2028y"} {
		t.Run(label, func(t *testing.T) {
			epic := ParseBead(bead("tevel-e1", withIssueType("epic"), withLabels("auto", label)))
			if EpicAdmitsChildren(epic, config.DefaultSelection(), "") {
				t.Fatalf("epic with control-bearing label %q was admitted", label)
			}
		})
	}
}
