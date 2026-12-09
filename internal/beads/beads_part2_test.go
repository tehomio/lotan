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

// stubRunner is a process.Runner built from a closure — used where
// RecordingRunner's fixed (stdout, returncode) response can't express the
// scenario, in particular a CommandFailed carrying specific Stderr text (a
// registered RecordingRunner response never sets Stderr).
type stubRunner func(argv []string, opts process.Options) (process.CommandResult, error)

func (f stubRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	return f(argv, opts)
}

// A failing `bd` surfaces as an error matching errs.ErrBeads whose text
// carries the tool's STDERR, and also matches errs.ErrScheduler (the shared
// root every deliberate scheduler error kind matches).
func TestAFailingBdSurfacesAsBeadsErrorCarryingStderr(t *testing.T) {
	runner := stubRunner(func(argv []string, opts process.Options) (process.CommandResult, error) {
		result := process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "bd: no such bead"}
		return result, &process.CommandFailed{Result: result}
	})

	cli := NewCLI(runner, "")
	err := cli.Block("tevel-x", "")
	if err == nil {
		t.Fatal("Block err = nil, want an error")
	}
	if !strings.Contains(err.Error(), "no such bead") {
		t.Errorf("err = %q, want it to carry the tool's stderr (\"no such bead\")", err.Error())
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("errors.Is(err, errs.ErrScheduler) = false, want true")
	}
}

// -- Ready / Unfinished: exact argv, --limit 0 -----------------------------

// `--limit 0` is load-bearing: `bd list` defaults to 50, and the beads past
// the cut would be invisible to focus — so a drain would call itself
// complete with work still under its epic.
func TestUnfinishedAsksForAnUnlimitedListing(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")

	if _, err := cli.Unfinished(); err != nil {
		t.Fatalf("Unfinished err = %v, want nil", err)
	}

	want := [][]string{{"bd", "list", "--json", "--limit", "0"}}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

// The same cap as Unfinished above, on the query that decides what is
// SELECTED rather than what counts as the epic. `bd ready` defaults to 100,
// and the beads past the cut are not skipped-with-a-reason — they never
// enter the candidate pool, so nothing in the tick report can account for
// them.
func TestReadyAsksForAnUnlimitedBatch(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")

	if _, err := cli.Ready(); err != nil {
		t.Fatalf("Ready err = %v, want nil", err)
	}

	want := [][]string{{"bd", "ready", "--json", "--limit", "0"}}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

// -- Subtree: the walk behind focus ----------------------------------------

func listingResponse(records ...Record) string {
	items := make([]any, len(records))
	for i, r := range records {
		items[i] = r
	}
	return mustJSON(items)
}

// Per-node querying costs ~1.4s per node against the real database, so a
// twenty-bead epic would have spent a whole poll interval deciding what it
// was allowed to work — so the whole subtree must cost exactly ONE query,
// however deep the epic is.
func TestSubtreeCostsOneQueryHoweverDeepTheEpicIs(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, listingResponse(
		Record{ID: "a", Parent: "tevel-e1"},
		Record{ID: "b", Parent: "a"},
		Record{ID: "c", Parent: "b"},
		Record{ID: "d", Parent: "c"},
	), 0)
	cli := NewCLI(runner, "")

	found, err := cli.Subtree("tevel-e1")
	if err != nil {
		t.Fatalf("Subtree err = %v, want nil", err)
	}
	if want := []string{"a", "b", "c", "d"}; !reflect.DeepEqual(idsOf(found), want) {
		t.Errorf("ids = %v, want %v", idsOf(found), want)
	}
	if len(runner.Calls) != 1 {
		t.Errorf("len(runner.Calls) = %d, want 1", len(runner.Calls))
	}
}

// A cycle somebody managed to create must not hang a tick forever.
func TestSubtreeTerminatesOnAParentCycle(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, listingResponse(
		Record{ID: "a", Parent: "tevel-e1"},
		Record{ID: "tevel-e1", Parent: "a"},
	), 0)
	cli := NewCLI(runner, "")

	found, err := cli.Subtree("tevel-e1")
	if err != nil {
		t.Fatalf("Subtree err = %v, want nil", err)
	}
	if want := []string{"a"}; !reflect.DeepEqual(idsOf(found), want) {
		t.Errorf("ids = %v, want %v", idsOf(found), want)
	}
}

// What the tick reads as "drained": nothing unfinished is left under it.
func TestSubtreeOfAChildlessEpicIsEmpty(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, listingResponse(
		Record{ID: "tevel-other"},
	), 0)
	cli := NewCLI(runner, "")

	found, err := cli.Subtree("tevel-e1")
	if err != nil {
		t.Fatalf("Subtree err = %v, want nil", err)
	}
	if len(found) != 0 {
		t.Errorf("found = %v, want empty", found)
	}
}

// -- json parsing: non-JSON stdout, empty stdout ---------------------------

// A `bd` invocation whose stdout is not JSON is reported as errs.ErrBeads
// carrying "did not return JSON", not a panic.
func TestNonJSONStdoutIsReportedNotPanicked(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, "not json at all {{{", 0)
	cli := NewCLI(runner, "")

	_, err := cli.Unfinished()
	if err == nil {
		t.Fatal("Unfinished err = nil, want an error")
	}
	if !strings.Contains(err.Error(), "did not return JSON") {
		t.Errorf("err = %q, want it to contain %q", err.Error(), "did not return JSON")
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
}

// Empty stdout yields an empty result and NO error.
func TestEmptyStdoutYieldsEmptyResultNoError(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "ready"}, "", 0)
	cli := NewCLI(runner, "")

	got, err := cli.Ready()
	if err != nil {
		t.Fatalf("Ready err = %v, want nil", err)
	}
	if len(got) != 0 {
		t.Errorf("Ready = %v, want empty", got)
	}
}

// -- json parsing: top-level scalars ---------------------------------------
//
// A bare top-level number, bool, or null is refused as errs.ErrBeads (see
// json()'s doc comment), while a bare top-level string yields an empty
// result. These four cases pin that split. They are also this package's pin
// on the raise-point rule: folding the three refusals back into the empty
// result must fail here.
