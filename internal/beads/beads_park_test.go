package beads

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestLabelAndCommentArgv(t *testing.T) {
	tests := []struct {
		name string
		call func(c *CLI) error
		want []string
	}{
		{"AddLabel", func(c *CLI) error { return c.AddLabel("tevel-a1", "needs-human") },
			[]string{"bd", "label", "add", "--", "tevel-a1", "needs-human"}},
		{"RemoveLabel", func(c *CLI) error { return c.RemoveLabel("tevel-a1", "needs-human") },
			[]string{"bd", "label", "remove", "--", "tevel-a1", "needs-human"}},
		{"Comment hyphen-leading", func(c *CLI) error { return c.Comment("-x", "-y text") },
			[]string{"bd", "comments", "add", "--", "-x", "-y text"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			if err := tc.call(NewCLI(runner, "")); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if want := [][]string{tc.want}; !reflect.DeepEqual(runner.Calls, want) {
				t.Errorf("Calls = %v, want %v", runner.Calls, want)
			}
		})
	}
}

func TestLabelAndCommentFailuresAreBeadsErrors(t *testing.T) {
	runner := stubRunner(func(argv []string, opts process.Options) (process.CommandResult, error) {
		result := process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "bd: boom"}
		return result, &process.CommandFailed{Result: result}
	})
	cli := NewCLI(runner, "")
	calls := map[string]error{
		"AddLabel":    cli.AddLabel("tevel-a1", "x"),
		"RemoveLabel": cli.RemoveLabel("tevel-a1", "x"),
		"Comment":     cli.Comment("tevel-a1", "x"),
	}
	for name, err := range calls {
		if !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s err = %v, want errs.ErrBeads", name, err)
		}
	}
}

func TestDetachChildToDiscoveredFromRemovesThenAddsDiscoveredFrom(t *testing.T) {
	runner := &process.RecordingRunner{}
	if err := NewCLI(runner, "").DetachChildToDiscoveredFrom("chore-1", "epic-1"); err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	want := [][]string{
		{"bd", "dep", "remove", "--", "chore-1", "epic-1"},
		{"bd", "dep", "add", "--type=discovered-from", "--", "chore-1", "epic-1"},
	}
	if !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %v, want %v", runner.Calls, want)
	}
}

func TestDetachChildToDiscoveredFromRestoresContainmentWhenTheAddFails(t *testing.T) {
	var calls [][]string
	runner := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
		calls = append(calls, argv)
		result := process.CommandResult{Argv: argv}
		if slices.Contains(argv, "--type=discovered-from") {
			result.ReturnCode, result.Stderr = 1, "bd: boom"
			return result, &process.CommandFailed{Result: result}
		}
		return result, nil
	})
	err := NewCLI(runner, "").DetachChildToDiscoveredFrom("chore-1", "epic-1")
	if !errors.Is(err, errs.ErrBeads) {
		t.Fatalf("err = %v, want errs.ErrBeads", err)
	}
	want := [][]string{
		{"bd", "dep", "remove", "--", "chore-1", "epic-1"},
		{"bd", "dep", "add", "--type=discovered-from", "--", "chore-1", "epic-1"},
		{"bd", "dep", "add", "--type=parent-child", "--", "chore-1", "epic-1"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
}

func TestDetachChildToDiscoveredFromRefusesBadIDsWithoutRunningBd(t *testing.T) {
	for _, a := range [][2]string{{"", "epic-1"}, {"chore-1", " "}, {"chore-1", "chore-1"}} {
		runner := &process.RecordingRunner{}
		if err := NewCLI(runner, "").DetachChildToDiscoveredFrom(a[0], a[1]); !errors.Is(err, errs.ErrBeads) {
			t.Errorf("Detach%v err = %v, want errs.ErrBeads", a, err)
		}
		if len(runner.Calls) != 0 {
			t.Errorf("ran bd: %v", runner.Calls)
		}
	}
}
