// Unit tests for the binary's own layer: how the repository root and the
// state directory are discovered, and what `config` actually prints.
//
// config_golden_test.go pins `lotan --json config` in goldens; these are
// the checks that need no golden.
package cli

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/subagent"
	"github.com/tehomio/lotan/internal/worker"
)

// isolateEnvironment clears every environment variable that participates in
// config resolution, so a unit test asserting on a DEFAULT configuration is
// not steered by the shell it was started from. These tests can legitimately
// run inside a scheduler-spawned pane, where the wrapper exports several of
// them. It also clears $LOTAN_RUN (worker.EnvRun), which defaults --run and arms the
// own-run guard, so a test started inside a worker pane is not refused as a foreign run.
// It also clears $LOTAN_SPAWN (worker.EnvSpawn), so a test started inside a
// token-spawned pane does not carry that pane's real token into a guard test.
//
// A golden cannot pin an ambient input, so a golden test that resolves
// configuration (TestConfigGolden) calls this too and then sets exactly the
// variables it wants.
func isolateEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv(repoEnv, "")
	t.Setenv(config.StateDirEnv, "")
	t.Setenv(config.ConfigPathEnv, "")
	t.Setenv(config.WorkerCmdEnv, "")
	t.Setenv(worker.EnvRun, "")
	t.Setenv(worker.EnvSpawn, "")
	t.Setenv(config.EnvTrackerIdentity, "")
	t.Setenv(subagent.EnvSubagentConfig, "")
}

// stubGit replaces the git seam for one test and restores it afterwards.
func stubGit(t *testing.T, stdout string, ok bool) {
	t.Helper()
	previous := runGit
	t.Cleanup(func() { runGit = previous })
	runGit = func(...string) (string, bool) { return stdout, ok }
}

func TestDiscoverRepoPrecedence(t *testing.T) {
	isolateEnvironment(t)

	flagDir := t.TempDir()
	envDir := t.TempDir()
	gitDir := t.TempDir()
	cwdDir := t.TempDir()

	t.Run("flag beats everything", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(repoEnv, envDir)
		stubGit(t, gitDir+"\n", true)
		requireSamePath(t, discoverRepoOrFail(t, flagDir), flagDir)
	})

	t.Run("environment beats the git toplevel", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(repoEnv, envDir)
		stubGit(t, gitDir+"\n", true)
		requireSamePath(t, discoverRepoOrFail(t, ""), envDir)
	})

	t.Run("git toplevel beats the working directory", func(t *testing.T) {
		isolateEnvironment(t)
		t.Chdir(cwdDir)
		// Trailing newline included on purpose: `git rev-parse` writes one,
		// and it is stripped before resolving.
		stubGit(t, gitDir+"\n", true)
		requireSamePath(t, discoverRepoOrFail(t, ""), gitDir)
	})

	t.Run("working directory when git says nothing", func(t *testing.T) {
		isolateEnvironment(t)
		t.Chdir(cwdDir)
		stubGit(t, "", false)
		requireSamePath(t, discoverRepoOrFail(t, ""), cwdDir)
	})

	t.Run("working directory when git succeeds but prints nothing", func(t *testing.T) {
		isolateEnvironment(t)
		t.Chdir(cwdDir)
		// `result.ok and result.stdout.strip()` — an exit status of 0 with
		// blank output is NOT a toplevel.
		stubGit(t, "  \n", true)
		requireSamePath(t, discoverRepoOrFail(t, ""), cwdDir)
	})
}

// TestDiscoverRepoResolvesSymlinks pins the one property that would otherwise
// be invisible until the config golden failed: repo_root is PRINTED, and
// the repo root must be the symlink-resolved path, so a checkout reached
// through a link must come back as its target.
func TestDiscoverRepoResolvesSymlinks(t *testing.T) {
	isolateEnvironment(t)
	stubGit(t, "", false)

	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link-to-repo")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("could not create the symlink under test: %v", err)
	}

	got := discoverRepoOrFail(t, link)
	if got == link {
		t.Fatalf("discoverRepo(%q) returned the link itself; the target must be resolved", link)
	}
	requireSamePath(t, got, target)
}

// TestDiscoverStateDirRefusesADanglingSymlink pins that a --state-dir naming a
// symlink whose target is missing is refused rather than followed or silently
// accepted as the link's own name.
func TestDiscoverStateDirRefusesADanglingSymlink(t *testing.T) {
	isolateEnvironment(t)
	link := filepath.Join(t.TempDir(), "dangling")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), link); err != nil {
		t.Fatalf("could not create the symlink under test: %v", err)
	}

	got, ok, err := discoverStateDir(link)
	if !errors.Is(err, fspath.ErrDanglingSymlink) {
		t.Fatalf("discoverStateDir(%q) = (%q, %v, %v), want an error wrapping ErrDanglingSymlink",
			link, got, ok, err)
	}
}

// TestDiscoverTildeExpansionDiffersBetweenFlagsAndEnvironment pins BOTH
// halves of an asymmetry that is deliberate and would otherwise be invisible.
//
// discoverRepo expands a leading "~" for the FLAG but NOT for the
// environment variable, while discoverStateDir — the function written to the
// same shape immediately below it — expands on BOTH of its branches. It looks
// unintentional and is kept anyway, so it needs tests in both directions:
// without them, the tidying a future reader would obviously make (expanding the env branch) passes, and
// so does the opposite slip (dropping the state-dir expansion).
//
// Nothing else will ever catch either: the config goldens do not exercise
// the repo or state-dir environment variables, and PR 6's wrapper exports
// $LOTAN_REPO into a pane — so what it means
// has to stay fixed, with only this file watching.
func TestDiscoverTildeExpansionDiffersBetweenFlagsAndEnvironment(t *testing.T) {
	t.Run("--repo expands a leading tilde", func(t *testing.T) {
		isolateEnvironment(t)
		stubGit(t, "", false)
		home := t.TempDir()
		t.Setenv("HOME", home)
		checkout := filepath.Join(home, "checkout")
		if err := os.MkdirAll(checkout, 0o755); err != nil {
			t.Fatalf("could not create %s: %v", checkout, err)
		}
		requireSamePath(t, discoverRepoOrFail(t, "~/checkout"), checkout)
	})

	t.Run("$LOTAN_REPO does NOT expand a leading tilde", func(t *testing.T) {
		isolateEnvironment(t)
		stubGit(t, "", false)
		home := t.TempDir()
		t.Setenv("HOME", home)
		// The tilde stays a literal directory name, so the value names
		// "<cwd>/~/checkout" — a path that almost certainly does not exist,
		// which is exactly what makes this a bug-shaped behaviour worth
		// pinning rather than a feature.
		t.Chdir(t.TempDir())
		t.Setenv(repoEnv, "~/checkout")

		got := discoverRepoOrFail(t, "")
		if !strings.Contains(got, "/~/checkout") {
			t.Fatalf("$%s = %q resolved to %q; the tilde must survive as a literal path component",
				repoEnv, "~/checkout", got)
		}
		if strings.HasPrefix(got, home) {
			t.Fatalf("$%s was expanded to the home directory (%q); cli.discover_repo does not expand it",
				repoEnv, got)
		}
	})

	t.Run("$LOTAN_STATE_DIR DOES expand a leading tilde", func(t *testing.T) {
		isolateEnvironment(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		state := filepath.Join(home, "state")
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatalf("could not create %s: %v", state, err)
		}
		t.Setenv(config.StateDirEnv, "~/state")

		got, ok, err := discoverStateDir("")
		if err != nil || !ok {
			t.Fatalf("discoverStateDir(\"\") = %q, %v, %v; want an ok override", got, ok, err)
		}
		requireSamePath(t, got, state)
	})
}

func TestDiscoverStateDir(t *testing.T) {
	flagDir := t.TempDir()
	envDir := t.TempDir()

	t.Run("flag beats the environment", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(config.StateDirEnv, envDir)
		got, ok, err := discoverStateDir(flagDir)
		if err != nil || !ok {
			t.Fatalf("discoverStateDir(%q) = %q, %v, %v; want an ok override", flagDir, got, ok, err)
		}
		requireSamePath(t, got, flagDir)
	})

	t.Run("environment when there is no flag", func(t *testing.T) {
		isolateEnvironment(t)
		t.Setenv(config.StateDirEnv, envDir)
		got, ok, err := discoverStateDir("")
		if err != nil || !ok {
			t.Fatalf("discoverStateDir(\"\") = %q, %v, %v; want an ok override", got, ok, err)
		}
		requireSamePath(t, got, envDir)
	})

	t.Run("neither means take the config layers", func(t *testing.T) {
		isolateEnvironment(t)
		got, ok, err := discoverStateDir("")
		if err != nil {
			t.Fatalf("discoverStateDir(\"\") errored: %v", err)
		}
		if ok || got != "" {
			t.Fatalf("discoverStateDir(\"\") = %q, %v; want \"\", false", got, ok)
		}
	})
}

// TestBuildConfigStateDirOverride proves --state-dir changes Config.StateDir
// and NOTHING else: every other field, including the derived defaults, must
// be what the layers produced.
func TestBuildConfigStateDirOverride(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)

	base, err := buildConfig(options{repo: repo})
	if err != nil {
		t.Fatalf("buildConfig without an override: %v", err)
	}
	override := t.TempDir()
	got, err := buildConfig(options{repo: repo, stateDir: override})
	if err != nil {
		t.Fatalf("buildConfig with --state-dir: %v", err)
	}

	if got.StateDir == base.StateDir {
		t.Fatalf("--state-dir did not change StateDir (still %q)", got.StateDir)
	}
	requireSamePath(t, got.StateDir, override)

	// Everything else must be untouched: prove it by putting the expected
	// StateDir back and comparing the whole struct.
	got.StateDir = base.StateDir
	if !reflect.DeepEqual(got, base) {
		t.Fatalf("--state-dir changed more than StateDir:\n with = %+v\n without = %+v", got, base)
	}
}

// TestRunConfigEmptyCollectionsAreNotNull is the nil-slice guard. A nil Go
// slice marshals to `null` where `[]` is wanted, and a nil map to `null`
// where `{}` is wanted; both would corrupt the printed document on a DEFAULT
// configuration, which is the one every reader looks at first.
func TestRunConfigEmptyCollectionsAreNotNull(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)

	text := string(runConfigOrFail(t, options{repo: repo}))
	for _, want := range []string{
		`"command": []`,
		`"env": {}`,
		`"tokens_command": []`,
		`"copy_paths": []`,
		`"setup_commands": []`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("payload does not contain %s — an empty collection rendered as null?\n%s", want, text)
		}
	}
	// max_drain_priority is the one nullable key: null means "unset", and an
	// unset policy must not read as priority 0.
	if strings.Contains(strings.ReplaceAll(text, `"max_drain_priority": null`, ""), "null") {
		t.Errorf("payload contains `null`; no collection in this payload may ever be null:\n%s", text)
	}
}
