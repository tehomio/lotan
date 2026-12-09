package adapters

import (
	"errors"
	"fmt"
	"os"

	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// overlayRefusal marks an overlay-specific render validation error while
// preserving the original diagnostic for install and verify.
type overlayRefusal struct{ error }

func (r overlayRefusal) Unwrap() error { return r.error }

// IsOverlayRefusal distinguishes invalid overlay inputs from operational
// failures preparing the repository's expected render.
func IsOverlayRefusal(err error) bool {
	var load *overlay.LoadError
	var render overlayRefusal
	return errors.As(err, &load) || errors.As(err, &render)
}

// RenderRepo returns the core adapters and the additive outputs for root. The
// inputs include all core payload paths, so the overlay destination index
// reserves both the payload's paths and every resolved core adapter target.
// No destination is written here.
func RenderRepo(root string, entries []archive.Entry, override []byte) ([]archive.Entry, error) {
	r, sources, err := newRenderer(entries, override)
	if err != nil {
		return nil, err
	}
	if err := r.addCore(sources); err != nil {
		return nil, err
	}
	index := overlay.CoreIndex{Destinations: make([]string, 0, len(entries)+len(r.out))}
	for _, e := range entries {
		index.Destinations = append(index.Destinations, e.Path)
	}
	for _, e := range r.out {
		index.Destinations = append(index.Destinations, e.Path)
	}
	assets, err := overlay.Load(root, index)
	var rootErr *os.PathError
	if errors.As(err, &rootErr) && rootErr.Path == root && errors.Is(err, os.ErrNotExist) {
		// A nonexistent target has no repo inputs; the install itself still
		// requires the root to exist.
		return r.sortedOutput(), nil
	}
	if err != nil {
		return nil, err
	}
	if len(assets.Assets) != 0 {
		if err := r.addOverlay(root, override, assets); err != nil {
			return nil, err
		}
	}
	return r.sortedOutput(), nil
}

func (r *renderer) addOverlay(root string, override []byte, assets overlay.Overlay) error {
	cfg, _, err := loadInputs(r.byPath)
	if err != nil {
		return err
	}
	for _, asset := range assets.Assets {
		if asset.Kind == overlay.Persona {
			if _, core := r.bindings[asset.Name]; core {
				return overlayRefusal{fmt.Errorf("overlay: %q shadows core persona %q", asset.Source, asset.Name)}
			}
			r.descs[asset.Name] = asset.Metadata.Description
		}
	}
	// newRenderer already validated the same core ladder and override, so
	// any new binding refusal here is due to the overlay personas.
	if err := resolveTierBindings(r.byPath, cfg, override, assets, r.bindings); err != nil {
		return overlayRefusal{err}
	}
	for _, asset := range assets.Assets {
		if asset.Kind == overlay.Persona && asset.Metadata.ExcludeTools != "" {
			// Same metadata shape as a core persona's excludeTools in adapter.toml.
			b := r.bindings[asset.Name]
			b.keys = append(b.keys, "excludeTools")
			if b.vals == nil {
				b.vals = table{}
			}
			b.vals["excludeTools"] = asset.Metadata.ExcludeTools
			r.bindings[asset.Name] = b
		}
	}

	repo, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()
	for _, asset := range assets.Assets {
		// Scripts run from their overlay source. Copying one into the core
		// script root would let a later payload build bundle it.
		if asset.Kind == overlay.Script {
			continue
		}
		content, err := r.renderAsset(repo, asset)
		if err != nil {
			return fmt.Errorf("overlay: %q: %w", asset.Source, err)
		}
		r.out = append(r.out, archive.Entry{Path: asset.Destination, Content: content})
		if asset.Kind == overlay.Persona && r.patterns["agy"] != "" {
			if err := r.addAgy(asset.Name, asset.Source, asset.Metadata.Role); err != nil {
				return overlayRefusal{err}
			}
		}
	}
	return nil
}

func (r *renderer) renderAsset(repo *os.Root, asset overlay.Asset) ([]byte, error) {
	if asset.Kind != overlay.Formula {
		content, err := r.renderOne(string(asset.Kind), asset.Name, asset.Source, asset.Destination)
		if err != nil {
			return nil, overlayRefusal{err}
		}
		return []byte(content), nil
	}
	body, err := repo.ReadFile(asset.Source)
	if err != nil {
		return nil, err
	}
	return append([]byte(overlay.OverlaySourceMarker+asset.Source+"\n"), body...), nil
}
