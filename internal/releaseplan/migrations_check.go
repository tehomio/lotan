package releaseplan

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
)

// ReasonMigrationVersionCollision is the stable refusal code for a hubstore
// migration version collision.
const ReasonMigrationVersionCollision = "migration-version-collision"

// ErrMigrationSequence marks a migrations source that repeats a version. A
// gap is not an error: the hubstore runner applies each version by its own
// schema_migrations row, so a version may be reserved for a change that lands
// later (lotan-q1xvd.13: hub_deploy_auth is v12 whether or not v11 exists).
var ErrMigrationSequence = errors.New("releaseplan: migration versions are duplicated")

// DetectMigrationVersions parses src (internal/hubstore/migrations.go) with
// go/parser and returns the sorted `version: N` of every element of the
// `var migrations = []migration{...}` literal. A duplicate is reported as an
// error wrapping ErrMigrationSequence (the sorted versions are still returned
// so callers can show them); a jump in the sequence is not.
func DetectMigrationVersions(src []byte) ([]int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "migrations.go", src, 0)
	if err != nil {
		return nil, fmt.Errorf("releaseplan: parse migrations: %w", err)
	}
	var lit *ast.CompositeLit
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name == "migrations" && i < len(vs.Values) {
					lit, _ = vs.Values[i].(*ast.CompositeLit)
				}
			}
		}
	}
	if lit == nil {
		return nil, errors.New("releaseplan: migrations: no `var migrations = []migration{...}` literal")
	}
	var versions []int
	for _, elt := range lit.Elts {
		entry, ok := elt.(*ast.CompositeLit)
		if !ok {
			return nil, errors.New("releaseplan: migrations: element is not a composite literal")
		}
		v, found, err := entryVersion(entry)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, errors.New("releaseplan: migrations: element without a version field")
		}
		versions = append(versions, v)
	}
	sort.Ints(versions)
	for i := 1; i < len(versions); i++ {
		if versions[i] == versions[i-1] {
			return versions, fmt.Errorf("%w: duplicate version %d", ErrMigrationSequence, versions[i])
		}
	}
	return versions, nil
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
		v, err := strconv.Atoi(bl.Value)
		if err != nil {
			return 0, false, fmt.Errorf("releaseplan: migrations: version %q: %w", bl.Value, err)
		}
		return v, true, nil
	}
	return 0, false, nil
}

// MigrationCandidate is one open pull request's migrations. Versions are every
// version in its migrations.go; when BaseVersions (the versions at its merge
// base) is set, the versions it adds are Versions minus BaseVersions, else
// Versions minus main's.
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
// added migration versions against main's: a candidate adding a version main
// already has, or two candidates adding the same version. Gaps are allowed,
// and so is a candidate filling a gap below main's maximum (a reserved v11
// landing after v12): the hubstore runner applies each version by its own
// schema_migrations row and assumes nothing about its neighbours. An empty
// result means the candidates can land in the given order.
func CheckMigrationCollisions(mainVersions []int, candidates []MigrationCandidate) []MigrationCollision {
	onMain := make(map[int]bool, len(mainVersions))
	for _, v := range mainVersions {
		onMain[v] = true
	}
	var out []MigrationCollision
	owner := map[int]string{}
	for _, c := range candidates {
		base := c.BaseVersions
		if base == nil {
			base = mainVersions
		}
		for _, v := range addedVersions(c.Versions, base) {
			collide := func(conflict, detail string) {
				out = append(out, MigrationCollision{Code: ReasonMigrationVersionCollision, Ref: c.Ref, Version: v, Conflict: conflict, Detail: detail})
			}
			switch {
			case onMain[v]:
				collide("main", fmt.Sprintf("%s adds version %d but main already has version %d", c.Ref, v, v))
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

// addedVersions returns the sorted versions in all that are not in base.
func addedVersions(all, base []int) []int {
	have := make(map[int]bool, len(base))
	for _, v := range base {
		have[v] = true
	}
	var out []int
	for _, v := range all {
		if !have[v] {
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out
}
