// Package assetroots resolves where one repository's Shachar assets live: in
// the checkout (committed mode) or, in zero-commit stealth mode, under the
// user's private root (~/.lotan, or the legacy ~/.shachar while only that
// exists), so a company checkout carries no Shachar file at all. The core
// asset directory is .lotan/ or, as a fallback, the legacy .shachar/; a
// checkout holding both is refused (fspath.CoreAssetDir).
//
// Stealth layout (<root> is the private root):
//
//	<root>/user-assets/            core payload (.lotan/ or .shachar/, .beads/formulas/)
//	<root>/repos/<key>/rendered/   rendered adapters and .pi/settings.json
//	<root>/repos/<key>/tracker/    the externalized bd workspace (.beads/)
//	<root>/repos/<key>/openspec/   OpenSpec changes and specs
//
// Resolution is read-only: it stats, never creates.
package assetroots

import (
	"os"
	"path/filepath"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/tiers"
)

// Worker environment variables a stealth worker is given.
const (
	EnvBeadsDir     = "BEADS_DIR"
	EnvTrackerDir   = "SHACHAR_TRACKER_DIR"
	EnvAssetsRoot   = "SHACHAR_ASSETS_ROOT"
	EnvRenderedRoot = "SHACHAR_RENDERED_ROOT"
	EnvOpenSpecRoot = "SHACHAR_OPENSPEC_ROOT"
	EnvStealth      = "SHACHAR_STEALTH"
)

// Roots names every asset location of one repository. In committed mode every
// root but GlobalDir and RepoHomeDir is the checkout itself.
type Roots struct {
	Stealth bool
	// SkipRepoLayer is true under explicit stealth ([repo] mode = "stealth",
	// and every `shachar init --stealth`): nothing committed in the checkout
	// (.agents/tiers.toml, .agents/overlay/, .pi/settings.json) is read. A
	// mode "auto" repository without .lotan/ or .shachar/ (a user-scope install)
	// keeps it false.
	SkipRepoLayer bool
	RepoRoot      string // the company checkout
	CoreRoot      string // RepoRoot (committed) or <private root>/user-assets (stealth)
	GlobalDir     string // the private root: ~/.lotan, or the legacy ~/.shachar
	RepoHomeDir   string // <private root>/repos/<repo-key>
	RenderedRoot  string // RepoRoot (committed) or <RepoHomeDir>/rendered (stealth)
	TrackerDir    string // RepoRoot (committed) or <RepoHomeDir>/tracker (stealth)
	OpenSpecRoot  string // <RepoRoot>/openspec (committed) or <RepoHomeDir>/openspec (stealth)
}

// Resolve maps cfg's [repo] mode onto the layout's locations (see
// config.IsStealth). Under mode "auto", a stealth repository whose
// externalized tracker was never initialized keeps bd in the checkout, so a
// repository that only lacks .shachar/ (a user-scope install) keeps its own
// .beads/.
func Resolve(cfg config.Config, layout config.Layout) Roots {
	repoRoot := layout.RepoRoot
	if repoRoot == "" {
		repoRoot = cfg.RepoRoot
	}
	if !config.IsStealth(cfg.Repo.Mode, repoRoot) {
		return Committed(repoRoot, layout)
	}
	r := Stealth(repoRoot, layout)
	r.SkipRepoLayer = cfg.Repo.Mode == config.RepoModeStealth
	if !r.SkipRepoLayer && !isDir(filepath.Join(r.TrackerDir, ".beads")) {
		r.TrackerDir = repoRoot
	}
	return r
}

// Committed is the committed-mode roots of repoRoot.
func Committed(repoRoot string, layout config.Layout) Roots {
	r := Roots{
		RepoRoot:     repoRoot,
		CoreRoot:     repoRoot,
		RenderedRoot: repoRoot,
		TrackerDir:   repoRoot,
		OpenSpecRoot: filepath.Join(repoRoot, "openspec"),
		RepoHomeDir:  layout.RepoDir,
	}
	r.GlobalDir = layout.GlobalDir()
	return r
}

// Stealth is the stealth-mode roots of repoRoot, whatever [repo] mode says;
// `shachar init --stealth` installs into them.
func Stealth(repoRoot string, layout config.Layout) Roots {
	return Roots{
		Stealth:       true,
		SkipRepoLayer: true,
		RepoRoot:      repoRoot,
		CoreRoot:      filepath.Join(layout.GlobalDir(), config.UserAssetsDirName),
		GlobalDir:     layout.GlobalDir(),
		RepoHomeDir:   layout.RepoDir,
		RenderedRoot:  filepath.Join(layout.RepoDir, config.RenderedDirName),
		TrackerDir:    filepath.Join(layout.RepoDir, config.TrackerDirName),
		OpenSpecRoot:  filepath.Join(layout.RepoDir, config.OpenSpecDirName),
	}
}

// Load resolves the layout of cfg.RepoRoot and returns Resolve's roots. When
// the layout cannot be resolved it returns the committed roots of the checkout
// and the error; so it does, with fspath.ErrAmbiguousCoreDir, when the
// checkout or the resolved core root holds both .lotan/ and .shachar/.
func Load(cfg config.Config) (Roots, error) {
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return Committed(cfg.RepoRoot, config.Layout{}), err
	}
	r := Resolve(cfg, layout)
	for _, root := range []string{r.RepoRoot, r.CoreRoot} {
		if _, err := fspath.CoreAssetDir(root); err != nil {
			return Committed(r.RepoRoot, layout), err
		}
	}
	return r, nil
}

// TierLoadOptions is the four-layer tiers.LoadLayered stack of these roots;
// under SkipRepoLayer the checkout's layers are left out (RepoRoot is blank).
func (r Roots) TierLoadOptions() tiers.LoadOptions {
	repo := r.RepoRoot
	if r.SkipRepoLayer {
		repo = ""
	}
	return tiers.LoadOptions{
		CoreRoot:    r.CoreRoot,
		GlobalDir:   r.GlobalDir,
		RepoRoot:    repo,
		RepoHomeDir: r.RepoHomeDir,
	}
}

// WorkerEnv is the environment a stealth worker needs to find its assets and
// its tracker; nil in committed mode. BEADS_DIR is set only when the tracker is
// externalized.
func (r Roots) WorkerEnv() map[string]string {
	if !r.Stealth {
		return nil
	}
	env := map[string]string{
		EnvStealth:      "1",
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

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
