package tiers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/overlay"
)

// Load reads whichever of AdapterPath, DefaultPath and OverridePath exist under
// the checkout root and returns the validated ladder (see Parse). A missing file
// is absent; any other read error is returned. A non-empty persona set requires
// the default layer.
func Load(root string) (*Ladder, error) {
	var layers [3][]byte
	for i, p := range []string{AdapterPath, DefaultPath, OverridePath} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(p)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("tiers: read %s: %w", p, err)
		}
		layers[i] = data
	}
	assets, err := overlay.Load(root, overlay.CoreIndex{})
	var rootErr *os.PathError
	if errors.As(err, &rootErr) && rootErr.Path == root && errors.Is(err, fs.ErrNotExist) {
		return Parse(layers[0], layers[1], layers[2])
	}
	if err != nil {
		return nil, err
	}
	l, err := ParseWithOverlay(layers[0], layers[1], layers[2], assets)
	if err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("tiers: resolve root: %w", err)
	}
	l.agy = &agyState{root: absRoot}
	return l, nil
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
	set, reviewers, err := personaSet(adapterTOML)
	if err != nil {
		return nil, err
	}
	names := sortedKeys(set)
	if len(names) > 0 && defaultLayer == nil {
		return nil, layerErr(DefaultPath, "missing default layer for persona %q", names[0])
	}

	m, err := mergeLayers(defaultLayer, overrideLayer, set)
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
		if asset.Kind != overlay.Persona {
			continue
		}
		if err := l.addOverlayPersona(asset); err != nil {
			return nil, err
		}
	}
	return l, nil
}

func (l *Ladder) addOverlayPersona(asset overlay.Asset) error {
	manifest := overlay.RootPath + "/overlay.toml"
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

// mergeLayers checks each present layer before merging it, default first.
func mergeLayers(defaultLayer, overrideLayer []byte, set map[string]struct{}) (*merged, error) {
	m := newMerged()
	for _, in := range []struct {
		file string
		data []byte
	}{{DefaultPath, defaultLayer}, {OverridePath, overrideLayer}} {
		if in.data == nil {
			continue
		}
		var raw map[string]any
		if _, err := toml.Decode(string(in.data), &raw); err != nil {
			return nil, fmt.Errorf("tiers: %s: %w", in.file, err)
		}
		if err := checkLayer(in.file, raw, set); err != nil {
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
