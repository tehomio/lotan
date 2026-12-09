package selection

import (
	"fmt"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

func proseOpts(opts Options, id string, blockers ...string) Options {
	opts.ProseBlockers = map[string][]string{id: blockers}
	return opts
}

func proseReason(ids ...string) string { return fmt.Sprintf(proseBlockedFormat, ids) }

func proseRejectionOf(sel Selection, id string) (string, bool) {
	for _, r := range sel.Rejections {
		if r.BeadID == id {
			return r.Reason, true
		}
	}
	return "", false
}

func proseHasCandidate(sel Selection, id string) bool {
	for _, c := range sel.Candidates {
		if c.BeadID == id {
			return true
		}
	}
	return false
}

func focusedBatch(opts ...beadOpt) ([]beads.Record, []FocusScope) {
	batch := []beads.Record{bead("e", withIssueType("epic")), bead("a", opts...)}
	return batch, focusOn(FocusScope{Epic: "e", Members: set("e", "a")})
}

// P2
func TestProse_FocusedRefusesProseBlockedMember(t *testing.T) {
	cfg := config.DefaultSelection()
	batch, scopes := focusedBatch()
	base := Options{Focuses: scopes}

	twin := Select(batch, cfg, base)
	if !proseHasCandidate(twin, "a") || twin.Candidates[0].FocusEpic != "e" {
		t.Fatalf("fixture: a must be a focused candidate: %+v", twin)
	}
	got := Select(batch, cfg, proseOpts(base, "a", "b"))
	if proseHasCandidate(got, "a") || len(got.NeedsConsent) != 0 {
		t.Fatalf("a must be neither candidate nor consent: %+v", got)
	}
	if r, _ := proseRejectionOf(got, "a"); r != proseReason("b") {
		t.Fatalf("reason = %q", r)
	}
}

// P3
func TestProse_FocusedNoAutoIsRejectedNotAskedAbout(t *testing.T) {
	cfg := config.DefaultSelection()
	batch, scopes := focusedBatch(withLabels("no-auto"))
	base := Options{Focuses: scopes}

	twin := Select(batch, cfg, base)
	if len(twin.NeedsConsent) != 1 || twin.NeedsConsent[0].BeadID != "a" {
		t.Fatalf("fixture: a must need consent: %+v", twin)
	}
	got := Select(batch, cfg, proseOpts(base, "a", "b"))
	if len(got.NeedsConsent) != 0 || proseHasCandidate(got, "a") {
		t.Fatalf("a must not be raised: %+v", got)
	}
	if r, _ := proseRejectionOf(got, "a"); r != proseReason("b") {
		t.Fatalf("reason = %q", r)
	}
}

// P4b — the focused pass checks the prose refusal LAST: a bead FocusVeto,
// the run/ignore lists or scope membership already refuses reports that
// reason, not the prose one.
func TestProse_FocusedOtherReasonsTakePrecedence(t *testing.T) {
	cfg := config.DefaultSelection()
	batch := []beads.Record{
		bead("e", withIssueType("epic")),
		bead("closed", withStatus("closed")),
		bead("held"),
		bead("ignored"),
		bead("outside"),
	}
	scopes := focusOn(FocusScope{Epic: "e", Members: set("e", "closed", "held", "ignored")})
	base := Options{
		Focuses: scopes, ExcludeIDs: []string{"held"}, IgnoreIDs: []string{"ignored"},
	}
	want := map[string]string{
		"closed":  `status "closed" — already finished`,
		"held":    "already has a run",
		"ignored": "on the ignore list — an agent reported it as poured",
		"outside": "not in the focused epic e",
	}

	twin := Select(batch, cfg, base)
	for id, reason := range want {
		if r, _ := proseRejectionOf(twin, id); r != reason {
			t.Fatalf("fixture: %s twin reason = %q, want %q", id, r, reason)
		}
	}
	opts := base
	opts.ProseBlockers = map[string][]string{
		"closed": {"b"}, "held": {"b"}, "ignored": {"b"}, "outside": {"b"},
	}
	got := Select(batch, cfg, opts)
	for id, reason := range want {
		if r, _ := proseRejectionOf(got, id); r != reason {
			t.Errorf("%s reason = %q, want %q", id, r, reason)
		}
	}
}

// P6b — focus is a human's explicit drain order: an epic's prose
// prerequisite does not withhold its focused subtree.
func TestProse_FocusedEpicProseDoesNotWithholdMembers(t *testing.T) {
	cfg := config.DefaultSelection()
	batch, scopes := focusedBatch()
	got := Select(batch, cfg, proseOpts(Options{Focuses: scopes}, "e", "b"))
	if !proseHasCandidate(got, "a") {
		t.Fatalf("a must stay a focused candidate: %+v", got)
	}
}

// P7
func TestProse_EmptyEntryRefusesNothing(t *testing.T) {
	cfg := config.DefaultSelection()
	batch := []beads.Record{bead("a")}
	if !proseHasCandidate(Select(batch, cfg, Options{Focuses: focusOn(scope([]string{"a"}))}), "a") {
		t.Fatal("fixture: a must be a candidate")
	}
	opts := Options{Focuses: focusOn(scope([]string{"a"})), ProseBlockers: map[string][]string{"a": {}}}
	if got := Select(batch, cfg, opts); !proseHasCandidate(got, "a") {
		t.Fatalf("empty entry refused a: %+v", got)
	}
}
