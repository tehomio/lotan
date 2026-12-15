// Stealth-mode isolation: which [repo] mode the trusted local layers resolve
// to, decided before any repository-committed file is read, so a checkout an
// operator runs in stealth mode cannot reach the loaders at all.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// LoadStealth is Load for a repository being onboarded into stealth mode
// before [repo] mode = "stealth" has been written to its home-local layer:
// the committed .agents/scheduler.toml is never opened, and the returned
// Config's [repo] mode is "stealth".
func LoadStealth(repoRoot, explicit string) (Config, error) {
	return load(repoRoot, explicit, true, LoadOptions{})
}

// localRepoMode resolves [repo] mode from the trusted local layers alone (the
// user-global, the home-local, and an environment-named or explicit layer that
// is not an alias of the committed policy), last setter winning; "" when none
// sets it. [repo] mode is local-only, so the committed policy never decides it
// and is not read here.
func localRepoMode(layout Layout, layers []configLayer) (string, error) {
	return localRepoModeWith(layout, layers, false)
}

func localRepoModeWith(layout Layout, layers []configLayer, tolerateUnreadableHome bool) (string, error) {
	policyPath := policyLayerPath(layers)
	mode := ""
	for _, layer := range layers {
		if layer.kind == layerPolicy || aliasesPolicy(layer, policyPath) {
			continue
		}
		read, ok, err := readLayerWith(layout, layer, false, tolerateUnreadableHome)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		if hasOtherNames(read.info) && layer.kind != layerHome && layer.kind != layerUserGlobal {
			continue
		}
		if err := refuseByteOrderMark(read.data, layer.path); err != nil {
			return "", err
		}
		var top map[string]toml.Primitive
		md, err := toml.Decode(string(read.data), &top)
		if err != nil {
			return "", errs.Configf("%s: %s", layer.path, tomlFailure(err))
		}
		raw, ok := top["repo"]
		if !ok {
			continue
		}
		var repo struct {
			Mode *string `toml:"mode"`
		}
		if err := md.PrimitiveDecode(raw, &repo); err != nil {
			return "", decodeFailure(layer.path, err)
		}
		if repo.Mode != nil {
			mode = *repo.Mode
		}
	}
	return mode, nil
}

// aliasesPolicy reports whether an environment-named or explicit layer is, by
// path, the committed policy file.
func aliasesPolicy(layer configLayer, policyPath string) bool {
	if policyPath == "" || (layer.kind != layerEnv && layer.kind != layerExplicit) {
		return false
	}
	li, lerr := os.Stat(layer.path)
	pi, perr := os.Stat(policyPath)
	if lerr == nil && perr == nil && os.SameFile(li, pi) {
		return true
	}
	lc, lerr := filepath.EvalSymlinks(layer.path)
	pc, perr := filepath.EvalSymlinks(policyPath)
	return lerr == nil && perr == nil && lc == pc
}

// withoutPolicy is layers less the committed policy.
func withoutPolicy(layers []configLayer) []configLayer {
	out := make([]configLayer, 0, len(layers))
	for _, layer := range layers {
		if layer.kind != layerPolicy {
			out = append(out, layer)
		}
	}
	return out
}

// stealthLayers resolves the local [repo] mode and, when it is "stealth" (or
// force is set), drops the committed policy from layers. stealth reports
// which.
func stealthLayers(layout Layout, layers []configLayer, force bool) (out []configLayer, stealth bool, err error) {
	return stealthLayersWith(layout, layers, force, false)
}

func stealthLayersWith(layout Layout, layers []configLayer, force, tolerateUnreadableHome bool) (out []configLayer, stealth bool, err error) {
	if !force {
		mode, err := localRepoModeWith(layout, layers, tolerateUnreadableHome)
		if err != nil {
			return nil, false, err
		}
		force = mode == RepoModeStealth
	}
	if force {
		return withoutPolicy(layers), true, nil
	}
	return layers, false, nil
}
