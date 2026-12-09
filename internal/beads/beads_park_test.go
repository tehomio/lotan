package beads

import (
	"errors"
	"reflect"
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
