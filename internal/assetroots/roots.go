// Package assetroots resolves where one repository's Lotan assets live. The
// Lotan source checkout (config.IsLotanSource) keeps every asset in the
// checkout; every other repository is a consumer whose core assets, rendered
// adapters and user layers live under the user's private root (~/.lotan), so
// its checkout needs no Lotan file at all. The core asset directory is .lotan/.
//
// Consumer layout (<root> is the private root, ~/.lotan):
//
//	<root>/user-assets/             core payload (.lotan/)
//	<home>/.beads/formulas/         bd's user formula search path
//	<root>/repos/<hash>/rendered/   rendered adapters and .pi/settings.json
//	<root>/repos/<hash>/tracker/    the externalized bd workspace (.beads/), once init created it
//	<root>/overlay/                 the user layer; <root>/overlay/repos/<key>/ the repository's
//	<checkout>/openspec/            OpenSpec changes and specs
//
// Resolution is read-only: it stats, never creates.
package assetroots

import (
	"path/filepath"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/tiers"
)

// Worker environment variables a consumer worker is given.
const (
	EnvBeadsDir     = "BEADS_DIR"
	EnvTrackerDir   = "LOTAN_TRACKER_DIR"
	EnvAssetsRoot   = "LOTAN_ASSETS_ROOT"
	EnvRenderedRoot = "LOTAN_RENDERED_ROOT"
	EnvOpenSpecRoot = "LOTAN_OPENSPEC_ROOT"
	// EnvStealth is no longer exported to a worker (WorkerEnv); `lotan tiers
	// resolve` still honors an inherited value until retire-repo-mode.
	EnvStealth = "LOTAN_STEALTH"
)

// Roots names every asset location of one repository. In the Lotan source
// checkout every root but the user layer and home dirs is the checkout itself.
type Roots struct {
	// Stealth is true for a consumer repository: its core and rendered assets
	// live outside the checkout. retire-repo-mode renames it to a scope.
	Stealth bool
	// SkipRepoLayer leaves the checkout's committed layers (.agents/tiers.toml,
	// ...) out. A consumer reads them; only an explicit [repo] mode =
	// "stealth" skips them, as config.LifecycleOptions and
	// config.TierLoadOptions do, until retire-repo-mode removes the mode.
	SkipRepoLayer bool
	RepoRoot      string // the checkout
	CoreRoot      string // RepoRoot (source) or Layout.UserCoreRoot (consumer)
	FormulasDir   string // <RepoRoot>/.beads/formulas (source) or Layout.FormulasDir (consumer)
	GlobalDir     string // the private root: ~/.lotan
	RepoHomeDir   string // the repository's runtime home: <private root>/repos/<hash>
	RenderedRoot  string // RepoRoot (source) or <RepoHomeDir>/rendered (consumer)
	TrackerDir    string // config.TrackerDir: the checkout, or <RepoHomeDir>/tracker once initialized
	OpenSpecRoot  string // <RepoRoot>/openspec
	UserLayerDir  string // ~/.lotan/overlay, the user-global layer
	RepoLayerDir  string // ~/.lotan/overlay/repos/<key>, the per-repository user layer
}

// Resolve maps the layout onto the repository's roots: the checkout for every
// root of the Lotan source checkout (config.IsLotanSource), else the consumer
// roots under the private root. A layout ResolveLayout did not produce (no
// private root) has nowhere else to point, so it keeps the checkout too. cfg
// supplies the checkout when the layout names none.
func Resolve(cfg config.Config, layout config.Layout) Roots {
	if layout.RepoRoot == "" {
		layout.RepoRoot = cfg.RepoRoot
	}
	repoRoot := layout.RepoRoot
	if config.IsLotanSource(layout) || layout.PrivateRoot == "" {
		return Committed(repoRoot, layout)
	}
	return Roots{
		Stealth:       true,
		SkipRepoLayer: cfg.Repo.Mode == config.RepoModeStealth,
		RepoRoot:      repoRoot,
		CoreRoot:      layout.UserCoreRoot,
		FormulasDir:   layout.FormulasDir,
		GlobalDir:     layout.GlobalDir(),
		RepoHomeDir:   layout.RepoDir,
		RenderedRoot:  filepath.Join(layout.RepoDir, config.RenderedDirName),
		TrackerDir:    config.TrackerDir(layout),
		OpenSpecRoot:  filepath.Join(repoRoot, config.OpenSpecDirName),
		UserLayerDir:  layout.UserLayerDir,
		RepoLayerDir:  layout.RepoLayerDir,
	}
}

// Committed is the checkout roots of repoRoot: every asset root is the
// checkout, and the user layer dirs come from the layout.
func Committed(repoRoot string, layout config.Layout) Roots {
	r := Roots{
		RepoRoot:     repoRoot,
		CoreRoot:     repoRoot,
		FormulasDir:  filepath.Join(repoRoot, ".beads", "formulas"),
		RenderedRoot: repoRoot,
		TrackerDir:   repoRoot,
		OpenSpecRoot: filepath.Join(repoRoot, config.OpenSpecDirName),
		RepoHomeDir:  layout.RepoDir,
		UserLayerDir: layout.UserLayerDir,
		RepoLayerDir: layout.RepoLayerDir,
	}
	r.GlobalDir = layout.GlobalDir()
	return r
}

// Stealth is the `lotan init --stealth` roots of repoRoot, whatever the
// layout's scope; init installs into them. retire-repo-mode deletes it.
func Stealth(repoRoot string, layout config.Layout) Roots {
	return Roots{
		Stealth:       true,
		SkipRepoLayer: true,
		RepoRoot:      repoRoot,
		CoreRoot:      filepath.Join(layout.GlobalDir(), config.UserAssetsDirName),
		FormulasDir:   layout.FormulasDir,
		GlobalDir:     layout.GlobalDir(),
		RepoHomeDir:   layout.RepoDir,
		RenderedRoot:  filepath.Join(layout.RepoDir, config.RenderedDirName),
		TrackerDir:    filepath.Join(layout.RepoDir, config.TrackerDirName),
		OpenSpecRoot:  filepath.Join(layout.RepoDir, config.OpenSpecDirName),
		UserLayerDir:  layout.UserLayerDir,
		RepoLayerDir:  layout.RepoLayerDir,
	}
}

// Load resolves the layout of cfg.RepoRoot and returns Resolve's roots. When
// the layout cannot be resolved it returns the checkout roots and the error.
func Load(cfg config.Config) (Roots, error) {
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return Resolve(cfg, config.Layout{}), err
	}
	return Resolve(cfg, layout), nil
}

// TierLoadOptions is the four-layer tiers.LoadLayered stack of these roots:
// the core ladder, the user-global and per-repository user layers, and the
// checkout's committed layer (left out under SkipRepoLayer).
func (r Roots) TierLoadOptions() tiers.LoadOptions {
	repo := r.RepoRoot
	if r.SkipRepoLayer {
		repo = ""
	}
	return tiers.LoadOptions{
		CoreRoot:    r.CoreRoot,
		GlobalDir:   r.UserLayerDir,
		RepoRoot:    repo,
		RepoHomeDir: r.RepoLayerDir,
	}
}

// WorkerEnv is the environment a consumer worker needs to find its assets
// and its tracker; nil for the source checkout. BEADS_DIR is set only when the
// tracker is externalized.
func (r Roots) WorkerEnv() map[string]string {
	if !r.Stealth {
		return nil
	}
	env := map[string]string{
		EnvAssetsRoot:   r.CoreRoot,
		EnvRenderedRoot: r.RenderedRoot,
		EnvOpenSpecRoot: r.OpenSpecRoot,
		EnvTrackerDir:   r.TrackerDir,
	}
	if r.TrackerDir != r.RepoRoot {
		env[EnvBeadsDir] = filepath.Join(r.TrackerDir, ".beads")
	}
	return env
}
