package beads

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

func TestCLICloseArgvPutsReasonFlagFirstAndIDAfterTerminator(t *testing.T) {
	tests := []struct {
		name   string
		id     string
		reason string
		want   []string
	}{
		{"plain", "tevel-a1", "epic finished",
			[]string{"bd", "close", "--reason", "epic finished", "--", "tevel-a1"}},
		{"hyphen-leading id", "-x", "r",
			[]string{"bd", "close", "--reason", "r", "--", "-x"}},
		{"hyphen-leading reason", "tevel-a1", "--force",
			[]string{"bd", "close", "--reason", "--force", "--", "tevel-a1"}},
		{"empty reason", "tevel-a1", "",
			[]string{"bd", "close", "--reason", "", "--", "tevel-a1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			if err := NewCLI(runner, "").Close(tc.id, tc.reason); err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if want := [][]string{tc.want}; !reflect.DeepEqual(runner.Calls, want) {
				t.Errorf("Calls = %v, want %v", runner.Calls, want)
			}
		})
	}
}

func TestCLICloseRefusesEmptyIDWithoutRunningBd(t *testing.T) {
	for _, id := range []string{"", "  "} {
		runner := &process.RecordingRunner{}
		err := NewCLI(runner, "").Close(id, "r")
		if !errors.Is(err, errs.ErrBeads) {
			t.Errorf("Close(%q) err = %v, want errs.ErrBeads", id, err)
		}
		if len(runner.Calls) != 0 {
			t.Errorf("Close(%q) ran bd: %v", id, runner.Calls)
		}
	}
}

func TestCLICloseFailureIsABeadsError(t *testing.T) {
	runner := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
		result := process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "bd: boom"}
		return result, &process.CommandFailed{Result: result}
	})
	err := NewCLI(runner, "").Close("tevel-a1", "r")
	if !errors.Is(err, errs.ErrBeads) {
		t.Fatalf("err = %v, want errs.ErrBeads", err)
	}
	if !strings.Contains(err.Error(), "bd: boom") {
		t.Errorf("err = %q, want it to carry bd's stderr", err)
	}
}
