package journal

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// This file pins how this package reads edge-case journal lines: glued or
// padded lines, bare carriage returns, and raw separator characters inside a
// string. Every expectation is a literal describing what shachar does; none
// is measured against another implementation at test time. Seq-shape and
// non-finite-token pins live in seq_strict_test.go and nonfinite_strict_test.go.
//
// The property under test throughout is that Read (what is replayed) and
// Append (which seq is chosen next) agree about which lines count, because a
// line one of them skips and the other counts loses an event AND reuses its
// seq.

func seqsOf(evs []events.Event) []int64 {
	out := make([]int64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

// edgeLine renders a complete, well-formed journal line with the given seq.
func edgeLine(seq int) string {
	return `{"actor":"scheduler","data":{},"event":"run.claimed","run":"run-edge","seq":` +
		strconv.Itoa(seq) + `,"ts":"2026-08-11T12:34:56+00:00"}`
}

// writeJournal writes content to a fresh journal file and returns its path.
func writeJournal(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), JournalFilename)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	return path
}

func appendOne(t *testing.T, path string) events.Event {
	t.Helper()
	e, err := Append(path, Entry{Run: "run-edge", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return e
}

func assertSeqs(t *testing.T, got []events.Event, want []int64) {
	t.Helper()
	g := seqsOf(got)
	if len(g) != len(want) {
		t.Fatalf("seqs = %v, want %v", g, want)
	}
	for i := range want {
		if g[i] != want[i] {
			t.Fatalf("seqs = %v, want %v", g, want)
		}
	}
}

// TestDecodeLineTrailingDataIsDroppedByReadAndAppend pins the whole-line
// requirement end to end, through Read and Append.
//
// Go's json.Decoder is a STREAM decoder: Decode returns the first value and
// never looks at what follows, so a good event object with junk — or a
// SECOND event object — glued to its end could read as one perfectly good
// event. Both nextSeq and IterEvents route through decodeJSONObject, so the rows
// below assert BOTH the replay and the chosen next seq.
// (TestDecodeLine_RejectsTrailingData pins decodeJSONObject directly.)
func TestDecodeLineTrailingDataIsDroppedByReadAndAppend(t *testing.T) {
	good := edgeLine(1)
	second := `{"actor":"scheduler","data":{},"event":"run.spawned","run":"run-edge","seq":2,"ts":"2026-08-11T12:34:57+00:00"}`

	for _, tc := range []struct {
		name       string
		prefix     string
		trailer    string
		wantEvents int
	}{
		// Trailing WHITESPACE is legal JSON, and the reader trims
		// it anyway — these rows prove the whole-line check did not
		// over-tighten into rejecting an ordinary line.
		{name: "no trailer", wantEvents: 1},
		{name: "trailing space", trailer: " ", wantEvents: 1},
		{name: "trailing tab", trailer: "\t", wantEvents: 1},
		{name: "trailing mixed whitespace", trailer: "  \t ", wantEvents: 1},

		// Everything below is "Extra data".
		{name: "trailing letter", trailer: "x"},
		{name: "trailing second event object", trailer: second},
		{name: "trailing second event object after a space", trailer: " " + second},
		{name: "trailing comma", trailer: ","},
		{name: "trailing null", trailer: "null"},
		{name: "trailing string", trailer: `"s"`},
		{name: "trailing empty object", trailer: "  {}"},
		// A trailing '}' or ']' is the case dec.More() gets WRONG — at the
		// top level it reports "no more" for exactly these two bytes, so a
		// More()-based check would accept this line. The second-Decode check
		// rejects it.
		{name: "trailing close brace", trailer: "}"},
		{name: "trailing close bracket", trailer: "]"},
		{name: "trailing digit", trailer: "0"},

		// Leading junk is rejected too; kept so the table covers both ends.
		{name: "leading letter", prefix: "x"},
		{name: "leading close brace", prefix: "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeJournal(t, tc.prefix+good+tc.trailer+"\n")

			got, err := Read(path)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if len(got) != tc.wantEvents {
				t.Fatalf("Go replayed %d events, want %d", len(got), tc.wantEvents)
			}
			for _, e := range got {
				if e.Seq != 1 {
					t.Fatalf("replayed seq %d, want 1", e.Seq)
				}
			}

			// The seq CHOSEN matters independently of what is replayed:
			// a line only one reader counts moves the sequence apart.
			if next := appendOne(t, path); next.Seq != int64(tc.wantEvents)+1 {
				t.Fatalf("Go chose next seq %d, want %d", next.Seq, tc.wantEvents+1)
			}
		})
	}
}

// TestAppendOntoUnterminatedLastLine is the reachability proof for the
// trailing-data class: it needs no hand-edited trailing junk, only Append's
// own behaviour. Append emits no leading separator, so appending to a journal
// whose last line has no trailing newline glues the new event onto that line.
// The glued double-object line is "Extra data" and is dropped by Read, while
// the append itself still chooses seq 3 off the two intact seqs it can see.
func TestAppendOntoUnterminatedLastLine(t *testing.T) {
	// The last line deliberately has NO trailing newline.
	path := writeJournal(t, edgeLine(1)+"\n"+edgeLine(2))

	if got := appendOne(t, path); got.Seq != 3 {
		t.Fatalf("Go chose next seq %d, want 3", got.Seq)
	}

	read, err := Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	// seq 2 and the glued seq 3 share one line that no longer parses as a
	// single object, so only the first line survives.
	assertSeqs(t, read, []int64{1})
}

// TestBareCarriageReturnIsNotALineBreak pins newline-only splitting: a bare
// '\r' joins two objects into ONE line with trailing data, which both readers
// drop; "\r\n" is an ordinary line end because TrimSpace removes the '\r'.
func TestBareCarriageReturnIsNotALineBreak(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  string
		wantSeqs []int64
		wantNext int64
	}{
		{"CR-joined pair is one dropped line", edgeLine(1) + "\r" + edgeLine(2) + "\n" + edgeLine(3) + "\n", []int64{3}, 4},
		{"CRLF line ends", edgeLine(1) + "\r\n" + edgeLine(2) + "\r\n", []int64{1, 2}, 3},
		{"unterminated last line is read", edgeLine(1) + "\n" + edgeLine(2), []int64{1, 2}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeJournal(t, tc.content)
			got, err := Read(path)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			assertSeqs(t, got, tc.wantSeqs)
			if next := appendOne(t, path); next.Seq != tc.wantNext {
				t.Fatalf("next append seq = %d, want %d — nextSeq and IterEvents disagree", next.Seq, tc.wantNext)
			}
		})
	}
}

// TestLinePaddingIsTrimmedIdenticallyByBothReaders: both readers trim with
// bytes.TrimSpace, so Unicode white space around a line is ignored by both,
// while U+001C-U+001F are not white space and the padded line is dropped by
// both.
func TestLinePaddingIsTrimmedIdenticallyByBothReaders(t *testing.T) {
	for _, pad := range []struct {
		name    string
		r       rune
		trimmed bool
	}{
		{"space", ' ', true},
		{"tab", '\u0009', true},
		{"vertical tab", '\u000b', true},
		{"form feed", '\u000c', true},
		{"no-break space", '\u00a0', true},
		{"next line", '\u0085', true},
		{"line separator", '\u2028', true},
		{"ideographic space", '\u3000', true},
		{"file separator", '\u001c', false},
		{"group separator", '\u001d', false},
		{"record separator", '\u001e', false},
		{"unit separator", '\u001f', false},
	} {
		for _, placement := range []struct {
			name        string
			lead, trail bool
		}{
			{"leading", true, false},
			{"trailing", false, true},
			{"both", true, true},
		} {
			t.Run(pad.name+"/"+placement.name, func(t *testing.T) {
				line := edgeLine(5)
				if placement.lead {
					line = string(pad.r) + line
				}
				if placement.trail {
					line += string(pad.r)
				}
				path := writeJournal(t, line+"\n")

				got, err := Read(path)
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				wantSeqs, wantNext := []int64{}, int64(1)
				if pad.trimmed {
					wantSeqs, wantNext = []int64{5}, 6
				}
				assertSeqs(t, got, wantSeqs)
				if next := appendOne(t, path); next.Seq != wantNext {
					t.Fatalf("next append seq = %d, want %d (U+%04X)", next.Seq, wantNext, pad.r)
				}
			})
		}
	}
}

// TestRawSeparatorsInsideAStringDoNotSplitALine pins newline-only splitting:
// raw U+2028, U+2029 and U+0085 inside a JSON string are legal JSON and are
// not line breaks, so the event is read whole. Raw U+000B, U+000C and U+001C
// are C0 controls, which JSON requires escaped: that line is not decodable
// and is dropped by both readers, but it must not split or swallow the line
// after it.
func TestRawSeparatorsInsideAStringDoNotSplitALine(t *testing.T) {
	mk := func(seq int, text string) string {
		return `{"actor":"worker","data":{"text":"` + text + `"},"event":"progress.reported","run":"run-edge","seq":` +
			strconv.Itoa(seq) + `,"ts":"2026-08-11T12:34:56+00:00"}`
	}

	t.Run("legal raw separators", func(t *testing.T) {
		const raw = "a\u2028b\u2029c\u0085d"
		path := writeJournal(t, mk(5, raw)+"\n")
		got, err := Read(path)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		assertSeqs(t, got, []int64{5})
		if text, _ := got[0].Data["text"].(string); text != raw {
			t.Fatalf("data.text = %q, want %q", text, raw)
		}
		if next := appendOne(t, path); next.Seq != 6 {
			t.Fatalf("next append seq = %d, want 6", next.Seq)
		}
	})

	t.Run("raw C0 controls drop only their own line", func(t *testing.T) {
		path := writeJournal(t, mk(5, "a\u000bb\u000cc\u001cd")+"\n"+mk(6, "ok")+"\n")
		got, err := Read(path)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		assertSeqs(t, got, []int64{6})
		if next := appendOne(t, path); next.Seq != 7 {
			t.Fatalf("next append seq = %d, want 7", next.Seq)
		}
	})
}
