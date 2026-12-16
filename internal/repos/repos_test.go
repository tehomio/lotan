package repos_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/repos"
)

var now = time.Date(2026, 12, 16, 21, 0, 0, 0, time.UTC)

// setup isolates HOME and returns its canonical path.
func setup(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { // fspath refuses a group-writable home
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// newRepo creates a Git checkout dir/name with the given origin ("" for none) and returns its layout.
func newRepo(t *testing.T, dir, name, origin string) config.Layout {
	t.Helper()
	root := filepath.Join(dir, name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", origin}} {
		if args[0] == "remote" && origin == "" {
			continue
		}
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func TestTouchUpsertsAndPreservesAliasesAndAutostart(t *testing.T) {
	home := setup(t)
	l := newRepo(t, t.TempDir(), "lotan", "git@github.com:TehomIO/Lotan.git")

	e, err := repos.Touch(l, now)
	if err != nil {
		t.Fatal(err)
	}
	if e.Key != l.RepoKey || e.Root != l.RepoRoot || e.OwnerRepo != "tehomio/lotan" || e.Basename != "lotan" {
		t.Fatalf("unexpected entry %+v", e)
	}
	if _, err := repos.SetAlias(home, l.RepoKey, "lot"); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.SetAutostart(home, l.RepoKey, true); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	e, err = repos.Touch(l, later)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Aliases) != 1 || e.Aliases[0] != "lot" || !e.Autostart || !e.LastSeen.Equal(later) {
		t.Fatalf("touch lost state: %+v", e)
	}
	info, err := os.Stat(config.ReposIndexPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("repos.json mode %v, want 0600", info.Mode().Perm())
	}
}

func TestAliasesAreGloballyUnique(t *testing.T) {
	home := setup(t)
	work := t.TempDir()
	a := newRepo(t, work, "a", "")
	b := newRepo(t, work, "b", "")
	for _, l := range []config.Layout{a, b} {
		if _, err := repos.Touch(l, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repos.SetAlias(home, a.RepoKey, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.SetAlias(home, a.RepoKey, "x"); err != nil {
		t.Fatalf("re-adding own alias: %v", err)
	}
	_, err := repos.SetAlias(home, b.RepoKey, "x")
	if err == nil || !strings.Contains(err.Error(), a.RepoRoot) {
		t.Fatalf("want conflict naming %s, got %v", a.RepoRoot, err)
	}
	if _, err := repos.SetAlias(home, b.RepoKey, "bad/alias"); err == nil {
		t.Fatal("invalid alias accepted")
	}
	if _, err := repos.RemoveAlias(home, a.RepoKey, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.SetAlias(home, b.RepoKey, "x"); err != nil {
		t.Fatalf("alias not freed by RemoveAlias: %v", err)
	}
	if _, err := repos.SetAlias(home, strings.Repeat("0", 64), "y"); !errors.Is(err, repos.ErrNotRegistered) {
		t.Fatalf("want ErrNotRegistered, got %v", err)
	}
}

func TestRemoveAndList(t *testing.T) {
	home := setup(t)
	work := t.TempDir()
	a := newRepo(t, work, "a", "")
	b := newRepo(t, work, "b", "")
	if list, err := repos.List(home); err != nil || len(list) != 0 {
		t.Fatalf("empty registry: %v %v", list, err)
	}
	for _, l := range []config.Layout{b, a} {
		if _, err := repos.Touch(l, now); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := repos.List(home)
	if len(list) != 2 || list[0].Root != a.RepoRoot {
		t.Fatalf("list not sorted by root: %+v", list)
	}
	if err := repos.Remove(home, a.RepoKey); err != nil {
		t.Fatal(err)
	}
	if list, _ = repos.List(home); len(list) != 1 || list[0].Key != b.RepoKey {
		t.Fatalf("remove failed: %+v", list)
	}
}

func TestConcurrentWritersKeepEveryAliasAndPermissions(t *testing.T) {
	home := setup(t)
	work := t.TempDir()
	const n = 8
	layouts := make([]config.Layout, n)
	for i := range layouts {
		layouts[i] = newRepo(t, work, fmt.Sprintf("r%d", i), "")
	}
	var wg sync.WaitGroup
	errc := make(chan error, 2*n)
	for i, l := range layouts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := repos.Touch(l, now); err != nil {
				errc <- err
				return
			}
			_, err := repos.SetAlias(home, l.RepoKey, fmt.Sprintf("alias%d", i))
			errc <- err
		}()
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		if err != nil {
			t.Fatal(err)
		}
	}
	list, err := repos.List(home)
	if err != nil || len(list) != n {
		t.Fatalf("list: %d entries, err %v", len(list), err)
	}
	for _, e := range list {
		if len(e.Aliases) != 1 {
			t.Fatalf("lost alias: %+v", e)
		}
	}
	info, _ := os.Stat(config.ReposIndexPath(home))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
}

func TestCorruptIndexIsReadErrorButRewrittenByWrite(t *testing.T) {
	home := setup(t)
	l := newRepo(t, t.TempDir(), "r", "")
	if _, err := repos.Touch(l, now); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ReposIndexPath(home), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.List(home); err == nil {
		t.Fatal("corrupt index read without error")
	}
	if _, err := repos.Touch(l, now); err != nil {
		t.Fatal(err)
	}
	if list, err := repos.List(home); err != nil || len(list) != 1 {
		t.Fatalf("not rewritten: %v %v", list, err)
	}
}

func TestParseOriginOwnerRepo(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:TehomIO/lotan.git":         "tehomio/lotan",
		"ssh://git@github.com/tehomio/lotan.git":   "tehomio/lotan",
		"ssh://git@host:2222/tehomio/lotan":        "tehomio/lotan",
		"https://github.com/tehomio/lotan.git":     "tehomio/lotan",
		"https://github.com/tehomio/lotan/":        "tehomio/lotan",
		"https://user:tok@github.com/Acme/App.git": "acme/app",
		"github.com:acme/app":                      "acme/app",
		"/srv/git/lotan.git":                       "",
		"file:///srv/git/acme/lotan.git":           "",
		"https://gitlab.com/group/sub/lotan.git":   "",
		"https://github.com/lotan.git":             "",
		"":                                         "",
	} {
		if got := repos.ParseOriginOwnerRepo(in); got != want {
			t.Errorf("ParseOriginOwnerRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveOrderAndAmbiguity(t *testing.T) {
	home := setup(t)
	work := t.TempDir()
	lotan := newRepo(t, work, "lotan", "git@github.com:acme/lotan.git")
	appA := newRepo(t, filepath.Join(work, "a"), "app", "https://github.com/acme/app.git")
	appB := newRepo(t, filepath.Join(work, "b"), "app", "https://github.com/acme/app.git")
	for _, l := range []config.Layout{lotan, appA, appB} {
		if _, err := repos.Touch(l, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repos.SetAlias(home, lotan.RepoKey, "lot"); err != nil {
		t.Fatal(err)
	}
	// Run from a directory where none of the relative names exist.
	t.Chdir(t.TempDir())

	for target, want := range map[string]string{
		lotan.RepoRoot: repos.SourcePath,
		lotan.RepoKey:  repos.SourceKey,
		"lot":          repos.SourceAlias,
		"ACME/Lotan":   repos.SourceOwnerRepo,
		"lotan":        repos.SourceBasename,
	} {
		got, err := repos.Resolve(home, target)
		if err != nil || got.Source != want || got.Root != lotan.RepoRoot {
			t.Errorf("Resolve(%q) = %+v, %v; want %s -> %s", target, got, err, want, lotan.RepoRoot)
		}
	}

	for _, target := range []string{"app", "acme/app"} {
		_, err := repos.Resolve(home, target)
		if !errors.Is(err, repos.ErrAmbiguous) ||
			!strings.Contains(err.Error(), appA.RepoRoot) || !strings.Contains(err.Error(), appB.RepoRoot) {
			t.Errorf("Resolve(%q) = %v; want ambiguity naming both roots", target, err)
		}
	}
	// A path still disambiguates.
	if got, err := repos.Resolve(home, appB.RepoRoot); err != nil || got.Root != appB.RepoRoot {
		t.Errorf("path resolve: %+v %v", got, err)
	}
	_, err := repos.Resolve(home, "nope")
	if !errors.Is(err, repos.ErrUnknown) || !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("miss: %v", err)
	}
	if _, err := repos.Resolve(home, "~nobody/x"); err == nil {
		t.Error("~otheruser accepted")
	}
}

func TestResolveExistingDirectoryBeatsRegisteredName(t *testing.T) {
	home := setup(t)
	l := newRepo(t, t.TempDir(), "lotan", "")
	if _, err := repos.Touch(l, now); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "lotan"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	got, err := repos.Resolve(home, "lotan")
	if err != nil || got.Source != repos.SourcePath {
		t.Fatalf("got %+v, %v; want path", got, err)
	}
}
