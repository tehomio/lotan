package selection

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// TestResearchVetoTable pins the research eligibility predicate: one row per
// refusal, each built so that every check BEFORE it passes and the pinned
// reason is the first failure, plus the admissible shapes.
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research eligibility predicate
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Eligibility refusal reasons
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Epics, blocked status and the owning fleet
func TestResearchVetoTable(t *testing.T) {
	cfg := config.DefaultSelection()
	domains := []string{"rust", "infra"}
	set := func(ids ...string) map[string]struct{} {
		out := map[string]struct{}{}
		for _, id := range ids {
			out[id] = struct{}{}
		}
		return out
	}
	// eligible is a bead every check admits; each row breaks exactly one.
	eligible := func() Candidate {
		return Candidate{BeadID: "tevel-r1", Status: "open", IssueType: "task",
			Labels: []string{"needs-spec", "domain:infra"}}
	}
	with := func(edit func(*Candidate)) Candidate {
		c := eligible()
		edit(&c)
		return c
	}
	taken, pending, roots := set("tevel-run"), set("tevel-req"), set("tevel-root")

	rows := []struct {
		name string
		c    Candidate
		want string
	}{
		// Admissible shapes.
		{"open, needs-spec, registered domain", eligible(), ""},
		{"tracker-blocked status is admissible", with(func(c *Candidate) { c.Status = "blocked" }), ""},
		{"status is trimmed and lower-cased", with(func(c *Candidate) { c.Status = "  Open " }), ""},
		{"an epic is admissible", with(func(c *Candidate) { c.IssueType = "epic" }), ""},
		{"needs-spec as a state label value", with(func(c *Candidate) { c.Labels = []string{"spec:needs-spec", "infra"} }), ""},
		{"a bare domain label names the fleet", with(func(c *Candidate) { c.Labels = []string{"NEEDS-SPEC", "Rust"} }), ""},

		// One row per refusal, in check order.
		{"1 in_progress", with(func(c *Candidate) { c.Status = "in_progress" }), `is not open or blocked (status "in_progress")`},
		{"1 empty status", with(func(c *Candidate) { c.Status = "" }), `is not open or blocked (status "")`},
		{"1 beats every later check", Candidate{BeadID: "tevel-mol-x", Status: "deferred"}, `is not open or blocked (status "deferred")`},
		{"2 no needs-spec", with(func(c *Candidate) { c.Labels = []string{"domain:infra", "no-spec"} }), "does not carry needs-spec"},
		{"2 beats the molecule check", Candidate{BeadID: "tevel-mol-x", Status: "open", Labels: []string{"infra"}}, "does not carry needs-spec"},
		{"3 molecule-shaped id", with(func(c *Candidate) { c.BeadID = "tevel-mol-ab12" }), "is a molecule bead"},
		{"3 beats a run", Candidate{BeadID: "tevel-mol-run", Status: "open", Labels: []string{"needs-spec"}}, "is a molecule bead"},
		{"4 an active run", with(func(c *Candidate) { c.BeadID = "tevel-run" }), "already has a run"},
		{"5 a pending request", with(func(c *Candidate) { c.BeadID = "tevel-req" }), "already has a pending research request"},
		{"6 a Research root names it", with(func(c *Candidate) { c.BeadID = "tevel-root" }), "already has a Research root"},
		{"domain is irrelevant", with(func(c *Candidate) { c.Labels = []string{"needs-spec", "domain:gtnh"} }), ""},
		{"no domain label is needed", with(func(c *Candidate) { c.Labels = []string{"needs-spec"} }), ""},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if got := ResearchVeto(row.c, cfg, domains, taken, pending, roots); got != row.want {
				t.Fatalf("ResearchVeto(%+v) = %q, want %q", row.c, got, row.want)
			}
		})
	}

	// A bead in every set reports the earliest set's reason: run, then
	// request, then root.
	everywhere := set("tevel-r1")
	if got := ResearchVeto(eligible(), cfg, domains, everywhere, everywhere, everywhere); got != "already has a run" {
		t.Errorf("in every set: %q, want %q", got, "already has a run")
	}
	if got := ResearchVeto(eligible(), cfg, domains, nil, everywhere, everywhere); got != "already has a pending research request" {
		t.Errorf("pending and root: %q, want %q", got, "already has a pending research request")
	}
	// Nil sets and domains are empty without refusing an eligible bead.
	if got := ResearchVeto(eligible(), cfg, domains, nil, nil, nil); got != "" {
		t.Errorf("nil sets: %q, want admissible", got)
	}
	if got := ResearchVeto(eligible(), cfg, nil, nil, nil, nil); got != "" {
		t.Errorf("no domains: %q", got)
	}
}

// TestResearchOwnerIsTheFirstSortedMatchingDomain: the owning fleet is the
// first registered domain, in sorted order, the bead's labels match.
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Epics, blocked status and the owning fleet
func TestResearchOwnerIsTheFirstSortedMatchingDomain(t *testing.T) {
	cfg := config.DefaultSelection()
	both := Candidate{BeadID: "tevel-r1", Labels: []string{"domain:rust", "infra", "needs-spec"}}
	for _, domains := range [][]string{{"rust", "infra"}, {"infra", "rust"}} {
		if got := ResearchOwner(both, cfg, domains); got != "infra" {
			t.Errorf("ResearchOwner(%v) = %q, want infra (first in sorted order)", domains, got)
		}
	}
	domains := []string{"rust", "infra"}
	if got := ResearchOwner(both, cfg, []string{"rust", "agentic"}); got != "rust" {
		t.Errorf("ResearchOwner = %q, want rust", got)
	}
	if got := ResearchOwner(Candidate{Labels: []string{"needs-spec"}}, cfg, domains); got != "" {
		t.Errorf("ResearchOwner of an unlabelled bead = %q, want \"\"", got)
	}
	if got := ResearchOwner(Candidate{Labels: []string{"", "needs-spec"}}, cfg, []string{"", " "}); got != "" {
		t.Errorf("ResearchOwner with blank domains = %q, want \"\"", got)
	}
	// The caller's slice is not reordered.
	if domains[0] != "rust" || domains[1] != "infra" {
		t.Errorf("ResearchOwner reordered its argument: %v", domains)
	}
}
