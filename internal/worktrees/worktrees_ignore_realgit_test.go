package worktrees

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
)

// Why real git: a fake cannot be wrong about what Ensure ASKS, but it can be
// wrong about what git ANSWERS — check-ignore's exit codes, "beyond a symbolic
// link", and `worktree remove --force` deleting untracked files. Each is
// load-bearing for the ignore guard.
//
// Skipped ONLY when git is absent, NEVER on euid: CI runs as uid 0, and a
// privilege-guarded row is silently deleted in the environment that gates the
// merge. The helpers mirror internal/refresh/realgit_test.go but stay local.

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found on PATH")
	}
}

// isolateGitConfig stops an operator's global core.excludesFile from ignoring
// the credential, which would make the "not ignored" test pass vacuously.
func isolateGitConfig(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A hook environment must not redirect git away from the temp repo.
	for _, v := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES"} {
		t.Setenv(v, "")
		if err := os.Unsetenv(v); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}
}

func realGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	argv := append([]string{
		"git",
		"-c", "user.name=test",
		"-c", "user.email=test@example.com",
		"-c", "commit.gpgsign=false",
	}, args...)
	result, err := process.Default.Run(argv, process.Options{Cwd: dir})
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, result.Describe())
	}
	return result.Stdout
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	mustMkdirAll(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

// realRepo builds a committed repo with the given .gitignore, optionally with
// a tracked infra/ansible -> ../docs directory symlink, and ONLY THEN plants
// the credential, so it is never committed.
func realRepo(t *testing.T, gitignore string, symlinkComponent bool) (*config.Config, string) {
	t.Helper()
	requireGit(t)
	isolateGitConfig(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	repo := mustMkdirAll(t, filepath.Join(tmp, "repo"))
	realGit(t, repo, "init", "-b", "main")
	writeFile(t, filepath.Join(repo, ".gitignore"), gitignore)
	writeFile(t, filepath.Join(repo, "docs", "a.md"), "docs\n")
	if symlinkComponent {
		mustMkdirAll(t, filepath.Join(repo, "infra"))
		mustSymlink(t, "../docs", filepath.Join(repo, "infra", "ansible"))
	}
	realGit(t, repo, "add", "-A")
	realGit(t, repo, "commit", "-m", "init")
	origin := mustMkdirAll(t, filepath.Join(tmp, "origin.git"))
	realGit(t, origin, "init", "--bare", "-b", "main")
	realGit(t, repo, "remote", "add", "origin", origin)
	realGit(t, repo, "push", "origin", "main")
	writeSecret(t, repo)
	cfg := config.DefaultConfig(repo)
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	cfg.Worktree.BaseRef = "main"
	cfg.Worktree.CopyPaths = []string{"infra/ansible/.vault_pass"}
	return &cfg, repo
}

// failingRemoveRunner delegates to the real runner except for `git worktree
// remove`, which exits non-zero without removing anything.
type failingRemoveRunner struct{}

func (failingRemoveRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 4 && argv[3] == "worktree" && argv[4] == "remove" {
		return process.CommandResult{Argv: argv, ReturnCode: 1, Stderr: "injected remove failure"}, nil
	}
	return process.Default.Run(argv, opts)
}

func stagedNames(t *testing.T, wt string) string {
	t.Helper()
	realGit(t, wt, "add", "-A")
	return realGit(t, wt, "diff", "--cached", "--name-only")
}

// TestEnsureRefusesACredentialTheRepoNoLongerIgnores is the bead's acceptance
// test: with the .vault_pass entry removed from .gitignore, Ensure refuses,
// nothing stageable is left, and a second tick refuses again.
func TestEnsureRefusesACredentialTheRepoNoLongerIgnores(t *testing.T) {
	cfg, repo := realRepo(t, ".vault_pass\n", false)
	// The acceptance scenario literally: the entry was there, then a change
	// dropped it.
	writeFile(t, filepath.Join(repo, ".gitignore"), "/tmp\n")
	realGit(t, repo, "add", ".gitignore")
	realGit(t, repo, "commit", "-m", "drop the vault_pass ignore")
	control, err := process.Default.Run(
		[]string{GitBin, "-C", repo, "check-ignore", "-q", "infra/ansible/.vault_pass"},
		process.Options{NoCheck: true},
	)
	if err != nil || control.ReturnCode != 1 {
		t.Fatalf("control check-ignore = %v / %v, want exit 1 (fixture must be unignored)", control.ReturnCode, err)
	}
	path, _, pathErr := Paths(cfg, "tevel-a1")
	if pathErr != nil {
		t.Fatalf("Paths: %v", pathErr)
	}

	_, err = Ensure(cfg, "tevel-a1", process.Default)

	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "which git does not ignore") {
		t.Fatalf("Ensure error = %v, want a KindConfig 'which git does not ignore' refusal", err)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", path, statErr)
	}
	if list := realGit(t, repo, "worktree", "list", "--porcelain"); strings.Contains(list, path) {
		t.Errorf("worktree list still names %q:\n%s", path, list)
	}
	secret := filepath.Join(repo, "infra", "ansible", ".vault_pass")
	info, statErr := os.Stat(secret)
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("source secret = %v / %v, want mode 0600", info, statErr)
	}
	if data, _ := os.ReadFile(secret); string(data) != "hunter2" {
		t.Errorf("source secret content = %q, want hunter2", data)
	}

	if _, err = Ensure(cfg, "tevel-a1", process.Default); !errors.Is(err, errs.ErrConfig) {
		t.Errorf("second Ensure error = %v, want errs.ErrConfig again (never adopted)", err)
	}
}

// TestEnsureKeepsAnIgnoredCredentialOutOfGitAddAll is the positive control.
func TestEnsureKeepsAnIgnoredCredentialOutOfGitAddAll(t *testing.T) {
	cfg, _ := realRepo(t, ".vault_pass\n", false)

	wt, err := Ensure(cfg, "tevel-a1", process.Default)

	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	copied := filepath.Join(wt.Path, "infra", "ansible", ".vault_pass")
	info, statErr := os.Stat(copied)
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copied file = %v / %v, want mode 0600", info, statErr)
	}
	if staged := stagedNames(t, wt.Path); strings.Contains(staged, ".vault_pass") {
		t.Errorf("git add -A staged the credential:\n%s", staged)
	}
}

// TestTheIgnoreGuardChecksWhereAComponentSymlinkLandedTheCopy pins the
// RESOLVED path: a guard asking about the spelled path gets exit 128 and a
// plain error, so asserting errs.ErrConfig is what proves the landing path.
func TestTheIgnoreGuardChecksWhereAComponentSymlinkLandedTheCopy(t *testing.T) {
	cfg, _ := realRepo(t, "/infra/ansible/.vault_pass\n", true)
	path, _, pathErr := Paths(cfg, "tevel-a1")
	if pathErr != nil {
		t.Fatalf("Paths: %v", pathErr)
	}

	_, err := Ensure(cfg, "tevel-a1", process.Default)

	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("Ensure error = %v, want errs.ErrConfig", err)
	}
	if !strings.Contains(err.Error(), "docs/.vault_pass") {
		t.Errorf("Ensure error = %v, want the landing path docs/.vault_pass", err)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Errorf("Lstat(%q) = %v, want IsNotExist", path, statErr)
	}
}

// TestAComponentSymlinkRedirectIsAcceptedWhenTheLandingPathIsIgnored: the
// bounded redirect is fine when git ignores where it landed.
func TestAComponentSymlinkRedirectIsAcceptedWhenTheLandingPathIsIgnored(t *testing.T) {
	cfg, _ := realRepo(t, ".vault_pass\n", true)

	wt, err := Ensure(cfg, "tevel-a1", process.Default)

	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(wt.Path, "docs", ".vault_pass")); statErr != nil {
		t.Errorf("docs/.vault_pass: %v, want it to exist", statErr)
	}
	if staged := stagedNames(t, wt.Path); strings.Contains(staged, ".vault_pass") {
		t.Errorf("git add -A staged the credential:\n%s", staged)
	}
}

// TestAFailedTeardownLeavesNothingStageableInTheSurvivingTree: `git worktree
// remove` fails, the tree survives, and neither that tree nor the one the next
// Ensure adopts holds a file `git add -A` would stage.
func TestAFailedTeardownLeavesNothingStageableInTheSurvivingTree(t *testing.T) {
	cfg, _ := realRepo(t, "/tmp\n", false)
	path, _, pathErr := Paths(cfg, "tevel-a1")
	if pathErr != nil {
		t.Fatalf("Paths: %v", pathErr)
	}

	_, err := Ensure(cfg, "tevel-a1", failingRemoveRunner{})

	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "could NOT be removed") {
		t.Fatalf("Ensure error = %v, want a KindConfig refusal with the failed-teardown note", err)
	}
	if _, statErr := os.Lstat(path); statErr != nil {
		t.Fatalf("Lstat(%q) = %v, want the tree to survive the injected failure", path, statErr)
	}
	if staged := stagedNames(t, path); strings.Contains(staged, ".vault_pass") {
		t.Errorf("surviving tree stages the credential:\n%s", staged)
	}

	wt, err := Ensure(cfg, "tevel-a1", process.Default)

	if err != nil || wt.Created {
		t.Fatalf("second Ensure = %+v / %v, want it to adopt the surviving tree", wt, err)
	}
	if staged := stagedNames(t, wt.Path); strings.Contains(staged, ".vault_pass") {
		t.Errorf("adopted tree stages the credential:\n%s", staged)
	}
}

// TestTheIgnoreGuardDoesNotReadAnEntryNameAsPathspecMagic: ".gitignore" says
// `keep`; the copied file is literally named ":(top)keep", which git ignores
// only if the name is read as magic and stripped to `keep`.
func TestTheIgnoreGuardDoesNotReadAnEntryNameAsPathspecMagic(t *testing.T) {
	cfg, repo := realRepo(t, "keep\n", false)
	cfg.Worktree.CopyPaths = []string{":(top)keep"}
	writeFile(t, filepath.Join(repo, ":(top)keep"), "secret")

	_, err := Ensure(cfg, "tevel-a1", process.Default)

	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "which git does not ignore") {
		t.Fatalf("Ensure error = %v, want a KindConfig 'which git does not ignore' refusal", err)
	}
}
