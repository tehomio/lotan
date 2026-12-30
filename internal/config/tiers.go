package config

import (
	"errors"
	"slices"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/tiers"
)

// Names of the per-repository trees under Layout.RepoDir.
const (
	RenderedDirName = "rendered"
	TrackerDirName  = "tracker"
	OpenSpecDirName = "openspec"
)

// TierLoadOptions is the tiers.LoadLayered stack for repoRoot: the core ladder
// (the checkout when Layout.LotanSource, else Layout.UserCoreRoot), the
// user-global Layout.UserLayerDir/tiers.toml, the committed override in the
// checkout and the per-repository user Layout.RepoLayerDir/tiers.toml. It is
// read-only (see ResolveLayout).
func TierLoadOptions(repoRoot string) (tiers.LoadOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return tiers.LoadOptions{}, err
	}
	return tierLoadOptions(layout, repoRoot), nil
}

func tierLoadOptions(layout Layout, repoRoot string) tiers.LoadOptions {
	core := layout.UserCoreRoot
	if IsLotanSource(layout) {
		core = layout.RepoRoot
	}
	return tiers.LoadOptions{
		CoreRoot:    core,
		GlobalDir:   layout.UserLayerDir,
		RepoRoot:    repoRoot,
		RepoHomeDir: layout.RepoLayerDir,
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
		if family, ok := agyProviderFamily(p); ok {
			if err := validateAgyFamily(l, p, family, authKeysLayer); err != nil {
				return err
			}
			continue
		}
		if !slices.Contains(providers, p) {
			return errs.Configf("%s: usage.auth_keys provider %q is bound by no tier in the tier ladder", layerLabel(authKeysLayer), p)
		}
	}
	return nil
}

// agyProviderFamily is the agy-tiers.toml family an agy provider serves.
func agyProviderFamily(provider string) (string, bool) {
	switch provider {
	case events.ProviderAgyGemini:
		return "gemini", true
	case events.ProviderAgyClaude:
		return "claude", true
	}
	return "", false
}

// validateAgyFamily refuses an agy provider whose family the layered
// agy-tiers.toml ladder does not define (or when that ladder is invalid).
func validateAgyFamily(l *tiers.Ladder, provider, family, authKeysLayer string) error {
	if err := l.ValidateAgy(); err != nil {
		if errors.Is(err, errs.ErrConfig) {
			return err
		}
		return errs.Configf("%v", err)
	}
	if !slices.Contains(l.AgyFamilies(), family) {
		return errs.Configf("%s: usage.auth_keys provider %q needs the %q family, which no layer of agy-tiers.toml defines", layerLabel(authKeysLayer), provider, family)
	}
	return nil
}
