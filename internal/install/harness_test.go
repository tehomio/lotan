package install

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// The synthetic harness root and entry these tests install. They are
// independent of the real payload: harnessEnv adds the root to payloadRoots.
const (
	synthHarnessRoot  = ".lotan/harness/pi/extensions/lotan"
	synthHarnessEntry = synthHarnessRoot + "/index.js"
)

var synthHarnessContent = []byte("export default function () {}\n")

// harnessEnv points HOME at a fresh temporary directory, clears
// PI_CODING_AGENT_DIR, and adds the synthetic harness root to payloadRoots.
// It returns the symlink-resolved home.
func harnessEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(harnessEnvPi, "")
	old := payloadRoots
	t.Cleanup(func() { payloadRoots = old })
	payloadRoots = func() []string {
		r := slices.Clone(old())
		if !slices.Contains(r, synthHarnessRoot) {
			r = append(r, synthHarnessRoot)
		}
		return r
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// withHarness is the real payload with any real harness entries removed (the
// real payload may already carry the harness root) plus the synthetic harness
// entry, so these tests stay independent of the real payload.
func withHarness(t *testing.T) []archive.Entry {
	t.Helper()
	entries := slices.DeleteFunc(slices.Clone(realEntries(t)), func(e archive.Entry) bool { return IsHarnessPath(e.Path) })
	return append(entries, archive.Entry{Path: synthHarnessEntry, Content: synthHarnessContent})
}

// resolveScope resolves a scope; the repo scope gets a fresh repository root.
func resolveScope(t *testing.T, user bool) Target {
	t.Helper()
	tg, err := Resolve(user, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func wantAbsent(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Errorf("%s exists or unexpected error: %v", p, err)
	}
}

func TestIsHarnessPath(t *testing.T) {
	for p, want := range map[string]bool{
		synthHarnessEntry:                               true,
		".lotan/harness/pi/x":                           true,
		".lotan/harness/pi/":                            false,
		".lotan/harness/pi":                             false,
		".lotan/harness/other/x":                        false,
		".lotan/skills/shachar-build.md":                false,
		".pi/agent/extensions/x.js":                     false,
		".shachar/harness/pi/extensions/lotan/index.js": false,
	} {
		if got := IsHarnessPath(p); got != want {
			t.Errorf("IsHarnessPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestSplitAndPathMapHarnessEntries(t *testing.T) {
	tg := Target{Scope: ScopeUser, Root: "/home", Harness: HarnessDirs{Pi: "/h/.pi/agent"}}
	if root, rel := tg.Split(synthHarnessEntry); root != "/h/.pi/agent" || rel != "extensions/lotan/index.js" {
		t.Errorf("Split(harness) = %q, %q", root, rel)
	}
	if root, rel := tg.Split(".lotan/skills/a.md"); root != "/home" || rel != ".lotan/skills/a.md" {
		t.Errorf("Split(scope) = %q, %q", root, rel)
	}
	if p := tg.Path(synthHarnessEntry); p != "/h/.pi/agent/extensions/lotan/index.js" {
		t.Errorf("Path(harness) = %q", p)
	}
	if p := (Target{Root: "/repo"}).Path(synthHarnessEntry); p != "" {
		t.Errorf("Path on an unresolved harness = %q, want empty", p)
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset roots belong to the user scope
func TestResolveHarnessDirHonoursTheOverrideForTheUserScopeOnly(t *testing.T) {
	home := harnessEnv(t)
	repo, user := resolveScope(t, false), resolveScope(t, true)
	want := filepath.Join(home, ".pi", "agent")
	if repo.Harness != (HarnessDirs{}) || user.Harness.Pi != want {
		t.Fatalf("Harness = %+v / %q, want zero for the repo scope and %q for the user scope", repo.Harness, user.Harness.Pi, want)
	}

	t.Setenv(harnessEnvPi, "relative/agent")
	if got := resolveScope(t, true).Harness.Pi; got != want {
		t.Errorf("relative PI_CODING_AGENT_DIR: Harness.Pi = %q, want the default %q", got, want)
	}

	abs := filepath.Join(home, "elsewhere", "agent")
	t.Setenv(harnessEnvPi, abs)
	if got := resolveScope(t, true).Harness.Pi; got != abs {
		t.Errorf("absolute PI_CODING_AGENT_DIR: Harness.Pi = %q, want %q", got, abs)
	}
}

// destination: the user scope writes the harness entry at its destination,
// never under the scope root, creating the directories 0700.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset roots belong to the user scope
func TestInstallWritesHarnessEntryAtItsDestination(t *testing.T) {
	for _, user := range []bool{true} {
		t.Run("user", func(t *testing.T) {
			home := harnessEnv(t)
			tg := resolveScope(t, user)
			r := instInstall(t, tg, withHarness(t))
			if !r.OK() || !r.After.Clean() {
				t.Fatalf("report = %+v, want ok and clean", r)
			}
			if !slices.Contains(r.Written, synthHarnessEntry) {
				t.Errorf("written %v, want the payload-relative %s", r.Written, synthHarnessEntry)
			}
			dest := filepath.Join(home, ".pi", "agent", "extensions", "lotan", "index.js")
			if got := readFile(t, dest); got != string(synthHarnessContent) {
				t.Errorf("destination content = %q", got)
			}
			wantAbsent(t, filepath.Join(tg.Root, ".lotan", "harness"))
			for _, d := range []string{".pi", ".pi/agent", ".pi/agent/extensions", ".pi/agent/extensions/lotan"} {
				if m := lstatMode(t, filepath.Join(home, d)); !m.IsDir() || m.Perm() != 0o700 {
					t.Errorf("%s mode = %v, want a 0700 directory", d, m)
				}
			}
		})
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset roots belong to the user scope
func TestInstallHonoursAnAbsolutePiDirAndIgnoresARelativeOne(t *testing.T) {
	home := harnessEnv(t)
	abs := filepath.Join(t.TempDir(), "custom", "agent")
	t.Setenv(harnessEnvPi, abs)
	tg := resolveScope(t, true)
	instInstall(t, tg, withHarness(t))
	if got := readFile(t, filepath.Join(abs, "extensions", "lotan", "index.js")); got != string(synthHarnessContent) {
		t.Errorf("redirected content = %q", got)
	}
	wantAbsent(t, filepath.Join(home, ".pi"))

	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv(harnessEnvPi, "rel")
	tg = resolveScope(t, true)
	instInstall(t, tg, withHarness(t))
	if got := readFile(t, filepath.Join(home, ".pi", "agent", "extensions", "lotan", "index.js")); got != string(synthHarnessContent) {
		t.Errorf("default-destination content = %q", got)
	}
	wantAbsent(t, filepath.Join(cwd, "rel"))
}

// judgements: matches, missing after deletion, modified after an edit.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset roots belong to the user scope
func TestVerifyJudgesHarnessEntryAtItsDestination(t *testing.T) {
	harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	dest := tg.Path(synthHarnessEntry)

	if a := find(t, mustVerify(t, tg, entries), synthHarnessEntry); a.State != Matches {
		t.Fatalf("installed: %+v, want matches", a)
	}
	if err := os.WriteFile(dest, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if a := find(t, mustVerify(t, tg, entries), synthHarnessEntry); a.State != Modified {
		t.Errorf("edited: %+v, want modified", a)
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if a := find(t, mustVerify(t, tg, entries), synthHarnessEntry); a.State != Missing {
		t.Errorf("deleted: %+v, want missing", a)
	}
}

// confinement: only the root's own destination directory is judged; the rest
// of the harness user directory is never reported.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness roots are judged only in their own directory
func TestVerifyConfinesHarnessUnexpectedToTheRootDirectory(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	agent := filepath.Join(home, ".pi", "agent")
	writeAt(t, filepath.Join(agent, "extensions", "lotan", "stray.js"), []byte("x"))
	writeAt(t, filepath.Join(agent, "settings.json"), []byte("{}"))
	writeAt(t, filepath.Join(agent, "extensions", "other", "index.js"), []byte("y"))

	r := mustVerify(t, tg, entries)
	if a := find(t, r, synthHarnessRoot+"/stray.js"); a.State != Unexpected {
		t.Errorf("stray: %+v, want unexpected", a)
	}
	for _, a := range r.Assets {
		if IsHarnessPath(a.Path) && a.Path != synthHarnessEntry && a.Path != synthHarnessRoot+"/stray.js" {
			t.Errorf("reported %+v outside the harness root", a)
		}
	}
}

// An unreadable sibling of the root proves verify never walks outside it
// (skipped as root, where permission bits deny nothing).
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness roots are judged only in their own directory
func TestVerifyNeverReadsOutsideTheHarnessRoot(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	agent := filepath.Join(home, ".pi", "agent")
	writeAt(t, filepath.Join(agent, "extensions", "other", "index.js"), []byte("y"))
	denyAccess(t, filepath.Join(agent, "extensions", "other"), 0o755)
	denyAccess(t, agent, 0o700)
	// The root itself must stay reachable: restore search permission on the
	// path down to it only.
	if err := os.Chmod(agent, 0o100); err != nil {
		t.Fatal(err)
	}
	if !mustVerify(t, tg, entries).Clean() {
		t.Error("verify not clean with only unreadable siblings around the harness root")
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#An unresolved harness directory still fails the user scope
func TestVerifyReportsAnUnresolvedHarnessEntryMissing(t *testing.T) {
	harnessEnv(t)
	tg := Target{Scope: ScopeUser, Root: t.TempDir()}
	if a := find(t, mustVerify(t, tg, withHarness(t)), synthHarnessEntry); a.State != Missing {
		t.Errorf("unresolved harness entry %+v, want missing", a)
	}
}

// not-installed: a never-installed scope holding only the harness entry is not
// an install, and verify still reads it as never installed.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness assets never make a scope installed
func TestReconcileHarnessEntryAloneIsNotAnInstall(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	writeAt(t, tg.Path(synthHarnessEntry), synthHarnessContent)
	before := snapshot(t, home)

	r := mustReconcile(t, tg, entries)
	if r.Installed || len(r.Written) != 0 || len(r.Refused) != 0 {
		t.Fatalf("report = %+v, want not installed and nothing written", r)
	}
	if after := snapshot(t, home); !reflect.DeepEqual(after, before) {
		t.Errorf("reconcile changed the tree:\nbefore %v\nafter  %v", before, after)
	}
	v := mustVerify(t, tg, entries)
	if a := find(t, v, synthHarnessEntry); a.State != Matches {
		t.Fatalf("harness entry %+v, want matches", a)
	}
	if !NeverInstalled(v) {
		t.Error("NeverInstalled = false, want true: only the harness entry is present")
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness assets never make a scope installed
func TestHarnessAssetAloneLeavesNeverInstalledUserScopeUninstalled(t *testing.T) {
	harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	writeAt(t, tg.Path(synthHarnessEntry), synthHarnessContent)
	r := mustReconcile(t, tg, entries)
	if r.Installed || len(r.Written) != 0 {
		t.Fatalf("report = %+v, want nothing written and not installed", r)
	}
	if !NeverInstalled(mustVerify(t, tg, entries)) {
		t.Error("NeverInstalled = false, want true")
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness assets never make a scope installed
func TestNeverInstalledIgnoresOnlyHarnessAssets(t *testing.T) {
	for name, c := range map[string]struct {
		assets []Asset
		want   bool
	}{
		"all missing":         {[]Asset{{Path: "a", State: Missing}}, true},
		"harness present":     {[]Asset{{Path: "a", State: Missing}, {Path: synthHarnessEntry, State: Matches}}, true},
		"harness stray":       {[]Asset{{Path: "a", State: Missing}, {Path: synthHarnessRoot + "/x", State: Unexpected}}, true},
		"scope asset present": {[]Asset{{Path: "a", State: Modified}}, false},
		"scope stray":         {[]Asset{{Path: "a", State: Missing}, {Path: "b", State: Unexpected}}, false},
		"only harness assets": {[]Asset{{Path: synthHarnessEntry, State: Missing}}, false},
		"no assets":           {nil, false},
	} {
		if got := NeverInstalled(Report{Assets: c.assets}); got != c.want {
			t.Errorf("%s: NeverInstalled = %v, want %v", name, got, c.want)
		}
	}
}

// symlink: a symlinked harness extension directory is refused and nothing is
// written through it.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset writes follow the asset write rules
func TestInstallRefusesSymlinkedHarnessDirectory(t *testing.T) {
	for _, link := range []string{"extensions", "extensions/lotan"} {
		t.Run(link, func(t *testing.T) {
			home := harnessEnv(t)
			tg := resolveScope(t, true)
			elsewhere := t.TempDir()
			at := filepath.Join(home, ".pi", "agent", filepath.FromSlash(link))
			if err := os.MkdirAll(filepath.Dir(at), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(elsewhere, at); err != nil {
				t.Fatal(err)
			}
			r := instInstall(t, tg, withHarness(t))
			i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry })
			if i < 0 || !strings.Contains(r.Refused[i].Reason, "symlink") ||
				!strings.Contains(r.Refused[i].Reason, ".lotan/harness/pi/"+link) {
				t.Fatalf("refused = %+v, want %s refused as a symlink at its payload path", r.Refused, synthHarnessEntry)
			}
			if slices.Contains(r.Written, synthHarnessEntry) {
				t.Error("harness entry reported written")
			}
			if n := dirCount(t, elsewhere); n != 0 {
				t.Errorf("%d entries written through the symlink", n)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset writes follow the asset write rules
func TestOpenHarnessRootRefusesASymlinkComponent(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	fd, refusal, err := openHarnessRoot(filepath.Join(base, "link", "agent"), nil)
	if err != nil || fd != -1 || !strings.Contains(refusal, "symlink") {
		t.Fatalf("openHarnessRoot = %d, %q, %v; want a symlink refusal", fd, refusal, err)
	}
	if _, refusal, _ := openHarnessRoot("rel", nil); refusal == "" {
		t.Error("relative harness directory accepted")
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#An unresolved harness directory still fails the user scope
func TestReconcileRefusesHarnessEntryOnUnresolvedTarget(t *testing.T) {
	harnessEnv(t)
	root := t.TempDir()
	tg := Target{Scope: ScopeUser, Root: root}
	r := instInstall(t, tg, withHarness(t))
	i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry })
	if i < 0 || r.Refused[i].Reason != reasonHarnessUnresolved {
		t.Fatalf("refused = %+v, want %s refused as unresolved", r.Refused, synthHarnessEntry)
	}
	wantAbsent(t, filepath.Join(root, ".lotan", "harness"))
}

// refresh: an installed scope's modified, then deleted, harness entry is
// restored at its destination.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness assets never make a scope installed
func TestReconcileRefreshesHarnessEntry(t *testing.T) {
	harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	dest := tg.Path(synthHarnessEntry)

	if err := os.WriteFile(dest, []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		t.Fatal(err)
	}
	r := mustReconcile(t, tg, entries)
	if !r.Installed || !slices.Contains(r.Written, synthHarnessEntry) || readFile(t, dest) != string(synthHarnessContent) {
		t.Fatalf("after edit: report %+v, content %q", r, readFile(t, dest))
	}
	if m := lstatMode(t, dest); m.Perm() != 0o600 {
		t.Errorf("refreshed file mode = %v, want the existing 0600 kept", m.Perm())
	}
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	r = mustReconcile(t, tg, entries)
	if !r.Installed || !slices.Contains(r.Written, synthHarnessEntry) || readFile(t, dest) != string(synthHarnessContent) {
		t.Fatalf("after delete: report %+v", r)
	}
	if m := lstatMode(t, dest); m.Perm() != 0o644 {
		t.Errorf("recreated file mode = %v, want 0644", m.Perm())
	}
	if !r.After.Clean() {
		t.Errorf("after refresh not clean: %+v", r.After)
	}
	_ = filepath.WalkDir(filepath.Dir(dest), func(p string, _ fs.DirEntry, err error) error {
		if err == nil && strings.Contains(p, ".shachar-tmp-") {
			t.Errorf("temp residue: %s", p)
		}
		return nil
	})
}

func TestHarnessDestinations(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	got := tg.HarnessDestinations()
	want := HarnessDestination{Root: synthHarnessRoot, Path: filepath.Join(home, ".pi", "agent", "extensions", "lotan")}
	if !slices.Contains(got, want) {
		t.Fatalf("HarnessDestinations = %+v, missing %+v", got, want)
	}
	if got := (Target{Root: "/r"}).HarnessDestinations(); len(got) != 0 {
		t.Errorf("unresolved target destinations = %+v, want none", got)
	}
}

func TestInPayloadRootsExcludesHarnessPaths(t *testing.T) {
	harnessEnv(t)
	if inPayloadRoots(synthHarnessEntry) {
		t.Error("a harness entry counted toward installed")
	}
}

// A user-scope install whose home directory is missing refuses the harness
// entry rather than creating the home directory on the way to ~/.pi/agent.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset writes follow the asset write rules
func TestInstallNeverCreatesAMissingHomeForTheHarnessDir(t *testing.T) {
	harnessEnv(t)
	home := filepath.Join(t.TempDir(), "missing-home")
	t.Setenv("HOME", home)
	tg := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: filepath.Join(home, ".pi", "agent"), Home: home}}
	r := instInstall(t, tg, withHarness(t))
	i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry })
	if i < 0 || !strings.Contains(r.Refused[i].Reason, "never created") {
		t.Fatalf("refused = %+v, want %s refused because home is missing", r.Refused, synthHarnessEntry)
	}
	wantAbsent(t, home)
}

// When the harness directory is the scope root itself, harness directories
// are still created 0700.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset writes follow the asset write rules
func TestHarnessDirsAre0700EvenWhenTheHarnessDirIsTheScopeRoot(t *testing.T) {
	harnessEnv(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tg := Target{Scope: ScopeUser, Root: repo, Harness: HarnessDirs{Pi: repo, Home: repo}}
	instInstall(t, tg, withHarness(t))
	for _, d := range []string{"extensions", "extensions/lotan"} {
		m := lstatMode(t, filepath.Join(repo, filepath.FromSlash(d)))
		if !m.IsDir() || m.Perm() != 0o700 {
			t.Errorf("%s mode = %v, want a 0700 directory", d, m)
		}
	}
}

// TestVerifyUnresolvedHarnessIsMissingAndNotWalked pins that an unresolved harness
// directory is never read through the working directory: the entry is Missing with
// "harness directory not resolved" and a stray file beside it is not listed, although both
// exist relative to the cwd. Mutations: dropping the dest == "" guard in judgeEntry makes
// the entry Match via the cwd; dropping its Detail makes it plain missing; dropping the
// guard in unexpectedUnder lists the stray.
// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#An unresolved harness directory still fails the user scope
func TestVerifyUnresolvedHarnessIsMissingAndNotWalked(t *testing.T) {
	harnessEnv(t)
	tg := Target{Scope: ScopeUser, Root: t.TempDir()}
	if root, _ := tg.Split(synthHarnessEntry); root != "" {
		t.Fatalf("fixture: harness resolved to %q", root)
	}
	cwd := t.TempDir()
	writeAt(t, filepath.Join(cwd, "extensions/lotan/index.js"), synthHarnessContent)
	writeAt(t, filepath.Join(cwd, "extensions/lotan/stray.js"), []byte("x"))
	t.Chdir(cwd)
	r, err := Verify(tg, withHarness(t))
	if err != nil {
		t.Fatal(err)
	}
	if a := find(t, r, synthHarnessEntry); a.State != Missing || a.Detail != "harness directory not resolved" {
		t.Errorf("entry = %+v, want missing (harness directory not resolved)", a)
	}
	for _, a := range r.Assets {
		if a.State == Unexpected && strings.HasPrefix(a.Path, synthHarnessRoot) {
			t.Errorf("walked an unresolved harness root: %+v", a)
		}
	}
}

func TestPlaceCarriesRootRelPrefixAndMode(t *testing.T) {
	const rel = "extensions/lotan/index.js"
	const prefix = ".lotan/harness/pi/"
	cases := []struct {
		name string
		tg   Target
		p    string
		want placement
	}{
		{"scope", Target{Root: "/repo", Harness: HarnessDirs{Pi: "/h/.pi/agent"}}, ".lotan/skills/a.md",
			placement{root: "/repo", rel: ".lotan/skills/a.md", mode: 0o755}},
		{"harness", Target{Root: "/repo", Harness: HarnessDirs{Pi: "/h/.pi/agent"}}, synthHarnessEntry,
			placement{root: "/h/.pi/agent", rel: rel, prefix: prefix, mode: 0o700}},
		{"unresolved", Target{Root: "/repo", Harness: HarnessDirs{piCause: "boom"}}, synthHarnessEntry,
			placement{rel: rel, prefix: prefix, mode: 0o700, cause: "boom"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pl := c.tg.place(c.p)
			if pl != c.want {
				t.Errorf("place = %+v, want %+v", pl, c.want)
			}
			if root, r := c.tg.Split(c.p); root != pl.root || r != pl.rel {
				t.Errorf("Split = (%q, %q), want (%q, %q)", root, r, pl.root, pl.rel)
			}
		})
	}
}

// A symlinked leaf is refused and its target left alone.
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#Harness asset writes follow the asset write rules
func TestInstallRefusesASymlinkedHarnessLeaf(t *testing.T) {
	harnessEnv(t)
	tg := resolveScope(t, true)
	entries := withHarness(t)
	instInstall(t, tg, entries)
	dest := tg.Path(synthHarnessEntry)
	outside := filepath.Join(t.TempDir(), "outside.js")
	writeAt(t, outside, []byte("outside\n"))
	if err := os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dest); err != nil {
		t.Fatal(err)
	}
	r := instInstall(t, tg, entries)
	if !slices.Contains(r.Refused, Refusal{Path: synthHarnessEntry, Reason: reasonNotRegular}) {
		t.Fatalf("refused = %+v, want %s refused as not regular", r.Refused, synthHarnessEntry)
	}
	if slices.Contains(r.Written, synthHarnessEntry) {
		t.Error("harness entry reported written")
	}
	if got := readFile(t, outside); got != "outside\n" {
		t.Errorf("link target = %q, want untouched", got)
	}
	if m := lstatMode(t, dest); m&fs.ModeSymlink == 0 {
		t.Errorf("destination mode = %v, want the symlink left in place", m)
	}
	if a := find(t, r.After, synthHarnessEntry); a.State != Modified || a.Detail != detailNotRegular {
		t.Errorf("after = %+v, want Modified (%s)", a, detailNotRegular)
	}
}

// A .pi/agent symlink present at Resolve is followed: Pi is its target.
func TestInstallWritesThroughAPiAgentSymlinkResolvedAtResolve(t *testing.T) {
	home := harnessEnv(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(base, "agent")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".pi", "agent")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	tg := resolveScope(t, true)
	if tg.Harness.Pi != real {
		t.Fatalf("Harness.Pi = %q, want the link target %q", tg.Harness.Pi, real)
	}
	r := instInstall(t, tg, withHarness(t))
	if !r.OK() || !r.After.Clean() {
		t.Fatalf("install not clean: %+v", r)
	}
	if got := readFile(t, filepath.Join(real, "extensions", "lotan", "index.js")); got != string(synthHarnessContent) {
		t.Errorf("content = %q", got)
	}
	if m := lstatMode(t, link); m&fs.ModeSymlink == 0 {
		t.Errorf("%s mode = %v, want it still a symlink", link, m)
	}
	for _, d := range []string{"extensions", "extensions/lotan"} {
		m := lstatMode(t, filepath.Join(real, filepath.FromSlash(d)))
		if !m.IsDir() || m.Perm() != 0o700 {
			t.Errorf("%s mode = %v, want a 0700 directory", d, m)
		}
	}
}

// A .pi/agent symlink created after Resolve is refused, never followed.
func TestInstallRefusesAPiAgentSymlinkedAfterResolve(t *testing.T) {
	home := harnessEnv(t)
	tg := resolveScope(t, true)
	if err := os.MkdirAll(filepath.Join(home, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(home, ".pi", "agent")); err != nil {
		t.Fatal(err)
	}
	r := instInstall(t, tg, withHarness(t))
	want := Refusal{Path: synthHarnessEntry, Reason: fmt.Sprintf(reasonSymlinkFmt, filepath.Join(home, ".pi", "agent"))}
	if !slices.Contains(r.Refused, want) {
		t.Fatalf("refused = %+v, want %+v", r.Refused, want)
	}
	if slices.Contains(r.Written, synthHarnessEntry) {
		t.Error("harness entry reported written")
	}
	if n := dirCount(t, elsewhere); n != 0 {
		t.Errorf("%d entries written through the symlink", n)
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#An unresolved harness directory still fails the user scope
func TestInstallRefusalNamesWhyTheHarnessDirIsUnresolved(t *testing.T) {
	refusal := func(t *testing.T, r ReconcileReport) string {
		t.Helper()
		i := slices.IndexFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry })
		if i < 0 {
			t.Fatalf("refused = %+v, want %s refused", r.Refused, synthHarnessEntry)
		}
		return r.Refused[i].Reason
	}
	t.Run("dangling override", func(t *testing.T) {
		harnessEnv(t)
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(base, "nowhere"), filepath.Join(base, "link")); err != nil {
			t.Fatal(err)
		}
		t.Setenv(harnessEnvPi, filepath.Join(base, "link", "agent"))
		tg := resolveScope(t, true)
		if tg.Harness.Pi != "" {
			t.Fatalf("Harness.Pi = %q, want unresolved", tg.Harness.Pi)
		}
		r := instInstall(t, tg, withHarness(t))
		reason := refusal(t, r)
		if !strings.HasPrefix(reason, "the harness user directory is not resolved (") ||
			!strings.Contains(reason, fspath.ErrDanglingSymlink.Error()) ||
			!strings.HasSuffix(reason, "); not written") {
			t.Errorf("reason = %q, want the dangling-symlink cause named", reason)
		}
		if a := find(t, r.After, synthHarnessEntry); a.State != Missing {
			t.Errorf("after = %+v, want Missing", a)
		}
		wantAbsent(t, filepath.Join(base, "nowhere"))
	})
}
