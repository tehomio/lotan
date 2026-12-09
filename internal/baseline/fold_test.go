// Exercise backfill provenance, gap handling and non-replacing publication.

package baseline

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/runrecord"
)

func TestFoldArchiveAndPublishOnce(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"journal.jsonl": `{"seq":1,"ts":"2026-11-30T10:00:01Z","event":"run.spawned","run":"tevel-goal","actor":"scheduler","data":{"spawn":"spawn-1"}}
{"seq":2,"ts":"2026-11-30T10:00:02Z","event":"worker.phase","run":"tevel-goal","actor":"worker","data":{"phase":"research.claim","detail":"mol=tevel-mol1"}}
`,
		"summary.json":             `{"outcome":"completed"} {` + "\n",
		"worker-usage.folded.json": `{"input_tokens":9007199254740993,"subagents":[]}`,
	}
	for name, contents := range files {
		writeBaselineFixture(t, filepath.Join(dir, name), []byte(contents))
	}
	phases, err := PhaseMap()
	if err != nil {
		t.Fatal(err)
	}
	rec, err := FoldArchiveDir(dir, phases)
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Derived || rec.Origin != runrecord.OriginScheduler || rec.Outcome != runrecord.OutcomeAbandoned || !slices.Contains(rec.Gaps, runrecord.GapOutcome) {
		t.Fatalf("malformed summary was not treated as absent: %+v", rec)
	}
	if rec.Fingerprint.ShacharVersion != nil || rec.Fingerprint.Files != nil || !slices.Contains(rec.Gaps, runrecord.GapStepsPhaseUnverified) {
		t.Fatalf("backfill fabricated spawn-time provenance: %+v; gaps %v", rec.Fingerprint, rec.Gaps)
	}
	if len(rec.Tokens) != 1 || rec.Tokens[0].Input == nil || *rec.Tokens[0].Input != 9007199254740993 {
		t.Fatalf("folded usage input lost: %+v", rec.Tokens)
	}
	if wrote, err := WriteRecordIfAbsent(dir, rec); !wrote || err != nil {
		t.Fatalf("first write = %v, %v", wrote, err)
	}
	path := filepath.Join(dir, "record.json")
	before := readBaselineFixture(t, path)
	rec.Outcome = runrecord.OutcomeCompleted
	if wrote, err := WriteRecordIfAbsent(dir, rec); wrote || err != nil {
		t.Fatalf("second write = %v, %v", wrote, err)
	}
	if !bytes.Equal(before, readBaselineFixture(t, path)) {
		t.Fatal("record was replaced")
	}
	assertMode(t, path, 0o600)
	for name, want := range files {
		if got := string(readBaselineFixture(t, filepath.Join(dir, name))); got != want {
			t.Errorf("%s was modified", name)
		}
	}
	assertEntries(t, dir, "journal.jsonl", "record.json", "summary.json", "worker-usage.folded.json")
}

func TestFoldArchiveUsesValidSummary(t *testing.T) {
	dir := t.TempDir()
	writeBaselineFixture(t, filepath.Join(dir, "summary.json"), []byte(`{"run_id":"tevel-goal","outcome":"completed"}`))
	rec, err := FoldArchiveDir(dir, runrecord.PhaseMap{})
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Derived || rec.Run != "tevel-goal" || rec.Outcome != runrecord.OutcomeCompleted || slices.Contains(rec.Gaps, runrecord.GapOutcome) {
		t.Fatalf("valid summary fallback was lost: run %q, derived %t, outcome %q, gaps %v", rec.Run, rec.Derived, rec.Outcome, rec.Gaps)
	}
}

func TestFoldArchiveOptionalUsageBoundary(t *testing.T) {
	const valid = `{"input_tokens":42,"subagents":[]}`
	const maxUsageBytes = 4 << 20
	for _, tc := range []struct {
		name, body         string
		symlink, wantUsage bool
	}{
		{name: "at-limit", body: valid + strings.Repeat(" ", maxUsageBytes-len(valid)), wantUsage: true},
		{name: "oversized", body: valid + strings.Repeat(" ", maxUsageBytes-len(valid)+1)},
		{name: "malformed", body: valid + " {"},
		{name: "symlink", body: valid, symlink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "worker-usage.folded.json")
			if tc.symlink {
				target := filepath.Join(t.TempDir(), "usage.json")
				writeBaselineFixture(t, target, []byte(tc.body))
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else {
				writeBaselineFixture(t, path, []byte(tc.body))
			}
			rec, err := FoldArchiveDir(dir, runrecord.PhaseMap{})
			if err != nil {
				t.Fatal(err)
			}
			missing := slices.Contains(rec.Gaps, runrecord.GapTokens)
			if tc.wantUsage {
				if missing || len(rec.Tokens) != 1 || rec.Tokens[0].Input == nil || *rec.Tokens[0].Input != 42 {
					t.Fatalf("valid bounded usage lost: tokens %v, gaps %v", rec.Tokens, rec.Gaps)
				}
			} else if !missing || len(rec.Tokens) != 0 {
				t.Fatalf("unusable usage was not treated as absent: tokens %v, gaps %v", rec.Tokens, rec.Gaps)
			}
		})
	}
}

func TestFoldArchivePreservesExistingRecordPaths(t *testing.T) {
	for _, kind := range []string{"dangling-symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			writeBaselineFixture(t, filepath.Join(dir, "summary.json"), []byte(`{"run_id":"tevel-goal","outcome":"completed"}`))
			rec, err := FoldArchiveDir(dir, runrecord.PhaseMap{})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "record.json")
			target := filepath.Join(t.TempDir(), "missing.json")
			if kind == "dangling-symlink" {
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				writeBaselineFixture(t, filepath.Join(path, "keep"), []byte("existing archive data"))
			}
			if wrote, err := WriteRecordIfAbsent(dir, rec); wrote || err != nil {
				t.Fatalf("existing %s: wrote = %v, error = %v", kind, wrote, err)
			}
			assertEntries(t, dir, "record.json", "summary.json")
			if kind == "dangling-symlink" {
				if got, err := os.Readlink(path); err != nil || got != target {
					t.Fatalf("existing record symlink changed: got %q, err %v", got, err)
				}
				assertEntries(t, filepath.Dir(target))
			} else {
				assertEntries(t, path, "keep")
				if got := string(readBaselineFixture(t, filepath.Join(path, "keep"))); got != "existing archive data" {
					t.Fatalf("existing record directory contents changed: %q", got)
				}
			}
		})
	}
}

func TestFoldPhaseMapCarriesDeclarationProvenance(t *testing.T) {
	phases, err := PhaseMap()
	if err != nil {
		t.Fatal(err)
	}
	decl, ok := phases.Resolve("research.claim")
	if !ok {
		t.Fatal("could not map the archived position report")
	}
	files, err := payload.FormulaFiles()
	if err != nil {
		t.Fatal(err)
	}
	content, found := files[decl.Path]
	if !found || decl.SHA256 != fmt.Sprintf("%x", sha256.Sum256(content)) {
		t.Fatalf("declaration cannot be verified against bundled payload: %+v", decl)
	}
}

func writeBaselineFixture(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readBaselineFixture(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
