package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// cliChildEnv makes this test binary run as the shachar CLI instead of the
// test suite (see runAsCLIChild), so a test can drive a real process whose
// os.Stdin is whatever it hands the child. cliChildVersionEnv stamps the
// child's build version, so the release-only reconcile record path runs too.
const (
	cliChildEnv        = "SHACHAR_TEST_RUN_AS_CLI"
	cliChildVersionEnv = "SHACHAR_TEST_CLI_VERSION"
)

// initStdinDeadline bounds one child init run; a healthy one takes well under
// a second, so reaching it means the child is blocked.
const initStdinDeadline = 60 * time.Second

// runAsCLIChild is TestMain's re-exec hook: when cliChildEnv is set it runs
// the CLI's real entry point over the process's own argv and streams, and
// reports the exit code. ok is false in an ordinary test run.
func runAsCLIChild() (int, bool) {
	if os.Getenv(cliChildEnv) != "1" {
		return 0, false
	}
	if v := os.Getenv(cliChildVersionEnv); v != "" {
		version = v
	}
	return run(os.Args[1:], os.Stdout, os.Stderr), true
}

// TestInitYesCompletesWithAnOpenNeverWrittenStdinPipe pins tevel-m9zu6.187:
// `init --yes`, run from a non-interactive shell whose stdin is an inherited
// pipe that stays open and is never written (an agent harness), must finish
// without reading or waiting on stdin. The in-process tests swap the prompt
// seams; this one runs a real process, so any code path that touches the
// real os.Stdin (a prompt, a blocking terminal probe, a read of piped input)
// hangs it, and the deadline turns that hang into a failure.
func TestInitYesCompletesWithAnOpenNeverWrittenStdinPipe(t *testing.T) {
	const release = "0.0.1-nightly.20261021154025.1c0ef3b"
	for _, tc := range []struct {
		name, version string
		user          bool
	}{
		{"dev/repo", "", false},
		{"dev/user", "", true},
		{"release/repo", release, false},
		{"release/user", release, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := initScopeEnv(t, tc.user)
			n := initPayloadLen(t, tc.user)
			code, out, errs := runInitChildWithOpenStdin(t, initArgv(repo, tc.user, []string{"--json"}, "--yes"), tc.version)
			if code != exitOK {
				t.Fatalf("init --yes = %d (stdout %q, stderr %q)", code, out, errs)
			}
			var d initDocument
			if err := json.Unmarshal([]byte(out), &d); err != nil {
				t.Fatalf("decode %q (stderr %q): %v", out, errs, err)
			}
			if !d.OK || d.AlreadyInstalled || len(d.Written) != n {
				t.Fatalf("doc=%+v stderr=%q", d, errs)
			}
		})
	}
}

// runInitChildWithOpenStdin runs argv in a child CLI process (stamped with
// version, "" for a dev build) whose stdin is a pipe held open and never
// written for the child's whole life, so a read of it blocks rather than
// seeing EOF.
func runInitChildWithOpenStdin(t *testing.T, argv []string, version string) (code int, stdout, stderr string) {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdinW.Close() }()
	defer func() { _ = stdinR.Close() }()
	return runInitChild(t, argv, version, stdinR)
}

// runInitChild runs argv in a child CLI process (stamped with version, "" for
// a dev build) whose stdin is the given file. A child still running at
// initStdinDeadline fails the test.
func runInitChild(t *testing.T, argv []string, version string, stdin *os.File) (code int, stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), initStdinDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], argv...)
	cmd.Env = append(os.Environ(), cliChildEnv+"=1", cliChildVersionEnv+"="+version,
		// Hermetic: never export the child's telemetry to an ambient collector.
		"OTEL_SDK_DISABLED=true")
	cmd.Stdin = stdin
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("init still running after %s (stdout %q, stderr %q)", initStdinDeadline, out.String(), errs.String())
	}
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		return exitErr.ExitCode(), out.String(), errs.String()
	case err != nil:
		t.Fatalf("run child: %v", err)
	}
	return exitOK, out.String(), errs.String()
}

// TestInitWithoutYesRefusesANonTerminalStdin runs the REAL initStdinIsTerminal
// in a child process: /dev/null is a character device but not a terminal, and
// an open pipe is neither, so both must be refused before any prompt.
func TestInitWithoutYesRefusesANonTerminalStdin(t *testing.T) {
	for _, kind := range []string{"devnull", "pipe"} {
		for _, user := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/user=%v", kind, user), func(t *testing.T) {
				repo, home := initBare(t)
				var stdin *os.File
				if kind == "devnull" {
					f, err := os.Open(os.DevNull)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = f.Close() }()
					stdin = f
				} else {
					r, w, err := os.Pipe()
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = r.Close(); _ = w.Close() }()
					stdin = r
				}
				code, out, errs := runInitChild(t, initArgv(repo, user, nil), "", stdin)
				if code != exitUsage || !strings.Contains(errs, "stdin is not a terminal; pass --yes") || strings.Contains(errs, "Proceed?") {
					t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errs)
				}
				if !initEmpty(t, repo) || !initEmpty(t, home) {
					t.Error("repo or home not empty")
				}
			})
		}
	}
}
