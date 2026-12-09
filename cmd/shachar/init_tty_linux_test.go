package main

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsTerminalRejectsNonTerminals(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	reg, err := os.CreateTemp(t.TempDir(), "reg")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg.Close() }()
	for name, f := range map[string]*os.File{"/dev/null": null, "pipe": r, "regular file": reg} {
		if isTerminal(f) {
			t.Errorf("isTerminal(%s) = true", name)
		}
	}
}

// TestIsTerminalAcceptsAPseudoTerminal is the only test of isTerminal's
// positive path: every other row expects false, so an always-false isTerminal
// passes all of them. That makes a skip here dangerous. Under CI (CI is set,
// as GitHub Actions sets it) an unopenable /dev/ptmx FAILS instead, so the gate
// that decides the merge always proves the positive path. A developer machine
// or sandbox with no pty may still skip.
func TestIsTerminalAcceptsAPseudoTerminal(t *testing.T) {
	f, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no pseudo-terminal available under CI, so isTerminal's positive path is unproven: %v", err)
		}
		t.Skipf("no pseudo-terminal available: %v", err)
	}
	defer func() { _ = f.Close() }()
	if !isTerminal(f) {
		t.Error("isTerminal(/dev/ptmx) = false")
	}
}
