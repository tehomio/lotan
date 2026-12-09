package scheduler

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

const leftAsBdHasIt = "left as bd has it"

// focusOn is an epic drain of epic whose members are epic and ids.
func focusOn(epic string, ids ...string) []selection.FocusScope {
	members := map[string]struct{}{epic: {}}
	for _, id := range ids {
		members[id] = struct{}{}
	}
	return []selection.FocusScope{{Epic: epic, Members: members}}
}

// assertVetoedRetry pins a retry the re-applied policy refused: nothing
// claimed, started or released, the entry forgotten, and one error row
// naming the bead, the refusal and that the bead is left as bd has it.
func assertVetoedRetry(t *testing.T, s *Scheduler, fb *beads.Fake, report *TickReport, started int, wantReason string) {
	t.Helper()
	if started != 0 || len(fb.ClaimCalls) != 0 || len(fb.Released) != 0 {
		t.Errorf("started=%d claims=%v released=%v, want nothing claimed, started or released",
			started, fb.ClaimCalls, fb.Released)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
		t.Error("a vetoed entry stayed pending")
	}
	hit := false
	for _, e := range report.Errors {
		hit = hit || (strings.HasPrefix(e, "tevel-a1: ") && strings.Contains(e, wantReason) && strings.Contains(e, leftAsBdHasIt))
	}
	if !hit {
		t.Errorf("Errors = %q, want a tevel-a1 row naming %q and %q", report.Errors, wantReason, leftAsBdHasIt)
	}
}

func TestClaimRetryReappliesSelectionPolicyOnTheFreshRecord(t *testing.T) {
	cases := []struct {
		name   string
		labels []any
		scopes []selection.FocusScope
		want   string
	}{
		{name: "outside this tick's epic drain", scopes: focusOn("tevel-e9"), want: "tevel-e9"},
		{name: "no-auto inside an epic drain awaits consent", labels: []any{"no-auto"}, scopes: focusOn("tevel-e9", "tevel-a1"), want: "awaiting a person's consent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, fb, p, report := claimRetryDrainsRig(t)
			fb.Statuses["tevel-a1"] = beads.StatusInProgress
			fb.Records["tevel-a1"] = beads.Bead("tevel-a1", "x", beads.WithLabels(tc.labels))
			setTickDrains(s, tc.scopes...)
			s.rememberUnresolved(a1(), "rust")

			started, _, skip, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

			if err != nil {
				t.Fatalf("err = %v", err)
			}
			assertVetoedRetry(t, s, fb, report, started, tc.want)
			if _, ok := skip["tevel-a1"]; !ok {
				t.Error("a vetoed bead left skip; this tick's board is stale for it")
			}
		})
	}
}

func TestClaimRetryStartsAnOrphanThePolicyStillAdmits(t *testing.T) {
	cases := []struct {
		name   string
		scopes []selection.FocusScope
	}{
		{name: "named by a one-bead drain", scopes: []selection.FocusScope{selection.BeadScope("tevel-a1")}},
		{name: "inside this tick's epic drain", scopes: focusOn("tevel-e9", "tevel-a1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, fb, p, report := claimRetryDrainsRig(t)
			orphan(fb, "tevel-a1")
			setTickDrains(s, tc.scopes...)
			s.rememberUnresolved(a1(), "rust")

			started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

			if err != nil || started != 1 || !slices.Equal(fb.ClaimCalls, []string{"tevel-a1"}) {
				t.Fatalf("started=%d err=%v claims=%v errors=%q, want the orphan started", started, err, fb.ClaimCalls, report.Errors)
			}
			if findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed) == nil {
				t.Error("run.claimed was not journalled")
			}
		})
	}
}

// A research dispatch whose bead no longer qualifies is withdrawn, its claim
// forgotten and left as bd has it, not retried.
func TestClaimRetryTickWithdrawsAResearchRequestNoLongerAdmissible(t *testing.T) {
	w := researchDrainsWorld(t)
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimUnknown, true
	w.tick()
	if got := w.pendingResearch(); !slices.Equal(got, []string{researchBead}) {
		t.Fatalf("pending = %v, want the request kept after an unresolved claim", got)
	}
	w.Beads.ClaimError, w.Beads.ClaimLands = nil, false
	w.Beads.Records[researchBead] = beads.Bead(researchBead, "Plan the thing", beads.WithLabels([]any{}))

	report := w.tick()

	if !slices.Equal(w.Beads.ClaimCalls, []string{researchBead}) {
		t.Errorf("ClaimCalls = %v, want no retry of the claim", w.Beads.ClaimCalls)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("Released = %v, want nothing released", w.Beads.Released)
	}
	if len(w.S.unresolvedClaims) != 0 {
		t.Errorf("unresolvedClaims = %v, want the entry forgotten", w.S.unresolvedClaims)
	}
	if got := w.schedulerEvents(events.ResearchWithdrawn); len(got) != 1 || len(w.schedulerEvents(events.ResearchDispatched)) != 0 {
		t.Errorf("research.withdrawn = %v, want exactly one and no dispatch", got)
	}
	if got := w.pendingResearch(); len(got) != 0 {
		t.Errorf("pending = %v, want the request withdrawn", got)
	}
	if !hasError(report, researchBead+": claim outcome was unknown") || !hasError(report, "does not carry needs-spec") || !hasError(report, leftAsBdHasIt) {
		t.Errorf("Errors = %q, want the dropped row naming the refusal", report.Errors)
	}
}

// boundedOnly fails every unbounded Show, so a test proves which reads go
// through ShowBounded.
type boundedOnly struct{ *beads.Fake }

func (boundedOnly) Show(id string) (beads.Record, error) {
	return beads.Record{}, errors.New("unbounded show of " + id)
}

func TestClaimRetryRereadsThroughTheBoundedShow(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	orphan(fb, "tevel-a1")
	s.rememberUnresolved(a1(), "rust")
	s.Beads = boundedOnly{fb}

	started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || started != 1 {
		t.Errorf("started=%d err=%v, want the orphan re-read via ShowBounded and started", started, err)
	}
}
