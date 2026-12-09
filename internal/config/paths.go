// The one place a CONFIGURED path becomes an absolute one.
//
// A configured path is "~"/"~/..." expanded through fspath.ExpandUser, kept
// when absolute, and otherwise joined onto the repo root. Both results are
// cleaned by path/filepath.
//
// What lives here is the part that is genuinely config's: _path takes a repo
// root and a default, refuses a non-string, and reports a ConfigError naming
// state_dir.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"path/filepath"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// resolvePath is the Go form of _path: the one place a configured path
// becomes an absolute one. nil takes def; a non-string is refused; a leading
// "~" expands; an absolute value stays; a relative value joins repoRoot.
//
// The refusal names state_dir rather than taking a label, because state_dir
// is the only path key in the whole config and a generic message would be
// less useful than the specific one.
func resolvePath(value any, repoRoot, def string) (string, error) {
	if value == nil {
		return def, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", errs.Configf("state_dir must be a string")
	}
	candidate, ok := fspath.ExpandUser(text)
	if !ok {
		return "", errs.Configf(
			"state_dir names a home directory that cannot be resolved: %q — "+
				"only \"~\" and \"~/...\" are expanded", text)
	}
	if filepath.IsAbs(candidate) {
		return filepath.Clean(candidate), nil
	}
	return filepath.Join(repoRoot, candidate), nil
}
