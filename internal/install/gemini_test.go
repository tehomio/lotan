package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload/archive"
)

const synthGeminiRoot = ".lotan/harness/gemini/plugins/lotan"

func geminiEntries(t *testing.T) []archive.Entry {
	t.Helper()
	entries := withHarness(t)
	for _, name := range []string{"plugin.json", "hooks.json", "index.js"} {
		entries = append(entries, archive.Entry{Path: synthGeminiRoot + "/" + name, Content: []byte(name)})
	}
	return entries
}

func TestExpectedEntriesSelectsSyntheticGeminiByScope(t *testing.T) {
	entries := geminiEntries(t)
	for _, tc := range []struct {
		scope Scope
		want  bool
	}{{ScopeUser, true}, {ScopeRepo, false}} {
		t.Run(string(tc.scope), func(t *testing.T) {
			got, err := expectedEntries(Target{Scope: tc.scope, Root: t.TempDir()}, entries)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"plugin.json", "hooks.json", "index.js"} {
				path := synthGeminiRoot + "/" + name
				i := slices.IndexFunc(got, func(e archive.Entry) bool { return e.Path == path })
				if (i >= 0) != tc.want {
					t.Errorf("%s present = %t, want %t", path, i >= 0, tc.want)
				} else if i >= 0 && string(got[i].Content) != name {
					t.Errorf("%s content = %q, want %q", path, got[i].Content, name)
				}
			}
		})
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope Gemini plugin carries inlined canonical `agy` persona agents
func TestGeminiInstallAndVerify(t *testing.T) {
	home := harnessEnv(t)
	entries := geminiEntries(t)
	tg := resolveScope(t, true)
	p := synthGeminiRoot + "/index.js"
	repo := resolveScope(t, false)
	if repo.Harness != (HarnessDirs{}) || repo.Path(p) != "" {
		t.Fatalf("repo mapped Gemini: %+v", repo)
	}
	if !IsHarnessPath(p) {
		t.Fatal("Gemini entry is not a harness path")
	}
	root, rel := tg.Split(p)
	if root != filepath.Join(home, ".gemini/config") || rel != "plugins/lotan/index.js" || tg.Path(p) != filepath.Join(root, rel) {
		t.Fatalf("mapping: %q %q", root, rel)
	}
	dests := tg.HarnessDestinations()
	if len(dests) != 3 || dests[0].Root != synthGeminiRoot || dests[1].Root != adapters.UserPiAgentsRoot || dests[2].Root != synthHarnessRoot {
		t.Fatalf("destinations: %+v", dests)
	}
	if r := instInstall(t, tg, entries); !r.OK() || !r.After.Clean() {
		t.Fatalf("install: %+v", r)
	}
	for _, dir := range []string{".gemini", ".gemini/config", ".gemini/config/plugins", ".gemini/config/plugins/lotan"} {
		if m := lstatMode(t, filepath.Join(home, dir)); !m.IsDir() || m.Perm() != 0700 {
			t.Errorf("%s: %v", dir, m)
		}
	}
	for _, name := range []string{"plugin.json", "hooks.json", "index.js"} {
		if m := lstatMode(t, filepath.Join(root, "plugins/lotan", name)); !m.IsRegular() || m.Perm() != 0644 {
			t.Errorf("%s: %v", name, m)
		}
	}
	writeAt(t, filepath.Join(root, "settings.json"), []byte("sibling"))
	writeAt(t, filepath.Join(root, "plugins/lotan/stray"), []byte("stray"))
	writeAt(t, tg.Path(p), []byte("modified"))
	if err := os.Remove(tg.Path(synthGeminiRoot + "/hooks.json")); err != nil {
		t.Fatal(err)
	}
	report := mustVerify(t, tg, entries)
	for path, state := range map[string]State{p: Modified, synthGeminiRoot + "/hooks.json": Missing, synthGeminiRoot + "/stray": Unexpected} {
		if a := find(t, report, path); a.State != state {
			t.Errorf("%s: %+v", path, a)
		}
	}
	for _, a := range report.Assets {
		if strings.Contains(a.Path, "settings.json") {
			t.Errorf("sibling reported: %+v", a)
		}
	}
	r := mustReconcile(t, tg, entries)
	if !r.Installed || readFile(t, tg.Path(p)) != "index.js" {
		t.Fatalf("reconcile: %+v", r)
	}
	if readFile(t, filepath.Join(root, "settings.json")) != "sibling" {
		t.Fatal("sibling changed")
	}
}

func TestGeminiUnresolvedAndIsolation(t *testing.T) {
	home := harnessEnv(t)
	entries := geminiEntries(t)
	p := synthGeminiRoot + "/index.js"
	if err := os.Symlink(filepath.Join(home, "missing"), filepath.Join(home, ".gemini")); err != nil {
		t.Fatal(err)
	}
	tg := resolveScope(t, true)
	if tg.Harness.Pi == "" || tg.Harness.geminiCause == "" || tg.Path(p) != "" {
		t.Fatalf("resolution: %+v", tg.Harness)
	}
	r := instInstall(t, tg, entries)
	if a := find(t, r.After, p); a.State != Missing || a.Detail != detailHarnessUnresolved {
		t.Errorf("unresolved: %+v", a)
	}
	if !slices.ContainsFunc(r.Refused, func(f Refusal) bool { return f.Path == p && strings.Contains(f.Reason, "not resolved") }) {
		t.Errorf("refused: %+v", r.Refused)
	}
}

func TestGeminiRefusesSymlinkAfterResolution(t *testing.T) {
	home := harnessEnv(t)
	entries := geminiEntries(t)
	tg := resolveScope(t, true)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".gemini")); err != nil {
		t.Fatal(err)
	}
	r := instInstall(t, tg, entries)
	if !slices.ContainsFunc(r.Refused, func(f Refusal) bool {
		return f.Path == synthGeminiRoot+"/index.js" && strings.Contains(f.Reason, "symlink")
	}) {
		t.Fatalf("refused: %+v", r.Refused)
	}
	if dirCount(t, outside) != 0 {
		t.Fatal("wrote through symlink")
	}
}

func TestGeminiResolutionIndependentOfPi(t *testing.T) {
	home := harnessEnv(t)
	if err := os.Symlink(filepath.Join(home, "absent"), filepath.Join(home, "broken")); err != nil {
		t.Fatal(err)
	}
	t.Setenv(harnessEnvPi, filepath.Join(home, "broken", "agent"))
	tg := resolveScope(t, true)
	if tg.Harness.Pi != "" || tg.Harness.piCause == "" || tg.Harness.Gemini != filepath.Join(home, ".gemini/config") {
		t.Fatalf("resolution: %+v", tg.Harness)
	}
	entries := geminiEntries(t)
	r := instInstall(t, tg, entries)
	if got := readFile(t, tg.Path(synthGeminiRoot+"/index.js")); got != "index.js" {
		t.Errorf("content: %q", got)
	}
	if !slices.ContainsFunc(r.Refused, func(f Refusal) bool { return f.Path == synthHarnessEntry }) {
		t.Errorf("Pi not refused: %+v", r.Refused)
	}
}

func TestGeminiAloneDoesNotCountAsInstalled(t *testing.T) {
	harnessEnv(t)
	entries := geminiEntries(t)
	tg := resolveScope(t, true)
	writeAt(t, tg.Path(synthGeminiRoot+"/index.js"), []byte("index.js"))
	if !NeverInstalled(mustVerify(t, tg, entries)) {
		t.Fatal("Gemini counted as installed")
	}
	if r := mustReconcile(t, tg, entries); r.Installed || len(r.Written) != 0 {
		t.Fatalf("reconcile: %+v", r)
	}
}

func TestGeminiNeverCreatesHome(t *testing.T) {
	harnessEnv(t)
	entries := geminiEntries(t)
	home := filepath.Join(t.TempDir(), "missing")
	tg := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Home: home, Gemini: filepath.Join(home, ".gemini/config")}}
	r := instInstall(t, tg, entries)
	if !slices.ContainsFunc(r.Refused, func(f Refusal) bool {
		return f.Path == synthGeminiRoot+"/index.js" && strings.Contains(f.Reason, "never created")
	}) {
		t.Fatalf("refused: %+v", r.Refused)
	}
	wantAbsent(t, home)
}

func TestGeminiRefusesUnsafePluginDestination(t *testing.T) {
	for _, kind := range []string{"directory symlink", "file symlink", "nonregular file"} {
		t.Run(kind, func(t *testing.T) {
			home := harnessEnv(t)
			entries := geminiEntries(t)
			tg := resolveScope(t, true)
			outside := t.TempDir()
			base := filepath.Join(home, ".gemini/config/plugins")
			if err := os.MkdirAll(base, 0700); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(base, "lotan")
			if kind == "directory symlink" {
				if err := os.Symlink(outside, dest); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(dest, 0700); err != nil {
					t.Fatal(err)
				}
				dest = filepath.Join(dest, "index.js")
				if kind == "file symlink" {
					if err := os.Symlink(filepath.Join(outside, "file"), dest); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(dest, 0700); err != nil {
					t.Fatal(err)
				}
			}
			r := instInstall(t, tg, entries)
			if !slices.ContainsFunc(r.Refused, func(f Refusal) bool { return f.Path == synthGeminiRoot+"/index.js" }) {
				t.Fatalf("not refused: %+v", r.Refused)
			}
			if dirCount(t, outside) != 0 {
				t.Fatal("wrote through symlink")
			}
		})
	}
}
