package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestResolveMapsEachScopeToItsRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	resolvedHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	skill := ".lotan/skills/shachar-build.md"
	formula := ".beads/formulas/shachar-build.formula.toml"
	cases := []struct {
		name      string
		user      bool
		scope     Scope
		root      string
		wantSkill string
		wantForm  string
	}{
		{"repo", false, ScopeRepo, repo, repo + "/" + skill, repo + "/" + formula},
		{"user", true, ScopeUser, resolvedHome + "/.lotan/user-assets", resolvedHome + "/.lotan/user-assets/" + skill, resolvedHome + "/" + formula},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Resolve(c.user, repo)
			if err != nil {
				t.Fatal(err)
			}
			want := Target{Scope: c.scope, Root: c.root}
			if c.user {
				want.Harness = HarnessDirs{Pi: resolvedHome + "/.pi/agent", Gemini: resolvedHome + "/.gemini/config", Home: resolvedHome}
				want.FormulasDir = resolvedHome + "/.beads/formulas"
				want.UserLayerDir = resolvedHome + "/.lotan/overlay"
			}
			if got != want {
				t.Fatalf("Resolve = %+v, want %+v", got, want)
			}
			if p := got.Path(skill); p != c.wantSkill {
				t.Errorf("skill path = %q, want %q", p, c.wantSkill)
			}
			if p := got.Path(formula); p != c.wantForm {
				t.Errorf("formula path = %q, want %q", p, c.wantForm)
			}
		})
	}
}

func TestResolveRepoScopeHasNoHarnessDirectories(t *testing.T) {
	home, pi := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", pi)
	resolvedPi, err := filepath.EvalSymlinks(pi)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := Resolve(false, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if repo.Harness != (HarnessDirs{}) || len(repo.HarnessDestinations()) != 0 {
		t.Fatalf("repo scope Harness = %+v, destinations %v; want none", repo.Harness, repo.HarnessDestinations())
	}
	user, err := Resolve(true, "")
	if err != nil {
		t.Fatal(err)
	}
	if user.Harness.Pi != resolvedPi || user.Harness.Gemini != filepath.Join(user.Harness.Home, ".gemini", "config") {
		t.Fatalf("user scope Harness = %+v, destinations %v", user.Harness, user.HarnessDestinations())
	}
}

func TestResolveRefusesARelativeRepoRoot(t *testing.T) {
	for _, r := range []string{"", "rel/dir"} {
		if got, err := Resolve(false, r); err == nil {
			t.Errorf("Resolve(false, %q) = %+v, want error", r, got)
		}
	}
}

func TestResolveUserFailsWhenHomeIsUnresolvable(t *testing.T) {
	old := homeDir
	t.Cleanup(func() { homeDir = old })
	homeDir = func() (string, bool) { return "", false }
	got, err := Resolve(true, "/repo")
	if err == nil {
		t.Fatalf("Resolve(true) = %+v, want error", got)
	}
	if want := "user scope: the home directory cannot be resolved"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestResolveUserDanglingHomeIsAWrappedError(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(filepath.Join(base, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	_, err = Resolve(true, "/repo")
	if !errors.Is(err, fspath.ErrDanglingSymlink) || !strings.HasPrefix(err.Error(), "user scope: ") {
		t.Fatalf("Resolve(true) error = %v, want a wrapped dangling-symlink error prefixed \"user scope: \"", err)
	}
	tg, err := Resolve(false, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if tg.Harness != (HarnessDirs{}) {
		t.Fatalf("repo-scope Harness = %+v, want zero", tg.Harness)
	}
}

func TestResolveUserRootIsTheUserCoreRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", "")
	tg, err := Resolve(true, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if tg.Harness.Home == "" || tg.Root != filepath.Join(tg.Harness.Home, ".lotan", "user-assets") {
		t.Fatalf("Root = %q, Harness.Home = %q, want <home>/.lotan/user-assets", tg.Root, tg.Harness.Home)
	}
}

// A home whose core root would need shell quoting is refused, naming the
// path, before anything is written.
func TestResolveTargetRefusesAnUnsafeHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "a b")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	for _, resolve := range []func() (Target, error){
		func() (Target, error) { return ResolveTarget(config.UserLayout(home)) },
		func() (Target, error) { return Resolve(true, "") },
	} {
		if tg, err := resolve(); err == nil || !strings.Contains(err.Error(), home) {
			t.Fatalf("user target = %+v, %v; want a refusal naming %s", tg, err, home)
		}
	}
	tg := Target{Scope: ScopeUser, Root: filepath.Join(home, ".lotan", "user-assets"), Harness: HarnessDirs{Home: home},
		FormulasDir: filepath.Join(home, ".beads", "formulas"), UserLayerDir: filepath.Join(home, ".lotan", "overlay")}
	if _, err := ExpectedEntries(tg); err == nil {
		t.Fatal("ExpectedEntries accepted a core root with a space")
	}
	if _, err := Install(tg, []archive.Entry{{Path: ".lotan/skills/x.md", Content: []byte("x")}}); err == nil {
		t.Fatal("Install accepted a core root with a space")
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("home holds %v (%v) after the refusals; want nothing written", entries, err)
	}
}

func TestResolveUserResolvesSymlinkedHome(t *testing.T) {
	real := t.TempDir()
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "home-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	got, err := Resolve(true, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Harness.Home != want || got.Root != filepath.Join(want, ".lotan", "user-assets") {
		t.Fatalf("Root = %q, want resolved %q (not link %q)", got.Root, want, link)
	}
}

func TestIsPayloadSourceNeedsTheGeneratorFileAndTheLotanRemote(t *testing.T) {
	marker := filepath.FromSlash(PayloadSourceMarker)
	repo := func(origin string, withMarker bool) string {
		root := t.TempDir()
		gitRun(t, root, "init", "-q")
		if origin != "" {
			gitRun(t, root, "remote", "add", "origin", origin)
		}
		if withMarker {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(marker)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, marker), []byte("package main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	for _, c := range []struct {
		name string
		root string
		want bool
	}{
		{"source repository", repo("https://github.com/tehomio/lotan.git", true), true},
		{"forged marker", repo("https://github.com/someone/else.git", true), false},
		{"marker without a remote", repo("", true), false},
		{"remote without the marker", repo("git@github.com:tehomio/lotan.git", false), false},
		{"missing root", filepath.Join(t.TempDir(), "absent"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := IsPayloadSource(c.root); got != c.want {
				t.Fatalf("IsPayloadSource(%q) = %v, want %v", c.root, got, c.want)
			}
		})
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
