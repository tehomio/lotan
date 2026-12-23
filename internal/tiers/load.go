package tiers

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/overlay"
)

// LoadOptions names every ladder layer's location. A blank directory skips its
// layer; a blank CoreRoot is RepoRoot. The package imports no config, so
// callers pass resolved paths.
type LoadOptions struct {
	// CoreRoot holds AdapterPath and DefaultPath, under its core directory:
	// .lotan/.
	CoreRoot string
	// GlobalDir is the user-global overlay directory (~/.lotan/overlay), holding
	// the trusted tiers.toml and global overlay.
	GlobalDir string
	// RepoRoot holds the committed OverridePath (.agents/tiers.toml).
	RepoRoot string
	// RepoHomeDir is the per-repository user overlay directory
	// (~/.lotan/overlay/repos/<key>), holding the trusted tiers.toml and
	// per-repository overlay.
	RepoHomeDir string
}

// homeTiersName is the ladder file under GlobalDir and RepoHomeDir.
const homeTiersName = "tiers.toml"

// layerInput is one ladder layer's display name, bytes (nil when absent) and
// whether it is committed, which refuses the local-only provider keys.
type layerInput struct {
	file      string
	data      []byte
	committed bool
}

// Load reads whichever of AdapterPath, DefaultPath and OverridePath exist under
// the checkout root, plus any repository overlay loaded via overlay.Load (kept
// for authoring lints such as personalint), and returns the validated ladder
// (see Parse). A missing file is absent; any other read error is returned. A
// non-empty persona set requires the default layer. It reads no home
// directory; see LoadLayered.
func Load(root string) (*Ladder, error) {
	return loadWithOverlays(LoadOptions{CoreRoot: root, RepoRoot: root}, true)
}

// LoadLayered merges, key by key, the core DefaultPath, the user-global
// GlobalDir/tiers.toml, the committed OverridePath and the home-local
// RepoHomeDir/tiers.toml, in that order, and adds the personas of the two user
// overlay layers (overlay.UserLayers). Each present layer is schema-checked on
// its own before the merged ladder is checked (see Parse); a committed layer
// may not declare any [providers.<name>] table. OverridePath is committed, and
// so is DefaultPath whenever CoreRoot is the checkout itself. The two home
// tiers.toml files are opened with fspath.OpenPrivateRegular: a symlink,
// hardlink, foreign owner or mode other than 0600 is refused.
func LoadLayered(opts LoadOptions) (*Ladder, error) {
	return loadWithOverlays(opts, false)
}

func loadWithOverlays(opts LoadOptions, repoOverlay bool) (*Ladder, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	// read returns the display name (rel, or the full path of a home layer)
	// and the bytes of dir/rel, nil when dir is blank or the file is absent.
	read := func(dir, rel string, home bool) (string, []byte, error) {
		display := rel
		if home && dir != "" {
			display = filepath.Join(dir, rel)
		}
		if dir == "" {
			return display, nil, nil
		}
		var data []byte
		var err error
		if home {
			data, err = readPrivate(filepath.Join(dir, filepath.FromSlash(rel)))
		} else {
			data, err = os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return display, nil, nil
		case err != nil && home:
			return display, nil, fmt.Errorf("tiers: refusing %s: %w", display, err)
		case err != nil:
			return display, nil, fmt.Errorf("tiers: read %s: %w", display, err)
		}
		if data == nil {
			data = []byte{} // present but empty, not absent
		}
		return display, data, nil
	}
	_, adapter, err := read(opts.CoreRoot, AdapterPath, false)
	if err != nil {
		return nil, err
	}
	// A core root that is the checkout makes DefaultPath repository-tracked.
	coreCommitted := opts.RepoRoot != "" && filepath.Clean(opts.CoreRoot) == filepath.Clean(opts.RepoRoot)
	layers := make([]layerInput, 0, 4)
	for _, in := range []struct {
		dir, rel        string
		home, committed bool
	}{
		{opts.CoreRoot, DefaultPath, false, coreCommitted},
		{opts.GlobalDir, homeTiersName, true, false},
		{opts.RepoRoot, OverridePath, false, true},
		{opts.RepoHomeDir, homeTiersName, true, false},
	} {
		display, data, err := read(in.dir, in.rel, in.home)
		if err != nil {
			return nil, err
		}
		layers = append(layers, layerInput{display, data, in.committed})
	}
	var assets overlay.Overlay
	if repoOverlay {
		assets, err = overlay.Load(opts.RepoRoot, overlay.CoreIndex{})
		var rootErr *os.PathError
		if opts.RepoRoot != "" && errors.As(err, &rootErr) && rootErr.Path == filepath.Clean(opts.RepoRoot) && errors.Is(err, fs.ErrNotExist) {
			assets, err = overlay.Overlay{}, nil
		}
	} else {
		assets, err = overlay.LoadLayered(overlay.UserLayers(normalizeOverlayDir(opts.GlobalDir, true), normalizeOverlayDir(opts.RepoHomeDir, false)), overlay.CoreIndex{})
	}
	if err != nil {
		return nil, err
	}
	l, err := parseLayers(adapter, layers, assets)
	if err != nil {
		return nil, err
	}
	if opts.CoreRoot == "" {
		return l, nil
	}
	state := &agyState{globalDir: opts.GlobalDir, repoHomeDir: opts.RepoHomeDir}
	if state.coreRoot, err = filepath.Abs(opts.CoreRoot); err != nil {
		return nil, fmt.Errorf("tiers: resolve root: %w", err)
	}
	if opts.RepoRoot != "" {
		if state.repoRoot, err = filepath.Abs(opts.RepoRoot); err != nil {
			return nil, fmt.Errorf("tiers: resolve root: %w", err)
		}
	}
	l.agy = state
	return l, nil
}

// normalizeOverlayDir maps legacy private-root paths (~/.lotan and
// ~/.lotan/{repos,dirs}/<hash>) passed by callers not yet migrated to the
// overlay layer directories onto their overlay subdirectories.
func normalizeOverlayDir(dir string, global bool) string {
	if dir == "" {
		return ""
	}
	clean := filepath.Clean(dir)
	if global && filepath.Base(clean) == fspath.AppDirName {
		return filepath.Join(clean, "overlay")
	}
	if !global {
		parent := filepath.Dir(clean)
		if (filepath.Base(parent) == "repos" || filepath.Base(parent) == "dirs") &&
			filepath.Base(filepath.Dir(parent)) == fspath.AppDirName {
			return filepath.Join(clean, "overlay")
		}
	}
	return clean
}

// readPrivate reads a home-scoped tiers.toml through fspath.OpenPrivateRegular.
func readPrivate(path string) ([]byte, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// Parse builds the ladder from the bytes of the adapter manifest, the default
// layer and the override layer. A nil slice means the file is absent; a non-nil
// empty slice is a present, empty layer.
//
// The persona set is the set of persona.pi tables of adapterTOML (empty when it
// is nil). Each present layer is schema-checked on its own, then the layers are
// merged override over default and the merged ladder is checked; the first
// failure is returned. Each persona needs a tier assignment in the merged ladder.
func Parse(adapterTOML, defaultLayer, overrideLayer []byte) (*Ladder, error) {
	return ParseWithOverlay(adapterTOML, defaultLayer, overrideLayer, overlay.Overlay{})
}

// ParseWithOverlay adds the personas of a validated overlay to the composed
// ladder. Neither tier file may assign an overlay persona a binding.
func ParseWithOverlay(adapterTOML, defaultLayer, overrideLayer []byte, assets overlay.Overlay) (*Ladder, error) {
	return parseLayers(adapterTOML, []layerInput{
		{DefaultPath, defaultLayer, true},
		{OverridePath, overrideLayer, true},
	}, assets)
}

// parseLayers checks and merges layers in order over the persona set of
// adapterTOML and adds the overlay's add-mode personas. An append or override
// persona composes an existing persona and keeps its tier.
func parseLayers(adapterTOML []byte, layers []layerInput, assets overlay.Overlay) (*Ladder, error) {
	set, reviewers, err := personaSet(adapterTOML)
	if err != nil {
		return nil, err
	}
	names := sortedKeys(set)
	if len(names) > 0 && layers[0].data == nil {
		return nil, layerErr(DefaultPath, "missing default layer for persona %q", names[0])
	}

	m, err := mergeLayers(layers, set)
	if err != nil {
		return nil, err
	}
	if err := m.check(); err != nil {
		return nil, err
	}
	for _, name := range names {
		if _, ok := m.personas[name]; !ok {
			return nil, layerErr(AdapterPath, "persona %q has no tier assignment", name)
		}
	}
	l := &Ladder{reviewers: reviewers}
	m.fill(l)
	for _, asset := range assets.Assets {
		if asset.Kind != overlay.Persona || asset.Mode() != overlay.ModeAdd {
			continue
		}
		if err := l.addOverlayPersona(asset); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *Ladder) addOverlayPersona(asset overlay.Asset) error {
	manifest := "overlay.toml"
	if asset.Layer.Root != "" {
		manifest = filepath.Join(asset.Layer.Root, "overlay.toml")
	}
	if _, exists := l.personas[asset.Name]; exists {
		return layerErr(manifest, "persona %q shadows a core persona", asset.Name)
	}
	tier := asset.Metadata.Tier
	if strings.TrimSpace(tier) == "" {
		return layerErr(manifest, "persona %q must name a tier", asset.Name)
	}
	bindings, exists := l.tiers[tier]
	if !exists {
		return layerErr(manifest, "persona %q names unknown tier %q", asset.Name, tier)
	}
	for _, provider := range l.providers {
		if _, ok := bindings[provider]; !ok {
			return layerErr(manifest, "persona %q (tier %q) has no binding for provider %q", asset.Name, tier, provider)
		}
	}
	l.personas[asset.Name] = personaEntry{tier: tier}
	if l.overlayRoles == nil {
		l.overlayRoles = make(map[string]string)
	}
	l.overlayRoles[asset.Name] = asset.Metadata.Role
	if asset.Metadata.Role == "review" {
		l.reviewers[asset.Name] = true
	}
	return nil
}

// mergeLayers checks each present layer before merging it, in order.
func mergeLayers(layers []layerInput, set map[string]struct{}) (*merged, error) {
	m := newMerged()
	for _, in := range layers {
		if in.data == nil {
			continue
		}
		var raw map[string]any
		if _, err := toml.Decode(string(in.data), &raw); err != nil {
			return nil, fmt.Errorf("tiers: %s: %w", in.file, err)
		}
		if err := checkLayer(in.file, raw, set, in.committed); err != nil {
			return nil, err
		}
		m.merge(in.file, raw)
	}
	return m, nil
}

// personaSet returns the names of the adapter manifest's persona.pi tables.
// The contents of each persona table are ignored.
func personaSet(adapterTOML []byte) (map[string]struct{}, map[string]bool, error) {
	set := map[string]struct{}{}
	reviewers := map[string]bool{}
	if adapterTOML == nil {
		return set, reviewers, nil
	}
	var raw map[string]any
	if _, err := toml.Decode(string(adapterTOML), &raw); err != nil {
		return nil, nil, fmt.Errorf("tiers: %s: %w", AdapterPath, err)
	}
	persona, ok := raw["persona"]
	if !ok {
		return set, reviewers, nil
	}
	pt, ok := persona.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("tiers: %s: persona must be a table", AdapterPath)
	}
	pi, ok := pt["pi"]
	if !ok {
		return set, reviewers, nil
	}
	pit, ok := pi.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("tiers: %s: persona.pi must be a table", AdapterPath)
	}
	roles, _ := raw["roles"].(map[string]any)
	for _, name := range sortedKeys(pit) {
		_, ok := pit[name].(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("tiers: %s: persona.pi.%s must be a table", AdapterPath, name)
		}
		set[name] = struct{}{}
		if roles[name] == "review" {
			reviewers[name] = true
		}
	}
	return set, reviewers, nil
}
