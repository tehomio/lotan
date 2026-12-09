// Exercise manual-journal acceptance and whole-file rejection at the archive boundary.

package baseline

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

func TestManualArchivesEachTopLevelRoot(t *testing.T) {
	root := t.TempDir()
	var lookedUp []string
	deps := ManualDeps{
		Now: func() time.Time { t.Fatal("archive time must come from the journal"); return time.Time{} },
		Review: reviewFunc(func(_ context.Context, bead string) (map[string]int, int, bool) {
			lookedUp = append(lookedUp, bead)
			return map[string]int{"research:material": 3}, 2, true
		}),
	}
	for _, test := range []struct {
		file, name, molecule, goal, workflow string
	}{
		{"research-bare.jsonl", "manual-tevel-mol1-20261130T100008Z", "tevel-mol1", "", "research"},
		{"second-root.jsonl", "manual-tevel-mol2-20261130T100013Z", "tevel-mol2", "tevel-goal.22", "build"},
	} {
		input := filepath.Join("testdata/manual/accepted", test.file)
		dir, err := FoldManualJournal(t.Context(), root, input, deps)
		if err != nil || dir != filepath.Join(root, test.name) {
			t.Fatalf("import %s: %q, %v", input, dir, err)
		}
		assertMode(t, dir, 0o700)
		assertMode(t, filepath.Join(dir, "journal.jsonl"), 0o600)
		assertMode(t, filepath.Join(dir, "record.json"), 0o600)
		assertEntries(t, dir, "journal.jsonl", "record.json")
		if !bytes.Equal(readBaselineFixture(t, input), readBaselineFixture(t, filepath.Join(dir, "journal.jsonl"))) {
			t.Fatal("journal was not preserved byte-for-byte")
		}
		r := readManualRecord(t, dir)
		if r.Origin != "manual" || r.Derived || r.MoleculeRoot != test.molecule || r.GoalBead != test.goal || r.Workflow != test.workflow || slices.Contains(r.Gaps, "goal_bead") || r.Outcome != runrecord.OutcomeCompleted {
			t.Fatalf("bad manual record for %s: %+v", input, r)
		}
		if r.Fingerprint.Harness == nil || r.Fingerprint.Harness.Name != "pi" || r.Fingerprint.ShacharVersion == nil || *r.Fingerprint.ShacharVersion != "0.8.0" || len(r.Tokens) != 2 {
			t.Fatalf("provenance or usage did not reach the shared fold: %+v, %+v", r.Fingerprint, r.Tokens)
		}
		if test.workflow == "research" && (r.Quality.ReviewFindings["research:material"] != 3 || r.Counts.ReviewRounds == nil || *r.Counts.ReviewRounds != 2) {
			t.Fatalf("Research counts missing: %+v", r)
		}
	}
	if !slices.Equal(lookedUp, []string{"tevel-mol1"}) {
		t.Fatalf("review lookups: %v", lookedUp)
	}
	assertEntries(t, root, "manual-tevel-mol1-20261130T100008Z", "manual-tevel-mol2-20261130T100013Z")
}

func TestManualArchivesWispIDs(t *testing.T) {
	// Exercise the same typed journal as the historical accepted format, but
	// with a real direct-build wisp root and independently minted step IDs.
	const wispRoot, goal = "tevel-wisp-5uvdi", "tevel-4nq1b1.16"
	body := strings.NewReplacer(
		"tevel-mol2.claim", "tevel-wisp-jmi4j",
		"tevel-mol2.end", "tevel-wisp-rxj81",
		"tevel-mol2", wispRoot,
		"tevel-goal.22", goal,
	).Replace(string(readBaselineFixture(t, "testdata/manual/accepted/second-root.jsonl")))
	path := filepath.Join(t.TempDir(), "wisp.jsonl")
	writeBaselineFixture(t, path, []byte(body))
	root := t.TempDir()
	dir, err := FoldManualJournal(t.Context(), root, path, ManualDeps{})
	if err != nil || dir != filepath.Join(root, "manual-"+wispRoot+"-20261130T100013Z") {
		t.Fatalf("import wisp journal: %q, %v", dir, err)
	}
	r := readManualRecord(t, dir)
	if r.MoleculeRoot != wispRoot || r.GoalBead != goal || r.Outcome != runrecord.OutcomeCompleted {
		t.Fatalf("wisp identity or positions did not reach the fold: %+v", r)
	}
}

const bareManual = "testdata/manual/accepted/research-bare.jsonl"

func TestManualUnobservedResearchReview(t *testing.T) {
	// Without a worker.usage, the harness provenance still comes from the spawn.
	input := readBaselineFixture(t, bareManual)
	lines := bytes.SplitN(input, []byte("\n"), 7)
	path := filepath.Join(t.TempDir(), "partial.jsonl")
	writeBaselineFixture(t, path, bytes.Join(lines[:6], []byte("\n")))
	dir, err := FoldManualJournal(t.Context(), t.TempDir(), path, ManualDeps{})
	if err != nil {
		t.Fatal(err)
	}
	r := readManualRecord(t, dir)
	if r.Quality.ReviewFindings != nil || r.Counts.ReviewRounds != nil || !slices.Contains(r.Gaps, runrecord.GapQualityReviewFindings) || !slices.Contains(r.Gaps, runrecord.GapCountReviewRounds) {
		t.Fatalf("unobserved research review did not leave gaps: %+v", r)
	}
	if r.Fingerprint.Harness == nil || r.Fingerprint.Harness.Name != "pi" {
		t.Fatalf("spawn harness missing: %+v", r.Fingerprint)
	}
}

func TestManualRejectsWholeJournal(t *testing.T) {
	root := t.TempDir()
	writeBaselineFixture(t, filepath.Join(root, "existing"), []byte("unchanged"))
	reject := func(t *testing.T, path string) {
		t.Helper()
		if dir, err := FoldManualJournal(t.Context(), root, path, ManualDeps{}); err == nil || dir != "" {
			t.Fatalf("invalid journal accepted: %q, %v", dir, err)
		}
		assertEntries(t, root, "existing")
	}
	entries, err := os.ReadDir("testdata/manual/rejected")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Run(entry.Name(), func(t *testing.T) { reject(t, filepath.Join("testdata/manual/rejected", entry.Name())) })
	}
	valid := string(readBaselineFixture(t, bareManual))
	mutations := map[string]string{
		"empty":              "",
		"trailing-value":     strings.Replace(valid, "\n", " {}\n", 1),
		"unknown-envelope":   strings.Replace(valid, `"seq":1`, `"seq":1,"other":true`, 1),
		"duplicate-key":      strings.Replace(valid, `"name":"pi"`, `"name":"pi","name":"pi"`, 1),
		"non-UTC":            strings.Replace(valid, "10:00:01Z", "10:00:01+01:00", 1),
		"time-runs-backward": strings.Replace(valid, "10:00:02Z", "10:00:00Z", 1),
		"unpaired-answer":    strings.Replace(valid, `"input.requested"`, `"input.answered"`, 1),
		"untyped-position":   strings.Replace(valid, `"line":1`, `"line":"1"`, 1),
		"untyped-usage":      strings.Replace(valid, `"complete":true`, `"complete":null`, 1),
		"unknown-usage-key":  strings.Replace(valid, `"complete":true`, `"complete":true,"content":"do not keep"`, 1),
		"non-wisp-hyphen":    strings.ReplaceAll(valid, "tevel-mol1", "tevel-other-5uvdi"),
		"invalid-wisp-step":  strings.Replace(valid, "tevel-mol1.claim", "tevel-wisp-../claim", 1),
		"wisp-goal":          strings.ReplaceAll(valid, `"goal_bead":""`, `"goal_bead":"tevel-wisp-5uvdi"`),
	}
	for name, body := range mutations {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bad.jsonl")
			writeBaselineFixture(t, path, []byte(body))
			reject(t, path)
		})
	}
	inputLink := filepath.Join(t.TempDir(), "journal.jsonl")
	validPath, err := filepath.Abs(bareManual)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(validPath, inputLink); err != nil {
		t.Fatal(err)
	}
	reject(t, inputLink)
}

func TestManualBounds(t *testing.T) {
	first, _, _ := strings.Cut(string(readBaselineFixture(t, bareManual)), "\n")
	line := func(seq, size int) string {
		const phase = `{"seq":%d,"ts":"2026-11-30T10:00:02Z","event":"worker.phase","run":"manual-tevel-mol1","actor":"worker","data":{"molecule_root":"tevel-mol1","goal_bead":"","phase":"research.claim","line":%d}}`
		s := fmt.Sprintf(phase, seq, seq)
		if size > len(s) {
			s += strings.Repeat(" ", size-len(s))
		}
		return s
	}
	// Non-position events keep the count boundary cheap: the fold need not
	// interpret 20,000 position reports to validate the importer limit.
	var count strings.Builder
	count.WriteString(first + "\n")
	for i := 2; i <= manualMaxLines+1; i++ {
		fmt.Fprintf(&count, `{"seq":%d,"ts":"2026-11-30T10:00:02Z","event":"input.requested","run":"manual-tevel-mol1","actor":"worker","data":{"molecule_root":"tevel-mol1","goal_bead":""}}`+"\n", i)
	}
	countPast := count.String()
	countAt := countPast[:strings.LastIndex(strings.TrimSuffix(countPast, "\n"), "\n")+1]
	var full strings.Builder
	full.WriteString(first + "\n")
	i := 2
	for ; full.Len()+manualMaxLine+1 < manualMaxBytes; i++ {
		full.WriteString(line(i, manualMaxLine) + "\n")
	}
	full.WriteString(line(i, manualMaxBytes-full.Len()))
	for _, test := range []struct{ name, at, past string }{
		{"line bytes", first + "\n" + line(2, manualMaxLine), first + "\n" + line(2, manualMaxLine+1)},
		{"line count", countAt, countPast},
		{"file bytes", full.String(), full.String() + "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(t.TempDir(), "bound.jsonl")
			writeBaselineFixture(t, path, []byte(test.past))
			if dir, err := FoldManualJournal(t.Context(), root, path, ManualDeps{}); err == nil || dir != "" {
				t.Fatalf("above-bound input was accepted: %q, %v", dir, err)
			}
			assertEntries(t, root)
			writeBaselineFixture(t, path, []byte(test.at))
			if _, err := FoldManualJournal(t.Context(), root, path, ManualDeps{}); err != nil {
				t.Fatalf("at-bound input was refused: %v", err)
			}
		})
	}
}

func TestManualArchiveContainmentAndFailedMoveCleanup(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "archive")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	if dir, err := FoldManualJournal(t.Context(), link, bareManual, ManualDeps{}); err == nil || dir != "" {
		t.Fatalf("symlinked archive root accepted: %q, %v", dir, err)
	}
	assertEntries(t, root)
	// Plan stats the target, so a dangling symlink looks vacant. Rename of a
	// directory over that symlink fails even as root, after staging was written.
	const target = "manual-tevel-mol1-20261130T100008Z"
	if err := os.Symlink(link+"-missing", filepath.Join(root, target)); err != nil {
		t.Fatal(err)
	}
	if dir, err := FoldManualJournal(t.Context(), root, bareManual, ManualDeps{}); err == nil || dir != "" || !strings.Contains(err.Error(), "archive move") {
		t.Fatalf("expected publication failure: %q, %v", dir, err)
	}
	assertEntries(t, root, target)
}

type reviewFunc func(context.Context, string) (map[string]int, int, bool)

func (r reviewFunc) ResearchCounts(ctx context.Context, root string) (map[string]int, int, bool) {
	return r(ctx, root)
}

func readManualRecord(t *testing.T, dir string) runrecord.Record {
	t.Helper()
	r, err := runrecord.Unmarshal(readBaselineFixture(t, filepath.Join(dir, "record.json")))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assertMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != mode {
		t.Errorf("%s: mode %o, want %o", path, fi.Mode().Perm(), mode)
	}
}

func assertEntries(t *testing.T, path string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("archive entries %v, want %v", got, want)
	}
}
