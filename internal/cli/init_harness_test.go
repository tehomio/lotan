package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// initNote and verifyNote are the one line each command prints at the repo
// scope, where no harness asset is installed or judged.
var (
	initNote   = "note: harness assets are installed by the user scope only; run `" + config.Program + " init --user` to install them"
	verifyNote = "note: harness assets are installed by the user scope only; `" + config.Program + " verify --user` judges them"
)

const harnessRoot = ".lotan/harness/pi/extensions/lotan"

// harnessSetup returns a bare repo, a temp pi agent dir and the bundle's
// destination under it.
func harnessSetup(t *testing.T) (repo, dest string) {
	t.Helper()
	repo, _ = initBare(t)
	pi, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", pi)
	initSeams(t, false, initFailReader{t})
	return repo, filepath.Join(pi, "extensions", "lotan")
}

// assertBundleMatchesPayload byte-compares the installed index.js with the payload.
func assertBundleMatchesPayload(t *testing.T, dest string) {
	t.Helper()
	es, err := expectedFor(t, true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range es {
		if e.Path != harnessRoot+"/index.js" {
			continue
		}
		found = true
		got, err := os.ReadFile(filepath.Join(dest, "index.js"))
		if err != nil || !bytes.Equal(got, e.Content) {
			t.Fatalf("bundle mismatch: %v", err)
		}
	}
	if !found {
		t.Fatal("payload entry not found")
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#init installs harness assets only with --user
func TestInitInstallsHarnessBundleAndNamesDestination(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		repo, dest := harnessSetup(t)
		code, d, errs := initJSON(t, initArgv(repo, true, []string{"--json"}, "--yes"))
		if code != exitOK {
			t.Fatalf("exit %d %q", code, errs)
		}
		if !slices.Contains(d.Harness, harnessDestination{Root: harnessRoot, Path: dest}) {
			t.Fatalf("harness = %+v", d.Harness)
		}
		assertBundleMatchesPayload(t, dest)
	})
	t.Run("text", func(t *testing.T) {
		repo, dest := harnessSetup(t)
		code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...)
		if code != exitOK {
			t.Fatalf("exit %d %q", code, errs)
		}
		if want := "note: harness assets under " + harnessRoot + " install to " + dest; !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
		assertBundleMatchesPayload(t, dest)
	})
}

func TestInitConfirmPlanNamesHarnessDestination(t *testing.T) {
	repo, dest := harnessSetup(t)
	initSeams(t, true, strings.NewReader("n\n"))
	code, _, errs := runCapture(t, initArgv(repo, true, nil)...)
	if code != exitUsage {
		t.Fatalf("exit %d %q", code, errs)
	}
	if want := "  harness    " + harnessRoot + " -> " + dest; !strings.Contains(errs, want) {
		t.Fatalf("missing %q in %q", want, errs)
	}
	if _, err := os.Stat(filepath.Join(dest, "index.js")); !os.IsNotExist(err) {
		t.Fatalf("bundle written after declined prompt: %v", err)
	}
}

func TestInitAlreadyInstalledStillNamesHarnessDestination(t *testing.T) {
	repo, dest := harnessSetup(t)
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("first init %d %q", code, errs)
	}
	code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...)
	if code != exitOK {
		t.Fatalf("second init %d %q", code, errs)
	}
	for _, want := range []string{
		"already installed: every payload asset matches; no asset written",
		"note: harness assets under " + harnessRoot + " install to " + dest,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
}

// repoPiDir points PI_CODING_AGENT_DIR at an empty temp dir and returns it.
func repoPiDir(t *testing.T) string {
	t.Helper()
	pi, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", pi)
	return pi
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#init installs harness assets only with --user
func TestInitRepoScopeWritesNothingUnderPiDirAndNotesUserScopeOnce(t *testing.T) {
	t.Run("json", func(t *testing.T) {
		repo, _ := initBare(t)
		pi := repoPiDir(t)
		initSeams(t, false, initFailReader{t})
		code, out, errs := runCapture(t, initArgv(repo, false, []string{"--json"}, "--yes")...)
		if code != exitOK {
			t.Fatalf("exit %d %q", code, errs)
		}
		if !initEmpty(t, pi) {
			t.Fatalf("pi dir not empty after repo init")
		}
		var raw struct {
			Harness json.RawMessage `json:"harness"`
			Written []string        `json:"written"`
			Refused []updateRefusal `json:"refused"`
		}
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatal(err)
		}
		if strings.Join(strings.Fields(string(raw.Harness)), "") != "[]" {
			t.Fatalf("harness = %s, want []", raw.Harness)
		}
		for _, w := range raw.Written {
			if strings.HasPrefix(w, ".lotan/harness/") {
				t.Errorf("written harness path %s", w)
			}
		}
		for _, r := range raw.Refused {
			if strings.HasPrefix(r.Path, ".lotan/harness/") {
				t.Errorf("refused harness path %s", r.Path)
			}
		}
	})
	t.Run("text", func(t *testing.T) {
		repo, _ := initBare(t)
		pi := repoPiDir(t)
		initSeams(t, false, initFailReader{t})
		code, out, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...)
		if code != exitOK {
			t.Fatalf("exit %d %q", code, errs)
		}
		if !initEmpty(t, pi) {
			t.Fatalf("pi dir not empty after repo init")
		}
		if n := strings.Count(out, initNote); n != 1 {
			t.Fatalf("init note count %d in %q", n, out)
		}
		if strings.Contains(out, "note: harness assets under") {
			t.Fatalf("destination note at repo scope: %q", out)
		}
	})
}

func TestInitRepoScopeAlreadyInstalledNotesUserScopeOnce(t *testing.T) {
	repo, _ := initBare(t)
	repoPiDir(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...); code != exitOK {
		t.Fatalf("first init %d %q", code, errs)
	}
	code, out, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...)
	if code != exitOK {
		t.Fatalf("second init %d %q", code, errs)
	}
	if !strings.Contains(out, "already installed: ") || strings.Count(out, initNote) != 1 {
		t.Fatalf("output %q", out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#init installs harness assets only with --user
func TestInitUserScopeOutputCarriesNoRepoScopeNote(t *testing.T) {
	repo, dest := harnessSetup(t)
	code, out, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...)
	if code != exitOK {
		t.Fatalf("exit %d %q", code, errs)
	}
	if strings.Count(out, initNote) != 0 {
		t.Fatalf("repo-scope note in user output %q", out)
	}
	if want := "note: harness assets under " + harnessRoot + " install to " + dest; !strings.Contains(out, want) {
		t.Fatalf("missing %q in %q", want, out)
	}
}

func TestUserScopeRepairsAntigravityPluginDrift(t *testing.T) {
	repo, home := initBare(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init exit %d: %s", code, errs)
	}
	dest := filepath.Join(home, ".gemini", "config", "plugins", "lotan")
	// A hook whose command was changed is not trustworthy. User verify must detect it,
	// and update must restore the shipped bytes without using agy's plugin manager.
	hooks := filepath.Join(dest, "hooks.json")
	original, err := os.ReadFile(hooks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooks, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := runVerifyJSON(t, repo, true); code != exitDrift {
		t.Fatalf("verify of changed plugin exit %d", code)
	}
	if code, _, errs := runCapture(t, "--repo", repo, "update", "--assets-only", "--user"); code != exitOK {
		t.Fatalf("update exit %d: %s", code, errs)
	}
	if repaired, err := os.ReadFile(hooks); err != nil || !bytes.Equal(repaired, original) {
		t.Fatalf("plugin hooks not restored: %v", err)
	}
	if code, _ := runVerifyJSON(t, repo, true); code != exitOK {
		t.Fatalf("verify of repaired plugin exit %d", code)
	}
}
