package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/tiers"
)

// Names of the stealth-mode trees: UserAssetsDirName under ~/.shachar holds the
// core payload; the others sit under the repository's home directory
// (Layout.RepoDir).
const (
	UserAssetsDirName = "user-assets"
	RenderedDirName   = "rendered"
	TrackerDirName    = "tracker"
	OpenSpecDirName   = "openspec"
)

// Repository modes ([repo] mode).
const (
	RepoModeAuto      = "auto"
	RepoModeStealth   = "stealth"
	RepoModeCommitted = "committed"
)

// IsStealth resolves [repo] mode for repoRoot: "stealth" is stealth,
// "committed" is not, and "auto" (or blank) is stealth exactly when the
// checkout holds neither a .lotan nor a legacy .shachar core directory
// (fspath.CoreAssetDir).
func IsStealth(mode, repoRoot string) bool {
	switch mode {
	case RepoModeStealth:
		return true
	case RepoModeCommitted:
		return false
	}
	for _, name := range []string{fspath.AppDirName, fspath.LegacyAppDirName} {
		if info, err := os.Stat(filepath.Join(repoRoot, name)); err == nil && info.IsDir() {
			return false
		}
	}
	return true
}

// UserAssetsDir is user-assets under the private root of the canonical home
// (fspath.PrivateRootUnder: ~/.lotan, or the legacy ~/.shachar), the core
// root of every stealth repository.
func UserAssetsDir(home string) string {
	root, _ := fspath.PrivateRootUnder(home)
	return filepath.Join(root, UserAssetsDirName)
}

// TierLoadOptions is the tiers.LoadLayered stack for repoRoot under mode ([repo]
// mode): the core ladder (in the checkout, or <private root>/user-assets when
// the mode resolves to stealth), the user's <private root>/tiers.toml, the
// committed override in the checkout and the repository's home-local
// <private root>/repos/<key>/tiers.toml (private root: ~/.lotan, or the
// legacy ~/.shachar). It is read-only (see ResolveLayout).
func TierLoadOptions(repoRoot, mode string) (tiers.LoadOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return tiers.LoadOptions{}, err
	}
	return tierLoadOptions(layout, repoRoot, mode), nil
}

// Explicit stealth ([repo] mode = "stealth") skips the checkout entirely: no
// committed .agents/tiers.toml and no .agents/overlay/ (RepoRoot is blank),
// while the user's and the repository's home-local layers still load.
func tierLoadOptions(layout Layout, repoRoot, mode string) tiers.LoadOptions {
	core, repo := repoRoot, repoRoot
	if IsStealth(mode, repoRoot) {
		core = filepath.Join(layout.GlobalDir(), UserAssetsDirName)
	}
	if mode == RepoModeStealth {
		repo = ""
	}
	return tiers.LoadOptions{
		CoreRoot:    core,
		GlobalDir:   layout.GlobalDir(),
		RepoRoot:    repo,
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
		if !slices.Contains(providers, p) {
			return errs.Configf("%s: usage.auth_keys provider %q is bound by no tier in the tier ladder", layerLabel(authKeysLayer), p)
		}
	}
	return nil
}
