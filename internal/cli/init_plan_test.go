package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/update"
)

// initFullYes installs the payload with --yes and returns the scope's target.
func initFullYes(t *testing.T, repo string, user bool) install.Target {
	t.Helper()
	if c, _, e := runCapture(t, initArgv(repo, user, nil, "--yes")...); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	return targetFor(t, repo, user)
}

func TestInitRefusalAfterPromptAccepted(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, _ := initScopeEnv(t, user)
			tg := targetFor(t, repo, user)
			outside := t.TempDir()
			link := tg.Path(".lotan")
			if user {
				// The user core root lies below ~/.lotan: link the private root itself.
				link = filepath.Join(tg.Harness.Home, ".lotan")
			} else if err := os.MkdirAll(tg.Root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if user {
				// The user core root lies below ~/.lotan, the home layout's private root:
				// a symlink there makes the pending-migration guard refuse first (it
				// fails closed), and nothing is written through the link.
				initSeams(t, true, initFailReader{t})
				code, out, errs := runCapture(t, initArgv(repo, user, []string{"--json"})...)
				if code != exitError || out != "" || !strings.Contains(errs, "nothing was written") {
					t.Fatalf("code=%d out=%q err=%q; want the fail-closed guard refusal", code, out, errs)
				}
				if es, err := os.ReadDir(outside); err != nil || len(es) != 0 {
					t.Fatalf("written through the symlink: %v %v", es, err)
				}
				return
			}
			initSeams(t, true, strings.NewReader("y\n"))
			code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}))
			if code != exitDrift || len(d.Refused) == 0 {
				t.Fatalf("code=%d doc=%+v err=%q", code, d, errs)
			}
			if !strings.Contains(errs, "Proceed? [y/N]") || !strings.Contains(errs, "  refuse     .lotan/") ||
				strings.Contains(errs, "  overwrite  .lotan/") {
				t.Errorf("plan = %q", errs)
			}
		})
	}
}

func TestInitRefusalOnlyPlanAsksNothing(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	tg := initFullYes(t, repo, false)
	var path string
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/") {
			path = e.Path
			break
		}
	}
	if err := os.Remove(tg.Path(path)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(path), 0o755); err != nil {
		t.Fatal(err)
	}
	initSeams(t, false, initFailReader{t})
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}))
	if code != exitDrift || strings.Contains(errs, "Proceed?") || strings.Contains(errs, "pass --yes") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if len(d.Refused) != 1 || d.Refused[0].Path != path || d.Refused[0].Reason != "not a regular file; left in place" {
		t.Errorf("refused = %+v", d.Refused)
	}
}

// A refusal-only init by an older release writes nothing, so it leaves the
// newer release's record as it was: the scope's, the only one in the record
// directory.
func TestInitRefusalOnlyKeepsNewerRecord(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, _ := initScopeEnv(t, user)
			updateSetVersion(t, "2.0.0")
			tg := initFullYes(t, repo, user)
			entries, err := expectedFor(t, user)
			if err != nil {
				t.Fatal(err)
			}
			var path string
			for _, e := range entries {
				if !install.IsHarnessPath(e.Path) {
					path = e.Path
					break
				}
			}
			if err := os.Remove(tg.Path(path)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(tg.Path(path), 0o755); err != nil {
				t.Fatal(err)
			}
			before := initRecords(t)
			if len(before) != 1 {
				t.Fatalf("fixture: want exactly the scope's record, have %v", before)
			}
			for name := range before {
				if strings.HasPrefix(name, "harness-") {
					t.Fatalf("harness record %s written", name)
				}
			}
			updateSetVersion(t, "1.3.0")
			code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}, "--yes"))
			if code != exitDrift || len(d.Written) != 0 || len(d.Refused) != 1 {
				t.Fatalf("code=%d doc=%+v err=%q", code, d, errs)
			}
			if after := initRecords(t); !reflect.DeepEqual(after, before) {
				t.Errorf("records %v, want %v unchanged", after, before)
			}
		})
	}
}

// initRecords maps every record file in the record directory to its version.
func initRecords(t *testing.T) map[string]string {
	t.Helper()
	dir, err := update.RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var rec struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(b, &rec); err != nil {
			t.Fatal(err)
		}
		got[e.Name()] = rec.Version
	}
	return got
}

func TestInitOverwriteOnlyPlanOmitsCreate(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	tg := initFullYes(t, repo, false)
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	var path string
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/") {
			path = e.Path
			break
		}
	}
	if err := os.WriteFile(tg.Path(path), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	initSeams(t, true, strings.NewReader("y\n"))
	code, _, errs := runCapture(t, initArgv(repo, false, nil)...)
	if code != exitOK || !strings.Contains(errs, "overwrite  "+path) || strings.Contains(errs, "create ") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
}

func TestInitUnexpectedOnlyJSONNoOp(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	tg := initFullYes(t, repo, false)
	stray := ".lotan/skills/only-stray.md"
	writeStray(t, tg, stray)
	code, out, errs := runCapture(t, initArgv(repo, false, []string{"--json"}, "--yes")...)
	var d initDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if code != exitOK || !d.AlreadyInstalled || len(d.Written) != 0 || len(d.Refused) != 0 ||
		!reflect.DeepEqual(d.Unexpected, []string{stray}) || len(d.Shadowed) != 0 {
		t.Fatalf("code=%d err=%q doc=%+v", code, errs, d)
	}
	if !strings.Contains(strings.Join(strings.Fields(out), ""), `"shadowed":[]`) {
		t.Errorf("shadowed not an array in %s", out)
	}
}

func TestInitPartialInstallShowsOverwriteThenRepairs(t *testing.T) {
	repo, _ := initScopeEnv(t, false)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	tg := targetFor(t, repo, false)
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	var shachar []string
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".lotan/") {
			shachar = append(shachar, e.Path)
		}
	}
	if len(shachar) < 2 {
		t.Fatal("fixture: need two .shachar entries")
	}
	modified, missing := shachar[0], shachar[1]
	if err := os.WriteFile(tg.Path(modified), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tg.Path(missing)); err != nil {
		t.Fatal(err)
	}
	stray := ".lotan/skills/init-stray.md"
	writeStray(t, tg, stray)

	initSeams(t, true, strings.NewReader("y\n"))
	code, out, errs := runCapture(t, "--repo", repo, "--json", "init")
	if code != exitOK {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if !strings.Contains(errs, "overwrite  "+modified) || !strings.Contains(errs, "create     1 asset(s)") {
		t.Errorf("plan missing from stderr: %q", errs)
	}
	var d initDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	want := []string{modified, missing}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if !reflect.DeepEqual(d.Written, want) || !reflect.DeepEqual(d.Unexpected, []string{stray}) {
		t.Errorf("doc = %+v, want written %v", d, want)
	}
	if b, err := os.ReadFile(tg.Path(stray)); err != nil || string(b) != "stray" {
		t.Errorf("stray changed: %q %v", b, err)
	}
	c, p := runVerifyJSON(t, repo, false)
	if c != exitDrift {
		t.Errorf("verify = %d", c)
	}
	if p.Counts.Unexpected != 1 || p.Counts.Modified != 0 || p.Counts.Missing != 0 {
		t.Errorf("counts = %+v", p.Counts)
	}
}

func TestInitRefusesSymlinkedPayloadDir(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, _ := initScopeEnv(t, user)
			tg := targetFor(t, repo, user)
			outside := t.TempDir()
			link := tg.Path(".lotan")
			if user {
				// The user core root lies below ~/.lotan: link the private root itself.
				link = filepath.Join(tg.Harness.Home, ".lotan")
			} else if err := os.MkdirAll(tg.Root, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if user {
				// The user core root lies below ~/.lotan, the home layout's private root:
				// a symlink there makes the pending-migration guard refuse first (it
				// fails closed), and nothing is written through the link.
				initSeams(t, true, initFailReader{t})
				code, out, errs := runCapture(t, initArgv(repo, user, []string{"--json"}, "--yes")...)
				if code != exitError || out != "" || !strings.Contains(errs, "nothing was written") {
					t.Fatalf("code=%d out=%q err=%q; want the fail-closed guard refusal", code, out, errs)
				}
				if es, err := os.ReadDir(outside); err != nil || len(es) != 0 {
					t.Fatalf("written through the symlink: %v %v", es, err)
				}
				return
			}
			code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}, "--yes"))
			if code != exitDrift || d.OK {
				t.Fatalf("code=%d err=%q doc=%+v", code, errs, d)
			}
			refused := map[string]string{}
			for _, r := range d.Refused {
				refused[r.Path] = r.Reason
			}
			written := map[string]bool{}
			for _, w := range d.Written {
				written[w] = true
			}
			entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if install.IsHarnessPath(e.Path) {
					if !written[e.Path] {
						t.Errorf("%s not written at its harness destination", e.Path)
					}
					continue
				}
				if strings.HasPrefix(e.Path, ".lotan/") {
					if !strings.Contains(refused[e.Path], "is a symlink") {
						t.Errorf("%s: refused reason %q", e.Path, refused[e.Path])
					}
				} else if strings.HasPrefix(e.Path, ".beads/formulas/") && !written[e.Path] {
					t.Errorf("%s not written", e.Path)
				}
			}
			if !initEmpty(t, outside) {
				t.Error("write escaped through the symlink")
			}
		})
	}
}
