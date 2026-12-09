// Package overlay loads a repository's additive-only .agents/overlay tree.
// Overlay assets never replace core assets or share a render destination.
// The tree holds skills/*.md, workflows/*.md, personas/*.md,
// formulas/*.formula.toml, scripts/*.py, and an optional deploy/ directory
// whose contents are interpreted by the deploy adapter, not this package.
// In overlay.toml, [<kind>.<name>] declares each file asset's description.
// Persona entries also set role (author or review) and tier, and can set model,
// effort, exclude_tools, package_owner, and owns (repository-relative path
// prefixes). Each personas/<name>/evals/ directory holds non-rendered companion
// files and is walked for symlinks only.
// Materialized formulas start with "# shachar-overlay-source: <overlay path>".
package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
)

// RootPath is the repository-relative overlay root.
const RootPath = ".agents/overlay"

// OverlaySourceMarker prefixes the first line of a materialized overlay formula.
const OverlaySourceMarker = "# shachar-overlay-source: "

// HasOverlaySourceMarker reports whether the file begins with the source marker.
func HasOverlaySourceMarker(content []byte) bool {
	return bytes.HasPrefix(content, []byte(OverlaySourceMarker))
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
type CoreIndex struct {
	Destinations []string
}

// Asset is a validated file and its manifest metadata. Source and Destination
// are slash-separated paths relative to the repository root.
type Asset struct {
	Kind        Kind
	Name        string
	Source      string
	Destination string
	Metadata    Metadata
}

// Overlay contains the file assets in source path order and the presence of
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

// Load discovers and validates the overlay without writing anything. A missing
// overlay is valid. The caller validates tiers against its effective ladder.
func Load(repoRoot string, core CoreIndex) (Overlay, error) {
	repo, err := os.OpenRoot(repoRoot)
	if err != nil {
		return Overlay{}, err
	}
	defer func() { _ = repo.Close() }()
	// Check both components without following a symlink, including a dangling
	// one. A linked .agents directory must not hide an overlay.
	for _, dir := range []string{".agents", RootPath} {
		info, err := repo.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return Overlay{}, nil
		}
		if err != nil {
			return Overlay{}, err
		}
		if !info.IsDir() {
			return Overlay{}, &LoadError{InvalidPath, dir, "must be a directory, not a symlink or file"}
		}
	}
	root, err := repo.OpenRoot(RootPath)
	if err != nil {
		return Overlay{}, err
	}
	defer func() { _ = root.Close() }()

	result, hasManifest, err := discover(root.FS())
	if err != nil {
		return Overlay{}, err
	}
	var entries map[Kind]map[string]Metadata
	if hasManifest {
		entries, err = readManifest(root)
		if err != nil {
			return Overlay{}, err
		}
	}
	destinations := make(map[string]string, len(core.Destinations)+len(result.Assets))
	for _, dest := range core.Destinations {
		destinations[path.Clean(dest)] = "core"
	}
	for i := range result.Assets {
		asset := &result.Assets[i]
		metadata, ok := entries[asset.Kind][asset.Name]
		if !ok {
			return Overlay{}, &LoadError{MissingEntry, asset.Source, "missing manifest entry"}
		}
		if prior, occupied := destinations[asset.Destination]; occupied {
			return Overlay{}, &LoadError{Shadowing, asset.Source,
				fmt.Sprintf("destination %q already reserved by %q", asset.Destination, prior)}
		}
		destinations[asset.Destination] = asset.Source
		asset.Metadata = metadata
		delete(entries[asset.Kind], asset.Name)
	}
	if err := checkMissingFiles(entries); err != nil {
		return Overlay{}, err
	}
	return result, nil
}

func discover(tree fs.FS) (result Overlay, hasManifest bool, err error) {
	err = fs.WalkDir(tree, ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || rel == "." {
			return err
		}
		source := path.Join(RootPath, rel)
		if entry.Type()&fs.ModeSymlink != 0 {
			return &LoadError{InvalidPath, source, "symlinks are not allowed"}
		}
		dir, file, nested := strings.Cut(rel, "/")
		if dir == "deploy" {
			if !nested {
				if !entry.IsDir() {
					return &LoadError{InvalidPath, source, "deploy must be a directory"}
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
		})
		return nil
	})
	return result, hasManifest, err
}
