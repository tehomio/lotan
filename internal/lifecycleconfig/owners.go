package lifecycleconfig

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// uxPersona is the core persona bound to the effective ux.paths.
const uxPersona = "ux-designer"

func resolveOwners(globalDir, repoHomeDir string, core []any, ux UX) ([]Owner, error) {
	owners := make([]Owner, 0, len(core))
	names := make(map[string]bool)
	for _, item := range core {
		entry := item.(map[string]any) // validated with the core declaration
		name := text(entry["persona"])
		if names[name] {
			return nil, fmt.Errorf("%s: duplicate package owner", coreFile)
		}
		names[name] = true
		owners = append(owners, Owner{name, text(entry["engineer_tier"]), texts(entry["paths"]), Core})
	}

	var err error
	if owners, err = appendOverlayOwners(globalDir, repoHomeDir, owners, names); err != nil {
		return nil, err
	}
	if owner := uxOwner(ux); owner != nil {
		for _, existing := range owners {
			if existing.Persona == owner.Persona {
				return nil, fmt.Errorf("duplicate %s package owner: [ux].paths binds it, so %s must not register it", uxPersona, overlayFile)
			}
		}
		owners = append(owners, *owner)
	}
	return owners, nil
}

// appendOverlayOwners adds the owners registered in the user overlay manifests
// (GlobalDir/overlay.toml, then RepoHomeDir/overlay.toml).
func appendOverlayOwners(globalDir, repoHomeDir string, owners []Owner, names map[string]bool) ([]Owner, error) {
	for _, spec := range []struct {
		source Source
		dir    string
	}{
		{Global, globalDir},
		{HomeLocal, repoHomeDir},
	} {
		if spec.dir == "" {
			continue
		}
		path := filepath.Join(spec.dir, overlayFile)
		manifest, keys, err := readFile(path, path, false)
		if err != nil {
			return nil, err
		}
		if _, ok := manifest["personas"]; !ok {
			continue
		}
		personas := manifest.child("personas")
		if personas == nil {
			return nil, fmt.Errorf("%s: personas must be a table", path)
		}
		// TOML's key metadata retains declaration order, including implied tables
		// from dotted keys. Visit each persona once, in that order as in Python.
		visited := make(map[string]bool)
		for _, key := range keys {
			if len(key) < 2 || key[0] != "personas" || visited[key[1]] {
				continue
			}
			name := key[1]
			visited[name] = true
			owner, err := overlayOwner(path, name, personas[name], names[name], spec.source)
			if err != nil {
				return nil, err
			}
			if owner != nil {
				names[name] = true
				owners = append(owners, *owner)
			}
		}
	}
	return owners, nil
}

func overlayOwner(manifestPath, name string, value any, clash bool, source Source) (*Owner, error) {
	where := fmt.Sprintf("%s: persona %q", manifestPath, name)
	entry, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: invalid persona table or package_owner flag", where)
	}
	flag, found := entry["package_owner"]
	if !found {
		return nil, nil
	}
	registered, ok := flag.(bool)
	if !ok {
		return nil, fmt.Errorf("%s: invalid persona table or package_owner flag", where)
	}
	if !registered {
		return nil, nil
	}
	if !personaName.MatchString(name) || clash {
		return nil, fmt.Errorf("%s: invalid owner name or core owner clash", where)
	}
	if !nonBlank(text(entry["tier"])) {
		return nil, fmt.Errorf("%s: package owner requires a tier", where)
	}
	paths := texts(entry["owns"])
	if !validOwnerPrefixes(paths) {
		return nil, fmt.Errorf("%s: package owner requires non-empty relative owns prefixes", where)
	}
	return &Owner{name, "none", paths, source}, nil
}

func validOwnerPrefixes(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, path := range paths {
		if !validPrefix(path) {
			return false
		}
	}
	return true
}

func nonBlank(value string) bool {
	for _, r := range value {
		// Python's str.strip also treats the four ASCII information separators
		// as whitespace.
		if unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) {
			continue
		}
		return true
	}
	return false
}

func validPrefix(path string) bool {
	if !nonBlank(path) || strings.HasPrefix(path, "/") || strings.Contains(path, "\\") || strings.Contains(path, "..") {
		return false
	}
	// Reject drive-relative paths on every host, not just when running on Windows.
	_, first := utf8.DecodeRuneInString(path)
	if first < len(path) && path[first] == ':' {
		return false
	}
	for _, r := range path {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}
