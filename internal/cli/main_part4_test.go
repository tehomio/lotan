// Unit tests for the binary's own layer: how the repository root and the
// state directory are discovered, and what `config` actually prints.
//
// config_golden_test.go pins `shachar --json config` in goldens; these are
// the checks that need no golden.
package cli

import (
	"bytes"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestVersionFlagPrintsDev(t *testing.T) {
	isolateEnvironment(t)

	for _, testCase := range []struct {
		name string
		argv []string
	}{
		{"bare flag", []string{"--version"}},
		{"flag followed by a subcommand", []string{"--version", "config"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(testCase.argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("run(%v) = %d, want %d\nstderr: %s",
					testCase.argv, code, exitOK, stderr.String())
			}
			if got := stdout.String(); got != "dev\n" {
				t.Errorf("run(%v) stdout = %q, want %q", testCase.argv, got, "dev\n")
			}
			if stderr.Len() != 0 {
				t.Errorf("run(%v) wrote to stderr:\n%s", testCase.argv, stderr.String())
			}
		})
	}
}

// TestVersionFlagStamp proves the STAMP itself, not merely the default:
// acceptance test stamp-works. It shells out to a real `go build` with
// -ldflags "-X main.version=9.9.9" of each thin main package and runs the
// produced binary, proving that `-X main.version=...` actually reaches the
// `version` variable this package reads — without it a rename of `version` leaves the stamp inert while
// every suite stays green and every published binary reports "dev". It does
// not compare this literal against the release pipeline's own -ldflags
// string, which lives in .config/mise/scripts/shachar-release.sh and is
// pinned by the Python release-pipeline suite's build-call-log assertions
// (tests/python/infra/test_shachar_release_pipeline.py). What is genuinely
// unchecked is only this test's own "9.9.9" literal, which no other suite
// compares against anything.
//
// Deliberately no t.Skip and no privilege guard: CI runs as root, and either
// one would delete this test silently in the very run that gates the merge.
func TestVersionFlagStamp(t *testing.T) {
	isolateEnvironment(t)

	// Both thin main packages, the canonical lotan and its Expand alias
	// shachar, must carry the stamp into this package's version.
	for _, pkg := range []string{"lotan", "shachar"} {
		t.Run(pkg, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), pkg)
			build := exec.Command("go", "build", "-ldflags", "-X main.version=9.9.9", "-o", binPath, "../../cmd/"+pkg)
			build.Dir = "."
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("go build -ldflags -X main.version=9.9.9 ./cmd/%s: %v\n%s", pkg, err, out)
			}

			cmd := exec.Command(binPath, "--version")
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("could not run %s --version: %v\nstderr: %s", binPath, err, stderr.String())
			}
			if got := stdout.String(); got != "9.9.9\n" {
				t.Errorf("%s --version stdout = %q, want %q", binPath, got, "9.9.9\n")
			}
			if stderr.Len() != 0 {
				t.Errorf("%s --version wrote to stderr:\n%s", binPath, stderr.String())
			}
			if code := cmd.ProcessState.ExitCode(); code != 0 {
				t.Errorf("%s --version exited %d, want 0", binPath, code)
			}
		})
	}
}

// -- helpers ---------------------------------------------------------------

// minimalSchedulerTOML is a committed-layer stand-in that changes one key per
// section it touches, so a test repo is distinguishable from bare defaults
// without disturbing the collections that must stay empty.
const minimalSchedulerTOML = `
poll_interval_seconds = 15.0

[zellij]
title_max_length = 60

[selection]
max_priority = 2
`

// htmlSkillCommand carries all three characters Go's encoder escapes by
// default.
const htmlSkillCommand = "/scheduler <fleet> & wait"

// writeTempRepo builds a throwaway repository root containing only
// .agents/scheduler.toml, and returns its resolved path.
func writeTempRepo(t *testing.T, schedulerTOML string) string {
	t.Helper()
	root := t.TempDir()
	agents := filepath.Join(root, ".agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatalf("could not create %s: %v", agents, err)
	}
	path := filepath.Join(agents, "scheduler.toml")
	if err := os.WriteFile(path, []byte(schedulerTOML), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", path, err)
	}
	return root
}

// writeTempRepoLocal is writeTempRepo for local-only keys: body becomes the
// repository's home-local layer (~/.shachar/repos/<key>/config.toml, under the
// test HOME) and committed, when non-empty, its .agents/scheduler.toml.
func writeTempRepoLocal(t *testing.T, committed, body string) string {
	t.Helper()
	root := writeTempRepo(t, committed)
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", root, err)
	}
	writeHomeLocal(t, layout, body)
	return root
}

func discoverRepoOrFail(t *testing.T, explicit string) string {
	t.Helper()
	got, err := discoverRepo(explicit)
	if err != nil {
		t.Fatalf("discoverRepo(%q): %v", explicit, err)
	}
	return got
}

func runConfigOrFail(t *testing.T, opts options) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := runConfig(&buf, opts); err != nil {
		t.Fatalf("runConfig(%+v): %v", opts, err)
	}
	return buf.Bytes()
}

// captureRun drives the whole argv path and returns stdout plus the exit
// code, failing the test if anything reached stderr on a successful run.
func captureRun(t *testing.T, argv ...string) ([]byte, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(argv, &stdout, &stderr)
	if code == exitOK && stderr.Len() != 0 {
		t.Errorf("run(%v) succeeded but wrote to stderr:\n%s", argv, stderr.String())
	}
	return stdout.Bytes(), code
}

// requireSamePath compares a discovered path against an expectation, holding
// the expectation to the same resolution the implementation applies — the
// temporary directories these tests create can themselves sit under a
// symlinked /tmp on some hosts.
func requireSamePath(t *testing.T, got, want string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(want)
	if err != nil {
		t.Fatalf("could not resolve the expected path %q: %v", want, err)
	}
	if got != resolved {
		t.Fatalf("got %q, want %q", got, resolved)
	}
}

// TestExpandUserHandlesAnUnsetAndAnEmptyHome pins the two states
// os.UserHomeDir cannot tell apart.
//
// It tests MEMBERSHIP, not truthiness: an ABSENT $HOME falls back to the
// passwd entry, while a set-but-EMPTY $HOME is used as the home directory and
// is trimmed to "" and then to "/". An older CLI-layer copy of expandUser
// refused both, so `--repo '~/projects/tevel'` exited 2 under a systemd unit or
// CI runner that exports an empty HOME. The expected results:
//
//	env -u HOME shachar --repo '~/projects/tevel' config -> /home/<user>/projects/tevel
//	HOME=       shachar --state-dir '~/x'         config -> /x
//
// Needs no external tool.
func TestExpandUserHandlesAnUnsetAndAnEmptyHome(t *testing.T) {
	t.Run("an empty HOME resolves to the root, it is not a refusal", func(t *testing.T) {
		t.Setenv("HOME", "")
		got, ok := expandUser("~/x")
		if !ok {
			t.Fatal("expandUser(\"~/x\") refused an empty HOME; it resolves to \"/x\"")
		}
		if got != "/x" {
			t.Errorf("expandUser(%q) = %q, want %q", "~/x", got, "/x")
		}
	})

	t.Run("an unset HOME falls back to the passwd entry", func(t *testing.T) {
		// The want is the passwd entry itself, not $HOME: TestMain points
		// HOME at a temp dir, so the two differ in this binary.
		u, err := user.Current()
		if err != nil || u.HomeDir == "" {
			t.Skip("no usable passwd home directory to compare the fallback against")
		}
		pwHome := u.HomeDir
		home := os.Getenv("HOME")
		// t.Setenv must run BEFORE the unset, not after: it snapshots
		// whatever HOME currently is and restores exactly that value on
		// cleanup. Unsetting first (as an earlier version of this test did)
		// makes t.Setenv snapshot an already-unset HOME, so its cleanup
		// "restores" to unset instead of to the real original — leaving
		// HOME permanently unset for every test that runs later in this
		// same binary. That silent leak, not a genuinely HOME-less CI
		// container, is what made TestWorkerIntegration and
		// TestWorkerTraversalWritesNothingOutsideTheStateDirectory fail in
		// CI: both shell out to a real `go build`, which refuses to run
		// without a resolvable module cache once HOME is gone and GOPATH
		// isn't set as a literal env var (see worker_cmd_test.go).
		t.Setenv("HOME", home) // restores the real original on cleanup
		if err := os.Unsetenv("HOME"); err != nil {
			t.Errorf("I/O: %v", err)
		}

		got, ok := expandUser("~/projects")
		if !ok {
			t.Fatal("expandUser(\"~/projects\") refused an unset HOME; an unset HOME reads the passwd entry")
		}
		if want := pwHome + "/projects"; got != want {
			t.Errorf("expandUser(%q) = %q, want %q", "~/projects", got, want)
		}
	})

	t.Run("only a leading tilde expands, so ./~name is a literal relative path", func(t *testing.T) {
		got, ok := expandUser("./~root")
		if !ok || got != "./~root" {
			t.Errorf("expandUser(%q) = (%q, %v), want it returned unchanged", "./~root", got, ok)
		}
	})
}
