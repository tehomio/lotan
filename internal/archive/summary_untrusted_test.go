package archive

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/model"
)

// untrustedSummaryTimeout bounds every LatestSummary call below, so a
// regression that blocks on a planted file fails the test instead of hanging it.
const untrustedSummaryTimeout = 5 * time.Second

type latestSummaryResult struct {
	payload map[string]any
	ok      bool
	err     error
}

// latestSummaryWithin calls LatestSummary on a goroutine and fails the test if
// it has not returned within untrustedSummaryTimeout.
func latestSummaryWithin(t *testing.T, root, runID string) latestSummaryResult {
	t.Helper()
	done := make(chan latestSummaryResult, 1)
	go func() {
		payload, ok, err := LatestSummary(root, runID)
		done <- latestSummaryResult{payload, ok, err}
	}()
	select {
	case r := <-done:
		return r
	case <-time.After(untrustedSummaryTimeout):
		t.Fatalf("LatestSummary(%s, %s) did not return within %v", root, runID, untrustedSummaryTimeout)
		return latestSummaryResult{}
	}
}

// untrustedArchive makes root/<archive of runID> and returns its directory.
func untrustedArchive(t *testing.T, root, runID string) string {
	t.Helper()
	dir := filepath.Join(root, ArchiveName(runID, time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", dir, err)
	}
	return dir
}

// untrustedPaddedObject is a valid JSON object of exactly size bytes, so a
// reader without the cap would parse it and report ok.
func untrustedPaddedObject(t *testing.T, size int) []byte {
	t.Helper()
	const frame = `{"otel_trace_id":""}`
	if size < len(frame) {
		t.Fatalf("size %d below the frame", size)
	}
	return []byte(`{"otel_trace_id":"` + strings.Repeat("a", size-len(frame)) + `"}`)
}

func assertNoUsableSummary(t *testing.T, r latestSummaryResult) {
	t.Helper()
	if r.payload != nil || r.ok || r.err != nil {
		t.Fatalf("got payload=%v ok=%v err=%v; want nil, false, nil (no usable summary)", r.payload, r.ok, r.err)
	}
}

func TestLatestSummaryFIFOIsNoUsableSummaryAndDoesNotBlock(t *testing.T) {
	root := t.TempDir()
	dir := untrustedArchive(t, root, "tevel-s1")
	if err := syscall.Mkfifo(filepath.Join(dir, SummaryFilename), 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	assertNoUsableSummary(t, latestSummaryWithin(t, root, "tevel-s1"))
}

func TestLatestSummaryOversizeFileIsNoUsableSummary(t *testing.T) {
	root := t.TempDir()
	dir := untrustedArchive(t, root, "tevel-s1")
	path := filepath.Join(dir, SummaryFilename)

	// Exactly at the cap is still read.
	if err := os.WriteFile(path, untrustedPaddedObject(t, maxSummaryBytes), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	r := latestSummaryWithin(t, root, "tevel-s1")
	if !r.ok || r.err != nil {
		t.Fatalf("summary of exactly %d bytes: ok=%v err=%v, want it read", maxSummaryBytes, r.ok, r.err)
	}

	// One byte over is skipped, not an error.
	if err := os.WriteFile(path, untrustedPaddedObject(t, maxSummaryBytes+1), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	assertNoUsableSummary(t, latestSummaryWithin(t, root, "tevel-s1"))
}

func TestLatestSummarySymlinkIsNoUsableSummary(t *testing.T) {
	cases := map[string]func(t *testing.T, elsewhere string) string{
		// A link to a big source: refused without reading it. (Stands in for a
		// link to /dev/zero, which a regression would read until OOM.)
		"to an oversize file": func(t *testing.T, elsewhere string) string {
			target := filepath.Join(elsewhere, "big.json")
			if err := os.WriteFile(target, untrustedPaddedObject(t, 4*maxSummaryBytes), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			return target
		},
		// A link is refused even when its target is a valid summary: the read
		// never follows a planted link (O_NOFOLLOW).
		"to a valid summary": func(t *testing.T, elsewhere string) string {
			path, err := WriteSummaryWith(elsewhere, model.NewRunState("tevel-s1"), map[string]any{"otel_trace_id": "x"})
			if err != nil {
				t.Fatalf("WriteSummaryWith: %v", err)
			}
			return path
		},
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := untrustedArchive(t, root, "tevel-s1")
			if err := os.Symlink(target(t, t.TempDir()), filepath.Join(dir, SummaryFilename)); err != nil {
				t.Fatalf("Symlink: %v", err)
			}
			assertNoUsableSummary(t, latestSummaryWithin(t, root, "tevel-s1"))
		})
	}
}
