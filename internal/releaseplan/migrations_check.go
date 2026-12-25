package releaseplan

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

// ReasonMigrationVersionCollision is the stable refusal code for a hubstore
// migration version collision.
const ReasonMigrationVersionCollision = "migration-version-collision"

// Allowed hubstore migration version ranges. Legacy sequential versions
// (1..99999999) and timestamped YYYYMMDDNN versions (2000010100..2147483647,
// fitting signed 32-bit INTEGER on SQLite and Postgres) are accepted.
const (
	MinLegacyMigrationVersion    = 1
	MaxLegacyMigrationVersion    = 99999999
	MinTimestampMigrationVersion = 2000010100
	MaxTimestampMigrationVersion = 2147483647
)

// ErrMigrationSequence marks migration sources that repeat a version. Gaps
// between timestamped YYYYMMDDNN versions are allowed: the hubstore runner
// applies each version by its own schema_migrations row in ascending order.
var ErrMigrationSequence = errors.New("releaseplan: migration versions are duplicated")

// IsMigrationFile reports whether p is a non-test internal/hubstore/migration*.go
// source file (migrations.go or migration_<YYYYMMDDNN>_<slug>.go).
func IsMigrationFile(p string) bool {
	clean := cleanSlashPath(p)
	return path.Dir(clean) == "internal/hubstore" && isMigrationFilename(path.Base(clean))
}

func isMigrationFilename(base string) bool {
	return strings.HasPrefix(base, "migration") &&
		strings.HasSuffix(base, ".go") &&
		!strings.HasSuffix(base, "_test.go")
}

func isMigrationFilePathOrName(p string) bool {
	clean := cleanSlashPath(p)
	dir := path.Dir(clean)
	return (dir == "." || dir == "internal/hubstore") && isMigrationFilename(path.Base(clean))
}

func cleanSlashPath(p string) string {
	clean := path.Clean(strings.ReplaceAll(p, "\\", "/"))
	return strings.TrimPrefix(clean, "./")
}

func isValidMigrationVersion64(v int64) bool {
	return (v >= MinLegacyMigrationVersion && v <= MaxLegacyMigrationVersion) ||
		(v >= MinTimestampMigrationVersion && v <= MaxTimestampMigrationVersion)
}

func isValidMigrationVersion(v int) bool {
	return isValidMigrationVersion64(int64(v))
}

// DetectMigrationVersions parses a single hubstore migration source file with
// go/parser and returns the sorted `version: N` of every migration composite
// literal (`var migrations = []migration{...}` or `migration{...}`). A
// duplicate is reported as an error wrapping ErrMigrationSequence (the sorted
// versions are still returned so callers can show them).
func DetectMigrationVersions(src []byte) ([]int, error) {
	versions, err := extractMigrationVersions("migrations.go", src)
	if err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		return nil, errors.New("releaseplan: migrations: no migration definitions found")
	}
	return sortAndCheckDuplicates(versions)
}

// DetectMigrationVersionsFromFiles scans every non-test migration*.go file in
// files (either bare filenames or internal/hubstore/migration*.go paths) and
// returns the sorted migration versions across all matched files. Duplicates
// within or across files return an error wrapping ErrMigrationSequence.
func DetectMigrationVersionsFromFiles(files map[string][]byte) ([]int, error) {
	var names []string
	for name := range files {
		if isMigrationFilePathOrName(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("releaseplan: migrations: no migration*.go files found")
	}
	sort.Strings(names)
	var versions []int
	for _, name := range names {
		vs, err := extractMigrationVersions(name, files[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		versions = append(versions, vs...)
	}
	if len(versions) == 0 {
		return nil, errors.New("releaseplan: migrations: no migration definitions found")
	}
	return sortAndCheckDuplicates(versions)
}

// DetectMigrationVersionsFromFS scans every non-test migration*.go file in
// dir within fsys and returns the sorted migration versions.
func DetectMigrationVersionsFromFS(fsys fs.FS, dir string) ([]int, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("releaseplan: read migrations dir %q: %w", dir, err)
	}
	files := make(map[string][]byte)
	for _, entry := range entries {
		if entry.IsDir() || !isMigrationFilename(entry.Name()) {
			continue
		}
		raw, err := fs.ReadFile(fsys, path.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("releaseplan: read %s: %w", entry.Name(), err)
		}
		files[entry.Name()] = raw
	}
	return DetectMigrationVersionsFromFiles(files)
}

func sortAndCheckDuplicates(versions []int) ([]int, error) {
	sort.Ints(versions)
	for i := 1; i < len(versions); i++ {
		if versions[i] == versions[i-1] {
			return versions, fmt.Errorf("%w: duplicate version %d", ErrMigrationSequence, versions[i])
		}
	}
	return versions, nil
}

func extractMigrationVersions(filename string, src []byte) ([]int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), filename, src, 0)
	if err != nil {
		return nil, fmt.Errorf("releaseplan: parse migrations: %w", err)
	}
	var versions []int
	var extractErr error
	visited := make(map[*ast.CompositeLit]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		if extractErr != nil || n == nil {
			return false
		}
		lit, ok := n.(*ast.CompositeLit)
		if !ok || visited[lit] {
			return true
		}
		switch {
		case isMigrationSliceLit(lit):
			visited[lit] = true
			for _, elt := range lit.Elts {
				entry, ok := elt.(*ast.CompositeLit)
				if !ok {
					extractErr = errors.New("releaseplan: migrations: element is not a composite literal")
					return false
				}
				visited[entry] = true
				v, found, err := entryVersion(entry)
				if err != nil {
					extractErr = err
					return false
				}
				if !found {
					extractErr = errors.New("releaseplan: migrations: element without a version field")
					return false
				}
				versions = append(versions, v)
			}
			return false
		case isMigrationStructLit(lit):
			visited[lit] = true
			v, found, err := entryVersion(lit)
			if err != nil {
				extractErr = err
				return false
			}
			if !found {
				extractErr = errors.New("releaseplan: migrations: element without a version field")
				return false
			}
			versions = append(versions, v)
			return false
		}
		return true
	})
	if extractErr != nil {
		return nil, extractErr
	}
	return versions, nil
}

func isMigrationSliceLit(lit *ast.CompositeLit) bool {
	at, ok := lit.Type.(*ast.ArrayType)
	if !ok || at.Len != nil {
		return false
	}
	ident, ok := at.Elt.(*ast.Ident)
	return ok && ident.Name == "migration"
}

func isMigrationStructLit(lit *ast.CompositeLit) bool {
	ident, ok := lit.Type.(*ast.Ident)
	return ok && ident.Name == "migration"
}

func entryVersion(entry *ast.CompositeLit) (int, bool, error) {
	for _, e := range entry.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "version" {
			continue
		}
		bl, ok := kv.Value.(*ast.BasicLit)
		if !ok || bl.Kind != token.INT {
			return 0, false, errors.New("releaseplan: migrations: version is not an integer literal")
		}
		v64, err := strconv.ParseInt(bl.Value, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("releaseplan: migrations: version %q: %w", bl.Value, err)
		}
		if !isValidMigrationVersion64(v64) {
			return 0, false, fmt.Errorf("releaseplan: migrations: version %d outside allowed ranges (%d..%d or %d..%d)",
				v64, MinLegacyMigrationVersion, MaxLegacyMigrationVersion, MinTimestampMigrationVersion, MaxTimestampMigrationVersion)
		}
		return int(v64), true, nil
	}
	return 0, false, nil
}

// MigrationCandidate is one open pull request's migrations. Versions are every
// version across its internal/hubstore/migration*.go files; when BaseVersions
// (the versions at its merge base) is set, the versions it adds are Versions
// minus BaseVersions, else Versions minus main's.
type MigrationCandidate struct {
	Ref          string
	Versions     []int
	BaseVersions []int
}

// MigrationCollision is one hard collision found by CheckMigrationCollisions.
type MigrationCollision struct {
	// Code is always ReasonMigrationVersionCollision.
	Code string `json:"code"`
	// Ref is the colliding candidate; Version the offending version.
	Ref     string `json:"ref"`
	Version int    `json:"version"`
	// Conflict names the other candidate claiming Version, or "main".
	Conflict string `json:"conflict,omitempty"`
	Detail   string `json:"detail"`
}

// CheckMigrationCollisions returns the hard collisions among candidates'
// migration versions against main's: duplicate versions within a candidate,
// a candidate adding a version main already has, a candidate adding a legacy
// sequential version (< 2000010100) <= main's maximum legacy version, or two
// candidates adding the same version. Contiguity between YYYYMMDDNN timestamps
// is not required. An empty result means the candidates can land in any order.
func CheckMigrationCollisions(mainVersions []int, candidates []MigrationCandidate) []MigrationCollision {
	onMain := make(map[int]bool, len(mainVersions))
	maxLegacyMain := 0
	for _, v := range mainVersions {
		onMain[v] = true
		if v < MinTimestampMigrationVersion && v > maxLegacyMain {
			maxLegacyMain = v
		}
	}
	var out []MigrationCollision
	owner := map[int]string{}
	for _, c := range candidates {
		seenInCandidate := make(map[int]bool, len(c.Versions))
		for _, v := range c.Versions {
			if seenInCandidate[v] {
				out = append(out, MigrationCollision{
					Code:     ReasonMigrationVersionCollision,
					Ref:      c.Ref,
					Version:  v,
					Conflict: c.Ref,
					Detail:   fmt.Sprintf("%s defines duplicate migration version %d", c.Ref, v),
				})
				continue
			}
			seenInCandidate[v] = true
		}

		base := c.BaseVersions
		if base == nil {
			base = mainVersions
		}
		for _, v := range addedVersions(c.Versions, base) {
			collide := func(conflict, detail string) {
				out = append(out, MigrationCollision{Code: ReasonMigrationVersionCollision, Ref: c.Ref, Version: v, Conflict: conflict, Detail: detail})
			}
			switch {
			case !isValidMigrationVersion(v):
				collide("invalid", fmt.Sprintf("%s adds invalid migration version %d", c.Ref, v))
			case onMain[v]:
				collide("main", fmt.Sprintf("%s adds version %d but main already has version %d", c.Ref, v, v))
			case v < MinTimestampMigrationVersion && v <= maxLegacyMain:
				collide("main", fmt.Sprintf("%s adds legacy sequential version %d <= main max legacy version %d", c.Ref, v, maxLegacyMain))
			case hasOwner(owner, v):
				collide(owner[v], fmt.Sprintf("%s and %s both add version %d", c.Ref, owner[v], v))
			default:
				owner[v] = c.Ref
			}
		}
	}
	return out
}

func hasOwner(owner map[int]string, v int) bool {
	_, ok := owner[v]
	return ok
}

// MigrationAssignment is the versions a candidate must renumber to.
type MigrationAssignment struct {
	Ref      string `json:"ref"`
	Versions []int  `json:"versions"`
}

// MigrationRebaseOrder assigns each candidate that adds migrations a
// contiguous version range after main's maximum, in the given order (for
// example #519 -> v5, lgw5 -> v6).
func MigrationRebaseOrder(mainVersions []int, candidates []MigrationCandidate) []MigrationAssignment {
	next := 1
	for _, v := range mainVersions {
		next = max(next, v+1)
	}
	var out []MigrationAssignment
	for _, c := range candidates {
		base := c.BaseVersions
		if base == nil {
			base = mainVersions
		}
		n := len(addedVersions(c.Versions, base))
		if n == 0 {
			continue
		}
		a := MigrationAssignment{Ref: c.Ref}
		for i := 0; i < n; i++ {
			a.Versions = append(a.Versions, next)
			next++
		}
		out = append(out, a)
	}
	return out
}

// addedVersions returns the sorted unique versions in all that are not in base.
func addedVersions(all, base []int) []int {
	have := make(map[int]bool, len(base))
	for _, v := range base {
		have[v] = true
	}
	seen := make(map[int]bool, len(all))
	var out []int
	for _, v := range all {
		if !have[v] && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out
}
