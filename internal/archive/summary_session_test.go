package archive

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/model"
)

// TestWriteSummaryWithAddsKeysAndKeepsWriteSummaryBytesOtherwise verifies that
// WriteSummaryWith adds extra keys and preserves byte compatibility with WriteSummary.
func TestWriteSummaryWithAddsKeysAndKeepsWriteSummaryBytesOtherwise(t *testing.T) {
	// (a) WriteSummary, WriteSummaryWith with nil, and WriteSummaryWith with empty
	// map produce byte-identical files.
	run := model.NewRunState("tevel-s1")
	run.Title = "Test run"

	dirA := t.TempDir()
	pathA, err := WriteSummary(dirA, run)
	if err != nil {
		t.Fatalf("WriteSummary(dirA): %v", err)
	}
	bodyA, err := os.ReadFile(pathA)
	if err != nil {
		t.Fatalf("ReadFile(pathA): %v", err)
	}

	dirB := t.TempDir()
	pathB, err := WriteSummaryWith(dirB, run, nil)
	if err != nil {
		t.Fatalf("WriteSummaryWith(dirB, nil): %v", err)
	}
	bodyB, err := os.ReadFile(pathB)
	if err != nil {
		t.Fatalf("ReadFile(pathB): %v", err)
	}

	dirC := t.TempDir()
	pathC, err := WriteSummaryWith(dirC, run, map[string]any{})
	if err != nil {
		t.Fatalf("WriteSummaryWith(dirC, {}): %v", err)
	}
	bodyC, err := os.ReadFile(pathC)
	if err != nil {
		t.Fatalf("ReadFile(pathC): %v", err)
	}

	if !bytes.Equal(bodyA, bodyB) {
		t.Errorf("WriteSummary and WriteSummaryWith(nil) bytes differ")
	}
	if !bytes.Equal(bodyA, bodyC) {
		t.Errorf("WriteSummary and WriteSummaryWith({}) bytes differ")
	}

	// (b) WriteSummaryWith with otel keys produces those keys and the bytes contain
	// them with proper formatting; fixed keys are preserved.
	dirD := t.TempDir()
	pathD, err := WriteSummaryWith(dirD, run, map[string]any{
		"otel_trace_id":     "0af7651916cd43dd8448eb211c80319c",
		"otel_root_span_id": "b7ad6b7169203331",
	})
	if err != nil {
		t.Fatalf("WriteSummaryWith(dirD, extras): %v", err)
	}
	bodyD, err := os.ReadFile(pathD)
	if err != nil {
		t.Fatalf("ReadFile(pathD): %v", err)
	}

	var payloadD map[string]any
	if err := json.Unmarshal(bodyD, &payloadD); err != nil {
		t.Fatalf("unmarshal payloadD: %v", err)
	}

	// Check that the extra keys are present
	if got, ok := payloadD["otel_trace_id"]; !ok || got != "0af7651916cd43dd8448eb211c80319c" {
		t.Errorf("otel_trace_id not found or wrong value: %v", got)
	}
	if got, ok := payloadD["otel_root_span_id"]; !ok || got != "b7ad6b7169203331" {
		t.Errorf("otel_root_span_id not found or wrong value: %v", got)
	}

	// Verify the extra keys appear in the bytes after "lost_reason" and before "pull_request"
	// as per the spec (two-space indent style, sorted keys)
	if !bytes.Contains(bodyD, []byte(`"otel_trace_id": "0af7651916cd43dd8448eb211c80319c"`)) {
		t.Errorf("otel_trace_id not found in bytes with expected formatting")
	}
	if !bytes.Contains(bodyD, []byte(`"otel_root_span_id": "b7ad6b7169203331"`)) {
		t.Errorf("otel_root_span_id not found in bytes with expected formatting")
	}

	// Verify the order: extra keys should appear between "lost_reason" and "pull_request"
	lostReasonIdx := bytes.Index(bodyD, []byte(`"lost_reason"`))
	pullRequestIdx := bytes.Index(bodyD, []byte(`"pull_request"`))
	otelTraceIdx := bytes.Index(bodyD, []byte(`"otel_trace_id"`))
	otelSpanIdx := bytes.Index(bodyD, []byte(`"otel_root_span_id"`))

	if lostReasonIdx == -1 || pullRequestIdx == -1 || otelTraceIdx == -1 || otelSpanIdx == -1 {
		t.Errorf("missing required keys in output")
	}
	if lostReasonIdx >= otelTraceIdx || otelTraceIdx >= pullRequestIdx {
		t.Errorf("otel_trace_id not between lost_reason and pull_request: lost_reason@%d, otel_trace_id@%d, pull_request@%d",
			lostReasonIdx, otelTraceIdx, pullRequestIdx)
	}
	if lostReasonIdx >= otelSpanIdx || otelSpanIdx >= pullRequestIdx {
		t.Errorf("otel_root_span_id not between lost_reason and pull_request: lost_reason@%d, otel_root_span_id@%d, pull_request@%d",
			lostReasonIdx, otelSpanIdx, pullRequestIdx)
	}

	// Delete the extra keys and verify the fixed keys are unchanged
	delete(payloadD, "otel_trace_id")
	delete(payloadD, "otel_root_span_id")

	var payloadA map[string]any
	if err := json.Unmarshal(bodyA, &payloadA); err != nil {
		t.Fatalf("unmarshal payloadA: %v", err)
	}

	// Verify run_id and title are preserved (not hijacked)
	if got, ok := payloadD["run_id"]; !ok || got != "tevel-s1" {
		t.Errorf("run_id should be tevel-s1, got %v", got)
	}
	if got, ok := payloadD["title"]; !ok || got != "Test run" {
		t.Errorf("title should be 'Test run', got %v", got)
	}

	// Verify all fixed keys are present
	for k := range payloadA {
		if _, ok := payloadD[k]; !ok {
			t.Errorf("fixed key %q missing from WriteSummaryWith output", k)
		}
	}

	// (c) WriteSummaryWith with colliding fixed keys doesn't change the original values
	dirE := t.TempDir()
	pathE, err := WriteSummaryWith(dirE, run, map[string]any{
		"run_id": "hijack",
		"title":  "x",
	})
	if err != nil {
		t.Fatalf("WriteSummaryWith(dirE, collision): %v", err)
	}
	bodyE, err := os.ReadFile(pathE)
	if err != nil {
		t.Fatalf("ReadFile(pathE): %v", err)
	}

	// Should be identical to WriteSummary
	if !bytes.Equal(bodyA, bodyE) {
		t.Errorf("WriteSummaryWith with collision keys differs from WriteSummary")
	}
}

// TestLatestSummaryPicksTheNewestArchive verifies that LatestSummary correctly
// picks the newest archive by name and handles edge cases.
func TestLatestSummaryPicksTheNewestArchive(t *testing.T) {
	// (a) LatestSummary(missing root) -> nil, false, nil
	missing := filepath.Join(t.TempDir(), "missing")
	payload, ok, err := LatestSummary(missing, "tevel-s1")
	if payload != nil || ok || err != nil {
		t.Errorf("LatestSummary(missing root): got %v, %v, %v; want nil, false, nil", payload, ok, err)
	}

	// (b) LatestSummary(empty root) -> nil, false, nil
	emptyRoot := t.TempDir()
	payload, ok, err = LatestSummary(emptyRoot, "tevel-s1")
	if payload != nil || ok || err != nil {
		t.Errorf("LatestSummary(empty root): got %v, %v, %v; want nil, false, nil", payload, ok, err)
	}

	// (c) Create directories with different timestamps and verify the newest is picked
	root := t.TempDir()
	run := model.NewRunState("tevel-s1")
	run.Title = "Test run"

	// Create archives at different times
	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	archiveName1 := ArchiveName("tevel-s1", t1)
	archivePath1 := filepath.Join(root, archiveName1)
	if err := os.MkdirAll(archivePath1, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archivePath1, err)
	}
	if _, err := WriteSummaryWith(archivePath1, run, map[string]any{"otel_trace_id": "trace-1"}); err != nil {
		t.Fatalf("WriteSummaryWith(archive1): %v", err)
	}

	archiveName2 := ArchiveName("tevel-s1", t2)
	archivePath2 := filepath.Join(root, archiveName2)
	if err := os.MkdirAll(archivePath2, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archivePath2, err)
	}
	if _, err := WriteSummaryWith(archivePath2, run, map[string]any{"otel_trace_id": "trace-2"}); err != nil {
		t.Fatalf("WriteSummaryWith(archive2): %v", err)
	}

	// Collision suffix "-2"
	archiveName2Suffix := archiveName2 + "-2"
	archivePath2Suffix := filepath.Join(root, archiveName2Suffix)
	if err := os.MkdirAll(archivePath2Suffix, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archivePath2Suffix, err)
	}
	if _, err := WriteSummaryWith(archivePath2Suffix, run, map[string]any{"otel_trace_id": "trace-2-suffix"}); err != nil {
		t.Fatalf("WriteSummaryWith(archive2-suffix): %v", err)
	}

	// Different run IDs (should not be returned)
	archiveName3Other := ArchiveName("tevel-s1-other", t3)
	archivePath3Other := filepath.Join(root, archiveName3Other)
	if err := os.MkdirAll(archivePath3Other, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archivePath3Other, err)
	}
	if _, err := WriteSummaryWith(archivePath3Other, run, map[string]any{"otel_trace_id": "trace-3-other"}); err != nil {
		t.Fatalf("WriteSummaryWith(archive3-other): %v", err)
	}

	archiveName3Diff := ArchiveName("tevel-s2", t3)
	archivePath3Diff := filepath.Join(root, archiveName3Diff)
	if err := os.MkdirAll(archivePath3Diff, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", archivePath3Diff, err)
	}
	if _, err := WriteSummaryWith(archivePath3Diff, run, map[string]any{"otel_trace_id": "trace-3-diff"}); err != nil {
		t.Fatalf("WriteSummaryWith(archive3-diff): %v", err)
	}

	// Should get the "-2" suffix archive, not the plain t2 one
	payload, ok, err = LatestSummary(root, "tevel-s1")
	if !ok || err != nil {
		t.Fatalf("LatestSummary: got ok=%v, err=%v", ok, err)
	}
	if payload == nil {
		t.Fatalf("LatestSummary returned nil payload")
	}
	if traceID, ok := payload["otel_trace_id"]; !ok || traceID != "trace-2-suffix" {
		t.Errorf("LatestSummary returned wrong archive: otel_trace_id=%v, want trace-2-suffix", traceID)
	}

	// (d) Remove summary.json from the newest archive -> error
	summaryPath := filepath.Join(archivePath2Suffix, SummaryFilename)
	if err := os.Remove(summaryPath); err != nil {
		t.Fatalf("Remove(%q): %v", summaryPath, err)
	}
	payload, ok, err = LatestSummary(root, "tevel-s1")
	if err == nil {
		t.Errorf("LatestSummary with missing summary.json should return error, got nil")
	}
	if ok {
		t.Errorf("LatestSummary with missing summary.json should return ok=false, got true")
	}
	if payload != nil {
		t.Errorf("LatestSummary with missing summary.json should return nil payload, got %v", payload)
	}

	// (e) Write invalid JSON to the newest summary.json -> error
	invalidContent := []byte("[1,2]") // JSON array instead of object
	if err := os.WriteFile(summaryPath, invalidContent, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", summaryPath, err)
	}
	payload, ok, err = LatestSummary(root, "tevel-s1")
	if err == nil {
		t.Errorf("LatestSummary with non-object JSON should return error, got nil")
	}
	if ok {
		t.Errorf("LatestSummary with non-object JSON should return ok=false, got true")
	}
	if payload != nil {
		t.Errorf("LatestSummary with non-object JSON should return nil payload, got %v", payload)
	}

	// (f) Write JSON null to the newest summary.json -> error (tests the nil guard)
	nullContent := []byte("null")
	if err := os.WriteFile(summaryPath, nullContent, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", summaryPath, err)
	}
	payload, ok, err = LatestSummary(root, "tevel-s1")
	if err == nil {
		t.Errorf("LatestSummary with JSON null should return error, got nil")
	}
	if ok {
		t.Errorf("LatestSummary with JSON null should return ok=false, got true")
	}
	if payload != nil {
		t.Errorf("LatestSummary with JSON null should return nil payload, got %v", payload)
	}
}
