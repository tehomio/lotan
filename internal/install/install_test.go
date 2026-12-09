package install

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/payload/archive"
)

// instBare returns a Target on a genuinely bare root.
func instBare(t *testing.T) Target {
	t.Helper()
	root := t.TempDir()
	if n := dirCount(t, root); n != 0 {
		t.Fatalf("root not bare: %d entries", n)
	}
	return Target{Scope: ScopeRepo, Root: root, Harness: testHarnessDirs(t)}
}

func instInstall(t *testing.T, tg Target, entries []archive.Entry) ReconcileReport {
	t.Helper()
	r, err := Install(tg, entries)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertNoTemp(t, tg.Root) })
	return r
}

func instPaths(entries []archive.Entry) []string {
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Path)
	}
	sort.Strings(out)
	return out
}

type instSnap struct {
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
	Content string
	Ino     uint64
}

func instSnapshot(t *testing.T, root string) map[string]instSnap {
	t.Helper()
	out := map[string]instSnap{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		s := instSnap{Mode: fi.Mode(), Size: fi.Size(), ModTime: fi.ModTime(), Ino: fi.Sys().(*syscall.Stat_t).Ino}
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s.Content = string(b)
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

func TestInstallBareRootInstallsEverything(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	r := instInstall(t, tg, entries)
	if !r.Installed {
		t.Fatal("Installed false")
	}
	if want := instPaths(entries); !reflect.DeepEqual(r.Written, want) {
		t.Fatalf("written %v, want %v", r.Written, want)
	}
	if r.Refused == nil || len(r.Refused) != 0 || r.Unexpected == nil || len(r.Unexpected) != 0 {
		t.Fatalf("refused %#v unexpected %#v", r.Refused, r.Unexpected)
	}
	if !r.After.Clean() {
		t.Fatalf("after not clean: %+v", r.After)
	}
	for _, e := range entries {
		p := tg.Path(e.Path)
		if got := readFile(t, p); got != string(e.Content) {
			t.Errorf("%s content differs", e.Path)
		}
		if m := lstatMode(t, p); m != 0o644 {
			t.Errorf("%s mode %v, want 0644", e.Path, m)
		}
	}
	const harnessEntry = ".shachar/harness/pi/extensions/lotan/index.js"
	if !slices.Contains(r.Written, harnessEntry) {
		t.Errorf("written %v lacks %s", r.Written, harnessEntry)
	}
	if want := filepath.Join(tg.Harness.Pi, "extensions", "lotan", "index.js"); tg.Path(harnessEntry) != want {
		t.Errorf("harness entry at %s, want %s", tg.Path(harnessEntry), want)
	}
	wantAbsent(t, filepath.Join(tg.Root, ".shachar", "harness"))
	v, err := Verify(tg, entries)
	if err != nil || !v.Clean() {
		t.Fatalf("verify: %v %v", v, err)
	}
}

func TestInstallRerunIsANoOp(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	instInstall(t, tg, entries)
	before := instSnapshot(t, tg.Root)
	r := instInstall(t, tg, entries)
	if len(r.Written) != 0 || len(r.Refused) != 0 {
		t.Fatalf("rerun wrote %v refused %v", r.Written, r.Refused)
	}
	if after := instSnapshot(t, tg.Root); !reflect.DeepEqual(before, after) {
		t.Fatal("tree changed on rerun")
	}
}

func TestInstallRefusesSymlinkedTopDirOnBareRoot(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	outside := t.TempDir()
	link := tg.Path(".shachar")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	r := instInstall(t, tg, entries)
	refused := map[string]string{}
	for _, f := range r.Refused {
		refused[f.Path] = f.Reason
	}
	written := map[string]bool{}
	for _, w := range r.Written {
		written[w] = true
	}
	for _, e := range entries {
		switch {
		case IsHarnessPath(e.Path):
			// Harness entries install outside the scope root, so the .shachar
			// symlink does not touch them.
			if !written[e.Path] {
				t.Errorf("%s not written (refused %q)", e.Path, refused[e.Path])
			}
		case strings.HasPrefix(e.Path, ".shachar/"):
			if !strings.Contains(refused[e.Path], ".shachar is a symlink") {
				t.Errorf("%s: refusal %q", e.Path, refused[e.Path])
			}
		case strings.HasPrefix(e.Path, ".beads/formulas/"):
			if !written[e.Path] {
				t.Errorf("%s not written", e.Path)
			}
		}
	}
	if n := dirCount(t, outside); n != 0 {
		t.Errorf("outside has %d entries", n)
	}
	if lstatMode(t, link)&fs.ModeSymlink == 0 {
		t.Error("link replaced")
	}
}

func TestInstallRefusesSymlinkedMidPathOnBareRoot(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	outside := t.TempDir()
	if err := os.Mkdir(tg.Path(".shachar"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, tg.Path(".shachar/skills")); err != nil {
		t.Fatal(err)
	}
	r := instInstall(t, tg, entries)
	refused := map[string]string{}
	for _, f := range r.Refused {
		refused[f.Path] = f.Reason
	}
	written := map[string]bool{}
	for _, w := range r.Written {
		written[w] = true
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".shachar/skills/") {
			n++
			if !strings.Contains(refused[e.Path], "is a symlink") {
				t.Errorf("%s: refusal %q", e.Path, refused[e.Path])
			}
		} else if !written[e.Path] {
			t.Errorf("%s not written", e.Path)
		}
	}
	if n == 0 || len(r.Refused) != n {
		t.Errorf("refused %d, skills entries %d", len(r.Refused), n)
	}
	if c := dirCount(t, outside); c != 0 {
		t.Errorf("outside has %d entries", c)
	}
}

func TestInstallRefusesFileInDirectoryPositionOnBareRoot(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	writeAt(t, tg.Path(".beads"), []byte("i am a file"))
	r := instInstall(t, tg, entries)
	refused := map[string]string{}
	for _, f := range r.Refused {
		refused[f.Path] = f.Reason
	}
	written := map[string]bool{}
	for _, w := range r.Written {
		written[w] = true
	}
	for _, e := range entries {
		switch {
		case strings.HasPrefix(e.Path, ".beads/formulas/"):
			if !strings.Contains(refused[e.Path], ".beads is not a directory") {
				t.Errorf("%s: refusal %q", e.Path, refused[e.Path])
			}
		case strings.HasPrefix(e.Path, ".shachar/"):
			if !written[e.Path] {
				t.Errorf("%s not written", e.Path)
			}
		}
	}
	if got := readFile(t, tg.Path(".beads")); got != "i am a file" {
		t.Errorf(".beads changed: %q", got)
	}
}

func TestInstallOverwritesModifiedKeepsUnexpected(t *testing.T) {
	entries := realEntries(t)
	tg := instBare(t)
	instInstall(t, tg, entries)
	if len(entries) < 2 {
		t.Fatal("need two entries")
	}
	mod, gone := entries[0], entries[1]
	writeAt(t, tg.Path(mod.Path), []byte("tampered"))
	if err := os.Remove(tg.Path(gone.Path)); err != nil {
		t.Fatal(err)
	}
	const stray = ".shachar/skills/inst-stray.md"
	writeAt(t, tg.Path(stray), []byte("stray"))
	r := instInstall(t, tg, entries)
	want := []string{mod.Path, gone.Path}
	sort.Strings(want)
	if !reflect.DeepEqual(r.Written, want) {
		t.Fatalf("written %v, want %v", r.Written, want)
	}
	if !reflect.DeepEqual(r.Unexpected, []string{stray}) {
		t.Fatalf("unexpected %v", r.Unexpected)
	}
	if readFile(t, tg.Path(stray)) != "stray" {
		t.Error("stray changed")
	}
}

func TestInstallMissingRootIsAnError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	if _, err := Install(Target{Scope: ScopeRepo, Root: root}, realEntries(t)); err == nil {
		t.Fatal("want error")
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("root created: %v", err)
	}
}
