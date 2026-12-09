// Package containment is the fake-containment guard's scan machinery: the
// go/ast + fs.FS walk that finds every fake.go family and test-only package in
// a module and rejects any non-test file that reaches one. It is driven on the
// real tree by internal/beads/fake_containment_test.go
// (TestNoNonTestFileReachesAFake) and pinned on synthetic modules by this
// package's own _test.go files.
//
// WHY IT IS NOT IN internal/testutil. That package's compile unit would grow by
// the whole harness, and the harness's package-level names
// (scanModule, scanResult, violation, fileScan) are exactly the
// collision-prone kind internal/testutil/source_hygiene_guard_test.go warns
// about. WHY IT IS NOT A TOP-LEVEL internal/containment: test-only tooling
// lives under internal/testutil, where the marker convention already lives
// (see internal/testutil/corpus), and a top-level internal package name reads
// as production code.
//
// It imports "testing" and is TEST-ONLY. The //shachar:testonly directive at
// the end of this comment is what the guard reads, and the suite fails if any
// non-test .go file imports this package in any form, a blank import included.
//
// NO NON-TEST FILE HERE MAY BE NAMED fake.go OR fake_*.go. The guard enrols
// such a file as a fake family on the real tree (isFakeFamilyFile), which
// would make this package's own files light each other up.
//
//shachar:testonly
package containment

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

// modulePath is the module's import path, from go.mod's module line.
const modulePath = "github.com/tehomio/lotan"

// fakeFileName is the file name that marks a package's test double.
const fakeFileName = "fake.go"

// fakeFamilyPrefix and isFakeFamilyFile say which files make up a package's
// double: fake.go plus any fake_<x>.go sibling that is not a _test.go.
//
// THE ROUTE DECISION of bead tevel-mmt3jw.9. A package's double may span
// fake.go plus any fake_<x>.go siblings. These files form ONE fake family per
// package directory: their package-level symbols are unioned, and each member
// is skipped only against its own family.
//
// WHY: a double split across files used to light up its own sibling. The
// receiver type identifier in `func (f *Fake)` and every use of fake.go's
// unexported helpers are bare identifiers the intra-package scan matches.
//
// REJECTED: exempting *Fake receiver type identifiers. It does not cover the
// helper uses, and it lets any production file in the package add methods to
// the Fake unseen (F3 pins this).
//
// REJECTED: a bare "fake" prefix. fakery.go is not a double (F4).
//
// _test.go is excluded because a test file is already invisible to the build
// this guard polices (F5).
//
// The union matters: a helper declared in a sibling must be guarded like one
// in fake.go (F2).
const fakeFamilyPrefix = "fake_"

func isFakeFamilyFile(name string) bool {
	if name == fakeFileName {
		return true
	}
	return strings.HasPrefix(name, fakeFamilyPrefix) &&
		strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// testOnlyMarker declares the PACKAGE its file belongs to as test-only. It is
// recognized only as a comment line that IS this text, inside a file's package
// doc comment (hasTestOnlyMarker), and a package so declared may not be
// imported by any non-test .go file — scanModule's third rule.
//
// THE ROUTE DECISION of bead tevel-m9zu6.61, recorded here so a later reader
// does not re-open it. Two test-double surfaces sat outside the fakeFileName
// rule, and they are different SHAPES, so they took different routes.
//
// internal/process/recording.go was RENAMED to fake.go rather than given a
// marker of its own: the shipped filename rule then reaches it with no new
// mechanism, and the measured cost was 0 violations module-wide. The disputed
// half of that cost is real but forward-looking only — Response is a generic
// name in a package much of the module imports, so a future PRODUCTION
// process.Response would trip this guard, which is the guard WORKING under R1,
// and containmentFix already states the remedy. Do not spare that name with
// an allowlist instead.
//
// internal/testutil is a whole PACKAGE and has no filename to rename, so the
// marker is what it got. A marker is not a preference in that case, it is
// forced. The file case could be brought under the existing filename rule by a
// rename, which is why it did not also get a marker.
//
// REJECTED: a second FILE-level marker for the file case — it buys only the
// freedom to keep a filename, and pays a permanent second discovery rule plus
// a convention a contributor must remember at exactly the moment they are
// least likely to, writing a new fake. REJECTED: an explicit registry of
// fakes, which contradicts head-on the discover-rather-than-be-handed-a-list
// idiom findFakeFiles exists to hold. REJECTED: deriving a symbol set from
// every file of a test-only package — a helper declared in one of its files and
// used in another would make that package's own files light each other up
// through the intra-package scan, which has no import gate to save it.
//
// A test-only package's own non-test files are STILL scanned for other
// packages' fake symbols. Not exempting them is deliberate: an exemption is
// the one thing this widening was forbidden to add, and proving such a package
// unreachable is the import-graph work scanModule's own doc explains this
// guard does not do.
//
// Read the third REJECTED narrowly: it rules out deriving a symbol set from a
// test-only package's NON-fake files. A fake.go placed inside such a package
// is a different thing, and its siblings are matched against it on both
// halves like anywhere else — so a double landing in a test-only package can
// light up that package's own files on the fake's private helpers. That is
// the intra-package scan behaving as specified, not this decision being
// contradicted.
//
// THE TEST-SUPPORT-TO-TEST-SUPPORT EDGE, decided by bead tevel-m9zu6.88: a
// non-test file of one test-only package importing ANOTHER test-only package
// is still a violation. The rule was NOT widened to exempt it. Its one true
// positive, internal/testutil/corpus reaching a process-running helper in testutil, was routed
// through an injected runner and then dissolved outright (tevel-m9zu6.152); no such edge exists in the tree now,
// and an exemption with no consumer is a mechanism nothing on the real tree
// exercises. The exemption would be sound — the importer is itself
// unreachable from production, so nothing leaks — which is why it is the
// recorded route the moment a SECOND real edge appears: exempt a scanned
// file whose own package is declared test-only from this third rule, and
// change nothing else about the ban. Until then the remedy is testOnlyFix's
// middle clause: the calling test passes the helper in.
const testOnlyMarker = "//shachar:testonly"

// requireFakeSymbols is one parse anchor: it finds file among fakes and fails
// unless declaredSymbols enrolled every name in want. A symbol derivation that
// quietly stopped finding them would leave the guard checking nothing while
// still passing, so both failures name file and say so.
//
// Every parse anchor (and every Result.RequireFake* wrapper) takes testing.TB,
// not *testing.T, so containment_test.go can hand them a recorder that
// captures the Fatalf: an anchor that never fails is green on every tree, the
// real one included, and only a negative path can tell it from a working one.
func requireFakeSymbols(t testing.TB, fakes []fakeDecls, file string, want ...string) {
	t.Helper()
	fake := requireFakeDiscovered(t, fakes, file)
	for _, w := range want {
		if !fake.symbols.exported[w] {
			t.Fatalf("declaredSymbols found no exported %s in %s — the EXPORTED HALF of the parse is broken, and this guard is checking nothing until it is fixed", w, file)
		}
	}
}

// requireFakeDiscovered is the lookup every per-half parse anchor starts from:
// the census entry whose family contains file, or a fatal naming it. It is
// separate only so each anchor is its own assertion and nothing else — the
// lookup is not what any of them is about.
func requireFakeDiscovered(t testing.TB, fakes []fakeDecls, file string) *fakeDecls {
	t.Helper()
	for i := range fakes {
		if slices.Contains(fakes[i].files, file) {
			return &fakes[i]
		}
	}
	t.Fatalf("%s was not discovered even though the caller named it as a fake file", file)
	return nil
}

// requireFakeUnexportedSymbols is requireFakeSymbols for the other half of a
// fake's symbol set. It is a separate anchor because the halves are consulted
// by different scans — the exported one both cross-package and intra-package,
// the unexported one intra-package only — so a derivation that quietly lost
// just the unexported names would leave every cross-package case green and
// pin nothing at all intra-package.
func requireFakeUnexportedSymbols(t testing.TB, fakes []fakeDecls, file string, want ...string) {
	t.Helper()
	fake := requireFakeDiscovered(t, fakes, file)
	for _, w := range want {
		if !fake.symbols.unexported[w] {
			t.Fatalf("declaredSymbols found no unexported %s in %s — the UNEXPORTED HALF of the parse is broken, and the intra-package scan is checking nothing until it is fixed", w, file)
		}
	}
}

// openModuleFS opens dir as an os.Root-backed fs.FS, closed when t ends.
//
// os.DirFS is not a confinement boundary: fs.WalkDir does not descend a
// symlinked DIRECTORY, but a symlinked FILE is followed and read, and when it
// does not parse parseGoFile's t.Fatalf echoes its first offending token into
// the log (bead tevel-m9zu6.68, item I1 — probed with a planted
// AWS_SECRET_ACCESS_KEY-shaped token). os.Root refuses any path, symlinks
// included, that resolves outside dir, so such a file fails the guard on a
// read error that names the path and carries none of the target's content.
// This is hardening, not a security boundary the guard claims: any _test.go in
// the module can already read whatever the CI user can.
func openModuleFS(t *testing.T, dir string) fs.FS {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open module root %q: %v", dir, err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root.FS()
}

// FakeFileName, FakeFamilyPrefix and TestOnlyMarker expose the rule constants
// the real-tree driver builds its anchors from.
const (
	FakeFileName     = fakeFileName
	FakeFamilyPrefix = fakeFamilyPrefix
	TestOnlyMarker   = testOnlyMarker
)

// Violation is one rejected non-test source position.
type Violation struct {
	File string
	Line int
	Ref  string
	Why  string
	Fix  string
}

// Result is one ScanModule run; the census types stay unexported.
type Result struct{ scan scanResult }

// ScanModule runs the whole guard over fsys: the fake census, the test-only
// census and the violation walk.
func ScanModule(t *testing.T, fsys fs.FS) Result {
	t.Helper()
	return Result{scan: scanModule(t, fsys)}
}

// OpenModuleFS opens dir as an os.Root-backed fs.FS, closed when t ends.
func OpenModuleFS(t *testing.T, dir string) fs.FS {
	t.Helper()
	return openModuleFS(t, dir)
}

// FakeFiles is every member file of every registered fake family, in census
// order.
func (r Result) FakeFiles() []string {
	files := make([]string, 0, len(r.scan.fakes))
	for _, fake := range r.scan.fakes {
		files = append(files, fake.files...)
	}
	return files
}

// TestOnlyDirs is the directory of every package that declares the test-only
// marker, in census order.
func (r Result) TestOnlyDirs() []string {
	dirs := make([]string, 0, len(r.scan.testOnly))
	for _, pkg := range r.scan.testOnly {
		dirs = append(dirs, pkg.dir)
	}
	return dirs
}

// Scanned is every file the violation walk opened.
func (r Result) Scanned() []string { return r.scan.scanned }

// Violations is every rejected position, in scan order.
func (r Result) Violations() []Violation {
	out := make([]Violation, 0, len(r.scan.violations))
	for _, v := range r.scan.violations {
		out = append(out, Violation{File: v.file, Line: v.line, Ref: v.ref, Why: v.why, Fix: v.fix})
	}
	return out
}

// RequireFakeSymbols is the exported-half parse anchor: it fails the test
// unless the census enrolled every name in want for file's family.
func (r Result) RequireFakeSymbols(t testing.TB, file string, want ...string) {
	t.Helper()
	requireFakeSymbols(t, r.scan.fakes, file, want...)
}

// RequireFakeUnexportedSymbols is RequireFakeSymbols for the unexported half.
func (r Result) RequireFakeUnexportedSymbols(t testing.TB, file string, want ...string) {
	t.Helper()
	requireFakeUnexportedSymbols(t, r.scan.fakes, file, want...)
}
