package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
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
	skill := ".shachar/skills/shachar-build.md"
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
		{"user", true, ScopeUser, resolvedHome, resolvedHome + "/" + skill, resolvedHome + "/" + formula},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Resolve(c.user, repo)
			if err != nil {
				t.Fatal(err)
			}
			harness := HarnessDirs{}
			if c.user {
				harness = HarnessDirs{Pi: resolvedHome + "/.pi/agent", Gemini: resolvedHome + "/.gemini/config", Home: resolvedHome}
			}
			if got != (Target{Scope: c.scope, Root: c.root, Harness: harness}) {
				t.Fatalf("Resolve = %+v, want {%s %s %+v}", got, c.scope, c.root, harness)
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
	if user.Harness.Pi != resolvedPi || user.Harness.Gemini != filepath.Join(user.Root, ".gemini", "config") {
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

func TestResolveUserRootIsTheHarnessHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", "")
	tg, err := Resolve(true, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if tg.Root == "" || tg.Root != tg.Harness.Home {
		t.Fatalf("Root = %q, Harness.Home = %q, want equal and non-empty", tg.Root, tg.Harness.Home)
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
	if got.Root != want || got.Root == link {
		t.Fatalf("Root = %q, want resolved %q (not link %q)", got.Root, want, link)
	}
}

func TestIsPayloadSourceNeedsTheGeneratorFile(t *testing.T) {
	marker := filepath.FromSlash(PayloadSourceMarker)
	source := t.TempDir()
	if err := os.MkdirAll(filepath.Join(source, filepath.Dir(marker)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, marker), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirMarker := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirMarker, marker), 0o755); err != nil {
		t.Fatal(err)
	}
	consumer := t.TempDir()
	if err := os.MkdirAll(filepath.Join(consumer, ".shachar", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		root string
		want bool
	}{
		{"source repository", source, true},
		{"marker is a directory", dirMarker, false},
		{"consumer repository", consumer, false},
		{"missing root", filepath.Join(consumer, "absent"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := IsPayloadSource(c.root); got != c.want {
				t.Fatalf("IsPayloadSource(%q) = %v, want %v", c.root, got, c.want)
			}
		})
	}
}
