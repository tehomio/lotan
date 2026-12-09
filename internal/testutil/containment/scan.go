package containment

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"testing"
)

// fakeDecls is one fake family (fake.go and its fake_*.go siblings in one
// package directory) and the package-level symbols it declares, unioned and
// split by exportedness.
//
// importPath is path.Join(modulePath, dir), NOT modulePath + "/" + dir: for a
// fake.go at the module root, path.Dir gives ".", and the concatenation would
// produce a trailing "/." that no import string can ever equal, quietly hiding
// a root package's fake from the cross-package scan. path.Join cleans it away.
//
// pkgName is the package clause as parsed (taken from the first member; Go
// forces every non-test file in a directory into one package), NOT
// path.Base(dir). It is the qualifier an unaliased import of this package
// binds, and the two differ whenever a directory name is not the package
// name — a hyphenated or versioned directory, or any package deliberately
// named otherwise. Guessing from the directory turns that case into a silent
// false negative.
type fakeDecls struct {
	files      []string // the family's member files, slash paths relative to the module root, sorted
	dir        string   // its package directory, same base
	importPath string   // path.Join(modulePath, dir)
	pkgName    string   // the package clause, i.e. the unaliased import qualifier
	symbols    packageSymbols
	types      map[string]bool // the family's package-level defined (non-alias) type names, unioned
	methods    []familyMethod  // every method the family's members declare, in census order
}

// label names the family in a violation: its member files joined by " + ".
func (d fakeDecls) label() string { return strings.Join(d.files, " + ") }

// testOnlyPkg is one package a testOnlyMarker declares test-only.
//
// There is no symbol set, and that is the shape of the rule rather than an
// omission: every symbol in such a package is test-only, so the boundary is
// the IMPORT EDGE and not a name. importPath is path.Join(modulePath, dir) for
// the same reason fakeDecls gives. marker is the file whose package doc
// carried the directive, so a violation can point the reader at the
// declaration rather than at the convention in the abstract.
type testOnlyPkg struct {
	dir        string // slash path relative to the module root
	importPath string // path.Join(modulePath, dir)
	marker     string // the file whose package doc carried the marker
}

// scanResult is one scanModule run: the fakes it discovered, the test-only
// packages it discovered, every non-test file its violation walk actually
// scanned, and what it found. scanned and testOnly are reported for the same
// anti-vacuity reason — a census or a walk that silently finds nothing
// produces an empty violation list, which is exactly what a clean tree
// produces too, so a caller has to be able to assert each one did work.
type scanResult struct {
	fakes      []fakeDecls
	testOnly   []testOnlyPkg
	scanned    []string
	violations []violation
}

// findFakeFiles walks fsys for every regular file isFakeFamilyFile accepts,
// skipping the same directories (isSkippedDir) as scanModule's own second
// walk, and returns their slash paths sorted.
func findFakeFiles(t *testing.T, fsys fs.FS) []string {
	t.Helper()
	var files []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && isSkippedDir(fsys, p, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if isFakeFamilyFile(d.Name()) {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module root for %s files: %v", fakeFileName, err)
	}
	sort.Strings(files)
	return files
}

// findTestOnlyPackages walks fsys for every non-test .go file whose PACKAGE
// DOC comment carries testOnlyMarker, and returns one entry per declaring
// package directory, sorted by dir.
//
// The marker counts on ANY non-test file of the package, because a package is
// test-only or it is not and demanding it in every file would be noise; the
// first declaring file in walk order is the one recorded as marker. A _test.go
// carrying it declares nothing: the marker is a claim about the package's
// NON-test surface.
func findTestOnlyPackages(t *testing.T, fsys fs.FS) []testOnlyPkg {
	t.Helper()
	var pkgs []testOnlyPkg
	seen := map[string]bool{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && isSkippedDir(fsys, p, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		// The one call site that needs comments: a directive is unreachable
		// without them. Every other parse stays at mode 0 — see parseGoFile.
		if !hasTestOnlyMarker(parseGoFile(t, fsys, p, fset, parser.ParseComments)) {
			return nil
		}
		dir := path.Dir(p)
		if seen[dir] {
			return nil
		}
		seen[dir] = true
		pkgs = append(pkgs, testOnlyPkg{
			dir:        dir,
			importPath: path.Join(modulePath, dir),
			marker:     p,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module root for %s packages: %v", testOnlyMarker, err)
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].dir < pkgs[j].dir })
	return pkgs
}

// hasTestOnlyMarker reports whether file's PACKAGE DOC comment carries a line
// that IS testOnlyMarker.
//
// (*ast.Comment).Text is the FULL comment text including its delimiters, which
// is why testOnlyMarker carries the slashes. The unit compared is a LINE of
// that text, not the whole of it: a "//" comment's Text is one line, but for a
// "/* */" package doc go/parser produces a SINGLE Comment whose Text is the
// entire block, newlines and all. Comparing whole Texts therefore recognizes
// nothing in a block-style package doc — the marker sits there declaring
// nothing, with no signal at all, which is the one failure a guard cannot
// afford.
//
// The comparison is EQUALITY after trimming the line's surrounding whitespace,
// never strings.Contains and never strings.HasPrefix: "// see
// //shachar:testonly" and "//shachar:testonlyish" must both declare nothing.
// The two wrong matchers do not fail one apiece — a HasPrefix match implies a
// Contains match, so strings.Contains would wrongly accept BOTH, while
// strings.HasPrefix would wrongly accept only the suffixed one. The same
// equality rule applies to a line inside a block. Trimming the LEADING half
// only ever matters there, a "//" comment's Text starting at its own slashes.
//
// Only file.Doc is read — the comment group immediately preceding the package
// clause — so the same text in a function body declares nothing.
func hasTestOnlyMarker(file *ast.File) bool {
	if file.Doc == nil {
		return false
	}
	for _, c := range file.Doc.List {
		for _, line := range strings.Split(c.Text, "\n") {
			if strings.TrimSpace(line) == testOnlyMarker {
				return true
			}
		}
	}
	return false
}

// isSkippedDir reports whether the directory p, named name, is excluded from
// both the fake-file walk and the violation-file walk. The name set is the
// one the go tool itself excludes from ./...: testdata, vendor, and anything
// starting with "." or "_". vendor is in the set because third-party source
// is not this module's to police. A nested git checkout is skipped whatever
// its name (IsNestedCheckout), for the same reason: its source belongs to
// another checkout.
func isSkippedDir(fsys fs.FS, p, name string) bool {
	return name == "testdata" || name == "vendor" ||
		strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		IsNestedCheckout(fsys, p)
}

// parseGoFile reads file from fsys and parses it into fset under mode.
//
// The mode is a PARAMETER rather than a global setting: findTestOnlyPackages
// needs parser.ParseComments, because a directive is only reachable with
// comments attached, and every scan path passes 0 because it needs no comments
// and does not pay for them.
//
// Mode 0 is the cheaper parse, NOT the mechanism that hides prose. Prose and
// string literals are invisible to the scans because of the node filters
// alone: intraPackageViolations matches only *ast.Ident, qualifiedViolations
// only *ast.SelectorExpr, a *ast.CommentGroup contributes no identifier under
// any mode, and a *ast.BasicLit is present under every one. That is what makes
// the census parse safe. TestScanFileIsParseModeIndependent holds that
// claim: it scans a fixture whose comments and string literals name fake
// symbols under both modes and requires identical results. Do not re-derive
// mode 0 as a safety property.
func parseGoFile(t *testing.T, fsys fs.FS, file string, fset *token.FileSet, mode parser.Mode) *ast.File {
	t.Helper()
	src, err := fs.ReadFile(fsys, file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	parsed, err := parser.ParseFile(fset, file, src, mode)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	return parsed
}

// scanModule discovers every fake family in fsys and enforces five rules.
//
// CONTAINMENT — no non-test .go file names a fake's package-level symbols:
// its exported ones from anywhere in the module, its unexported ones from a
// non-test file in the same package. A fake family member is not excused from
// this walk; it is scanned like every other non-test file, against every
// family but its own (see scanFile).
//
// DECLARATION SITE — a fake.go or fake_*.go must sit in a package something
// can import.
// The reason a double lives in a non-test file at all is that Go cannot
// import a _test.go across package boundaries, so a sibling package's tests
// need it visible; nothing can import package main, so a fake.go there has
// no such justification and its package clause is reported outright. That
// rule carries weight containment alone does not: it fires on the
// declaration site itself, so such a fake.go is reported even when nothing
// in the module references its double at all, and containment — which needs
// a reference to match — would see nothing.
//
// TEST-ONLY PACKAGES — a package whose doc comment carries testOnlyMarker may
// not be imported by any non-test .go file. This rule bans the IMPORT EDGE
// instead of scanning symbols, because every symbol in such a package is
// test-only and there is no neighbour to tell them apart from; that makes it
// both simpler (no symbol set, no qualifier resolution, no exclusion set) and
// stronger (reported whatever the import is used for, including nothing at
// all).
//
// RECEIVER — a fake.go or fake_*.go may declare methods only on types its
// own family declares (bead tevel-m9zu6.78). A method on any other type —
// one declared in a sibling non-fake file, or reached through an alias —
// joins that type's method set in every non-test build, and a caller can
// reach it through a selector, an interface or an embedding without naming
// a single package-level symbol, which is all containment matches. So, like
// DECLARATION SITE, this rule fires on the declaration itself, whoever calls
// it. Methods themselves stay out of the symbol set (see declaredSymbols):
// methods are still not symbols, and no use site is matched by method name.
//
// Containment needs no package import graph and no transitive closure,
// because a reach from a non-test file to a Fake value passes through a
// source position that names a fake symbol, or through a method the
// RECEIVER rule reports where it is declared, and this per-file scan visits
// every non-test position in the module. A bridge declared inside a fake.go
// and called from a sibling non-test file in the same package is reported
// whether the bridge is exported or not, by the intra-package scan of the
// CALLING file. A _test.go position
// carries the reach no further,
// since its symbols are not linked into a non-test build.
//
// NO INIT — a fake.go or fake_*.go may not declare a package-level init().
// An init() in a family member runs in every build that links the package,
// and it can assign to a var declared in a sibling non-fake file without
// naming a fake symbol from outside the family, so neither containment scan
// sees that reach. Family membership is by file name, so every fake_*.go
// would widen that blind spot exactly as fake.go does; this rule closes it
// at the declaration, the same way DECLARATION SITE does for package main.
// Only a receiverless init counts: a method named init is an ordinary method
// and runs only when called.
//
// It is not airtight, and it errs in both directions on purpose. It
// under-reports a reach that names no symbol of a fake family from outside
// that family — a package-level var initializer inside a fake.go or
// fake_*.go that assigns to a sibling's var through a function call runs at
// package init just as an init() would, and passes through no position
// either scan can match.
// It over-reports a local that happens to share a fake family's unexported
// helper's name: its binding — a parameter, a short variable declaration, a
// range key or value, a type-switch variable — is excluded (excludedIdents),
// but it is reported wherever its body reads it. That is the same posture
// qualifiedViolations already states for a shadowed qualifier. Neither
// example is a complete account of its side.
func scanModule(t *testing.T, fsys fs.FS) scanResult {
	t.Helper()
	files := findFakeFiles(t, fsys)

	result := scanResult{fakes: make([]fakeDecls, 0, len(files))}
	family := map[string]int{} // package dir -> index into result.fakes
	for _, file := range files {
		fset := token.NewFileSet()
		parsed := parseGoFile(t, fsys, file, fset, 0)
		if parsed.Name.Name == "main" {
			result.violations = append(result.violations, violation{
				file: file,
				line: fset.Position(parsed.Name.Pos()).Line,
				ref:  "package main",
				why:  "declares a fake in a package nothing can import, where a _test.go would serve; " + fakeFileName + " is only justified where a sibling package's tests must import the double",
				fix:  declarationSiteFix,
			})
		}
		result.violations = append(result.violations, initViolations(file, fset, parsed)...)
		dir := path.Dir(file)
		i, ok := family[dir]
		if !ok {
			i = len(result.fakes)
			family[dir] = i
			result.fakes = append(result.fakes, fakeDecls{
				dir:        dir,
				importPath: path.Join(modulePath, dir),
				pkgName:    parsed.Name.Name,
				symbols:    packageSymbols{exported: map[string]bool{}, unexported: map[string]bool{}},
				types:      map[string]bool{},
			})
		}
		result.fakes[i].files = append(result.fakes[i].files, file)
		addSymbols(result.fakes[i].symbols, declaredSymbols(parsed))
		maps.Copy(result.fakes[i].types, declaredTypes(parsed))
		result.fakes[i].methods = append(result.fakes[i].methods, declaredMethods(parsed, fset, file)...)
	}
	for _, fake := range result.fakes {
		result.violations = append(result.violations, foreignReceiverViolations(fake)...)
	}
	// A FAMILY whose union is empty in both halves is not registered. There
	// is nothing for containment to match in such a family, and any method it
	// declares is on a type it does not declare, which the RECEIVER loop just
	// above has already reported. One with only UNEXPORTED
	// package-level symbols IS registered: the intra-package scan has
	// something to match even though the cross-package one does not, so
	// gating on the exported half alone would drop such a family from the
	// census and every reference to it would go unseen. This is NOT the
	// anti-vacuity anchor: a broken parse t.Fatalf's inside parseGoFile, and
	// a census that lost internal/beads/fake.go's own symbols is caught by
	// TestNoNonTestFileReachesAFake (internal/beads/fake_containment_test.go).
	result.fakes = slices.DeleteFunc(result.fakes, func(f fakeDecls) bool { return f.symbols.empty() })

	result.testOnly = findTestOnlyPackages(t, fsys)

	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && isSkippedDir(fsys, p, d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		result.scanned = append(result.scanned, p)
		result.violations = append(result.violations, scanFile(newFileScan(t, fsys, p, 0), result.fakes, result.testOnly)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk the module root for violations: %v", err)
	}

	sort.Strings(result.scanned)
	// Stable, not sort.Slice: two rules can now report at the same
	// (file, line), and an unstable sort would let equal keys reorder between
	// runs and flake a want list. Determinism only — nothing is relaxed.
	sort.SliceStable(result.violations, func(i, j int) bool {
		if result.violations[i].file != result.violations[j].file {
			return result.violations[i].file < result.violations[j].file
		}
		return result.violations[i].line < result.violations[j].line
	})
	return result
}

// foreignReceiverViolations reports every method fake's members declare on
// a receiver whose base type the family does not declare (scanModule's
// RECEIVER rule). It runs on the family UNION: a method in one member on a
// type another member declares is the family's own.
func foreignReceiverViolations(fake fakeDecls) []violation {
	var out []violation
	for _, m := range fake.methods {
		if fake.types[m.recv] {
			continue
		}
		out = append(out, violation{
			file: m.file, line: m.line, ref: m.recv + "." + m.name,
			why: "declares a method on " + m.recv + ", a type " + fake.label() +
				" does not declare; it joins " + m.recv + "'s method set in every non-test build, " +
				"where a caller reaches it without naming a fake symbol",
			fix: receiverFix,
		})
	}
	return out
}

// initViolations reports every package-level init() a fake family member
// declares — scanModule's NO INIT rule. A FuncDecl with a receiver is a
// method, not a package initializer, and is not reported.
func initViolations(file string, fset *token.FileSet, parsed *ast.File) []violation {
	var out []violation
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "init" {
			continue
		}
		out = append(out, violation{
			file: file,
			line: fset.Position(fn.Name.Pos()).Line,
			ref:  "func init",
			why:  "declares a package-level init() in a fake family, which runs in every build linking the package and can wire the double into non-test code without naming a fake symbol",
			fix:  initFix,
		})
	}
	return out
}
