package containment

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// Two multi-file fake families and two test-only packages, so the facade's
// flattening and census order are pinned across family and package
// boundaries, not on a single entry.
const (
	beadsFakeStorePath   = "internal/beads/" + fakeFamilyPrefix + "store.go"
	zellijFakePath       = "internal/zellij/" + fakeFileName
	zellijFakeClientPath = "internal/zellij/" + fakeFamilyPrefix + "client.go"
	beadsFamilyLabel     = beadsFakePath + " + " + beadsFakeStorePath
	zellijFamilyLabel    = zellijFakePath + " + " + zellijFakeClientPath
)

// facadeFS is the synthetic module both facade tests scan.
func facadeFS() fstest.MapFS {
	return familyFS(map[string]string{
		beadsFakePath:      "package beads\n\ntype Fake struct{}\n\nfunc fakeSeed() int { return 0 }\n",
		beadsFakeStorePath: "package beads\n\nfunc NewStore() *Fake { return &Fake{} }\n",
		zellijFakePath:     "package zellij\n\ntype Fake struct{}\n",
		zellijFakeClientPath: "package zellij\n\n" +
			"func NewFake() *Fake { return &Fake{} }\n\n" +
			"func fakeTab() string { return \"\" }\n",
		"internal/helper/helper.go": "// Package helper is test support.\n//\n" +
			testOnlyMarker + "\npackage helper\n",
		"internal/corpus/corpus.go": "// Package corpus is test support.\n//\n" +
			testOnlyMarker + "\npackage corpus\n",
		"cmd/shachar/main.go": "package main\n\n" +
			"import (\n" +
			"\t\"MODULE/internal/beads\"\n" +
			"\t\"MODULE/internal/corpus\"\n" +
			"\t\"MODULE/internal/helper\"\n" +
			"\t\"MODULE/internal/zellij\"\n" +
			")\n\n" +
			"var _ = corpus.X\n\n" +
			"var _ = helper.X\n\n" +
			"var _ = beads.Fake{}\n\n" +
			"var _ = zellij.NewFake()\n",
	})
}

// TestScanModuleFacadeReportsTheScan drives the exported facade over a
// synthetic module and pins what it reports. The other tests read the
// unexported scanResult, and the real tree is clean, so without this the
// Result.Violations() field mapping (a swapped Why/Fix, a dropped Line) would
// pass silently.
//
// Why and Fix are pinned against content written here — the remedy constant
// and a substring naming this violation's own subject — never against
// scanModule's output, which would agree with any mapping bug it shares.
func TestScanModuleFacadeReportsTheScan(t *testing.T) {
	result := ScanModule(t, facadeFS())

	got := result.Violations()
	want := []struct {
		Violation
		whyHas string
	}{
		{
			Violation: Violation{File: "cmd/shachar/main.go", Line: 5, Ref: modulePath + "/internal/corpus", Fix: testOnlyFix},
			whyHas:    "imports internal/corpus, a package declared test-only by " + testOnlyMarker + " in internal/corpus/corpus.go",
		},
		{
			Violation: Violation{File: "cmd/shachar/main.go", Line: 6, Ref: modulePath + "/internal/helper", Fix: testOnlyFix},
			whyHas:    "imports internal/helper, a package declared test-only by " + testOnlyMarker + " in internal/helper/helper.go",
		},
		{
			Violation: Violation{File: "cmd/shachar/main.go", Line: 14, Ref: "beads.Fake", Fix: containmentFix},
			whyHas:    "names " + beadsFamilyLabel + "'s Fake",
		},
		{
			Violation: Violation{File: "cmd/shachar/main.go", Line: 16, Ref: "zellij.NewFake", Fix: containmentFix},
			whyHas:    "names " + zellijFamilyLabel + "'s NewFake",
		},
	}
	if len(got) != len(want) {
		t.Fatalf("Violations() = %+v, want %d entries", got, len(want))
	}
	for i, v := range got {
		w := want[i]
		if v.File != w.File || v.Line != w.Line || v.Ref != w.Ref {
			t.Errorf("Violations()[%d] = %s:%d %q, want %s:%d %q",
				i, v.File, v.Line, v.Ref, w.File, w.Line, w.Ref)
		}
		if !strings.Contains(v.Why, w.whyHas) {
			t.Errorf("Violations()[%d].Why = %q, want it to contain %q", i, v.Why, w.whyHas)
		}
		if v.Fix != w.Fix {
			t.Errorf("Violations()[%d].Fix = %q, want %q", i, v.Fix, w.Fix)
		}
	}

	// Census order: families by their first member's sorted path, members
	// sorted within each family (fake.go sorts before fake_*.go), flattened
	// without regrouping.
	wantFiles := []string{beadsFakePath, beadsFakeStorePath, zellijFakePath, zellijFakeClientPath}
	if gotFiles := result.FakeFiles(); !slices.Equal(gotFiles, wantFiles) {
		t.Errorf("FakeFiles() = %v, want %v", gotFiles, wantFiles)
	}
	if gotDirs, want := result.TestOnlyDirs(), []string{"internal/corpus", "internal/helper"}; !slices.Equal(gotDirs, want) {
		t.Errorf("TestOnlyDirs() = %v, want %v", gotDirs, want)
	}
	wantScanned := []string{
		beadsFakePath, beadsFakeStorePath, zellijFakePath, zellijFakeClientPath,
		"cmd/shachar/main.go", "internal/corpus/corpus.go", "internal/helper/helper.go",
	}
	gotScanned := slices.Sorted(slices.Values(result.Scanned()))
	if !slices.Equal(gotScanned, slices.Sorted(slices.Values(wantScanned))) {
		t.Errorf("Scanned() = %v, want %v", gotScanned, wantScanned)
	}
}

// fatalRecorder is a testing.TB whose Fatalf records the message and ends
// only the goroutine it runs on, so a parse anchor's failure path can be
// asserted rather than failing the calling test. The embedded TB is nil:
// any method the anchors are not expected to reach panics instead of
// silently reporting to the real test.
type fatalRecorder struct {
	testing.TB
	fatal string
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// runAnchor runs call against a fresh fatalRecorder on its own goroutine and
// returns the Fatalf message, or "" when call returned without failing.
func runAnchor(call func(testing.TB)) string {
	r := &fatalRecorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(r)
	}()
	<-done
	return r.fatal
}

// TestRequireFakeAnchorsFailOnTheirNegativePaths pins that every parse anchor
// — the three unexported helpers and both Result wrappers — actually fails
// when its symbol or file is missing. The real-tree driver only ever exercises
// the passing path, so a no-op anchor, or one consulting the other half's
// symbol map, would stay green there.
func TestRequireFakeAnchorsFailOnTheirNegativePaths(t *testing.T) {
	result := ScanModule(t, facadeFS())
	fakes := result.scan.fakes

	const (
		exportedHalf   = "EXPORTED HALF"
		unexportedHalf = "UNEXPORTED HALF"
		undiscovered   = "was not discovered"
	)
	missingFile := "internal/missing/" + fakeFileName

	cases := []struct {
		name    string
		call    func(testing.TB)
		wantHas string // "" means the anchor must pass
	}{
		// Passing paths, including a symbol declared in a sibling member of
		// the family the named file belongs to.
		{"facade exported present", func(tb testing.TB) { result.RequireFakeSymbols(tb, beadsFakeStorePath, "Fake", "NewStore") }, ""},
		{"facade unexported present", func(tb testing.TB) { result.RequireFakeUnexportedSymbols(tb, zellijFakePath, "fakeTab") }, ""},
		{"helper exported present", func(tb testing.TB) { requireFakeSymbols(tb, fakes, zellijFakeClientPath, "Fake", "NewFake") }, ""},
		{"helper unexported present", func(tb testing.TB) { requireFakeUnexportedSymbols(tb, fakes, beadsFakeStorePath, "fakeSeed") }, ""},

		// A name absent from both halves.
		{"facade exported absent", func(tb testing.TB) { result.RequireFakeSymbols(tb, beadsFakePath, "Fake", "Missing") }, exportedHalf},
		{"facade unexported absent", func(tb testing.TB) { result.RequireFakeUnexportedSymbols(tb, beadsFakePath, "fakeMissing") }, unexportedHalf},
		{"helper exported absent", func(tb testing.TB) { requireFakeSymbols(tb, fakes, beadsFakePath, "Missing") }, exportedHalf},
		{"helper unexported absent", func(tb testing.TB) { requireFakeUnexportedSymbols(tb, fakes, beadsFakePath, "fakeMissing") }, unexportedHalf},

		// A name present only in the OTHER half: red if an anchor consults
		// the wrong map.
		{"facade exported asks unexported", func(tb testing.TB) { result.RequireFakeSymbols(tb, beadsFakePath, "fakeSeed") }, exportedHalf},
		{"facade unexported asks exported", func(tb testing.TB) { result.RequireFakeUnexportedSymbols(tb, beadsFakePath, "Fake") }, unexportedHalf},
		{"helper exported asks unexported", func(tb testing.TB) { requireFakeSymbols(tb, fakes, zellijFakePath, "fakeTab") }, exportedHalf},
		{"helper unexported asks exported", func(tb testing.TB) { requireFakeUnexportedSymbols(tb, fakes, zellijFakePath, "NewFake") }, unexportedHalf},

		// A file no family contains.
		{"facade exported undiscovered", func(tb testing.TB) { result.RequireFakeSymbols(tb, missingFile, "Fake") }, undiscovered},
		{"facade unexported undiscovered", func(tb testing.TB) { result.RequireFakeUnexportedSymbols(tb, missingFile, "fakeSeed") }, undiscovered},
		{"helper discovered undiscovered", func(tb testing.TB) { requireFakeDiscovered(tb, fakes, missingFile) }, undiscovered},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fatal := runAnchor(tc.call)
			switch {
			case tc.wantHas == "" && fatal != "":
				t.Fatalf("anchor failed on a passing path: %s", fatal)
			case tc.wantHas != "" && fatal == "":
				t.Fatalf("anchor passed; want a fatal containing %q", tc.wantHas)
			case tc.wantHas != "" && !strings.Contains(fatal, tc.wantHas):
				t.Fatalf("anchor fatal = %q, want it to contain %q", fatal, tc.wantHas)
			}
		})
	}

	// requireFakeDiscovered returns the family the file belongs to, not
	// merely some family.
	var got *fakeDecls
	if fatal := runAnchor(func(tb testing.TB) { got = requireFakeDiscovered(tb, fakes, zellijFakeClientPath) }); fatal != "" {
		t.Fatalf("requireFakeDiscovered(%s) failed: %s", zellijFakeClientPath, fatal)
	}
	if want := []string{zellijFakePath, zellijFakeClientPath}; !slices.Equal(got.files, want) {
		t.Errorf("requireFakeDiscovered(%s).files = %v, want %v", zellijFakeClientPath, got.files, want)
	}
}
