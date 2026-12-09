// Tests for AppendReport and TailReports.
package election

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// assertReports compares TailReports' output against want, structurally
// (through JSON) rather than with a Go equality — TailReports' values come
// back through strictjson.Decode, which returns json.Number for numbers rather
// than int/float64 (see internal/strictjson's own doc comment on why it does
// not narrow), so a numeric field in `got` and the same field written as a
// plain Go int in `want` compare equal here.
func assertReports(t *testing.T, got []map[string]any, want ...map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d reports %#v, want %d %#v", len(got), got, len(want), want)
	}
	for i := range got {
		g, err := json.Marshal(got[i])
		if err != nil {
			t.Fatalf("marshal got[%d]: %v", i, err)
		}
		w, err := json.Marshal(want[i])
		if err != nil {
			t.Fatalf("marshal want[%d]: %v", i, err)
		}
		if !bytes.Equal(g, w) {
			t.Fatalf("report %d = %s, want %s", i, g, w)
		}
	}
}

// collect drains a TailReports iterator into a slice.
func collect(seq func(func(map[string]any) bool)) []map[string]any {
	var got []map[string]any
	for report := range seq {
		got = append(got, report)
	}
	return got
}

// fakeClock is a deterministic stand-in for real sleeping — advances a
// counter instead of waiting.
type fakeClock struct {
	slept int
}

func (c *fakeClock) sleep(float64) { c.slept++ }

// stopAfter returns a stop callable that reports false n times, then true
// forever.
func stopAfter(n int) func() bool {
	calls := 0
	return func() bool {
		calls++
		return calls > n
	}
}

// --- AppendReport ----------------------------------------------------------

func TestAppendReportRotatesPastMaxBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	// Each payload serializes to a small line; force rotation almost
	// immediately with a tiny maxBytes.
	pad := strings.Repeat("x", 20)
	if err := AppendReport(path, map[string]any{"tick": 1, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(1): %v", err)
	}
	if err := AppendReport(path, map[string]any{"tick": 2, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(2): %v", err)
	}

	rotated := path + ".1"
	rotatedContent, err := os.ReadFile(rotated)
	if err != nil {
		t.Fatalf("ReadFile(rotated): %v", err)
	}
	var rotatedReport map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(rotatedContent), &rotatedReport); err != nil {
		t.Fatalf("Unmarshal(rotated): %v", err)
	}
	assertReports(t, []map[string]any{rotatedReport}, map[string]any{"tick": 1, "pad": pad})

	// The live file holds only what was written since rotation.
	liveContent, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(live): %v", err)
	}
	liveLines := strings.Split(strings.TrimRight(string(liveContent), "\n"), "\n")
	if len(liveLines) != 1 {
		t.Fatalf("got %d live lines, want 1: %q", len(liveLines), liveContent)
	}
	var liveReport map[string]any
	if err := json.Unmarshal([]byte(liveLines[0]), &liveReport); err != nil {
		t.Fatalf("Unmarshal(live line): %v", err)
	}
	assertReports(t, []map[string]any{liveReport}, map[string]any{"tick": 2, "pad": pad})
}

func TestAppendReportRotationOverwritesOlderGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	pad := strings.Repeat("x", 20)
	if err := AppendReport(path, map[string]any{"tick": 1, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(1): %v", err)
	}
	if err := AppendReport(path, map[string]any{"tick": 2, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(2): %v", err)
	}
	if err := AppendReport(path, map[string]any{"tick": 3, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(3): %v", err)
	}

	// Only the immediately-prior generation survives.
	rotatedContent, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("ReadFile(rotated): %v", err)
	}
	var rotatedReport map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(rotatedContent), &rotatedReport); err != nil {
		t.Fatalf("Unmarshal(rotated): %v", err)
	}
	assertReports(t, []map[string]any{rotatedReport}, map[string]any{"tick": 2, "pad": pad})
}

func TestAppendReportRotationBoundaryIsStrictlyGreaterThan(t *testing.T) {
	// reports.go's rotation check is `info.Size() > maxBytes` -- STRICT.
	// A file sitting AT EXACTLY maxBytes must NOT rotate on the next
	// append; only a file STRICTLY LARGER does. This is the boundary a
	// `>` -> `>=` mutant would flip, and nothing else in this file pins
	// it: the existing rotation tests only ever exercise a maxBytes well
	// below the written size, never the exact edge.
	payload := map[string]any{"tick": 1}

	t.Run("size == maxBytes does not rotate", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "report.jsonl")
		if err := AppendReport(path, payload, DefaultMaxBytes); err != nil {
			t.Fatalf("AppendReport(seed): %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}

		if err := AppendReport(path, payload, info.Size()); err != nil {
			t.Fatalf("AppendReport(at boundary): %v", err)
		}

		if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
			t.Fatalf("rotation happened at size == maxBytes (stat err = %v), want none", err)
		}
	})

	t.Run("size > maxBytes does rotate", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "report.jsonl")
		if err := AppendReport(path, payload, DefaultMaxBytes); err != nil {
			t.Fatalf("AppendReport(seed): %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}

		if err := AppendReport(path, payload, info.Size()-1); err != nil {
			t.Fatalf("AppendReport(one past boundary): %v", err)
		}

		if _, err := os.Stat(path + ".1"); err != nil {
			t.Fatalf("Stat(rotated): %v, want rotation at size > maxBytes", err)
		}
	})
}

func TestAppendReportTerminatesADanglingOrphanBeforeWriting(t *testing.T) {
	// A writer that died mid-line leaves no trailing newline. The next
	// append must not glue onto it — that would merge two records into one
	// unparseable line and cost both, not just the orphan.
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, []byte(`{"orphan": "never-terminated"`), 0o644); err != nil {
		t.Fatalf("WriteFile(orphan): %v", err)
	}

	if err := AppendReport(path, map[string]any{"promoted": 1}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport: %v", err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2: %q", len(lines), content)
	}
	if lines[0] != `{"orphan": "never-terminated"` {
		t.Fatalf("line 0 = %q, want the untouched orphan", lines[0])
	}
	var second map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("Unmarshal(line 1): %v", err)
	}
	assertReports(t, []map[string]any{second}, map[string]any{"promoted": 1})
}

func TestAppendReportDoesNotDoubleUpNewlinesOnAWellTerminatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := AppendReport(path, map[string]any{"tick": 1}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport(1): %v", err)
	}
	if err := AppendReport(path, map[string]any{"tick": 2}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport(2): %v", err)
	}

	// The fix must be conditional on a missing trailing newline, not
	// unconditional — an unconditional newline would blank-line every
	// append.
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(content), "\n\n") {
		t.Fatalf("content contains a blank line: %q", content)
	}
}

func TestTheReportStreamIsCreatedPrivateToItsOwner(t *testing.T) {
	// Every tick report a fleet ever produced now lands in a file: bead ids
	// and titles, PENDING QUESTION TEXT, PR numbers, blocked and exhausted
	// reasons — all of it used to live only on a stdout whose destination
	// the operator chose, and question text in particular is the field a
	// human types something they did not mean to publish into.
	dir := t.TempDir()
	path := filepath.Join(dir, "fleets", "rust", "reports.jsonl")

	if err := AppendReport(path, map[string]any{"tick": 1}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport(1): %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode = %o, want 0600", got)
	}

	// Appending again does not widen it either.
	if err := AppendReport(path, map[string]any{"tick": 2}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport(2): %v", err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("mode after second append = %o, want 0600", got)
	}
}

// --- TailReports -------------------------------------------------------

func TestTailReportsYieldsLinesAppendedAfterSubscribing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := AppendReport(path, map[string]any{"tick": "before"}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport(before): %v", err)
	}

	calls := 0
	newLineWritten := false
	stop := func() bool {
		calls++
		if calls == 1 && !newLineWritten {
			if err := AppendReport(path, map[string]any{"tick": "after"}, DefaultMaxBytes); err != nil {
				t.Fatalf("AppendReport(after): %v", err)
			}
			newLineWritten = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "after"})
}

func TestTailReportsDrainsWhatIsAlreadyWrittenBeforeItStops(t *testing.T) {
	// The dying conductor's LAST report is the one a follower must not
	// lose. That report is written and then the flock comes free — the
	// conductor died — so the follower's very next cycle sees stop() true.
	// Checking the stop before the read drops exactly those bytes, which
	// is the worst report to lose. The ordering is the whole test: the
	// follower subscribes and polls once (nothing yet), the conductor then
	// appends and dies, and the follower's NEXT cycle finds the bytes and
	// a free lock at the same instant. stop flips on that second call,
	// after the write.
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	clock := &fakeClock{}
	written := false
	sleep := func(seconds float64) {
		clock.sleep(seconds)
		if !written {
			// The conductor's last act, in the gap between two polls.
			if err := AppendReport(path, map[string]any{"tick": "the conductor's last words"}, DefaultMaxBytes); err != nil {
				t.Fatalf("AppendReport: %v", err)
			}
			written = true
		}
	}

	polls := 0
	stop := func() bool {
		polls++
		return polls > 1
	}

	seen := collect(TailReports(path, sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "the conductor's last words"})
	// One drain, then done — not a licence to keep following. Anything
	// written after this belongs to the promoted conductor, i.e. to this
	// process.
	if polls != 2 {
		t.Fatalf("polls = %d, want 2", polls)
	}
}

func TestAStreamTornMidCharacterIsNotPoisonedForEveryLaterReport(t *testing.T) {
	// And it heals — the half that makes this more than cosmetic.
	// AppendReport's dangling-line repair terminates the bad line but
	// leaves its bytes in place, so decoding the whole buffer would raise
	// at that same offset on every later poll. Decoding per line confines
	// the damage to the torn line.
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	clock := &fakeClock{}
	steps := 0
	sleep := func(seconds float64) {
		clock.sleep(seconds)
		steps++
		switch steps {
		case 1:
			// The conductor dies mid-flush, and the follower reads the
			// fragment on its next poll.
			appendRaw(t, path, []byte("{\"tick\":\"torn\xe2\x80"))
		case 2:
			// A promoted conductor picks the stream up. AppendReport's
			// repair terminates the orphan but leaves its bytes.
			if err := AppendReport(path, map[string]any{"tick": "after the tear"}, DefaultMaxBytes); err != nil {
				t.Fatalf("AppendReport: %v", err)
			}
		}
	}

	seen := collect(TailReports(path, sleep, 0.01, stopAfter(4)))

	assertReports(t, seen, map[string]any{"tick": "after the tear"})
	// The repair really did leave the undecodable bytes on disk — without
	// this, the test would pass vacuously if AppendReport ever rewrote the
	// file.
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Contains(content, []byte("\xe2\x80\n")) {
		t.Fatalf("content does not carry the torn bytes intact: %q", content)
	}
}

func TestTailReportsCompletesAMultibyteCharacterTornAcrossTwoPolls(t *testing.T) {
	// A tear the writer is still alive to finish costs nothing at all. The
	// byte buffer holds an incomplete character exactly the way it holds
	// an incomplete object: it is an unterminated line, and it decodes on
	// the poll that completes it.
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	polls := 0
	clock := &fakeClock{}
	sleep := func(seconds float64) {
		clock.sleep(seconds)
		if polls == 1 {
			// First half of a report, cut inside the em-dash.
			appendRaw(t, path, []byte("{\"tick\":\"half \xe2"))
		} else {
			// Then the rest.
			appendRaw(t, path, []byte("\x80\x94 done\"}\n"))
		}
	}
	stop := func() bool {
		polls++
		return polls > 2
	}

	seen := collect(TailReports(path, sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "half — done"})
}

func TestTailReportsPicksUpAFileCreatedAfterSubscribing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")

	calls := 0
	created := false
	stop := func() bool {
		calls++
		if calls == 1 && !created {
			if err := AppendReport(path, map[string]any{"tick": "new"}, DefaultMaxBytes); err != nil {
				t.Fatalf("AppendReport: %v", err)
			}
			created = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "new"})
}

func TestTailReportsSurvivesRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	pad := strings.Repeat("x", 20)
	if err := AppendReport(path, map[string]any{"tick": 1, "pad": pad}, 10); err != nil {
		t.Fatalf("AppendReport(1): %v", err)
	}

	calls := 0
	rotated := false
	stop := func() bool {
		calls++
		if calls == 1 && !rotated {
			// Forces rotation: replaces the live file with a fresh one.
			if err := AppendReport(path, map[string]any{"tick": 2, "pad": pad}, 10); err != nil {
				t.Fatalf("AppendReport(2): %v", err)
			}
			rotated = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": 2, "pad": pad})
}

func TestTailReportsSurvivesInPlaceTruncationWithTheSameInode(t *testing.T) {
	// The size-shrink fallback: same inode, smaller file. AppendReport's
	// own rotation always goes through os.Rename, which always changes the
	// inode, so this path is never reached through this package's own API
	// — it exists for an external rewrite of the report file (a human, an
	// editor, a tool that truncates-and-rewrites in place).
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := AppendReport(path, map[string]any{"tick": 1, "pad": strings.Repeat("x", 40)}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport: %v", err)
	}
	inodeBefore := inodeOf(t, path)

	calls := 0
	truncated := false
	stop := func() bool {
		calls++
		if calls == 1 && !truncated {
			// Truncate in place — same inode, shorter file — unlike
			// AppendReport's rotation, which always swaps the inode.
			body, err := json.Marshal(map[string]any{"tick": "new"})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if err := os.WriteFile(path, append(body, '\n'), 0o644); err != nil {
				t.Fatalf("WriteFile(truncate): %v", err)
			}
			truncated = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	if got := inodeOf(t, path); got != inodeBefore {
		t.Fatalf("inode changed: before %d, after %d", inodeBefore, got)
	}
	assertReports(t, seen, map[string]any{"tick": "new"})
}

func TestTailReportsRecoversThePromotedConductorsFirstReport(t *testing.T) {
	// The exact promotion scenario: a follower is already tailing when the
	// conductor is killed mid-line, buffering the orphan as an
	// unterminated partial across a poll. The newly-promoted conductor's
	// first append then lands on the same file. Before AppendReport
	// guaranteed a leading newline for a dangling orphan, this glued the
	// promoted report onto the orphan's tail and produced one unparseable
	// line — losing the orphan AND the promoted report. With the
	// guarantee, only the orphan is lost.
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	calls := 0
	stage := 0
	stop := func() bool {
		calls++
		switch {
		case calls == 1 && stage == 0:
			// The dead conductor's last, never-terminated write.
			appendRaw(t, path, []byte(`{"orphan": "never-terminated"`))
			stage = 1
		case calls == 2 && stage == 1:
			// The newly-promoted conductor's first report, landing on the
			// same file via the real AppendReport path (not a raw write).
			if err := AppendReport(path, map[string]any{"promoted": 1}, DefaultMaxBytes); err != nil {
				t.Fatalf("AppendReport: %v", err)
			}
			stage = 2
		}
		return calls > 4
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"promoted": 1})
}

func TestTailReportsSkipsATornLineWithoutLosingTheNextOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	calls := 0
	written := false
	stop := func() bool {
		calls++
		if calls == 1 && !written {
			// A torn line: valid-looking start, but not parseable JSON,
			// terminated with a newline (simulating a writer that wrote a
			// malformed record rather than one interrupted mid-write).
			good, err := json.Marshal(map[string]any{"tick": "good"})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			appendRaw(t, path, []byte("{\"tick\": \"torn\", not-json\n"))
			appendRaw(t, path, append(good, '\n'))
			written = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "good"})
}

func TestTailReportsSkipsAValidJSONNonDictLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	calls := 0
	written := false
	stop := func() bool {
		calls++
		if calls == 1 && !written {
			// Valid JSON, but not an object — a bare array. It parses
			// cleanly, so it never hits the "failed to parse" branch the
			// torn-line test covers; it has to be rejected by the
			// not-a-map check instead, because it can never become a
			// report.
			good, err := json.Marshal(map[string]any{"tick": "good"})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			appendRaw(t, path, []byte("[1, 2]\n"))
			appendRaw(t, path, append(good, '\n'))
			written = true
		}
		return calls > 3
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "good"})
}

func TestTailReportsBuffersAnUnterminatedLineUntilItCompletes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch: %v", err)
	}

	calls := 0
	stage := 0
	stop := func() bool {
		calls++
		switch {
		case calls == 1 && stage == 0:
			// Write a line with no trailing newline yet — simulates a
			// write in progress.
			appendRaw(t, path, []byte(`{"tick": "partial"`))
			stage = 1
		case calls == 2 && stage == 1:
			// Complete it.
			appendRaw(t, path, []byte("}\n"))
			stage = 2
		}
		return calls > 4
	}

	clock := &fakeClock{}
	seen := collect(TailReports(path, clock.sleep, 0.01, stop))

	assertReports(t, seen, map[string]any{"tick": "partial"})
}

// --- parseReportLines / stripASCIIWhitespace ---------------------------

// --- shared test helpers -----------------------------------------------

// appendRaw appends bytes directly to path, bypassing AppendReport — the
// tests above use it to simulate a writer's raw, possibly-malformed or
// mid-write output.
func appendRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("appendRaw open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(data); err != nil {
		t.Fatalf("appendRaw write %s: %v", path, err)
	}
}

// inodeOf reads back a path's inode number for the same-inode-after-
// truncation assertion.
func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Sys() for %s is not *syscall.Stat_t", path)
	}
	return st.Ino
}

func TestAppendReportEscapesTerminalControls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reports.jsonl")
	title := "a\x7fb\u009bc\u202ed\u2066e"
	if err := AppendReport(path, map[string]any{"title": title}, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"title":"a\u007fb\u009bc\u202ed\u2066e"}` + "\n"
	if string(got) != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
	for _, raw := range []string{"\x7f", "\u009b", "\u202e", "\u2066"} {
		if strings.Contains(string(got), raw) {
			t.Errorf("line contains raw %q", raw)
		}
	}
	var back map[string]any
	if err := json.Unmarshal(got, &back); err != nil {
		t.Fatal(err)
	}
	if back["title"] != title {
		t.Fatalf("title = %q, want %q", back["title"], title)
	}
}
