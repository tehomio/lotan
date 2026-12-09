package containment

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"testing"
)

// violation is one non-test source position the guard rejects: either a
// position naming a fake symbol, or the package clause of a fake.go declared
// somewhere a fake.go may not be.
type violation struct {
	file string
	line int
	ref  string // as written, e.g. beads.NewFake, NewFake, or "package main"
	why  string
	fix  string // what the author should do instead
}

// containmentFix is the remedy for every containment violation: the
// reference itself is the problem, and there are exactly two ways out.
const containmentFix = "move the symbol out of its fake family (" + fakeFileName + ", " + fakeFamilyPrefix +
	"*.go) into a non-fake file of the package if non-test code genuinely needs it, or take this reference back into a _test.go, which is what " +
	fakeFileName + " being a non-test file is for"

// intraPackageFix is containmentFix plus the third remedy, and it exists
// because the intra-package scan is the one that over-reports. That scan
// matches a bare identifier, so a READ of a local or a parameter in a sibling
// non-test file that merely SHARES an unexported helper's name is reported
// too (its binding is excluded; see excludedIdents). For that case both of
// containmentFix's remedies are wrong, and the first is actively harmful:
// moving a fake's private helper into the package's non-fake file to satisfy
// a name clash puts test-double code into the production build, which is the
// thing this guard exists to prevent. Naming the rename here is what stops a false
// positive reading as an instruction to weaken containment.
const intraPackageFix = containmentFix +
	"; if the name is only a coincidence — a local or parameter that happens to match — rename it instead, and move nothing"

// declarationSiteFix is the remedy for a fake.go that may not be where it
// is: it is a test double in a package no test can import, so it belongs in
// a _test.go of that same package.
const declarationSiteFix = "declare this double in a _test.go of the same package — nothing can import package main, so the reason " +
	fakeFileName + " is a non-test file does not apply here"

// receiverFix is the remedy for a fake-family method on a type the family
// does not declare: the method is fake code in that type's production
// method set, so it moves to a type the family owns or out of the family.
const receiverFix = "declare this method on a type its fake family declares, or, if non-test code genuinely needs it, " +
	"move it into the non-fake file that declares its receiver type"

// initFix is the remedy for an init() in a fake family member: package
// initialization is the one reach the containment scans cannot see, so the
// wiring belongs in a _test.go, where it runs only in the test binary.
const initFix = "move this initialization into a _test.go of the same package (a TestMain or the test that needs it), " +
	"so it runs only in the test binary; a fake family (" + fakeFileName + ", " + fakeFamilyPrefix + "*.go) may not declare init()"

// testOnlyFix is the remedy for importing a test-only package from non-test
// code: the import itself is the problem, so either the importer becomes a
// test, the dependency is handed in by a test, or the helper stops being
// test-only. The middle clause is the TEST-SUPPORT-TO-TEST-SUPPORT case — an
// importer that is itself a test-only package's non-test file, where neither
// other remedy fits (see testOnlyMarker's doc for why that edge stays banned).
const testOnlyFix = "import it from a _test.go; if the importer is itself " +
	"a non-test file of a package declared " + testOnlyMarker + ", take the " +
	"helper as a parameter its calling test passes in; or, if non-test " +
	"code genuinely needs this helper, move the helper into a " +
	"package that is not declared " + testOnlyMarker

// fileScan is one non-test file parsed once, with the two identifier sets
// the scans consult, so the per-fake passes below read as named steps rather
// than as one loop body threading six values.
type fileScan struct {
	file     string
	dir      string
	fset     *token.FileSet
	parsed   *ast.File
	excluded map[*ast.Ident]bool
	exempt   map[ast.Node]bool
}

// newFileScan parses file out of fsys under mode and precomputes its
// identifier sets. scanModule always passes 0; the mode is a parameter only
// so TestScanFileIsParseModeIndependent can hold the parseGoFile claim that
// the node filters, not mode 0, are what keep prose out of the scans.
func newFileScan(t *testing.T, fsys fs.FS, file string, mode parser.Mode) *fileScan {
	t.Helper()
	fset := token.NewFileSet()
	parsed := parseGoFile(t, fsys, file, fset, mode)
	return &fileScan{
		file:     file,
		dir:      path.Dir(file),
		fset:     fset,
		parsed:   parsed,
		excluded: excludedIdents(parsed),
		exempt:   exemptNodes(parsed),
	}
}

// line is the 1-based line of pos in this file.
func (s *fileScan) line(pos token.Pos) int {
	return s.fset.Position(pos).Line
}

// scanFile scans one parsed non-test file for references to any fake in
// fakes, in one of two modes chosen by whether the file shares a fake's
// directory.
//
// A fake.go is scanned like any other non-test file, minus its own FAMILY's
// entry in fakes: the filename licenses a file to DECLARE a double, not to
// consume one. A fake.go naming another package's fake reaches a live Fake
// exactly as any other non-test file would, so only the file's own family's
// symbols are its business; a family member naming another package's fake is
// still reported. The self-skip covers both halves of those symbols, exported
// and unexported alike.
func scanFile(scan *fileScan, fakes []fakeDecls, testOnly []testOnlyPkg) []violation {
	var violations []violation
	for _, fake := range fakes {
		if slices.Contains(fake.files, scan.file) {
			continue
		}
		if fake.dir == scan.dir {
			violations = append(violations, scan.intraPackageViolations(fake)...)
			continue
		}
		violations = append(violations, scan.crossPackageViolations(fake)...)
	}
	// Fakes first, test-only packages second. That append order is the whole
	// of what sort.SliceStable preserves when two violations land on the same
	// (file, line); it is defensive rather than demonstrated, since no test
	// produces such a pair today. A file that both imports a test-only package
	// and uses another package's fake is NOT that case: its two violations
	// sit on different lines, because Go forces the fake's use below the
	// import block the test-only rule reports on.
	for _, pkg := range testOnly {
		violations = append(violations, scan.testOnlyViolations(pkg)...)
	}
	return violations
}

// intraPackageViolations reports every bare identifier in this file that
// names one of fake's symbols, exported or unexported. A declaration, field,
// selector or local-binding position (excludedIdents) is not a use, and the
// compile-time assertion shape (exemptNodes) is the one exempt use.
//
// This is the only scan that consults the unexported half, and it is sound
// here for a reason it would not be anywhere else: this file and the fake's
// family are the same Go package, so an unexported package-level name
// resolves to exactly one declaration — the family member that declares it —
// and matching it cannot confuse it with a same-named symbol elsewhere (see
// declaredSymbols).
func (s *fileScan) intraPackageViolations(fake fakeDecls) []violation {
	var violations []violation
	ast.Inspect(s.parsed, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if !fake.symbols.matchesInPackage(id.Name) {
			return true
		}
		if s.excluded[id] || s.exempt[id] {
			return true
		}
		violations = append(violations, violation{
			file: s.file,
			line: s.line(id.Pos()),
			ref:  id.Name,
			why:  "names " + fake.label() + "'s " + id.Name + " from a non-test file in its own package",
			fix:  intraPackageFix,
		})
		return true
	})
	return violations
}

// crossPackageViolations reports what this file reaches of a fake in another
// package. Nothing is reachable without an import of that package, so the
// import list is the gate. EVERY import of the path is walked, not just the
// first: the same path may be imported twice under two names, and stopping
// at the first would miss the second qualifier's uses.
//
// A dot import of a fake package that EXPORTS something is reported as a
// violation in itself, because this scan cannot resolve a bare identifier
// through one. A dot import binds no unexported name, so a fake.go exporting
// nothing is out of reach through one and is not reported — the same
// argument namesFakeSymbol makes for consulting the exported half alone.
// Every other import binds a qualifier
// and the selectors off it are scanned. A blank import needs no arm of its
// own — the qualifier it binds is the blank identifier, and no compilable Go
// contains a _.X selector, so the qualified scan finds nothing.
//
// testOnlyViolations DOES report a blank import, and the two must not be
// "unified": the blank-import argument above is about symbol RESOLUTION,
// while the test-only rule bans the EDGE, and import _ "P" links P into a
// non-test build for its side effects, which is exactly what test-only
// forbids.
func (s *fileScan) crossPackageViolations(fake fakeDecls) []violation {
	var violations []violation
	for _, imp := range s.parsed.Imports {
		unquoted, err := strconv.Unquote(imp.Path.Value)
		if err != nil || unquoted != fake.importPath {
			continue
		}
		switch importName(imp) {
		case ".":
			// The registration gate admits a fake.go declaring only
			// unexported symbols, for the intra-package scan's sake. Such a
			// fake is unreachable through a dot import, so this arm must ask
			// for an exported symbol rather than fire on the import alone.
			if !fake.symbols.reachableAcrossPackages() {
				break
			}
			violations = append(violations, violation{
				file: s.file,
				line: s.line(imp.Pos()),
				ref:  importRef(imp, fake.importPath),
				why:  "dot-imports the package declaring " + fake.label() + "; the guard cannot resolve its symbols through a dot-import",
				fix:  containmentFix,
			})
		default:
			violations = append(violations, s.qualifiedViolations(fake, importQualifier(imp, fake))...)
		}
	}
	return violations
}

// testOnlyViolations reports this file's imports of a package declared
// test-only, one violation per matching import spec — which is why the same
// path imported twice needs no handling of its own here.
//
// EVERY import form is a violation, a blank and a dot import included. That
// DIVERGES from crossPackageViolations' blank-import argument on purpose:
// that one reasons about whether a symbol can be RESOLVED through the import,
// whereas this rule bans the import EDGE itself, and a package linked into a
// non-test build for its side effects alone is exactly what test-only
// forbids.
//
// No same-directory skip is written: a file cannot import its own package, so
// such a branch would be unreachable code no test could pin.
func (s *fileScan) testOnlyViolations(pkg testOnlyPkg) []violation {
	var violations []violation
	for _, imp := range s.parsed.Imports {
		unquoted, err := strconv.Unquote(imp.Path.Value)
		if err != nil || unquoted != pkg.importPath {
			continue
		}
		violations = append(violations, violation{
			file: s.file,
			line: s.line(imp.Pos()),
			ref:  importRef(imp, pkg.importPath),
			why: "imports " + pkg.dir + ", a package declared test-only by " +
				testOnlyMarker + " in " + pkg.marker + ", from a non-test file",
			fix: testOnlyFix,
		})
	}
	return violations
}

// importName is an import's explicit local name, or "" when it has none.
func importName(imp *ast.ImportSpec) string {
	if imp.Name == nil {
		return ""
	}
	return imp.Name.Name
}

// importRef renders an import as a reader would grep for it: the local name
// and a space when the import has one, else the bare path. "_ p", ". p" and
// "alias p" all come out of the same spelling, which is what keeps both rules'
// import-shaped refs in one genre.
func importRef(imp *ast.ImportSpec, importPath string) string {
	if name := importName(imp); name != "" {
		return name + " " + importPath
	}
	return importPath
}

// importQualifier is the identifier this import binds: its alias, or the
// imported package's own package clause when unaliased. It is fake.pkgName
// and never path.Base(importPath) — see fakeDecls.
func importQualifier(imp *ast.ImportSpec, fake fakeDecls) string {
	if name := importName(imp); name != "" {
		return name
	}
	return fake.pkgName
}

// qualifiedViolations reports every qualifier.Symbol selector naming one of
// fake's symbols, except the exempt compile-time assertion shape.
//
// A local variable shadowing the qualifier would be over-reported here
// rather than missed — deliberate, since the guard is meant to over-report.
func (s *fileScan) qualifiedViolations(fake fakeDecls, qualifier string) []violation {
	var violations []violation
	ast.Inspect(s.parsed, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || !s.namesFakeSymbol(sel, fake, qualifier) {
			return true
		}
		violations = append(violations, violation{
			file: s.file,
			line: s.line(sel.Pos()),
			ref:  qualifier + "." + sel.Sel.Name,
			why:  "names " + fake.label() + "'s " + sel.Sel.Name + " from a non-test file",
			fix:  containmentFix,
		})
		return true
	})
	return violations
}

// namesFakeSymbol reports whether sel is a non-exempt qualifier.Symbol
// selector naming one of fake's declared EXPORTED symbols.
//
// The unexported half is deliberately not consulted: a qualified selector
// crosses a package boundary, and no compilable Go reaches an unexported name
// through a package qualifier, so a match there could only describe a shape
// no build can contain.
func (s *fileScan) namesFakeSymbol(sel *ast.SelectorExpr, fake fakeDecls, qualifier string) bool {
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == qualifier && fake.symbols.matchesAcrossPackages(sel.Sel.Name) && !s.exempt[sel]
}
