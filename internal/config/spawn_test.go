package config

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Per-tier spawn budget
func TestSpawnBudgetForTier(t *testing.T) {
	b := SpawnBudget{
		DefaultSeconds: 10, FrontierSeconds: 20,
		Personas: map[string]float64{"x": 5},
		Tiers:    map[string]float64{"frontier": 30, "efficient": 3},
	}
	for _, c := range []struct {
		name          string
		persona, tier string
		frontier      bool
		want          float64
	}{
		{"persona beats tier", "x", "frontier", true, 5},
		{"tier beats frontier rule", "y", "frontier", true, 30},
		{"tier beats default rule", "y", "efficient", false, 3},
		{"tier with no entry, frontier", "y", "capable", true, 20},
		{"tier with no entry", "y", "capable", false, 10},
		{"no tier, frontier", "y", "", true, 20},
		{"no tier", "y", "", false, 10},
	} {
		if got := b.ForTier(c.persona, c.tier, c.frontier); got != c.want {
			t.Errorf("%s: ForTier(%q,%q,%v)=%v want %v", c.name, c.persona, c.tier, c.frontier, got, c.want)
		}
	}
	if got := (SpawnBudget{DefaultSeconds: 10}).ForTier("y", "frontier", false); got != 10 {
		t.Errorf("nil Tiers: ForTier = %v, want 10", got)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Top tier pointer
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Per-tier spawn budget
func TestSpawnBudgetAndTopTierConfig(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := Load(newRepo(t), "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cfg.SpawnBudget, DefaultSpawnBudget()) || cfg.TopTier != (TopTier{Tier: "frontier"}) {
			t.Fatalf("got %#v %#v", cfg.SpawnBudget, cfg.TopTier)
		}
		if d := DefaultSpawnBudget(); d.DefaultSeconds != 3600 || d.FrontierSeconds != 5400 || d.Personas == nil {
			t.Fatalf("defaults %#v", d)
		}
		if d := DefaultSpawnBudget(); d.Tiers == nil || len(d.Tiers) != 0 {
			t.Fatalf("default Tiers = %#v, want an empty map", d.Tiers)
		}

	})
	t.Run("tier key in a layer", func(t *testing.T) {
		cfg, _, err := loadLayer(t, LocalConfigRelPath, "[top_tier]\ntier = \"capable\"\n[spawn_budget.tiers]\ncapable = 9\n")
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TopTier.Tier != "capable" || !cfg.TopTier.TierSet {
			t.Fatalf("TopTier = %#v", cfg.TopTier)
		}
		if !reflect.DeepEqual(cfg.SpawnBudget.Tiers, map[string]float64{"capable": 9}) {
			t.Fatalf("Tiers = %v", cfg.SpawnBudget.Tiers)
		}
	})
	t.Run("layer values", func(t *testing.T) {
		body := "[spawn_budget]\ndefault_seconds = 100\nfrontier_seconds = 200.5\n[spawn_budget.personas]\nmid-engineer = 7\n[top_tier]\nfrontier_persona = \"architect\"\n"
		cfg, _, err := loadLayer(t, LocalConfigRelPath, body)
		if err != nil {
			t.Fatal(err)
		}
		want := SpawnBudget{DefaultSeconds: 100, FrontierSeconds: 200.5, Personas: map[string]float64{"mid-engineer": 7}, Tiers: map[string]float64{}}
		if !reflect.DeepEqual(cfg.SpawnBudget, want) {
			t.Fatalf("got %#v %#v", cfg.SpawnBudget, cfg.TopTier)
		}
		if cfg.TopTier.TierSet || cfg.TopTier.Tier != "frontier" {
			t.Fatalf("set flags %#v", cfg.TopTier)
		}
	})
	t.Run("refusals", func(t *testing.T) {
		for name, c := range map[string]struct{ body, want string }{
			"zero default":   {"[spawn_budget]\ndefault_seconds = 0\n", "spawn_budget.default_seconds"},
			"neg frontier":   {"[spawn_budget]\nfrontier_seconds = -1\n", "spawn_budget.frontier_seconds"},
			"nan default":    {"[spawn_budget]\ndefault_seconds = nan\n", "spawn_budget.default_seconds"},
			"inf frontier":   {"[spawn_budget]\nfrontier_seconds = inf\n", "spawn_budget.frontier_seconds"},
			"bad key":        {"[spawn_budget.personas]\n\"Bad_Name\" = 1\n", "spawn_budget.personas key"},
			"zero persona":   {"[spawn_budget.personas]\nx = 0\n", "spawn_budget.personas.x"},
			"bad tier key":   {"[spawn_budget.tiers]\n\"Bad_Name\" = 1\n", "spawn_budget.tiers key"},
			"zero tier":      {"[spawn_budget.tiers]\nfrontier = 0\n", "spawn_budget.tiers.frontier"},
			"neg tier":       {"[spawn_budget.tiers]\nfrontier = -3\n", "spawn_budget.tiers.frontier"},
			"bad top tier":   {"[top_tier]\ntier = \"-x\"\n", "top_tier.tier must match"},
			"unknown key":    {"[spawn_budget]\nbogus = 1\n", "unknown key"},
			"unknown tt key": {"[top_tier]\nbogus = 1\n", "unknown key"},
		} {
			t.Run(name, func(t *testing.T) {
				_, _, err := loadLayer(t, LocalConfigRelPath, c.body)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("err = %v, want %q", err, c.want)
				}
			})
		}
	})
	t.Run("validate direct", func(t *testing.T) {
		if _, err := validateSpawnBudget(SpawnBudget{DefaultSeconds: math.NaN(), FrontierSeconds: 1}); err == nil {
			t.Fatal("NaN accepted")
		}
		if _, err := validateSpawnBudget(SpawnBudget{DefaultSeconds: 1, FrontierSeconds: 1, Tiers: map[string]float64{"t": math.Inf(1)}}); err == nil {
			t.Fatal("infinite tier budget accepted")
		}
		got, err := validateSpawnBudget(SpawnBudget{DefaultSeconds: 1, FrontierSeconds: 1})
		if err != nil || got.Tiers == nil || got.Personas == nil {
			t.Fatalf("nil maps not normalised: %#v, %v", got, err)
		}
		top, err := validateTopTier(TopTier{Tier: "t", TierSet: true})
		if err != nil || !top.TierSet {
			t.Fatalf("validateTopTier dropped the set flags: %#v, %v", top, err)
		}
	})
}
