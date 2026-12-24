package install_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/sandbox"
)

// consumerHome makes a private home the process home and returns it.
func consumerHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	return home
}

// gitRepo makes a Git checkout with origin and one commit.
func gitRepo(t *testing.T, origin string) string {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	if origin != "" {
		git(t, repo, "remote", "add", "origin", origin)
	}
	writeFile(t, filepath.Join(repo, "README.md"), "# repo\n", 0o644)
	git(t, repo, "add", "README.md")
	git(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init")
	return repo
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// installUserCore installs the user Target of layout and returns it.
func installUserCore(t *testing.T, layout config.Layout) install.Target {
	t.Helper()
	target, err := install.ResolveTarget(layout)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := install.Install(target, entries)
	if err != nil || !rep.OK() {
		t.Fatalf("install = %+v, %v", rep.Refused, err)
	}
	return target
}

func consumerRoots(t *testing.T, repo string) (config.Layout, assetroots.Roots) {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return layout, assetroots.Resolve(config.DefaultConfig(repo), layout)
}

func renderHost(binaries ...string) sandbox.Host {
	return sandbox.Host{GOOS: "linux", LookPath: func(file string) (string, error) {
		if slices.Contains(binaries, file) {
			return "/usr/bin/" + file, nil
		}
		return "", exec.ErrNotFound
	}}
}

// checkoutState is everything observable about a checkout: HEAD, the index,
// the status (ignored files included) and every file's bytes.
func checkoutState(t *testing.T, repo string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(git(t, repo, "rev-parse", "HEAD"))
	b.WriteString(git(t, repo, "ls-files"))
	b.WriteString(git(t, repo, "status", "--porcelain", "--ignored"))
	err := filepath.WalkDir(repo, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return err
		}
		data, err := os.ReadFile(p)
		b.WriteString(p + "\n" + string(data))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A consumer render writes the full render, its settings, the externalized
// tracker and the sandbox keys under ~/.lotan, and nothing in the checkout; a
// removed per-repository overlay persona is pruned at the next render.
func TestInstallRepoRenderWritesNothingInTheCheckout(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "git@github.com:Acme/Widget.git")
	layout, roots := consumerRoots(t, repo)
	installUserCore(t, layout)
	writeFile(t, filepath.Join(roots.RepoLayerDir, "overlay.toml"), "[personas.ops]\ndescription = \"Ops\"\nrole = \"author\"\ntier = \"balanced\"\n", 0o600)
	writeFile(t, filepath.Join(roots.RepoLayerDir, "personas", "ops.md"), "# Ops\n", 0o600)
	before := checkoutState(t, repo)

	bd := &install.FakeBDInit{}
	opts := install.RepoRenderOptions{Runner: bd, Harnesses: []string{"claude"}, SandboxHost: renderHost("bwrap", "pasta")}
	rep, err := install.InstallRepoRender(roots, opts)
	if err != nil {
		t.Fatal(err)
	}
	if after := checkoutState(t, repo); after != before {
		t.Fatalf("the checkout changed:\nbefore %s\nafter %s", before, after)
	}
	for _, rel := range []string{".agents/skills/lotan-build/SKILL.md", ".agents/agents/ops.md", ".agents/agy-agents/agy-ops.md", ".pi/settings.json", ".claude"} {
		if _, err := os.Stat(filepath.Join(roots.RenderedRoot, filepath.FromSlash(rel))); err != nil {
			t.Errorf("rendered root lacks %s: %v", rel, err)
		}
	}
	wantTracker := filepath.Join(roots.RepoHomeDir, config.TrackerDirName)
	if !rep.TrackerInitialized || rep.TrackerDir != wantTracker || len(bd.Inits) != 1 {
		t.Fatalf("tracker = %q initialized %v, bd inits %v; want one bd init in %s", rep.TrackerDir, rep.TrackerInitialized, bd.Inits, wantTracker)
	}
	data, err := os.ReadFile(filepath.Join(roots.RepoHomeDir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !md.IsDefined("worker", "sandbox", "backend") || !md.IsDefined("worker", "sandbox", "network") || md.IsDefined("repo") || md.IsDefined("tracker") {
		t.Fatalf("config.toml = %q, want only the sandbox keys", data)
	}

	for _, f := range []string{"overlay.toml", "personas/ops.md"} {
		if err := os.Remove(filepath.Join(roots.RepoLayerDir, f)); err != nil {
			t.Fatal(err)
		}
	}
	again, err := install.InstallRepoRender(roots, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(again.Pruned, ".agents/agents/ops.md") || again.TrackerInitialized || len(bd.Inits) != 1 {
		t.Fatalf("rerun = pruned %v initialized %v; want ops pruned and no second bd init", again.Pruned, again.TrackerInitialized)
	}
}

// A checkout with its own .beads/ keeps its tracker: no bd init runs.
func TestInstallRepoRenderUsesTheCheckoutTracker(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	layout, roots := consumerRoots(t, repo)
	installUserCore(t, layout)
	bd := &install.FakeBDInit{}
	rep, err := install.InstallRepoRender(roots, install.RepoRenderOptions{Runner: bd, SandboxHost: renderHost()})
	if err != nil {
		t.Fatal(err)
	}
	if rep.TrackerDir != repo || rep.TrackerInitialized || len(bd.Inits) != 0 {
		t.Fatalf("tracker = %q initialized %v, bd inits %v; want the checkout's, no bd init", rep.TrackerDir, rep.TrackerInitialized, bd.Inits)
	}
	if rep.SandboxWarning == "" {
		t.Error("a host without a sandbox reported no warning")
	}
}

// A per-repository overlay formula is refused: bd has no per-repository
// formula path outside the checkout.
func TestInstallRepoRenderRefusesAPerRepositoryFormula(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	layout, roots := consumerRoots(t, repo)
	installUserCore(t, layout)
	writeFile(t, filepath.Join(roots.RepoLayerDir, "overlay.toml"), "[formulas.lotan-local]\ndescription = \"Local\"\n", 0o600)
	writeFile(t, filepath.Join(roots.RepoLayerDir, "formulas", "lotan-local.formula.toml"), "formula = 'lotan-local'\n", 0o600)
	_, err := install.InstallRepoRender(roots, install.RepoRenderOptions{Runner: &install.FakeBDInit{}, SandboxHost: renderHost()})
	if err == nil || !strings.Contains(err.Error(), "per-repository overlay formula") {
		t.Fatalf("InstallRepoRender = %v, want the per-repository formula refusal", err)
	}
	if _, err := os.Stat(roots.RenderedRoot); !os.IsNotExist(err) {
		t.Fatalf("rendered root written before the refusal: %v", err)
	}
}

// Re-rendering rewrites a rendered file whose special mode bits changed
// (e.g. setuid) or that has an extra hardlink so atomic replacement clears
// the bit and breaks the link.
func TestInstallRepoRenderRewritesSpecialModeAndHardlinkedFiles(t *testing.T) {
	consumerHome(t)
	repo := gitRepo(t, "https://github.com/acme/widget.git")
	if err := os.MkdirAll(filepath.Join(repo, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	layout, roots := consumerRoots(t, repo)
	installUserCore(t, layout)
	opts := install.RepoRenderOptions{Runner: &install.FakeBDInit{}, SandboxHost: renderHost()}
	rep, err := install.InstallRepoRender(roots, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rendered) < 2 {
		t.Fatalf("rendered %d files, want at least 2", len(rep.Rendered))
	}
	setuidPath := filepath.Join(roots.RenderedRoot, filepath.FromSlash(rep.Rendered[0]))
	if err := os.Chmod(setuidPath, 0o644|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	hardlinkTarget := filepath.Join(roots.RenderedRoot, filepath.FromSlash(rep.Rendered[1]))
	hardlinkAlias := filepath.Join(roots.RepoHomeDir, "hardlink-alias")
	if err := os.Link(hardlinkTarget, hardlinkAlias); err != nil {
		t.Fatal(err)
	}

	if _, err := install.InstallRepoRender(roots, opts); err != nil {
		t.Fatal(err)
	}

	fiSetuid, err := os.Lstat(setuidPath)
	if err != nil {
		t.Fatal(err)
	}
	if fiSetuid.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || fiSetuid.Mode().Perm() != 0o644 {
		t.Errorf("setuid file mode after re-render = %v, want 0644 without special bits", fiSetuid.Mode())
	}
	fiTarget, err := os.Lstat(hardlinkTarget)
	if err != nil {
		t.Fatal(err)
	}
	fiAlias, err := os.Lstat(hardlinkAlias)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(fiTarget, fiAlias) {
		t.Errorf("hardlinked file was not replaced on re-render (still shares inode with %s)", hardlinkAlias)
	}
}
