// ValidateUserGlobalConfig checks one user-global config file standalone.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"path/filepath"

	"github.com/tehomio/lotan/internal/errs"
)

// ValidateUserGlobalConfig decodes and validates the single user-global config file at path
// (~/.lotan/config.toml, or a candidate that is about to replace it) exactly as the user-global
// layer is loaded: it must be an existing private regular file (a regular, single-link,
// owner-owned 0600 file reached without a symlink), valid TOML, with no unknown key in a closed
// section and every value in range. Unlike Load it needs no Git repository, no repository layers
// and no tier-reference lookup, and it reads $LOTAN_WORKER_CMD like any load. It never writes.
func ValidateUserGlobalConfig(path string) error {
	if !filepath.IsAbs(path) {
		return errs.Configf("user-global config path %q must be absolute", path)
	}
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	layout := Layout{HomeDir: dir, DefaultStateDir: filepath.Join(dir, "state")}
	layers := []configLayer{{layerUserGlobal, path}}
	if _, ok, err := readUserGlobalLayer(path); err != nil {
		return err
	} else if !ok {
		return errs.Configf("%s: user-global config file not found", path)
	}
	_, err := loadLayers(layout, layers, dir, LoadOptions{}, true)
	return err
}
