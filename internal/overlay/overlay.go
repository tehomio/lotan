// Package overlay loads the layered overlay trees: the user-global
// ~/.shachar/overlay, the repository's committed .agents/overlay and the
// repository's home-local ~/.shachar/repos/<key>/overlay, in that order.
// By default (mode = "add") an asset never replaces a core asset or an
// earlier layer's asset, nor shares a render destination with one. An entry
// may opt into mode = "append" (skills, workflows, personas) or
// mode = "override" (skills, workflows, personas, formulas), which require an
// existing target in core or an earlier layer; scripts are add-only.
// Each tree holds skills/*.md, workflows/*.md, personas/*.md,
// formulas/*.formula.toml, scripts/*.py, and an optional deploy/ directory
// whose contents are interpreted by the deploy adapter, not this package.
// In overlay.toml, [<kind>.<name>] declares each file asset's description and
// optional mode. An append or override entry declares only its mode, plus
// exclude_tools for a persona.
// Persona entries also set role (author or review) and tier, and can set model,
// effort, exclude_tools, package_owner, and owns (repository-relative path
// prefixes). Each personas/<name>/evals/ directory holds non-rendered companion
// files and is walked for symlinks only.
// Materialized formulas start with "# shachar-overlay-source: <overlay path>"
// (or, once the rename lands, "# lotan-overlay-source: <overlay path>"); both
// spellings are recognised.
package overlay

import (
	"bytes"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
)

// RootPath is the repository-relative overlay root.
const RootPath = ".agents/overlay"

// The overlay source markers. A materialized formula's first line starts with
// one of them. Both spellings are recognised everywhere; OverlaySourceMarker is
// the one emitted, and is the legacy spelling until the rename flips it.
const (
	// LotanOverlaySourceMarker is the 24-byte lotan spelling.
	LotanOverlaySourceMarker = "# lotan-overlay-source: "
	// LegacyOverlaySourceMarker is the 26-byte pre-rename spelling.
	LegacyOverlaySourceMarker = "# shachar-overlay-source: "
	// OverlaySourceMarker prefixes the first line of a materialized overlay formula.
	OverlaySourceMarker = LegacyOverlaySourceMarker
)

// SourceMarkerOf returns the overlay source marker content begins with, or ""
// when it begins with neither spelling.
func SourceMarkerOf(content []byte) string {
	for _, m := range []string{LotanOverlaySourceMarker, LegacyOverlaySourceMarker} {
		if bytes.HasPrefix(content, []byte(m)) {
			return m
		}
	}
	return ""
}

// HasOverlaySourceMarker reports whether the file begins with either source marker.
func HasOverlaySourceMarker(content []byte) bool { return SourceMarkerOf(content) != "" }

// The overlay composition markers an append or override adapter carries before
// each composed body: "<!-- <product>-overlay-<mode>: <layer>:<source> -->".
// Both product spellings are recognised; CompositionMarker emits the legacy
// one until the rename flips it.
const (
	lotanCompositionPrefix  = "<!-- lotan-overlay-"
	legacyCompositionPrefix = "<!-- shachar-overlay-"
)

// CompositionMarker is the line that precedes a composed body of the given
// mode (ModeAppend or ModeOverride) from the layer and source.
func CompositionMarker(mode, layer, source string) string {
	return legacyCompositionPrefix + mode + ": " + layer + ":" + source + " -->"
}

// ParseCompositionMarker returns the mode, layer and source of a composition
// marker line in either product spelling, and false for any other line.
func ParseCompositionMarker(line string) (mode, layer, source string, ok bool) {
	rest, found := strings.CutPrefix(line, lotanCompositionPrefix)
	if !found {
		rest, found = strings.CutPrefix(line, legacyCompositionPrefix)
	}
	if !found {
		return "", "", "", false
	}
	rest, found = strings.CutSuffix(rest, " -->")
	if !found {
		return "", "", "", false
	}
	mode, ref, found := strings.Cut(rest, ": ")
	if !found || (mode != ModeAppend && mode != ModeOverride) {
		return "", "", "", false
	}
	layer, source, found = strings.Cut(ref, ":")
	if !found || layer == "" || source == "" {
		return "", "", "", false
	}
	return mode, layer, source, true
}

// Kind is an overlay manifest table and source directory name.
type Kind string

const (
	Skill    Kind = "skills"
	Workflow Kind = "workflows"
	Persona  Kind = "personas"
	Formula  Kind = "formulas"
	Script   Kind = "scripts"
)

type layout struct {
	suffix      string
	destination string
}

var layouts = map[Kind]layout{
	Skill:    {".md", ".agents/skills/%s/SKILL.md"},
	Workflow: {".md", ".agents/skills/%s/SKILL.md"},
	// The persona document is the canonical destination for all output keyed
	// by that persona name, including its settings and profile entries.
	Persona: {".md", ".agents/agents/%s.md"},
	Formula: {".formula.toml", ".beads/formulas/%s.formula.toml"},
	Script:  {".py", ".shachar/scripts/%s.py"},
}

var assetName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

const manifestName = "overlay.toml"

// CoreIndex lists the slash-separated repository-relative render destinations
// reserved by core assets, irrespective of their kinds or source locations.
// An empty index leaves core unknown: add assets are not checked against core
// and append or override targets are checked only against earlier layers'
// add assets when the index is non-empty.
type CoreIndex struct {
	Destinations []string
}

// Asset is a validated file and its manifest metadata. Destination is a
// slash-separated path relative to the repository root. Source is the display
// path: repository-relative for the repo layer, the slash-separated absolute
// file path for a home layer. Rel is the file relative to Layer.Root.
type Asset struct {
	Kind        Kind
	Name        string
	Source      string
	Destination string
	Metadata    Metadata
	Layer       LayerSpec
	Rel         string
}

// Mode is the asset's effective composition mode; an unset mode is ModeAdd.
func (a Asset) Mode() string {
	if a.Metadata.Mode == "" {
		return ModeAdd
	}
	return a.Metadata.Mode
}

// Overlay contains the file assets in layer order (global, repo, home-local),
// each layer in source path order, and the presence of the repository's
// deploy/. Only a persona with Metadata.PackageOwner set registers ownership.
type Overlay struct {
	Assets    []Asset
	HasDeploy bool
}

// ErrorCode classifies a load refusal.
type ErrorCode string

const (
	InvalidPath     ErrorCode = "invalid-path"
	InvalidName     ErrorCode = "invalid-name"
	InvalidManifest ErrorCode = "invalid-manifest"
	MissingEntry    ErrorCode = "missing-entry"
	MissingFile     ErrorCode = "missing-file"
	MissingTier     ErrorCode = "missing-tier"
	InvalidOwner    ErrorCode = "invalid-owner"
	Shadowing       ErrorCode = "shadowing"
	MissingTarget   ErrorCode = "missing-target"
)

// LoadError describes one refusal and the repository-relative path it concerns.
type LoadError struct {
	Code   ErrorCode
	Path   string
	Detail string
}

func (e *LoadError) Error() string {
	return fmt.Sprintf("overlay: %q: %s", e.Path, e.Detail)
}

// Load discovers and validates the repository overlay alone without writing
// anything. A missing overlay is valid. The caller validates tiers against its
// effective ladder. Use LoadLayered for the global and home-local layers.
func Load(repoRoot string, core CoreIndex) (Overlay, error) {
	return LoadLayered(Layers("", repoRoot, ""), core)
}

func discover(tree fs.FS, spec LayerSpec) (result Overlay, hasManifest bool, err error) {
	err = fs.WalkDir(tree, ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return err
		}
		source := spec.display(rel)
		if entry.Type()&fs.ModeSymlink != 0 {
			return &LoadError{InvalidPath, source, "symlinks are not allowed"}
		}
		dir, file, nested := strings.Cut(rel, "/")
		if dir == "deploy" {
			if !nested {
				if !entry.IsDir() {
					return &LoadError{InvalidPath, source, "deploy must be a directory"}
				}
				if spec.Name != LayerRepo {
					return &LoadError{InvalidPath, source, "deploy is only allowed in the repository overlay"}
				}
				result.HasDeploy = true
			}
			return nil // walk for symlinks, but do not interpret deploy content
		}
		if Kind(dir) == Persona && nested {
			// personas/<name>/evals/ holds non-rendered companion files. Walk
			// them for symlinks above, but never publish them as assets.
			stem, sub, _ := strings.Cut(file, "/")
			if sub == "" && entry.IsDir() || sub == "evals" && entry.IsDir() || strings.HasPrefix(sub, "evals/") {
				if !assetName.MatchString(stem) {
					return &LoadError{InvalidName, source, "expected a persona name matching ^[a-z0-9][a-z0-9-]*$"}
				}
				return nil
			}
		}
		if rel == manifestName && entry.Type().IsRegular() {
			hasManifest = true
			return nil
		}
		kind := Kind(dir)
		pattern, ok := layouts[kind]
		if ok && !nested && entry.IsDir() {
			return nil
		}
		if !ok || !nested || !entry.Type().IsRegular() || strings.Contains(file, "/") {
			return &LoadError{InvalidPath, source, "not an overlay asset path"}
		}
		name, ok := strings.CutSuffix(file, pattern.suffix)
		if !ok || !assetName.MatchString(name) {
			return &LoadError{InvalidName, source, "expected a name matching ^[a-z0-9][a-z0-9-]*$ followed by " + pattern.suffix}
		}
		result.Assets = append(result.Assets, Asset{
			Kind: kind, Name: name, Source: source, Destination: fmt.Sprintf(pattern.destination, name),
			Layer: spec, Rel: rel,
		})
		return nil
	})
	return result, hasManifest, err
}
