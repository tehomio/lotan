package lifecycleconfig

import (
	"fmt"
	"math"
)

const (
	defaultReleasePipelineArchetype    = "versioned-artifact"
	defaultDeterministicTimeoutMinutes = 20
	defaultAgenticTimeoutMinutes       = 15
	defaultMaxRCCycles                 = 2
	defaultGoldenDatasetDir            = ".agents/benchmarks/release-regression"
	defaultTierATimeoutMinutes         = 5
	defaultTierBMaxTasks               = 8
	defaultTierBMaxCostUSD             = 5.0
)

var releasePipelineArchetypes = []string{
	"versioned-artifact",
	"staged-monorepo",
	"continuous-gitops",
}

// ReleasePipelineRiskPaths holds data-only path prefixes, tokens, and file
// lists used to classify release risk without executing repo-supplied commands.
type ReleasePipelineRiskPaths struct {
	SoloPrefixes   Point[[]string] `json:"solo_prefixes"`
	SoloTokens     Point[[]string] `json:"solo_tokens"`
	MigrationFiles Point[[]string] `json:"migration_files"`
	ProtoFiles     Point[[]string] `json:"proto_files"`
}

// ReleasePipeline is the resolved [release.pipeline] data-only lifecycle
// contract. It carries only patterns, archetypes, and bounded numeric caps.
type ReleasePipeline struct {
	Archetype                   Point[string]            `json:"archetype"`
	DeterministicTimeoutMinutes Point[int]               `json:"deterministic_timeout_minutes"`
	AgenticTimeoutMinutes       Point[int]               `json:"agentic_timeout_minutes"`
	MaxRCCycles                 Point[int]               `json:"max_rc_cycles"`
	StagingRequiredFor          Point[[]string]          `json:"staging_required_for"`
	GoldenDatasetDir            Point[string]            `json:"golden_dataset_dir"`
	TierATimeoutMinutes         Point[int]               `json:"tier_a_timeout_minutes"`
	TierBMaxTasks               Point[int]               `json:"tier_b_max_tasks"`
	TierBMaxCostUSD             Point[float64]           `json:"tier_b_max_cost_usd"`
	RiskPaths                   ReleasePipelineRiskPaths `json:"risk_paths"`
}

// StagingRequired returns the staging_required_for list a repository or user
// layer set, for releaseplan.Candidate.StagingRequiredFor. It returns nil
// when no layer above Core set the key (an unset Source counts as Core, so a
// zero-value struct fails safe to the default): the Core value, even the empty list
// in the core declaration, only means "omitted" and selects the built-in
// default triggers. A non-nil empty list is an explicit staging_required_for
// = [] and turns the staging gate off.
func (p ReleasePipeline) StagingRequired() []string {
	if p.StagingRequiredFor.Source == Core || p.StagingRequiredFor.Source == "" {
		return nil
	}
	return append([]string{}, p.StagingRequiredFor.Value...)
}

var releasePipelineRule = object(map[string]rule{
	"archetype":                     oneOf(releasePipelineArchetypes...),
	"deterministic_timeout_minutes": intRange(1, 20),
	"agentic_timeout_minutes":       intRange(1, 15),
	"max_rc_cycles":                 intRange(1, 2),
	"staging_required_for":          list(nonEmptyString),
	"golden_dataset_dir":            safeRelPath,
	"tier_a_timeout_minutes":        intRange(1, 5),
	"tier_b_max_tasks":              intRange(1, 8),
	"tier_b_max_cost_usd":           finitePositiveFloat(25.0),
	"risk_paths": object(map[string]rule{
		"solo_prefixes":   list(safeRelPath),
		"solo_tokens":     list(nonEmptyString),
		"migration_files": list(safeRelPath),
		"proto_files":     list(safeRelPath),
	}),
})

func safeRelPath(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	raw := text(value)
	if hasControl(raw, false) {
		return fmt.Errorf("%s: control characters are not allowed", where)
	}
	if !validPrefix(raw) {
		return fmt.Errorf("%s: must be a non-empty relative path without a leading /, backslash, .. or drive", where)
	}
	return nil
}

func finitePositiveFloat(max float64) rule {
	return func(value any, where string) error {
		v, ok := number(value)
		if !ok {
			return fmt.Errorf("%s: must be a number", where)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > max {
			return fmt.Errorf("%s: must be finite, > 0, and <= %g", where, max)
		}
		return nil
	}
}

func number(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
}

func resolveReleasePipeline(layers []layer) ReleasePipeline {
	rp := ReleasePipeline{
		Archetype:                   Point[string]{defaultReleasePipelineArchetype, Core},
		DeterministicTimeoutMinutes: Point[int]{defaultDeterministicTimeoutMinutes, Core},
		AgenticTimeoutMinutes:       Point[int]{defaultAgenticTimeoutMinutes, Core},
		MaxRCCycles:                 Point[int]{defaultMaxRCCycles, Core},
		StagingRequiredFor:          Point[[]string]{[]string{}, Core},
		GoldenDatasetDir:            Point[string]{defaultGoldenDatasetDir, Core},
		TierATimeoutMinutes:         Point[int]{defaultTierATimeoutMinutes, Core},
		TierBMaxTasks:               Point[int]{defaultTierBMaxTasks, Core},
		TierBMaxCostUSD:             Point[float64]{defaultTierBMaxCostUSD, Core},
		RiskPaths: ReleasePipelineRiskPaths{
			SoloPrefixes:   Point[[]string]{[]string{}, Core},
			SoloTokens:     Point[[]string]{[]string{}, Core},
			MigrationFiles: Point[[]string]{[]string{}, Core},
			ProtoFiles:     Point[[]string]{[]string{}, Core},
		},
	}
	for _, l := range layers {
		t := l.table.child("release").child("pipeline")
		if len(t) == 0 {
			continue
		}
		if v, ok := t["archetype"]; ok {
			rp.Archetype = Point[string]{text(v), l.source}
		}
		if v, ok := t["deterministic_timeout_minutes"]; ok {
			rp.DeterministicTimeoutMinutes = Point[int]{integer(v), l.source}
		}
		if v, ok := t["agentic_timeout_minutes"]; ok {
			rp.AgenticTimeoutMinutes = Point[int]{integer(v), l.source}
		}
		if v, ok := t["max_rc_cycles"]; ok {
			rp.MaxRCCycles = Point[int]{integer(v), l.source}
		}
		if v, ok := t["staging_required_for"]; ok {
			rp.StagingRequiredFor = Point[[]string]{texts(v), l.source}
		}
		if v, ok := t["golden_dataset_dir"]; ok {
			rp.GoldenDatasetDir = Point[string]{text(v), l.source}
		}
		if v, ok := t["tier_a_timeout_minutes"]; ok {
			rp.TierATimeoutMinutes = Point[int]{integer(v), l.source}
		}
		if v, ok := t["tier_b_max_tasks"]; ok {
			rp.TierBMaxTasks = Point[int]{integer(v), l.source}
		}
		if v, ok := t["tier_b_max_cost_usd"]; ok {
			n, _ := number(v)
			rp.TierBMaxCostUSD = Point[float64]{n, l.source}
		}
		if paths := t.child("risk_paths"); len(paths) > 0 {
			if v, ok := paths["solo_prefixes"]; ok {
				rp.RiskPaths.SoloPrefixes = Point[[]string]{texts(v), l.source}
			}
			if v, ok := paths["solo_tokens"]; ok {
				rp.RiskPaths.SoloTokens = Point[[]string]{texts(v), l.source}
			}
			if v, ok := paths["migration_files"]; ok {
				rp.RiskPaths.MigrationFiles = Point[[]string]{texts(v), l.source}
			}
			if v, ok := paths["proto_files"]; ok {
				rp.RiskPaths.ProtoFiles = Point[[]string]{texts(v), l.source}
			}
		}
	}
	return rp
}

// ResolveReleasePipelineLayered resolves only the [release.pipeline] contract
// across Core -> Global -> Repo -> HomeLocal. When CoreRoot holds the
// materialized core declaration it validates all layers; otherwise it falls
// back to built-in defaults while still honoring and validating the remaining
// present layers (failing closed on any unreadable or invalid layer).
func ResolveReleasePipelineLayered(opts ResolveOptions) (ReleasePipeline, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	core, _, err := readTable(opts.CoreRoot, coreFile)
	if err != nil {
		return ReleasePipeline{}, err
	}
	if core != nil {
		layers, err := readLayers(opts)
		if err != nil {
			return ReleasePipeline{}, err
		}
		return resolveReleasePipeline(layers), nil
	}
	layers, err := readOptionalLayers(opts)
	if err != nil {
		return ReleasePipeline{}, err
	}
	return resolveReleasePipeline(layers), nil
}
