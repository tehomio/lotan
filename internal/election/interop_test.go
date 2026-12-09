// This file pins election's report line format: the exact bytes
// AppendReport writes, how parseReportLines treats invalid UTF-8 and drops
// lines carrying bare NaN tokens on read, and that AppendReport refuses NaN on
// write.
package election

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// TestReportLineBytesForASCIIPayload pins encodeReportLine's exact bytes
// for the payload class it covers (printable-ASCII strings, ints, nested
// arrays/objects): sorted keys, compact separators, trailing newline.
func TestReportLineBytesForASCIIPayload(t *testing.T) {
	dir := t.TempDir()

	// Keys deliberately out of order, to exercise key sorting.
	payload := map[string]any{
		"zeta":    1,
		"domain":  "backend",
		"blocked": []any{"a", "b"},
		"note":    "two conductors, one lease",
		"nested":  map[string]any{"b": 2, "a": 1},
	}

	path := filepath.Join(dir, "go-report.jsonl")
	if err := AppendReport(path, payload, DefaultMaxBytes); err != nil {
		t.Fatalf("AppendReport: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	const want = `{"blocked":["a","b"],"domain":"backend","nested":{"a":1,"b":2},"note":"two conductors, one lease","zeta":1}` + "\n"
	if string(got) != want {
		t.Fatalf("AppendReport wrote %q, want %q", got, want)
	}
}

// TestParseReportLinesDropsInvalidUTF8InsideACompleteJSONString is
// parseReportLines' motivating case: a syntactically COMPLETE JSON line
// carrying one invalid UTF-8 byte (0xff) inside a string.
//
// Go's encoding/json does NOT reject this on its own: Unmarshal of
// `{"a":"x\xffy"}` succeeds with a == "x�y", silently laundering the byte
// to U+FFFD. The explicit utf8.Valid check in parseReportLines drops the
// line instead, so a corrupt report is never accepted as a laundered-clean
// one.
//
// A well-formed line follows the bad one, proving the complete-but-invalid
// line does not poison what comes after it.
func TestParseReportLinesDropsInvalidUTF8InsideACompleteJSONString(t *testing.T) {
	buffered := append([]byte(`{"tick":"x`), 0xff)
	buffered = append(buffered, []byte("y\"}\n")...)
	good, err := json.Marshal(map[string]any{"tick": "good"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	buffered = append(buffered, append(good, '\n')...)

	partial, gotReports := parseReportLines(buffered)
	if len(partial) != 0 {
		t.Fatalf("partial = %q, want empty", partial)
	}
	assertReports(t, gotReports, map[string]any{"tick": "good"})
}

// TestNaNReportsAreDroppedOnReadAndRefusedOnWrite pins both sides:
// parseReportLines drops a line carrying a bare NaN token (not valid JSON)
// while still reading the good line after it, and AppendReport refuses to
// emit a NaN.
func TestNaNReportsAreDroppedOnReadAndRefusedOnWrite(t *testing.T) {
	dir := t.TempDir()

	// READ SIDE: an on-disk line carrying the bare NaN token.
	line := []byte(`{"a": NaN}` + "\n" + `{"b": 1}` + "\n")
	if !bytes.Contains(line, []byte("NaN")) {
		t.Fatal("fixture lost its NaN token")
	}
	_, gotReports := parseReportLines(line)
	if len(gotReports) != 1 {
		t.Fatalf("Go parsed %d report(s), want exactly the good one: %#v", len(gotReports), gotReports)
	}
	if _, has := gotReports[0]["a"]; has || len(gotReports[0]) != 1 {
		t.Errorf("report = %#v, want only the good line", gotReports[0])
	}
	if n, ok := gotReports[0]["b"].(json.Number); !ok || n.String() != "1" {
		t.Errorf("good line b = %#v, want json.Number(\"1\")", gotReports[0]["b"])
	}

	// WRITE SIDE: Go refuses to write a NaN float at all.
	goPath := filepath.Join(dir, "go-report.jsonl")
	if err := AppendReport(goPath, map[string]any{"a": math.NaN()}, DefaultMaxBytes); err == nil {
		t.Fatal("AppendReport with a NaN float = nil error, want a refusal")
	}
	if _, statErr := os.Stat(goPath); !os.IsNotExist(statErr) {
		t.Fatalf("AppendReport refused but still left a file behind (stat err = %v), want nothing written", statErr)
	}
}
