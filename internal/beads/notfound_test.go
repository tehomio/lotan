package beads

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

var showTevelX = []string{"bd", "show", "--json", "--", "tevel-x"}

// failWith scripts a failing bd call (exit 1) with the given stderr, which
// Register cannot do.
func failWith(runner *process.RecordingRunner, prefix []string, stderr string) {
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: prefix,
		Result: process.CommandResult{Argv: prefix, ReturnCode: 1, Stderr: stderr},
	})
}

// shows runs Show and ShowBounded against cli, each as a named case.
func shows(cli *CLI) map[string]error {
	_, show := cli.Show("tevel-x")
	_, bounded := cli.ShowBounded("tevel-x")
	return map[string]error{"Show": show, "ShowBounded": bounded}
}

func TestShowOfAnEmptyResultMatchesErrNotFound(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register(showTevelX, "[]", 0)

	for name, err := range shows(NewCLI(runner, "")) {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: errors.Is(err, ErrNotFound) = false, err = %v", name, err)
		}
		if !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s: errors.Is(err, errs.ErrBeads) = false", name)
		}
		if errors.Is(err, ErrTransport) {
			t.Errorf("%s: errors.Is(err, ErrTransport) = true, want false", name)
		}
		if !strings.Contains(err.Error(), "tevel-x: not found") {
			t.Errorf("%s: err = %q, want it to contain %q", name, err.Error(), "tevel-x: not found")
		}
	}
}

func TestShowFailingWithNoIssueFoundMatchesErrNotFound(t *testing.T) {
	runner := &process.RecordingRunner{}
	failWith(runner, showTevelX, `Error: no issue found matching "tevel-x"`)

	for name, err := range shows(NewCLI(runner, "")) {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: errors.Is(err, ErrNotFound) = false, err = %v", name, err)
		}
		if !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s: errors.Is(err, errs.ErrBeads) = false", name)
		}
		if errors.Is(err, ErrTransport) {
			t.Errorf("%s: errors.Is(err, ErrTransport) = true, want false", name)
		}
		if !strings.Contains(err.Error(), "no issue found") {
			t.Errorf("%s: err = %q, want bd's text kept", name, err.Error())
		}
	}
}

// bd v1.3.4 prints a missing bead as "Issue <id> not found" plus a hint on
// stderr and a plural JSON error on stdout; a burned wisp must classify.
func TestShowBdV134MissingIssueOutputMatchesErrNotFound(t *testing.T) {
	const stderr = "Issue tevel-x not found\n" +
		"Hint: this ID may have never existed, or may reference a deleted/purged record with no trace left in the live database — try 'bd history tevel-x'"
	const stdout = `{"error": "no issues found matching the provided IDs", ` +
		`"hint": "some IDs may reference deleted/purged records with no trace left in the live database — try 'bd history <id>' to check", ` +
		`"schema_version": 1}`
	for name, result := range map[string]process.CommandResult{
		"stderr only": {Argv: showTevelX, ReturnCode: 1, Stderr: stderr},
		"stdout only": {Argv: showTevelX, ReturnCode: 1, Stdout: stdout},
		"both":        {Argv: showTevelX, ReturnCode: 1, Stdout: stdout, Stderr: stderr},
	} {
		runner := &process.RecordingRunner{}
		runner.Responses = append(runner.Responses, process.Response{Prefix: showTevelX, Result: result})

		for fn, err := range shows(NewCLI(runner, "")) {
			if !errors.Is(err, ErrNotFound) || !errors.Is(err, errs.ErrBeads) || errors.Is(err, ErrTransport) {
				t.Errorf("%s/%s: err = %v, want ErrNotFound and ErrBeads only", name, fn, err)
			}
		}
	}
}

// A bare "not found" is not a missing bead, and transport or unreachable
// text wins over the v1.3.4 missing-issue phrases.
func TestShowNotFoundPhrasingStaysPrecise(t *testing.T) {
	for stderr, want := range map[string]error{
		"Error: bd: command not found":                    nil,
		"Error: database not found":                       nil,
		"Error: file not found: .beads/config.yaml":       nil,
		"Error: i/o timeout: Issue tevel-x not found":     ErrTransport,
		"Error: no issues found: Dolt server unreachable": ErrUnreachable,
		"Issue tevel-x not found: connection refused":     ErrUnreachable,
	} {
		runner := &process.RecordingRunner{}
		failWith(runner, showTevelX, stderr)

		for name, err := range shows(NewCLI(runner, "")) {
			if errors.Is(err, ErrNotFound) {
				t.Errorf("%s %q: errors.Is(err, ErrNotFound) = true, want false", name, stderr)
			}
			if want != nil && !errors.Is(err, want) {
				t.Errorf("%s %q: err = %v, want it to match %v", name, stderr, err, want)
			}
		}
	}
}

// Transport classification wins, even when the output also says no issue
// was found.
func TestShowTransportFailureNeverMatchesErrNotFound(t *testing.T) {
	for _, stderr := range []string{
		"Error: invalid connection",
		`Error: i/o timeout: no issue found matching "tevel-x"`,
	} {
		runner := &process.RecordingRunner{}
		failWith(runner, showTevelX, stderr)

		for name, err := range shows(NewCLI(runner, "")) {
			if !errors.Is(err, ErrTransport) {
				t.Errorf("%s %q: errors.Is(err, ErrTransport) = false, err = %v", name, stderr, err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("%s %q: errors.Is(err, ErrNotFound) = true, want false", name, stderr)
			}
			if !errors.Is(err, errs.ErrBeads) {
				t.Errorf("%s %q: errors.Is(err, errs.ErrBeads) = false", name, stderr)
			}
		}
	}
}

func TestShowUnrelatedFailureMatchesNeitherSentinel(t *testing.T) {
	runner := &process.RecordingRunner{}
	failWith(runner, showTevelX, "Error: database is locked")

	for name, err := range shows(NewCLI(runner, "")) {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTransport) {
			t.Errorf("%s: err = %v matches a sentinel, want neither", name, err)
		}
		if !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s: errors.Is(err, errs.ErrBeads) = false", name)
		}
		if want := `"bd show --json -- tevel-x" exited 1: "Error: database is locked"`; err.Error() != want {
			t.Errorf("%s: err = %q, want %q", name, err.Error(), want)
		}
	}
}

// Only the show path classifies: another method's failure with the same
// output keeps its identity.
func TestNonShowFailureSayingNoIssueFoundDoesNotMatchErrNotFound(t *testing.T) {
	runner := &process.RecordingRunner{}
	failWith(runner, []string{"bd", "close"}, `Error: no issue found matching "tevel-x"`)
	failWith(runner, []string{"bd", "note"}, `Error: no issue found matching "tevel-x"`)
	cli := NewCLI(runner, "")

	for name, err := range map[string]error{
		"Close": cli.Close("tevel-x", "done"),
		"Note":  cli.Note("tevel-x", "text"),
	} {
		if err == nil {
			t.Errorf("%s: err = nil, want a failure", name)
			continue
		}
		if errors.Is(err, ErrNotFound) {
			t.Errorf("%s: errors.Is(err, ErrNotFound) = true, want false", name)
		}
	}
}

// A bd that cannot reach its Dolt server matches ErrUnreachable on every
// path, keeping bd's text and its ErrBeads identity; it is neither a missing
// bead nor a transport failure whose write may have landed.
func TestFailureToReachTheServerMatchesErrUnreachable(t *testing.T) {
	const down = "Error: failed to open database: Dolt server unreachable at 127.0.0.1:1: " +
		"dial tcp 127.0.0.1:1: connect: connection refused"
	runner := &process.RecordingRunner{}
	failWith(runner, []string{"bd"}, down)
	cli := NewCLI(runner, "")
	_, show := cli.Show("tevel-x")
	_, list := cli.FocusTree([]string{"tevel-x"})

	for name, err := range map[string]error{"Show": show, "FocusTree": list, "Close": cli.Close("tevel-x", "done")} {
		if !errors.Is(err, ErrUnreachable) || !errors.Is(err, errs.ErrBeads) {
			t.Errorf("%s: err = %v, want ErrUnreachable and ErrBeads", name, err)
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrTransport) {
			t.Errorf("%s: err = %v matches ErrNotFound or ErrTransport", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "Dolt server unreachable") {
			t.Errorf("%s: err = %q, want bd's text kept", name, err)
		}
	}
}
