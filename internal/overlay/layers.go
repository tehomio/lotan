package overlay

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/tehomio/lotan/internal/fspath"
)

// Layer names, in evaluation order.
const (
	LayerGlobal    = "global"
	LayerRepo      = "repo"
	LayerHomeLocal = "home-local"
	LayerRepoUser  = "repo-user"
)

// Composition modes an overlay.toml entry may declare.
const (
	ModeAdd      = "add"
	ModeAppend   = "append"
	ModeOverride = "override"
)

// overlayDirName is the overlay directory under ~/.lotan and
// ~/.lotan/repos/<key>.
const overlayDirName = "overlay"

// LayerSpec is one overlay tree. Root is the overlay directory itself.
type LayerSpec struct {
	Name string
	Root string
}

// Layers returns the overlay stack in evaluation order: globalDir/overlay
// (globalDir is the user's ~/.lotan), repoRoot/.agents/overlay, then
// repoHomeDir/overlay (repoHomeDir is ~/.lotan/repos/<key>). A blank
// directory skips its layer.
func Layers(globalDir, repoRoot, repoHomeDir string) []LayerSpec {
	var out []LayerSpec
	if globalDir != "" {
		out = append(out, LayerSpec{LayerGlobal, filepath.Join(globalDir, overlayDirName)})
	}
	if repoRoot != "" {
		out = append(out, LayerSpec{LayerRepo, filepath.Join(repoRoot, filepath.FromSlash(RootPath))})
	}
	if repoHomeDir != "" {
		out = append(out, LayerSpec{LayerHomeLocal, filepath.Join(repoHomeDir, overlayDirName)})
	}
	return out
}

// UserLayers returns the two user-scoped overlay layers in evaluation order:
// userDir (layer "global", e.g. ~/.lotan/overlay) then repoDir (layer
// "repo-user", e.g. ~/.lotan/overlay/repos/<key>). Each layer is rooted at the
// directory itself. A blank directory skips its layer.
func UserLayers(userDir, repoDir string) []LayerSpec {
	var out []LayerSpec
	if userDir != "" {
		out = append(out, LayerSpec{LayerGlobal, filepath.Clean(userDir)})
	}
	if repoDir != "" {
		out = append(out, LayerSpec{LayerRepoUser, filepath.Clean(repoDir)})
	}
	return out
}

// NormalizeUserDir maps legacy private-root paths (~/.lotan for global, or
// ~/.lotan/{repos,dirs}/<hash> from legacy RepoDir callers) onto their old
// overlay subdirectories (<dir>/overlay) by design, while leaving migrated
// overlay layer directories unchanged. To be removed once callers migrate in
// roots-and-runtime / retire-repo-mode.
func NormalizeUserDir(dir string, global bool) string {
	if dir == "" {
		return ""
	}
	clean := filepath.Clean(dir)
	if global && filepath.Base(clean) == fspath.AppDirName {
		return filepath.Join(clean, overlayDirName)
	}
	if !global {
		parent := filepath.Dir(clean)
		if (filepath.Base(parent) == "repos" || filepath.Base(parent) == "dirs") &&
			filepath.Base(filepath.Dir(parent)) == fspath.AppDirName {
			return filepath.Join(clean, overlayDirName)
		}
	}
	return clean
}

func (s LayerSpec) isUserLayer() bool {
	return s.Name == LayerGlobal || s.Name == LayerRepoUser
}

// display is the path a refusal or Source names for rel under the layer: the
// repository-relative path for the repo layer, otherwise the absolute path.
func (s LayerSpec) display(rel string) string {
	if s.Name == LayerRepo {
		return path.Join(RootPath, rel)
	}
	return path.Join(filepath.ToSlash(s.Root), rel)
}

// LoadLayered discovers and validates every layer in order without writing
// anything. A missing layer is valid, except that the repository layer's
// checkout root must exist. Each add asset reserves its destination; an append
// or override asset requires a destination reserved by core (when core is
// non-empty) or an earlier layer. Within one layer, destinations are unique.
func LoadLayered(layers []LayerSpec, core CoreIndex) (Overlay, error) {
	destinations := make(map[string]string, len(core.Destinations))
	for _, dest := range core.Destinations {
		destinations[path.Clean(dest)] = "core"
	}
	var result Overlay
	for _, spec := range layers {
		layer, present, err := loadLayer(spec)
		if err != nil {
			return Overlay{}, err
		}
		if !present {
			continue
		}
		local := make(map[string]string, len(layer.Assets))
		for _, asset := range layer.Assets {
			if prior, dup := local[asset.Destination]; dup {
				return Overlay{}, &LoadError{Shadowing, asset.Source,
					fmt.Sprintf("destination %q already reserved by %q", asset.Destination, prior)}
			}
			local[asset.Destination] = asset.Source
			prior, occupied := destinations[asset.Destination]
			switch {
			case asset.Mode() == ModeAdd && occupied:
				return Overlay{}, &LoadError{Shadowing, asset.Source,
					fmt.Sprintf("destination %q already reserved by %q", asset.Destination, prior)}
			case asset.Mode() != ModeAdd && !occupied && len(core.Destinations) != 0:
				// With core unknown (an empty index) the target may be a core asset.
				return Overlay{}, &LoadError{MissingTarget, asset.Source,
					fmt.Sprintf("%s target %q exists in neither core nor an earlier layer", asset.Mode(), asset.Destination)}
			}
			if asset.Mode() == ModeAdd {
				destinations[asset.Destination] = asset.Source
			}
		}
		result.Assets = append(result.Assets, layer.Assets...)
		result.HasDeploy = result.HasDeploy || layer.HasDeploy
	}
	return result, nil
}

// loadLayer reads one tree. present is false when its overlay directory, or
// for a home layer its parent, does not exist.
func loadLayer(spec LayerSpec) (Overlay, bool, error) {
	cleanRoot := filepath.Clean(spec.Root)
	anchor, components := filepath.Dir(cleanRoot), []string{filepath.Base(cleanRoot)}
	if spec.Name == LayerRepo {
		// The repo layer is anchored at the checkout and checks .agents too.
		anchor = filepath.Dir(anchor)
		components = []string{".agents", RootPath}
	}
	base, err := os.OpenRoot(anchor)
	if errors.Is(err, fs.ErrNotExist) && spec.Name != LayerRepo {
		return Overlay{}, false, nil
	}
	if err != nil {
		return Overlay{}, false, err
	}
	defer func() { _ = base.Close() }()
	// Check every component without following a symlink, including a
	// dangling one. A linked directory must not hide an overlay.
	for _, dir := range components {
		info, err := base.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return Overlay{}, false, nil
		}
		if err != nil {
			return Overlay{}, false, err
		}
		if !info.IsDir() {
			display := dir
			if spec.Name != LayerRepo {
				display = filepath.ToSlash(cleanRoot)
			}
			return Overlay{}, false, &LoadError{InvalidPath, display, "must be a directory, not a symlink or file"}
		}
	}
	root, err := base.OpenRoot(components[len(components)-1])
	if err != nil {
		return Overlay{}, false, err
	}
	defer func() { _ = root.Close() }()

	result, hasManifest, err := discover(root.FS(), spec)
	if err != nil {
		return Overlay{}, false, err
	}
	var entries map[Kind]map[string]Metadata
	if hasManifest {
		entries, err = readManifest(root, spec)
		if err != nil {
			return Overlay{}, false, err
		}
	}
	for i := range result.Assets {
		asset := &result.Assets[i]
		metadata, ok := entries[asset.Kind][asset.Name]
		if !ok {
			return Overlay{}, false, &LoadError{MissingEntry, asset.Source, "missing manifest entry"}
		}
		asset.Metadata = metadata
		delete(entries[asset.Kind], asset.Name)
	}
	if err := checkMissingFiles(entries, spec); err != nil {
		return Overlay{}, false, err
	}
	return result, true, nil
}

// ReadAsset returns the bytes of asset's source file, resolved inside its
// layer root without following a symlink out of it.
func ReadAsset(asset Asset) ([]byte, error) {
	root, err := os.OpenRoot(asset.Layer.Root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(asset.Rel)
}
