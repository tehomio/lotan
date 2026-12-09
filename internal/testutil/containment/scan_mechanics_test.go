package containment

import (
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"testing"
)

// TestScanModuleSkipsWhatTheGoToolSkips pins every arm of isSkippedDir in
// each of the three walks that consult it: the fake census (findFakeFiles),
// the test-only census (findTestOnlyPackages) and the violation walk in
// scanModule. Each case puts a fake.go, a test-only marker and a file naming
// beads.NewFake in one directory. A skipped name must hide all three; a
// near-miss name must hide none, which is what tells an equality arm from a
// prefix arm and a prefix arm from a contains match.
func TestScanModuleSkipsWhatTheGoToolSkips(t *testing.T) {
	cases := []struct {
		dir string
		// gitEntry, when set, is a file planted under internal/ that makes
		// dir a nested git checkout.
		gitEntry string
		skipped  bool
	}{
		// Red if the literal arms are dropped.
		{dir: "testdata", skipped: true},
		{dir: "vendor", skipped: true},
		// Red if either prefix arm is dropped.
		{dir: ".hidden", skipped: true},
		{dir: "_scratch", skipped: true},
		// Red if an arm widens: equality to a prefix, suffix or contains
		// match, a prefix arm to a contains match.
		{dir: "mytestdata", skipped: false},
		{dir: "vendored", skipped: false},
		{dir: "a.b", skipped: false},
		{dir: "a_b", skipped: false},
		// Red if the nested-checkout arm is dropped (bead tevel-k9ta3): a
		// plainly-named directory holding a .git entry, a linked worktree's
		// file or a clone's directory, is another checkout's source. The
		// plain name without the entry is the near miss above it.
		{dir: "worktree", skipped: false},
		{dir: "worktree", gitEntry: "worktree/.git", skipped: true},
		{dir: "worktree", gitEntry: "worktree/.git/HEAD", skipped: true},
	}

	for _, tc := range cases {
		t.Run(tc.dir+"/"+tc.gitEntry, func(t *testing.T) {
			dir := "internal/" + tc.dir
			use := dir + "/use.go"
			files := map[string]string{
				beadsFakePath:      "package beads\n\ntype Fake struct{}\n\nfunc NewFake() *Fake { return &Fake{} }\n",
				dir + "/fake.go":   "package x\n\nfunc NewX() {}\n",
				dir + "/doc.go":    testOnlyMarker + "\npackage x\n",
				use:                "package x\n\nimport \"MODULE/internal/beads\"\n\nfunc use() { beads.NewFake() }\n",
				"internal/kept.go": "package internal\n",
			}
			if tc.gitEntry != "" {
				files["internal/"+tc.gitEntry] = "gitdir: /elsewhere/.git/worktrees/x\n"
			}
			result := familyModule(t, files)

			// Anti-vacuity: the fake census and the violation walk did work
			// outside the case directory. The test-only census has no marker
			// outside it; the near-miss cases, which must find one, anchor it.
			requireFakeDiscovered(t, result.fakes, beadsFakePath)
			if !slices.Contains(result.scanned, "internal/kept.go") {
				t.Fatalf("scanned = %v, want internal/kept.go: the violation walk did nothing", result.scanned)
			}

			fakeFound := slices.ContainsFunc(result.fakes, func(f fakeDecls) bool { return f.dir == dir })
			testOnlyFound := slices.ContainsFunc(result.testOnly, func(p testOnlyPkg) bool { return p.dir == dir })
			useScanned := slices.Contains(result.scanned, use)
			var got []string
			for _, v := range result.violations {
				got = append(got, v.file+":"+v.ref)
			}

			want := !tc.skipped
			if fakeFound != want {
				t.Errorf("fake census found %s/fake.go = %v, want %v; fakes = %v", dir, fakeFound, want, result.fakes)
			}
			if testOnlyFound != want {
				t.Errorf("test-only census found %s = %v, want %v; testOnly = %v", dir, testOnlyFound, want, result.testOnly)
			}
			if useScanned != want {
				t.Errorf("violation walk scanned %s = %v, want %v; scanned = %v", use, useScanned, want, result.scanned)
			}
			var wantViolations []string
			if want {
				wantViolations = []string{use + ":beads.NewFake"}
			}
			if !slices.Equal(got, wantViolations) {
				t.Errorf("violations = %v, want %v", got, wantViolations)
			}
		})
	}
}

// TestScanFileIsParseModeIndependent holds the parseGoFile claim that the
// node filters, not parse mode 0, keep prose and string literals out of the
// scans. Its fixture names fake symbols, bare and qualified, in package docs,
// declaration docs, line and block comments and string literals, beside one
// real reference per scan. Both the census (declaredSymbols) and the per-file
// scan (scanFile) must give identical results under mode 0 and under
// parser.ParseComments, and that result must be exactly the two real
// references.
func TestScanFileIsParseModeIndependent(t *testing.T) {
	const (
		intraUse = "internal/beads/use.go"
		crossUse = "internal/other/use.go"
	)
	files := map[string]string{
		beadsFakePath: "// Package beads: NewFake and seedFake live here.\n" +
			"package beads\n\n" +
			"// Fake is the double; NewFake builds one via seedFake.\n" +
			"type Fake struct{}\n\n" +
			"// NewFake returns seedFake().\n" +
			"func NewFake() *Fake { return seedFake() }\n\n" +
			"func seedFake() *Fake { return &Fake{} } // seedFake, NewFake\n",
		intraUse: "// Package beads prose names NewFake, seedFake and Fake.\n" +
			"package beads\n\n" +
			"/* seedFake() and NewFake() in a block comment */\n\n" +
			"// probe mentions seedFake and NewFake in its doc.\n" +
			"var probe = seedFake // seedFake in a line comment\n\n" +
			"const label = \"NewFake seedFake Fake\"\n",
		crossUse: "// Package other names beads.NewFake in prose.\n" +
			"package other\n\n" +
			"import \"MODULE/internal/beads\"\n\n" +
			"// run calls beads.NewFake, per beads.Fake's doc.\n" +
			"func run() { _ = beads.NewFake() /* beads.Fake */ }\n\n" +
			"const note = \"beads.NewFake beads.Fake\"\n",
	}
	fsys := familyFS(files)
	result := scanModule(t, fsys)

	want := []string{intraUse + ":seedFake", crossUse + ":beads.NewFake"}
	byMode := map[string]parser.Mode{"0": 0, "ParseComments": parser.ParseComments}
	for _, name := range slices.Sorted(maps.Keys(byMode)) {
		mode := byMode[name]
		t.Run(name, func(t *testing.T) {
			// Fixture honesty: the prose really is in the AST under
			// ParseComments, and really is absent under mode 0.
			parsed := parseGoFile(t, fsys, intraUse, token.NewFileSet(), mode)
			if hasComments := len(parsed.Comments) > 0; hasComments != (mode&parser.ParseComments != 0) {
				t.Fatalf("parse of %s under mode %s has comments = %v", intraUse, name, hasComments)
			}

			census := declaredSymbols(parseGoFile(t, fsys, beadsFakePath, token.NewFileSet(), mode))
			if w := []string{"Fake", "NewFake"}; !slices.Equal(slices.Sorted(maps.Keys(census.exported)), w) {
				t.Errorf("exported census under mode %s = %v, want %v", name, slices.Sorted(maps.Keys(census.exported)), w)
			}
			if w := []string{"seedFake"}; !slices.Equal(slices.Sorted(maps.Keys(census.unexported)), w) {
				t.Errorf("unexported census under mode %s = %v, want %v", name, slices.Sorted(maps.Keys(census.unexported)), w)
			}

			var violations []violation
			for _, file := range result.scanned {
				violations = append(violations, scanFile(newFileScan(t, fsys, file, mode), result.fakes, result.testOnly)...)
			}
			// No sort: result.scanned is sorted and each fixture file
			// yields at most one violation, so file order is scan order.
			var got []string
			for _, v := range violations {
				got = append(got, v.file+":"+v.ref)
			}
			if !slices.Equal(got, want) {
				t.Errorf("violations under mode %s = %v, want %v", name, got, want)
			}
		})
	}
}

// TestScanModuleTestOnlyToTestOnlyEdgeStaysBanned pins bead tevel-m9zu6.88's
// decision (testOnlyMarker's doc): a non-test file of one test-only package
// importing another test-only package is a violation, exactly as any other
// non-test importer is, while the same import from that package's _test.go is
// not. Red if the third rule is widened to exempt test-only importers without
// the deliberate revisit that doc records the trigger for.
func TestScanModuleTestOnlyToTestOnlyEdgeStaysBanned(t *testing.T) {
	const (
		importer = "internal/support/support.go"
		inTest   = "internal/support/support_test.go"
	)
	result := familyModule(t, map[string]string{
		"internal/helper/helper.go": testOnlyMarker + "\npackage helper\n\nfunc X() {}\n",
		importer: testOnlyMarker + "\npackage support\n\n" +
			"import \"MODULE/internal/helper\"\n\nvar _ = helper.X\n",
		inTest: "package support\n\nimport \"MODULE/internal/helper\"\n\nvar _ = helper.X\n",
	})

	// Anti-vacuity: both packages are in the census, so the violation below
	// is a test-only importer being refused, not an unmarked one.
	for _, dir := range []string{"internal/helper", "internal/support"} {
		if !slices.ContainsFunc(result.testOnly, func(p testOnlyPkg) bool { return p.dir == dir }) {
			t.Fatalf("test-only census = %v, want %s in it", result.testOnly, dir)
		}
	}

	want := []violation{{
		file: importer, line: 4, ref: modulePath + "/internal/helper",
		why: "imports internal/helper, a package declared test-only by " + testOnlyMarker +
			" in internal/helper/helper.go, from a non-test file",
		fix: testOnlyFix,
	}}
	if !slices.Equal(result.violations, want) {
		t.Fatalf("violations =\n%+v\nwant\n%+v", result.violations, want)
	}
}
