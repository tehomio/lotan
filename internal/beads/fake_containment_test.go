package beads

import (
	"io/fs"
	"testing"

	"github.com/tehomio/lotan/internal/testutil/containment"
)

// The fake-containment guard's scan machinery lives in
// internal/testutil/containment (test-only). This file holds the real-tree
// anchors — the rules' path constants and the anti-vacuity lists — and the
// real-tree test, TestNoNonTestFileReachesAFake.

// moduleRoot is the repository root, reached from this package's directory. A test's
// working directory is the directory of the package under test, and this
// package is internal/beads.
const moduleRoot = "../.."

// The fake-file rule's constants, the fake-family route decision (bead
// tevel-mmt3jw.9) and the test-only marker's route decision (bead
// tevel-m9zu6.61) are recorded on containment's fakeFileName, isFakeFamilyFile
// and testOnlyMarker; this file reaches them as containment.FakeFileName,
// containment.FakeFamilyPrefix and containment.TestOnlyMarker.

// beadsFakePath is this package's own fake.go, relative to the module root.
// It is named in both anti-vacuity anchors and in the first parse anchor.
const beadsFakePath = "internal/beads/" + containment.FakeFileName

// githubFakePath, multiplexerFakePath and zellijFakePath are the remaining
// real-tree fake.go files. Each is named in both anti-vacuity anchors and has a
// parse anchor of its own in TestNoNonTestFileReachesAFake (bead
// tevel-m9zu6.68, item I2): a fake whose exported package-level symbols all
// disappeared — a rename, a refactor to unexported — would otherwise go
// unnoticed while its family keeps any other package-level symbol, because the
// family stays registered (so knownFakeFiles stays green) with no exported
// name left to match, and every cross-package reference to it would stop being
// checked. A family that loses every symbol is unregistered by scanModule, and
// knownFakeFiles catches that.
const (
	githubFakePath      = "internal/github/" + containment.FakeFileName
	multiplexerFakePath = "internal/multiplexer/" + containment.FakeFileName
	zellijFakePath      = "internal/zellij/" + containment.FakeFileName
)

// processFakePath is internal/process's double, renamed from recording.go by
// bead tevel-m9zu6.61 so the fakeFileName rule reaches it. It is named in both
// anti-vacuity anchors and in the second parse anchor.
const processFakePath = "internal/process/" + containment.FakeFileName

// testutilPkgDir is the internal/testutil package's directory.
const testutilPkgDir = "internal/testutil"

// corpusPkgDir is the internal/testutil/corpus package's directory. It carries
// a marker of its own, so it is a second package the census must reach.
const corpusPkgDir = "internal/testutil/corpus"

// containmentPkgDir is the harness itself; it imports testing and carries a
// marker of its own, so it is a third package the census must reach.
const containmentPkgDir = "internal/testutil/containment"

// knownFakeFiles is not the census — containment's findFakeFiles derives
// that. It is the anti-vacuity anchor: a walk that stops finding these has
// broken, and a guard that checks nothing must fail rather than pass. It also
// fails when a listed file's fake family loses every package-level symbol,
// because scanModule unregisters a family whose symbol union is empty.
//
// The fake_*.go entries are anchors in their own right, not decoration:
// without one, a regression that stopped discovering family siblings
// (isFakeFamilyFile accepting fake.go alone) would leave every fake.go entry
// found and this anchor green, while the siblings' symbols silently dropped
// out of the census.
var knownFakeFiles = []string{
	beadsFakePath,
	githubFakePath,
	multiplexerFakePath,
	multiplexerFakeStorePath,
	processFakePath,
	zellijFakePath,
	zellijFakeClientPath,
	"internal/zellij/" + containment.FakeFamilyPrefix + "store.go",
}

// multiplexerFakeStorePath and zellijFakeClientPath are real-tree fake_*.go
// siblings. Both are named in knownFakeFiles; zellijFakeClientPath is also the
// sibling parse anchor, because it declares an unexported package-level helper
// (tabKey) that only the family union can enrol.
const (
	multiplexerFakeStorePath = "internal/multiplexer/" + containment.FakeFamilyPrefix + "store.go"
	zellijFakeClientPath     = "internal/zellij/" + containment.FakeFamilyPrefix + "client.go"
)

// knownTestOnlyPackages is to containment's findTestOnlyPackages what
// knownFakeFiles is to findFakeFiles: not the census, the anti-vacuity
// anchor. A marker census that
// quietly stops finding anything is otherwise indistinguishable from a module
// that declares none, so this names a package the walk must reach. It is
// checked in the SUBSET direction, so it stays an anchor rather than a count
// that has to be maintained.
var knownTestOnlyPackages = []string{testutilPkgDir, corpusPkgDir, containmentPkgDir}

// knownScannedFiles is the same anti-vacuity anchor for the violation walk
// that knownFakeFiles is for the fake walk. A walk that skips every file
// reports no violations, which is indistinguishable from a clean tree, so
// the real-tree guard names files the walk must have opened. The fake family
// files (fake.go and fake_*.go) are in the list deliberately: they used to be
// skipped wholesale, and that skip is what let a fake.go consume another
// package's fake unseen.
//
// Three entries earn their place for reasons of their own.
// internal/process/process.go names RecordingRunner in prose and never as an
// identifier, so its presence in the walk is the REAL-TREE proof that the
// scans cannot see prose.
// processFakePath is newly discovered by the fakeFileName rule and must be
// scanned like any other non-test file, against every fake but its own.
// internal/testutil/reporoot.go carries testOnlyMarker, and the marker census is
// a separate walk, so naming it here is what pins the marker file inside the
// VIOLATION walk too.
var knownScannedFiles = []string{
	"internal/cli/main.go",
	"internal/beads/beads.go",
	beadsFakePath,
	githubFakePath,
	multiplexerFakePath,
	multiplexerFakeStorePath,
	processFakePath,
	"internal/process/process.go",
	"internal/testutil/reporoot.go",
	zellijFakePath,
	"internal/zellij/zellij.go",
}

// requireDiscovered fails the test loudly if any entry of known is missing
// from found. missingMsg is the whole of the failure message and carries one
// %s for the missing entry, so each anti-vacuity anchor keeps naming the
// specific walk that broke — which is the only thing this check is for. For
// knownFakeFiles a missing entry can also mean the file's fake family lost
// every package-level symbol (see knownFakeFiles).
func requireDiscovered(t *testing.T, found, known []string, missingMsg string) {
	t.Helper()
	have := make(map[string]bool, len(found))
	for _, f := range found {
		have[f] = true
	}
	for _, k := range known {
		if !have[k] {
			t.Fatalf(missingMsg, k)
		}
	}
}

// TestNoNonTestFileReachesAFake is the guard, on the real tree: no non-test
// file names another file's fake symbols, no non-test file imports a test-only
// package, every fake.go sits somewhere a fake.go is justified, and no fake
// family file declares a package-level init().
func TestNoNonTestFileReachesAFake(t *testing.T) {
	fsys := containment.OpenModuleFS(t, moduleRoot)
	if _, err := fs.Stat(fsys, "go.mod"); err != nil {
		t.Fatalf("moduleRoot %q does not look like the module root (no go.mod found there): %v", moduleRoot, err)
	}

	result := containment.ScanModule(t, fsys)

	// Anti-vacuity first, before looking at a single violation: an empty
	// census and a clean tree are indistinguishable in the violation list
	// alone, so all three walks — fakes, test-only packages, scanned files —
	// and the parse anchors get their own loud check that they found what
	// they should have.
	requireDiscovered(t, result.FakeFiles(), knownFakeFiles,
		"the fake census does not register %s — the FAKE WALK, or the symbol parse that enrols a discovered file, is broken, or the file's fake family no longer declares any package-level symbol")

	requireDiscovered(t, result.TestOnlyDirs(), knownTestOnlyPackages,
		"containment's findTestOnlyPackages did not discover %s — the TEST-ONLY CENSUS is broken, not the tree (is the "+containment.TestOnlyMarker+" directive still in its package doc?)")

	requireDiscovered(t, result.Scanned(), knownScannedFiles,
		"the violation walk never scanned %s — the VIOLATION WALK is broken, and this guard is checking nothing until it is fixed")

	result.RequireFakeSymbols(t, beadsFakePath, "Fake", "NewFake", "Bead")
	// The second parse anchor. The rename's whole disputed point was WHICH
	// symbols it enrols, so a symbol derivation that quietly stopped finding
	// them would make the rename look done while covering nothing.
	result.RequireFakeSymbols(t, processFakePath, "RecordingRunner", "Response")
	// One exported anchor per remaining fake.go (bead tevel-m9zu6.68, I2).
	// Without these, a fake.go whose exported symbols all vanished while its
	// family kept some other symbol would stay registered, leaving
	// knownFakeFiles green, and its cross-package references would go
	// unchecked.
	result.RequireFakeSymbols(t, githubFakePath, "Fake", "NewFake")
	result.RequireFakeSymbols(t, multiplexerFakePath, "Fake", "NewFake", "Spawn")
	result.RequireFakeSymbols(t, zellijFakePath, "Fake", "NewFake", "Spawn")
	// The unexported half needs an anchor of its own, for the same reason the
	// exported one does: only the intra-package scan consults it, so a
	// derivation that stopped finding these would leave this test green
	// while the real tree went unchecked.
	result.RequireFakeUnexportedSymbols(t, beadsFakePath, "cloneRecord", "labelsFrom")
	// The sibling parse anchor: tabKey is declared in a fake_*.go, not in
	// fake.go, so it is in the census only if the family union enrolled it.
	result.RequireFakeUnexportedSymbols(t, zellijFakeClientPath, "tabKey")

	for _, v := range result.Violations() {
		t.Errorf("%s:%d: %s %s — %s", v.File, v.Line, v.Ref, v.Why, v.Fix)
	}
}
