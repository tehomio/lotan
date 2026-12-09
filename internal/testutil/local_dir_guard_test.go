package testutil_test

import (
	"os/exec"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/testutil"
)

// TestTheRepositoryTracksNothingUnderTheLocalLayerDir pins the invariant that
// no top-level entry that resolves to the local layer directory
// (config.LocalConfigRelDir) on some filesystem is tracked by git. It uses
// config.LocalConfigProbeArgv, config.LocalConfigListingArgv and
// config.TrackedLocalConfigDirEntries, the same probe, listing and predicate
// config.Load uses, so the two halves agree on what
// counts. The directory is gitignored operator state; a tracked local layer
// would let a merged commit set [worker] command on every operator's machine.
//
// This is the merge-time half of the defence whose load-time half is
// config.Load's refusal of a tracked local layer; .github/workflows/go.yml triggers
// on a superset of every spelling this guard refuses so a change
// touching only such an entry still runs it.
//
// It reads only the git index and never opens, stats or writes anything under
// the directory itself: a primary checkout holds the operator's live config
// and journals there. A missing git is a failure, not a skip -- a skipped
// guard is a guard that does not exist.
func TestTheRepositoryTracksNothingUnderTheLocalLayerDir(t *testing.T) {
	root := testutil.RepoRoot(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is required to read the index and was not found on PATH: %v", err)
	}
	tracked := trackedLocalLayerEntries(t, root)
	if len(tracked) > 0 {
		t.Errorf("tracked top-level entries that resolve to %s on some filesystem: %+q -- the gitignored local layer must stay untracked, "+
			"because config.Load refuses a tracked one and a tracked one lets a merged commit set [worker] command",
			config.LocalConfigRelDir, tracked)
	}
}

// trackedLocalLayerEntries runs the shared probe and listing in root and
// returns the entries the shared predicate folds onto root's local layer dir.
func trackedLocalLayerEntries(t *testing.T, root string) []string {
	t.Helper()
	probeArgv := config.LocalConfigProbeArgv(root)
	probeOut, err := exec.Command(probeArgv[0], probeArgv[1:]...).Output()
	if err != nil {
		t.Fatalf("%q failed: %v", probeArgv, err)
	}
	where, ok := config.ParseLocalConfigProbe(string(probeOut))
	if !ok || !where.InsideWorkTree {
		t.Fatalf("%q did not confirm a work tree with a stated position: %q", probeArgv, probeOut)
	}
	argv := config.LocalConfigListingArgv(root, where.CDUp)
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	if err != nil {
		t.Fatalf("%q failed: %v", argv, err)
	}
	return config.TrackedLocalConfigDirEntries(string(out), where.Prefix)
}
