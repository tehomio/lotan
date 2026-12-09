// Unit tests for the binary's own layer: how the repository root and the
// state directory are discovered, and what `config` actually prints.
//
// config_golden_test.go pins `shachar --json config` in goldens; these are
// the checks that need no golden.
package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// TestDispatchSessionIsThreadedToEveryEntry verifies the parsed global value
// at each entry boundary. The dispatch seams avoid building a zellij client.
func TestDispatchSessionIsThreadedToEveryEntry(t *testing.T) {
	oldTick, oldLoop := dispatchTickSubcommand, dispatchLoopSubcommand
	oldServe, oldAttach, oldCompact := dispatchServeSubcommand, dispatchAttachSubcommand, dispatchCompactSubcommand
	t.Cleanup(func() {
		dispatchTickSubcommand, dispatchLoopSubcommand = oldTick, oldLoop
		dispatchServeSubcommand, dispatchAttachSubcommand, dispatchCompactSubcommand = oldServe, oldAttach, oldCompact
	})

	for _, testCase := range []struct {
		name    string
		install func(*string)
	}{
		{tickSubcommand, func(got *string) {
			dispatchTickSubcommand = func(_ []string, _ options, session string, _ io.Writer, _ io.Writer) int {
				*got = session
				return exitOK
			}
		}},
		{loopSubcommand, func(got *string) {
			dispatchLoopSubcommand = func(_ []string, _ options, session string, _ io.Writer, _ io.Writer) int {
				*got = session
				return exitOK
			}
		}},
		{serveSubcommand, func(got *string) {
			dispatchServeSubcommand = func(_ []string, _ options, session string, _ io.Writer, _ io.Writer) int {
				*got = session
				return exitOK
			}
		}},
		{attachSubcommand, func(got *string) {
			dispatchAttachSubcommand = func(_ []string, _ options, session string, _ io.Writer, _ io.Writer) int {
				*got = session
				return exitOK
			}
		}},
		{compactSubcommand, func(got *string) {
			dispatchCompactSubcommand = func(_ []string, session string, _ options, _ io.Writer, _ io.Writer) int {
				*got = session
				return exitOK
			}
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			want, got := "named-"+testCase.name+"-session", ""
			testCase.install(&got)
			if code := run([]string{"--session", want, testCase.name}, io.Discard, io.Discard); code != exitOK {
				t.Fatalf("run --session %q %s = %d, want %d", want, testCase.name, code, exitOK)
			}
			if got != want {
				t.Errorf("%s entry session = %q, want parsed global value %q", testCase.name, got, want)
			}
		})
	}
}

// canonicalSubcommands is a hand-written literal, not built from Go constants
// or Go source. TestEveryPublicSubcommandDispatches drives each of them (plus
// goOnlySubcommands) through main's argv routing. Never derive it from
// commandHandlers, the *Subcommand constants or usage.
var canonicalSubcommands = []string{
	"tick", "loop", "serve", "attach", "status", "compact", "worker",
	"report", "pr", "done", "blocked", "exhausted", "brief", "molecule",
	"focus", "ask", "answer", "questions", "adopt", "release", "archive", "config",
}

// goOnlySubcommands are commands this binary ships beyond the original set (like --version). They
// are NOT part of the census above.
var goOnlySubcommands = []string{"init", "verify", "update", "pause", "tracker", "adherence", "baseline", "worktrees", "activate", "skill", "persona", "supervisor"}

// publicSubcommands is every command the binary ships: the census plus the Go-only additions.
func publicSubcommands() []string {
	return append(append([]string{}, canonicalSubcommands...), goOnlySubcommands...)
}

// TestEveryPublicSubcommandDispatches exercises each registry entry through
// main's argv routing. Requested help is side-effect-free, while an unknown
// local flag is an argv failure for every command, so neither probe contacts a
// pane, tracker, or journal.
func TestEveryPublicSubcommandDispatches(t *testing.T) {
	for _, command := range publicSubcommands() {
		t.Run(command, func(t *testing.T) {
			if command == focusSubcommand {
				// focus was removed: every argv, help and unknown flags
				// included, gets the removal message and a usage exit.
				const removed = "shachar: focus was removed; use shachar drain (add|remove|list|status|allow)\n"
				for _, argv := range [][]string{{command, "-h"}, {command, "--help"}, {command, "--definitely-not-a-flag"}} {
					var stdout, stderr bytes.Buffer
					if code := run(argv, &stdout, &stderr); code != exitUsage || stdout.Len() != 0 || stderr.String() != removed {
						t.Errorf("run(%v) = %d stdout=%q stderr=%q, want %d and %q", argv, code, stdout.String(), stderr.String(), exitUsage, removed)
					}
				}
				return
			}
			for _, help := range []string{"-h", "--help"} {
				var stdout, stderr bytes.Buffer
				argv := []string{command, help}
				if code := run(argv, &stdout, &stderr); code != exitOK {
					t.Fatalf("run(%s %s) = %d, want %d; stderr: %s", command, help, code, exitOK, stderr.String())
				}
				wantStderr := ""
				if stdout.Len() == 0 || stderr.String() != wantStderr {
					t.Errorf("%s %s streams: stdout=%q stderr=%q", command, help, stdout.String(), stderr.String())
				}
			}

			var stdout, stderr bytes.Buffer
			if code := run([]string{command, "--definitely-not-a-flag"}, &stdout, &stderr); code != exitUsage {
				t.Fatalf("run(%s unknown flag) = %d, want %d; stderr: %s", command, code, exitUsage, stderr.String())
			}
			if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
				t.Errorf("%s usage-error streams: stdout=%q stderr=%q", command, stdout.String(), stderr.String())
			}
		})
	}
}

// TestGlobalFlagsStayBeforeTheSubcommand checks the non-interspersed global
// pflag set's routing boundary: global options are consumed only before the command.
func TestGlobalFlagsStayBeforeTheSubcommand(t *testing.T) {
	repo := writeTempRepo(t, minimalSchedulerTOML)
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"repo", []string{"--repo", repo, "config"}},
		{"config", []string{"--repo", repo, "--config", filepath.Join(repo, ".agents", "scheduler.toml"), "config"}},
		{"state-dir", []string{"--repo", repo, "--state-dir", t.TempDir(), "config"}},
		{"json", []string{"--repo", repo, "--json", "status"}},
		{"session", []string{"--repo", repo, "--session", "named-session", "status"}},
		{"multiplexer", []string{"--repo", repo, "--multiplexer", "herdr", "status"}},
		{"version", []string{"--version", "config"}},
	} {
		t.Run(tc.name+" before", func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tc.argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("run(%v) = %d, want 0; stdout=%q stderr=%q", tc.argv, code, stdout.String(), stderr.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("global %s before command wrote stderr: %q", tc.name, stderr.String())
			}
		})
	}

	for _, tc := range []struct{ name, flag, value string }{
		{"repo", "--repo", repo}, {"config", "--config", filepath.Join(repo, ".agents", "scheduler.toml")},
		{"state-dir", "--state-dir", t.TempDir()}, {"json", "--json", ""},
		{"session", "--session", "named-session"}, {"multiplexer", "--multiplexer", "herdr"},
		{"version", "--version", ""},
	} {
		t.Run(tc.name+" after", func(t *testing.T) {
			argv := []string{"config", tc.flag}
			if tc.value != "" {
				argv = append(argv, tc.value)
			}
			var stdout, stderr bytes.Buffer
			if code := run(argv, &stdout, &stderr); code != exitUsage {
				t.Fatalf("run(%v) = %d, want %d; stdout=%q stderr=%q", argv, code, exitUsage, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
				t.Errorf("%v did not remain a subcommand usage error: stdout=%q stderr=%q", argv, stdout.String(), stderr.String())
			}
		})
	}
}
