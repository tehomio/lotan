package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// renderedOnly returns the expected entries that are not payload archive entries: the rendered adapters.
func renderedOnly(t *testing.T) []archive.Entry {
	t.Helper()
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range base {
		have[e.Path] = true
	}
	all, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	var out []archive.Entry
	for _, e := range all {
		if !have[e.Path] {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		t.Fatal("fixture: no rendered adapters")
	}
	return out
}

// writeEntries lays entries down under the target's root.
func writeEntries(t *testing.T, root func(string) string, entries []archive.Entry) {
	t.Helper()
	for _, e := range entries {
		p := root(e.Path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, e.Content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// assertWritten fails unless every path is among written.
func assertWritten(t *testing.T, written, paths []string) {
	t.Helper()
	got := map[string]bool{}
	for _, w := range written {
		got[w] = true
	}
	for _, p := range paths {
		if !got[p] {
			t.Errorf("%s not written: %v", p, written)
		}
	}
}

func assertArchitectAdapter(t *testing.T, repo string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repo, ".agents/agents/architect.md"))
	if err != nil || !strings.HasPrefix(string(b), "---\nname: \"architect\"\n") ||
		!strings.Contains(string(b), adapters.GeneratedMarker) {
		t.Fatalf("architect adapter: %v\n%s", err, b)
	}
}

func TestInitRetiresLegacyPersonaEvenWhenReplacementMatches(t *testing.T) {
	initSeams(t, false, initFailReader{t})
	repo, _ := initScopeEnv(t, false)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	const old = ".pi/agents/architect.md"
	writeEntries(t, func(p string) string { return filepath.Join(repo, p) },
		[]archive.Entry{{Path: old, Content: []byte(adapters.GeneratedMarker)}})
	if code, _, e := runCapture(t, "--repo", repo, "init"); code != exitUsage {
		t.Fatalf("retirement without consent: %d %s", code, e)
	}
	if _, err := os.Stat(filepath.Join(repo, old)); err != nil {
		t.Fatal(err)
	}
	if code, d, e := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes")); code != exitOK || d.AlreadyInstalled || len(d.Written) != 0 {
		t.Fatalf("retirement-only init: %d %+v %s", code, d, e)
	}
	if _, err := os.Lstat(filepath.Join(repo, old)); !os.IsNotExist(err) {
		t.Fatalf("legacy persona was not retired: %v", err)
	}
}

func TestInitWritesRenderedAdaptersAndVerifyPasses(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitOK || !d.OK {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	assertWritten(t, d.Written, []string{".agents/agents/architect.md", ".agents/skills/lotan-build/SKILL.md"})
	assertArchitectAdapter(t, repo)
	all, _ := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	c, p := runVerifyJSON(t, repo, false)
	if c != exitOK || !p.OK {
		t.Fatalf("verify = %d %+v", c, p)
	}
	wantCounts(t, p.Counts, len(all), 0, 0, 0)
}

// The user scope holds the payload and only the private skill lifecycle
// wrappers: repo adapters are repo-relative and their bodies read ".lotan/..."
// from cwd. HOME starts with the payload
// installed and one file damaged, so the old repo-shaped set WOULD write
// rendered adapters there; init, verify and update must not. (The
// harness bundle legitimately lives at <home>/.pi/agent, so ".pi" itself is
// not checked.)
func TestUserScopeHoldsNoAdapters(t *testing.T) {
	repo, home := initBare(t)
	if code, d, errs := initJSON(t, initArgv(repo, true, []string{"--json"}, "--yes")); code != exitOK ||
		len(d.Written) != initPayloadLen(t, true) {
		t.Fatalf("init --user code=%d stderr=%q doc=%+v", code, errs, d)
	}
	assertNoAdapterPaths(t, home)
	if _, err := os.Stat(filepath.Join(home, ".pi", "agent", "extensions", "lotan", "index.js")); err != nil {
		t.Errorf("harness entry missing from the home tree: %v", err)
	}
	base, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	code, p := runVerifyJSON(t, repo, true)
	if code != exitOK || !p.OK {
		t.Fatalf("verify --user = %d %+v", code, p)
	}
	wantCounts(t, p.Counts, initPayloadLen(t, true), 0, 0, 0)
	damaged := targetFor(t, repo, true).Path(base[0].Path)
	if err := os.WriteFile(damaged, []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	if d := updateDecodeAssets(t, out); code != exitOK || len(d.Written) != 1 {
		t.Fatalf("update code=%d stderr=%q doc=%+v", code, errs, d)
	}
	assertNoAdapterPaths(t, home)
}

// The user render lives outside any repository: `lotan skill lint` on each
// rendered lifecycle wrapper lints the owned pair (the wrapper and the
// canonical source its absolute pointer names under the user core root), and
// the pair lints clean, so no link may reach a repo-root file.
func TestUserScopeRenderedLifecycleWrappersLintAsOwnedPairs(t *testing.T) {
	repo, home := initBare(t)
	if code, _, errs := initJSON(t, initArgv(repo, true, []string{"--json"}, "--yes")); code != exitOK {
		t.Fatalf("init --user code=%d stderr=%q", code, errs)
	}
	assertNoAdapterPaths(t, home)
	for _, name := range adapters.UserScopeSkills {
		wrapper := filepath.Join(home, ".lotan", "user-assets", "rendered", ".agents", "skills", name, "SKILL.md")
		code, out, errs := runCapture(t, "--json", "skill", "lint", wrapper)
		if code != exitOK {
			t.Errorf("lint %s: code=%d stderr=%q out=%s", name, code, errs, out)
			continue
		}
		var doc struct {
			Kind   string
			Errors int
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Errors != 0 || doc.Kind != "owned pair" {
			t.Errorf("lint %s: kind=%q errors=%d err=%v out=%s", name, doc.Kind, doc.Errors, err, out)
		}
	}
}

func assertNoAdapterPaths(t *testing.T, root string) {
	t.Helper()
	for _, rel := range []string{".pi/agents", ".agents"} {
		if _, err := os.Lstat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Errorf("user scope got %s: %v", rel, err)
		}
	}
}

func TestInitRerunAfterRenderedAdaptersIsANoOp(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	if c, _, e := runCapture(t, initArgv(repo, false, nil, "--yes")...); c != exitOK {
		t.Fatalf("first init %d %s", c, e)
	}
	old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := filepath.WalkDir(repo, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	}); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, repo)
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitOK || !d.AlreadyInstalled || len(d.Written) != 0 {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if !reflect.DeepEqual(before, snapshot(t, repo)) {
		t.Fatal("re-run changed the filesystem")
	}
}

// A scope that holds only committed rendered adapters is not "installed" for update, but init installs everything.
func TestRenderedAdaptersAloneAreNotInstalled(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	writeEntries(t, targetFor(t, repo, false).Path, renderedOnly(t))
	before := snapshot(t, repo)
	code, out, errs := runCapture(t, "--repo", repo, "--json", "update", "--assets-only")
	d := updateDecodeAssets(t, out)
	if code != exitOK || d.Installed || len(d.Written) != 0 {
		t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
	}
	if !reflect.DeepEqual(before, snapshot(t, repo)) {
		t.Fatal("update wrote into a scope holding only adapters")
	}
	all, _ := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	code, id, errs := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitOK || id.AlreadyInstalled || len(id.Written) != len(all)-len(renderedOnly(t)) {
		t.Fatalf("init code=%d stderr=%q doc=%+v", code, errs, id)
	}
	if c, p := runVerifyJSON(t, repo, false); c != exitOK {
		t.Fatalf("verify = %d %+v", c, p)
	}
}

func TestInitRefusesSymlinkedPersonaDir(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, ".agents/agents")); err != nil {
		t.Fatal(err)
	}
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitDrift || d.OK {
		t.Fatalf("code=%d err=%q doc=%+v", code, errs, d)
	}
	assertPersonasRefused(t, d)
	for _, w := range d.Written {
		if strings.HasPrefix(w, ".agents/agents/") {
			t.Errorf("wrote %s through the link", w)
		}
	}
	if !initEmpty(t, outside) {
		t.Error("write escaped through the symlink")
	}
}

// assertPersonasRefused fails unless every rendered persona adapter is among d.Refused.
func assertPersonasRefused(t *testing.T, d initDocument) {
	t.Helper()
	refused := map[string]bool{}
	for _, r := range d.Refused {
		refused[r.Path] = true
	}
	n := 0
	for _, e := range renderedOnly(t) {
		if strings.HasPrefix(e.Path, ".agents/agents/") {
			n++
			if !refused[e.Path] {
				t.Errorf("%s not refused", e.Path)
			}
		}
	}
	if n == 0 {
		t.Fatal("fixture: no persona adapters")
	}
}
