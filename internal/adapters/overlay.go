package adapters

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/lifecycleconfig"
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

// RenderRepo returns the core adapters and the outputs of the repository
// overlay for root (RenderRepoLayered with the repository layer alone).
func RenderRepo(root string, entries []archive.Entry, override []byte) ([]archive.Entry, error) {
	return RenderRepoLayered(RepoOptions{Root: root}, entries, override)
}

// RepoOptions names the overlay layers of one repository render. A blank
// GlobalDir (the user's ~/.lotan), Root (the checkout's .agents/overlay/,
// blank for an explicit stealth render) or RepoHomeDir (~/.lotan/repos/<key>)
// skips its layer.
//
// A non-blank CoreRoot renders for stealth mode (RenderStealth): the core
// payload lives under CoreRoot rather than in the checkout, so every core
// pointer stub names its source by the absolute CoreRoot/.lotan/... path.
type RepoOptions struct {
	Root        string
	GlobalDir   string
	RepoHomeDir string
	CoreRoot    string
}

// RenderStealth is RenderRepoLayered for a stealth repository whose core
// payload is installed under opts.CoreRoot (required): unmodified core
// pointer stubs name absolute CoreRoot/.lotan/... sources, global and
// home-local add overlays already name their absolute source files, and
// append/override adapters carry their composed bodies inline. The outputs are
// meant for the repository's rendered root, never the checkout.
func RenderStealth(opts RepoOptions, entries []archive.Entry, override []byte) ([]archive.Entry, error) {
	if opts.CoreRoot == "" || !filepath.IsAbs(opts.CoreRoot) {
		return nil, fmt.Errorf("adapters: stealth render needs an absolute core root, got %q", opts.CoreRoot)
	}
	return RenderRepoLayered(opts, entries, override)
}

// RenderRepoLayered returns the core adapters and the outputs of the layered
// overlay (overlay.Layers). The inputs include all core payload paths, so the
// overlay destination index reserves both the payload's paths and every
// resolved core adapter target. An add asset renders a pointer stub to its
// source; append and override assets rewrite their target's adapter with the
// composed body inlined (see composeBodies). No destination is written here.
func RenderRepoLayered(opts RepoOptions, entries []archive.Entry, override []byte) ([]archive.Entry, error) {
	root := opts.Root
	r, sources, err := newRenderer(entries, override)
	if err != nil {
		return nil, err
	}
	r.miroEnabled = resolveMiroEnabled(opts)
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
	assets, err := overlay.LoadLayered(overlay.Layers(opts.GlobalDir, root, opts.RepoHomeDir), index)
	var rootErr *os.PathError
	if root != "" && errors.As(err, &rootErr) && rootErr.Path == filepath.Clean(root) && errors.Is(err, os.ErrNotExist) {
		// A nonexistent target has no repo inputs; the install itself still
		// requires the root to exist.
		return r.absolutePointers(opts.CoreRoot), nil
	}
	if err != nil {
		return nil, err
	}
	if len(assets.Assets) != 0 {
		if err := r.addOverlay(override, assets); err != nil {
			return nil, err
		}
	}
	return r.absolutePointers(opts.CoreRoot), nil
}

// resolveMiroEnabled resolves [architecture.miro] enabled across the same
// layers as RenderRepoLayered. A missing or non-directory .agents/ in opts.Root
// is skipped so overlay.LoadLayered reports any overlay topology refusal; an
// absent lifecycle.toml in GlobalDir or RepoHomeDir is skipped before calling
// lifecycleconfig so private-subtree checks only apply when a file exists. Any
// invalid lifecycle declaration fails safe to false so `lotan verify` still
// reaches its structured lifecycle and overlay refusal checks.
func resolveMiroEnabled(opts RepoOptions) bool {
	repoRoot := opts.Root
	if repoRoot != "" {
		if info, err := os.Stat(filepath.Join(repoRoot, ".agents")); err != nil || !info.IsDir() {
			repoRoot = ""
		}
	}
	globalDir := opts.GlobalDir
	if globalDir != "" {
		if _, err := os.Lstat(filepath.Join(globalDir, "lifecycle.toml")); errors.Is(err, os.ErrNotExist) {
			globalDir = ""
		}
	}
	repoHomeDir := opts.RepoHomeDir
	if repoHomeDir != "" {
		if _, err := os.Lstat(filepath.Join(repoHomeDir, "lifecycle.toml")); errors.Is(err, os.ErrNotExist) {
			repoHomeDir = ""
		}
	}
	coreRoot := opts.CoreRoot
	if coreRoot == "" {
		coreRoot = repoRoot
	}
	if coreRoot == "" && globalDir == "" && repoRoot == "" && repoHomeDir == "" {
		return false
	}
	arch, err := lifecycleconfig.ResolveArchitectureLayered(lifecycleconfig.ResolveOptions{
		CoreRoot:    coreRoot,
		GlobalDir:   globalDir,
		RepoRoot:    repoRoot,
		RepoHomeDir: repoHomeDir,
	})
	if err != nil {
		return false
	}
	return arch.Miro.Enabled.Value
}

// corePointer matches a repository-relative core source on a pointer line: a
// code span opening with the core directory (.lotan/)
// or a relative Markdown link target to it.
var corePointer = regexp.MustCompile("(`|\\]\\()(?:\\.\\./)*\\.lotan/")

// absolutePointers returns the sorted outputs with every core pointer line
// naming coreRoot/.lotan/... instead of .lotan/...; a blank coreRoot
// leaves them as rendered.
func (r *renderer) absolutePointers(coreRoot string) []archive.Entry {
	out := r.sortedOutput()
	if coreRoot == "" {
		return out
	}
	abs := filepath.ToSlash(filepath.Join(coreRoot, lotanCore)) + "/"
	for i, e := range out {
		out[i].Content = pointerLine.ReplaceAllFunc(e.Content, func(line []byte) []byte {
			line = sourceFallbackHint.ReplaceAll(line, nil)
			return corePointer.ReplaceAll(line, []byte("${1}"+strings.ReplaceAll(abs, "$", "$$")))
		})
	}
	return out
}

func (r *renderer) addOverlay(override []byte, assets overlay.Overlay) error {
	cfg, _, err := loadInputs(r.byPath)
	if err != nil {
		return err
	}
	for _, asset := range assets.Assets {
		if asset.Kind == overlay.Persona && asset.Mode() == overlay.ModeAdd {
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
			if err := r.setExcludeTools(asset); err != nil {
				return err
			}
		}
	}

	composed := map[string][]overlay.Asset{}
	var order []string
	agyComposed := map[string][]overlay.Asset{}
	var agyOrder []string
	for _, asset := range assets.Assets {
		// Scripts run from their overlay source. Copying one into the core
		// script root would let a later payload build bundle it.
		if asset.Kind == overlay.Script {
			continue
		}
		if asset.Mode() != overlay.ModeAdd {
			if asset.Kind == overlay.Formula {
				return overlayRefusal{fmt.Errorf("overlay: %q: formula override is not supported by the installer yet", asset.Source)}
			}
			if _, seen := composed[asset.Destination]; !seen {
				order = append(order, asset.Destination)
			}
			composed[asset.Destination] = append(composed[asset.Destination], asset)
			if asset.Kind == overlay.Persona && r.patterns["agy"] != "" {
				agyDest := strings.Replace(r.patterns["agy"], "{name}", asset.Name, 1)
				if _, seen := agyComposed[agyDest]; !seen {
					agyOrder = append(agyOrder, agyDest)
				}
				agyComposed[agyDest] = append(agyComposed[agyDest], asset)
			}
			continue
		}
		content, err := r.renderAsset(asset)
		if err != nil {
			return fmt.Errorf("overlay: %q: %w", asset.Source, err)
		}
		r.owners[asset.Destination] = "overlay:" + asset.Source
		r.out = append(r.out, archive.Entry{Path: asset.Destination, Content: content})
		if asset.Kind == overlay.Persona && r.patterns["agy"] != "" {
			if err := r.addAgy(asset.Name, asset.Source, asset.Metadata.Role); err != nil {
				return overlayRefusal{err}
			}
		}
	}
	for _, dest := range order {
		if err := r.compose(dest, composed[dest], assets); err != nil {
			return err
		}
	}
	for _, dest := range agyOrder {
		if err := r.composeAgy(dest, agyComposed[dest], assets); err != nil {
			return err
		}
	}
	return nil
}

// setExcludeTools applies a persona entry's exclude_tools over the binding's
// metadata, the same shape as a core persona's excludeTools in adapter.toml.
// No layer may drop edit or write from a core review persona's exclusions: a
// read-only review seat stays read-only.
func (r *renderer) setExcludeTools(asset overlay.Asset) error {
	b := r.bindings[asset.Name]
	if current, ok := b.vals["excludeTools"].(string); ok && asset.Mode() != overlay.ModeAdd && r.roles[asset.Name] == "review" {
		have, want := toolSet(asset.Metadata.ExcludeTools), toolSet(current)
		for _, tool := range []string{"edit", "write"} {
			if want[tool] && !have[tool] {
				return overlayRefusal{fmt.Errorf("overlay: %q: exclude_tools must keep %q excluded for review persona %q", asset.Source, tool, asset.Name)}
			}
		}
	}
	if !slices.Contains(b.keys, "excludeTools") {
		b.keys = append(b.keys, "excludeTools")
	}
	if b.vals == nil {
		b.vals = table{}
	}
	b.vals["excludeTools"] = asset.Metadata.ExcludeTools
	r.bindings[asset.Name] = b
	return nil
}

func toolSet(list string) map[string]bool {
	set := map[string]bool{}
	for _, tool := range strings.Split(list, ",") {
		set[strings.TrimSpace(tool)] = true
	}
	return set
}

func (r *renderer) renderAsset(asset overlay.Asset) ([]byte, error) {
	if asset.Kind != overlay.Formula {
		content, err := r.renderOne(string(asset.Kind), asset.Name, asset.Source, asset.Destination)
		if err != nil {
			return nil, overlayRefusal{err}
		}
		return []byte(content), nil
	}
	body, err := overlay.ReadAsset(asset)
	if err != nil {
		return nil, err
	}
	return append([]byte(overlay.OverlaySourceMarker+asset.Source+"\n"), body...), nil
}

// sourceFallbackHint is the worktree hint (" (or `~/.lotan/personas/<name>.md`
// if `.lotan/` is absent in a worktree)") a repo-scope agy pointer carries;
// absolute stealth pointers drop it.
var sourceFallbackHint = regexp.MustCompile(" \\(or `~/\\.lotan/[^`]*` if `\\.lotan/` is absent in a worktree\\)")

// pointerLine is the template line naming the canonical source; a composed
// adapter carries the body in its place.
var pointerLine = regexp.MustCompile(`(?m)^Read .* now and follow it exactly\.\n\n?`)

// compose rewrites the adapter at dest, the target of the append and
// override assets steps (in layer order), with the composed body inlined
// after the generated header: the target's source body without frontmatter,
// then for each append "<!-- lotan-overlay-append: <layer>:<source> -->"
// and its body, while an override replaces everything so far with
// "<!-- lotan-overlay-override: <layer>:<source> -->" and its body.
func (r *renderer) compose(dest string, steps []overlay.Asset, assets overlay.Overlay) error {
	i := slices.IndexFunc(r.out, func(e archive.Entry) bool { return e.Path == dest })
	if i < 0 {
		return overlayRefusal{&overlay.LoadError{Code: overlay.MissingTarget, Path: steps[0].Source,
			Detail: fmt.Sprintf("%s target %q is not a rendered adapter", steps[0].Mode(), dest)}}
	}
	var header string
	var body []byte
	owner := r.owners[dest]
	if src, ok := strings.CutPrefix(owner, "overlay:"); ok {
		j := slices.IndexFunc(assets.Assets, func(a overlay.Asset) bool { return a.Source == src })
		target := assets.Assets[j]
		content, err := r.renderOne(string(target.Kind), target.Name, target.Source, dest)
		if err != nil {
			return overlayRefusal{err}
		}
		if body, err = overlay.ReadAsset(target); err != nil {
			return fmt.Errorf("overlay: %q: %w", target.Source, err)
		}
		header = content
	} else {
		kind, name, _ := strings.Cut(owner, ":")
		content, err := r.renderOne(kind, name, "", dest)
		if err != nil {
			return err
		}
		header, body = content, r.byPath[lotanCore+"/"+kind+"/"+name+".md"]
	}
	text, err := composeSteps(body, steps)
	if err != nil {
		return err
	}
	header = pointerLine.ReplaceAllLiteralString(header, "")
	content := strings.TrimRight(header, "\n") + "\n\n" + text + "\n"
	r.out[i].Content = []byte(content)
	return nil
}

// composeAgy rewrites the rendered agy persona adapter at dest with the
// composed body inlined after its generated header, preserving its YAML
// frontmatter (including read-only review tools), GeneratedMarker, and
// Context brief.
func (r *renderer) composeAgy(dest string, steps []overlay.Asset, assets overlay.Overlay) error {
	i := slices.IndexFunc(r.out, func(e archive.Entry) bool { return e.Path == dest })
	if i < 0 {
		return overlayRefusal{&overlay.LoadError{Code: overlay.MissingTarget, Path: steps[0].Source,
			Detail: fmt.Sprintf("%s target %q is not a rendered adapter", steps[0].Mode(), dest)}}
	}
	var body []byte
	var err error
	if src, ok := strings.CutPrefix(r.owners[steps[0].Destination], "overlay:"); ok {
		j := slices.IndexFunc(assets.Assets, func(a overlay.Asset) bool { return a.Source == src })
		target := assets.Assets[j]
		if body, err = overlay.ReadAsset(target); err != nil {
			return fmt.Errorf("overlay: %q: %w", target.Source, err)
		}
	} else {
		body = r.byPath[lotanCore+"/personas/"+steps[0].Name+".md"]
	}
	text, err := composeSteps(body, steps)
	if err != nil {
		return err
	}
	header := pointerLine.ReplaceAllLiteralString(string(r.out[i].Content), "")
	content := strings.TrimRight(header, "\n") + "\n\n" + text + "\n"
	r.out[i].Content = []byte(content)
	return nil
}

func composeSteps(base []byte, steps []overlay.Asset) (string, error) {
	text := stripFrontmatter(base)
	for _, step := range steps {
		addendum, err := overlay.ReadAsset(step)
		if err != nil {
			return "", fmt.Errorf("overlay: %q: %w", step.Source, err)
		}
		marker := overlay.CompositionMarker(step.Mode(), step.Layer.Name, step.Source) + "\n\n"
		if step.Mode() == overlay.ModeOverride {
			text = marker + stripFrontmatter(addendum)
			continue
		}
		text = text + "\n\n" + marker + stripFrontmatter(addendum)
	}
	return text, nil
}

// stripFrontmatter returns a source body without a leading "---" YAML block
// and without trailing newlines.
func stripFrontmatter(b []byte) string {
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	if rest, ok := strings.CutPrefix(s, "---\n"); ok {
		if _, after, found := strings.Cut(rest, "\n---\n"); found {
			s = strings.TrimLeft(after, "\n")
		}
	}
	return strings.TrimRight(s, "\n")
}
