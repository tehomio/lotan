package journal

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func TestAppend_CreatesParentsAndAssignsSequentialSeq(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "run-1", JournalFilename)

	e1, err := Append(path, Entry{Run: "run-1", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
	if err != nil {
		t.Fatalf("Append #1: %v", err)
	}
	if e1.Seq != 1 {
		t.Fatalf("Append #1 Seq = %d, want 1", e1.Seq)
	}

	if _, statErr := os.Stat(path); statErr != nil {
		t.Fatalf("journal file not created: %v", statErr)
	}

	e2, err := Append(path, Entry{Run: "run-1", Actor: events.ActorScheduler, Event: events.RunSpawned}, nil)
	if err != nil {
		t.Fatalf("Append #2: %v", err)
	}
	if e2.Seq != 2 {
		t.Fatalf("Append #2 Seq = %d, want 2", e2.Seq)
	}

	e3, err := Append(path, Entry{Run: "run-1", Actor: events.ActorScheduler, Event: events.RunAdopted}, nil)
	if err != nil {
		t.Fatalf("Append #3: %v", err)
	}
	if e3.Seq != 3 {
		t.Fatalf("Append #3 Seq = %d, want 3", e3.Seq)
	}
}

// TestAppendExisting_MissingParentWritesNothing pins the ghost-run guard: a
// writer that outlived its run directory (archived by reap) must not
// recreate runs/<id>/journal.jsonl.
func TestAppendExisting_MissingParentWritesNothing(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "runs", "run-1")
	path := filepath.Join(runDir, JournalFilename)

	_, err := AppendExisting(path, Entry{Run: "run-1", Actor: events.ActorWorker, Event: events.WorkerFinished}, nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("AppendExisting into a missing directory: err = %v, want fs.ErrNotExist", err)
	}
	if _, statErr := os.Lstat(runDir); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("run directory exists after a refused append (stat err %v): a ghost was created", statErr)
	}
}

func TestAppendExisting_AppendsWhenTheParentExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	if _, err := Append(path, Entry{Run: "run-1", Actor: events.ActorWorker, Event: events.WorkerStarted}, nil); err != nil {
		t.Fatalf("Append: %v", err)
	}
	record, err := AppendExisting(path, Entry{Run: "run-1", Actor: events.ActorWorker, Event: events.WorkerFinished}, nil)
	if err != nil {
		t.Fatalf("AppendExisting: %v", err)
	}
	if record.Seq != 2 {
		t.Fatalf("AppendExisting Seq = %d, want 2", record.Seq)
	}
	records, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(records) != 2 || records[1].Event != events.WorkerFinished {
		t.Fatalf("journal holds %+v, want worker.started then worker.finished", records)
	}
}

func TestAppend_ExactBytesForKnownRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	clock := fixedClock(time.Date(2026, 8, 11, 12, 34, 56, 0, time.UTC))
	_, err := Append(path, Entry{Run: "run-x", Actor: events.ActorWorker, Event: events.RunClaimed, Data: map[string]any{"k": "v"}}, clock)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := `{"actor":"worker","data":{"k":"v"},"event":"run.claimed","run":"run-x","seq":1,"ts":"2026-08-11T12:34:56+00:00"}` + "\n"
	if string(got) != want {
		t.Fatalf("Append wrote:\n got:  %q\n want: %q", got, want)
	}
}

func TestAppend_SortsNestedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	data := map[string]any{
		"zeta":  1,
		"alpha": map[string]any{"delta": 4, "bravo": 2, "charlie": 3},
	}
	_, err := Append(path, Entry{Run: "run-x", Actor: events.ActorWorker, Event: events.RunClaimed, Data: data}, fixedClock(time.Unix(0, 0).UTC()))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := `"data":{"alpha":{"bravo":2,"charlie":3,"delta":4},"zeta":1}`
	if !strings.Contains(string(got), want) {
		t.Fatalf("keys not sorted at every depth:\n got:  %s\n want substring: %s", got, want)
	}
}

func TestAppend_NilDataNeverNull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	_, err := Append(path, Entry{Run: "run-x", Actor: events.ActorWorker, Event: events.RunClaimed}, fixedClock(time.Unix(0, 0).UTC()))
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.Contains(string(got), `"data":{}`) {
		t.Fatalf("expected \"data\":{} for nil data, got %s", got)
	}
	if strings.Contains(string(got), `"data":null`) {
		t.Fatalf("data serialized as null: %s", got)
	}
}

func TestRead_Malformed_SkipsBadKeepsGood(t *testing.T) {
	got, err := Read("testdata/malformed.jsonl")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	// The run.released line has data:3 — not a map — but that is NOT one of
	// the shapes EventFromJSONMap rejects: a non-map `data` is coerced to an
	// empty map rather than making the line unreadable, so it survives as a
	// GOOD line (with Data == {}), not a skipped one. Every other bad shape
	// in the fixture fails either the JSON decode or the `seq` coercion,
	// which are the only two ways EventFromJSONMap reports not-ok.
	wantEvents := []string{
		events.RunClaimed,
		events.RunWorktreeReady,
		events.RunAdopted,
		events.RunAttributed,
		events.RunRevived,
		events.RunBeadClosed,
		events.RunArchived,
		events.RunReleased,
		events.RunBlocked,
		events.RunUnblocked,
		events.RunReaped,
	}
	if len(got) != len(wantEvents) {
		t.Fatalf("Read returned %d events, want %d: %+v", len(got), len(wantEvents), got)
	}
	for i, e := range got {
		if e.Event != wantEvents[i] {
			t.Fatalf("event %d = %q, want %q", i, e.Event, wantEvents[i])
		}
	}
}

func TestIterEvents_MissingFileIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "does-not-exist", JournalFilename)

	var yielded int
	err := IterEvents(path, func(events.Event) bool {
		yielded++
		return true
	})
	if err != nil {
		t.Fatalf("IterEvents on missing file returned error: %v", err)
	}
	if yielded != 0 {
		t.Fatalf("IterEvents on missing file yielded %d events, want 0", yielded)
	}
}

func TestIterEvents_StopsEarly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	for i := 0; i < 5; i++ {
		if _, err := Append(path, Entry{Run: "run-x", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil); err != nil {
			t.Fatalf("Append #%d: %v", i, err)
		}
	}

	var yielded int
	err := IterEvents(path, func(events.Event) bool {
		yielded++
		return yielded < 2
	})
	if err != nil {
		t.Fatalf("IterEvents: %v", err)
	}
	if yielded != 2 {
		t.Fatalf("IterEvents yielded %d events before stopping, want 2", yielded)
	}
}

func TestRead_TornFinalLineNoNewline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	content := `{"actor":"scheduler","data":{},"event":"run.claimed","run":"run-x","seq":1,"ts":"2026-01-01T00:00:00+00:00"}` + "\n" +
		`{"actor":"scheduler","data":{},"event":"run.spawned","run":"run-x","seq":2` // torn, no trailing newline
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("Read returned %d events, want 1 (torn final line must be skipped, not fatal)", len(got))
	}
	if got[0].Event != events.RunClaimed {
		t.Fatalf("Read()[0].Event = %q, want %q", got[0].Event, events.RunClaimed)
	}
}

func TestAppend_SkipsMalformedLastLineForSeq(t *testing.T) {
	// The malformed shapes both readers must skip on the LAST line of the
	// file, each covered by at least one case here:
	//  1. torn tail (invalid JSON — decode fails outright)
	//  2. valid JSON that is not an object at all (decode succeeds, but the
	//     map[string]any type assertion in decodeJSONObject fails) — a bare array
	//     and a bare string are both cheap to cover
	//  3. a field of the wrong shape (seq present, but not coercible to a
	//     number)
	//  4. a seq that is not an int64 (an out-of-range number or a bare
	//     token), which no Go writer produces
	badLines := map[string]string{
		"torn line":                  `{"seq": 99, "actor":"scheduler","data":{},"event":"run.lost","run":"run-x"`,
		"line is a bare JSON array":  `[1,2,3]`,
		"line is a bare JSON string": `"a string"`,
		"seq is an object":           `{"seq": {"a":1}, "actor":"scheduler","data":{},"event":"run.lost","run":"run-x","ts":"2026-01-01T00:00:00+00:00"}`,
		"seq is out of int64 range":  `{"seq": 1e999, "actor":"scheduler","data":{},"event":"run.lost","run":"run-x","ts":"2026-01-01T00:00:00+00:00"}`,
		"seq is bare Infinity":       `{"seq": Infinity, "actor":"scheduler","data":{},"event":"run.lost","run":"run-x","ts":"2026-01-01T00:00:00+00:00"}`,
	}

	for name, bad := range badLines {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, JournalFilename)

			good := `{"actor":"scheduler","data":{},"event":"run.claimed","run":"run-x","seq":5,"ts":"2026-01-01T00:00:00+00:00"}` + "\n"
			content := good + bad + "\n"
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			e, err := Append(path, Entry{Run: "run-x", Actor: events.ActorScheduler, Event: events.RunRevived}, nil)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			// Highest READABLE seq is 5 (the malformed last line is
			// skipped), so the new seq must be 6 — not 1, and Append must
			// not fail outright on the out-of-range shape.
			if e.Seq != 6 {
				t.Fatalf("Append after malformed last line (%s): Seq = %d, want 6", name, e.Seq)
			}

			// A wrong next-seq is not the only way this could go wrong: for
			// a bare-array/bare-string line (shape 2), a broken decodeJSONObject
			// type-assertion guard would still coincidentally compute
			// Seq=6 here (a nil map has no "seq", coerceSeq rejects it, and
			// the line is skipped, so it never beats the highest of 5) — so
			// the Seq check above cannot, by itself, catch that guard
			// breaking. What it WOULD produce is a spurious THIRD event
			// read back from the file, so assert the malformed line still
			// is not readable after the append: exactly the good line
			// (seq 5) and the freshly appended one (seq 6), nothing else.
			got, err := Read(path)
			if err != nil {
				t.Fatalf("Read after Append (%s): %v", name, err)
			}
			if len(got) != 2 {
				t.Fatalf("Read after Append (%s) returned %d events, want 2 (malformed last line must stay unreadable): %+v", name, len(got), got)
			}
			if got[0].Seq != 5 || got[1].Seq != 6 {
				t.Fatalf("Read after Append (%s) = seqs [%d, %d], want [5, 6]", name, got[0].Seq, got[1].Seq)
			}
		})
	}
}

func TestDiscoverRunIDs(t *testing.T) {
	t.Run("mixed run directories", func(t *testing.T) {
		dir := t.TempDir()
		for _, run := range []string{"run-b", "run-a"} {
			if err := os.MkdirAll(filepath.Join(dir, run), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(Path(filepath.Join(dir, run)), []byte("{}\n"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
		// A third run directory with no journal file at all.
		if err := os.MkdirAll(filepath.Join(dir, "run-c-no-journal"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}

		got, err := DiscoverRunIDs(dir)
		if err != nil {
			t.Fatalf("DiscoverRunIDs: %v", err)
		}
		want := []string{"run-a", "run-b"}
		if len(got) != len(want) {
			t.Fatalf("DiscoverRunIDs = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("DiscoverRunIDs = %v, want %v", got, want)
			}
		}
		if !sort.StringsAreSorted(got) {
			t.Fatalf("DiscoverRunIDs result not sorted: %v", got)
		}
	})

	t.Run("nonexistent directory returns empty non-nil slice", func(t *testing.T) {
		got, err := DiscoverRunIDs(filepath.Join(t.TempDir(), "does-not-exist"))
		if err != nil {
			t.Fatalf("DiscoverRunIDs: %v", err)
		}
		if got == nil {
			t.Fatal("DiscoverRunIDs returned nil slice, want non-nil empty slice")
		}
		if len(got) != 0 {
			t.Fatalf("DiscoverRunIDs = %v, want empty", got)
		}
	})

	t.Run("regular file at runsDir returns empty non-nil slice", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		got, err := DiscoverRunIDs(file)
		if err != nil {
			t.Fatalf("DiscoverRunIDs: %v", err)
		}
		if got == nil {
			t.Fatal("DiscoverRunIDs returned nil slice, want non-nil empty slice")
		}
		if len(got) != 0 {
			t.Fatalf("DiscoverRunIDs = %v, want empty", got)
		}
	})
}

func TestAppend_ConcurrentAppendsProduceContiguousSeq(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	const goroutines = 8
	const perGoroutine = 25
	const total = goroutines * perGoroutine

	var wg sync.WaitGroup
	errs := make(chan error, total)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if _, err := Append(path, Entry{Run: "run-x", Actor: events.ActorScheduler, Event: events.RunClaimed, Data: map[string]any{"g": g, "i": i}}, nil); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Append: %v", err)
	}

	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != total {
		t.Fatalf("Read returned %d events, want %d (no lost or interleaved line)", len(got), total)
	}

	seen := make(map[int64]bool, total)
	for _, e := range got {
		if seen[e.Seq] {
			t.Fatalf("duplicate seq %d", e.Seq)
		}
		seen[e.Seq] = true
	}
	for i := int64(1); i <= int64(total); i++ {
		if !seen[i] {
			t.Fatalf("missing seq %d in %d..%d", i, 1, total)
		}
	}
}

func TestAppend_NilClockUsesUtcnow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, JournalFilename)

	before := time.Now().UTC()
	e, err := Append(path, Entry{Run: "run-x", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
	after := time.Now().UTC()
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	ts, ok := events.ParseTS(e.TS)
	if !ok {
		t.Fatalf("Append produced unparseable TS %q", e.TS)
	}
	if ts.Before(before.Add(-time.Second)) || ts.After(after.Add(time.Second)) {
		t.Fatalf("Append TS %v not within [%v, %v] (nil clock did not default to events.Utcnow)", ts, before, after)
	}
}

// TestPathCleansTheRunDir pins that Path cleans: ".." and "//" collapse
// lexically. TestPath above cannot catch a regression to a non-cleaning join,
// because it asserts against filepath.Join with a run dir that has nothing to
// clean.
func TestPathCleansTheRunDir(t *testing.T) {
	cases := []struct {
		runDir string
		want   string
	}{
		{"/tmp/a/../b", "/tmp/b/journal.jsonl"},
		{"/tmp/a/../b/runs/tevel-x", "/tmp/b/runs/tevel-x/journal.jsonl"},
		{"/tmp/runs/r/..", "/tmp/runs/journal.jsonl"},
		{"//tmp/s/runs/r", "/tmp/s/runs/r/journal.jsonl"},
		{"/tmp/runs//r", "/tmp/runs/r/journal.jsonl"},
		{"/tmp/runs/r", "/tmp/runs/r/journal.jsonl"},
	}
	for _, tc := range cases {
		if got := Path(tc.runDir); got != tc.want {
			t.Errorf("Path(%q) = %q, want the cleaned %q", tc.runDir, got, tc.want)
		}
	}
}

// TestAppendCleansAnUncleanedPathItself: Append is handed the raw path (no Path
// call), so it must clean it itself; otherwise OpenFile follows the symlink
// through the kernel while MkdirAll used the cleaned directory.
func TestAppendCleansAnUncleanedPathItself(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "deep", "actual"), 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "deep", "actual"), filepath.Join(root, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	raw := root + "/link/../x/" + JournalFilename
	if _, err := Append(raw, Entry{
		Run:   "x",
		Actor: events.ActorScheduler,
		Event: "run.claimed",
	}, fixedClock(time.Date(2026, 8, 11, 12, 34, 56, 0, time.UTC))); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "x", JournalFilename)); err != nil {
		t.Fatalf("journal not at the cleaned path: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "deep", "x", JournalFilename)); err == nil {
		t.Errorf("a journal was created at the kernel-resolved path")
	}
}

// TestDiscoverRunIDsFindsRunsUnderAnUncleanedRunsDir: DiscoverRunIDs cleans
// runsDir once, so the directory listing and the per-run journal stat name the
// same directory even when a ".." follows a symlink. Without that, the listing
// would come from the kernel-resolved directory and the stat from the lexical
// one, and the run would go unreported.
func TestDiscoverRunIDsFindsRunsUnderAnUncleanedRunsDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "deep", "actual"), 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "runs", "tevel-x"), 0o755); err != nil {
		t.Fatalf("mkdir runs: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "deep", "actual"), filepath.Join(root, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	journal := filepath.Join(root, "runs", "tevel-x", JournalFilename)
	if err := os.WriteFile(journal, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	runsDir := root + "/link/../runs"
	ids, err := DiscoverRunIDs(runsDir)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(ids) != 1 || ids[0] != "tevel-x" {
		t.Fatalf("DiscoverRunIDs(%q) = %v, want [tevel-x]", runsDir, ids)
	}
}

// --- Three secondary edges, each proven here at the unit level and (for the
// two that are observable in the journal format) again as literal edge rows in
// read_edge_test.go.

// TestNextSeq_RefusesToWrapPastMaxInt64 pins the decision documented on
// nextSeq: at math.MaxInt64 there is no representable next seq, so Append
// fails loudly instead of returning MinInt64 and then repeating it forever.
func TestNextSeq_RefusesToWrapPastMaxInt64(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	content := `{"actor":"scheduler","data":{},"event":"run.claimed","run":"r","seq":9223372036854775807,"ts":"t"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	// The line itself is perfectly readable — only appending PAST it fails.
	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 1 || got[0].Seq != math.MaxInt64 {
		t.Fatalf("Read = %+v, want one event with seq %d", got, int64(math.MaxInt64))
	}

	_, err = Append(path, Entry{Run: "r", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
	if err == nil {
		t.Fatal("Append succeeded at seq math.MaxInt64; want an error rather than a wrap to MinInt64")
	}
	if !strings.Contains(err.Error(), "9223372036854775807") {
		t.Fatalf("Append error %q does not name the seq it could not advance past", err)
	}

	// Nothing was written: a refused append must not leave a partial or
	// wrapped line behind for a reader to see.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(after) != content {
		t.Fatalf("file changed after a refused append:\n got %q\nwant %q", after, content)
	}
}

// TestAppend_DoesNotAliasCallerData pins the copy Append takes: the returned Event must be a snapshot, not a window
// onto a map the caller still owns.
func TestAppend_DoesNotAliasCallerData(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)

	data := map[string]any{"phase": "planning"}
	e, err := Append(path, Entry{Run: "r", Actor: events.ActorWorker, Event: events.WorkerPhase, Data: data}, nil)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	data["phase"] = "mutated after the append"
	data["added"] = "after the append"

	if e.Data["phase"] != "planning" {
		t.Fatalf("event data phase = %v, want %q — Append aliased the caller's map", e.Data["phase"], "planning")
	}
	if _, ok := e.Data["added"]; ok {
		t.Fatal("a key added to the caller's map after Append appeared in the returned event")
	}

	// And the returned event still matches what actually went to disk.
	onDisk, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(onDisk) != 1 || onDisk[0].Data["phase"] != "planning" {
		t.Fatalf("on-disk event = %+v, want data.phase %q", onDisk, "planning")
	}
}

// TestIterEventsTreatsANonRegularJournalAsAbsent pins a regular-file check
// rather than existence: a journal.jsonl that is a DIRECTORY yields nothing,
// where failing the os.Open would return an error out of Read — and a Read
// failure is exactly what used to take the scheduler down, raising past the
// loop's keep-alive handler.
// DiscoverRunIDs already screened for this shape and this reader did not.
func TestIterEventsTreatsANonRegularJournalAsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read on a directory returned %v, want nil — a directory yields nothing", err)
	}
	if len(got) != 0 {
		t.Fatalf("Read returned %d events, want none", len(got))
	}
}

// TestDiscoverRunIDsReportsAnUnreadableRunsDir pins the direction this
// function must not guess in.
//
// Swallowing every
// os.ReadDir error made an existing-but-unreadable runs/ report zero runs —
// indistinguishable from an empty fleet, and handed to a reconciler that
// then treats every live pane as unowned. A missing or non-directory path
// reports no runs and no error.
func TestDiscoverRunIDsReportsAnUnreadableRunsDir(t *testing.T) {
	t.Run("missing is empty and not an error", func(t *testing.T) {
		ids, err := DiscoverRunIDs(filepath.Join(t.TempDir(), "nope"))
		if err != nil || len(ids) != 0 {
			t.Fatalf("DiscoverRunIDs(missing) = %v, %v; want an empty slice and no error", ids, err)
		}
		if ids == nil {
			t.Error("DiscoverRunIDs returned nil; the contract is an empty NON-NIL slice")
		}
	})

	t.Run("a file where the directory should be is empty and not an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "runs")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		ids, err := DiscoverRunIDs(path)
		if err != nil || len(ids) != 0 {
			t.Fatalf("DiscoverRunIDs(file) = %v, %v; want an empty slice and no error", ids, err)
		}
	})

	t.Run("unreadable is an error, NOT zero runs", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: mode bits do not deny a read")
		}
		runs := filepath.Join(t.TempDir(), "runs")
		if err := os.Mkdir(runs, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Mkdir(filepath.Join(runs, "run-1"), 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if err := os.Chmod(runs, 0o000); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(runs, 0o755) })

		ids, err := DiscoverRunIDs(runs)
		if err == nil {
			t.Fatalf("DiscoverRunIDs(unreadable) = %v, nil; want an error — reporting "+
				"zero runs for an unreadable directory is the dangerous answer", ids)
		}
	})

	t.Run("an unreadable RUN is an error, NOT a shorter list", func(t *testing.T) {
		// The per-entry half of the same guarantee: one unreadable run
		// directory (chmod 000 on run-1) is an error.
		//
		// A blanket `statErr != nil { continue }` returned run-2 alone, which
		// is worse than returning nothing: the caller cannot tell a run that
		// does not exist from one it was not allowed to look at, and the run
		// it silently dropped is the one whose pane is still alive.
		if os.Geteuid() == 0 {
			t.Skip("running as root: mode bits do not deny a read")
		}
		runs := t.TempDir()
		for _, name := range []string{"run-1", "run-2"} {
			dir := filepath.Join(runs, name)
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, JournalFilename), nil, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
		locked := filepath.Join(runs, "run-1")
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		ids, err := DiscoverRunIDs(runs)
		if err == nil {
			t.Fatalf("DiscoverRunIDs = %v, nil; want an error — silently returning the other runs hides "+
				"a live pane from the reconciler", ids)
		}
	})

	t.Run("a journal.jsonl that is a directory does not make a run discoverable", func(t *testing.T) {
		runs := t.TempDir()
		if err := os.MkdirAll(filepath.Join(runs, "run-1", JournalFilename), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		ids, err := DiscoverRunIDs(runs)
		if err != nil {
			t.Fatalf("DiscoverRunIDs: %v", err)
		}
		if len(ids) != 0 {
			t.Fatalf("DiscoverRunIDs = %v, want none — is_file() is false for a directory", ids)
		}
	})
}

// TestAppendRefusesANonFiniteFloatWithoutConsumingASeq pins that a non-finite
// float in `data` fails SAFELY. encoding/json cannot emit NaN/Infinity, so
// they are refused on write (and bare tokens are refused on read by
// strictjson.Decode), by design.
//
// What matters is that the refusal is loud and total: Append returns an
// error, writes NOTHING, and — critically — does not consume the seq it
// computed, so the next append gets it.
func TestAppendRefusesANonFiniteFloatWithoutConsumingASeq(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	first, err := Append(path, Entry{Run: "r", Actor: "scheduler", Event: "run.claimed"}, nil)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if first.Seq != 1 {
		t.Fatalf("first seq = %d, want 1", first.Seq)
	}

	if _, err := Append(path, Entry{
		Run: "r", Actor: "scheduler", Event: "run.reaped",
		Data: map[string]any{"x": math.NaN()},
	}, nil); err == nil {
		t.Fatal("Append accepted a NaN payload; encoding/json cannot emit one, so it must refuse")
	}

	after, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(after) != 1 {
		t.Fatalf("journal holds %d events after the refused append, want 1 — nothing must be written", len(after))
	}
	next, err := Append(path, Entry{Run: "r", Actor: "scheduler", Event: "run.released"}, nil)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if next.Seq != 2 {
		t.Errorf("next seq = %d, want 2 — a refused append must not burn a seq", next.Seq)
	}
}

// TestAppendEscapesTerminalControls pins that DEL, C1 and bidi code points in
// worker-controlled text are written as lowercase \uXXXX (an operator cats
// the journal on a terminal) and still parse back to the original string.
func TestAppendEscapesTerminalControls(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	msg := "a\x7fb\u009bc\u202ed\u2066e"
	if _, err := Append(path, Entry{Run: "r", Actor: events.ActorWorker, Event: events.WorkerPhase, Data: map[string]any{"message": msg}}, nil); err != nil {
		t.Fatalf("Append: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := `"message":"a\u007fb\u009bc\u202ed\u2066e"`; !strings.Contains(string(raw), want) {
		t.Errorf("journal line missing %s: %q", want, raw)
	}
	for _, bad := range []string{"\x7f", "\u009b", "\u202e", "\u2066"} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("journal line contains raw %q: %q", bad, raw)
		}
	}
	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 1 || got[0].Data["message"] != msg {
		t.Errorf("round trip = %#v, want one event with message %q", got, msg)
	}
}

// goWrittenWant is the expected decode of each testdata/go-written.jsonl line.
var goWrittenWant = []struct{ run, actor, event, ts string }{
	{"run-alpha", "scheduler", "run.claimed", "2026-10-08T01:02:03.456789+00:00"},
	{"run-alpha", "worker", "progress.reported", "2026-10-08T01:02:04.000001+00:00"},
	{"run-alpha", "worker", "progress.reported", "2026-10-08T01:02:05.500000+00:00"},
	{"run-alpha", "worker", "question.asked", "2026-10-08T01:02:06.123000+00:00"},
	{"run-alpha", "scheduler", "run.pr_state", "2026-10-08T01:02:07.999999+00:00"},
	{"run-alpha", "human", "run.blocked", "2026-01-02T03:04:05+00:00"},
	{"run-beta", "scheduler", "run.reaped", "2026-10-08T01:02:08.000100+00:00"},
}

// TestRead_GoWritten pins the on-disk format Go's Append produces: the
// fixture was written by journal.Append at the pre-change baseline and is
// frozen. It must replay, re-encode byte-for-byte, keep its timestamp shape,
// and accept a further Append.
func TestRead_GoWritten(t *testing.T) {
	const fixture = "testdata/go-written.jsonl"
	got, err := Read(fixture)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != len(goWrittenWant) {
		t.Fatalf("Read returned %d events, want %d", len(got), len(goWrittenWant))
	}
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	fileLines := strings.SplitAfter(string(raw), "\n")
	fileLines = fileLines[:len(fileLines)-1] // SplitAfter leaves an empty tail

	for i, w := range goWrittenWant {
		e := got[i]
		if e.Seq != int64(i+1) || e.Run != w.run || e.Actor != w.actor || e.Event != w.event || e.TS != w.ts {
			t.Errorf("event %d = {%d %q %q %q %q}, want seq %d %+v", i, e.Seq, e.Run, e.Actor, e.Event, e.TS, i+1, w)
		}

		// Byte round trip: field order, no HTML escaping, control escaping,
		// number literals.
		enc, err := encodeLine(e)
		if err != nil {
			t.Fatalf("encodeLine(event %d): %v", i, err)
		}
		if !bytes.Equal(enc, []byte(fileLines[i])) {
			t.Errorf("event %d re-encodes to\n%s\nwant\n%s", i, enc, fileLines[i])
		}

		// Timestamp shape, including the zero-fraction line.
		ts, ok := events.ParseTS(e.TS)
		if !ok {
			t.Fatalf("event %d: ParseTS(%q) not ok", i, e.TS)
		}
		if f := events.FormatTS(ts); f != e.TS {
			t.Errorf("event %d: FormatTS(ParseTS(%q)) = %q", i, e.TS, f)
		}
	}

	if n, ok := got[4].Data["big"].(json.Number); !ok || n != json.Number("9007199254740993") {
		t.Errorf("data.big = %#v, want json.Number(9007199254740993)", got[4].Data["big"])
	}
	if n, ok := got[4].Data["whole"].(json.Number); !ok || n != json.Number("30") {
		t.Errorf("data.whole = %#v, want json.Number(30)", got[4].Data["whole"])
	}
	if want := "café 日本語 😀 <a&b> \"q\" back\\slash tab\tcr\rlf\n"; got[2].Data["message"] != want {
		t.Errorf("data.message = %q, want %q", got[2].Data["message"], want)
	}
	if want := "del\x7f nel\u0085 ls\u2028 ps\u2029 rlo\u202e fs\x1c us\x1f vt\x0b ff\x0c"; got[3].Data["text"] != want {
		t.Errorf("data.text = %q, want %q", got[3].Data["text"], want)
	}

	// Appending to a copy numbers the next event 8 and leaves the first
	// seven lines untouched.
	path := filepath.Join(t.TempDir(), JournalFilename)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write copy: %v", err)
	}
	e, err := Append(path, Entry{Run: "run-alpha", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if e.Seq != 8 {
		t.Errorf("Append seq = %d, want 8", e.Seq)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.HasPrefix(after, raw) {
		t.Error("Append changed the first seven lines")
	}
}

// TestRead_RunRecordVocabularyLines pins that the reader returns a run.record
// line, a run.review_findings line and a run.spawned line carrying the
// spawn-time provenance keys as appended: known events, data intact, nested
// objects included, no line skipped.
func TestRead_RunRecordVocabularyLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), JournalFilename)
	lines := []Entry{
		{Run: "r", Actor: events.ActorScheduler, Event: events.RunRecord, Data: map[string]any{
			events.RunRecordSchemaVersionKey:      1,
			events.RunRecordWorkflowKey:           "build",
			events.RunRecordLaneKey:               "direct",
			events.RunRecordOutcomeKey:            "completed",
			events.RunRecordWallSecondsKey:        120.5,
			events.RunRecordAgentActiveSecondsKey: 80,
			events.RunRecordFingerprintKey:        "0123456789ab",
			events.RunRecordFileKey:               events.RunRecordFileName,
		}},
		{Run: "r", Actor: events.ActorScheduler, Event: events.RunReviewFindings, Data: map[string]any{
			events.RunReviewFindingsCountsKey: map[string]any{
				events.RunReviewFindingsBuildMustFix:   1,
				events.RunReviewFindingsBuildShouldFix: 0,
				events.RunReviewFindingsBuildNit:       3,
			},
			events.RunReviewFindingsRoundsKey: 2,
		}},
		{Run: "r", Actor: events.ActorScheduler, Event: events.RunSpawned, Data: map[string]any{
			events.RunSpawnedShacharVersionKey: "v1.2.3",
			events.RunSpawnedAssetHashesKey: map[string]any{
				".beads/formulas/shachar-build.formula.toml": strings.Repeat("a", 64),
				".shachar/personas/architect.md":             strings.Repeat("b", 64),
			},
		}},
	}
	for _, line := range lines {
		if _, err := Append(path, line, nil); err != nil {
			t.Fatalf("Append(%s): %v", line.Event, err)
		}
	}

	got, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != len(lines) {
		t.Fatalf("Read returned %d events, want %d: %+v", len(got), len(lines), got)
	}
	for i, want := range lines {
		if got[i].Event != want.Event || !events.IsKnownEvent(got[i].Event) {
			t.Errorf("event %d = %q, want known %q", i, got[i].Event, want.Event)
		}
		gotJSON, err := json.Marshal(got[i].Data)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON, err := json.Marshal(want.Data)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("event %d data = %s, want %s", i, gotJSON, wantJSON)
		}
	}
}
