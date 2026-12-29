package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

// suiteHome is the HOME every test in this package starts with: a throwaway
// directory, so no test can read or write the developer's (or CI's) real
// ~/.lotan through the home layout. newRepo hands each test its own fresh
// HOME on top of it.
var suiteHome string

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "shachar-config-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	suiteHome = home
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// ── helpers ────────────────────────────────────────────────────────────

// git runs git in dir with identity pinned, failing the test on error, and
// returns its stdout.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.test",
		"-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newCommittedRepo is newGitRepo with one commit, so linked worktrees exist.
func newCommittedRepo(t *testing.T) string {
	t.Helper()
	root := newGitRepo(t)
	git(t, root, "commit", "-q", "--allow-empty", "-m", "init")
	return root
}

func canonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", path, err)
	}
	return resolved
}

func mustLayout(t *testing.T, root string) Layout {
	t.Helper()
	layout, err := ResolveLayout(root)
	if err != nil {
		t.Fatalf("ResolveLayout(%s): %v", root, err)
	}
	return layout
}

func hexSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func requireConfigError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want a config error, got nil")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("error is not a config error: %v", err)
	}
}

// ── identity ───────────────────────────────────────────────────────────

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestHomeLayoutSharesOneIdentityAcrossWorktreesRoutesAndSubdirectories(t *testing.T) {
	primary := newCommittedRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
	route := filepath.Join(t.TempDir(), "route")
	if err := os.Symlink(primary, route); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(primary, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	want := mustLayout(t, primary)
	if want.GitCommonDir != canonicalPath(t, filepath.Join(primary, ".git")) {
		t.Fatalf("GitCommonDir = %s, want the primary's .git", want.GitCommonDir)
	}
	if want.RepoKey != hexSHA256(want.GitCommonDir) {
		t.Fatalf("RepoKey = %s, want the SHA-256 of the canonical common dir", want.RepoKey)
	}
	for name, root := range map[string]string{"linked worktree": linked, "symlinked route": route, "subdirectory": sub} {
		got := mustLayout(t, root)
		if got.GitCommonDir != want.GitCommonDir || got.RepoKey != want.RepoKey || got.RepoDir != want.RepoDir ||
			got.DefaultStateDir != want.DefaultStateDir || got.LocalConfigPath != want.LocalConfigPath {
			t.Errorf("%s: layout %+v does not share the primary's identity %+v", name, got, want)
		}
	}
	// The policy root is the caller's, never replaced by the primary worktree.
	if got := mustLayout(t, linked); got.RepoRoot != canonicalPath(t, linked) {
		t.Errorf("RepoRoot = %s, want the linked worktree %s", got.RepoRoot, canonicalPath(t, linked))
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#User-wide usage, lease, and pricing paths under `~/.lotan/`
func TestHomeLayoutPathShapeIsUnderTheCanonicalHome(t *testing.T) {
	repo := newCommittedRepo(t)
	realHome := t.TempDir()
	link := filepath.Join(t.TempDir(), "homelink")
	if err := os.Symlink(realHome, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)

	l := mustLayout(t, repo)
	app := filepath.Join(canonicalPath(t, realHome), ".lotan")
	for name, pair := range map[string][2]string{
		"HomeDir":           {l.HomeDir, canonicalPath(t, realHome)},
		"RepoDir":           {l.RepoDir, filepath.Join(app, "repos", l.RepoKey)},
		"LocalConfigPath":   {l.LocalConfigPath, filepath.Join(app, "repos", l.RepoKey, "config.toml")},
		"DefaultStateDir":   {l.DefaultStateDir, filepath.Join(app, "repos", l.RepoKey, "state")},
		"UsageSnapshotPath": {l.UsageSnapshotPath, filepath.Join(app, "usage.json")},
		"UsageLockPath":     {l.UsageLockPath, filepath.Join(app, "usage.lock")},
		"UsageWriterPath":   {l.UsageWriterPath, filepath.Join(app, "usage-writer")},
		"MigrationDir":      {l.MigrationDir, filepath.Join(app, "migrations")},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %s, want %s", name, pair[0], pair[1])
		}
	}
	if _, err := os.Lstat(filepath.Join(realHome, ".lotan")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ResolveLayout created ~/.lotan (lstat err = %v); it must be read-only", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestHomeLayoutAnIndependentCloneGetsItsOwnRepoDir(t *testing.T) {
	origin := newCommittedRepo(t)
	parent1, parent2 := t.TempDir(), t.TempDir()
	one, two := filepath.Join(parent1, "tevel"), filepath.Join(parent2, "tevel")
	git(t, parent1, "clone", "-q", origin, one)
	git(t, parent2, "clone", "-q", origin, two)

	a, b := mustLayout(t, one), mustLayout(t, two)
	if a.RepoKey == b.RepoKey || a.RepoDir == b.RepoDir || a.DefaultStateDir == b.DefaultStateDir {
		t.Fatalf("two clones with the same name and remote share %s", a.RepoDir)
	}
	// What they do share is the user-wide usage files.
	if a.UsageSnapshotPath != b.UsageSnapshotPath || a.UsageLockPath != b.UsageLockPath || a.UsageWriterPath != b.UsageWriterPath {
		t.Fatalf("usage paths differ between clones: %+v vs %+v", a, b)
	}
}

func TestHomeLayoutNonGitDirectoryUsesItsOwnNamespace(t *testing.T) {
	dir := newRepo(t)
	route := filepath.Join(t.TempDir(), "route")
	if err := os.Symlink(dir, route); err != nil {
		t.Fatal(err)
	}
	l := mustLayout(t, dir)
	if l.GitCommonDir != "" {
		t.Fatalf("GitCommonDir = %q for a non-Git directory", l.GitCommonDir)
	}
	canonical := canonicalPath(t, dir)
	if l.RepoKey != hexSHA256(canonical) {
		t.Errorf("RepoKey = %s, want the hash of the canonical directory %s", l.RepoKey, canonical)
	}
	if want := filepath.Join(l.HomeDir, ".lotan", "dirs", l.RepoKey); l.RepoDir != want {
		t.Errorf("RepoDir = %s, want %s", l.RepoDir, want)
	}
	if got := mustLayout(t, route); got.RepoKey != l.RepoKey {
		t.Errorf("a symlinked route got a different key %s, want %s", got.RepoKey, l.RepoKey)
	}
}

// Only git's definitive "not a git repository" answer may fall back to the
// non-Git namespace; every other git outcome is a refusal. A fake git on PATH
// stands in for each outcome.
func TestHomeLayoutProofOfNonGitIsSeparateFromGitErrors(t *testing.T) {
	dir := newRepo(t)
	t.Run("definitive not-a-repository falls back", func(t *testing.T) {
		stubGit(t, "echo 'fatal: not a git repository (or any of the parent directories): .git' >&2; exit 128")
		if l := mustLayout(t, dir); l.GitCommonDir != "" {
			t.Fatalf("GitCommonDir = %q, want the non-Git fallback", l.GitCommonDir)
		}
	})
	for _, tc := range []struct{ name, script string }{
		{"dubious ownership", "echo 'fatal: detected dubious ownership in repository' >&2; exit 128"},
		{"other failure", "echo boom >&2; exit 1"},
		{"killed", "kill -9 $$"},
		{"empty answer", "exit 0"},
		{"unterminated path", "printf 'false\\ntrue\\n/some/dir'; exit 0"},
		{"relative path", "printf 'false\\ntrue\\n.git\\n'; exit 0"},
		{"unknown booleans", "printf 'maybe\\ntrue\\n/x\\n'; exit 0"},
		{"missing directory", "printf 'false\\ntrue\\n/does/not/exist\\n'; exit 0"},
		{"bare repository", "printf 'true\\nfalse\\n/x\\n'; exit 0"},
		{"inside a git dir", "printf 'false\\nfalse\\n/x\\n'; exit 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubGit(t, tc.script)
			_, err := ResolveLayout(dir)
			requireConfigError(t, err)
		})
	}
	t.Run("git missing", func(t *testing.T) {
		previous := startupGit
		startupGit = ""
		t.Cleanup(func() { startupGit = previous })
		t.Setenv("PATH", t.TempDir())
		_, err := ResolveLayout(dir)
		requireConfigError(t, err)
		if !strings.Contains(err.Error(), "refusing to fall back") {
			t.Errorf("error does not say it refused the fallback: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		previous := layoutGitTimeout
		layoutGitTimeout = 150 * time.Millisecond
		t.Cleanup(func() { layoutGitTimeout = previous })
		stubGit(t, "exec sleep 5")
		started := time.Now()
		_, err := ResolveLayout(dir)
		requireConfigError(t, err)
		if time.Since(started) > 4*time.Second {
			t.Errorf("the bounded git call took %s", time.Since(started))
		}
	})
}

func TestHomeLayoutBareAndInsideGitDirFailClosed(t *testing.T) {
	requireGitForTrackedTests(t)
	isolateEnv(t)
	t.Setenv("HOME", privateTempHome(t))
	bare := t.TempDir()
	git(t, bare, "init", "-q", "--bare")
	_, err := ResolveLayout(bare)
	requireConfigError(t, err)

	repo := newCommittedRepo(t)
	_, err = ResolveLayout(filepath.Join(repo, ".git"))
	requireConfigError(t, err)
}

func TestHomeLayoutIgnoresInheritedGitSelection(t *testing.T) {
	a := newCommittedRepo(t)
	b := newCommittedRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(b, ".git"))
	t.Setenv("GIT_WORK_TREE", b)
	t.Setenv("GIT_COMMON_DIR", filepath.Join(b, ".git"))
	l := mustLayout(t, a)
	if want := canonicalPath(t, filepath.Join(a, ".git")); l.GitCommonDir != want {
		t.Fatalf("GitCommonDir = %s, want %s: an inherited GIT_DIR chose the repository", l.GitCommonDir, want)
	}
}

func TestHomeLayoutKeepsPathWhitespaceIntact(t *testing.T) {
	requireGitForTrackedTests(t)
	isolateEnv(t)
	t.Setenv("HOME", privateTempHome(t))
	for _, name := range []string{"trailing ", "with\nnewline", " leading"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), name)
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			git(t, root, "init", "-q")
			l := mustLayout(t, root)
			if want := canonicalPath(t, filepath.Join(root, ".git")); l.GitCommonDir != want {
				t.Fatalf("GitCommonDir = %q, want %q", l.GitCommonDir, want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account discovery configuration
func TestHomeLayoutRelocatingStateDoesNotMoveGlobalUsagePaths(t *testing.T) {
	a, b := newCommittedRepo(t), newCommittedRepo(t)
	before := mustLayout(t, a)
	t.Setenv("LOTAN_STATE_DIR", filepath.Join(t.TempDir(), "elsewhere"))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://otlp.example.test")
	t.Chdir(t.TempDir())
	after, other := mustLayout(t, a), mustLayout(t, b)
	for name, l := range map[string]Layout{"same repo, relocated": after, "another repo": other} {
		if l.UsageSnapshotPath != before.UsageSnapshotPath || l.UsageLockPath != before.UsageLockPath ||
			l.UsageWriterPath != before.UsageWriterPath || l.MigrationDir != before.MigrationDir {
			t.Errorf("%s: global usage paths moved: %+v vs %+v", name, l, before)
		}
	}
	if other.RepoDir == before.RepoDir {
		t.Error("two different repositories share a RepoDir")
	}
}

func TestHomeLayoutRefusesPrivatePathsOverlappingACheckout(t *testing.T) {
	t.Run("checkout at the home directory", func(t *testing.T) {
		repo := newCommittedRepo(t)
		t.Setenv("HOME", repo)
		_, err := ResolveLayout(repo)
		requireConfigError(t, err)
		if !strings.Contains(err.Error(), "overlaps") {
			t.Errorf("error does not name the overlap: %v", err)
		}
	})
	t.Run("home inside another registered worktree", func(t *testing.T) {
		primary := newCommittedRepo(t)
		linked := filepath.Join(t.TempDir(), "linked")
		git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
		t.Setenv("HOME", linked)
		_, err := ResolveLayout(primary)
		requireConfigError(t, err)
	})
	t.Run("checkout inside the private root", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		inside := filepath.Join(home, ".lotan", "work")
		if err := os.MkdirAll(inside, 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, inside, "init", "-q")
		_, err := ResolveLayout(inside)
		requireConfigError(t, err)
	})
}

func TestHomeLayoutRequiresAnAbsoluteUsableHome(t *testing.T) {
	repo := newCommittedRepo(t)
	for name, home := range map[string]string{
		"relative":    "relative/home",
		"nonexistent": filepath.Join(t.TempDir(), "gone"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", home)
			_, err := ResolveLayout(repo)
			requireConfigError(t, err)
		})
	}
	t.Run("a regular file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", file)
		_, err := ResolveLayout(repo)
		requireConfigError(t, err)
	})
}

// ── usage-writer record ────────────────────────────────────────────────

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#User-wide usage, lease, and pricing paths under `~/.lotan/`
func TestHomeUsageWriterDoesNotCreateOrReadAnythingMerelyResolving(t *testing.T) {
	repo := newCommittedRepo(t)
	home := os.Getenv("HOME")
	l := mustLayout(t, repo)
	if _, err := os.Lstat(filepath.Join(home, ".lotan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resolving the layout created ~/.lotan (err = %v)", err)
	}
	// ResolveLayout and Load never read the usage-writer record: a malformed
	// one does not make either fail.
	if err := os.MkdirAll(filepath.Dir(l.UsageWriterPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.UsageWriterPath, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLayout(repo); err != nil {
		t.Errorf("ResolveLayout read the usage-writer record: %v", err)
	}
	if _, err := Load(repo, ""); err != nil {
		t.Errorf("Load read the usage-writer record: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#User-wide usage, lease, and pricing paths under `~/.lotan/`
func TestHomeUsageWriterTwoWorktreesShareTheUsagePaths(t *testing.T) {
	primary := newCommittedRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
	a, b := mustLayout(t, primary), mustLayout(t, linked)
	if a.RepoKey != b.RepoKey {
		t.Fatalf("worktrees disagree on the repository key: %s vs %s", a.RepoKey, b.RepoKey)
	}
	if a.UsageSnapshotPath != b.UsageSnapshotPath || a.UsageLockPath != b.UsageLockPath ||
		a.UsageWriterPath != b.UsageWriterPath {
		t.Fatalf("worktrees disagree on the usage paths: %+v vs %+v", a, b)
	}
}

// ── layering ───────────────────────────────────────────────────────────

// layerFixture is a repository with a committed policy and every other layer
// location prepared.
type layerFixture struct {
	repo, env, explicit string
}

func newLayerFixture(t *testing.T) layerFixture {
	t.Helper()
	repo := newCommittedRepo(t)
	dir := t.TempDir()
	return layerFixture{repo: repo, env: filepath.Join(dir, "env.toml"), explicit: filepath.Join(dir, "explicit.toml")}
}

func (f layerFixture) put(t *testing.T, layer, body string) {
	t.Helper()
	switch layer {
	case "policy":
		write(t, f.repo, NeutralConfigRelPath, body)
	case "home":
		writeHomeLayer(t, f.repo, body)
	case "env":
		write(t, filepath.Dir(f.env), filepath.Base(f.env), body)
		t.Setenv(ConfigPathEnv, f.env)
	case "explicit":
		write(t, filepath.Dir(f.explicit), filepath.Base(f.explicit), body)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestHomeConfigLayersApplyInPrecedenceOrder(t *testing.T) {
	f := newLayerFixture(t)
	steps := []struct {
		layer string
		panes int
	}{{"policy", 1}, {"home", 2}, {"env", 3}, {"explicit", 4}}

	cfg, err := Load(f.repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Zellij.TitleMaxLength != DefaultZellij().TitleMaxLength {
		t.Fatalf("built-in default title_max_length = %d", cfg.Zellij.TitleMaxLength)
	}
	explicit := ""
	for _, step := range steps {
		f.put(t, step.layer, fmt.Sprintf("[zellij]\ntitle_max_length = %d\n", step.panes))
		if step.layer == "explicit" {
			explicit = f.explicit
		}
		cfg, err := Load(f.repo, explicit)
		if err != nil {
			t.Fatalf("after %s: %v", step.layer, err)
		}
		if cfg.Zellij.TitleMaxLength != step.panes {
			t.Fatalf("after adding the %s layer title_max_length = %d, want %d", step.layer, cfg.Zellij.TitleMaxLength, step.panes)
		}
	}
	// Each layer contributes only what it sets: the policy's slave suffix
	// survives a higher layer that sets something else.
	f.put(t, "policy", "[zellij]\nslaves_tab_suffix = \"-s\"\ntitle_max_length = 1\n")
	cfg, err = Load(f.repo, explicit)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Zellij.SlavesTabSuffix != "-s" || cfg.Zellij.TitleMaxLength != 4 {
		t.Fatalf("merge = suffix %q panes %d, want the policy's suffix under the explicit panes", cfg.Zellij.SlavesTabSuffix, cfg.Zellij.TitleMaxLength)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestHomeConfigDefaultStateDirIsTheLayoutsAndKeysAnchorAtTheRepoRoot(t *testing.T) {
	f := newLayerFixture(t)
	layout := mustLayout(t, f.repo)
	cfg, err := Load(f.repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StateDir != layout.DefaultStateDir || cfg.RepoRoot != f.repo {
		t.Fatalf("StateDir = %q RepoRoot = %q, want %q and the root as given", cfg.StateDir, cfg.RepoRoot, layout.DefaultStateDir)
	}
	// A relative state_dir in the home layer anchors at the selected root, not
	// at the config file's own directory.
	f.put(t, "home", "state_dir = \"var/sched\"\n")
	cfg, err = Load(f.repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(f.repo, "var", "sched"); cfg.StateDir != want {
		t.Fatalf("relative state_dir = %q, want %q", cfg.StateDir, want)
	}
	f.put(t, "home", "state_dir = \"~/sched\"\n")
	cfg, err = Load(f.repo, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(os.Getenv("HOME"), "sched"); cfg.StateDir != want {
		t.Fatalf("~ state_dir = %q, want %q", cfg.StateDir, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Private home root is `~/.lotan/`
func TestHomeConfigLoadCreatesNothingAndUsesNoLegacyPath(t *testing.T) {
	repo := newCommittedRepo(t)
	home := os.Getenv("HOME")
	if _, err := Load(repo, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".lotan")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Load created ~/.lotan (err = %v)", err)
	}
	if _, err := os.Lstat(filepath.Join(repo, LocalConfigRelDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Load created the legacy state directory (err = %v)", err)
	}
}

func TestHomeConfigMissingHomeLayerIsNormalOnlyOnENOENT(t *testing.T) {
	f := newLayerFixture(t)
	layout := mustLayout(t, f.repo)
	if _, err := Load(f.repo, ""); err != nil {
		t.Fatalf("no home layer at all: %v", err)
	}
	// ~/.lotan is a file where a directory belongs: not ENOENT, so an error.
	if err := os.WriteFile(filepath.Join(layout.HomeDir, ".lotan"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(f.repo, "")
	requireConfigError(t, err)
	if !strings.Contains(err.Error(), filepath.Join(layout.HomeDir, ".lotan")) {
		t.Errorf("error does not name the path: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Worker-client config load permission tolerance
func TestHomeConfigTolerateUnreadableHomeTreatsPermissionDeniedAsAbsent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	repo := newCommittedRepo(t)
	layout := mustLayout(t, repo)
	for name, path := range map[string]string{
		"home-local":          layout.LocalConfigPath,
		"user-global":         layout.UserConfigPath,
		"user-global-overlay": filepath.Join(layout.UserLayerDir, homeConfigName),
		"per-repo-overlay":    filepath.Join(layout.RepoLayerDir, homeConfigName),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFileMode(t, path, homeSentinel, 0o000)
			t.Cleanup(func() { _ = os.Chmod(path, 0o600); _ = os.Remove(path) })
			if _, err := Load(repo, ""); err == nil {
				t.Fatal("Load accepted an unreadable home layer")
			}
			cfg, err := LoadWithOptions(repo, "", LoadOptions{TolerateUnreadableHome: true})
			if err != nil {
				t.Fatalf("tolerant load refused an unreadable home layer: %v", err)
			}
			if slices.Contains(cfg.Worker.Command, "home-sentinel-value") {
				t.Errorf("unreadable layer was applied: %v", cfg.Worker.Command)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Worker-client config load permission tolerance
func TestHomeConfigTolerateUnreadableHomeStillRefusesUnsafeLayers(t *testing.T) {
	repo := newCommittedRepo(t)
	path := mustLayout(t, repo).LocalConfigPath
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.toml")
	writeFileMode(t, target, homeSentinel, 0o600)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	_, err := LoadWithOptions(repo, "", LoadOptions{TolerateUnreadableHome: true})
	requireConfigError(t, err)
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("symlinked home layer not refused as a symlink: %v", err)
	}
	_ = os.Remove(path)
	writeFileMode(t, path, "[worker\n", 0o600)
	if _, err := LoadWithOptions(repo, "", LoadOptions{TolerateUnreadableHome: true}); err == nil {
		t.Error("malformed home layer accepted")
	}
}

const homeSentinel = "[worker]\ncommand = [\"home-sentinel-value\"]\n"

func TestHomeConfigRejectsAnUnsafeHomeLayer(t *testing.T) {
	setup := func(t *testing.T) (repo string, path string) {
		t.Helper()
		repo = newCommittedRepo(t)
		path = mustLayout(t, repo).LocalConfigPath
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		return repo, path
	}
	cases := map[string]func(t *testing.T, path string){
		"group/other readable file": func(t *testing.T, path string) {
			writeFileMode(t, path, homeSentinel, 0o644)
		},
		"group writable file": func(t *testing.T, path string) {
			writeFileMode(t, path, homeSentinel, 0o660)
		},
		"symlink to a private file": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target.toml")
			writeFileMode(t, target, homeSentinel, 0o600)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		},
		"hardlinked file": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target.toml")
			writeFileMode(t, target, homeSentinel, 0o600)
			if err := os.Link(target, path); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}
		},
		"directory": func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"broader repo directory": func(t *testing.T, path string) {
			writeFileMode(t, path, homeSentinel, 0o600)
			if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked repo directory": func(t *testing.T, path string) {
			real := filepath.Join(t.TempDir(), "real")
			if err := os.Mkdir(real, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFileMode(t, filepath.Join(real, "config.toml"), homeSentinel, 0o600)
			dir := filepath.Dir(path)
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		},
		"group writable private root": func(t *testing.T, path string) {
			writeFileMode(t, path, homeSentinel, 0o600)
			root := filepath.Join(os.Getenv("HOME"), ".lotan")
			if err := os.Chmod(root, 0o775); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			repo, path := setup(t)
			arrange(t, path)
			_, err := Load(repo, "")
			requireConfigError(t, err)
			// Whichever trusted-path check trips first names the offending component.
			if !strings.Contains(err.Error(), filepath.Join(os.Getenv("HOME"), ".lotan")) {
				t.Errorf("error does not name the offending private path: %v", err)
			}
			if strings.Contains(err.Error(), "home-sentinel-value") {
				t.Errorf("error echoes file content: %v", err)
			}
			// ResolvedLayerPaths reports the same trust failure; the compatibility
			// wrapper degrades to nil.
			if _, rerr := ResolvedLayerPaths(repo, ""); rerr == nil {
				t.Error("ResolvedLayerPaths accepted the unsafe layer Load refused")
			}
			if got := LayerPaths(repo, ""); got != nil {
				t.Errorf("LayerPaths = %v, want nil on a resolution error", got)
			}
		})
	}
}

// The overlay config.toml layers (<UserLayerDir>/config.toml and <RepoLayerDir>/config.toml) are
// private home files too: ResolvedLayerPaths refuses an unsafe one exactly as Load does.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Home-scoped configuration and default state
func TestHomeConfigResolvedLayerPathsRejectsAnUnsafeOverlayConfig(t *testing.T) {
	for name, dir := range map[string]func(Layout) string{
		"user layer": func(l Layout) string { return l.UserLayerDir },
		"repo layer": func(l Layout) string { return l.RepoLayerDir },
	} {
		t.Run(name, func(t *testing.T) {
			repo := newCommittedRepo(t)
			path := filepath.Join(dir(mustLayout(t, repo)), "config.toml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFileMode(t, path, homeSentinel, 0o644)
			_, loadErr := Load(repo, "")
			requireConfigError(t, loadErr)
			_, err := ResolvedLayerPaths(repo, "")
			requireConfigError(t, err)
			if !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "home-sentinel-value") {
				t.Errorf("refusal does not name only the path: %v", err)
			}
			writeFileMode(t, path, homeSentinel, 0o600)
			if _, err := ResolvedLayerPaths(repo, ""); err != nil {
				t.Errorf("private overlay config refused: %v", err)
			}
		})
	}
}

func writeFileMode(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// The committed-only refusals follow the FILE, not the spelling of its path:
// an environment or explicit layer that is a symlink or hardlink of the
// policy is the policy, and a separate copy of the same bytes is the
// operator's. (End to end the policy itself is read, and refused, first; the
// classification is what keeps an alias from being trusted as operator input
// wherever it is reached.)
func TestHomeConfigClassifiesAliasesOfThePolicyAsCommitted(t *testing.T) {
	repo := newRepo(t)
	policy := filepath.Join(repo, NeutralConfigRelPath)
	write(t, repo, NeutralConfigRelPath, "# policy\n")
	info, err := os.Stat(policy)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	symlink, hardlink, copied := filepath.Join(dir, "sym.toml"), filepath.Join(dir, "hard.toml"), filepath.Join(dir, "copy.toml")
	if err := os.Symlink(policy, symlink); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(policy, hardlink); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	writeFileMode(t, copied, "# policy\n", 0o600)

	// statOf stands in for the descriptor stat readLayer hands over: a stat of the opened file.
	statOf := func(path string) os.FileInfo {
		fi, err := os.Stat(path)
		if err != nil {
			return nil
		}
		return fi
	}
	for name, tc := range map[string]struct {
		layer configLayer
		want  bool
	}{
		"policy":                  {configLayer{layerPolicy, policy}, true},
		"env symlink":             {configLayer{layerEnv, symlink}, true},
		"env hardlink":            {configLayer{layerEnv, hardlink}, true},
		"explicit symlink":        {configLayer{layerExplicit, symlink}, true},
		"explicit hardlink":       {configLayer{layerExplicit, hardlink}, true},
		"env copy":                {configLayer{layerEnv, copied}, false},
		"explicit copy":           {configLayer{layerExplicit, copied}, false},
		"env that does not exist": {configLayer{layerEnv, filepath.Join(dir, "gone.toml")}, false},
		"home layer":              {configLayer{layerHome, policy}, false},
	} {
		if got := isCommittedLayer(tc.layer, statOf(tc.layer.path), info, samplePolicyPath(tc.layer, policy)); got != tc.want {
			t.Errorf("%s: isCommittedLayer = %v, want %v", name, got, tc.want)
		}
	}
	// The policy identity recorded at its read can be stale by the time an alias is opened: the
	// policy replaced afterwards. The alias is still the policy as it is now (fresh stat), and a
	// canonical alias is the policy even with no recorded identity at all.
	stale := statOf(copied) // an identity that is not the policy's
	if !isCommittedLayer(configLayer{layerEnv, symlink}, statOf(symlink), stale, samplePolicyPath(configLayer{layerEnv, symlink}, policy)) {
		t.Error("an alias of the replaced policy was not held to the committed-only refusals")
	}
	if !isCommittedLayer(configLayer{layerEnv, symlink}, nil, nil, samplePolicyPath(configLayer{layerEnv, symlink}, policy)) {
		t.Error("a canonical alias of the policy was not committed without a recorded identity")
	}
	if isCommittedLayer(configLayer{layerEnv, symlink}, nil, nil, samplePolicyPath(configLayer{layerEnv, symlink}, filepath.Join(dir, "no-policy.toml"))) {
		t.Error("an alias is committed although no policy exists")
	}
	if !isCommittedLayer(configLayer{layerEnv, hardlink}, statOf(hardlink), stale, samplePolicyPath(configLayer{layerEnv, hardlink}, policy)) {
		t.Error("a hardlink alias was not recognised against the current policy file")
	}

	// A policy that changed while the configuration loaded is refused, as is one that appeared.
	if err := requirePolicyUnchanged(policy, info); err != nil {
		t.Errorf("unchanged policy refused: %v", err)
	}
	if err := requirePolicyUnchanged(filepath.Join(dir, "gone.toml"), nil); err != nil {
		t.Errorf("an absent policy that stayed absent was refused: %v", err)
	}
	if err := requirePolicyUnchanged(policy, nil); err == nil {
		t.Error("a policy that appeared during the load was accepted")
	}
	if err := requirePolicyUnchanged(policy, statOf(copied)); err == nil {
		t.Error("a policy replaced during the load was accepted")
	}
	if err := requirePolicyUnchanged(filepath.Join(dir, "gone.toml"), info); err == nil {
		t.Error("a policy that vanished during the load was accepted")
	}

	// End to end: the sensitive policy is refused whether it is reached as the
	// policy or through an alias, and an operator-selected copy is accepted.
	const sensitive = "[update]\nchannel = \"nightly\"\n"
	writeFileMode(t, policy, sensitive, 0o644)
	t.Setenv(ConfigPathEnv, symlink)
	_, err = Load(repo, "")
	requireConfigError(t, err)
	if !strings.Contains(err.Error(), "update.channel") {
		t.Errorf("not the committed-only refusal: %v", err)
	}
	t.Setenv(ConfigPathEnv, "")
	other := newCommittedRepo(t)
	write(t, other, NeutralConfigRelPath, "# policy\n")
	writeFileMode(t, copied, sensitive, 0o600)
	cfg, err := Load(other, copied)
	if err != nil {
		t.Fatalf("an operator-selected copy was refused: %v", err)
	}
	if cfg.Update.Channel != UpdateChannelNightly {
		t.Errorf("channel = %q, want nightly", cfg.Update.Channel)
	}
}

// A committed layer may not carry what only the operator may set — whether the
// branch brings it in the policy file or the repository tracks it as the old
// local layer: neither is the home layer, so neither is trusted as one.
func TestHomeConfigBranchControlledLayersNeverActAsTheLocalLayer(t *testing.T) {
	f := newLayerFixture(t)
	write(t, f.repo, NeutralConfigRelPath, completeTelemetryTable)
	_, err := Load(f.repo, "")
	requireConfigError(t, err)
	if !strings.Contains(err.Error(), "telemetry.") {
		t.Errorf("not the telemetry refusal: %v", err)
	}
	// And the legacy in-repo location is never read: its presence is refused
	// (see the legacy tests), and the worker command it sets is not applied.
	g := newLayerFixture(t)
	writeLegacy(t, g.repo, homeSentinel)
	_, err = Load(g.repo, "")
	requireConfigError(t, err)
	if strings.Contains(err.Error(), "home-sentinel-value") {
		t.Errorf("legacy refusal echoes content: %v", err)
	}
}

func TestHomeConfigResolvedLayerPathsNameTheFilesLoadReads(t *testing.T) {
	f := newLayerFixture(t)
	layout := mustLayout(t, f.repo)
	f.put(t, "env", "")
	got, err := ResolvedLayerPaths(f.repo, f.explicit)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(layout.HomeDir, ".lotan", "overlay", "config.toml"),
		filepath.Join(layout.HomeDir, ".lotan", "config.toml"),
		filepath.Join(layout.RepoRoot, NeutralConfigRelPath),
		filepath.Join(layout.RepoLayerDir, "config.toml"),
		layout.LocalConfigPath, f.env, f.explicit,
	}
	if !equalStrings(got, want) {
		t.Fatalf("ResolvedLayerPaths = %v, want %v", got, want)
	}
	if compat := LayerPaths(f.repo, f.explicit); !equalStrings(compat, want) {
		t.Fatalf("LayerPaths = %v, want %v", compat, want)
	}
	if viaLayout, err := layout.LayerPaths(f.explicit); err != nil || !equalStrings(viaLayout, want) {
		t.Fatalf("Layout.LayerPaths = %v, %v, want %v", viaLayout, err, want)
	}
	// No environment layer and no explicit one: just the five automatic layers.
	t.Setenv(ConfigPathEnv, "")
	if got, _ := ResolvedLayerPaths(f.repo, ""); len(got) != 5 {
		t.Fatalf("ResolvedLayerPaths without env/explicit = %v", got)
	}
	// A ~name environment value cannot be expanded: an error, not a skipped layer.
	t.Setenv(ConfigPathEnv, "~nosuchuser/x.toml")
	if _, err := ResolvedLayerPaths(f.repo, ""); err == nil {
		t.Error("ResolvedLayerPaths accepted an unexpandable environment path")
	}
	if _, err := Load(f.repo, ""); err == nil {
		t.Error("Load accepted an unexpandable environment path")
	}
	if got := LayerPaths(f.repo, ""); got != nil {
		t.Errorf("LayerPaths = %v on an unexpandable environment path, want nil", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DefaultConfig is a pure value builder: it works for a root that does not
// exist, consults neither HOME nor Git, and its StateDir is the deterministic
// fixture path, not a production default.
func TestHomeConfigDefaultConfigIsIOFreeForANonexistentRoot(t *testing.T) {
	t.Setenv("HOME", "/nonexistent/home/for/this/test")
	t.Setenv("PATH", t.TempDir())
	root := filepath.Join(t.TempDir(), "never", "created")
	cfg := DefaultConfig(root)
	if want := filepath.Join(root, ".scheduler"); cfg.StateDir != want || cfg.RepoRoot != root {
		t.Fatalf("DefaultConfig(%s) = RepoRoot %q StateDir %q, want the fixture state dir %q", root, cfg.RepoRoot, cfg.StateDir, want)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DefaultConfig created %s (err = %v)", root, err)
	}
}

// Narrowing PATH after startup does not lose the git this process resolved identity with.
func TestHomeLayoutKeepsTheStartupGitWhenPathIsNarrowed(t *testing.T) {
	repo := newCommittedRepo(t)
	if startupGit == "" {
		t.Skip("git was not on PATH at startup")
	}
	t.Setenv("PATH", t.TempDir())
	if l := mustLayout(t, repo); l.GitCommonDir == "" {
		t.Fatal("narrowed PATH turned a Git repository into a non-Git directory")
	}
}

// ── review-gate round 1 ────────────────────────────────────────────────

// Only git's discovery-miss diagnostic, with no Git marker at or above the directory, permits the
// non-Git namespace. Broken metadata says "not a git repository" too, and must refuse.
func TestHomeLayoutBrokenGitMetadataIsNotANonGitDirectory(t *testing.T) {
	requireGitForTrackedTests(t)
	isolateEnv(t)
	t.Setenv("HOME", privateTempHome(t))

	t.Run("gitfile pointing at a missing directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(dir, "missing")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := ResolveLayout(dir)
		requireConfigError(t, err)
	})
	t.Run("unusable .git directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil { // no HEAD, objects, refs
			t.Fatal(err)
		}
		_, err := ResolveLayout(dir)
		requireConfigError(t, err)
	})
	t.Run("broken marker above a subdirectory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("not a gitfile\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(dir, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := ResolveLayout(sub)
		requireConfigError(t, err)
	})
	t.Run("a genuine miss still falls back", func(t *testing.T) {
		if l := mustLayout(t, t.TempDir()); l.GitCommonDir != "" {
			t.Fatalf("GitCommonDir = %q for a directory with no repository", l.GitCommonDir)
		}
	})
}

func TestHomeLayoutNotAGitRepositoryClassification(t *testing.T) {
	clean := t.TempDir()
	const miss = "fatal: not a git repository (or any of the parent directories): .git\n"
	// What git prints instead when the walk stops at a filesystem boundary before the root: a
	// directory on its own mount (a tmpfs /tmp, a separate /home).
	const mountMiss = "fatal: not a git repository (or any parent up to mount point /mnt/data)\n" +
		"Stopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).\n"
	for name, tc := range map[string]struct {
		exit   int
		stderr string
		want   bool
	}{
		"discovery miss":                 {128, miss, true},
		"discovery miss without newline": {128, strings.TrimSuffix(miss, "\n"), true},
		"broken gitfile form":            {128, "fatal: not a git repository: /x/missing\n", false},
		"bare prefix only":               {128, "fatal: not a git repository\n", false},
		"wrong exit code":                {1, miss, false},
		"exit zero":                      {0, miss, false},
		"dubious ownership":              {128, "fatal: detected dubious ownership in repository at '/x'\n", false},
		"extra diagnostic lines":         {128, miss + "hint: more\n", false},
		"empty":                          {128, "", false},
		"no discovery name":              {128, "fatal: not a git repository (or any of the parent directories): \n", false},
		"mount-boundary miss":            {128, mountMiss, true},
		"mount miss without newline":     {128, strings.TrimSuffix(mountMiss, "\n"), true},
		"mount miss, wrong exit code":    {1, mountMiss, false},
		"mount miss, extra lines":        {128, mountMiss + "hint: more\n", false},
		"mount miss, no stop line":       {128, "fatal: not a git repository (or any parent up to mount point /mnt/data)\n", false},
		"mount miss, relative mount":     {128, strings.Replace(mountMiss, "/mnt/data", "data", 1), false},
		"mount miss, no mount point":     {128, strings.Replace(mountMiss, "/mnt/data", "", 1), false},
	} {
		if got := NotAGitRepository(clean, tc.exit, tc.stderr); got != tc.want {
			t.Errorf("%s: NotAGitRepository = %v, want %v", name, got, tc.want)
		}
	}
	// A marker of any kind at or above the directory defeats an otherwise perfect miss.
	marked := t.TempDir()
	if err := os.WriteFile(filepath.Join(marked, ".git"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(marked, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{marked, sub} {
		for _, diagnostic := range []string{miss, mountMiss} {
			if NotAGitRepository(dir, 128, diagnostic) {
				t.Errorf("a .git marker at or above %s did not defeat the miss %q", dir, diagnostic)
			}
		}
	}
	if err := os.Symlink("/nonexistent", filepath.Join(clean, ".git")); err != nil {
		t.Fatal(err)
	}
	if NotAGitRepository(clean, 128, miss) {
		t.Error("a dangling .git symlink did not defeat the miss")
	}
}

// RunGit is insulated from inherited repository selection and injected configuration, so the very
// first probe cannot be steered at another repository.
func TestHomeLayoutGitProbesIgnoreInheritedRepositorySelection(t *testing.T) {
	a, b := newCommittedRepo(t), newCommittedRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(b, ".git"))
	t.Setenv("GIT_WORK_TREE", b)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(b, ".git", "index"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.worktree")
	t.Setenv("GIT_CONFIG_VALUE_0", b)
	t.Chdir(a)
	out, _, exit, err := RunGit(10*time.Second, "", "rev-parse", "--show-toplevel")
	if err != nil || exit != 0 {
		t.Fatalf("RunGit: %v exit %d", err, exit)
	}
	if got, want := strings.TrimSuffix(out, "\n"), canonicalPath(t, a); canonicalPath(t, got) != want {
		t.Fatalf("toplevel = %s, want %s: an inherited override chose the repository", got, want)
	}
	env := GitEnv()
	for name := range env {
		if strings.HasPrefix(name, "GIT_") && name != "GIT_TERMINAL_PROMPT" && name != "GIT_OPTIONAL_LOCKS" &&
			name != "GIT_EXEC_PATH" && !strings.HasPrefix(name, "GIT_CONFIG_GLOBAL") &&
			name != "GIT_CONFIG_SYSTEM" && name != "GIT_CONFIG_NOSYSTEM" {
			t.Errorf("GitEnv passes %s through", name)
		}
	}
}

// A home directory other users can write to controls the ~/.lotan entry; loading refuses it
// whether or not ~/.lotan exists.
//
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Private home root is `~/.lotan/`
func TestHomeConfigUnsafeHomeDirectoryIsRefused(t *testing.T) {
	repo := newCommittedRepo(t)
	home := os.Getenv("HOME")
	if _, err := Load(repo, ""); err != nil {
		t.Fatalf("control: %v", err)
	}
	for _, mode := range []os.FileMode{0o775, 0o777} {
		if err := os.Chmod(home, mode); err != nil {
			t.Fatal(err)
		}
		_, err := Load(repo, "")
		requireConfigError(t, err)
		if !strings.Contains(err.Error(), home) {
			t.Errorf("mode %04o: the refusal does not name the home directory: %v", mode, err)
		}
		if _, rerr := ResolvedLayerPaths(repo, ""); rerr == nil {
			t.Errorf("mode %04o: ResolvedLayerPaths accepted the unsafe home", mode)
		}
	}
}

// The ABA shape: the policy path is swapped for a temporary file while an alias is being read and
// restored afterwards. The decision rests on the identity of the descriptor the alias bytes came
// from, so the bytes of the temporary file are classified by what they actually were, and the
// path-level samples taken before the swap and after the restore cannot exonerate them: a sample
// that sees the temporary file keeps catching the alias, one that sees the original keeps the
// descriptor comparison with the originally read policy.
func TestHomeConfigPolicyReplacementAndRestoreCannotExonerateAnAlias(t *testing.T) {
	repo := newRepo(t)
	policy := filepath.Join(repo, NeutralConfigRelPath)
	write(t, repo, NeutralConfigRelPath, "# original policy\n")
	original, err := os.Stat(policy)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	alias := filepath.Join(dir, "alias.toml")
	if err := os.Symlink(policy, alias); err != nil {
		t.Fatal(err)
	}
	layer := configLayer{layerEnv, alias}

	// Sample while the swap is in place, as the read opens the alias onto the temporary file.
	swapped := filepath.Join(dir, "policy-original")
	if err := os.Rename(policy, swapped); err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, policy, "[update]\nchannel = \"nightly\"\n", 0o644)
	temporary, err := os.Stat(alias) // what the alias descriptor is
	if err != nil {
		t.Fatal(err)
	}
	during := samplePolicyPath(layer, policy)
	// Restore, then sample again.
	if err := os.Remove(policy); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(swapped, policy); err != nil {
		t.Fatal(err)
	}
	after := samplePolicyPath(layer, policy)

	if !isCommittedLayer(layer, temporary, original, during, after) {
		t.Fatal("the temporary file the alias read was not held to the committed-only refusals")
	}
	// Only the restored sample: the canonical path still ties the alias to the policy.
	if !isCommittedLayer(layer, temporary, original, after) {
		t.Fatal("the restored sample exonerated the alias")
	}
}

// The policy descriptor is held open for the whole load, so the device and inode that identify it
// cannot be recycled for a replacement while aliases are classified against it.
func TestHomeConfigLoadHoldsThePolicyDescriptorOpen(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "# policy\n")
	read, ok, err := readLayer(Layout{}, configLayer{layerPolicy, filepath.Join(repo, NeutralConfigRelPath)}, true)
	if err != nil || !ok || read.file == nil {
		t.Fatalf("readLayer keep = %v, %v, %v", read, ok, err)
	}
	defer func() { _ = read.file.Close() }()
	if _, err := read.file.Stat(); err != nil {
		t.Fatalf("the kept descriptor is not usable: %v", err)
	}
	other, ok, err := readLayer(Layout{}, configLayer{layerPolicy, filepath.Join(repo, NeutralConfigRelPath)}, false)
	if err != nil || !ok || other.file != nil {
		t.Fatalf("readLayer without keep returned a descriptor: %v %v %v", other.file, ok, err)
	}
}

// The ABA shape a path sample cannot see: the policy path points at the layer's inode only while
// the layer is being read (policy A swapped for a second name of the layer's file B, restored
// before anything is sampled again). The decision is made from the descriptor the bytes were
// read from: a file that has more than one name while it is open is held to the committed-only
// refusals, whatever the policy path says before and after.
func TestHomeConfigAliasSeenOnlyDuringTheReadIsHeldToTheCommittedRefusals(t *testing.T) {
	const sensitive = "[update]\nchannel = \"nightly\"\n"
	setup := func(t *testing.T) (repo, layer, policy string) {
		repo = newCommittedRepo(t)
		policy = filepath.Join(repo, NeutralConfigRelPath)
		write(t, repo, NeutralConfigRelPath, "# original policy\n")
		layer = filepath.Join(t.TempDir(), "operator.toml")
		writeFileMode(t, layer, sensitive, 0o600)
		return repo, layer, policy
	}

	// Control: with no swap the operator's own file, one name, is operator input.
	repo, layer, _ := setup(t)
	cfg, err := Load(repo, layer)
	if err != nil || cfg.Update.Channel != UpdateChannelNightly {
		t.Fatalf("control: operator-selected file refused or ignored: %v (channel %q)", err, cfg.Update.Channel)
	}

	for _, via := range []string{"explicit", "env"} {
		t.Run(via, func(t *testing.T) {
			repo, layer, policy := setup(t)
			swappedAway := policy + ".orig"
			layerOpenedHook = func(path string) func() {
				if path != layer {
					return nil
				}
				// Policy A is replaced by a second name for B while B is open ...
				if err := os.Rename(policy, swappedAway); err != nil {
					t.Error(err)
					return nil
				}
				if err := os.Link(layer, policy); err != nil {
					t.Error(err)
				}
				// ... and restored before anything looks at the policy path again.
				return func() {
					if err := os.Remove(policy); err != nil {
						t.Error(err)
					}
					if err := os.Rename(swappedAway, policy); err != nil {
						t.Error(err)
					}
				}
			}
			t.Cleanup(func() { layerOpenedHook = nil })

			explicit := ""
			if via == "env" {
				t.Setenv(ConfigPathEnv, layer)
			} else {
				explicit = layer
			}
			_, err := Load(repo, explicit)
			requireConfigError(t, err)
			if !strings.Contains(err.Error(), "update.channel") {
				t.Errorf("not the committed-only refusal: %v", err)
			}
			// Everything is back as it was.
			if data, rerr := os.ReadFile(policy); rerr != nil || string(data) != "# original policy\n" {
				t.Errorf("the policy was not restored: %q, %v", data, rerr)
			}
		})
	}
}

// A hardlinked operator layer (more than one name, whichever names they are) is held to the
// committed-only refusals; a file with a single name is not.
func TestHomeConfigLayersWithOtherNamesAreCommitted(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "one.toml")
	writeFileMode(t, one, "x = 1\n", 0o600)
	two := filepath.Join(dir, "two.toml")
	if err := os.Link(one, two); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	alone := filepath.Join(dir, "alone.toml")
	writeFileMode(t, alone, "x = 1\n", 0o600)
	stat := func(p string) os.FileInfo {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	if !isCommittedLayer(configLayer{layerEnv, two}, stat(two), nil) || !isCommittedLayer(configLayer{layerExplicit, one}, stat(one), nil) {
		t.Error("a file with two names was not held to the committed-only refusals")
	}
	if isCommittedLayer(configLayer{layerEnv, alone}, stat(alone), nil) {
		t.Error("a file with one name was held to the committed-only refusals")
	}
	if isCommittedLayer(configLayer{layerHome, two}, stat(two), nil) {
		t.Error("the home layer must never be classified committed (it is validated separately)")
	}
}

// ── owner/repo key, user layer dirs and source detection ──────────────

func TestHomeLayoutOwnerRepoKeyNamesTheRepoLayerDir(t *testing.T) {
	for _, tc := range []struct{ name, origin, key string }{
		{"case folded scp", "git@GitHub.com:TehomIO/Lotan.git", "tehomio/lotan"},
		{"other host gets a host segment, port stripped", "ssh://git@Git.Example.com:2222/acme/app.git", "git.example.com/acme/app"},
		{"traversal falls back", "https://github.com/acme/..", ""},
		{"unsafe segment falls back", "git@github.com:acme/_app", ""},
		{"no origin", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newGitRepo(t)
			if tc.origin != "" {
				git(t, repo, "remote", "add", "origin", tc.origin)
			}
			l := mustLayout(t, repo)
			if l.OwnerRepoKey != tc.key {
				t.Errorf("OwnerRepoKey = %q, want %q", l.OwnerRepoKey, tc.key)
			}
			layerKey := tc.key
			if layerKey == "" {
				layerKey = l.RepoKey
			}
			if want := filepath.Join(l.PrivateRoot, "overlay", "repos", filepath.FromSlash(layerKey)); l.RepoLayerDir != want {
				t.Errorf("RepoLayerDir = %s, want %s", l.RepoLayerDir, want)
			}
		})
	}
}

func TestHomeLayoutUserFieldsAreUnderTheHome(t *testing.T) {
	l := mustLayout(t, newGitRepo(t))
	for name, got := range map[string]Layout{"ResolveLayout": l, "UserLayout": UserLayout(l.HomeDir)} {
		app := filepath.Join(l.HomeDir, ".lotan")
		for field, pair := range map[string][2]string{
			"PrivateRoot":      {got.PrivateRoot, app},
			"UserConfigPath":   {got.UserConfigPath, filepath.Join(app, "config.toml")},
			"UserLayerDir":     {got.UserLayerDir, filepath.Join(app, "overlay")},
			"UserCoreRoot":     {got.UserCoreRoot, filepath.Join(app, "user-assets")},
			"UserRenderedRoot": {got.UserRenderedRoot, filepath.Join(app, "user-assets", "rendered")},
			"FormulasDir":      {got.FormulasDir, filepath.Join(l.HomeDir, ".beads", "formulas")},
		} {
			if pair[0] != pair[1] {
				t.Errorf("%s: %s = %s, want %s", name, field, pair[0], pair[1])
			}
		}
	}
	if u := UserLayout(l.HomeDir); u.RepoKey != "" || u.RepoLayerDir != "" || u.LotanSource {
		t.Errorf("UserLayout carries repository fields: %+v", u)
	}
}

func TestHomeLayoutLotanSourceNeedsTheMarkerAndTheLotanRemote(t *testing.T) {
	const lotan = "https://github.com/tehomio/lotan.git"
	for _, tc := range []struct {
		name    string
		marker  string // "file", "symlink" (to a regular file) or "" (none)
		remotes map[string]string
		linked  bool
		want    bool
	}{
		{"marker and origin", "file", map[string]string{"origin": lotan}, false, true},
		{"fork with upstream", "file", map[string]string{"origin": "git@github.com:someone/lotan.git", "upstream": lotan}, false, true},
		{"linked worktree", "file", map[string]string{"origin": "git@github.com:TehomIO/lotan.git"}, true, true},
		{"forged marker, other origin", "file", map[string]string{"origin": "https://github.com/acme/lotan.git"}, false, false},
		{"forged marker, lotan on another host", "file", map[string]string{"origin": "https://gitlab.com/tehomio/lotan.git"}, false, false},
		{"forged marker, local origin", "file", map[string]string{"origin": "/srv/tehomio/lotan.git"}, false, false},
		{"forged marker, no remote", "file", nil, false, false},
		{"symlinked marker", "symlink", map[string]string{"origin": lotan}, false, false},
		{"remote without marker", "", map[string]string{"origin": lotan}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newCommittedRepo(t)
			for name, url := range tc.remotes {
				git(t, repo, "remote", "add", name, url)
			}
			root := repo
			if tc.linked {
				root = filepath.Join(t.TempDir(), "linked")
				git(t, repo, "worktree", "add", "-q", root, "-b", "side")
			}
			if tc.marker != "" {
				marker := filepath.Join(root, "internal", "payload", "gen", "main.go")
				if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
					t.Fatal(err)
				}
				target := marker
				if tc.marker == "symlink" {
					target = filepath.Join(t.TempDir(), "main.go")
				}
				if err := os.WriteFile(target, []byte("package gen\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if target != marker {
					if err := os.Symlink(target, marker); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := IsLotanSource(mustLayout(t, root)); got != tc.want {
				t.Errorf("IsLotanSource = %v, want %v", got, tc.want)
			}
		})
	}
}
