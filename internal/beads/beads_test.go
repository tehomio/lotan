// Reading `bd` — in particular, what counts as "this bead is held up".
package beads

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func dependency(beadID, status, kind string) Dependency {
	return Dependency{ID: beadID, Status: status, DependencyType: kind}
}

func withDeps(deps ...Dependency) Record {
	return Record{ID: "tevel-a1", Dependencies: deps}
}

// -- BlockersOf ---------------------------------------------------------

// An open blocking dependency with no id names nothing to wait on, so it is
// skipped rather than reported as a blocker called "".
func TestABlockingDependencyWithNoIDIsSkipped(t *testing.T) {
	got := BlockersOf(withDeps(dependency("", "open", "blocks"), dependency("tevel-b", "open", "blocks")))
	if want := []string{"tevel-b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("BlockersOf = %v, want %v", got, want)
	}
}

// Order is the record's own dependency order: several open blockers come
// back in the order `bd show` listed them.
func TestBlockersOfKeepsTheRecordsDependencyOrder(t *testing.T) {
	got := BlockersOf(withDeps(
		dependency("tevel-c", "open", "blocks"),
		dependency("tevel-d", "closed", "blocks"),
		dependency("tevel-a", "in_progress", "blocks"),
	))
	if want := []string{"tevel-c", "tevel-a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("BlockersOf = %v, want %v", got, want)
	}
}

// dependency_type is compared case-insensitively (strings.ToLower on both
// sides): an upper/mixed-case "BLOCKS" from `bd` must still block.
func TestBlockingDependencyTypeMatchIsCaseInsensitive(t *testing.T) {
	got := BlockersOf(withDeps(dependency("tevel-7brd", "open", "BLOCKS")))
	want := []string{"tevel-7brd"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BlockersOf = %v, want %v (dependency_type comparison must be case-insensitive)", got, want)
	}
}

// The satisfied-status comparison is likewise case-insensitive: an
// upper/mixed-case "CLOSED" must still satisfy the dependency, exactly as
// lowercase "closed" does.
func TestSatisfiedStatusMatchIsCaseInsensitive(t *testing.T) {
	got := BlockersOf(withDeps(dependency("tevel-7brd", "CLOSED", "blocks")))
	if len(got) != 0 {
		t.Errorf("BlockersOf = %v, want empty (status comparison must be case-insensitive)", got)
	}
}

// The spec requires BlockersOf to return EMPTY, NON-NIL — a nil slice and an
// empty slice both satisfy len()==0 checks, so this must assert nil-ness
// directly.
func TestBlockersOfReturnsEmptyNonNilSlice(t *testing.T) {
	got := BlockersOf(Record{ID: "tevel-a1"})
	if got == nil {
		t.Fatal("BlockersOf = nil, want an empty, NON-NIL slice (spec requires EMPTY, NON-NIL)")
	}
	if len(got) != 0 {
		t.Errorf("BlockersOf = %v, want empty", got)
	}
}

// -- CLI: argv shape and error surfacing ---------------------------------

// Every operator-controlled bead id follows a terminator. In particular, a
// leading hyphen must remain positional instead of being interpreted by bd's
// flag parser. The ordinary-id tests elsewhere pin the same argv shape for
// normal inputs.
func TestOperatorControlledBeadIDsFollowASeparator(t *testing.T) {
	const id = "-dangerous-id"
	tests := []struct {
		name string
		want []string
		call func(*CLI) error
	}{
		{
			name: "show",
			want: []string{"bd", "show", "--json", "--", id},
			call: func(cli *CLI) error {
				_, err := cli.Show(id)
				return err
			},
		},
		{name: "claim", want: []string{"bd", "update", "--claim", "--", id}, call: func(cli *CLI) error {
			return cli.Claim(id)
		}},
		{name: "release", want: []string{"bd", "update", "--status", "open", "--assignee", "", "--", id}, call: func(cli *CLI) error {
			return cli.Release(id, "")
		}},
		{name: "block", want: []string{"bd", "update", "--status", "blocked", "--assignee", "", "--", id}, call: func(cli *CLI) error {
			return cli.Block(id, "")
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			if tc.name == "show" {
				runner.Register(tc.want, `[{"id":"-dangerous-id"}]`, 0)
			}
			if err := tc.call(NewCLI(runner, "")); err != nil {
				t.Fatalf("%s err = %v, want nil", tc.name, err)
			}
			want := [][]string{tc.want}
			if !reflect.DeepEqual(runner.Calls, want) {
				t.Errorf("Calls = %v, want %v", runner.Calls, want)
			}
		})
	}
}

// cwd must reach the runner as Options{Cwd: c.cwd} — nothing else detects
// `bd` being run against a different tracker database. This drives the
// shared process.RecordingRunner, whose CallOptions record makes that
// assertable from here; before that record existed this test needed the
// local stubRunner, and the mutation was invisible to every
// RecordingRunner-driven test in the package.
func TestCLIPassesItsCwdToTheRunner(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "/some/tracker/dir")

	if err := cli.Claim("tevel-x"); err != nil {
		t.Fatalf("Claim err = %v, want nil", err)
	}
	if len(runner.CallOptions) != 1 {
		t.Fatalf("len(CallOptions) = %d, want 1", len(runner.CallOptions))
	}
	if runner.CallOptions[0].Cwd != "/some/tracker/dir" {
		t.Errorf("Options.Cwd = %q, want %q (bd must run against THIS tracker's cwd)", runner.CallOptions[0].Cwd, "/some/tracker/dir")
	}
}

func TestBlockWithAReasonNotesThenMarksBlockedInOrder(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")

	if err := cli.Block("tevel-x", "why"); err != nil {
		t.Fatalf("Block err = %v, want nil", err)
	}

	want := [][]string{
		{"bd", "note", "--", "tevel-x", "why"},
		{"bd", "update", "--status", "blocked", "--assignee", "", "--", "tevel-x"},
	}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

// Blockers must propagate a Show failure rather than silently reading it as
// "not blocked" — a down tracker is the unsafe direction to fall through on
// for a scheduler deciding what to work.
func TestBlockersPropagatesShowsErrorRatherThanReadingItAsNotBlocked(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-x"}, "", 1)
	cli := NewCLI(runner, "")

	got, err := cli.Blockers("tevel-x")
	if err == nil {
		t.Fatalf("Blockers err = nil, got = %v, want an error (a down tracker must not read as \"not blocked\")", got)
	}
	if !errors.Is(err, errs.ErrBeads) {
		t.Errorf("errors.Is(err, errs.ErrBeads) = false, want true")
	}
}

// -- CLI: Note argv shape, and the L2 hyphen-reason regression --------------
//
// Security review finding L2 on tevel-m9zu6.3: Note builds argv from
// caller-supplied reason text with no first-character constraint, so a
// reason beginning with "-" would be read by `bd` as a flag rather than as
// note text without the "--" separator asserted here.

// The L2 regression row: a reason beginning with a hyphen must survive as
// ONE positional text element, not be split off or read as a flag.
func TestNoteLeadingHyphenReasonSurvivesAsText(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")

	if err := cli.Note("tevel-x", "--force"); err != nil {
		t.Fatalf("Note err = %v, want nil", err)
	}

	want := [][]string{{"bd", "note", "--", "tevel-x", "--force"}}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

// Release must route a hyphen-leading reason through Note intact, then keep
// its own bead id after the update command's separator.
func TestReleaseWithLeadingHyphenReasonNotesThenUpdatesSafely(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")

	if err := cli.Release("tevel-x", "-why"); err != nil {
		t.Fatalf("Release err = %v, want nil", err)
	}

	want := [][]string{
		{"bd", "note", "--", "tevel-x", "-why"},
		{"bd", "update", "--status", "open", "--assignee", "", "--", "tevel-x"},
	}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

// -- DeployRun -----------------------------------------------------------

func TestRecordDeployRunReadsOnlyAStringDeployRun(t *testing.T) {
	cases := []struct{ metadata, want string }{
		{"", ""},
		{`null`, ""},
		{`{"deploy_run":"tevel-run1"}`, "tevel-run1"},
		{` {"deploy_run":"r"}`, "r"},
		{`{"deploy_run":7}`, ""},
		{`{"deploy_run":null}`, ""},
		{`{"deploy_run":{"id":"r"}}`, ""},
		{`{}`, ""},
		{`{"other":"r"}`, ""},
		{`"{\"deploy_run\":\"r\"}"`, ""},
		{`[1]`, ""},
		{`3`, ""},
		{`true`, ""},
		{`{not json`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.metadata, func(t *testing.T) {
			r := Record{}
			if tc.metadata != "" {
				r.Metadata = json.RawMessage(tc.metadata)
			}
			if got := r.DeployRun(); got != tc.want {
				t.Errorf("DeployRun() = %q, want %q", got, tc.want)
			}
		})
	}
}
