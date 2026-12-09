// Package herdrapp names tabs in a herdr-app window, best effort.
//
// herdr-app is the Herdr desktop app. Its command line talks to the window
// that is open on the same host, over a unix socket at
// ~/.config/herdr-app/herdr-app.sock (HERDR_APP_HOME picks another home). It
// cannot reach a window on any other machine, so a scheduler only ever names
// tabs of a window running beside it.
//
// There is no window to talk to in the common case, and that is not an
// error. The package recognises it in exactly one way: `herdr-app status`
// exits 2 with `no Herdr window at` on stderr. That is the reply measured
// from herdr-app 0.1.15, for a missing socket and for a stale one alike
// (testdata/README.md says how each reply was captured). A missing
// herdr-app executable is also not an error. Every other outcome of the
// status probe, and any failure of the rename itself, comes back as a plain
// error for the caller to ignore: naming is best effort and must never fail
// the spawn it decorates.
//
// The package depends on internal/process and the standard library only.
package herdrapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/process"
)

const (
	// executable is looked up on PATH by the Runner; every call is an argv
	// list, never a shell string.
	executable = "herdr-app"

	// noWindowPhrase is the case-sensitive text of the no-window reply on
	// stderr (see the package doc).
	noWindowPhrase = "no Herdr window at"

	// noWindowExit is the exit code of the no-window reply.
	noWindowExit = 2

	// notStartedExit is the code process.Run reports for a command it could
	// not start, and also for one it killed at its deadline; the second sets
	// CommandResult.TimedOutAfter, which is how the two are told apart.
	notStartedExit = 127
)

// statusClass is how RenameTab reads the result of `herdr-app status`.
type statusClass int

const (
	// statusUnusable is any outcome that is neither of the others.
	statusUnusable statusClass = iota
	// statusNoWindow means nothing can be named: no window answers, or
	// herdr-app is not installed.
	statusNoWindow
	// statusWindow means a window answered.
	statusWindow
)

// Client names tabs in the herdr-app window on this host.
type Client struct {
	runner process.Runner
	env    map[string]string
}

// NewClient builds a Client over a Runner. env becomes the environment of
// every herdr-app call, so an entry such as HERDR_APP_HOME reaches it. Like
// process.Options.Env, a nil env inherits the process environment and a
// non-nil one replaces it.
func NewClient(runner process.Runner, env map[string]string) *Client {
	return &Client{runner: runner, env: env}
}

// RenameTab renames the herdr-app tab whose id is tabID (the value of a
// terminal's herdr.tab label) to name.
//
// It runs `herdr-app status` first and stops there, returning nil, when that
// shows there is no window to name a tab in. Only when a window answered does
// it run `herdr-app do tab.rename` with one JSON object argument. Anything
// unexpected, including a rename that fails, returns a plain error.
func (c *Client) RenameTab(tabID, name string) error {
	result, err := c.run([]string{executable, "status"})
	if err != nil {
		return fmt.Errorf("herdr-app status: %w", err)
	}
	switch classify(result) {
	case statusNoWindow:
		return nil
	case statusWindow:
	default:
		return fmt.Errorf("herdr-app status: unexpected reply: %s", result.Describe())
	}

	arg, err := renameArgument(tabID, name)
	if err != nil {
		return err
	}
	result, err = c.run([]string{executable, "do", "tab.rename", arg})
	if err != nil {
		return fmt.Errorf("herdr-app do tab.rename: %w", err)
	}
	if !result.OK() {
		return fmt.Errorf("herdr-app do tab.rename failed: %s", result.Describe())
	}
	return nil
}

// run executes argv and returns its result whether the Runner reported a
// nonzero exit through a *process.CommandFailed or not. Any other Runner
// error is returned as it is.
func (c *Client) run(argv []string) (process.CommandResult, error) {
	result, err := c.runner.Run(argv, process.Options{Env: c.env})
	var failed *process.CommandFailed
	if errors.As(err, &failed) {
		return failed.Result, nil
	}
	return result, err
}

// classify reads the result of `herdr-app status`.
func classify(r process.CommandResult) statusClass {
	switch {
	case r.ReturnCode == noWindowExit && strings.Contains(r.Stderr, noWindowPhrase):
		return statusNoWindow
	case r.ReturnCode == notStartedExit && r.TimedOutAfter == 0:
		return statusNoWindow
	case r.ReturnCode == 0 &&
		!strings.Contains(r.Stdout, noWindowPhrase) &&
		!strings.Contains(r.Stderr, noWindowPhrase):
		return statusWindow
	default:
		return statusUnusable
	}
}

// renameArgument is the one JSON object `herdr-app do tab.rename` takes.
func renameArgument(tabID, name string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}{tabID, name}); err != nil {
		return "", fmt.Errorf("herdr-app do tab.rename: encode argument: %w", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
