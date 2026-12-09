package herdrapp

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

var (
	statusArgv = []string{"herdr-app", "status"}
	renamePfx  = []string{"herdr-app", "do", "tab.rename"}
)

// recorded loads one measured herdr-app 0.1.15 reply from testdata (see
// testdata/README.md): its exit code, stdout and stderr, verbatim.
func recorded(t *testing.T, probe string) process.CommandResult {
	t.Helper()
	read := func(ext string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", probe+"."+ext))
		if err != nil {
			t.Fatalf("read recorded reply: %v", err)
		}
		return string(b)
	}
	code, err := strconv.Atoi(strings.TrimSpace(read("exit")))
	if err != nil {
		t.Fatalf("recorded exit code of %s: %v", probe, err)
	}
	return process.CommandResult{ReturnCode: code, Stdout: read("stdout"), Stderr: read("stderr")}
}

// script appends a response carrying stderr, which Register cannot.
func script(r *process.RecordingRunner, prefix []string, result process.CommandResult) {
	r.Responses = append(r.Responses, process.Response{Prefix: prefix, Result: result})
}

func assertCalls(t *testing.T, r *process.RecordingRunner, want ...[]string) {
	t.Helper()
	if !reflect.DeepEqual(r.Calls, want) {
		t.Fatalf("calls = %q, want %q", r.Calls, want)
	}
}

func TestRenameTabRunsTabRenameWhenAWindowIsReachable(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{ReturnCode: 0, Stdout: "1 space\n"})
	script(r, renamePfx, process.CommandResult{ReturnCode: 0})

	if err := NewClient(r, nil).RenameTab("7", `slaves "x"-1`); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}

	assertCalls(t, r, statusArgv,
		[]string{"herdr-app", "do", "tab.rename", `{"id":"7","name":"slaves \"x\"-1"}`})
}

func TestRenameTabSkipsSilentlyWithNoWindowNoSuchFile(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, recorded(t, "status-no-window-no-such-file"))

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err != nil {
		t.Fatalf("RenameTab = %v, want nil", err)
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabSkipsSilentlyWithNoWindowConnectionRefused(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, recorded(t, "status-no-window-connection-refused"))

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err != nil {
		t.Fatalf("RenameTab = %v, want nil", err)
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabSkipsSilentlyWhenHerdrAppIsMissing(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{
		ReturnCode: 127,
		Stderr:     `exec: "herdr-app": executable file not found in $PATH`,
	})

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err != nil {
		t.Fatalf("RenameTab = %v, want nil", err)
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabPassesHerdrAppHomeThrough(t *testing.T) {
	env := map[string]string{"HERDR_APP_HOME": "/tmp/herdr-app-home"}
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{ReturnCode: 0})

	if err := NewClient(r, env).RenameTab("7", "w-1"); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}

	if len(r.CallOptions) != 2 {
		t.Fatalf("recorded %d option sets, want 2 (status, tab.rename)", len(r.CallOptions))
	}
	for i, opts := range r.CallOptions {
		if !reflect.DeepEqual(opts.Env, env) {
			t.Errorf("call %d (%q) Env = %v, want %v", i, r.Calls[i], opts.Env, env)
		}
	}
}

func TestRenameTabErrsOnExitZeroWithNoWindowPhrase(t *testing.T) {
	r := &process.RecordingRunner{}
	reply := recorded(t, "status-no-window-no-such-file")
	reply.ReturnCode = 0
	script(r, statusArgv, reply)

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
		t.Fatal("RenameTab = nil, want an error: the phrase on exit 0 is not the no-window reply")
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabErrsOnExitZeroWithNoWindowPhraseOnStdout(t *testing.T) {
	r := &process.RecordingRunner{}
	reply := recorded(t, "status-no-window-no-such-file")
	script(r, statusArgv, process.CommandResult{ReturnCode: 0, Stdout: reply.Stderr})

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
		t.Fatal("RenameTab = nil, want an error: the phrase on stdout is not the no-window reply")
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabErrsOnExitTwoWithoutNoWindowPhrase(t *testing.T) {
	reply := recorded(t, "status-no-window-no-such-file")
	cases := map[string]process.CommandResult{
		"other stderr":          {ReturnCode: 2, Stderr: "herdr-app: something else went wrong\n"},
		"phrase only on stdout": {ReturnCode: 2, Stdout: reply.Stderr},
		"wrong case":            {ReturnCode: 2, Stderr: strings.ToUpper(reply.Stderr)},
	}
	for name, result := range cases {
		r := &process.RecordingRunner{}
		script(r, statusArgv, result)

		if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
			t.Errorf("%s: RenameTab = nil, want an error", name)
		}
		assertCalls(t, r, statusArgv)
	}
}

func TestRenameTabErrsOnOtherNonzeroExitWithNoWindowPhrase(t *testing.T) {
	for _, code := range []int{1, 3, 126} {
		r := &process.RecordingRunner{}
		reply := recorded(t, "status-no-window-no-such-file")
		reply.ReturnCode = code
		script(r, statusArgv, reply)

		if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
			t.Errorf("exit %d: RenameTab = nil, want an error", code)
		}
		assertCalls(t, r, statusArgv)
	}
}

func TestRenameTabErrsOnTimeout(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{
		ReturnCode:    127,
		Stderr:        "context deadline exceeded",
		TimedOutAfter: 30 * time.Second,
	})

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
		t.Fatal("RenameTab = nil, want an error: a timeout is not a missing executable")
	}
	assertCalls(t, r, statusArgv)
}

func TestRenameTabSkipsNoWindowDeliveredAsCommandFailed(t *testing.T) {
	reply := recorded(t, "status-no-window-no-such-file")

	// Premise: the runner hands this exit-2 reply back inside the error, not
	// with a nil one.
	probe := &process.RecordingRunner{}
	script(probe, statusArgv, reply)
	_, runErr := probe.Run(statusArgv, process.Options{})
	var failed *process.CommandFailed
	if !errors.As(runErr, &failed) {
		t.Fatalf("Run error = %v, want *process.CommandFailed", runErr)
	}

	r := &process.RecordingRunner{}
	script(r, statusArgv, reply)
	if err := NewClient(r, nil).RenameTab("7", "w-1"); err != nil {
		t.Fatalf("RenameTab = %v, want nil", err)
	}
	assertCalls(t, r, statusArgv)
}

// uncheckedRunner delegates to a RecordingRunner with NoCheck forced on, so a
// nonzero reply comes back with a nil error instead of *process.CommandFailed.
type uncheckedRunner struct{ inner *process.RecordingRunner }

func (u uncheckedRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	opts.NoCheck = true
	return u.inner.Run(argv, opts)
}

func TestRenameTabSkipsNoWindowDeliveredWithNilError(t *testing.T) {
	for _, probe := range []string{"status-no-window-no-such-file", "status-no-window-connection-refused"} {
		reply := recorded(t, probe)

		inner := &process.RecordingRunner{}
		script(inner, statusArgv, reply)
		runner := uncheckedRunner{inner: inner}

		// Premise: the runner hands this exit-2 reply back with a nil error.
		got, runErr := runner.Run(statusArgv, process.Options{})
		if runErr != nil {
			t.Fatalf("%s: Run error = %v, want nil", probe, runErr)
		}
		if got.ReturnCode != reply.ReturnCode || got.Stderr != reply.Stderr {
			t.Fatalf("%s: Run result = %+v, want the recorded reply %+v", probe, got, reply)
		}

		inner = &process.RecordingRunner{}
		script(inner, statusArgv, reply)
		if err := NewClient(uncheckedRunner{inner: inner}, nil).RenameTab("7", "w-1"); err != nil {
			t.Fatalf("%s: RenameTab = %v, want nil", probe, err)
		}
		assertCalls(t, inner, statusArgv)
	}
}

func TestRenameTabErrsWhenTabRenameReportsNoWindow(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{ReturnCode: 0})
	script(r, renamePfx, recorded(t, "do-tab-rename-no-window"))

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
		t.Fatal("RenameTab = nil, want an error: a window was reported, so a no-window reply from do is a failure")
	}
	if got := len(r.CallsMatching(renamePfx...)); got != 1 {
		t.Fatalf("tab.rename ran %d times, want 1", got)
	}
}

func TestRenameTabErrsWhenTabRenameFails(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{ReturnCode: 0})
	script(r, renamePfx, process.CommandResult{ReturnCode: 1, Stderr: "herdr-app: no such tab\n"})

	if err := NewClient(r, nil).RenameTab("7", "w-1"); err == nil {
		t.Fatal("RenameTab = nil, want an error")
	}
}

func TestRenameTabArgumentIsOneJSONObject(t *testing.T) {
	r := &process.RecordingRunner{}
	script(r, statusArgv, process.CommandResult{ReturnCode: 0})

	tab, name := `t<1>&"\`, "naïve\nname"
	if err := NewClient(r, nil).RenameTab(tab, name); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}

	calls := r.CallsMatching(renamePfx...)
	if len(calls) != 1 || len(calls[0]) != 4 {
		t.Fatalf("calls = %q, want one four-element tab.rename argv", r.Calls)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(calls[0][3]), &got); err != nil {
		t.Fatalf("argument %q is not one JSON object: %v", calls[0][3], err)
	}
	if want := (map[string]string{"id": tab, "name": name}); !reflect.DeepEqual(got, want) {
		t.Fatalf("argument decodes to %v, want %v", got, want)
	}
}
