package testutil_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/testutil"
)

type goldenRecorder struct {
	testing.TB
	errs, fatals []string
}

func (r *goldenRecorder) Helper() {}

func (r *goldenRecorder) Name() string { return "TestGoldenFixture" }

func (r *goldenRecorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

func (r *goldenRecorder) Fatalf(format string, args ...any) {
	r.fatals = append(r.fatals, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

// runGolden runs testutil.Golden against a recorder on its own goroutine, so a
// Fatalf's Goexit ends only that goroutine.
func runGolden(path string, got []byte) *goldenRecorder {
	r := &goldenRecorder{}
	done := make(chan struct{})
	go func() { defer close(done); testutil.Golden(r, path, got) }()
	<-done
	return r
}

func TestGoldenReportsTheFirstDifferingLine(t *testing.T) {
	t.Setenv(testutil.UpdateGoldenEnv, "") // compare mode, whatever the caller exported
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "x.golden")
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r := runGolden(path, []byte("a\nX\nc\n"))
	if len(r.fatals) != 0 {
		t.Errorf("expected 0 fatals, got %d: %v", len(r.fatals), r.fatals)
	}
	if len(r.errs) != 1 {
		t.Errorf("expected 1 err, got %d: %v", len(r.errs), r.errs)
	}
	if len(r.errs) > 0 {
		err := r.errs[0]
		if !strings.Contains(err, "line 2") {
			t.Errorf("err should contain 'line 2': %s", err)
		}
		if !strings.Contains(err, `"b"`) {
			t.Errorf("err should contain quoted 'b': %s", err)
		}
		if !strings.Contains(err, `"X"`) {
			t.Errorf("err should contain quoted 'X': %s", err)
		}
		if !strings.Contains(err, testutil.UpdateGoldenEnv) {
			t.Errorf("err should contain %s: %s", testutil.UpdateGoldenEnv, err)
		}
	}
}

// TestGoldenRefusesUpdateModeUnderCI pins the hardening: with both the update
// variable and CI set, Golden fails the test and leaves the file untouched,
// rather than rewriting it and passing vacuously.
func TestGoldenRefusesUpdateModeUnderCI(t *testing.T) {
	t.Setenv(testutil.UpdateGoldenEnv, "1")
	t.Setenv(testutil.CIEnv, "true")
	path := filepath.Join(t.TempDir(), "x.golden")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r := runGolden(path, []byte("new\n"))
	if len(r.fatals) != 1 {
		t.Fatalf("expected 1 fatal, got %d: %v", len(r.fatals), r.fatals)
	}
	for _, want := range []string{testutil.UpdateGoldenEnv, testutil.CIEnv, `CI="true"`} {
		if !strings.Contains(r.fatals[0], want) {
			t.Errorf("fatal should name %q: %s", want, r.fatals[0])
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if string(got) != "old\n" {
		t.Errorf("the golden was rewritten under CI: %q", got)
	}
}

// TestGoldenUpdateModeWritesOutsideCI pins that update mode still works locally:
// with CI empty it creates the golden (and its directory) holding exactly got.
func TestGoldenUpdateModeWritesOutsideCI(t *testing.T) {
	t.Setenv(testutil.UpdateGoldenEnv, "1")
	t.Setenv(testutil.CIEnv, "")
	path := filepath.Join(t.TempDir(), "nested", "x.golden")
	r := runGolden(path, []byte("new\n"))
	if len(r.fatals) != 0 || len(r.errs) != 0 {
		t.Fatalf("expected a clean write, got fatals %v errs %v", r.fatals, r.errs)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if string(got) != "new\n" {
		t.Errorf("golden holds %q, want %q", got, "new\n")
	}
}
