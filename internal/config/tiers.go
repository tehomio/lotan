package config

import (
	"errors"
	"path/filepath"
	"slices"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/tiers"
)

// TierLoadOptions is the tiers.LoadLayered stack for repoRoot: the core and
// committed ladders in the checkout, the user's ~/.shachar/tiers.toml and the
// repository's home-local ~/.shachar/repos/<key>/tiers.toml. It is read-only
// (see ResolveLayout).
func TierLoadOptions(repoRoot string) (tiers.LoadOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return tiers.LoadOptions{}, err
	}
	return tierLoadOptions(layout, repoRoot), nil
}

func tierLoadOptions(layout Layout, repoRoot string) tiers.LoadOptions {
	return tiers.LoadOptions{
		CoreRoot:    repoRoot,
		GlobalDir:   filepath.Join(layout.HomeDir, fspath.AppDirName),
		RepoRoot:    repoRoot,
		RepoHomeDir: layout.RepoDir,
	}
}

// ResolveTopTier returns the configured top tier if the ladder defines it.
// A nil ladder or a ladder without tiers has no top tier.
func ResolveTopTier(t TopTier, l *tiers.Ladder) (string, error) {
	if l == nil || len(l.TierNames()) == 0 {
		return "", nil
	}
	if _, ok := l.Tier(t.Tier); !ok {
		return "", errs.Configf("top_tier.tier %q is not a tier the tier ladder defines (%s, %s)", t.Tier, tiers.DefaultPath, tiers.OverridePath)
	}
	return t.Tier, nil
}

// validateTierRefs refuses the references a loaded Config makes into the
// layered tier ladder of repoRoot (TierLoadOptions): the top tier, every [spawn_budget.tiers] key and every
// usage.auth_keys provider must be one the ladder defines or binds. With no
// tier ladder nothing is checked. authKeysLayer is the path of the layer that
// set usage.auth_keys, "" for the built-in default. Refusals name keys and
// names, never a seconds value.
func validateTierRefs(cfg Config, opts tiers.LoadOptions, authKeysLayer string) error {
	l, err := tiers.LoadLayered(opts)
	if err != nil {
		if errors.Is(err, errs.ErrConfig) {
			return err
		}
		return errs.Configf("%v", err)
	}
	if len(l.TierNames()) == 0 {
		return nil
	}
	if _, err := ResolveTopTier(cfg.TopTier, l); err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.SpawnBudget.Tiers))
	for name := range cfg.SpawnBudget.Tiers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if _, ok := l.Tier(name); !ok {
			return errs.Configf("spawn_budget.tiers.%s: tier %q is not a tier the tier ladder defines", name, name)
		}
	}
	providers := l.Providers()
	for _, p := range cfg.Usage.AuthKeys {
		// An antigravity-gemini pane runs its Pi orchestrator on the anthropic
		// bindings, so anthropic is the provider the ladder must bind.
		if p == events.ProviderAntigravityGemini {
			p = events.ProviderAnthropic
		}
		if !slices.Contains(providers, p) {
			return errs.Configf("%s: usage.auth_keys provider %q is bound by no tier in the tier ladder", layerLabel(authKeysLayer), p)
		}
	}
	return nil
}
