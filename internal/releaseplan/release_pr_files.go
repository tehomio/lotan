package releaseplan

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"
)

const (
	releasePleaseManifestFile = ".release-please-manifest.json"
	releasePleaseConfigFile   = "release-please-config.json"
	defaultReleaseChangelog   = "CHANGELOG.md"
)

type releasePleaseConfig struct {
	ChangelogPath string                                `json:"changelog-path"`
	Packages      map[string]releasePleasePackageConfig `json:"packages"`
}

type releasePleasePackageConfig struct {
	Component     string `json:"component"`
	PackageName   string `json:"package-name"`
	ChangelogPath string `json:"changelog-path"`
}

// AllowedReleasePRFiles returns the exact repo-relative files a Release Please
// PR for component is permitted to modify when accepting a base-commit
// qualification: always ".release-please-manifest.json" plus the package's
// resolved changelog path. configJSON must be read from the PR's baseSHA (never
// headSHA). Never allows extra-files or release-please-config.json. Fails
// closed on missing config with a non-empty component, unknown or ambiguous
// component, malformed config, or path traversal.
func AllowedReleasePRFiles(configJSON []byte, configFound bool, component string) ([]string, error) {
	component = strings.TrimSpace(component)
	if !configFound {
		if component != "" {
			return nil, fmt.Errorf("release-please-config.json not found for component %q", component)
		}
		return []string{releasePleaseManifestFile, defaultReleaseChangelog}, nil
	}
	if len(strings.TrimSpace(string(configJSON))) == 0 {
		return nil, errors.New("release-please-config.json is empty")
	}
	var cfg releasePleaseConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("invalid release-please-config.json: %w", err)
	}
	if len(cfg.Packages) == 0 {
		return nil, errors.New("release-please-config.json has no packages")
	}
	pkgPath, pkg, err := resolveReleasePleasePackage(cfg.Packages, component)
	if err != nil {
		return nil, err
	}
	changelog := strings.TrimSpace(pkg.ChangelogPath)
	if changelog == "" {
		changelog = strings.TrimSpace(cfg.ChangelogPath)
	}
	if changelog == "" {
		changelog = defaultReleaseChangelog
	}
	joined, err := joinSafeReleasePRPath(pkgPath, changelog)
	if err != nil {
		return nil, err
	}
	if joined == releasePleaseConfigFile {
		return nil, errors.New("release-please-config.json is never an allowed changelog path")
	}
	if joined == releasePleaseManifestFile {
		return []string{releasePleaseManifestFile}, nil
	}
	return []string{releasePleaseManifestFile, joined}, nil
}

// ReleasePRChangesOnlyManifestAndChangelog verifies that changedFiles is
// non-empty and every path is strictly within AllowedReleasePRFiles. Any
// disallowed file, empty list, malformed config, unknown component, or path
// traversal fails closed with a human-readable reason.
func ReleasePRChangesOnlyManifestAndChangelog(changedFiles []string, configJSON []byte, configFound bool, component string) (bool, string) {
	if len(changedFiles) == 0 {
		return false, "release PR has no changed files"
	}
	allowed, err := AllowedReleasePRFiles(configJSON, configFound, component)
	if err != nil {
		return false, err.Error()
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, a := range allowed {
		allowedSet[a] = struct{}{}
	}
	for _, f := range changedFiles {
		if err := checkCleanRelativeFile(f); err != nil {
			return false, fmt.Sprintf("release PR modifies unsafe path %q: %v", f, err)
		}
		if _, ok := allowedSet[f]; !ok {
			return false, fmt.Sprintf("release PR modifies disallowed file %q", f)
		}
	}
	return true, ""
}

func resolveReleasePleasePackage(pkgs map[string]releasePleasePackageConfig, component string) (string, releasePleasePackageConfig, error) {
	if component == "" {
		if pkg, ok := pkgs["."]; ok {
			return ".", pkg, nil
		}
		if len(pkgs) == 1 {
			for k, pkg := range pkgs {
				if strings.TrimSpace(pkg.Component) == "" {
					return k, pkg, nil
				}
			}
		}
		return "", releasePleasePackageConfig{}, errors.New("release-please-config.json has no root or sole unnamed package")
	}

	keys := slices.Sorted(maps.Keys(pkgs))
	// 1. Explicit component match (must be unique).
	var matchedKey string
	for _, key := range keys {
		if strings.TrimSpace(pkgs[key].Component) == component {
			if matchedKey != "" {
				return "", releasePleasePackageConfig{}, fmt.Errorf("release-please-config.json has duplicate component %q", component)
			}
			matchedKey = key
		}
	}
	if matchedKey != "" {
		return matchedKey, pkgs[matchedKey], nil
	}

	// 2. Fallback to package-name (and unscoped "@scope/name") for packages without explicit component.
	for _, key := range keys {
		pkg := pkgs[key]
		if strings.TrimSpace(pkg.Component) != "" {
			continue
		}
		name := strings.TrimSpace(pkg.PackageName)
		if name == component {
			if matchedKey != "" {
				return "", releasePleasePackageConfig{}, fmt.Errorf("release-please-config.json has ambiguous package-name %q", component)
			}
			matchedKey = key
			continue
		}
		if _, suffix, scoped := strings.Cut(name, "/"); scoped && strings.HasPrefix(name, "@") && suffix == component {
			if matchedKey != "" {
				return "", releasePleasePackageConfig{}, fmt.Errorf("release-please-config.json has ambiguous package-name %q", component)
			}
			matchedKey = key
		}
	}
	if matchedKey != "" {
		return matchedKey, pkgs[matchedKey], nil
	}

	// 3. Fallback to unique base directory name for non-root packages without explicit component or package-name.
	for _, key := range keys {
		pkg := pkgs[key]
		if strings.TrimSpace(pkg.Component) != "" || strings.TrimSpace(pkg.PackageName) != "" {
			continue
		}
		dir, err := cleanPackageDir(key)
		if err != nil || dir == "." {
			continue
		}
		if path.Base(dir) == component {
			if matchedKey != "" {
				return "", releasePleasePackageConfig{}, fmt.Errorf("release-please-config.json has ambiguous directory component %q", component)
			}
			matchedKey = key
		}
	}
	if matchedKey != "" {
		return matchedKey, pkgs[matchedKey], nil
	}

	return "", releasePleasePackageConfig{}, fmt.Errorf("component %q not found in release-please-config.json", component)
}

func cleanPackageDir(pkgPath string) (string, error) {
	if pkgPath == "" || strings.HasPrefix(pkgPath, "/") || strings.Contains(pkgPath, "\\") || strings.IndexFunc(pkgPath, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("unsafe package path %q", pkgPath)
	}
	for _, seg := range strings.Split(pkgPath, "/") {
		if seg == ".." {
			return "", fmt.Errorf("package path %q traverses parent directory", pkgPath)
		}
	}
	cleaned := path.Clean(pkgPath)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("unsafe package path %q", pkgPath)
	}
	return cleaned, nil
}

func joinSafeReleasePRPath(pkgPath, changelogPath string) (string, error) {
	dir, err := cleanPackageDir(pkgPath)
	if err != nil {
		return "", err
	}
	if err := checkCleanRelativeFile(changelogPath); err != nil {
		return "", fmt.Errorf("unsafe changelog-path %q: %w", changelogPath, err)
	}
	var joined string
	if dir == "." {
		joined = path.Clean(changelogPath)
	} else {
		joined = path.Clean(dir + "/" + changelogPath)
	}
	if err := checkCleanRelativeFile(joined); err != nil {
		return "", fmt.Errorf("unsafe resolved changelog path %q: %w", joined, err)
	}
	return joined, nil
}

func checkCleanRelativeFile(p string) error {
	if p == "" || p == "." || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "\\") {
		return errors.New("not a clean repo-relative file path")
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return errors.New("path contains control characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("path contains empty or relative segment")
		}
	}
	return nil
}
