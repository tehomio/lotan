package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// The home-layout walk refuses a home directory that group or others can write, and t.TempDir
// creates directories 0777 before the umask. Pin the umask for this test binary so a fixture HOME
// made with t.TempDir comes out 0755 on a development machine (umask 002) exactly as in CI
// (umask 022); the tests that need a hostile mode chmod it explicitly.
func init() { syscall.Umask(0o022) }

// fitHome is a fresh directory fit to be a HOME: t.TempDir is 0777 before the umask, and the
// private-path walk refuses a home that others can write.
func fitHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

// homeGitRepo is a real Git repository in a fresh directory, with a private HOME in force for the
// rest of the test. Git's repository-selection variables are cleared so a hook environment cannot
// redirect the fixture.
func homeGitRepo(t *testing.T) (repo, home string) {
	t.Helper()
	isolateEnvironment(t)
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	home = fitHome(t)
	t.Setenv("HOME", home)
	repo = t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return repo, home
}

func homeLayoutOf(t *testing.T, repo string) config.Layout {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func writeHomeLocal(t *testing.T, layout config.Layout, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(layout.LocalConfigPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.LocalConfigPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (lstat err = %v), want it absent", path, err)
	}
}

func requireDirMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != want {
		t.Fatalf("%s: %v %v, want a directory of mode %04o", path, info, err, want)
	}
}

func TestHomeConfigDefaultStateIsPreparedPrivatelyOnlyByTheRuntimePath(t *testing.T) {
	repo, home := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)

	// The shared read-only resolver (and so config/diagnostic inspection) creates nothing.
	cfg, err := resolveConfig(options{repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != layout.DefaultStateDir {
		t.Fatalf("StateDir = %s, want the layout default %s", cfg.StateDir, layout.DefaultStateDir)
	}
	requireAbsent(t, filepath.Join(home, ".lotan"))

	// The runtime path prepares the default state directory, owner-only at every level.
	cfg, err = buildConfig(options{repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(home, ".lotan"), filepath.Join(home, ".lotan", "repos"), layout.RepoDir, cfg.StateDir,
	} {
		requireDirMode(t, dir, 0o700)
	}
	// Nothing is created beside the checkout.
	requireAbsent(t, filepath.Join(repo, ".scheduler"))
}

func TestHomeConfigExplicitStateKeepsItsPathAndIsNotPrepared(t *testing.T) {
	repo, home := homeGitRepo(t)
	flagDir := filepath.Join(t.TempDir(), "from-flag")
	envDir := filepath.Join(t.TempDir(), "from-env")
	t.Setenv(config.StateDirEnv, envDir)

	for name, tc := range map[string]struct {
		opts options
		want string
	}{
		"flag over env": {options{repo: repo, stateDir: flagDir}, flagDir},
		"env":           {options{repo: repo}, envDir},
	} {
		cfg, err := buildConfig(tc.opts)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.StateDir != tc.want {
			t.Errorf("%s: StateDir = %s, want %s", name, cfg.StateDir, tc.want)
		}
		requireAbsent(t, tc.want) // the current create-on-use behavior is kept: not created here
	}
	// The default was not prepared either (~/.lotan itself now holds the repository registry).
	requireAbsent(t, homeLayoutOf(t, repo).DefaultStateDir)

	// Precedence below the flag and env: the home layer's state_dir beats the default; a relative
	// value anchors at the repository root.
	t.Setenv(config.StateDirEnv, "")
	layout := homeLayoutOf(t, repo)
	writeHomeLocal(t, layout, "state_dir = \"var/state\"\n")
	cfg, err := buildConfig(options{repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(layout.RepoRoot, "var", "state"); cfg.StateDir != want {
		t.Fatalf("TOML state_dir = %s, want %s", cfg.StateDir, want)
	}
	requireAbsent(t, filepath.Join(home, ".lotan", "repos", layout.RepoKey, "state"))
}

func TestHomeConfigLegacyStateBlocksEveryNormalPathEvenWithAnExplicitStateDir(t *testing.T) {
	repo, home := homeGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".scheduler", "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".scheduler", "config.toml"), []byte("[worker]\ncommand = [\"legacy-sentinel\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	explicit := filepath.Join(t.TempDir(), "elsewhere")
	for name, opts := range map[string]options{
		"default state":        {repo: repo},
		"explicit state dir":   {repo: repo, stateDir: explicit},
		"explicit config file": {repo: repo, stateDir: explicit, config: filepath.Join(t.TempDir(), "c.toml")},
	} {
		for _, build := range []func(options) (config.Config, error){buildConfig, resolveConfig} {
			_, err := build(opts)
			if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "lotan init --migrate-state") {
				t.Errorf("%s: err = %v, want the config error directing to init --migrate-state", name, err)
			}
			if err != nil && strings.Contains(err.Error(), "legacy-sentinel") {
				t.Errorf("%s: refusal echoes legacy content", name)
			}
		}
	}
	requireAbsent(t, explicit)
	requireAbsent(t, filepath.Join(home, ".lotan"))
}

func TestHomeConfigUnsafeHomeLayerFailsTheRuntimePathWithoutCreatingState(t *testing.T) {
	repo, _ := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	writeHomeLocal(t, layout, "[zellij]\nmax_panes = 2\n")
	if err := os.Chmod(layout.LocalConfigPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildConfig(options{repo: repo}); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("err = %v, want a config error", err)
	}
	requireAbsent(t, layout.DefaultStateDir)
}

// runConfigPathsJSON runs `config --paths` and decodes its document loosely, so a key that
// should not exist or a value that should not be dumped is caught.
func runConfigPathsJSON(t *testing.T, repo string) (map[string]any, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run([]string{"--repo", repo, "config", "--paths"}, &out, &errb)
	if code != exitOK {
		t.Fatalf("`config --paths` exited %d, stderr %q", code, errb.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode %q: %v", out.String(), err)
	}
	return doc, out.String(), errb.String()
}

func TestHomeConfigPathsPrintsOnlyPathsAndTouchesNothing(t *testing.T) {
	repo, home := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	// A local layer full of values that must never be dumped, and a malformed usage-writer file
	// the diagnostic must not read.
	writeHomeLocal(t, layout, "[worker]\ncommand = [\"paths-sentinel-command\"]\n"+
		"[telemetry]\notlp_endpoint = \"https://otlp.sentinel.test/otlp\"\nvault_address = \"https://v.sentinel.test\"\n"+
		"vault_secret = \"kv/sentinel\"\nvault_field = \"f\"\n")
	if err := os.WriteFile(layout.UsageWriterPath, []byte("not a key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(layout.UsageWriterPath, 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshotHome(t, home)

	doc, raw, stderr := runConfigPathsJSON(t, repo)
	if stderr != "" {
		t.Errorf("stderr = %q", stderr)
	}
	wantKeys := []string{"core_root", "default_state_dir", "effective_state_dir", "formulas_dir",
		"local_config", "owner_repo_key", "pending_migration", "rendered_root",
		"repo_key", "repo_layer_dir", "repo_root", "scope", "usage_snapshot", "usage_writer", "user_layer_dir"}
	var gotKeys []string
	for k := range doc {
		gotKeys = append(gotKeys, k)
	}
	sort.Strings(gotKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("keys = %v, want %v", gotKeys, wantKeys)
	}
	want := map[string]any{
		"repo_root": layout.RepoRoot, "repo_key": layout.RepoKey, "owner_repo_key": layout.OwnerRepoKey,
		"scope": "consumer", "core_root": layout.UserCoreRoot, "formulas_dir": layout.FormulasDir,
		"rendered_root":  filepath.Join(layout.RepoDir, config.RenderedDirName),
		"user_layer_dir": layout.UserLayerDir, "repo_layer_dir": layout.RepoLayerDir,
		"local_config":      layout.LocalConfigPath,
		"default_state_dir": layout.DefaultStateDir, "effective_state_dir": layout.DefaultStateDir,
		"usage_snapshot": layout.UsageSnapshotPath, "usage_writer": layout.UsageWriterPath,
		"pending_migration": false,
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("document = %v, want %v", doc, want)
	}
	for _, leak := range []string{"paths-sentinel-command", "sentinel.test", "kv/sentinel", "not a key"} {
		if strings.Contains(raw, leak) {
			t.Errorf("the diagnostic dumped %q: %s", leak, raw)
		}
	}
	if after := snapshotHome(t, home); !reflect.DeepEqual(after, before) {
		t.Fatalf("`config --paths` changed the home tree:\nbefore=%v\nafter=%v", before, after)
	}
	requireAbsent(t, layout.DefaultStateDir)

	// The effective directory follows the same overrides as every other command.
	override := filepath.Join(t.TempDir(), "x")
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", repo, "--state-dir", override, "config", "--paths"}, &out, &errb); code != exitOK {
		t.Fatalf("exit %d %q", code, errb.String())
	}
	var withOverride map[string]any
	if err := json.Unmarshal(out.Bytes(), &withOverride); err != nil {
		t.Fatal(err)
	}
	if withOverride["effective_state_dir"] != override || withOverride["default_state_dir"] != layout.DefaultStateDir {
		t.Fatalf("with --state-dir: %v", withOverride)
	}
}

func TestHomeConfigPathsReportsAPendingMigrationInsteadOfGuessing(t *testing.T) {
	repo, _ := homeGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, ".scheduler"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".scheduler", "loop.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _, _ := runConfigPathsJSON(t, repo)
	if doc["pending_migration"] != true {
		t.Errorf("pending_migration = %v, want true", doc["pending_migration"])
	}
	if v, present := doc["effective_state_dir"]; !present || v != nil {
		t.Errorf("effective_state_dir = %v (present %v), want an explicit null", v, present)
	}
	layout := homeLayoutOf(t, repo)
	if doc["local_config"] != layout.LocalConfigPath {
		t.Errorf("local_config = %v, want where the migrated layer will live", doc["local_config"])
	}
}

func TestHomeConfigPathsRefusesWhatTheNormalPathRefuses(t *testing.T) {
	repo, _ := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	writeHomeLocal(t, layout, "[zellij]\nmax_panes = 2\n")
	if err := os.Chmod(layout.LocalConfigPath, 0o666); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", repo, "config", "--paths"}, &out, &errb); code != exitError {
		t.Fatalf("exit = %d, want %d for an unsafe home layer; stdout %q", code, exitError, out.String())
	}
}

func TestHomeConfigPlainConfigStillEmitsTheSameShapeAndCreatesNothing(t *testing.T) {
	repo, home := homeGitRepo(t)
	var out, errb bytes.Buffer
	if code := run([]string{"--repo", repo, "--json", "config"}, &out, &errb); code != exitOK {
		t.Fatalf("exit %d %q", code, errb.String())
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"repo_root", "state_dir", "poll_interval_seconds", "worker", "telemetry", "registrations"} {
		if _, ok := doc[key]; !ok {
			t.Errorf("`config` lost the key %q", key)
		}
	}
	if _, ok := doc["repo_key"]; ok {
		t.Error("`config` grew the --paths keys")
	}
	requireAbsent(t, filepath.Join(home, ".lotan"))
}

// snapshotHome lists every entry under home with its mode, for before/after comparison.
func snapshotHome(t *testing.T, home string) []string {
	t.Helper()
	var entries []string
	err := filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		entries = append(entries, path+" "+info.Mode().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// ── review-gate round 1 ────────────────────────────────────────────────

// The paths-only diagnostic's errors carry no configuration value: a layer that fails validation
// by quoting its offending value (update.channel here) is reported without it.
func TestHomeConfigPathsErrorsCarryNoConfigValues(t *testing.T) {
	repo, _ := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	const secret = "SECRET-CHANNEL-VALUE-7f3a"
	writeHomeLocal(t, layout, "[update]\nchannel = \""+secret+"\"\n")

	var out, errb bytes.Buffer
	code := run([]string{"--repo", repo, "config", "--paths"}, &out, &errb)
	if code != exitError {
		t.Fatalf("exit = %d, want %d; stdout %q stderr %q", code, exitError, out.String(), errb.String())
	}
	if strings.Contains(out.String()+errb.String(), secret) {
		t.Fatalf("`config --paths` leaked a configuration value:\nstdout %q\nstderr %q", out.String(), errb.String())
	}
	if errb.Len() == 0 {
		t.Error("the failure said nothing")
	}
	// Control: the ordinary diagnostic is the place that shows it, so the value-free line is a
	// deliberate reduction rather than the loader having stopped quoting.
	var out2, err2 bytes.Buffer
	if code := run([]string{"--repo", repo, "config"}, &out2, &err2); code != exitError || !strings.Contains(err2.String(), secret) {
		t.Fatalf("control: `config` exit %d stderr %q, want the refusal that quotes the value", code, err2.String())
	}
	// Trust failures (path and reason only) still pass through with their reason.
	writeHomeLocal(t, layout, "[zellij]\nmax_panes = 2\n")
	if err := os.Chmod(layout.LocalConfigPath, 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"--repo", repo, "config", "--paths"}, &out, &errb); code != exitError || !strings.Contains(errb.String(), layout.LocalConfigPath) {
		t.Fatalf("trust failure: exit %d stderr %q, want the path and reason", code, errb.String())
	}
}

// Implicit repository discovery asks git under the scrubbed environment, and falls back to the
// working directory only on a definitive "not a repository".
func TestHomeConfigDiscoveryIgnoresInheritedGitOverrides(t *testing.T) {
	repo, _ := homeGitRepo(t)
	other := t.TempDir()
	if out, err := exec.Command("git", "-C", other, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	got, err := discoverRepo("")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(repo)
	if got != want {
		t.Fatalf("discoverRepo = %s, want %s: an inherited GIT_DIR chose the checkout", got, want)
	}
	// A subdirectory discovers the top, not itself.
	sub := filepath.Join(repo, "x", "y")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if got, err := discoverRepo(""); err != nil || got != want {
		t.Fatalf("discoverRepo from a subdirectory = %s, %v, want %s", got, err, want)
	}
}

func TestHomeConfigDiscoveryFailsClosedOnAmbiguousGit(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", fitHome(t))

	// Definitive miss: the working directory is the root.
	plain := t.TempDir()
	t.Chdir(plain)
	want, _ := filepath.EvalSymlinks(plain)
	if got, err := discoverRepo(""); err != nil || got != want {
		t.Fatalf("plain directory: discoverRepo = %s, %v, want %s", got, err, want)
	}

	// Ambiguous: broken Git metadata is not "not a repository".
	for name, arrange := range map[string]func(dir string){
		"gitfile to a missing directory": func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(dir, "nope")+"\n"), 0o644)
		},
		"empty .git directory": func(dir string) { _ = os.Mkdir(filepath.Join(dir, ".git"), 0o755) },
	} {
		dir := t.TempDir()
		arrange(dir)
		t.Chdir(dir)
		if got, err := discoverRepo(""); err == nil {
			t.Errorf("%s: discoverRepo = %s, want a refusal rather than the working directory", name, got)
		}
	}

	// A git that fails some other way, or hangs past the timeout, is a refusal too.
	t.Chdir(plain)
	for name, script := range map[string]string{
		"other failure": "echo boom >&2; exit 1",
		"killed":        "kill -9 $$",
		"hang":          "exec sleep 5",
	} {
		fake := t.TempDir()
		if err := os.WriteFile(filepath.Join(fake, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
		previous := gitTimeout
		gitTimeout = 300 * time.Millisecond
		got, err := discoverRepo("")
		gitTimeout = previous
		if err == nil {
			t.Errorf("%s: discoverRepo = %s, want a refusal rather than the working directory", name, got)
		}
	}
}

// confinedWorkerEnv is a worker pane's view under an OS sandbox: HOME's user-global and
// home-local config layers exist but cannot be opened, and the pane's environment names both the
// repository and the state directory.
func confinedWorkerEnv(t *testing.T) (opts options, stateDir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes, so a 0000 layer is still readable")
	}
	repo, _ := homeGitRepo(t)
	layout := homeLayoutOf(t, repo)
	writeHomeLocal(t, layout, "[zellij]\nmax_panes = 2\n")
	if err := os.WriteFile(layout.UserConfigPath, []byte("[zellij]\nmax_panes = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{layout.LocalConfigPath, layout.UserConfigPath} {
		if err := os.Chmod(path, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	}
	stateDir = filepath.Join(t.TempDir(), "state")
	t.Setenv(repoEnv, repo)
	t.Setenv(config.StateDirEnv, stateDir)
	return options{}, stateDir
}

func TestWorkerClientConfigToleratesUnreadableHomeLayers(t *testing.T) {
	opts, stateDir := confinedWorkerEnv(t)
	if _, err := buildConfig(opts); err == nil {
		t.Fatal("buildConfig accepted an unreadable home layer; the control case must refuse")
	}
	cfg, err := buildWorkerClientConfig(opts)
	if err != nil {
		t.Fatalf("buildWorkerClientConfig: %v", err)
	}
	want, err := fspath.ResolvePrefix(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != want {
		t.Fatalf("StateDir = %q, want %q", cfg.StateDir, want)
	}
}

func TestWorkerClientConfigKeepsBuildConfigWhenNotFullySupplied(t *testing.T) {
	opts, _ := confinedWorkerEnv(t)
	t.Run("no state dir", func(t *testing.T) {
		t.Setenv(config.StateDirEnv, "")
		if _, err := buildWorkerClientConfig(opts); err == nil {
			t.Fatal("an unreadable home layer was tolerated without a supplied state dir")
		}
	})
	t.Run("explicit config", func(t *testing.T) {
		extra := filepath.Join(t.TempDir(), "extra.toml")
		if err := os.WriteFile(extra, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := buildWorkerClientConfig(options{config: extra}); err == nil {
			t.Fatal("an unreadable home layer was tolerated beside --config")
		}
	})
}

func TestWorkerClientSubcommandsSucceedWithUnreadableHomeLayers(t *testing.T) {
	opts, stateDir := confinedWorkerEnv(t)
	t.Setenv("LOTAN_RUN", "bead-9")
	// A sibling run directory the sandbox would hide must not matter to `molecule`.
	hidden := filepath.Join(stateDir, "runs", "hidden-run")
	if err := os.MkdirAll(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hidden, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) })
	runsDir := filepath.Dir(hidden)
	if err := os.Chmod(runsDir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runsDir, 0o700) })

	cases := []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		argv []string
	}{
		{"report", runReportSubcommand, []string{"--phase", "build"}},
		{"pr", runPRSubcommand, []string{"--number", "7"}},
		{"done", runDoneSubcommand, []string{"--number", "8"}},
		{"blocked", runBlockedSubcommand, []string{"--by", "other"}},
		{"exhausted", runExhaustedSubcommand, []string{"--reason", "rounds"}},
		{"ask", runAskSubcommand, []string{"--question", "ship it?", "--no-wait"}},
		{"molecule declare", runMoleculeSubcommand, []string{"--root", "root", "--bead", "one", "--run", "_scheduler"}},
		{"molecule list", runMoleculeSubcommand, []string{"--list"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", got, stdout.String(), stderr.String())
			}
		})
	}
}

// TestRepoFlagResolvesRegisteredTargets pins --repo's registry resolution:
// alias, owner/repo and unique basename name the registered checkout from
// anywhere, an ambiguous basename fails closed naming every match, and a
// runtime command registers the repository it ran in.
func TestRepoFlagResolvesRegisteredTargets(t *testing.T) {
	daemonHome(t)
	parent := t.TempDir()
	lotan := gitRepoAt(t, parent, "lotan", "git@github.com:acme/lotan.git")
	appA := gitRepoAt(t, parent+"/a", "app", "")
	appB := gitRepoAt(t, parent+"/b", "app", "")
	mustRun(t, "repo", "register", lotan, "--alias", "lot")
	for _, r := range []string{appA, appB} {
		if _, err := buildConfig(options{repo: r}); err != nil { // runtime access registers
			t.Fatal(err)
		}
	}

	for _, target := range []string{"lot"} {
		doc := decodeJSON[struct {
			RepoRoot string `json:"repo_root"`
		}](t, mustRun(t, "--repo", target, "--json", "config"))
		if doc.RepoRoot != lotan {
			t.Errorf("--repo %s resolved %s, want %s", target, doc.RepoRoot, lotan)
		}
	}

	code, _, errOut := runCapture(t, "--repo", "app", "--json", "config")
	if code != exitError || !strings.Contains(errOut, appA) || !strings.Contains(errOut, appB) {
		t.Fatalf("--repo app = %d (stderr %q), want 2 naming %s and %s", code, errOut, appA, appB)
	}
	if code, _, errOut := runCapture(t, "--repo", "nowhere", "--json", "config"); code != exitError || !strings.Contains(errOut, "nowhere") {
		t.Fatalf("--repo nowhere = %d (stderr %q), want 2 naming it", code, errOut)
	}
}
