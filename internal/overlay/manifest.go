package overlay

import (
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

// Metadata holds the harness-independent declarations for an asset. Model and
// effort bindings are passed through; this package does not select a provider.
// A registered owner has no core engineer tier; Tier is its persona tier.
// Owns contains prefixes only for registered owners.
type Metadata struct {
	Description  string   `toml:"description"`
	Role         string   `toml:"role"`
	Tier         string   `toml:"tier"`
	Model        string   `toml:"model"`
	Effort       string   `toml:"effort"`
	ExcludeTools string   `toml:"exclude_tools"`
	PackageOwner bool     `toml:"package_owner"`
	Owns         []string `toml:"-"`
}

type manifestEntry struct {
	Metadata
	Owns toml.Primitive `toml:"owns"`
}

const manifestPath = RootPath + "/" + manifestName

func readManifest(root *os.Root) (map[Kind]map[string]Metadata, error) {
	f, err := root.Open(manifestName)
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
		if err := checkManifestKey(key); err != nil {
			return nil, err
		}
	}
	entries := make(map[Kind]map[string]Metadata, len(raw))
	for _, kind := range slices.Sorted(maps.Keys(raw)) {
		entries[kind] = make(map[string]Metadata, len(raw[kind]))
		for _, name := range slices.Sorted(maps.Keys(raw[kind])) {
			entry := raw[kind][name]
			if kind == Persona {
				if err := checkPersona(name, &entry, md); err != nil {
					return nil, err
				}
			}
			entries[kind][name] = entry.Metadata
		}
	}
	return entries, nil
}

func checkManifestKey(key toml.Key) error {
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
		case "description":
			return nil
		case "role", "tier", "model", "effort", "exclude_tools", "package_owner":
			if kind == Persona {
				return nil
			}
		}
	}
	return &LoadError{InvalidManifest, manifestPath, fmt.Sprintf("unexpected key %q", key.String())}
}

func checkPersona(name string, entry *manifestEntry, md toml.MetaData) error {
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

func checkMissingFiles(entries map[Kind]map[string]Metadata) error {
	for _, kind := range slices.Sorted(maps.Keys(entries)) {
		if remaining := slices.Sorted(maps.Keys(entries[kind])); len(remaining) != 0 {
			return &LoadError{MissingFile, path.Join(RootPath, string(kind), remaining[0]+layouts[kind].suffix), "manifest entry has no asset file"}
		}
	}
	return nil
}
