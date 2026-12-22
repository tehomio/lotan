package install

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func realEntries(t *testing.T) []archive.Entry {
	t.Helper()
	entries, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("real payload has no entries")
	}
	return entries
}

func writeAt(t *testing.T, p string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func installAll(t *testing.T, tg Target, entries []archive.Entry) {
	t.Helper()
	for _, e := range entries {
		writeAt(t, tg.Path(e.Path), e.Content)
	}
}

// testHarnessDirs gives a test its own harness user directory, outside the scope root and never
// the real ~/.pi: Home is a fresh symlink-resolved temp dir and Pi is <Home>/.pi/agent (created
// on install, mode 0700).
func testHarnessDirs(t *testing.T) HarnessDirs {
	t.Helper()
	h, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return HarnessDirs{Pi: filepath.Join(h, ".pi", "agent"), Gemini: filepath.Join(h, ".gemini", "config"), Home: h}
}

func newInstall(t *testing.T) (Target, []archive.Entry) {
	t.Helper()
	entries := realEntries(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	installAll(t, tg, entries)
	return tg, entries
}

func mustVerify(t *testing.T, tg Target, entries []archive.Entry) Report {
	t.Helper()
	r, err := Verify(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func find(t *testing.T, r Report, p string) Asset {
	t.Helper()
	for _, a := range r.Assets {
		if a.Path == p {
			return a
		}
	}
	t.Fatalf("no asset %q in report", p)
	return Asset{}
}

// firstUnder returns the first entry whose path starts with prefix.
func firstUnder(t *testing.T, entries []archive.Entry, prefix string) archive.Entry {
	t.Helper()
	for _, e := range entries {
		if strings.HasPrefix(e.Path, prefix) {
			return e
		}
	}
	t.Fatalf("no payload entry under %q", prefix)
	return archive.Entry{}
}

func TestVerifyUnmodifiedInstallAllMatches(t *testing.T) {
	tg, entries := newInstall(t)
	for _, root := range payload.Roots() {
		found := false
		for _, e := range entries {
			if e.Path == root || strings.HasPrefix(e.Path, root+"/") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("payload root %q has no entries", root)
		}
	}
	r := mustVerify(t, tg, entries)
	if !r.Clean() {
		t.Fatalf("not clean: %+v", r.Counts())
	}
	if got := r.Counts(); got != (Counts{Matches: len(entries)}) {
		t.Fatalf("counts = %+v, want all %d matching", got, len(entries))
	}
}

func TestVerifyByteEditedAssetIsModified(t *testing.T) {
	tg, entries := newInstall(t)
	e := firstUnder(t, entries, ".lotan/skills/")
	edited := append([]byte(nil), e.Content...)
	if len(edited) == 0 {
		edited = []byte{0}
	} else {
		edited[0] ^= 0xff
	}
	writeAt(t, tg.Path(e.Path), edited)
	if got, _ := os.ReadFile(tg.Path(e.Path)); bytes.Equal(got, e.Content) {
		t.Fatal("fixture: file was not actually edited")
	}
	r := mustVerify(t, tg, entries)
	if got := r.Counts(); got != (Counts{Matches: len(entries) - 1, Modified: 1}) {
		t.Fatalf("counts = %+v", got)
	}
	if a := find(t, r, e.Path); a.State != Modified || a.Detail != "" {
		t.Fatalf("asset = %+v", a)
	}
	if r.Clean() {
		t.Fatal("drifted install is Clean")
	}
}

func TestVerifyDeletedAssetIsMissing(t *testing.T) {
	tg, entries := newInstall(t)
	e := firstUnder(t, entries, ".lotan/personas/")
	if err := os.Remove(tg.Path(e.Path)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tg.Path(e.Path)); !os.IsNotExist(err) {
		t.Fatal("fixture: file still exists")
	}
	r := mustVerify(t, tg, entries)
	if got := r.Counts(); got != (Counts{Matches: len(entries) - 1, Missing: 1}) {
		t.Fatalf("counts = %+v", got)
	}
	if a := find(t, r, e.Path); a.State != Missing {
		t.Fatalf("asset = %+v", a)
	}
}

func TestVerifyStrayFileIsUnexpected(t *testing.T) {
	for _, stray := range []string{".lotan/skills/stray.md", ".beads/formulas/lotan-old.formula.toml", ".beads/formulas/mol-lotan-old.formula.toml"} {
		t.Run(stray, func(t *testing.T) {
			tg, entries := newInstall(t)
			writeAt(t, tg.Path(stray), []byte("x"))
			if _, err := os.Stat(tg.Path(stray)); err != nil {
				t.Fatal("fixture: stray missing")
			}
			r := mustVerify(t, tg, entries)
			if got := r.Counts(); got != (Counts{Matches: len(entries), Unexpected: 1}) {
				t.Fatalf("counts = %+v", got)
			}
			if a := find(t, r, stray); a.State != Unexpected || a.Detail != "" {
				t.Fatalf("asset = %+v", a)
			}
		})
	}
}

// A payload source checkout holds user-only skill sources the repo scope never
// installs; verify skips them there but still flags them in a consumer repo.
func TestVerifyUserOnlySkillSourcesAreUnexpectedOnlyOutsideThePayloadSource(t *testing.T) {
	strays := []string{
		".lotan/skills/lotan-session-handoff.md",
		".lotan/skills/lotan-session-handoff/references/template.md",
	}
	for _, source := range []bool{false, true} {
		t.Run(fmt.Sprintf("payload source %v", source), func(t *testing.T) {
			// Install only non-user-only entries so the stray writes cannot overwrite an
			// expected payload entry (which would read Modified, not Unexpected).
			entries := slices.DeleteFunc(slices.Clone(realEntries(t)), func(e archive.Entry) bool {
				return adapters.IsUserOnlySkillPath(e.Path)
			})
			tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
			installAll(t, tg, entries)
			if source {
				writeAt(t, tg.Path(PayloadSourceMarker), []byte("package main\n"))
			}
			for _, p := range strays {
				writeAt(t, tg.Path(p), []byte("x"))
			}
			r := mustVerify(t, tg, entries)
			if !source {
				for _, p := range strays {
					if a := find(t, r, p); a.State != Unexpected {
						t.Errorf("%s = %+v, want Unexpected in a consumer repo", p, a)
					}
				}
				return
			}
			if !r.Clean() || r.Counts().Unexpected != 0 {
				t.Fatalf("payload source counts = %+v, want no Unexpected", r.Counts())
			}
		})
	}
}

func TestVerifyIgnoresForeignFormulasAndToolCaches(t *testing.T) {
	tg, entries := newInstall(t)
	foreign := []string{".beads/formulas/build.formula.toml", ".lotan/scripts/__pycache__/x.pyc", ".lotan/scripts/.venv/lib/y.py"}
	for _, f := range foreign {
		writeAt(t, tg.Path(f), []byte("x"))
		if _, err := os.Stat(tg.Path(f)); err != nil {
			t.Fatal("fixture missing", f)
		}
	}
	r := mustVerify(t, tg, entries)
	if !r.Clean() || r.Counts() != (Counts{Matches: len(entries)}) {
		t.Fatalf("counts = %+v", r.Counts())
	}
}

func TestVerifyIgnoresSkillEvalsAndTests(t *testing.T) {
	tg, entries := newInstall(t)
	for _, f := range []string{
		".lotan/skills/lotan-x/evals/evals.json",
		".lotan/skills/lotan-x/tests/test_grader.py",
		".lotan/workflows/lotan-y/evals/fixtures/bin/lotan",
		".lotan/workflows/lotan-y/tests/test_a.py",
	} {
		writeAt(t, tg.Path(f), []byte("x"))
	}
	stray := ".lotan/skills/lotan-x/references/stray.md"
	writeAt(t, tg.Path(stray), []byte("x"))
	r := mustVerify(t, tg, entries)
	if got := r.Counts(); got != (Counts{Matches: len(entries), Unexpected: 1}) {
		t.Fatalf("counts = %+v, assets = %+v", got, r.Assets)
	}
	if a := find(t, r, stray); a.State != Unexpected {
		t.Fatalf("asset = %+v", a)
	}
}

func TestVerifyNonRegularAtExpectedPathIsModified(t *testing.T) {
	tg, entries := newInstall(t)
	dirE := firstUnder(t, entries, ".lotan/skills/")
	linkE := firstUnder(t, entries, ".lotan/schemas/")
	if err := os.Remove(tg.Path(dirE.Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(dirE.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	twin := filepath.Join(tg.Root, "twin")
	writeAt(t, twin, linkE.Content) // identical content, so only the symlink-ness is drift
	if err := os.Remove(tg.Path(linkE.Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(twin, tg.Path(linkE.Path)); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(tg.Path(linkE.Path)); !bytes.Equal(got, linkE.Content) {
		t.Fatal("fixture: symlink target content should be identical")
	}
	r := mustVerify(t, tg, entries)
	if got := r.Counts(); got != (Counts{Matches: len(entries) - 2, Modified: 2}) {
		t.Fatalf("counts = %+v", got)
	}
	for _, p := range []string{dirE.Path, linkE.Path} {
		if a := find(t, r, p); a.State != Modified || a.Detail != "not a regular file" {
			t.Errorf("asset = %+v", a)
		}
	}
}

func TestVerifyNeverInstalledScopeIsAllMissing(t *testing.T) {
	entries := realEntries(t)
	r := mustVerify(t, Target{Scope: ScopeUser, Root: t.TempDir()}, entries)
	if got := r.Counts(); got != (Counts{Missing: len(entries)}) {
		t.Fatalf("counts = %+v", got)
	}
	if r.Clean() {
		t.Fatal("empty scope is Clean")
	}
}

func TestVerifyEmptyPayloadIsAnError(t *testing.T) {
	if r, err := Verify(Target{Scope: ScopeRepo, Root: t.TempDir()}, nil); err == nil {
		t.Fatalf("Verify(nil) = %+v, want error", r)
	}
	if (Report{}).Clean() {
		t.Fatal("empty report is Clean")
	}
}

func TestVerifyUnexpectedNonDirectoryAtRoot(t *testing.T) {
	tg, entries := newInstall(t)
	if err := os.RemoveAll(tg.Path(".lotan/schemas")); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(".lotan/schemas"), []byte("x"))
	r := mustVerify(t, tg, entries)
	if a := find(t, r, ".lotan/schemas"); a.State != Unexpected || a.Detail != "not a directory" {
		t.Fatalf("asset = %+v", a)
	}
	if c := r.Counts(); c.Unexpected != 1 || c.Missing == 0 || c.Modified != 0 {
		t.Fatalf("counts = %+v", c)
	}
}

type snapEntry struct {
	mode    fs.FileMode
	size    int64
	mtime   int64
	content string
}

func snapshot(t *testing.T, root string) map[string]snapEntry {
	t.Helper()
	out := map[string]snapEntry{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		s := snapEntry{mode: info.Mode(), size: info.Size(), mtime: info.ModTime().UnixNano()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			s.content, err = os.Readlink(p)
		case info.Mode().IsRegular():
			var b []byte
			b, err = os.ReadFile(p)
			s.content = string(b)
		}
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[rel] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestVerifyIsReadOnly(t *testing.T) {
	tg, entries := newInstall(t)
	edit := firstUnder(t, entries, ".lotan/skills/")
	del := firstUnder(t, entries, ".lotan/personas/")
	link := firstUnder(t, entries, ".lotan/schemas/")
	writeAt(t, tg.Path(edit.Path), []byte("edited"))
	if err := os.Remove(tg.Path(del.Path)); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(".lotan/skills/stray.md"), []byte("stray"))
	writeAt(t, tg.Path(".beads/formulas/build.formula.toml"), []byte("foreign"))
	if err := os.Remove(tg.Path(link.Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(edit.Path, tg.Path(link.Path)); err != nil {
		t.Fatal(err)
	}

	// Make the tree read-only so any write attempt fails loudly.
	var dirs []string
	err := filepath.WalkDir(tg.Root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else if d.Type().IsRegular() {
			return os.Chmod(p, 0o444)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chmod(dirs[i], 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
	})

	before := snapshot(t, tg.Root)
	r := mustVerify(t, tg, entries)
	after := snapshot(t, tg.Root)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("tree changed across Verify")
	}
	if got := r.Counts(); got.Modified != 2 || got.Missing != 1 || got.Unexpected != 1 || got.Matches != len(entries)-3 {
		t.Fatalf("fixture not drifted as built: %+v", got)
	}
}

func TestShadowedListsOnlyRepoCopiesOfPayloadFormulas(t *testing.T) {
	entries := realEntries(t)
	user := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	repo := Target{Scope: ScopeRepo, Root: t.TempDir()}
	installAll(t, user, entries)
	f := firstUnder(t, entries, ".beads/formulas/")
	writeAt(t, repo.Path(f.Path), []byte("edited, even"))
	writeAt(t, repo.Path(".beads/formulas/build.formula.toml"), []byte("foreign"))
	writeAt(t, repo.Path(firstUnder(t, entries, ".lotan/skills/").Path), []byte("not a formula"))

	got, err := Shadowed(user, repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{f.Path}) {
		t.Fatalf("Shadowed = %v, want [%s]", got, f.Path)
	}
	if same, err := Shadowed(user, user, entries); err != nil || same != nil {
		t.Fatalf("equal roots: %v, %v", same, err)
	}
	r := mustVerify(t, user, entries)
	if !r.Clean() {
		t.Fatalf("user scope not clean despite repo shadow: %+v", r.Counts())
	}
}

func TestVerifyStrayNonRegularEntryCarriesDetail(t *testing.T) {
	tg, entries := newInstall(t)
	stray := ".lotan/skills/stray-link.md"
	target := firstUnder(t, entries, ".lotan/skills/")
	if err := os.Symlink(tg.Path(target.Path), tg.Path(stray)); err != nil {
		t.Fatal(err)
	}
	r := mustVerify(t, tg, entries)
	if got := r.Counts(); got != (Counts{Matches: len(entries), Unexpected: 1}) {
		t.Fatalf("counts = %+v", got)
	}
	if a := find(t, r, stray); a.State != Unexpected || a.Detail != "not a regular file" {
		t.Fatalf("asset = %+v", a)
	}
}

func formulaEntries(names ...string) []archive.Entry {
	var es []archive.Entry
	for _, n := range names {
		es = append(es, archive.Entry{Path: ".beads/formulas/" + n, Content: []byte("x")})
	}
	return es
}

func TestShadowedCountsAnyTypeAtRepoPath(t *testing.T) {
	entries := formulaEntries("lotan-a.formula.toml", "lotan-b.formula.toml", "lotan-c.formula.toml")
	user := Target{Scope: ScopeUser, Root: t.TempDir()}
	repo := Target{Scope: ScopeRepo, Root: t.TempDir()}
	dir := filepath.Dir(repo.Path(entries[0].Path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "nowhere"), repo.Path(entries[0].Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(repo.Path(entries[1].Path), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := Shadowed(user, repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{entries[0].Path, entries[1].Path}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Shadowed = %v, want %v", got, want)
	}
}

func TestShadowedIsSorted(t *testing.T) {
	entries := formulaEntries("lotan-z.formula.toml", "lotan-m.formula.toml", "lotan-a.formula.toml")
	user := Target{Scope: ScopeUser, Root: t.TempDir()}
	repo := Target{Scope: ScopeRepo, Root: t.TempDir()}
	for _, e := range entries {
		writeAt(t, repo.Path(e.Path), []byte("y"))
	}
	got, err := Shadowed(user, repo, entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !sort.StringsAreSorted(got) {
		t.Fatalf("Shadowed = %v, want 3 sorted paths", got)
	}
}

// TestVerifySymlinkedRootIsOneUnexpectedAndNotWalked pins SEC-M2: a directory
// root that is a symlink is reported once, at the root, and never walked, so a
// link to a foreign tree cannot make verify traverse it.
func TestVerifySymlinkedRootIsOneUnexpectedAndNotWalked(t *testing.T) {
	tg, entries := newInstall(t)
	elsewhere := filepath.Join(t.TempDir(), "skills")
	if err := os.Rename(tg.Path(".lotan/skills"), elsewhere); err != nil {
		t.Fatal(err)
	}
	// A file the walk WOULD flag if it followed the link.
	writeAt(t, filepath.Join(elsewhere, "stray.md"), []byte("x"))
	if err := os.Symlink(elsewhere, tg.Path(".lotan/skills")); err != nil {
		t.Fatal(err)
	}
	r := mustVerify(t, tg, entries)
	if a := find(t, r, ".lotan/skills"); a.State != Unexpected || a.Detail != "symlink" {
		t.Fatalf("root asset = %+v, want unexpected (symlink)", a)
	}
	for _, a := range r.Assets {
		if a.State == Unexpected && a.Path != ".lotan/skills" {
			t.Errorf("walked through the symlinked root: %+v", a)
		}
	}
	// Entries behind the link are not judged through it: each is Modified.
	under := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/skills/") {
			under++
			if a := find(t, r, e.Path); a.State != Modified || a.Detail != "symlink in path" {
				t.Errorf("%s = %+v, want modified (symlink in path)", e.Path, a)
			}
		}
	}
	if under == 0 {
		t.Fatal("fixture has no entries under .lotan/skills/")
	}
	want := Counts{Matches: len(entries) - under, Modified: under, Unexpected: 1}
	if got := r.Counts(); got != want {
		t.Fatalf("counts = %+v, want %+v (entries behind the link are not judged through it)", got, want)
	}
	if r.Clean() {
		t.Fatal("a symlinked root is Clean")
	}
}

// denyAccess chmods p to 0o000 and restores mode on cleanup; it skips under
// root, where permission bits do not deny access.
func denyAccess(t *testing.T, p string, restore fs.FileMode) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: chmod 000 does not deny access, so the EACCES branch is unreachable")
	}
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, restore) })
}

// wantPermissionError asserts an EACCES error that names p, and no report.
func wantPermissionError(t *testing.T, r Report, err error, p string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want a permission error, got report with counts %+v", r.Counts())
	}
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), p) {
		t.Fatalf("err = %v, want EACCES naming %s", err, p)
	}
	if r.Assets != nil || r.Target != (Target{}) {
		t.Fatalf("an I/O error still returned a report: %+v", r)
	}
}

func TestVerifyLstatErrorIsReturned(t *testing.T) {
	tg, entries := newInstall(t)
	e := firstUnder(t, entries, ".lotan/personas/")
	denyAccess(t, filepath.Dir(tg.Path(e.Path)), 0o755)
	r, err := Verify(tg, entries)
	wantPermissionError(t, r, err, tg.Path(e.Path))
}

func TestVerifyOpenErrorIsReturned(t *testing.T) {
	tg, entries := newInstall(t)
	e := firstUnder(t, entries, ".lotan/skills/")
	denyAccess(t, tg.Path(e.Path), 0o644)
	r, err := Verify(tg, entries)
	wantPermissionError(t, r, err, tg.Path(e.Path))
}

func TestVerifyWalkErrorIsReturned(t *testing.T) {
	tg, entries := newInstall(t)
	sub := tg.Path(".lotan/skills/extra")
	writeAt(t, filepath.Join(sub, "x.md"), []byte("x"))
	denyAccess(t, sub, 0o755)
	r, err := Verify(tg, entries)
	wantPermissionError(t, r, err, tg.Path(".lotan/skills"))
}

func TestShadowedLstatErrorIsReturned(t *testing.T) {
	entries := formulaEntries("lotan-a.formula.toml")
	user := Target{Scope: ScopeUser, Root: t.TempDir()}
	repo := Target{Scope: ScopeRepo, Root: t.TempDir()}
	writeAt(t, repo.Path(entries[0].Path), []byte("y"))
	denyAccess(t, repo.Path(formulasRoot), 0o755)
	got, err := Shadowed(user, repo, entries)
	if err == nil || !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), repo.Path(entries[0].Path)) {
		t.Fatalf("Shadowed = %v, %v; want EACCES naming the repo path", got, err)
	}
	if got != nil {
		t.Fatalf("shadow list returned alongside an error: %v", got)
	}
}

// movedBehindLink moves dir to <TempDir>/deep/<base>, one level deeper than the
// link, and leaves a symlink at dir. It returns the new location.
func movedBehindLink(t *testing.T, dir, base string) string {
	t.Helper()
	deep := filepath.Join(t.TempDir(), "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(deep, base)
	if err := os.Rename(dir, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	return elsewhere
}

// harnessLinkFixture installs the real payload plus the synthetic harness entry,
// then replaces the harness extensions directory with a symlink to a directory
// holding the same tree plus a stray file. It asserts the kernel still reads the
// content through the link, so the fixture really diverges from the verdict.
func harnessLinkFixture(t *testing.T) (Target, []archive.Entry, string) {
	t.Helper()
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	elsewhere := movedBehindLink(t, filepath.Join(home, ".pi", "agent", "extensions"), "ext")
	writeAt(t, filepath.Join(elsewhere, "lotan", "stray.js"), []byte("x"))
	if b, err := os.ReadFile(tg.Path(synthHarnessEntry)); err != nil || !bytes.Equal(b, synthHarnessContent) {
		t.Fatalf("fixture: entry not readable through the link: %v", err)
	}
	if _, err := os.Stat(tg.Path(synthHarnessRoot + "/stray.js")); err != nil {
		t.Fatalf("fixture: stray not reachable through the link: %v", err)
	}
	return tg, entries, elsewhere
}

func wantHarnessLinkVerdicts(t *testing.T, r Report) {
	t.Helper()
	if a := find(t, r, synthHarnessEntry); a.State != Modified || a.Detail != "symlink in path" {
		t.Errorf("harness entry = %+v, want modified (symlink in path)", a)
	}
	if a := find(t, r, synthHarnessRoot); a.State != Unexpected || a.Detail != "symlink" {
		t.Errorf("harness root = %+v, want unexpected (symlink)", a)
	}
	for _, a := range r.Assets {
		if a.Path == legacyLotanPath {
			t.Errorf("unobservable legacy path reported behind symlink: %+v", a)
		}
		if a.Path == synthHarnessRoot+"/stray.js" {
			t.Errorf("read through the symlink: %+v", a)
		}
		if IsHarnessPath(a.Path) && a.Path != synthHarnessEntry && a.Path != synthHarnessRoot && a.Path != legacyLotanPath {
			t.Errorf("unexpected harness asset %+v", a)
		}
	}
	if r.Clean() {
		t.Error("report behind a symlink is Clean")
	}
}

func TestVerifyDoesNotFollowASymlinkedHarnessDirectory(t *testing.T) {
	tg, entries, elsewhere := harnessLinkFixture(t)
	wantHarnessLinkVerdicts(t, mustVerify(t, tg, entries))
	// Nothing behind the link is opened: denying it must not change the outcome.
	denyAccess(t, elsewhere, 0o755)
	wantHarnessLinkVerdicts(t, mustVerify(t, tg, entries))
}

// scopeLinkFixture replaces .lotan with a symlink to a tree holding the same
// content plus a stray skill.
func scopeLinkFixture(t *testing.T) (Target, []archive.Entry, string) {
	t.Helper()
	tg, entries := newInstall(t)
	e := firstUnder(t, entries, ".lotan/")
	elsewhere := movedBehindLink(t, tg.Path(".lotan"), "lotan")
	writeAt(t, filepath.Join(elsewhere, "skills", "stray.md"), []byte("x"))
	if b, err := os.ReadFile(tg.Path(e.Path)); err != nil || !bytes.Equal(b, e.Content) {
		t.Fatalf("fixture: %s not readable through the link: %v", e.Path, err)
	}
	if _, err := os.Stat(tg.Path(".lotan/skills/stray.md")); err != nil {
		t.Fatalf("fixture: stray not reachable through the link: %v", err)
	}
	return tg, entries, elsewhere
}

func wantScopeLinkVerdicts(t *testing.T, tg Target, entries []archive.Entry, r Report) {
	t.Helper()
	var want Counts
	linked := func(p string) bool { return strings.HasPrefix(p, ".lotan/") && !IsHarnessPath(p) }
	for _, e := range entries {
		a := find(t, r, e.Path)
		if linked(e.Path) {
			want.Modified++
			if a.State != Modified || a.Detail != "symlink in path" {
				t.Errorf("%s = %+v, want modified (symlink in path)", e.Path, a)
			}
		} else {
			want.Matches++
			if a.State != Matches {
				t.Errorf("%s = %+v, want matches", e.Path, a)
			}
		}
	}
	var roots []string
	for _, root := range payloadRoots() {
		if archive.IsFileRoot(root) || !linked(root) {
			continue
		}
		roots = append(roots, root)
		want.Unexpected++
		if a := find(t, r, root); a.State != Unexpected || a.Detail != "symlink" {
			t.Errorf("root %s = %+v, want unexpected (symlink)", root, a)
		}
	}
	if len(roots) == 0 {
		t.Fatal("no .lotan directory roots")
	}
	for _, a := range r.Assets {
		if a.Path == ".lotan/skills/stray.md" {
			t.Errorf("read through the symlink: %+v", a)
		}
		if a.State == Unexpected && !slices.Contains(roots, a.Path) {
			t.Errorf("unexpected asset not at a symlinked root: %+v", a)
		}
	}
	if got := r.Counts(); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

func TestVerifyDoesNotFollowASymlinkedScopeDirectory(t *testing.T) {
	tg, entries, elsewhere := scopeLinkFixture(t)
	wantScopeLinkVerdicts(t, tg, entries, mustVerify(t, tg, entries))
	denyAccess(t, elsewhere, 0o755)
	wantScopeLinkVerdicts(t, tg, entries, mustVerify(t, tg, entries))
}

func TestReconcileAgreesWithVerifyOnASymlinkedDirectory(t *testing.T) {
	t.Run("harness", func(t *testing.T) {
		tg, entries, elsewhere := harnessLinkFixture(t)
		before := snapshot(t, elsewhere)
		r := mustReconcile(t, tg, entries)
		i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry })
		if i < 0 || !strings.Contains(r.Refused[i].Reason, ".lotan/harness/pi/extensions is a symlink") {
			t.Fatalf("refused = %+v, want %s refused behind the symlink", r.Refused, synthHarnessEntry)
		}
		if slices.Contains(r.Written, synthHarnessEntry) {
			t.Error("harness entry reported written")
		}
		if a := find(t, r.After, synthHarnessEntry); a.State != Modified || a.Detail != "symlink in path" {
			t.Errorf("after = %+v, want modified (symlink in path)", a)
		}
		if !reflect.DeepEqual(snapshot(t, elsewhere), before) {
			t.Error("the tree behind the link changed")
		}
		if m := lstatMode(t, filepath.Dir(tg.Path(synthHarnessRoot))); m&fs.ModeSymlink == 0 {
			t.Error("link was replaced")
		}
	})
	t.Run("scope", func(t *testing.T) {
		tg, entries, elsewhere := scopeLinkFixture(t)
		before := snapshot(t, elsewhere)
		r := mustReconcile(t, tg, entries)
		for _, e := range entries {
			if !strings.HasPrefix(e.Path, ".lotan/") || IsHarnessPath(e.Path) {
				continue
			}
			i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == e.Path })
			if i < 0 || !strings.Contains(r.Refused[i].Reason, ".lotan is a symlink") {
				t.Errorf("%s refused = %+v, want .lotan is a symlink", e.Path, r.Refused)
			}
			if slices.Contains(r.Written, e.Path) {
				t.Errorf("%s reported written", e.Path)
			}
			if a := find(t, r.After, e.Path); a.State != Modified || a.Detail != "symlink in path" {
				t.Errorf("after %s = %+v", e.Path, a)
			}
		}
		if !reflect.DeepEqual(snapshot(t, elsewhere), before) {
			t.Error("the tree behind the link changed")
		}
		if m := lstatMode(t, tg.Path(".lotan")); m&fs.ModeSymlink == 0 {
			t.Error("link was replaced")
		}
	})
}

func TestVerifyScopeRootThroughSymlinkIsJudgedNormally(t *testing.T) {
	tg, entries := newInstall(t)
	deep := filepath.Join(t.TempDir(), "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(deep, "root")
	if err := os.Symlink(tg.Root, link); err != nil {
		t.Fatal(err)
	}
	r := mustVerify(t, Target{Scope: ScopeRepo, Root: link, Harness: tg.Harness}, entries)
	if !r.Clean() {
		t.Fatalf("counts = %+v, want clean through a symlinked destination root", r.Counts())
	}
}

// TestVerifyNonDirectoryIntermediateIsMissingWithDetail pins that an entry behind a
// regular file in a directory position is Missing with "not a directory in path" (the
// state stays Missing, so the scope's installed rule and counts are unchanged), while the
// file itself is an Unexpected root. Mutation: walkNoFollow folding dirNotDir back into
// walkAbsent turns every entry red (plain missing).
func TestVerifyNonDirectoryIntermediateIsMissingWithDetail(t *testing.T) {
	tg, entries := newInstall(t)
	if err := os.RemoveAll(tg.Path(".lotan/personas")); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(".lotan/personas"), []byte("x"))
	r := mustVerify(t, tg, entries)
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/personas/") {
			n++
			if a := find(t, r, e.Path); a.State != Missing || a.Detail != "not a directory in path" {
				t.Errorf("%s = %+v, want missing (not a directory in path)", e.Path, a)
			}
		}
	}
	if n == 0 {
		t.Fatal("fixture has no personas entries")
	}
	if a := find(t, r, ".lotan/personas"); a.State != Unexpected || a.Detail != "not a directory" {
		t.Errorf("root = %+v, want unexpected (not a directory)", a)
	}
}

// linkedDirFixture links link (inside the installed scope) to a populated
// directory outside it, one level deeper than the link, holding a file and a
// nested subdirectory with lotan-looking files. It proves the children are
// readable through the link so the test is not vacuous, and returns the target.
func linkedDirFixture(t *testing.T, tg Target, link, childName string) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "deep", "target")
	writeAt(t, filepath.Join(target, childName), []byte("x"))
	writeAt(t, filepath.Join(target, "nested", childName), []byte("y"))
	if err := os.MkdirAll(filepath.Dir(tg.Path(link)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, tg.Path(link)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{childName, "nested/" + childName} {
		if _, err := os.Stat(filepath.Join(tg.Path(link), c)); err != nil {
			t.Fatalf("fixture vacuous: %s not readable through the link: %v", c, err)
		}
	}
	return target
}

// wantOnlyLinkUnexpected asserts link is the one Unexpected asset (not a regular
// file), nothing behind it is reported, and every payload entry still Matches.
func wantOnlyLinkUnexpected(t *testing.T, r Report, entries []archive.Entry, link string) {
	t.Helper()
	if got := find(t, r, link); got.State != Unexpected || got.Detail != detailNotRegular {
		t.Fatalf("%s = %+v, want unexpected (%s)", link, got, detailNotRegular)
	}
	want := Counts{Matches: len(entries), Unexpected: 1}
	if got := r.Counts(); got != want {
		t.Fatalf("counts = %+v, want %+v; assets %+v", got, want, r.Assets)
	}
	for _, a := range r.Assets {
		if strings.HasPrefix(a.Path, link+"/") {
			t.Errorf("descended through the link: %+v", a)
		}
	}
}

// TestVerifySymlinkedSubdirectoryIsOneUnexpectedAndNeverDescended pins that a
// symlinked directory inside a walked root is one non-regular Unexpected asset:
// it is never opened, so an unreadable target cannot fail the verify either.
func TestVerifySymlinkedSubdirectoryIsOneUnexpectedAndNeverDescended(t *testing.T) {
	cases := []struct{ name, link, child string }{
		{"payload root", ".lotan/skills/linkdir", "stray.md"},
		{"formulas root", ".beads/formulas/lotan-linkdir", "lotan-stray.formula.toml"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tg, entries := newInstall(t)
			target := linkedDirFixture(t, tg, c.link, c.child)
			wantOnlyLinkUnexpected(t, mustVerify(t, tg, entries), entries, c.link)

			denyAccess(t, target, 0o755)
			r, err := Verify(tg, entries)
			if err != nil {
				t.Fatalf("verify read behind the link: %v", err)
			}
			wantOnlyLinkUnexpected(t, r, entries, c.link)
		})
	}
}

// TestVerifyTooDeepSubtreeIsOneUnexpected pins the depth cap: a directory chain
// deeper than maxWalkDepth is walked down to the cap and the first directory past it is
// one "too deep" Unexpected asset that is not opened. Mutations: dropping the cap lists
// y.md and no too-deep asset; ">=" for ">" makes d64 too deep and hides x.md.
func TestVerifyTooDeepSubtreeIsOneUnexpected(t *testing.T) {
	tg, entries := newInstall(t)
	names := make([]string, 70)
	for i := range names {
		names[i] = fmt.Sprintf("d%02d", i+1)
	}
	chain := func(n int) string { return ".lotan/skills/" + strings.Join(names[:n], "/") }
	if err := os.MkdirAll(tg.Path(chain(70)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(chain(64)+"/x.md"), []byte("x"))
	writeAt(t, tg.Path(chain(70)+"/y.md"), []byte("y"))
	if maxWalkDepth != 64 {
		t.Fatalf("fixture assumes maxWalkDepth 64, got %d", maxWalkDepth)
	}
	if fi, err := os.Stat(tg.Path(chain(70) + "/y.md")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("fixture: depth chain missing: %v", err)
	}
	r := mustVerify(t, tg, entries)
	if a := find(t, r, chain(64)+"/x.md"); a.State != Unexpected || a.Detail != "" {
		t.Errorf("x.md = %+v, want plain unexpected", a)
	}
	if a := find(t, r, chain(65)); a.State != Unexpected || a.Detail != "too deep" {
		t.Errorf("d65 = %+v, want unexpected (too deep)", a)
	}
	for _, a := range r.Assets {
		if strings.HasPrefix(a.Path, chain(65)+"/") {
			t.Errorf("walked past the cap: %+v", a)
		}
	}
	if got, want := r.Counts(), (Counts{Matches: len(entries), Unexpected: 2}); got != want {
		t.Errorf("counts = %+v, want %+v", got, want)
	}
}

// TestJudgeContentSizeMismatchSkipsHashing pins that a file whose size differs from the
// entry is Modified without being read. The files are write-only, so a read fails with
// EBADF: only the short-circuit yields (Modified, nil), and the equal-size control proves
// the hash path does read. Mutation: deleting the size check turns the mismatch subtest red.
func TestJudgeContentSizeMismatchSkipsHashing(t *testing.T) {
	e := archive.Entry{Path: ".lotan/skills/a.md", Content: []byte("hello")}
	open := func(t *testing.T, n int) *os.File {
		t.Helper()
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, bytes.Repeat([]byte("z"), n), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.Close(); err != nil {
				t.Errorf("I/O: %v", err)
			}
		})
		return f
	}
	t.Run("size mismatch", func(t *testing.T) {
		a, err := judgeContent(open(t, len(e.Content)+1), "p", e)
		if err != nil || a.State != Modified || a.Detail != "" {
			t.Errorf("got (%+v, %v), want (modified, nil)", a, err)
		}
	})
	t.Run("equal size still reads", func(t *testing.T) {
		if _, err := judgeContent(open(t, len(e.Content)), "p", e); err == nil {
			t.Error("equal-size write-only file hashed without a read error")
		}
	})
}

// TestOpenDirFailureReChecksENOTDIR pins that an ENOTDIR from a no-follow directory open
// is re-checked: a symlink is dirSymlink, a regular file dirNotDir, nothing dirAbsent,
// and a directory dirDirectory (a stale ENOTDIR the caller retries, never "not a
// directory"). Mutations: mapping ENOTDIR straight to dirAbsent turns the symlink and
// file cases red; answering dirNotDir for a directory turns the "real" case red.
func TestOpenDirFailureReChecksENOTDIR(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "real"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	pfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Close(pfd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	_, err = unix.Openat(pfd, "link", openDir, 0)
	if !errors.Is(err, unix.ENOTDIR) {
		t.Skipf("kernel reports %v, not ENOTDIR, for a no-follow open of a symlink", err)
	}
	for _, c := range []struct {
		name string
		err  error
		want dirKind
	}{
		{"link", err, dirSymlink},
		{"f", unix.ENOTDIR, dirNotDir},
		{"gone", unix.ENOTDIR, dirAbsent},
		{"real", unix.ENOTDIR, dirDirectory},
	} {
		if got, gerr := openDirFailure(pfd, c.name, c.err); gerr != nil || got != c.want {
			t.Errorf("openDirFailure(%q) = (%v, %v), want %v", c.name, got, gerr, c.want)
		}
	}
}

// badFd is a descriptor no *at call accepts (it is not AT_FDCWD on any platform), so
// a relative lookup through it fails with a real EBADF, as root too.
const badFd = -1

// TestOpenDirNoFollowReturnsRealErrors pins, without EACCES (so it runs as root), that
// an error other than ENOENT/ELOOP/ENOTDIR is returned with dirInvalid, never read as
// absent. Mutations: mapping a non-absent Fstatat error to dirAbsent in openDirNoFollow
// turns the first case red; returning dirAbsent from openDirFailure's default arm the
// second; treating a failed ENOTDIR re-stat as absent the third.
func TestOpenDirNoFollowReturnsRealErrors(t *testing.T) {
	if fd, kind, err := openDirNoFollow(badFd, "x"); !errors.Is(err, unix.EBADF) || kind != dirInvalid || fd != -1 {
		t.Errorf("openDirNoFollow(bad fd) = (%d, %v, %v), want (-1, dirInvalid, EBADF)", fd, kind, err)
	}
	dir := t.TempDir()
	pfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Close(pfd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	if kind, err := openDirFailure(pfd, "x", unix.EIO); !errors.Is(err, unix.EIO) || kind != dirInvalid {
		t.Errorf("openDirFailure(EIO) = (%v, %v), want (dirInvalid, EIO)", kind, err)
	}
	if kind, err := openDirFailure(badFd, "x", unix.ENOTDIR); !errors.Is(err, unix.EBADF) || kind != dirInvalid {
		t.Errorf("openDirFailure(ENOTDIR, bad fd) = (%v, %v), want (dirInvalid, EBADF)", kind, err)
	}
}

// TestOpenRootReturnsRealErrors pins, as root too, that openRoot returns a real lookup
// error naming the root rather than reporting the root absent. Mutation: openRoot
// treating an error from openDirNoFollow as absent turns it red.
func TestOpenRootReturnsRealErrors(t *testing.T) {
	fd, detail, err := openRoot(dirAt{fd: badFd}, "x", "/the/root")
	if !errors.Is(err, unix.EBADF) || !strings.Contains(err.Error(), "/the/root") || fd != -1 || detail != "" {
		t.Errorf("openRoot = (%d, %q, %v), want EBADF naming /the/root", fd, detail, err)
	}
}

// TestWalkErrorsArePropagated pins, as root too, that a real error (ENAMETOOLONG from a
// component longer than NAME_MAX) on the way to an entry or below a walked root is
// returned, not read as absent. Mutations: walkNoFollow returning walkAbsent on an error
// turns the walk case red; judgeEntry reporting Missing on a walk error the Verify case;
// descend reporting an error as unhandled the descend case.
func TestWalkErrorsArePropagated(t *testing.T) {
	long := strings.Repeat("n", 300)
	tg, entries := newInstall(t)
	if _, res, err := walkNoFollow(tg.Root, []string{".lotan", long}); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Errorf("walkNoFollow = (%v, %v), want ENAMETOOLONG", res, err)
	}
	p := ".lotan/" + long + "/x.md"
	if _, err := Verify(tg, append(slices.Clone(entries), archive.Entry{Path: p, Content: []byte("x")})); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Errorf("Verify = %v, want ENAMETOOLONG", err)
	}
	pfd, err := unix.Open(tg.Root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Close(pfd); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	w := unexpectedWalk{root: ".lotan", expected: map[string]archive.Entry{}}
	if _, handled, err := w.descend(pfd, long, long, 1); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Errorf("descend = (handled %v, %v), want ENAMETOOLONG", handled, err)
	}
}

// TestVerifyIntermediateOpenErrorIsReturned pins that a real error opening a directory
// on the way to a payload entry is returned, naming the path, not read as absent.
// Mutation: mapping a non-ENOENT Openat error to dirAbsent in openDirNoFollow turns it red.
func TestVerifyIntermediateOpenErrorIsReturned(t *testing.T) {
	tg, entries := newInstall(t)
	denyAccess(t, tg.Path(".lotan"), 0o755)
	r, err := Verify(tg, entries)
	wantPermissionError(t, r, err, tg.Path(".lotan"))
}

// TestVerifyRootOpenErrorIsReturned pins that an unopenable payload root directory is
// an error, not an absent root. Mutation: openRoot treating an error from
// openDirNoFollow as absent turns it red.
func TestVerifyRootOpenErrorIsReturned(t *testing.T) {
	tg, entries := newInstall(t)
	const root = ".lotan/zz-root"
	old := payloadRoots
	t.Cleanup(func() { payloadRoots = old })
	payloadRoots = func() []string { return append(slices.Clone(old()), root) }
	writeAt(t, tg.Path(root+"/f.md"), []byte("x"))
	denyAccess(t, tg.Path(root), 0o755)
	r, err := Verify(tg, entries)
	wantPermissionError(t, r, err, tg.Path(root))
}

func TestVerifyUserPiAgentsCatchesStrayLeavesSiblingUntouched(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	entries, err := ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	if r := instInstall(t, tg, entries); !r.OK() || !r.After.Clean() {
		t.Fatalf("install: %+v", r)
	}
	sibling := filepath.Join(home, ".pi", "agent", "agents", "custom.md")
	writeAt(t, sibling, []byte("user-owned custom agent\n"))
	if r := mustVerify(t, tg, entries); !r.Clean() {
		t.Fatalf("sibling user agent broke verify --user: %+v", r.Counts())
	}

	strayPi := adapters.UserPiAgentsRoot + "/stray.md"
	writeAt(t, tg.Path(strayPi), []byte("stray pi\n"))

	r := mustVerify(t, tg, entries)
	if r.Clean() {
		t.Fatal("stray user-scope Pi agent file passed verify --user")
	}
	if a := find(t, r, strayPi); a.State != Unexpected {
		t.Errorf("%s = %+v, want Unexpected", strayPi, a)
	}
	for _, a := range r.Assets {
		if strings.Contains(a.Path, "custom.md") {
			t.Errorf("sibling user agent reported: %+v", a)
		}
	}
}
