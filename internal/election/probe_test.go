package election

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProbeMissingLockReportsNotRunningAndCreatesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")

	got, err := Probe(dir)
	if err != nil {
		t.Fatalf("Probe(missing): %v", err)
	}
	if got.Running {
		t.Fatalf("Probe(missing).Running = true, want false")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("Probe created state dir %s (stat err = %v)", dir, err)
	}
}

func TestProbeUnlockedLockIgnoresStalePID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, LockFilename)
	if err := os.WriteFile(path, []byte("424242"), 0o644); err != nil {
		t.Fatalf("seed lock file: %v", err)
	}

	got, err := Probe(dir)
	if err != nil {
		t.Fatalf("Probe(unlocked): %v", err)
	}
	if got.Running {
		t.Fatalf("Probe(unlocked, stale pid).Running = true, want false")
	}
}

func TestProbeHeldLockReportsRunningWithHolderPID(t *testing.T) {
	dir := t.TempDir()
	holder, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = holder.Release() }()
	if ok, err := holder.TryAcquire(); err != nil || !ok {
		t.Fatalf("TryAcquire() = %v, %v; want true, nil", ok, err)
	}

	got, err := Probe(dir)
	if err != nil {
		t.Fatalf("Probe(held): %v", err)
	}
	if !got.Running {
		t.Fatalf("Probe(held).Running = false, want true")
	}
	if got.PID != os.Getpid() {
		t.Fatalf("Probe(held).PID = %d, want %d", got.PID, os.Getpid())
	}
}
