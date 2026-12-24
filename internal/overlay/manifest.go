package overlay

import (
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/fspath"
)

// Metadata holds the harness-independent declarations for an asset. Model and
// effort bindings are passed through; this package does not select a provider.
// A registered owner has no core engineer tier; Tier is its persona tier.
// Owns contains prefixes only for registered owners.
type Metadata struct {
	Description  string `toml:"description"`
	Role         string `toml:"role"`
	Tier         string `toml:"tier"`
	Model        string `toml:"model"`
	Effort       string `toml:"effort"`
	ExcludeTools string `toml:"exclude_tools"`
	PackageOwner bool   `toml:"package_owner"`
	// Mode is "", ModeAdd, ModeAppend or ModeOverride; "" means ModeAdd.
	Mode string   `toml:"mode"`
	Owns []string `toml:"-"`
}

// openManifest opens the layer's overlay.toml. A user layer's manifest is a private home file: it
// is opened without following a link and must be a regular, single-link, owner-owned 0600 file
// (fspath.CheckPrivateFile), refused before a byte is decoded.
func openManifest(root *os.Root, spec LayerSpec) (*os.File, error) {
	if !spec.isUserLayer() {
		return root.Open(manifestName)
	}
	f, err := root.OpenFile(manifestName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err == nil {
		err = fspath.CheckPrivateFile(f)
		if err != nil {
			_ = f.Close()
		}
	}
	if err != nil {
		return nil, &LoadError{InvalidPath, spec.display(manifestName), fmt.Sprintf("refusing the private manifest: %v", err)}
	}
	return f, nil
}

type manifestEntry struct {
	Metadata
	Owns toml.Primitive `toml:"owns"`
}

func readManifest(root *os.Root, spec LayerSpec) (map[Kind]map[string]Metadata, error) {
	manifestPath := spec.display(manifestName)
	f, err := openManifest(root, spec)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var raw map[Kind]map[string]manifestEntry
	md, err := toml.NewDecoder(f).Decode(&raw)
	if err != nil {
		return nil, &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("invalid TOML: %q", err.Error())}
	}
	// Check exact keys: the TOML decoder also matches struct tags ignoring case.
	for _, key := range md.Keys() {
		if err := checkManifestKey(manifestPath, key); err != nil {
			return nil, err
		}
	}
	entries := make(map[Kind]map[string]Metadata, len(raw))
	for _, kind := range slices.Sorted(maps.Keys(raw)) {
		entries[kind] = make(map[string]Metadata, len(raw[kind]))
		for _, name := range slices.Sorted(maps.Keys(raw[kind])) {
			entry := raw[kind][name]
			if err := checkMode(manifestPath, kind, name, entry.Mode, entry.ExcludeTools, md); err != nil {
				return nil, err
			}
			if kind == Persona && (entry.Mode == "" || entry.Mode == ModeAdd) {
				if err := checkPersona(manifestPath, name, &entry, md); err != nil {
					return nil, err
				}
			}
			entries[kind][name] = entry.Metadata
		}
	}
	return entries, nil
}

func checkManifestKey(manifestPath string, key toml.Key) error {
	kind := Kind(key[0])
	if _, ok := layouts[kind]; !ok {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("unknown asset kind %q", kind)}
	}
	if len(key) >= 2 && !assetName.MatchString(key[1]) {
		return &LoadError{InvalidName, manifestPath, fmt.Sprintf("invalid %s name %q", kind, key[1])}
	}
	if len(key) < 3 || (kind == Persona && key[2] == "owns") {
		return nil // owns is decoded only for registered owners
	}
	if len(key) == 3 {
		switch key[2] {
		case "description", "mode":
			return nil
		case "role", "tier", "model", "effort", "exclude_tools", "package_owner":
			if kind == Persona {
				return nil
			}
		}
	}
	return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("unexpected key %q", key.String())}
}

// modeKinds lists the kinds each non-default mode may target.
var modeKinds = map[string][]Kind{
	ModeAppend:   {Skill, Workflow, Persona},
	ModeOverride: {Skill, Workflow, Persona, Formula},
}

// checkMode refuses an unknown mode, a mode its kind does not support and, on
// an append or override entry, every key but mode and a persona's
// exclude_tools: such an entry composes an existing target's body and keeps
// the target's registration.
func checkMode(manifestPath string, kind Kind, name, mode, excludeTools string, md toml.MetaData) error {
	if mode == "" || mode == ModeAdd {
		return nil
	}
	allowed, ok := modeKinds[mode]
	if !ok {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("%s %q mode %q must be add, append or override", kind, name, mode)}
	}
	if !slices.Contains(allowed, kind) {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("%s %q cannot use mode %q", kind, name, mode)}
	}
	for _, key := range md.Keys() {
		if len(key) == 3 && Kind(key[0]) == kind && key[1] == name && key[2] != "mode" && (kind != Persona || key[2] != "exclude_tools") {
			return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("%s %q with mode %q cannot set %q", kind, name, mode, key[2])}
		}
	}
	if md.IsDefined(string(kind), name, "exclude_tools") && strings.TrimSpace(excludeTools) == "" {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("persona %q exclude_tools must be non-empty when present", name)}
	}
	return nil
}

func checkPersona(manifestPath, name string, entry *manifestEntry, md toml.MetaData) error {
	if strings.TrimSpace(entry.Tier) == "" {
		return &LoadError{MissingTier, manifestPath, fmt.Sprintf("persona %q must name a tier", name)}
	}
	if entry.Role != "author" && entry.Role != "review" {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("persona %q role must be author or review", name)}
	}
	if md.IsDefined(string(Persona), name, "exclude_tools") && strings.TrimSpace(entry.ExcludeTools) == "" {
		return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("persona %q exclude_tools must be non-empty when present", name)}
	}
	if !entry.PackageOwner {
		return nil
	}
	switch name {
	case "junior-engineer", "mid-engineer", "senior-engineer":
		return &LoadError{InvalidOwner, manifestPath, fmt.Sprintf("persona %q is a core package owner", name)}
	}
	if err := md.PrimitiveDecode(entry.Owns, &entry.Metadata.Owns); err != nil || len(entry.Metadata.Owns) == 0 {
		return &LoadError{InvalidOwner, manifestPath, fmt.Sprintf("package owner %q must declare a non-empty owns list of strings", name)}
	}
	for _, prefix := range entry.Metadata.Owns {
		if !validPrefix(prefix) {
			return &LoadError{InvalidOwner, manifestPath, fmt.Sprintf("persona %q has invalid owns prefix %q", name, prefix)}
		}
	}
	return nil
}

var drivePrefix = regexp.MustCompile(`^[A-Za-z]:`)

// Match lifecycle_config.py's owner-prefix rule. Prefixes are not cleaned or
// normalized; a trailing slash is valid, while any '..' substring is refused.
func validPrefix(prefix string) bool {
	return strings.TrimSpace(prefix) != "" &&
		strings.IndexFunc(prefix, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 &&
		!path.IsAbs(prefix) && !drivePrefix.MatchString(prefix) &&
		!strings.Contains(prefix, `\`) && !strings.Contains(prefix, "..")
}

func checkMissingFiles(entries map[Kind]map[string]Metadata, spec LayerSpec) error {
	for _, kind := range slices.Sorted(maps.Keys(entries)) {
		if remaining := slices.Sorted(maps.Keys(entries[kind])); len(remaining) != 0 {
			return &LoadError{MissingFile, spec.display(path.Join(string(kind), remaining[0]+layouts[kind].suffix)), "manifest entry has no asset file"}
		}
	}
	return nil
}
