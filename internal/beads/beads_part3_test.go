// Reading `bd` — in particular, what counts as "this bead is held up".
package beads

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// A top-level JSON array's non-object elements (a string, a number, a null)
// must be dropped while its object elements are kept — the reviewer found
// neither arm of this filter pinned.
func TestJSONArrayFiltersOutNonObjectElements(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, `[{"id":"a"}, "skip-me", 42, null, {"id":"b"}]`, 0)
	cli := NewCLI(runner, "")

	got, err := cli.Ready()
	if err != nil {
		t.Fatalf("Ready err = %v, want nil", err)
	}
	if want := []string{"a", "b"}; !reflect.DeepEqual(idsOf(got), want) {
		t.Errorf("ids = %v, want %v (non-object array elements must be dropped, object elements kept)", idsOf(got), want)
	}
}

// -- CLI.Show: not-found path -----------------------------------------------

// Show's own "not found" path (an empty `bd show --json` result) reports
// errs.ErrBeads naming the bead id, distinct from a `bd` process failure.
func TestCLIShowOfAnEmptyResultIsReportedNotFound(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-x"}, "[]", 0)
	cli := NewCLI(runner, "")

	_, err := cli.Show("tevel-x")
	if err == nil {
		t.Fatal("Show err = nil, want an error")
	}
	if !strings.Contains(err.Error(), "tevel-x: not found") {
		t.Errorf("err = %q, want it to contain %q", err.Error(), "tevel-x: not found")
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
}

// Show must return records[0], not records[len-1] — the two multi-record
// fixture below is the only shape that can tell them apart.
func TestCLIShowReturnsTheFirstRecordNotTheLast(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-x"}, `[{"id":"first"},{"id":"second"}]`, 0)
	cli := NewCLI(runner, "")

	record, err := cli.Show("tevel-x")
	if err != nil {
		t.Fatalf("Show err = %v, want nil", err)
	}
	if record.ID != "first" {
		t.Errorf(`Show returned id %q, want "first" (records[0], not records[len-1])`, record.ID)
	}
}

// -- json parsing: trailing data ---------------------------------------------
//
// json.Decoder.Decode consumes exactly ONE JSON value and silently ignores
// anything after it — the bug this fixes. Every row below is trailing data, so each must surface as errs.ErrBeads, not a truncated success
// that drops data with no error.

func assertTrailingDataIsAnError(t *testing.T, stdout string) {
	t.Helper()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, stdout, 0)
	cli := NewCLI(runner, "")

	got, err := cli.Ready()
	if err == nil {
		t.Fatalf("Ready(%q) err = nil, got = %v, want an error (trailing data after the first JSON value must not be silently dropped)", stdout, got)
	}
	if !strings.Contains(err.Error(), "did not return JSON") {
		t.Errorf("err = %q, want it to contain %q", err.Error(), "did not return JSON")
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
}

func TestJSONTrailingObjectAfterAnObjectIsAnError(t *testing.T) {
	assertTrailingDataIsAnError(t, `{"id": "a"} {"id": "b"}`)
}

func TestJSONGarbageAfterAnArrayIsAnError(t *testing.T) {
	assertTrailingDataIsAnError(t, `[{"id":"a"}] garbage`)
}

// -- CLI: Ready must be a CHECKED call (M9) ----------------------------------
//
// Ready's `bd` invocation must use a zero-valued (checked) process.Options —
// a *process.CommandFailed* on a non-zero exit must surface as an error, not
// as a silently empty work queue. This must be proved through
// RecordingRunner (not stubRunner): only RecordingRunner's matched-prefix
// branch honors Options.NoCheck at all, so it is the only fake that can tell
// a checked call apart from an unchecked one. stubRunner raises regardless
// of Options and so cannot kill a mutant that sets NoCheck: true.
func TestReadyOnANonZeroExitReportsFailureNotAnEmptyQueue(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, "", 1)
	cli := NewCLI(runner, "")

	got, err := cli.Ready()
	if err == nil {
		t.Fatalf("Ready err = nil, got = %v, want an error (a failing `bd` must not report an empty work queue)", got)
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
}

// -- CLI: Release argv shape and ordering (M12) ------------------------------
//
// AT3 pins Block's note-first ordering; Release has the identical structure
// (see beads.go's own comment: "exactly as in Release") but had no
// CLI-level argv test at all, so deleting Release's note-first block was
// invisible to the suite.

// -- absent and null fields decode to the zero value -------------------------
//
// The typed decode makes NO distinction between an absent key and a key
// present with JSON null: both are the zero value.
