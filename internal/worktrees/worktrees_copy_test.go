package worktrees

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

// TestCopyInCopiesTheProductionEntryThroughASymlinkedTmpdirRoot is invariant
// (f): the legitimate "infra/ansible/.vault_pass" copy still works when the
// worktree is handed over UNRESOLVED, through a symlinked parent (the symlinked
// TMPDIR shape). copyIn resolves the root once; a copyIn that compared resolved
// targets against the unresolved worktree spelling would read every entry as an
// escape and fail this.
func TestCopyInCopiesTheProductionEntryThroughASymlinkedTmpdirRoot(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	tmp := mustResolve(t, t.TempDir())
	realTmp := mustMkdirAll(t, filepath.Join(tmp, "real", "tmp"))
	linkTmp := mustSymlink(t, realTmp, filepath.Join(tmp, "tmplink"))
	wt := mustMkdirAll(t, filepath.Join(linkTmp, "wt"))

	if err := copyInErr(cfg, wt); err != nil {
		t.Fatalf("copyIn through a symlinked root: %v", err)
	}
	copied := filepath.Join(realTmp, "wt", "infra", "ansible", ".vault_pass")
	got, err := os.ReadFile(copied)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", copied, err)
	}
	if string(got) != "hunter2" {
		t.Errorf("copied content = %q, want %q", got, "hunter2")
	}
	info, err := os.Stat(copied)
	if err != nil {
		t.Fatalf("Stat(%q): %v", copied, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("copied mode = %#o, want %#o", perm, 0o600)
	}
}

// TestCopyInSkipsAMissingSource proves copyIn's doc comment: "A missing
// source is silently skipped." Calls copyIn directly (this file is `package worktrees`) so
// the assertion is scoped to exactly the function the doc comment describes,
// rather than routing through Ensure and its unrelated git/setup steps.
func TestCopyInSkipsAMissingSource(t *testing.T) {
	cfg, _ := newTestConfig(t)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	worktree := t.TempDir()

	if err := copyInErr(cfg, worktree); err != nil {
		t.Fatalf("copyIn: want nil error for a missing source (silently skipped), got %v", err)
	}
	// Assert the target is genuinely absent, not just that copyIn returned
	// nil — a mutant that fabricates an empty file at target while still
	// returning nil would slip past an err-only check.
	target := filepath.Join(worktree, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Errorf("target %q exists (stat err = %v), want absent — a missing source must be skipped, not fabricated", target, statErr)
	}
	// And "skipped" is the whole of it: NOT EVEN AN EMPTY PARENT. Hoisting
	// os.MkdirAll above the missing-source `continue` leaves the target
	// assertion above perfectly green while littering every worktree with
	// empty directories for entries the repo does not track — so the parent
	// needs its own assertion rather than being implied by the target's.
	parent := filepath.Join(worktree, "infra", "ansible")
	if _, statErr := os.Stat(parent); !os.IsNotExist(statErr) {
		t.Errorf("parent %q exists (stat err = %v), want absent — a skipped entry must create nothing at all", parent, statErr)
	}
}

// TestCopyInPropagatesAFailureWhenTheTargetPathIsObstructed proves the other
// half of copyIn's doc comment: "any other failure propagates."
//
// The natural instance is an unreadable source, but CI runs as UID 0 (see bd
// memories ci-runs-as-root-privilege-guarded-tests-vanish), where a
// permission-denied read is bypassed — an EACCES fixture would silently
// contribute zero coverage there with no output saying so. It also cannot be
// reached via a directory-as-source: copyEntry's own missing-source check
// (`!info.Mode().IsRegular()`) treats a directory exactly like a missing
// file and skips it (proven by TestCopyInSkipsAMissingSource above), so a
// directory source exercises Finding 1's path, not this one.
//
// Instead this obstructs the TARGET side: "infra" pre-exists in the worktree
// as a plain file where copyIn needs to create it as a directory
// (target.parent.mkdir's Go equivalent, os.MkdirAll). mkdir(2) returns
// ENOTDIR for a non-directory path component regardless of privilege —
// verified locally both as the normal user and under `unshare -r` (root) —
// so this formulation needs no privilege guard at all.
func TestCopyInPropagatesAFailureWhenTheTargetPathIsObstructed(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "infra"), []byte("blocking"), 0o644); err != nil {
		t.Fatalf("WriteFile(obstruction): %v", err)
	}

	if err := copyInErr(cfg, worktree); err == nil {
		t.Fatalf("copyIn: want an error when the target path is obstructed, got nil")
	}
}

// TestCopyInRefusesAnAbsoluteCopyPathRatherThanRewritingTheSource is part of
// invariant (a). An ABSOLUTE copy_paths entry is refused by copyEntry's
// filepath.IsLocal check before anything is resolved, stat'ed or created.
//
// The content assertion, not the error assertion, is the one that catches the
// dangerous shape: an implementation that let the absolute entry win on both
// sides (repo_root / "/x" == worktree / "/x" == "/x") with no refusal would
// read the credential and write it back over itself — TRUNCATING AND
// REWRITING IT IN PLACE — and the mode/mtime restore would make that nearly
// invisible.
func TestCopyInRefusesAnAbsoluteCopyPathRatherThanRewritingTheSource(t *testing.T) {
	cfg, _ := newTestConfig(t)
	outside := filepath.Join(t.TempDir(), "abs_secret")
	if err := os.WriteFile(outside, []byte("hunter2"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", outside, err)
	}
	cfg.Worktree.CopyPaths = []string{outside} // absolute: must be refused, never joined
	worktree := t.TempDir()

	err := copyInErr(cfg, worktree)
	// Pins WHICH refusal fires: the lexical IsLocal one, ahead of containment
	// and of copyFile2's pre-existing-target refusal.
	assertConfigError(t, err, notLocalRefusal)
	got, readErr := os.ReadFile(outside)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", outside, readErr)
	}
	if string(got) != "hunter2" {
		t.Errorf("source content = %q, want %q — the credential was rewritten in place", got, "hunter2")
	}
}

// TestCopyInRefusesADirectoryTarget pins the DIRECTORY-TARGET refusal. A plain copy of "s.txt" onto "dst/" would copy INTO the directory,
// writing "dst/s.txt" and returning success.
// copyFile2's comment carries the reasoning for refusing instead; this asserts
// both halves of it — the refusal, and that nothing was filed away inside the
// directory.
func TestCopyInRefusesADirectoryTarget(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	worktree := t.TempDir()
	obstruction := filepath.Join(worktree, "infra", "ansible", ".vault_pass")
	if err := os.MkdirAll(obstruction, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", obstruction, err)
	}

	err := copyInErr(cfg, worktree)
	if err == nil {
		t.Errorf("copyIn: want an error when the target is a directory, got nil")
	} else if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("copyIn error = %v, want errs.ErrConfig", err)
	} else if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("copyIn error = %v, want %q", err, "already exists")
	}
	entries, readErr := os.ReadDir(obstruction)
	if readErr != nil {
		t.Fatalf("ReadDir(%q): %v", obstruction, readErr)
	}
	if len(entries) != 0 {
		t.Errorf("directory target contains %d entries, want 0 — the credential must not be filed inside it", len(entries))
	}
}

// TestCopyInSkipsANonRegularSourceWithoutBlocking is a HANG test, and it is
// written as one on purpose.
//
// copyIn's skip test is `!info.Mode().IsRegular()`, the whole regular-file test. Weakening it to info.IsDir() looks equivalent and is not: a
// FIFO source then reaches os.ReadFile, which blocks until somebody opens the
// write end — forever, in a scheduler tick that has nobody to do that. The
// symptom is a tick that never finishes rather than one that fails, which is
// strictly harder to diagnose.
//
// The bounded select is what keeps a regression here from taking the whole
// package down with `go test`'s global timeout, the same shape internal/naming
// used for its own non-terminating mutant.
func TestCopyInSkipsANonRegularSourceWithoutBlocking(t *testing.T) {
	cfg, repo := newTestConfig(t)
	dir := filepath.Join(repo, "infra", "ansible")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	fifo := filepath.Join(dir, ".vault_pass")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%q): %v", fifo, err)
	}
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	worktree := t.TempDir()

	done := make(chan error, 1)
	go func() { done <- copyInErr(cfg, worktree) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("copyIn: want nil for a FIFO source (skipped, as Path.is_file() is False), got %v", err)
		}
	case <-time.After(5 * time.Second):
		// Deliberately not t.Fatal-from-the-goroutine: the blocked read
		// cannot be cancelled, so this reports from the test goroutine and
		// lets the process reap the leaked one at exit.
		t.Fatalf("copyIn blocked for 5s on a FIFO source — the skip test must be !IsRegular(), not IsDir()")
	}

	target := filepath.Join(worktree, "infra", "ansible", ".vault_pass")
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Errorf("target %q exists (stat err = %v), want absent", target, statErr)
	}
}

// TestCopyInCreatesTheParentTheWriteActuallyResolvesTo pins that an inner ".."
// is applied LEXICALLY, so os.MkdirAll and the write name the same path even
// across a symlinked component. Entry "gate/../ansible/.vault_pass" with
// <wt>/gate -> <wt>/deep/actual: cleaned, it is <wt>/ansible/.vault_pass; read
// through the kernel, gate/.. would be <wt>/deep. The link target nests one
// level deeper than the link, or the two readings collapse and the test proves
// nothing — the pre-flight guard checks they differ. A target that kept the ".."
// would have MkdirAll create <wt>/ansible while the write opened
// <wt>/deep/ansible/.vault_pass and failed ENOENT.
func TestCopyInCreatesTheParentTheWriteActuallyResolvesTo(t *testing.T) {
	cfg, repo := newTestConfig(t)

	// repo/gate/ is a real directory, so the repo side reads the entry the
	// same way either way — only the worktree side diverges.
	mustMkdirAll(t, filepath.Join(repo, "gate"))
	ansibleDir := mustMkdirAll(t, filepath.Join(repo, "ansible"))
	secret := filepath.Join(ansibleDir, ".vault_pass")
	if err := os.WriteFile(secret, []byte("hunter2"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", secret, err)
	}
	if err := os.Chmod(secret, 0o600); err != nil {
		t.Fatalf("Chmod(%q): %v", secret, err)
	}
	cfg.Worktree.CopyPaths = []string{"gate/../ansible/.vault_pass"}

	wt := mustResolve(t, t.TempDir())
	deepActual := mustMkdirAll(t, filepath.Join(wt, "deep", "actual"))
	mustSymlink(t, deepActual, filepath.Join(wt, "gate"))

	kernelGateParent, err := filepath.EvalSymlinks(filepath.Join(wt, "gate") + "/..")
	if err != nil {
		t.Fatalf("EvalSymlinks(<wt>/gate/..): %v", err)
	}
	if kernelGateParent == wt {
		t.Fatalf("fixture collapsed: <wt>/gate/.. resolves through the kernel to the worktree root itself")
	}

	if err := copyInErr(cfg, wt); err != nil {
		t.Fatalf("copyIn: want nil error, got %v", err)
	}

	copied := filepath.Join(wt, "ansible", ".vault_pass")
	got, readErr := os.ReadFile(copied)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v — the write must land at the cleaned path", copied, readErr)
	}
	if string(got) != "hunter2" {
		t.Errorf("copied content = %q, want %q", got, "hunter2")
	}
	info, statErr := os.Stat(copied)
	if statErr != nil {
		t.Fatalf("Stat(%q): %v", copied, statErr)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("copied file mode = %#o, want %#o (the source's mode, unwidened)", mode, 0o600)
	}
	kernelParent := filepath.Join(wt, "deep", "ansible")
	if _, statErr := os.Stat(kernelParent); !os.IsNotExist(statErr) {
		t.Errorf("kernel-read parent %q exists (stat err = %v), want absent", kernelParent, statErr)
	}
}

// TestCopyInRefusesATargetThatIsAlreadyARegularFile used to assert the
// OPPOSITE of what it now does: it treated a pre-existing regular file at
// the target as the RE-COPY case, on the theory that Ensure re-copies into
// an ADOPTED worktree on a later tick. Ensure cannot actually produce that
// state — it returns at the `.git` check (worktrees.go:238-240) BEFORE
// copyIn is ever reached, so an adopted worktree's copy_paths entries are
// never re-copied — so the state this test was written for never occurs.
// What IS PR-reachable is `git add -f infra/ansible/.vault_pass`: a fresh
// worktree then holds a TRACKED regular file at the target, and the old
// overwrite silently replaced it with the vault password, which
// `git add -A` / `commit -a` swept to the remote (tevel-13jdt). This test
// now pins the fix: that shape is REFUSED, not overwritten.
//
// The stale bytes are a TRACKED PAGE rather than an arbitrary marker, to
// match the PR-reachable fixture exactly.
func TestCopyInRefusesATargetThatIsAlreadyARegularFile(t *testing.T) {
	cfg, repo := newTestConfig(t)
	writeSecret(t, repo)
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}

	worktree := t.TempDir()
	const trackedContent = "# a tracked page\n"
	target := filepath.Join(mustMkdirAll(t, filepath.Join(worktree, "infra", "ansible")), ".vault_pass")
	if err := os.WriteFile(target, []byte(trackedContent), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", target, err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatalf("Chmod(%q): %v", target, err)
	}

	assertConfigError(t, copyInErr(cfg, worktree), "already exists")

	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("ReadFile(%q): %v", target, readErr)
	}
	if string(got) != trackedContent {
		t.Errorf("target content = %q, want %q — the tracked page must not be overwritten", got, trackedContent)
	}
	info, statErr := os.Stat(target)
	if statErr != nil {
		t.Fatalf("Stat(%q): %v", target, statErr)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Errorf("target mode = %o, want 644 — the refusal must not touch the pre-existing target", perm)
	}
	source := filepath.Join(repo, "infra", "ansible", ".vault_pass")
	sourceGot, sourceErr := os.ReadFile(source)
	if sourceErr != nil {
		t.Fatalf("ReadFile(%q): %v", source, sourceErr)
	}
	if string(sourceGot) != "hunter2" {
		t.Errorf("source content = %q, want %q", sourceGot, "hunter2")
	}
}
