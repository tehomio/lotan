// Configuration inputs a migration must reconcile: where each involved
// worktree's effective state directory would be once the legacy config moves
// home, and which runtime overrides name something inside the moved tree.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// Runtime override environment variables: config.StateDirEnv (legacy config.LegacyStateDirEnv)
// is read the way the CLI reads it (cmd/shachar discoverStateDir); the config variable is
// config.ConfigPathEnv (legacy config.LegacyConfigPathEnv). Both go through config.LookupEnv.

// maxLayerBytes bounds a configuration layer read for its state_dir.
const maxLayerBytes = 1 << 20

// layerSource is one configuration layer consulted for state_dir: its label for messages (a path
// or variable name, never a value), its bytes, and whether it is present.
type layerSource struct {
	label string
	data  []byte
}

// stateInputs is what the configuration contributes to a migration's preflight.
type stateInputs struct {
	// explicit are the canonical explicit state directories outside the moved tree that loops of
	// the involved worktrees would use; they are liveness-checked but never touched.
	explicit []string
}

// readLayerFile reads a regular file for its state_dir. ok=false means it is absent or not a
// regular file (the loader skips those too).
func readLayerFile(path string) ([]byte, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%s: cannot read the configuration layer: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLayerBytes+1))
	if err != nil || len(data) > maxLayerBytes {
		return nil, false, fmt.Errorf("%s: the configuration layer cannot be read or is too large", path)
	}
	return data, true, nil
}

// layerStateDir returns the raw state_dir a layer sets. A decoder failure is reported without the
// decoder's text, which can quote the file.
func layerStateDir(layer layerSource) (value string, set bool, err error) {
	var top map[string]any
	if _, err := toml.Decode(string(layer.data), &top); err != nil {
		return "", false, fmt.Errorf("%s: is not valid TOML; fix it before migrating", layer.label)
	}
	raw, ok := top["state_dir"]
	if !ok {
		return "", false, nil
	}
	text, ok := raw.(string)
	if !ok {
		return "", false, fmt.Errorf("%s: state_dir must be a string", layer.label)
	}
	return text, true, nil
}

// resolveLayerPath resolves a state_dir value the way the loader does (a leading ~ expanded,
// relative to the worktree root), then canonicalises the existing prefix for comparisons.
func resolveLayerPath(value, root, label string) (string, error) {
	expanded, ok := fspath.ExpandUser(value)
	if !ok {
		return "", fmt.Errorf("%s: state_dir names a home directory that cannot be resolved", label)
	}
	if !filepath.IsAbs(expanded) {
		expanded = filepath.Join(root, expanded)
	}
	canonical, err := fspath.ResolvePrefix(filepath.Clean(expanded))
	if err != nil {
		return "", fmt.Errorf("%s: cannot resolve state_dir: %w", label, err)
	}
	return canonical, nil
}

func within(path, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

// gatherStateInputs works out, for every involved worktree, the state directory its loops would
// use with home (the layer that becomes the home-local config: the legacy config for a
// migration, the current home config for a rollback) in the home position, the committed policy
// of that worktree below it, and the active runtime overrides above it. moved is the tree a
// migration moves ("" for none): any layer or override naming a path inside it is a conflict the
// operator must reconcile, reported by input, never by value.
func gatherStateInputs(l config.Layout, worktrees []string, home *layerSource, moved, movedConfig string) (stateInputs, error) {
	var in stateInputs
	envLayer, err := envConfigLayer(moved, movedConfig)
	if err != nil {
		return in, err
	}
	envState, stateDirEnv := config.LookupEnv(config.StateDirEnv, config.LegacyStateDirEnv)
	var envStateDir string
	if envState != "" {
		expanded, ok := fspath.ExpandUser(envState)
		if !ok {
			return in, fmt.Errorf("%s names a home directory that cannot be resolved", stateDirEnv)
		}
		if envStateDir, err = fspath.ResolvePrefix(expanded); err != nil {
			return in, fmt.Errorf("%s: cannot resolve: %w", stateDirEnv, err)
		}
		if within(envStateDir, moved) {
			return in, fmt.Errorf("%s names a location inside %s, the legacy tree being moved; unset or change it, then run the migration again", stateDirEnv, moved)
		}
	}
	roots := slices.Clone(worktrees)
	if !slices.Contains(roots, l.RepoRoot) {
		roots = append(roots, l.RepoRoot)
	}
	for _, root := range roots {
		layers := []layerSource{}
		policyRel, _, err := config.ResolvePolicyPath(root)
		if err != nil {
			return in, err
		}
		policyPath := filepath.Join(root, policyRel)
		data, ok, err := readLayerFile(policyPath)
		if err != nil {
			return in, err
		}
		if ok {
			layers = append(layers, layerSource{label: policyPath, data: data})
		}
		if home != nil {
			layers = append(layers, *home)
		}
		if envLayer != nil {
			layers = append(layers, *envLayer)
		}
		effective := ""
		for _, layer := range layers {
			value, set, err := layerStateDir(layer)
			if err != nil {
				return in, err
			}
			if !set {
				continue
			}
			resolved, err := resolveLayerPath(value, root, layer.label)
			if err != nil {
				return in, err
			}
			if within(resolved, moved) {
				return in, fmt.Errorf("%s: state_dir names a location inside %s, the legacy tree being moved (for worktree %s); "+
					"change or remove that state_dir, then run the migration again", layer.label, moved, root)
			}
			effective = resolved
		}
		if envStateDir != "" {
			effective = envStateDir
		}
		if effective != "" && effective != l.DefaultStateDir && !slices.Contains(in.explicit, effective) {
			in.explicit = append(in.explicit, effective)
		}
	}
	slices.Sort(in.explicit)
	return in, nil
}

// envConfigLayer reads the LOTAN_CONFIG (legacy TEVEL_SCHEDULER_CONFIG) layer when set. It may not name a file inside
// the moved tree, nor be another name (link) for the legacy config being moved.
func envConfigLayer(moved, movedConfig string) (*layerSource, error) {
	raw, configPathEnv := config.LookupEnv(config.ConfigPathEnv, config.LegacyConfigPathEnv)
	if raw == "" {
		return nil, nil
	}
	expanded, ok := fspath.ExpandUser(raw)
	if !ok {
		return nil, fmt.Errorf("%s names a home directory that cannot be resolved", configPathEnv)
	}
	path := filepath.Clean(expanded)
	canonical, err := fspath.ResolvePrefix(path)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot resolve: %w", configPathEnv, err)
	}
	if movedConfig != "" {
		a, aerr := os.Stat(path)
		b, berr := os.Lstat(movedConfig)
		if aerr == nil && berr == nil && os.SameFile(a, b) {
			return nil, fmt.Errorf("%s names another link to the legacy config being moved; unset or change it, then run the migration again", configPathEnv)
		}
	}
	if within(canonical, moved) {
		return nil, fmt.Errorf("%s names a file inside %s, the legacy tree being moved; unset or change it, then run the migration again", configPathEnv, moved)
	}
	data, ok, err := readLayerFile(path)
	if err != nil || !ok {
		return nil, err
	}
	return &layerSource{label: configPathEnv + " (" + path + ")", data: data}, nil
}

// journalConfigLayer is the legacy config of an unfinished or committed transaction, wherever it
// is now: the original in place, the original held in recovery, or the staged copy. Each is
// reached without following a link and only when the containing tree has the identity the
// journal recorded, so no path is taken from the journal itself. nil when none exists.
func journalConfigLayer(p *Preview, j *journal) (*layerSource, error) {
	if j == nil || !j.HasConfig {
		return nil, nil
	}
	candidates := []struct {
		parent, name string
		want         ident
	}{
		{p.SourceRoot, config.LocalConfigRelDir, j.Source},
		{filepath.Join(p.RecoveryDir, j.recoveryName()), recoveredName, j.Source},
		{p.StageParent, j.stageName(), j.Stage},
	}
	for _, c := range candidates {
		if c.want.zero() {
			continue
		}
		data, ok, err := readTreeConfig(c.parent, c.name, c.want)
		if err != nil {
			return nil, err
		}
		if ok {
			return &layerSource{label: filepath.Join(c.parent, c.name, legacyConfigName), data: data}, nil
		}
	}
	// The journal says there is a config, so its state_dir must be proved stopped; without it
	// that proof is impossible.
	return nil, errors.New("cannot read the moved legacy configuration to prove its state directory stopped; nothing was changed")
}

// readTreeConfig reads parent/name/config.toml when parent/name is the directory with identity
// want. ok=false when that tree or its config is absent here.
func readTreeConfig(parent, name string, want ident) ([]byte, bool, error) {
	pfd, err := openAbsDir(parent)
	if err != nil {
		return nil, false, nil
	}
	defer func() { _ = unix.Close(pfd) }()
	id, ok, err := identAt(pfd, name)
	if err != nil || !ok || id != want {
		return nil, false, err
	}
	tfd, err := openDirAt(pfd, name)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = unix.Close(tfd) }()
	cid, ok, err := identAt(tfd, legacyConfigName)
	if err != nil || !ok {
		return nil, false, err
	}
	f, err := openRegularAt(tfd, legacyConfigName, cid)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", filepath.Join(parent, name, legacyConfigName), err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxLayerBytes+1))
	if err != nil || len(data) > maxLayerBytes {
		return nil, false, fmt.Errorf("%s: cannot be read or is too large", filepath.Join(parent, name, legacyConfigName))
	}
	return data, true, nil
}
