// Frontier membership by resolved tier (frontier.go: tierOf), the per-tier
// spawn budget (spawnBudgetFor, minSpawnBudgetSeconds) and the tier a pane
// carries on run.spawned (spawnpane.go: paneBudget.Tier, journalTierInto).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	// tierAdapter names the persona set: every persona is tiered by tierLadder,
	// each with the legacy binding tiers.Load reads.
	tierAdapter = `
[persona.pi.top-one]
model = "anthropic/top-model"
effort = "high"

[persona.pi.cap-one]
model = "anthropic/cap-model"
effort = "medium"

[persona.pi.cap-two]
model = "anthropic/cap-model"
effort = "medium"

[persona.pi.build-orchestrator]
model = "anthropic/orch-model"
effort = "medium"
`
	// tierLadder assigns top-one to frontier, cap-one, cap-two and the
	// orchestrator persona to capable: the persona set is fully tiered.
	tierLadder = `
default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "f-model"
effort = "high"

[tiers.capable.anthropic]
model = "c-model"
effort = "medium"

[personas.top-one]
tier = "frontier"

[personas.cap-one]
tier = "capable"

[personas.cap-two]
tier = "capable"

[personas.build-orchestrator]
tier = "capable"
`
)

func writeTierFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeTierLadder writes the persona set and the ladder under root.
func writeTierLadder(t *testing.T, root string) {
	t.Helper()
	writeTierFile(t, root, tiers.AdapterPath, tierAdapter)
	writeTierFile(t, root, tiers.DefaultPath, tierLadder)
}

// tierScheduler is a bare scheduler over a TempDir holding the tier ladder,
// with top tier "frontier" set explicitly.
func tierScheduler(t *testing.T) *Scheduler {
	t.Helper()
	s := &Scheduler{}
	s.Config.RepoRoot = t.TempDir()
	writeTierLadder(t, s.Config.RepoRoot)
	s.Config.TopTier = config.TopTier{Tier: "frontier", TierSet: true}
	s.Config.SpawnBudget = config.SpawnBudget{
		DefaultSeconds: 10, FrontierSeconds: 20,
		Personas: map[string]float64{}, Tiers: map[string]float64{},
	}
	return s
}

func TestTierOfMembershipFollowsResolvedTier(t *testing.T) {
	s := tierScheduler(t)
	for persona, want := range map[string]personaTier{
		"top-one": {Tier: "frontier", Frontier: true},
		"cap-one": {Tier: "capable", Frontier: false},
		"cap-two": {Tier: "capable", Frontier: false},
	} {
		got, err := s.tierOf(persona)
		if err != nil || got != want {
			t.Errorf("tierOf(%q) = %+v, %v; want %+v", persona, got, err, want)
		}
	}
}

func TestTierOfConfiguredTopTierMovesMembership(t *testing.T) {
	s := tierScheduler(t)
	s.Config.TopTier = config.TopTier{Tier: "capable", TierSet: true}
	for persona, want := range map[string]personaTier{
		"top-one": {Tier: "frontier", Frontier: false},
		"cap-one": {Tier: "capable", Frontier: true},
	} {
		got, err := s.tierOf(persona)
		if err != nil || got != want {
			t.Errorf("tierOf(%q) = %+v, %v; want %+v", persona, got, err, want)
		}
	}
}

// Two personas bound to the same model are told apart by tier alone: only the
// one assigned the top tier is frontier.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Frontier membership by resolved tier
func TestTierOfSameModelDifferentTier(t *testing.T) {
	s := tierScheduler(t)
	writeTierFile(t, s.Config.RepoRoot, tiers.DefaultPath, `
default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "same-model"
effort = "high"

[tiers.capable.anthropic]
model = "same-model"
effort = "medium"

[personas.top-one]
tier = "frontier"

[personas.cap-one]
tier = "capable"

[personas.cap-two]
tier = "capable"

[personas.build-orchestrator]
tier = "capable"
`)
	for persona, want := range map[string]personaTier{
		"top-one": {Tier: "frontier", Frontier: true},
		"cap-one": {Tier: "capable", Frontier: false},
	} {
		got, err := s.tierOf(persona)
		if err != nil || got != want {
			t.Errorf("tierOf(%q) = %+v, %v; want %+v", persona, got, err, want)
		}
	}
}

func TestTierOfRefusals(t *testing.T) {
	t.Run("top tier the ladder does not define", func(t *testing.T) {
		s := tierScheduler(t)
		s.Config.TopTier = config.TopTier{Tier: "nonexistent", TierSet: true}
		got, err := s.tierOf("top-one")
		if err == nil || got != (personaTier{}) {
			t.Errorf("tierOf = %+v, %v; want zero value and an error", got, err)
		}
	})
	t.Run("persona outside the persona set", func(t *testing.T) {
		s := tierScheduler(t)
		got, err := s.tierOf("not-in-the-persona-set")
		if err == nil || got != (personaTier{}) {
			t.Errorf("tierOf = %+v, %v; want zero value and an error", got, err)
		}
	})
	t.Run("malformed ladder", func(t *testing.T) {
		s := tierScheduler(t)
		writeTierFile(t, s.Config.RepoRoot, tiers.DefaultPath, "this is = not [valid")
		got, err := s.tierOf("top-one")
		if err == nil || got != (personaTier{}) {
			t.Errorf("tierOf = %+v, %v; want zero value and an error", got, err)
		}
	})
}

func TestSpawnBudgetForResolution(t *testing.T) {
	for _, tc := range []struct {
		name     string
		persona  string
		personas map[string]float64
		tiers    map[string]float64
		want     float64
		wantTier string
	}{
		{"frontier tier, no entries", "top-one", nil, nil, 20, "frontier"},
		{"non-frontier tier, no entries", "cap-one", nil, nil, 10, "capable"},
		{"tier entry beats the default rule", "cap-one", nil, map[string]float64{"capable": 33}, 33, "capable"},
		{"tier entry beats frontier_seconds", "top-one", nil, map[string]float64{"frontier": 44}, 44, "frontier"},
		{"persona entry beats tier entry", "cap-one", map[string]float64{"cap-one": 7}, map[string]float64{"capable": 33}, 7, "capable"},
		{"sibling persona entry does not apply", "cap-two", map[string]float64{"cap-one": 7}, map[string]float64{"capable": 33}, 33, "capable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tierScheduler(t)
			for k, v := range tc.personas {
				s.Config.SpawnBudget.Personas[k] = v
			}
			for k, v := range tc.tiers {
				s.Config.SpawnBudget.Tiers[k] = v
			}
			got, tier, err := s.spawnBudgetFor(tc.persona)
			if err != nil || got != tc.want || tier != tc.wantTier {
				t.Errorf("spawnBudgetFor(%q) = %v, %q, %v; want %v, %q", tc.persona, got, tier, err, tc.want, tc.wantTier)
			}
		})
	}
}

// A tier that cannot be resolved still yields the persona's override or the
// default seconds, with no tier, and the error for the caller to journal.
func TestSpawnBudgetForTierErrorFallsBackToDefault(t *testing.T) {
	s := tierScheduler(t)
	s.Config.TopTier = config.TopTier{Tier: "nonexistent", TierSet: true}
	s.Config.SpawnBudget.Tiers["capable"] = 33
	got, tier, err := s.spawnBudgetFor("cap-one")
	if err == nil || got != 10 || tier != "" {
		t.Errorf("spawnBudgetFor = %v, %q, %v; want 10, no tier and an error", got, tier, err)
	}
	s.Config.SpawnBudget.Personas["cap-one"] = 7
	got, tier, err = s.spawnBudgetFor("cap-one")
	if err == nil || got != 7 || tier != "" {
		t.Errorf("spawnBudgetFor = %v, %q, %v; want 7, no tier and an error", got, tier, err)
	}
}

// A persona the ladder does not carry has no tier and is never frontier: the
// budget is its override or the default seconds, whatever the tier entries say.
func TestSpawnBudgetForPersonaOutsideLadder(t *testing.T) {
	s := tierScheduler(t)
	s.Config.SpawnBudget.Tiers["capable"] = 33
	s.Config.SpawnBudget.Tiers["frontier"] = 44
	got, tier, err := s.spawnBudgetFor("not-in-the-persona-set")
	if err == nil || got != 10 || tier != "" {
		t.Errorf("spawnBudgetFor = %v, %q, %v; want 10, no tier and an error", got, tier, err)
	}
}

func TestMinSpawnBudgetSecondsCoversTierBudgets(t *testing.T) {
	s := tierScheduler(t)
	s.Config.SpawnBudget.DefaultSeconds = 100
	s.Config.SpawnBudget.FrontierSeconds = 200
	if got := s.minSpawnBudgetSeconds(); got != 100 {
		t.Fatalf("minSpawnBudgetSeconds with no entries = %d, want 100", got)
	}
	s.Config.SpawnBudget.Personas["cap-one"] = 80
	s.Config.SpawnBudget.Tiers["capable"] = 30.9
	s.Config.SpawnBudget.Tiers["frontier"] = 500
	if got := s.minSpawnBudgetSeconds(); got != 30 {
		t.Errorf("minSpawnBudgetSeconds = %d, want 30 (the lowest tier budget, floored)", got)
	}
}

func TestPaneBudgetJournalTierInto(t *testing.T) {
	data := map[string]any{}
	paneBudget{Persona: "p", Seconds: 5}.journalTierInto(data)
	if _, has := data[events.RunSpawnedTierKey]; has {
		t.Errorf("a pane with no tier journaled %v", data)
	}
	paneBudget{Persona: "p", Seconds: 5, Tier: "capable"}.journalTierInto(data)
	if got := data[events.RunSpawnedTierKey]; got != "capable" {
		t.Errorf("tier = %v, want capable", got)
	}
	if len(data) != 1 {
		t.Errorf("journalTierInto wrote more than the tier: %v", data)
	}
	paneBudget{Persona: "p", Seconds: 5, Tier: "capable"}.journalInto(data)
	if _, has := data[spawnBudgetSecondsKey]; !has || len(data) != 3 {
		t.Errorf("journalInto no longer writes the budget keys alone: %v", data)
	}
}

func TestResolvePaneBudgetCarriesTier(t *testing.T) {
	w := budgetWorld(t, budgetSettings, nil)
	w.S.Config.SpawnBudget.Tiers = map[string]float64{"capable": 55}

	got := w.S.resolvePaneBudget("tevel-r1", events.WorkflowBuild, "cap-one", &TickReport{})
	if want := (paneBudget{Persona: "cap-one", Seconds: 55, Tier: "capable"}); got != want {
		t.Errorf("resolvePaneBudget(cap-one) = %+v, want %+v", got, want)
	}
	// Research and persona-less panes carry no tier.
	got = w.S.resolvePaneBudget("tevel-r1", events.WorkflowResearch, "cap-one", &TickReport{})
	if want := (paneBudget{Seconds: 7777}); got != want {
		t.Errorf("resolvePaneBudget(research) = %+v, want %+v", got, want)
	}
	got = w.S.resolvePaneBudget("tevel-r1", events.WorkflowBuild, "", &TickReport{})
	if want := (paneBudget{Seconds: 1234}); got != want {
		t.Errorf("resolvePaneBudget(no persona) = %+v, want %+v", got, want)
	}
}

// tierWorld is a budget world whose orchestrator persona (build-orchestrator)
// is in the capable tier, with a 55s capable budget.
func tierWorld(t *testing.T) *world {
	t.Helper()
	w := budgetWorld(t, budgetSettings, nil)
	w.S.Config.SpawnBudget.Tiers = map[string]float64{"capable": 55}
	return w
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Spawned pane journals its tier
func TestRunSpawnedCarriesTierAndTierBudget(t *testing.T) {
	w := tierWorld(t)
	w.tickOne()

	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "55" {
		t.Errorf("spawn-budget flag = %q, %v, want 55 (the capable tier's budget)", got, ok)
	}
	data := w.spawnedData()
	if got := data[events.RunSpawnedTierKey]; got != "capable" {
		t.Errorf("run.spawned %s = %v, want capable: %v", events.RunSpawnedTierKey, got, data)
	}
	if seconds, persona := journaledBudget(t, data); seconds != json.Number("55") || persona != orchestratorTestPersona {
		t.Errorf("run.spawned budget = %v, %q; want 55 and %s", seconds, persona, orchestratorTestPersona)
	}
}

// A tier ladder layer that cannot be parsed at spawn does not stop the pane: it
// spawns with the non-frontier budget, one spawn-budget note names the run and
// the persona, and run.spawned carries no tier.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Frontier membership when the ladder cannot be read
func TestRunSpawnedMalformedLadderSpawnsWithoutTier(t *testing.T) {
	w := tierWorld(t)
	writeTierFile(t, w.S.Config.RepoRoot, tiers.DefaultPath, "this is = not [valid")
	w.tickOne()

	if len(w.Zellij.Spawns) != 1 {
		t.Fatalf("spawns = %d, want the one pane", len(w.Zellij.Spawns))
	}
	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "1234" {
		t.Errorf("spawn-budget flag = %q, %v, want 1234 (the non-frontier budget)", got, ok)
	}
	data := w.spawnedData()
	if _, has := data[events.RunSpawnedTierKey]; has {
		t.Errorf("run.spawned carries %s with an unreadable ladder: %v", events.RunSpawnedTierKey, data)
	}
	if seconds, persona := journaledBudget(t, data); seconds != json.Number("1234") || persona != orchestratorTestPersona {
		t.Errorf("run.spawned budget = %v, %q; want 1234 and %s", seconds, persona, orchestratorTestPersona)
	}
	notes := budgetNotes(w)
	if len(notes) != 1 {
		t.Fatalf("spawn budget notes = %+v, want exactly one", notes)
	}
	if notes[0].Data["run"] != paneModelBead {
		t.Errorf("note run = %v, want %s", notes[0].Data["run"], paneModelBead)
	}
	if msg, _ := notes[0].Data["message"].(string); !strings.Contains(msg, `persona "`+orchestratorTestPersona+`"`) {
		t.Errorf("note message = %q, want it to name persona %q", msg, orchestratorTestPersona)
	}
}

// run.revived re-hands the tier's budget but never carries the tier.
func TestRunRevivedCarriesNoTier(t *testing.T) {
	w := tierWorld(t)
	w.tickOne()
	w.Beads.ReadyBeads = nil
	w.Zellij.RemovePane(paneOrEmpty(w.run(paneModelBead).PaneID))
	if report := w.tick(); !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}
	if got, ok := budgetFlag(w.lastSpawnArgv()); !ok || got != "55" {
		t.Errorf("revived spawn-budget flag = %q, %v, want 55", got, ok)
	}
	var revived map[string]any
	for _, ev := range w.journal(paneModelBead) {
		if ev.Event == events.RunRevived {
			revived = ev.Data
		}
	}
	if revived == nil {
		t.Fatal("no run.revived event")
	}
	if _, has := revived[events.RunSpawnedTierKey]; has {
		t.Errorf("run.revived carries %s: %v", events.RunSpawnedTierKey, revived)
	}
}
