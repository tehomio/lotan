// Reading `bd` — in particular, what counts as "this bead is held up".
package beads

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// A record with no id must be SKIPPED — a record missing "id" cannot
// legitimately be counted as a member of the subtree.
func TestSubtreeOfARecordWithNoIDKeyIsSkippedNotSynthesized(t *testing.T) {
	unfinished := []Record{{Parent: "tevel-e1"}}
	found := SubtreeOf(unfinished, "tevel-e1")
	if len(found) != 0 {
		t.Errorf("SubtreeOf = %v, want empty (a record with no id must be skipped)", found)
	}
}

// -- SubtreeOf: breadth-first, not depth-first (M13) -------------------------
//
// Every existing Subtree fixture is a single-child CHAIN, where popping the
// queue's front or its back produces the identical order — so a mutant that
// pops the BACK (a stack, i.e. depth-first) survives unnoticed. A BRANCHING
// fixture (two children at two different levels) is the only shape that can
// tell the two apart: BFS visits the whole of one level before descending;
// DFS-via-stack finishes one branch before starting the other.
func TestSubtreeOfIsBreadthFirstNotDepthFirst(t *testing.T) {
	unfinished := []Record{
		{ID: "a", Parent: "tevel-e1"},
		{ID: "b", Parent: "tevel-e1"},
		{ID: "a1", Parent: "a"},
		{ID: "a2", Parent: "a"},
		{ID: "b1", Parent: "b"},
		{ID: "b2", Parent: "b"},
	}
	found := SubtreeOf(unfinished, "tevel-e1")
	want := []string{"a", "b", "a1", "a2", "b1", "b2"}
	if got := idsOf(found); !reflect.DeepEqual(got, want) {
		t.Errorf("SubtreeOf order = %v, want %v (breadth-first level order, not depth-first)", got, want)
	}
}

// -- json parsing: TrimSpace before decoding (M11) --------------------------
//
// \v (U+000B) is removed by strings.TrimSpace but rejected by the JSON
// decoder, so wrapping valid JSON in it proves the pre-strip exists: without
// it the decoder sees the \v and turns a legitimate empty listing into a bogus
// parse error. U+001F is NOT whitespace to TrimSpace, so it survives into the
// decoder and the output is refused.
func TestJSONStdoutIsTrimSpacedBeforeDecoding(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, "\v[]\v", 0)
	cli := NewCLI(runner, "")

	got, err := cli.Ready()
	if err != nil {
		t.Fatalf("Ready err = %v, want nil (leading/trailing \\v must be trimmed before JSON parsing)", err)
	}
	if len(got) != 0 {
		t.Errorf("Ready = %v, want empty", got)
	}
}

// -- term.Head: runes, not bytes (M7) ---------------------------------------
//
// "€" (U+20AC) is 3 bytes in UTF-8. Slicing the first 200 BYTES of 250
// repeated "€" runes lands mid-encoding (200 is not a multiple of 3) and
// corrupts the tail into invalid UTF-8; slicing the first 200 CODE POINTS
// (the correct behavior) keeps exactly 200 whole "€" characters. Only a
// multi-byte fixture past the 200 mark can tell the two apart — every
// existing truncation-adjacent test in this package uses ASCII.
func TestJSONErrorTruncatesByCodePointsNotBytes(t *testing.T) {
	runner := &process.RecordingRunner{}
	raw := strings.Repeat("€", 250) + " not json"
	runner.Register([]string{"bd", "ready"}, raw, 0)
	cli := NewCLI(runner, "")

	_, err := cli.Ready()
	if err == nil {
		t.Fatal("Ready err = nil, want an error")
	}
	// Exact-length, not one-sided: Contains(200×€) alone kills byte-slicing
	// and n−1 truncation but lets an n+1 truncation survive (201×€ would
	// still contain 200×€ as a substring). Also requiring the 201×€ string
	// to be ABSENT pins the length exactly.
	want := strings.Repeat("€", 200)
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %q, want it to contain 200 whole € code points verbatim (code-point truncation, not byte truncation)", err.Error())
	}
	tooLong := strings.Repeat("€", 201)
	if strings.Contains(err.Error(), tooLong) {
		t.Errorf("err = %q, want exactly 200 € code points, not 201 or more (n+1 truncation must not survive)", err.Error())
	}
}

// -- test helpers -----------------------------------------------------------

func idsOf(records []Record) []string {
	out := make([]string, len(records))
	for i, r := range records {
		out[i] = r.ID
	}
	return out
}

// mustJSON renders v as a JSON string, failing the test process (via panic)
// on a marshal error — used only to build scripted `bd` stdout in tests,
// where v is always a plain []any of Records built in the same test.
func mustJSON(v any) string {
	out, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(out)
}
