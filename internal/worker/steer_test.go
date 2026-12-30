package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSteerWriteAndClaimFIFO(t *testing.T) {
	runDir := t.TempDir()
	base := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)

	m1, err := WriteSteerFileAt(runDir, "brief", "reload brief", base)
	if err != nil {
		t.Fatalf("WriteSteerFileAt 1: %v", err)
	}
	m2, err := WriteSteerFileAt(runDir, "handoff", "please hand off", base.Add(time.Millisecond))
	if err != nil {
		t.Fatalf("WriteSteerFileAt 2: %v", err)
	}
	if m1.Schema != SteerSchema || m2.Schema != SteerSchema {
		t.Fatalf("schemas = %q, %q; want %q", m1.Schema, m2.Schema, SteerSchema)
	}

	fi, err := os.Stat(filepath.Join(runDir, SteerFilePrefix+m1.ID+".json"))
	if err != nil {
		t.Fatalf("stat steer file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("steer file mode = %o, want 0600", fi.Mode().Perm())
	}
	if !HasPendingSteerFiles(runDir) {
		t.Fatal("HasPendingSteerFiles = false, want true")
	}

	claimed, err := ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatalf("ClaimSteerFiles: %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("claimed %d files, want 2", len(claimed))
	}
	if claimed[0].Err != nil || claimed[1].Err != nil {
		t.Fatalf("unexpected claim errors: %v, %v", claimed[0].Err, claimed[1].Err)
	}
	if claimed[0].Message.ID != m1.ID || claimed[0].Message.Text != "reload brief" || claimed[0].Message.Kind != "brief" {
		t.Fatalf("claimed[0] = %+v, want %+v", claimed[0].Message, m1)
	}
	if claimed[1].Message.ID != m2.ID || claimed[1].Message.Text != "please hand off" || claimed[1].Message.Kind != "handoff" {
		t.Fatalf("claimed[1] = %+v, want %+v", claimed[1].Message, m2)
	}

	if HasPendingSteerFiles(runDir) {
		t.Fatal("HasPendingSteerFiles = true after claim, want false")
	}

	for _, c := range claimed {
		c.Remove()
		if _, err := os.Stat(c.AckedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("acked file %s still exists after Remove: %v", c.AckedPath, err)
		}
	}
}

func TestSteerRejectsOversizedMalformedWrongModeAndSymlink(t *testing.T) {
	runDir := t.TempDir()

	if _, err := WriteSteerFile(runDir, "brief", "   "); err == nil {
		t.Fatal("expected error for empty steer text")
	}
	if _, err := WriteSteerFile(runDir, "brief", strings.Repeat("a", SteerMaxBytes)); !errors.Is(err, ErrSteerTooLarge) {
		t.Fatalf("oversized WriteSteerFile err = %v, want ErrSteerTooLarge", err)
	}

	// 1. Oversized file directly in runDir.
	oversized := filepath.Join(runDir, "steer-0001-oversized.json")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("x", SteerMaxBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. Malformed JSON (0600).
	malformed := filepath.Join(runDir, "steer-0002-malformed.json")
	if err := os.WriteFile(malformed, []byte(`{"schema":`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 3. Wrong schema (0600).
	wrongSchema := filepath.Join(runDir, "steer-0003-schema.json")
	if err := os.WriteFile(wrongSchema, []byte(`{"schema":"wrong/v1","id":"0003-schema","kind":"brief","text":"hi"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4. Wrong mode (0644).
	wrongMode := filepath.Join(runDir, "steer-0004-mode.json")
	if err := os.WriteFile(wrongMode, []byte(`{"schema":"lotan.worker.steer/v1","id":"0004-mode","kind":"brief","text":"hi"}`), 0o644); err != nil { //nolint:gosec // intentionally testing wrong-mode rejection
		t.Fatal(err)
	}
	if err := os.Chmod(wrongMode, 0o644); err != nil { //nolint:gosec // intentionally testing wrong-mode rejection regardless of umask
		t.Fatal(err)
	}
	// 5. Symlink to a valid 0600 file.
	target := filepath.Join(runDir, "outside.json")
	if err := os.WriteFile(target, []byte(`{"schema":"lotan.worker.steer/v1","id":"0005-link","kind":"brief","text":"hi"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(runDir, "steer-0005-link.json")
	if err := os.Symlink(target, symlink); err != nil {
		t.Fatal(err)
	}

	claimed, err := ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatalf("ClaimSteerFiles: %v", err)
	}
	if len(claimed) != 5 {
		t.Fatalf("claimed %d files, want 5", len(claimed))
	}
	for _, c := range claimed {
		if c.Err == nil {
			t.Errorf("steer %s unexpectedly accepted: %+v", c.ID, c.Message)
		}
		if c.ID == "0001-oversized" && !errors.Is(c.Err, ErrSteerTooLarge) {
			t.Errorf("oversized err = %v, want ErrSteerTooLarge", c.Err)
		}
		c.Remove()
	}
	if HasPendingSteerFiles(runDir) {
		t.Fatal("HasPendingSteerFiles = true after rejecting bad files")
	}
}
