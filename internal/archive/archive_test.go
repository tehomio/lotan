package archive

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// when is the fixed archive time the tests use: 2026-07-28 12:30:00 UTC.
var when = time.Date(2026, 7, 28, 12, 30, 0, 0, time.UTC)

// makeRun creates a run directory holding a journal with the given content,
// returning the directory. Every test gets its own t.TempDir, so two tests
// running in parallel — or two of this package's sibling packages under one
// `go test ./...` — can never address the same path.
func makeRun(t *testing.T, dir, content string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return dir
}

// forceUmask sets the process umask for the duration of the test and restores it
// afterwards.
//
// A fixture whose discriminating power comes from the umask STRIPPING a bit has
// no such power under a umask that does not strip it, and nothing about the
// fixture says so — which is exactly how a mode assertion stops measuring
// anything without ever going red. The ambient umask is 022 in CI and on this
// repo's dev boxes, but Debian's /etc/profile sets 002 for non-root users, so it
// is not the test's to assume. Forcing it makes the stripped bits a property of
// the test rather than of the machine.
//
// Process-global, and safe here only because no test in this package calls
// t.Parallel: nothing else in the process is creating files while it is changed.
func forceUmask(t *testing.T, mask int) {
	t.Helper()
	previous := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(previous) })
}

func readJournal(t *testing.T, runDir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(runDir, "journal.jsonl"))
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", filepath.Join(runDir, "journal.jsonl"), err)
	}
	return string(body)
}

// entryNames returns the names of dir's entries, in os.ReadDir's sorted order.
// The leftover assertions in this file are claims about WHICH names a directory
// holds, so they read the names rather than the DirEntry values; folding the
// read in keeps a failed ReadDir a fatal rather than something each call site
// has to re-handle.
func entryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestMovingTakesTheJournalWithIt(t *testing.T) {
	tmp := t.TempDir()
	runDir := makeRun(t, filepath.Join(tmp, "runs", "tevel-a1"), "{}\n")
	archiveRoot := filepath.Join(tmp, "archive")

	result, err := Move(runDir, archiveRoot, "tevel-a1", when)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}

	if !result.Moved {
		t.Error("Moved = false, want true")
	}
	if result.RunID != "tevel-a1" {
		t.Errorf("RunID = %q, want %q", result.RunID, "tevel-a1")
	}
	if _, err := os.Stat(runDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the run directory is still there: stat err = %v, want not-exist", err)
	}
	if info, err := os.Stat(filepath.Join(result.Path, "journal.jsonl")); err != nil {
		t.Errorf("the journal did not come with it: %v", err)
	} else if !info.Mode().IsRegular() {
		t.Errorf("the archived journal is not a regular file: mode %v", info.Mode())
	}
	if base := filepath.Base(result.Path); base != "tevel-a1-20260728T123000Z" {
		t.Errorf("archived as %q, want %q", base, "tevel-a1-20260728T123000Z")
	}
}

// TestMoveCreatesTheArchiveRootWithItsParents covers
// `archive_root.mkdir(parents=True, exist_ok=True)`: the archive directory does
// not exist on the first reap of a fresh state_dir, and neither does its
// parent when state_dir itself is new.
func TestMoveCreatesTheArchiveRootWithItsParents(t *testing.T) {
	tmp := t.TempDir()
	runDir := makeRun(t, filepath.Join(tmp, "runs", "tevel-a1"), "{}\n")
	archiveRoot := filepath.Join(tmp, "fresh", "state", "archive")

	result, err := Move(runDir, archiveRoot, "tevel-a1", when)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if !result.Moved {
		t.Error("Moved = false, want true")
	}
	if info, err := os.Stat(archiveRoot); err != nil {
		t.Fatalf("the archive root was not created: %v", err)
	} else if !info.IsDir() {
		t.Fatalf("the archive root is not a directory: mode %v", info.Mode())
	}
}

// TestAThirdArchiveInTheSameSecondLandsAtDashThree proves the loop keeps
// counting rather than stopping at one alternative. A `if exists { suffix = 2 }`
// written as a single check instead of a loop would still land the second
// archive at -2, and fails here only on the third.
func TestAThirdArchiveInTheSameSecondLandsAtDashThree(t *testing.T) {
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "runs", "tevel-a1")
	archiveRoot := filepath.Join(tmp, "archive")

	wantNames := []string{
		"tevel-a1-20260728T123000Z",
		"tevel-a1-20260728T123000Z-2",
		"tevel-a1-20260728T123000Z-3",
	}
	contents := []string{"first\n", "second\n", "third\n"}

	for i, content := range contents {
		makeRun(t, runDir, content)
		result, err := Move(runDir, archiveRoot, "tevel-a1", when)
		if err != nil {
			t.Fatalf("Move %d: %v", i+1, err)
		}
		if base := filepath.Base(result.Path); base != wantNames[i] {
			t.Fatalf("archive %d landed at %q, want %q", i+1, base, wantNames[i])
		}
		if got := readJournal(t, result.Path); got != content {
			t.Errorf("archive %d holds %q, want %q", i+1, got, content)
		}
	}
}

// TestPlanAgreesWithMoveOnTheSuffix is criterion 7 itself: a predicted path
// must equal the used path.
//
// It is exercised for BOTH the unsuffixed and the suffixed case, because the
// two are resolved by different parts of the loop — a Plan that agreed only on
// the unsuffixed name would still let the dead-worker release write a `bd` note
// naming a path the move never used, which is the exact failure the split
// between Plan and Move exists to prevent.
func TestPlanAgreesWithMoveOnTheSuffix(t *testing.T) {
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, "runs", "tevel-a1")
	archiveRoot := filepath.Join(tmp, "archive")
	// Move creates the archive root itself; Plan does not. Create it up front so
	// the first Plan below is asking about a directory that exists, which is the
	// state a real caller sees (the release predicts a path for a run whose
	// archive/ is long since there).
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	for round, content := range []string{"first\n", "second\n"} {
		predicted, err := Plan(archiveRoot, "tevel-a1", when)
		if err != nil {
			t.Fatalf("round %d Plan: %v", round+1, err)
		}
		// Idempotent: asking twice with nothing changed in between answers
		// the same, so a caller may predict, log, and only then move.
		again, err := Plan(archiveRoot, "tevel-a1", when)
		if err != nil {
			t.Fatalf("round %d second Plan: %v", round+1, err)
		}
		if again != predicted {
			t.Errorf("round %d: Plan is not idempotent: %q then %q",
				round+1, predicted, again)
		}

		makeRun(t, runDir, content)
		result, err := Move(runDir, archiveRoot, "tevel-a1", when)
		if err != nil {
			t.Fatalf("round %d Move: %v", round+1, err)
		}
		if result.Path != predicted {
			t.Errorf("round %d: Plan predicted %q but Move used %q — a caller "+
				"that wrote the prediction into a `bd` note would name a path "+
				"that does not exist", round+1, predicted, result.Path)
		}
	}
}

// TestArchivingARunDirectoryThatIsGoneIsNotAnError pins that Path is still the
// planned one — the caller wants the name it would have used even when there
// was nothing to move.
func TestArchivingARunDirectoryThatIsGoneIsNotAnError(t *testing.T) {
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "archive")

	result, err := Move(filepath.Join(tmp, "nope"), archiveRoot, "tevel-a1", when)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if result.Moved {
		t.Error("Moved = true, want false")
	}
	predicted, err := Plan(archiveRoot, "tevel-a1", when)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if result.Path != predicted {
		t.Errorf("Path = %q, want the planned %q", result.Path, predicted)
	}
	if base := filepath.Base(result.Path); base != "tevel-a1-20260728T123000Z" {
		t.Errorf("Path base = %q, want %q", base, "tevel-a1-20260728T123000Z")
	}
}

// nameTooLong is a single path COMPONENT longer than NAME_MAX (255 on every
// filesystem this package runs on). The kernel refuses to look it up regardless
// of privilege, which is the whole point: it provokes a non-ignored stat errno
// without a chmod, and therefore without a uid-0 escape hatch.
var nameTooLong = strings.Repeat("x", 300)

// TestPlanReportsANameTooLongStatError is the test that holds Plan's error
// return, and it holds it at any uid.
//
// A chmod-000 fixture cannot carry this claim in CI: chmod does not deny root,
// so such a fixture cannot produce EACCES there and has to skip. CI runs
// `mise run go:test` in an image with no USER directive, i.e. as uid 0, and
// that task runs `go test -count=1 ./...` with no -v, so the skip would be
// invisible and the package would still report `ok`. Without this test, the one
// proof that Plan returns an error at all would be missing in the environment
// that gates the merge.
//
// ENAMETOOLONG (errno 36) is not one of the four errnos pathExists treats as
// "absent", so Plan reports it exactly as it does EACCES rather than answering
// with a path, proven by a fixture that needs no privilege and no cleanup.
func TestPlanReportsANameTooLongStatError(t *testing.T) {
	got, err := Plan(t.TempDir(), nameTooLong, when)
	if err == nil {
		t.Fatalf("Plan returned %q and no error, want an error — an "+
			"ENAMETOOLONG stat must be reported, not read as absent", got)
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("Plan error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
}

// TestMoveReportsANameTooLongStatErrorOnTheRunDir holds Move's error return for
// a non-ignored stat errno on the run directory, provoked without privilege for
// the reason spelled out above TestPlanReportsANameTooLongStatError.
//
// The over-long component is in the RUN DIRECTORY's path, not in the run id:
// Move plans before it stats the run directory, so an over-long run id would
// fail inside Plan and never reach the check this test is about.
func TestMoveReportsANameTooLongStatErrorOnTheRunDir(t *testing.T) {
	tmp := t.TempDir()
	runDir := filepath.Join(tmp, nameTooLong)

	result, err := Move(runDir, filepath.Join(tmp, "archive"), "tevel-a1", when)
	if err == nil {
		t.Fatalf("Move returned %+v and no error, want an error — an "+
			"unreadable run directory must not be reported as an archived no-op",
			result)
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("Move error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
}

// TestMoveCopiesADirectoryTreeOnTheCrossDeviceFallback exercises copyTree
// directly: it is the tree-copy SEMANTICS half of the cross-device fallback —
// nesting, symlinks-as-symlinks, and mode bits — and it runs unconditionally,
// on any filesystem, with no privilege and no mount layout.
//
// The WIRING half (that movePath reaches this function at all, only on EXDEV,
// and deletes the source afterwards) is
// TestMovePathCopiesAndRemovesTheSourceOnACrossDeviceRename below, which
// supplies EXDEV through the `rename` variable, together with
// TestMovePathRefusesToMoveOntoAnExistingDirectory for the only-on-EXDEV half.
// Keeping the semantics apart from the wiring is deliberate: the mode and
// symlink assertions here do not depend on how the errno is provoked.
//
// GROUP-WRITE UNDER A FORCED UMASK IS THE MODE FIXTURE ON PURPOSE, and neither
// half of that is decoration. copyFile sets its file's mode twice — once through
// O_CREATE's perm, once through an explicit os.Chmod — and the creating
// syscall's mode is masked by the umask, so ONLY BITS THE UMASK STRIPS can tell
// the chmod from the syscall. Under umask 022 os.OpenFile(…, 0o660) lands on
// 0o640 and the assertion below catches a deleted chmod; under umask 002 it
// lands on 0o660 and the same assertion passes with the chmod gone. Measured
// before this fixture forced anything: BOTH mode mutants were killed under umask
// 022 and SURVIVED under 002 and 000. (The directory mutant is now also caught
// by copyTree's fixed-0o755 MkdirAll, which cannot reproduce the source's bits
// under any umask. The file mutant hangs on this forcing alone, because
// copyFile's O_CREATE perm IS the source's mode.)
//
// So the umask is forced to 022 and then PROVEN to strip 0o022, which makes the
// group-write bit unreachable by any creating syscall whatever perm it asks for
// — an explicit chmod becomes the only thing that can satisfy these assertions.
// The probe fails loudly if that ever stops being true (a default ACL, some
// future filesystem), because a fixture that quietly stops discriminating is
// worse than one that says so.
//
// The source modes are set with an explicit os.Chmod rather than trusting
// os.WriteFile's and os.MkdirAll's perm arguments, for the same masking reason:
// a fixture that never had the group-write bit could not detect a destination
// that lost it. Note that the source self-check below is NOT enough on its own —
// chmod reproduces those modes under every umask, so it proves the fixture was
// built, never that it can still discriminate.
func TestMoveCopiesADirectoryTreeOnTheCrossDeviceFallback(t *testing.T) {
	forceUmask(t, 0o022)
	tmp := t.TempDir()
	// The forced umask must actually strip the bit the mode assertions below
	// hang on. Requesting every bit and getting group-write anyway would mean
	// the creating syscalls could reproduce the fixture's modes by themselves,
	// and every assertion in this test would pass with copyTree's and copyFile's
	// chmods deleted.
	probeDir := filepath.Join(tmp, "umask-probe-dir")
	if err := os.Mkdir(probeDir, 0o777); err != nil {
		t.Fatalf("Mkdir(probe): %v", err)
	}
	probeFile := filepath.Join(tmp, "umask-probe-file")
	if err := os.WriteFile(probeFile, nil, 0o666); err != nil {
		t.Fatalf("WriteFile(probe): %v", err)
	}
	for _, probe := range []struct {
		what string
		path string
	}{
		{"a directory created at 0o777", probeDir},
		{"a file created at 0o666", probeFile},
	} {
		info, err := os.Lstat(probe.path)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", probe.what, err)
		}
		// 0o020 exactly, not 0o022: group-write is the bit all three fixtures
		// below carry, and other-write is not something they claim.
		if perm := info.Mode().Perm(); perm&0o020 != 0 {
			t.Fatalf("%s came out %v, so the umask is not stripping the "+
				"group-write bit this fixture depends on — the mode assertions "+
				"below would pass with copyTree's and copyFile's chmods deleted, "+
				"so fix the fixture rather than the assertions", probe.what, perm)
		}
	}
	src := filepath.Join(tmp, "run")
	nested := filepath.Join(src, "nested")
	makeRun(t, nested, "inner\n")
	topFile := filepath.Join(src, "top.txt")
	if err := os.WriteFile(topFile, []byte("top\n"), 0o660); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// A symlink must be recreated AS a symlink, and a DANGLING one is the case
	// that distinguishes the two: following it would fail outright rather than
	// copying something wrong.
	if err := os.Symlink("nowhere", filepath.Join(src, "dangling")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	sourceModes := []struct {
		path string
		mode os.FileMode
	}{{topFile, 0o660}, {nested, 0o770}, {src, 0o770}}
	for _, want := range sourceModes {
		if err := os.Chmod(want.path, want.mode); err != nil {
			t.Fatalf("Chmod(%q, %v): %v", want.path, want.mode, err)
		}
	}
	// The fixture is only a discriminator if the group-write bit actually stuck
	// — on a filesystem with default ACLs, or under a stricter umask than the
	// chmod above assumes, it might not have.
	for _, want := range sourceModes {
		info, err := os.Lstat(want.path)
		if err != nil {
			t.Fatalf("Lstat(%q): %v", want.path, err)
		}
		if perm := info.Mode().Perm(); perm != want.mode {
			t.Fatalf("the SOURCE %q is mode %v, want %v — without the "+
				"group-write bit this fixture cannot detect a lost chmod, so "+
				"fix the fixture", want.path, perm, want.mode)
		}
	}

	dst := filepath.Join(tmp, "archived")
	if err := copyTree(src, dst); err != nil {
		t.Fatalf("copyTree: %v", err)
	}

	if got := readJournal(t, filepath.Join(dst, "nested")); got != "inner\n" {
		t.Errorf("nested journal = %q, want %q", got, "inner\n")
	}
	for _, check := range []struct {
		what string
		path string
		want os.FileMode
	}{
		{"top.txt", filepath.Join(dst, "top.txt"), 0o660},
		{"the copied tree's root directory", dst, 0o770},
		{"the copied nested directory", filepath.Join(dst, "nested"), 0o770},
	} {
		info, err := os.Lstat(check.path)
		if err != nil {
			t.Fatalf("Lstat(%s): %v", check.what, err)
		}
		if perm := info.Mode().Perm(); perm != check.want {
			t.Errorf("%s is mode %v, want %v — copy2/copystat preserves mode "+
				"bits, and no creating syscall here reproduces them (MkdirAll "+
				"asks for a fixed 0o755, and O_CREATE's perm is umask-masked), "+
				"so the explicit chmod is the only thing that can", check.what,
				perm, check.want)
		}
	}
	linkInfo, err := os.Lstat(filepath.Join(dst, "dangling"))
	if err != nil {
		t.Fatalf("Lstat(dangling): %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Errorf("dangling copied as mode %v, want a symlink", linkInfo.Mode())
	}
	if target, err := os.Readlink(filepath.Join(dst, "dangling")); err != nil {
		t.Errorf("Readlink: %v", err)
	} else if target != "nowhere" {
		t.Errorf("dangling points at %q, want %q", target, "nowhere")
	}
}

// TestCopyTreeCreatesADestinationItCanWriteIntoRegardlessOfTheSourceMode is
// ROOT-PROOF, and the reason it exists is that a fixture exercising the missing
// write bit cannot see a regression to creating dst at the source's mode at euid
// 0: CAP_DAC_OVERRIDE ignores the bit, so both orderings succeed. CI runs as uid
// 0, so without this the fix would be unguarded in the environment that gates
// the merge, which is the exact shape of the chmod/ENAMETOOLONG pairing above.
//
// It reads the mode instead of exercising a permission, and reading a mode needs
// no privilege. copyTree refuses a non-regular file (see
// TestCopyTreeRefusesAFifoRatherThanHanging), and it does so INSIDE the child
// loop — after the destination has been created and before the trailing chmod
// applies the source's bits. That failure therefore freezes the destination at
// its creation mode and makes the creation mode observable, which it otherwise
// never is.
//
// The assertion is the owner-write bit rather than a literal 0o755: the creation
// mode is not a contract, the property is. copyDir can descend into a directory
// it just made whatever the source's bits were, and this is the only window onto
// that which survives CAP_DAC_OVERRIDE.
//
// The copy runs under the same bounded wait as
// TestCopyTreeRefusesAFifoRatherThanHanging and for its reason: with the
// non-regular-file guard removed, copyFile blocks forever opening the fifo, and
// an unbounded call here would hang the whole suite until the go test timeout
// rather than naming the fixture that stopped working.
func TestCopyTreeCreatesADestinationItCanWriteIntoRegardlessOfTheSourceMode(t *testing.T) {
	forceUmask(t, 0o022)
	tmp := t.TempDir()
	src := filepath.Join(tmp, "run")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", src, err)
	}
	if err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o600); err != nil {
		t.Skipf("cannot create a fifo at %q, so this filesystem cannot stop the "+
			"copy inside the child loop: %v", filepath.Join(src, "pipe"), err)
	}
	if err := os.Chmod(src, 0o500); err != nil {
		t.Fatalf("Chmod(%q, 0o500): %v", src, err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(src, 0o755); err != nil {
			t.Errorf("restoring %q's mode: %v", src, err)
		}
	})

	dst := filepath.Join(tmp, "archived")
	result := make(chan error, 1)
	go func() { result <- copyTree(src, dst) }()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("copyTree copied a fifo without complaint — this test needs " +
				"that refusal to stop the copy between the destination's creation " +
				"and its chmod, so fix the fixture")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("copyTree did not return within 10s: the non-regular-file guard " +
			"is gone and copyFile is blocked opening the fifo, so this fixture " +
			"can no longer stop the copy where it needs to")
	}

	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("the destination was not created before the copy failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o200 == 0 {
		t.Errorf("the destination was created as %v, without the owner-write bit "+
			"— it was created at the SOURCE's 0o500 rather than at a mode "+
			"copyTree can write children into, which is what makes a read-only "+
			"source directory fail", perm)
	}
}

// failRenameWith points movePath's rename at a substitute that touches nothing
// and reports errno, restoring the real os.Rename afterwards.
//
// The substitute's error is shaped exactly the way os.Rename shapes a failed
// syscall — an *os.LinkError wrapping the raw errno — and assertRenameErrorShape
// proves that IS the shape rather than assuming it, so the substitution cannot
// quietly drift into testing an error os.Rename never produces.
func failRenameWith(t *testing.T, errno syscall.Errno) {
	t.Helper()
	previous := rename
	t.Cleanup(func() { rename = previous })
	rename = func(oldname, newname string) error {
		return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: errno}
	}
}

// assertRenameErrorShape proves the one thing failRenameWith takes on trust: a
// real os.Rename reports a failed syscall as an *os.LinkError around a raw
// syscall.Errno, which is what makes errors.Is(err, syscall.EXDEV) in movePath
// match a substituted error exactly as it matches a real one.
//
// ENOENT is the errno used to ask, because a missing source provokes it on any
// filesystem, at any privilege, with no mount layout — the same reason the
// ENAMETOOLONG tests above use the errno they do.
func assertRenameErrorShape(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	err := os.Rename(filepath.Join(tmp, "absent"), filepath.Join(tmp, "target"))
	var linkErr *os.LinkError
	if !errors.As(err, &linkErr) {
		t.Fatalf("os.Rename over a missing source returned %#v, want an "+
			"*os.LinkError — failRenameWith's substitute reproduces that shape, "+
			"so if it has changed the substitute no longer resembles the real "+
			"thing and must be fixed", err)
	}
	if _, ok := linkErr.Err.(syscall.Errno); !ok {
		t.Fatalf("os.Rename wrapped %#v rather than a raw syscall.Errno — same "+
			"reason as above: fix failRenameWith to match", linkErr.Err)
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Errorf("os.Rename over a missing source = %v, want a match for ENOENT", err)
	}
}

// TestMovePathCopiesAndRemovesTheSourceOnACrossDeviceRename is the one test
// that drives movePath's EXDEV fallback to a successful copy, and it is
// device-independent: it runs on any host, CI included.
//
// It is what holds movePath's os.RemoveAll, and that removal is the headline
// guarantee of the package doc comment: a fallback that copies without
// removing reports Moved: true while the run sits in BOTH runs/ and archive/, so
// the live directory is not empty and the bead never becomes eligible for
// re-pickup.
//
// The stat-error tests above use ENAMETOOLONG because that errno can be
// provoked without privilege. EXDEV cannot be provoked without a
// second MOUNT: measured, rename(2) between two bind mounts of ONE filesystem —
// identical st_dev — still fails EXDEV, and creating that second mount needs
// CAP_SYS_ADMIN in a mount namespace ("must be superuser to use mount" without
// one), which is another environment-dependent skip rather than a companion. So
// the errno is supplied through the `rename` variable instead, and everything
// after it — the EXDEV predicate, the tree copy, and the source removal — is the
// real code path on real files.
func TestMovePathCopiesAndRemovesTheSourceOnACrossDeviceRename(t *testing.T) {
	assertRenameErrorShape(t)

	tmp := t.TempDir()
	src := makeRun(t, filepath.Join(tmp, "runs", "tevel-a1"), "outer\n")
	makeRun(t, filepath.Join(src, "nested"), "inner\n")
	dst := filepath.Join(tmp, "archive", "tevel-a1-20260728T123000Z")

	failRenameWith(t, syscall.EXDEV)
	if err := movePath(src, dst); err != nil {
		t.Fatalf("movePath on an EXDEV rename: %v — the fallback must copy "+
			"rather than propagate the rename error", err)
	}

	if got := readJournal(t, dst); got != "outer\n" {
		t.Errorf("the copied journal = %q, want %q", got, "outer\n")
	}
	if got := readJournal(t, filepath.Join(dst, "nested")); got != "inner\n" {
		t.Errorf("the copied nested journal = %q, want %q", got, "inner\n")
	}
	if _, err := os.Stat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the source is still there after the fallback: stat err = %v, "+
			"want not-exist — a copy that does not remove the source leaves the "+
			"run in both runs/ and archive/, which ends the bead's eligibility "+
			"to be picked up again while Move still reports Moved: true", err)
	}
}

// TestMovePathKeepsTheSourceWhenTheFallbackCopyFails is the other half of the
// removal's contract, and it too runs everywhere.
//
// The removal is ordered AFTER a successful copy and must stay there: a fallback
// that removed the source regardless — a deferred RemoveAll, or one that ignored
// copyTree's error — would delete the only record that the run happened at all,
// which is the loss the EXDEV branch exists to prevent. An over-long destination
// component makes the copy fail with no privilege and no special filesystem.
func TestMovePathKeepsTheSourceWhenTheFallbackCopyFails(t *testing.T) {
	tmp := t.TempDir()
	src := makeRun(t, filepath.Join(tmp, "runs", "tevel-a1"), "body\n")

	failRenameWith(t, syscall.EXDEV)
	err := movePath(src, filepath.Join(tmp, "archive", nameTooLong))
	if err == nil {
		t.Fatal("movePath returned no error though the fallback copy could not " +
			"create its destination, want the copy's error")
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Errorf("movePath error = %v, want one matching syscall.ENAMETOOLONG", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("the source is gone after a FAILED fallback copy (stat: %v) — a "+
			"fallback whose copy failed must leave the run where it is, not "+
			"delete the only record that it happened", err)
	}
	if got := readJournal(t, src); got != "body\n" {
		t.Errorf("the source journal = %q, want %q — the run must be left intact, "+
			"not partially removed", got, "body\n")
	}
}

// TestMovePathRefusesToMoveOntoAnExistingDirectory turns movePath's
// os.Rename-refuses-a-directory comment into a test, and is the discriminator
// for the EXDEV predicate: TestMovePathCopiesAndRemovesTheSourceOnACrossDeviceRename
// shows that EXDEV falls back, not that any other errno does not.
//
// Two claims, one fixture. The comment's claim: Go's os.Rename Lstats newname
// and returns EEXIST for an existing directory, where POSIX rename(2) would
// silently replace an EMPTY one. The predicate's claim: a NON-EXDEV rename
// failure is propagated rather than retried as a copy. Widen the predicate to
// fall back on any error and this test fails three ways at once: no error comes
// back, the destination directory acquires the source's contents, and the source
// is deleted.
//
// Reaching movePath directly rather than through Move is deliberate: Plan
// guarantees Move never hands movePath an existing target, so the only way to
// this branch is a race, and the test states the invariant the race would break.
func TestMovePathRefusesToMoveOntoAnExistingDirectory(t *testing.T) {
	tmp := t.TempDir()
	src := makeRun(t, filepath.Join(tmp, "run"), "body\n")
	dst := filepath.Join(tmp, "existing")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	err := movePath(src, dst)
	if err == nil {
		t.Fatal("movePath onto an existing directory returned no error, want " +
			"EEXIST — losing the loser of a Plan/rename race is better than " +
			"losing its contents")
	}
	if !errors.Is(err, syscall.EEXIST) {
		t.Errorf("movePath error = %v, want one matching syscall.EEXIST", err)
	}
	if names := entryNames(t, dst); len(names) != 0 {
		t.Errorf("the existing directory gained %v — the refusal must not have "+
			"fallen back to a copy", names)
	}
	if got := readJournal(t, src); got != "body\n" {
		t.Errorf("the source journal = %q, want %q — nothing may be moved or "+
			"deleted when the rename is refused", got, "body\n")
	}
}

// TestCopyTreeRefusesAFifoRatherThanHanging pins copyTree's non-regular-file
// arm, whose absence is a HANG rather than a wrong answer — which is why it is
// worth a test even though nothing under a run directory is a fifo today.
//
// Copying one opens and reads it; opening a fifo read-only blocks until a writer
// appears, and there is never a writer here. So with the guard removed,
// copyFile's os.Open never returns and the whole suite dies on the go test
// timeout ten minutes later, in another package's name. The bounded wait below
// turns that into a named failure in seconds.
func TestCopyTreeRefusesAFifoRatherThanHanging(t *testing.T) {
	tmp := t.TempDir()
	src := makeRun(t, filepath.Join(tmp, "run"), "{}\n")
	fifo := filepath.Join(src, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("cannot create a fifo at %q, so this filesystem cannot express "+
			"the case: %v", fifo, err)
	}

	result := make(chan error, 1)
	go func() { result <- copyTree(src, filepath.Join(tmp, "archived")) }()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("copyTree copied a fifo without complaint, want an error")
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("copyTree error = %v, want one naming the non-regular file", err)
		}
		if !strings.Contains(err.Error(), fifo) {
			t.Errorf("copyTree error = %v, want it to name %q so an operator "+
				"knows which entry stopped the archive", err, fifo)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("copyTree did not return within 10s: the non-regular-file " +
			"guard is gone and copyFile is blocked opening the fifo for " +
			"reading, which is the hang the guard exists to prevent")
	}
}

// TestCopyDirCreatesNoDestinationUntilItHasReadTheSource is the test that holds
// copyDir's read-before-create ordering, and the archive suffix that ordering
// protects, at any uid.
//
// A 0o000 source fixture cannot: root reads an unreadable directory, so such a
// test has to skip as root. CI runs `mise run go:test` in an image with no USER
// directive, i.e. as uid 0, and that task runs `go test -count=1 ./...` with no
// -v, so a package whose privilege-guarded tests all skip still reports `ok` and
// contributes ZERO coverage in the environment that gates the merge. The
// over-long component is refused by the kernel at any privilege, the same
// reason TestPlanReportsANameTooLongStatError uses it. This test reads the
// leftovers and the next Plan's answer, not the call order (see copyDir).
//
// Reaching copyDir DIRECTLY is deliberate, for the same kind of reason
// TestMovePathRefusesToMoveOntoAnExistingDirectory reaches movePath directly:
// copyTree's own os.Lstat(src) fails on an over-long component first, so going
// in through copyTree would never reach copyDir's ReadDir at all.
//
// MEASURED AGAINST THE PRE-CHANGE BODY, at uid 1000 AND under `unshare -r`:
// dst existed, the archive root held [tevel-a1-20260728T123000Z] and Plan
// answered ...-2. The mechanism is privilege-independent, which is the point.
func TestCopyDirCreatesNoDestinationUntilItHasReadTheSource(t *testing.T) {
	tmp := t.TempDir()
	// Move creates the archive root before it plans, so the fixture mirrors that.
	archiveRoot := filepath.Join(tmp, "archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archiveRoot, err)
	}
	dst := joinPath(archiveRoot, ArchiveName("tevel-a1", when))
	src := filepath.Join(tmp, nameTooLong)

	err := copyDir(src, dst, 0o755)

	// Precondition: errno 36 is refused for root and non-root alike, which is
	// the entire reason this test can carry the claim where the one above skips.
	if err == nil {
		t.Fatal("copyDir over an over-long source component returned no error — " +
			"the fixture no longer provokes ENAMETOOLONG, so fix it")
	}
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("copyDir error = %v, want one matching syscall.ENAMETOOLONG", err)
	}

	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the destination %q exists after a copy that could not read its "+
			"source: lstat err = %v, want not-exist — copyDir must read the "+
			"source's entries before it creates anything", dst, err)
	}
	if names := entryNames(t, archiveRoot); len(names) != 0 {
		t.Errorf("the archive root holds %v after a copy that read nothing, want "+
			"nothing", names)
	}
	next, err := Plan(archiveRoot, "tevel-a1", when)
	if err != nil {
		t.Fatalf("Plan after the failed copy: %v", err)
	}
	if want := joinPath(archiveRoot, ArchiveName("tevel-a1", when)); next != want {
		t.Errorf("the next Plan for this run = %q, want the UNSUFFIXED %q — a "+
			"\"-2\" here means the next archive of this run is numbered "+
			"differently from the archive that was planned", next, want)
	}
}

// IsArchiveOf recognises exactly the names ArchiveName and Plan produce for a
// run, and not a longer run id that shares the prefix.
func TestIsArchiveOfMatchesOnlyTheRunsOwnArchiveNames(t *testing.T) {
	name := ArchiveName("tevel-a1", when)
	cases := []struct {
		name, runID string
		want        bool
	}{
		{name, "tevel-a1", true},
		{name + "-2", "tevel-a1", true},
		{name + "-17", "tevel-a1", true},
		{ArchiveName("tevel-a1-x", when), "tevel-a1", false},
		{ArchiveName("tevel-a1.2", when), "tevel-a1", false},
		{name, "tevel-a", false},
		{name + "-", "tevel-a1", false},
		{name + "-x", "tevel-a1", false},
		{name + "x", "tevel-a1", false},
		{"tevel-a1-2026", "tevel-a1", false},
		{"tevel-a1", "tevel-a1", false},
	}
	for _, c := range cases {
		if got := IsArchiveOf(c.name, c.runID); got != c.want {
			t.Errorf("IsArchiveOf(%q, %q) = %v, want %v", c.name, c.runID, got, c.want)
		}
	}
	// Plan's own collision name round-trips.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
		t.Fatal(err)
	}
	second, err := Plan(root, "tevel-a1", when)
	if err != nil {
		t.Fatal(err)
	}
	if !IsArchiveOf(filepath.Base(second), "tevel-a1") || !strings.HasSuffix(second, "-2") {
		t.Errorf("Plan's collision name %q is not recognised", second)
	}
}
