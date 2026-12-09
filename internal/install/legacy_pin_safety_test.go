package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func approvedFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/legacy-tevel-telemetry-index.js")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func lotanEntries() []archive.Entry {
	return []archive.Entry{{Path: lotanPrefix + "index.js", Content: []byte("new")}}
}

func userTarget(t *testing.T, pi string) Target {
	t.Helper()
	return Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}
}

func assertAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s exists or failed to stat: %v", p, err)
		}
	}
}

func assertRefusedLegacy(t *testing.T, rep ReconcileReport) {
	t.Helper()
	if len(rep.Refused) != 1 || rep.Refused[0].Path != legacyLotanPath || rep.Refused[0].Reason != legacyConflict {
		t.Fatalf("refusals = %+v, want the legacy conflict", rep.Refused)
	}
}

// The Pi destination is walked without following links: a replaced Pi root (or
// one of its ancestors) is an unsafe path, never inspected through.
func TestLegacyClassificationDoesNotTraversAReplacedPiRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	legacyFile(t, filepath.Join(real, "pi"), approvedFixture(t))
	if err := os.Symlink(real, filepath.Join(base, "linked-parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "pi"), filepath.Join(base, "linked-pi")); err != nil {
		t.Fatal(err)
	}
	if state, err := classifyLegacyLotan(filepath.Join(real, "pi")); err != nil || state != legacyApproved {
		t.Fatalf("control: %v %v", state, err)
	}
	for _, link := range []string{filepath.Join(base, "linked-pi"), filepath.Join(base, "linked-parent", "pi")} {
		state, err := classifyLegacyLotan(link)
		if err != nil || state != legacyAncestorUnsafe {
			t.Fatalf("%s classified %v, %v; want the unsafe path, not the target's legacy state", link, state, err)
		}
		report, err := Verify(userTarget(t, link), lotanEntries())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range report.Assets {
			if a.Path == legacyLotanPath {
				t.Fatalf("%s: legacy reported through a link: %+v", link, a)
			}
		}
	}
}

// Retirement moves whatever sits at the name, so it is refused whenever another
// principal could modify the destination, the parent, the bundle directory or
// the bundle file; nothing moves and the replacement is not written.
func TestRetirementRefusedWhenAnotherPrincipalCanModify(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string // below the Pi destination; "" is the destination itself
		mode os.FileMode
	}{
		{"destination", "", 0o757},
		{"parent", "extensions", 0o757},
		{"bundle-dir", "extensions/tevel-telemetry", 0o757},
		{"bundle-file", "extensions/tevel-telemetry/index.js", 0o646},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pi := t.TempDir()
			legacyFile(t, pi, approvedFixture(t))
			if err := os.Chmod(filepath.Join(pi, tc.path), tc.mode); err != nil {
				t.Fatal(err)
			}
			target := userTarget(t, pi)
			rep, err := Install(target, lotanEntries())
			if err != nil {
				t.Fatal(err)
			}
			assertRefusedLegacy(t, rep)
			if _, err := os.Stat(filepath.Join(pi, "extensions/tevel-telemetry/index.js")); err != nil {
				t.Fatalf("legacy moved: %v", err)
			}
			assertAbsent(t, filepath.Join(pi, "shachar-retired"), filepath.Join(pi, "extensions/lotan"))
			report, err := Verify(target, lotanEntries())
			if err != nil {
				t.Fatal(err)
			}
			if a := find(t, report, legacyLotanPath); a.Detail != legacyConflict {
				t.Fatalf("verify reports %+v, want the conflict", a)
			}
		})
	}
}

// A move that cannot be verified is never undone or deleted, and stays a
// refusal on every retry: the vanished source is not a successful retirement.
func TestUnverifiedRetirementStaysRefusedOnRetry(t *testing.T) {
	pi := t.TempDir()
	legacyFile(t, pi, approvedFixture(t))
	target := userTarget(t, pi)
	// Another process swaps the approved directory for an unapproved one between
	// the last check and the rename.
	retireBeforeMove = func() {
		ext := filepath.Join(pi, "extensions")
		if err := os.Rename(filepath.Join(ext, "tevel-telemetry"), filepath.Join(ext, "approved-aside")); err != nil {
			t.Error(err)
		}
		legacyFile(t, pi, []byte("not approved"))
	}
	t.Cleanup(func() { retireBeforeMove = func() {} })
	rep, err := Install(target, lotanEntries())
	if err != nil {
		t.Fatal(err)
	}
	assertRefusedLegacy(t, rep)
	retireBeforeMove = func() {}
	saved, err := filepath.Glob(filepath.Join(pi, "shachar-retired/lotan-*/tevel-telemetry/index.js"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("moved object was not preserved: %v %v", saved, err)
	}
	if b, err := os.ReadFile(saved[0]); err != nil || string(b) != "not approved" {
		t.Fatalf("moved object changed: %q %v", b, err)
	}
	assertAbsent(t, filepath.Join(pi, "extensions/lotan"), filepath.Join(pi, "extensions/tevel-telemetry"))
	if _, err := os.Stat(filepath.Join(pi, "extensions/approved-aside/index.js")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rep, err = Install(target, lotanEntries())
		if err != nil {
			t.Fatal(err)
		}
		assertRefusedLegacy(t, rep)
		assertAbsent(t, filepath.Join(pi, "extensions/lotan"))
	}
	report, err := Verify(target, lotanEntries())
	if err != nil {
		t.Fatal(err)
	}
	if a := find(t, report, legacyLotanPath); a.Detail != legacyConflict {
		t.Fatalf("verify reports %+v, want the conflict", a)
	}
}

// An approved-looking backup that was marked unverified (its identity check
// failed) is refused too, while an empty or exact approved transaction is not.
func TestRetirementTransactionStates(t *testing.T) {
	bundle := func(txn string, content []byte) {
		dir := filepath.Join(txn, "tevel-telemetry")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.js"), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(txn string)
		want  legacyState
	}{
		{"empty", func(string) {}, legacyAbsent},
		{"approved-backup", func(txn string) { bundle(txn, approvedFixture(t)) }, legacyAbsent},
		{"unapproved-backup", func(txn string) { bundle(txn, []byte("x")) }, legacyUnsafe},
		{"marked-unverified", func(txn string) {
			bundle(txn, approvedFixture(t))
			if err := os.WriteFile(filepath.Join(txn, "unverified"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, legacyUnsafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pi := t.TempDir()
			txn := filepath.Join(pi, "shachar-retired", "lotan-0123")
			if err := os.MkdirAll(txn, 0o700); err != nil {
				t.Fatal(err)
			}
			tc.setup(txn)
			state, err := classifyLegacyLotan(pi)
			if err != nil || state != tc.want {
				t.Fatalf("state = %v, %v; want %v", state, err, tc.want)
			}
		})
	}
}

// A refusal to open the destination stops every Lotan write: reopening it later
// (the refusing condition clearing) must not write without the lock.
func TestLotanNotWrittenAfterRefusedDestinationOpens(t *testing.T) {
	base := t.TempDir()
	real, link := filepath.Join(base, "real"), filepath.Join(base, "pi")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	reconcileHook = func(stage string) {
		if stage != "planned" {
			return
		}
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
		if err := os.Rename(real, link); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { reconcileHook = func(string) {} })
	rep, err := Install(userTarget(t, link), lotanEntries())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Written) != 0 || len(rep.Refused) != 1 || rep.Refused[0].Path != lotanPrefix+"index.js" {
		t.Fatalf("report = %+v", rep)
	}
	assertAbsent(t, filepath.Join(link, "extensions/lotan/index.js"), filepath.Join(real, "extensions/lotan/index.js"))
}

// Legacy state, retirement and the write all use the locked destination; a Pi
// pathname that stops naming it at any point refuses Lotan, so the replacement
// is never enabled in a directory that was not the one classified.
func TestLotanRefusedWhenPiPathnameStopsNamingLockedDirectory(t *testing.T) {
	for _, stage := range []string{"locked", "planned"} {
		t.Run(stage, func(t *testing.T) {
			base := t.TempDir()
			pi, detached := filepath.Join(base, "pi"), filepath.Join(base, "detached")
			legacyFile(t, pi, approvedFixture(t))
			reconcileHook = func(s string) {
				if s != stage {
					return
				}
				if err := os.Rename(pi, detached); err != nil {
					t.Error(err)
				}
				if err := os.Mkdir(pi, 0o700); err != nil {
					t.Error(err)
				}
			}
			t.Cleanup(func() { reconcileHook = func(string) {} })
			rep, err := Install(userTarget(t, pi), lotanEntries())
			if err != nil {
				t.Fatal(err)
			}
			if len(rep.Written) != 0 || len(rep.Refused) != 1 {
				t.Fatalf("report = %+v", rep)
			}
			assertAbsent(t, filepath.Join(pi, "extensions/lotan"), filepath.Join(detached, "extensions/lotan"), filepath.Join(detached, "shachar-retired"))
			if _, err := os.Stat(filepath.Join(detached, "extensions/tevel-telemetry/index.js")); err != nil {
				t.Fatalf("legacy in the locked directory moved: %v", err)
			}
		})
	}
}

// With the lock not held, writeSplit itself refuses a Lotan entry even though
// the destination opens fine; other Pi entries are unaffected.
func TestWriteSplitRefusesLotanWithoutLock(t *testing.T) {
	pi := t.TempDir()
	target := userTarget(t, pi)
	roots := &rootFds{t: target, fds: map[string]int{}, lockFD: -1}
	defer roots.close()
	reason, err := writeSplit(roots, lotanEntries()[0])
	if err != nil || reason != reasonLotanNoLock {
		t.Fatalf("reason = %q, err = %v", reason, err)
	}
	roots.lotanRefusal = "refused earlier"
	if reason, err = writeSplit(roots, lotanEntries()[0]); err != nil || reason != "refused earlier" {
		t.Fatalf("reason = %q, err = %v", reason, err)
	}
	assertAbsent(t, filepath.Join(pi, "extensions"))
}
