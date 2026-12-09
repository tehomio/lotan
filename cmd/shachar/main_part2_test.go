// Unit tests for the binary's own layer: how the repository root and the
// state directory are discovered, and what `config` actually prints.
//
// config_golden_test.go pins `shachar --json config` in goldens; these are
// the checks that need no golden.
package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigIgnoresTheJSONFlag pins the deliberate equality: `config` always
// prints its JSON document, so --json changes nothing for this subcommand.
func TestConfigIgnoresTheJSONFlag(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)

	plain, code := captureRun(t, "--repo", repo, "config")
	if code != exitOK {
		t.Fatalf("`config` exited %d, want %d", code, exitOK)
	}
	withFlag, code := captureRun(t, "--repo", repo, "--json", "config")
	if code != exitOK {
		t.Fatalf("`--json config` exited %d, want %d", code, exitOK)
	}
	if !bytes.Equal(plain, withFlag) {
		t.Fatalf("`config` and `--json config` differ:\n plain:\n%s\n --json:\n%s", plain, withFlag)
	}
}

// TestUsageErrorsExitTwo is the STDERR half of the pair whose stdout half is
// TestRequestedHelpGoesToStdout — the same usage text, on the diagnostic
// stream, when it accompanies a complaint instead of answering a request for
// it. Asserting stdout stays empty is what keeps the two halves from
// collapsing back into one stream.
func TestUsageErrorsExitTwo(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)

	for name, argv := range map[string][]string{
		"no subcommand":      {},
		"unknown subcommand": {"unknown-subcommand"},
		"unknown flag":       {"--nope", "config"},
		"trailing argument":  {"--repo", repo, "config", "extra"},
		// New surface: the subcommand has a flag set of its own now, so a
		// bad flag AFTER `config` takes a different path from one before it.
		"unknown flag after the subcommand": {"--repo", repo, "config", "--nope"},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(argv, &stdout, &stderr)
			if code != exitUsage {
				t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitUsage, stderr.String())
			}
			if !strings.Contains(stderr.String(), "usage:") {
				t.Errorf("run(%v) printed no usage to stderr:\n%s", argv, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("run(%v) wrote to stdout on a usage error:\n%s", argv, stdout.String())
			}
		})
	}
}

// TestUnresolvableHomeDirectoryIsRefused pins the refusal of an unresolvable
// `~account` home directory, so it stays a decision rather than decaying into
// an accident.
//
// Given `--repo '~nosuchuser/x' config`, shachar refuses the value, names the
// setting, and exits like every other refusal. What must hold either way is that the value is REJECTED: without this test,
// having expandUser return the unexpanded path on a failed lookup — quietly
// turning a refusal into a directory named "~nosuchuser" — goes unnoticed.
func TestUnresolvableHomeDirectoryIsRefused(t *testing.T) {
	isolateEnvironment(t)
	stubGit(t, "", false)
	const noSuchAccount = "~nosuchuserzz-shachar/x"

	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", noSuchAccount, "config"}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("--repo %q was accepted; it names an account that does not exist\nstdout: %s",
			noSuchAccount, stdout.String())
	}
	if code != 2 {
		t.Errorf("run with an unresolvable ~account = %d, want 2\nstderr: %s", code, stderr.String())
	}
	for _, want := range []string{"--repo", noSuchAccount, `only "~" and "~/..." are expanded`} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal does not name %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "usage:") {
		t.Errorf("an unresolvable ~account was reported as a usage error:\n%s", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("a refused run wrote to stdout:\n%s", stdout.String())
	}
}

// TestMissingConfigFileReportsThePathAndExitsTwo covers a failure that is not
// a usage error: it is reported on stderr, and the message names the path so
// the operator knows which of the layers was wrong. The exit code itself is
// pinned to a literal by TestExitCodesMatchPinnedLiterals above.
func TestMissingConfigFileReportsThePathAndExitsTwo(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	missing := filepath.Join(t.TempDir(), "cmd-absent.toml")

	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", repo, "--config", missing, "config"}, &stdout, &stderr)
	if code != exitError {
		t.Fatalf("run with a missing --config = %d, want %d\nstderr: %s", code, exitError, stderr.String())
	}
	if !strings.Contains(stderr.String(), missing) {
		t.Errorf("the error does not name the missing path %q:\n%s", missing, stderr.String())
	}
	// exitError and exitUsage share a value, so the code alone no longer
	// distinguishes this from an argv mistake. The absence of the usage text
	// is what proves it was REPORTED rather than rejected as a usage error —
	// without this the test would pass if the run took the wrong branch.
	if strings.Contains(stderr.String(), "usage:") {
		t.Errorf("a config failure was reported as a usage error:\n%s", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("a failed run wrote to stdout:\n%s", stdout.String())
	}
}

// TestRequestedHelpGoesToStdout pins the STREAM, not just the exit code.
//
// Asserting only the status once let help drift onto stderr with exit 0, so
// the test passed while `shachar -h > usage.txt` produced an empty file — for a usage
// text the spec designates as PR 1's entire documentation.
//
// The stderr-is-empty assertion is the one with teeth: it fails the moment
// help moves back onto the diagnostic stream.
func TestRequestedHelpGoesToStdout(t *testing.T) {
	isolateEnvironment(t)

	for _, testCase := range []struct {
		name string
		argv []string
		want []string
	}{
		{"-h", []string{"-h"}, []string{"usage:", "config", "dispatch scheduler", "version"}},
		{"--help", []string{"--help"}, []string{"usage:", "config", "dispatch scheduler", "version"}},
		// `config -h` prints the subcommand's own help and exits 0; before the
		// subcommand had a flag set of its own, this was treated as a trailing
		// argument and exited 2.
		{"config -h", []string{"config", "-h"}, []string{"usage:", "config"}},
		{"config --help", []string{"config", "--help"}, []string{"usage:", "config"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(testCase.argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("run(%v) = %d, want %d\nstderr: %s",
					testCase.argv, code, exitOK, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("run(%v) wrote help to STDERR; it belongs on stdout:\n%s",
					testCase.argv, stderr.String())
			}
			text := stdout.String()
			for _, want := range testCase.want {
				if !strings.Contains(text, want) {
					t.Errorf("the help does not mention %q:\n%s", want, text)
				}
			}
			if testCase.name == "-h" || testCase.name == "--help" {
				if !strings.Contains(text, "-session") {
					t.Errorf("global help does not advertise --session:\n%s", text)
				}
			}
		})
	}
}
