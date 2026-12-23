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
)

// Scope names how a repository or invocation resolves its Lotan asset roots.
type Scope string

const (
	ScopeSource   Scope = "source"
	ScopeConsumer Scope = "consumer"
	ScopeUser     Scope = "user"
)

// Roots names every asset location of one repository. In the Lotan source
// checkout every root but the user layer and home dirs is the checkout itself.
type Roots struct {
	Scope        Scope  // source, consumer, or user
	RepoRoot     string // the checkout
	CoreRoot     string // RepoRoot (source) or Layout.UserCoreRoot (consumer/user)
	FormulasDir  string // <RepoRoot>/.beads/formulas (source) or Layout.FormulasDir (consumer/user)
	GlobalDir    string // the private root: ~/.lotan
	RepoHomeDir  string // the repository's runtime home: <private root>/repos/<hash>
	RenderedRoot string // RepoRoot (source), <RepoHomeDir>/rendered (consumer), or Layout.UserRenderedRoot (user)
	TrackerDir   string // config.TrackerDir: the checkout, or <RepoHomeDir>/tracker once initialized
	OpenSpecRoot string // <RepoRoot>/openspec
	UserLayerDir string // ~/.lotan/overlay, the user-global layer
	RepoLayerDir string // ~/.lotan/overlay/repos/<key>, the per-repository user layer
}

// Resolve maps the layout onto the repository's roots: the checkout for every
// root of the Lotan source checkout (config.IsLotanSource), user roots when
// invoked outside a repository, else the consumer roots under the private root.
// A layout ResolveLayout did not produce (no private root) has nowhere else to
// point, so it keeps the checkout too. cfg supplies the checkout when the
// layout names none.
func Resolve(cfg config.Config, layout config.Layout) Roots {
	if layout.RepoRoot == "" {
		layout.RepoRoot = cfg.RepoRoot
	}
	repoRoot := layout.RepoRoot
	if config.IsLotanSource(layout) || layout.PrivateRoot == "" {
		return Roots{
			Scope:        ScopeSource,
			RepoRoot:     repoRoot,
			CoreRoot:     repoRoot,
			FormulasDir:  filepath.Join(repoRoot, ".beads", "formulas"),
			GlobalDir:    layout.GlobalDir(),
			RepoHomeDir:  layout.RepoDir,
			RenderedRoot: repoRoot,
			TrackerDir:   repoRoot,
			OpenSpecRoot: filepath.Join(repoRoot, config.OpenSpecDirName),
			UserLayerDir: layout.UserLayerDir,
			RepoLayerDir: layout.RepoLayerDir,
		}
	}
	if repoRoot == "" {
		return Roots{
			Scope:        ScopeUser,
			CoreRoot:     layout.UserCoreRoot,
			FormulasDir:  layout.FormulasDir,
			GlobalDir:    layout.GlobalDir(),
			RenderedRoot: layout.UserRenderedRoot,
			UserLayerDir: layout.UserLayerDir,
		}
	}
	return Roots{
		Scope:        ScopeConsumer,
		RepoRoot:     repoRoot,
		CoreRoot:     layout.UserCoreRoot,
		FormulasDir:  layout.FormulasDir,
		GlobalDir:    layout.GlobalDir(),
		RepoHomeDir:  layout.RepoDir,
		RenderedRoot: filepath.Join(layout.RepoDir, config.RenderedDirName),
		TrackerDir:   config.TrackerDir(layout),
		OpenSpecRoot: filepath.Join(repoRoot, config.OpenSpecDirName),
		UserLayerDir: layout.UserLayerDir,
		RepoLayerDir: layout.RepoLayerDir,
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
// checkout's committed layer.
func (r Roots) TierLoadOptions() tiers.LoadOptions {
	return tiers.LoadOptions{
		CoreRoot:    r.CoreRoot,
		GlobalDir:   r.UserLayerDir,
		RepoRoot:    r.RepoRoot,
		RepoHomeDir: r.RepoLayerDir,
	}
}

// WorkerEnv is the environment a consumer worker needs to find its assets
// and its tracker; nil outside consumer scope. BEADS_DIR is set only when the
// tracker is externalized.
func (r Roots) WorkerEnv() map[string]string {
	if r.Scope != ScopeConsumer {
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
