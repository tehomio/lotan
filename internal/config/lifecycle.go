// Where the lifecycle declaration's layers live for one repository.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"github.com/tehomio/lotan/internal/lifecycleconfig"
)

// LifecycleOptions is the lifecycleconfig layer stack for repoRoot: the core
// declaration (in the checkout, or <private root>/user-assets when the local
// [repo] mode resolves to stealth), the user's lifecycle.toml under the
// private root (~/.lotan, or the legacy ~/.shachar), the repository layer in
// the checkout, and the repository's home-local
// <private root>/repos/<key>/lifecycle.toml. Under explicit stealth ([repo]
// mode = "stealth" in a trusted local layer) the checkout is skipped entirely
// (RepoRoot is blank). It is read-only (see ResolveLayout). The caller adds
// Labels.
func LifecycleOptions(repoRoot string) (lifecycleconfig.ResolveOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return lifecycleconfig.ResolveOptions{}, err
	}
	layers, err := layout.layers("")
	if err != nil {
		return lifecycleconfig.ResolveOptions{}, err
	}
	mode, err := localRepoMode(layout, layers)
	if err != nil {
		return lifecycleconfig.ResolveOptions{}, err
	}
	core, repo := repoRoot, repoRoot
	if IsStealth(mode, repoRoot) {
		core = UserAssetsDir(layout.HomeDir)
	}
	if mode == RepoModeStealth {
		repo = ""
	}
	return lifecycleconfig.ResolveOptions{
		CoreRoot:    core,
		GlobalDir:   layout.GlobalDir(),
		RepoRoot:    repo,
		RepoHomeDir: layout.RepoDir,
	}, nil
}
