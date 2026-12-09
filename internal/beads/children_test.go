package beads

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// childrenArgv is the one bd call CLI.Children makes for id.
func childrenArgv(id string) []string {
	return []string{"bd", "list", "--json", "--limit", "0", "--parent=" + id}
}

func TestCLIChildrenListsOneLevelDroppingClosedAndSelf(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(childrenArgv("e1"),
		`[{"id":"c1","status":"open","parent":"e1"},{"id":"c2","status":"closed","parent":"e1"},{"id":"e1"},{"id":""},{"id":"c3","status":"in_progress"}]`, 0)

	got, err := NewCLI(runner, "").Children("e1")
	if err != nil {
		t.Fatal(err)
	}
	if want := [][]string{childrenArgv("e1")}; !reflect.DeepEqual(runner.Calls, want) {
		t.Errorf("Calls = %q, want %q", runner.Calls, want)
	}
	var ids, parents []string
	for _, r := range got {
		ids = append(ids, r.ID)
		parents = append(parents, r.Parent)
	}
	if want := []string{"c1", "c3"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
	if want := []string{"e1", "e1"}; !reflect.DeepEqual(parents, want) {
		t.Errorf("parents = %v, want %v", parents, want)
	}
}

func TestCLIChildrenRefusesEmptyIDWithoutRunningBd(t *testing.T) {
	runner := &process.RecordingRunner{}
	if _, err := NewCLI(runner, "").Children(" "); !errors.Is(err, errs.ErrBeads) {
		t.Errorf("err = %v, want errs.ErrBeads", err)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("ran bd: %v", runner.Calls)
	}
}

func TestCLIChildrenFailureIsABeadsError(t *testing.T) {
	runner := stubRunner(func(argv []string, _ process.Options) (process.CommandResult, error) {
		result := process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "bd: boom"}
		return result, &process.CommandFailed{Result: result}
	})
	if _, err := NewCLI(runner, "").Children("e1"); !errors.Is(err, errs.ErrBeads) {
		t.Errorf("err = %v, want errs.ErrBeads", err)
	}
}
