package update

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// harnessBundlePath is the one payload file under the pi harness prefix.
const harnessBundlePath = ".shachar/harness/pi/extensions/lotan/index.js"

// isolateHome points HOME and PI_CODING_AGENT_DIR at temp dirs, so no test in
// this file can reach the real home directory or harness directory.
func isolateHome(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

// scopedTargets is an installed repo scope (no harness directory, holding its
// ExpectedEntries) and an installed user scope (a harness directory, holding
// the payload alone).
func scopedTargets(t *testing.T) (repoT, userT install.Target) {
	t.Helper()
	repoT = install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	userT = install.Target{Scope: install.ScopeUser, Root: t.TempDir(), Harness: testHarness(t)}
	for _, tg := range []install.Target{repoT, userT} {
		es, err := install.ExpectedEntries(tg)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			writeAt(t, tg, e)
		}
	}
	return repoT, userT
}

// recordFiles lists the names in the record directory.
func recordFiles(t *testing.T) []string {
	t.Helper()
	dir, err := RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// recordedOp is one recorded reconcile of tg from es at release 1.2.0; it
// fails the test on an error.
type recordedOp func(t *testing.T, tg install.Target, es []archive.Entry)

// recordedOps are the CLI's and init's recorded reconciles.
func recordedOps() map[string]recordedOp {
	return map[string]recordedOp{
		"InstallRecorded": func(t *testing.T, tg install.Target, es []archive.Entry) {
			if _, err := InstallRecorded(tg, "1.2.0", es); err != nil {
				t.Fatal(err)
			}
		},
		"ReconcileRecorded": func(t *testing.T, tg install.Target, es []archive.Entry) {
			if _, err := ReconcileRecorded(tg, "1.2.0", es); err != nil {
				t.Fatal(err)
			}
		},
		"RecordMatching": func(t *testing.T, tg install.Target, es []archive.Entry) {
			if err := RecordMatching(tg, "1.2.0", es); err != nil {
				t.Fatal(err)
			}
		},
	}
}

// seedLegacyHarness writes a stale legacy harness-* record for userT's harness
// destination and a corrupt one beside it into the record directory dir,
// holds the stale record's lock with a short lock wait (so any wait on it
// fails the caller), and returns the seeded bytes by path.
func seedLegacyHarness(t *testing.T, dir string, userT install.Target) map[string][]byte {
	t.Helper()
	dests := userT.HarnessDestinations()
	var piPath string
	for _, dest := range dests {
		if dest.Root == ".shachar/harness/pi/extensions/lotan" {
			piPath = dest.Path
		}
	}
	if piPath == "" {
		t.Fatalf("Pi harness destination missing: %+v", dests)
	}
	legacy := install.Target{Scope: install.Scope("harness"), Root: piPath}
	corrupt := install.Target{Scope: install.Scope("harness"), Root: filepath.Join(piPath, "other")}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	seeded := map[string][]byte{
		filepath.Join(dir, RecordName(legacy)+".json"):  []byte(`{"scope":"harness","root":"` + piPath + `","version":"9.9.9"}`),
		filepath.Join(dir, RecordName(corrupt)+".json"): []byte("{corrupt"),
	}
	for p, b := range seeded {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shortLockWait(t, 100*time.Millisecond)
	holdLock(t, legacy)
	return seeded
}

// assertSeededUnchanged fails on any seeded legacy record whose bytes changed.
func assertSeededUnchanged(t *testing.T, seeded map[string][]byte) {
	t.Helper()
	for p, b := range seeded {
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, b) {
			t.Errorf("legacy record %s changed: %q %v", p, got, err)
		}
	}
}

func TestRecordedReconcilesWriteNoHarnessRecordFile(t *testing.T) {
	ops := recordedOps()
	ops["start-watch reconcile"] = func(t *testing.T, tg install.Target, _ []archive.Entry) {
		w, calls, _ := startWatch(t, "1.2.0", tg)
		w.Poll()
		if *calls != 1 {
			t.Fatalf("reconciles = %d", *calls)
		}
	}
	for name, op := range ops {
		for _, scope := range []install.Scope{install.ScopeRepo, install.ScopeUser} {
			t.Run(name+"/"+string(scope), func(t *testing.T) {
				isolateState(t)
				isolateHome(t)
				repoT, userT := scopedTargets(t)
				tg := repoT
				if scope == install.ScopeUser {
					tg = userT
				}
				es, err := install.ExpectedEntries(tg)
				if err != nil {
					t.Fatal(err)
				}
				op(t, tg, es)
				want := []string{RecordName(tg) + ".json", RecordName(tg) + ".lock"}
				got := recordFiles(t)
				for _, n := range got {
					if strings.HasPrefix(n, "harness-") {
						t.Errorf("harness record file %s", n)
					}
				}
				if strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("record dir = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestLegacyHarnessRecordsAreIgnoredAndLeftByteUnchanged(t *testing.T) {
	dir := isolateState(t)
	isolateHome(t)
	repoT, userT := scopedTargets(t)
	seeded := seedLegacyHarness(t, dir, userT)

	bundle := userT.Path(harnessBundlePath)
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for _, e := range es {
		if e.Path == harnessBundlePath {
			want = e.Content
		}
	}
	if want == nil {
		t.Fatal("payload holds no harness bundle")
	}
	if err := os.Remove(bundle); err != nil {
		t.Fatal(err)
	}

	w, _, notes := startWatch(t, "1.2.0", repoT)
	w.req.Targets = []install.Target{repoT, userT}
	withDeadline(t, func() { w.Poll() })
	for _, n := range *notes {
		if strings.Contains(n, "failed") {
			t.Fatalf("reconcile failed: %s", n)
		}
	}
	if got, err := os.ReadFile(bundle); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("user bundle not restored: %v", err)
	}
	for _, tg := range []install.Target{repoT, userT} {
		if got := recorded(t, tg); got != "1.2.0" {
			t.Errorf("%s record = %q, want 1.2.0", tg.Scope, got)
		}
	}
	assertSeededUnchanged(t, seeded)
}

// TestRecordedOpsIgnoreLegacyHarnessRecords runs each recorded reconcile with
// a stale and a corrupt legacy harness-* record seeded and the stale one's
// lock held: each records its own scope at 1.2.0 without waiting on the
// legacy lock (a wait would fail the op after the short lock wait), and
// leaves both legacy records byte-unchanged.
func TestRecordedOpsIgnoreLegacyHarnessRecords(t *testing.T) {
	for name, op := range recordedOps() {
		for _, scope := range []install.Scope{install.ScopeRepo, install.ScopeUser} {
			t.Run(name+"/"+string(scope), func(t *testing.T) {
				dir := isolateState(t)
				isolateHome(t)
				repoT, userT := scopedTargets(t)
				tg := repoT
				if scope == install.ScopeUser {
					tg = userT
				}
				seeded := seedLegacyHarness(t, dir, userT)
				es, err := install.ExpectedEntries(tg)
				if err != nil {
					t.Fatal(err)
				}
				withDeadline(t, func() { op(t, tg, es) })
				if got := recorded(t, tg); got != "1.2.0" {
					t.Errorf("%s record = %q, want 1.2.0", tg.Scope, got)
				}
				assertSeededUnchanged(t, seeded)
			})
		}
	}
}
