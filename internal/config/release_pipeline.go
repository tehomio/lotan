package config

import (
	"math"

	"github.com/tehomio/lotan/internal/errs"
)

// ReleasePipeline holds local-only CLI defaults for the agentic release
// pipeline ([release_pipeline] in ~/.lotan/config.toml or
// ~/.lotan/repos/<key>/config.toml). Excluded from committableKeys so
// committed .agents/lotan.toml cannot declare it.
type ReleasePipeline struct {
	GoldenModel      string  `toml:"golden_model"`
	GoldenTier       string  `toml:"golden_tier"`
	GoldenMaxCostUSD float64 `toml:"golden_max_cost_usd"`
	RCSandboxImage   string  `toml:"rc_sandbox_image"`
	HubRepoID        string  `toml:"hub_repo_id"`
}

// DefaultReleasePipeline returns the default local-only [release_pipeline] config.
func DefaultReleasePipeline() ReleasePipeline {
	return ReleasePipeline{}
}

func validateReleasePipeline(rp ReleasePipeline) error {
	if rp.GoldenTier != "" && rp.GoldenTier != "A" && rp.GoldenTier != "B" {
		return errs.Configf("release_pipeline.golden_tier %q must be \"A\" or \"B\"", rp.GoldenTier)
	}
	if rp.GoldenMaxCostUSD != 0 {
		if math.IsNaN(rp.GoldenMaxCostUSD) || math.IsInf(rp.GoldenMaxCostUSD, 0) || rp.GoldenMaxCostUSD <= 0 || rp.GoldenMaxCostUSD > 25.0 {
			return errs.Configf("release_pipeline.golden_max_cost_usd must be finite, > 0, and <= 25.0")
		}
	}
	return nil
}
