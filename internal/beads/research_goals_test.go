package beads

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// TestResearchGoals pins the research dispatch's tracker read: the exact `bd`
// argv it runs on the CLI, what it decodes, and what the Fake returns.
func TestResearchGoals(t *testing.T) {
	t.Run("CLI ResearchGoals maps each root's goal_bead to the root", func(t *testing.T) {
		runner := &process.RecordingRunner{}
		runner.Register([]string{"bd", "list"}, `[
			{"id":"tevel-mol-open","status":"open","metadata":{"workflow":"research","goal_bead":"tevel-g1","review_round":2}},
			{"id":"tevel-mol-closed","status":"closed","metadata":{"workflow":"research","goal_bead":" tevel-g2 "}},
			{"id":"tevel-mol-dup","status":"closed","metadata":{"workflow":"research","goal_bead":"tevel-g1"}},
			{"id":"tevel-mol-blank","status":"open","metadata":{"workflow":"research","goal_bead":""}},
			{"id":"tevel-mol-nonstring","status":"open","metadata":{"workflow":"research","goal_bead":7}},
			{"id":"tevel-mol-nometa","status":"open"},
			"not an object"
		]`, 0)
		got, err := NewCLI(runner, "").ResearchGoals()
		if err != nil {
			t.Fatalf("ResearchGoals err = %v", err)
		}
		wantArgv := [][]string{{"bd", "list", "--json", "--limit", "0", "--all",
			"--has-metadata-key", "goal_bead", "--metadata-field", "workflow=research"}}
		if !reflect.DeepEqual(runner.Calls, wantArgv) {
			t.Errorf("Calls = %q, want %q", runner.Calls, wantArgv)
		}
		want := map[string]string{"tevel-g1": "tevel-mol-open", "tevel-g2": "tevel-mol-closed"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("ResearchGoals = %v, want %v", got, want)
		}
	})

	t.Run("CLI ResearchGoals reads a single object and an empty listing", func(t *testing.T) {
		runner := &process.RecordingRunner{}
		runner.Register([]string{"bd", "list"}, `{"id":"tevel-mol-x","metadata":{"goal_bead":"tevel-g"}}`, 0)
		got, err := NewCLI(runner, "").ResearchGoals()
		if err != nil || !reflect.DeepEqual(got, map[string]string{"tevel-g": "tevel-mol-x"}) {
			t.Fatalf("ResearchGoals = %v, %v", got, err)
		}
		empty, err := NewCLI(&process.RecordingRunner{}, "").ResearchGoals()
		if err != nil || empty == nil || len(empty) != 0 {
			t.Fatalf("ResearchGoals of an empty listing = %#v, %v; want an empty non-nil map", empty, err)
		}
	})

	t.Run("CLI ResearchGoals refuses what every listing refuses", func(t *testing.T) {
		for name, stdout := range map[string]string{
			"not JSON":          "not json {{{",
			"a bare scalar":     "42",
			"a mistyped record": `[{"id":7}]`,
		} {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"bd", "list"}, stdout, 0)
			if _, err := NewCLI(runner, "").ResearchGoals(); err == nil || !errors.Is(err, errs.ErrBeads) {
				t.Errorf("%s: err = %v, want a beads error", name, err)
			}
		}
		failing := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
			result := process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "bd: database locked"}
			return result, &process.CommandFailed{Result: result}
		})
		if _, err := NewCLI(failing, "").ResearchGoals(); err == nil || !errors.Is(err, errs.ErrBeads) {
			t.Errorf("a failing bd: err = %v, want a beads error", err)
		}
	})

	t.Run("Fake ResearchGoals returns a copy of ResearchRoots", func(t *testing.T) {
		fake := NewFake()
		if got, err := fake.ResearchGoals(); err != nil || got == nil || len(got) != 0 {
			t.Fatalf("ResearchGoals of a fresh Fake = %#v, %v; want an empty non-nil map", got, err)
		}
		fake.ResearchRoots["tevel-g"] = "tevel-mol-r"
		got, err := fake.ResearchGoals()
		if err != nil || !reflect.DeepEqual(got, map[string]string{"tevel-g": "tevel-mol-r"}) {
			t.Fatalf("ResearchGoals = %v, %v", got, err)
		}
		got["tevel-x"] = "mutated"
		if _, leaked := fake.ResearchRoots["tevel-x"]; leaked {
			t.Errorf("mutating ResearchGoals' result reached the Fake")
		}
		if got, err := (&Fake{}).ResearchGoals(); err != nil || got == nil {
			t.Errorf("ResearchGoals of a zero Fake = %#v, %v; want an empty non-nil map", got, err)
		}
	})

	t.Run("Fake ReadError fails ResearchGoals", func(t *testing.T) {
		fake := NewFake()
		fake.ReadError = errs.Beadsf("tracker down")
		if _, err := fake.ResearchGoals(); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("ResearchGoals err = %v", err)
		}
	})
}
