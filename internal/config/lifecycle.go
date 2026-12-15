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
// declaration and repository layer in the checkout, the user's
// lifecycle.toml under the private root (~/.lotan, or the legacy ~/.shachar),
// and the repository's home-local <private root>/repos/<key>/lifecycle.toml. It is read-only (see ResolveLayout).
// The caller adds Labels.
func LifecycleOptions(repoRoot string) (lifecycleconfig.ResolveOptions, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return lifecycleconfig.ResolveOptions{}, err
	}
	return lifecycleconfig.ResolveOptions{
		CoreRoot:    repoRoot,
		GlobalDir:   layout.GlobalDir(),
		RepoRoot:    repoRoot,
		RepoHomeDir: layout.RepoDir,
	}, nil
}
