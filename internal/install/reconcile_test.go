package install

import (
	"errors"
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
	"github.com/tehomio/lotan/internal/payload/archive"
)

func mustReconcile(t *testing.T, tg Target, entries []archive.Entry) ReconcileReport {
	t.Helper()
	r, err := Reconcile(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertNoTemp(t, tg.Root) })
	return r
}

func assertNoTemp(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err == nil && strings.Contains(p, ".shachar-tmp-") {
			t.Errorf("temp residue: %s", p)
		}
		return nil
	})
}

func entryAt(t *testing.T, entries []archive.Entry, prefix string) []archive.Entry {
	t.Helper()
	var out []archive.Entry
	for _, e := range entries {
		if strings.HasPrefix(e.Path, prefix) {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no payload entries under %s", prefix)
	}
	return out
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lstatMode(t *testing.T, p string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

func dirCount(t *testing.T, p string) int {
	t.Helper()
	des, err := os.ReadDir(p)
	if err != nil {
		t.Fatal(err)
	}
	return len(des)
}

func TestReconcileRestoresMissingAndModified(t *testing.T) {
	tg, entries := newInstall(t)
	a, b := entries[0], entries[len(entries)-1]
	if err := os.Remove(tg.Path(a.Path)); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(b.Path), []byte("x"))
	r := mustReconcile(t, tg, entries)
	want := []string{a.Path, b.Path}
	sort.Strings(want)
	if !r.Installed || !reflect.DeepEqual(r.Written, want) || len(r.Refused) != 0 || !r.OK() || !r.After.Clean() {
		t.Fatalf("report = %+v, want written %v", r, want)
	}
	for _, e := range []archive.Entry{a, b} {
		if readFile(t, tg.Path(e.Path)) != string(e.Content) {
			t.Errorf("%s content not restored", e.Path)
		}
	}
}

func TestReconcileEmptyRootWritesNothing(t *testing.T) {
	entries := realEntries(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	r := mustReconcile(t, tg, entries)
	if r.Installed || r.Written == nil || r.Refused == nil || len(r.Written) != 0 || len(r.Refused) != 0 {
		t.Fatalf("report = %+v", r)
	}
	if n := dirCount(t, tg.Root); n != 0 {
		t.Fatalf("root has %d entries, want 0", n)
	}
	if n := dirCount(t, tg.Harness.Home); n != 0 {
		t.Fatalf("harness home has %d entries, want 0", n)
	}
}

func TestReconcileRefusesMidPathSymlink(t *testing.T) {
	tg, entries := newInstall(t)
	outside := t.TempDir()
	skills := tg.Path(".shachar/skills")
	if err := os.RemoveAll(skills); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, skills); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, tg, entries)
	under := entryAt(t, entries, ".shachar/skills/")
	if len(r.Refused) != len(under) || r.OK() {
		t.Fatalf("refused %d, want %d (OK=%v)", len(r.Refused), len(under), r.OK())
	}
	for _, f := range r.Refused {
		if !strings.HasPrefix(f.Path, ".shachar/skills/") || !strings.Contains(f.Reason, ".shachar/skills is a symlink") {
			t.Errorf("refusal %+v", f)
		}
	}
	if n := dirCount(t, outside); n != 0 {
		t.Errorf("outside dir has %d entries", n)
	}
	if lstatMode(t, skills)&fs.ModeSymlink == 0 {
		t.Error("link was replaced")
	}
	if len(r.Written) != 0 {
		t.Errorf("written %v, want none", r.Written)
	}
}

func TestReconcileRefusesLeafSymlink(t *testing.T) {
	tg, entries := newInstall(t)
	e := entries[0]
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tg.Path(e.Path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, tg.Path(e.Path)); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, tg, entries)
	if !reflect.DeepEqual(r.Refused, []Refusal{{Path: e.Path, Reason: "not a regular file; left in place"}}) {
		t.Fatalf("refused = %+v", r.Refused)
	}
	if readFile(t, secret) != "secret" || lstatMode(t, tg.Path(e.Path))&fs.ModeSymlink == 0 {
		t.Error("symlink leaf was written through or replaced")
	}
}

func TestReconcileRefusesFileInDirectoryPosition(t *testing.T) {
	tg, entries := newInstall(t)
	dir := tg.Path(".shachar/personas")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, tg, entries)
	under := entryAt(t, entries, ".shachar/personas/")
	if len(r.Refused) != len(under) {
		t.Fatalf("refused %d, want %d", len(r.Refused), len(under))
	}
	for _, f := range r.Refused {
		if !strings.Contains(f.Reason, ".shachar/personas is not a directory") {
			t.Errorf("refusal %+v", f)
		}
	}
	if readFile(t, dir) != "file" {
		t.Error("file was modified")
	}
}

func TestReconcileModePreservation(t *testing.T) {
	tg, entries := newInstall(t)
	a, b := entries[0], entries[len(entries)-1]
	if err := os.Chmod(tg.Path(a.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAt(t, tg.Path(a.Path), []byte("changed"))
	if err := os.Remove(tg.Path(b.Path)); err != nil {
		t.Fatal(err)
	}
	old := setUmask(0o077) // the written mode must not depend on umask
	defer setUmask(old)
	mustReconcile(t, tg, entries)
	if readFile(t, tg.Path(a.Path)) != string(a.Content) {
		t.Error("content not restored")
	}
	if m := lstatMode(t, tg.Path(a.Path)).Perm(); m != 0o755 {
		t.Errorf("existing mode = %o, want 755", m)
	}
	if m := lstatMode(t, tg.Path(b.Path)).Perm(); m != 0o644 {
		t.Errorf("new mode = %o, want 644", m)
	}
}

func TestReconcileDropsGroupOtherWriteOnRewrite(t *testing.T) {
	tg, entries := newInstall(t)
	a := entries[0]
	writeAt(t, tg.Path(a.Path), []byte("changed"))
	if err := os.Chmod(tg.Path(a.Path), 0o666); err != nil {
		t.Fatal(err)
	}
	old := setUmask(0)
	defer setUmask(old)
	r := mustReconcile(t, tg, entries)
	if len(r.Written) != 1 || r.Written[0] != a.Path {
		t.Fatalf("written = %v, want [%s]", r.Written, a.Path)
	}
	if m := lstatMode(t, tg.Path(a.Path)).Perm(); m != 0o644 {
		t.Errorf("rewritten mode = %o, want 644 (group/other write cleared)", m)
	}
}

func TestReconcileListsUnexpectedAndKeepsIt(t *testing.T) {
	tg, entries := newInstall(t)
	stray := ".shachar/skills/stray.md"
	writeAt(t, tg.Path(stray), []byte("mine"))
	r := mustReconcile(t, tg, entries)
	if !reflect.DeepEqual(r.Unexpected, []string{stray}) {
		t.Fatalf("unexpected = %v", r.Unexpected)
	}
	if readFile(t, tg.Path(stray)) != "mine" {
		t.Error("stray file touched")
	}
}

func TestReconcileRecreatesMissingDirectories(t *testing.T) {
	tg, entries := newInstall(t)
	if err := os.RemoveAll(tg.Path(".shachar/adapters")); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, tg, entries)
	if !r.OK() || !r.After.Clean() {
		t.Fatalf("report = %+v", r)
	}
	if readFile(t, tg.Path(".shachar/adapters/adapter.toml")) == "" {
		t.Error("adapter.toml empty")
	}
	if m := lstatMode(t, tg.Path(".shachar/adapters")).Perm(); m != 0o755 {
		t.Errorf("dir mode = %o, want 755", m)
	}
}

func TestReconcileRootThroughSymlinkIsAllowed(t *testing.T) {
	tg, entries := newInstall(t)
	if err := os.Remove(tg.Path(entries[0].Path)); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(tg.Root, link); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, Target{Scope: ScopeRepo, Root: link, Harness: tg.Harness}, entries)
	if !r.OK() || !r.After.Clean() {
		t.Fatalf("report = %+v", r)
	}
}

func TestReconcileErrorsOnVerifyFailure(t *testing.T) {
	if _, err := Reconcile(Target{Root: t.TempDir()}, nil); err == nil {
		t.Fatal("want error for empty payload")
	}
}

func setUmask(m int) int { return unix.Umask(m) }

// adapterPath is a rendered harness adapter: a payload-shaped entry that lies
// outside payload.Roots(), so it must never decide whether a scope is installed.
const adapterPath = ".agents/agents/zz.md"

var adapterContent = []byte("x\n")

// withAdapter is the real payload plus one synthetic adapter entry.
func withAdapter(t *testing.T) []archive.Entry {
	t.Helper()
	return append(realEntries(t), archive.Entry{Path: adapterPath, Content: adapterContent})
}

// TestReconcileIgnoresAdapterOnlyScope: a scope holding only a committed
// adapter whose content matches (so it would have judged Matches) is not an
// install. The adapter file is really on disk with the entry's content.
func TestReconcileIgnoresAdapterOnlyScope(t *testing.T) {
	entries := withAdapter(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	writeAt(t, tg.Path(adapterPath), adapterContent)
	r := mustReconcile(t, tg, entries)
	if r.Installed || len(r.Written) != 0 || len(r.Refused) != 0 || r.After.Assets != nil {
		t.Fatalf("report = %+v, want not installed and nothing written", r)
	}
	if readFile(t, tg.Path(adapterPath)) != string(adapterContent) {
		t.Error("adapter touched")
	}
	if _, err := os.Lstat(filepath.Join(tg.Root, ".shachar")); !os.IsNotExist(err) {
		t.Errorf(".shachar created or unexpected error: %v", err)
	}
}

// TestReconcileAdapterDoesNotBlockPayloadInstall: with one real payload entry
// present, the scope is installed; the adapter is then also restored to Matches.
func TestReconcileAdapterDoesNotBlockPayloadInstall(t *testing.T) {
	entries := withAdapter(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	writeAt(t, tg.Path(adapterPath), adapterContent)
	writeAt(t, tg.Path(entries[0].Path), entries[0].Content)
	r := mustReconcile(t, tg, entries)
	if !r.Installed || !r.OK() || !r.After.Clean() {
		t.Fatalf("report = %+v, want installed and clean", r)
	}
	for _, a := range r.After.Assets {
		if a.State != Matches {
			t.Errorf("%s state %v after reconcile, want Matches", a.Path, a.State)
		}
	}
}

// TestInstallWritesAdapterIntoFreshScope: a fresh install writes the adapter
// entry (creating its .agents/agents directories) alongside the payload.
func TestInstallWritesAdapterIntoFreshScope(t *testing.T) {
	entries := withAdapter(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	r, err := Install(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertNoTemp(t, tg.Root) })
	if !r.Installed || !r.OK() || !r.After.Clean() {
		t.Fatalf("report = %+v, want installed and clean", r)
	}
	if !slices.Contains(r.Written, adapterPath) {
		t.Fatalf("written %v, want it to contain %s", r.Written, adapterPath)
	}
	if got := readFile(t, tg.Path(adapterPath)); got != string(adapterContent) {
		t.Errorf("adapter content = %q", got)
	}
	if fi, err := os.Stat(tg.Path(".agents/agents")); err != nil || !fi.IsDir() {
		t.Errorf(".agents/agents not created: %v", err)
	}
}

// installedWithAdapter is an installed scope (every real payload entry at its
// content) whose adapter path holds content instead of the adapter entry.
func installedWithAdapter(t *testing.T, content string) (Target, []archive.Entry) {
	t.Helper()
	entries := withAdapter(t)
	tg := Target{Scope: ScopeRepo, Root: t.TempDir(), Harness: testHarnessDirs(t)}
	for _, e := range entries {
		if e.Path != adapterPath {
			writeAt(t, tg.Path(e.Path), e.Content)
		}
	}
	writeAt(t, tg.Path(adapterPath), []byte(content))
	return tg, entries
}

// TestReconcileRefusesUserAuthoredAdapter: a file at a rendered adapter path
// without the generated marker is not shachar-owned (bead tevel-m9zu6.193):
// Reconcile refuses it and leaves it byte-for-byte in place.
func TestReconcileRefusesUserAuthoredAdapter(t *testing.T) {
	const mine = "my own agent\n"
	tg, entries := installedWithAdapter(t, mine)
	r := mustReconcile(t, tg, entries)
	want := []Refusal{{Path: adapterPath, Reason: reasonNotOwned}}
	if !r.Installed || r.OK() || !reflect.DeepEqual(r.Refused, want) || len(r.Written) != 0 {
		t.Fatalf("report = %+v, want only %v refused", r, want)
	}
	if got := readFile(t, tg.Path(adapterPath)); got != mine {
		t.Errorf("adapter overwritten: %q", got)
	}
}

// TestReconcileOverwritesMarkedAdapter: a stale or edited rendering that still
// carries the generated marker is shachar-owned and is restored.
func TestReconcileOverwritesMarkedAdapter(t *testing.T) {
	tg, entries := installedWithAdapter(t, adapters.GeneratedMarker+"\nstale\n")
	r := mustReconcile(t, tg, entries)
	if !r.OK() || !reflect.DeepEqual(r.Written, []string{adapterPath}) || !r.After.Clean() {
		t.Fatalf("report = %+v, want %s written and clean", r, adapterPath)
	}
}

// TestReconcileMarkerRuleSparesPayloadEntries: the marker rule is for adapter
// paths only; a modified payload entry (which never carries the marker) is
// still overwritten.
func TestReconcileMarkerRuleSparesPayloadEntries(t *testing.T) {
	tg, entries := installedWithAdapter(t, string(adapterContent))
	e := entries[0]
	writeAt(t, tg.Path(e.Path), []byte("local edit"))
	r := mustReconcile(t, tg, entries)
	if !r.OK() || !reflect.DeepEqual(r.Written, []string{e.Path}) {
		t.Fatalf("report = %+v, want %s written", r, e.Path)
	}
}

// TestInstallOverwritesUserAuthoredAdapter: Install (init, which shows the
// overwrite and asks first) still writes over an unmarked adapter path.
func TestInstallOverwritesUserAuthoredAdapter(t *testing.T) {
	tg, entries := installedWithAdapter(t, "my own agent\n")
	r, err := Install(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	if !r.OK() || !reflect.DeepEqual(r.Written, []string{adapterPath}) || !r.After.Clean() {
		t.Fatalf("report = %+v, want %s written and clean", r, adapterPath)
	}
}

func TestIsAdapterPath(t *testing.T) {
	cases := map[string]bool{
		".agents/agents/architect.md":       true,
		".agents/skills/shachar-x/SKILL.md": true,
		".beads/formulas/a.formula.toml":    false,
		".shachar/adapters/adapter.toml":    false,
		".shachar/harness/pi/extensions/x":  false,
	}
	for p, want := range cases {
		if got := isAdapterPath(p); got != want {
			t.Errorf("isAdapterPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestInPayloadRoots(t *testing.T) {
	cases := map[string]bool{
		".shachar/adapters/adapter.toml": true,
		".shachar/adapters/templates/x":  true,
		".shachar/adapters/src/x":        false,
		".shachar/skills":                false,
		".beads/formulas/a":              true,
		".agents/skills/x/SKILL.md":      false,
		".agents/agents/zz.md":           false,
	}
	for p, want := range cases {
		if got := inPayloadRoots(p); got != want {
			t.Errorf("inPayloadRoots(%q) = %v, want %v", p, got, want)
		}
	}
}

// TestOpenChildDirReturnsRealErrors pins, as root too, that a real lookup error is
// returned with no fd and no refusal. Mutation: mapping an *fspath.OpError to a
// refusal in openChildDir turns it red.
func TestOpenChildDirReturnsRealErrors(t *testing.T) {
	fd, refusal, err := openChildDir(badFd, "x", "p/x", 0o755)
	if !errors.Is(err, unix.EBADF) || fd != -1 || refusal != "" {
		t.Errorf("openChildDir(bad fd) = (%d, %q, %v), want (-1, \"\", EBADF)", fd, refusal, err)
	}
}
