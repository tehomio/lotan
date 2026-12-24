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
// declaration (the checkout when Layout.LotanSource, else Layout.UserCoreRoot),
// the user-global lifecycle.toml under Layout.UserLayerDir, the repository
// layer in the checkout, and the per-repository user layer under
// Layout.RepoLayerDir. It is read-only (see ResolveLayout). The caller adds
// Labels.
func LifecycleOptions(repoRoot string) (lifecycleconfig.ResolveOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return lifecycleconfig.ResolveOptions{}, err
	}
	core := layout.UserCoreRoot
	if IsLotanSource(layout) {
		core = layout.RepoRoot
	}
	return lifecycleconfig.ResolveOptions{
		CoreRoot:    core,
		GlobalDir:   layout.UserLayerDir,
		RepoRoot:    repoRoot,
		RepoHomeDir: layout.RepoLayerDir,
	}, nil
}
