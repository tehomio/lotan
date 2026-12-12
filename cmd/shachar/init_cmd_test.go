package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/install"
)

// initSeams swaps the prompt seams for one test. Callers must not be parallel.
func initSeams(t *testing.T, tty bool, stdin io.Reader) {
	t.Helper()
	oldTTY, oldIn := initStdinIsTerminal, initStdin
	initStdinIsTerminal = func() bool { return tty }
	initStdin = stdin
	t.Cleanup(func() { initStdinIsTerminal, initStdin = oldTTY, oldIn })
}

type initFailReader struct{ t *testing.T }

func (r initFailReader) Read([]byte) (int, error) {
	r.t.Error("init read stdin")
	return 0, io.EOF
}

func initBare(t *testing.T) (repo, home string) {
	t.Helper()
	repo, home = verifyEnv(t)
	for _, d := range []string{repo, home} {
		if es, err := os.ReadDir(d); err != nil || len(es) != 0 {
			t.Fatalf("fixture not bare: %s: %v %v", d, es, err)
		}
	}
	return repo, home
}

func initArgv(repo string, user bool, pre []string, post ...string) []string {
	argv := append([]string{"--repo", repo}, pre...)
	argv = append(argv, "init")
	argv = append(argv, post...)
	if user {
		argv = append(argv, "--user")
	}
	return argv
}

func initJSON(t *testing.T, argv []string) (int, initDocument, string) {
	t.Helper()
	code, out, errs := runCapture(t, argv...)
	var d initDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("decode %q (stderr %q): %v", out, errs, err)
	}
	return code, d, errs
}

func initPayloadLen(t *testing.T, user bool) int {
	t.Helper()
	es, err := expectedFor(t, user)
	if err != nil || len(es) == 0 {
		t.Fatal(err)
	}
	return len(es)
}

func initEmpty(t *testing.T, dir string) bool {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(es) == 0
}

func TestInitBareScopeYesInstallsAndVerifyPasses(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, home := initBare(t)
			n := initPayloadLen(t, user)
			code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}, "--yes"))
			if code != exitOK || errs != "" || !d.OK || d.AlreadyInstalled || len(d.Written) != n ||
				len(d.Refused) != 0 || len(d.Unexpected) != 0 {
				t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
			}
			vargs := []string{"--repo", repo, "verify"}
			if user {
				vargs = append(vargs, "--user")
			}
			if c, _, e := runCapture(t, vargs...); c != exitOK {
				t.Fatalf("verify = %d %s", c, e)
			}
			_, p := runVerifyJSON(t, repo, user)
			wantCounts(t, p.Counts, n, 0, 0, 0)
			other := home
			if user {
				other = repo
			}
			for _, d := range []string{".shachar", ".beads"} {
				if _, err := os.Lstat(other + "/" + d); err == nil {
					t.Errorf("other scope got %s", d)
				}
			}
		})
	}
}

func TestInitRerunIsANoOp(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, home := initBare(t)
			updateSetVersion(t, "1.3.0")
			if c, _, e := runCapture(t, initArgv(repo, user, nil, "--yes")...); c != exitOK {
				t.Fatalf("first init %d %s", c, e)
			}
			if updateRecorded(t, targetFor(t, repo, user)) != "1.3.0" {
				t.Fatal("fixture: no record written")
			}
			old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
			for _, root := range []string{repo, home} {
				werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
					if err != nil || d.IsDir() {
						return err
					}
					return os.Chtimes(p, old, old)
				})
				if werr != nil {
					t.Fatal(werr)
				}
			}
			br, bh := snapshot(t, repo), snapshot(t, home)
			initSeams(t, false, initFailReader{t})
			for _, yes := range [][]string{nil, {"--yes"}} {
				code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}, yes...))
				if code != exitOK || errs != "" || !d.AlreadyInstalled || len(d.Written) != 0 {
					t.Fatalf("code=%d stderr=%q doc=%+v", code, errs, d)
				}
				if !reflect.DeepEqual(br, snapshot(t, repo)) || !reflect.DeepEqual(bh, snapshot(t, home)) {
					t.Fatal("re-run changed the filesystem")
				}
			}
		})
	}
}

func TestInitNonTerminalWithoutYesRefuses(t *testing.T) {
	for _, user := range []bool{false, true} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			repo, home := initBare(t)
			initSeams(t, false, initFailReader{t})
			code, out, errs := runCapture(t, initArgv(repo, user, nil)...)
			if code != exitUsage || out != "" || !strings.Contains(errs, "--yes") || !strings.Contains(errs, "nothing written") {
				t.Fatalf("code=%d out=%q err=%q", code, out, errs)
			}
			if !initEmpty(t, repo) || !initEmpty(t, home) {
				t.Error("repo or home not empty")
			}
		})
	}
}

func TestInitPromptAccepts(t *testing.T) {
	for _, user := range []bool{false, true} {
		for _, in := range []string{"y\n", "YES\n"} {
			t.Run(fmt.Sprintf("user=%v/%s", user, strings.TrimSpace(in)), func(t *testing.T) {
				repo, _ := initBare(t)
				updateSetVersion(t, "1.3.0")
				initSeams(t, true, strings.NewReader(in))
				code, _, errs := runCapture(t, initArgv(repo, user, nil)...)
				if code != exitOK || !strings.Contains(errs, "Proceed? [y/N]") || !strings.Contains(errs, targetFor(t, repo, user).Root) {
					t.Fatalf("code=%d err=%q", code, errs)
				}
				if updateRecorded(t, targetFor(t, repo, user)) != "1.3.0" {
					t.Error("no record written")
				}
				vargs := []string{"--repo", repo, "verify"}
				if user {
					vargs = append(vargs, "--user")
				}
				if c, _, e := runCapture(t, vargs...); c != exitOK {
					t.Errorf("verify after accepted prompt = %d %s", c, e)
				}
			})
		}
	}
}

func TestInitPromptDeclines(t *testing.T) {
	for _, user := range []bool{false, true} {
		for _, in := range []string{"n\n", "\n", "", "nope\n"} {
			t.Run(fmt.Sprintf("user=%v/%q", user, in), func(t *testing.T) {
				repo, home := initBare(t)
				initSeams(t, true, strings.NewReader(in))
				code, _, errs := runCapture(t, initArgv(repo, user, nil)...)
				if code != exitUsage || !strings.Contains(errs, "aborted; nothing written") {
					t.Fatalf("code=%d err=%q", code, errs)
				}
				if !initEmpty(t, repo) || !initEmpty(t, home) {
					t.Error("repo or home not empty")
				}
			})
		}
	}
}

func TestInitRecordsTheRelease(t *testing.T) {
	for v, want := range map[string]string{"1.3.0": "1.3.0", "dev": ""} {
		t.Run(v, func(t *testing.T) {
			repo, _ := initBare(t)
			updateSetVersion(t, v)
			if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
				t.Fatalf("init %d %s", c, e)
			}
			if got := updateRecorded(t, targetFor(t, repo, false)); got != want {
				t.Errorf("recorded %q, want %q", got, want)
			}
		})
	}
}

func TestInitJSONShape(t *testing.T) {
	repo, _ := initBare(t)
	strip := func(s string) string { return strings.Join(strings.Fields(s), "") }
	_, out, _ := runCapture(t, "--repo", repo, "--json", "init", "--yes")
	for _, w := range []string{`"already_installed":false`, `"refused":[]`, `"unexpected":[]`} {
		if !strings.Contains(strip(out), w) {
			t.Errorf("first run lacks %s in %s", w, out)
		}
	}
	_, out, _ = runCapture(t, "--repo", repo, "--json", "init", "--yes")
	for _, w := range []string{`"already_installed":true`, `"written":[]`} {
		if !strings.Contains(strip(out), w) {
			t.Errorf("re-run lacks %s in %s", w, out)
		}
	}
}

func TestInitTextScrubsFilesystemNames(t *testing.T) {
	repo, _ := initBare(t)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	writeStray(t, targetFor(t, repo, false), ".shachar/skills/x\x1b[31m.md")
	code, out, _ := runCapture(t, "--repo", repo, "init", "--yes")
	if code != exitOK || strings.Contains(out, "\x1b") || !strings.Contains(out, "already installed") {
		t.Errorf("code=%d out=%q", code, out)
	}
}

// The write path (text mode) and the interactive prompt both carry paths; an
// ESC-named stray under a payload root must not reach either stream raw. The
// prompt only lists payload paths (no ESC possible) so it is checked as a whole.
func TestInitTextWritePathScrubsFilesystemNames(t *testing.T) {
	repo, _ := initBare(t)
	if c, _, e := runCapture(t, "--repo", repo, "init", "--yes"); c != exitOK {
		t.Fatalf("init %d %s", c, e)
	}
	tg := targetFor(t, repo, false)
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	var missing string
	for _, e := range entries {
		if strings.HasPrefix(e.Path, ".shachar/") {
			missing = e.Path
			break
		}
	}
	if err := os.Remove(tg.Path(missing)); err != nil {
		t.Fatal(err)
	}
	writeStray(t, tg, ".shachar/skills/x\x1b[31m.md")
	initSeams(t, true, strings.NewReader("y\n"))
	code, out, errs := runCapture(t, "--repo", repo, "init")
	if code != exitOK || strings.Contains(out, "\x1b") || strings.Contains(errs, "\x1b") {
		t.Fatalf("raw ESC leaked: code=%d out=%q err=%q", code, out, errs)
	}
	if !strings.Contains(out, "wrote       "+missing) || !strings.Contains(out, "unexpected  .shachar/skills/x") || !strings.Contains(out, "(left in place)") {
		t.Errorf("write-path lines missing: %q", out)
	}
}

func TestInitUsageAndArgv(t *testing.T) {
	code, out, _ := runCapture(t, "init", "-h")
	for _, w := range []string{"usage:", "--yes", "--user"} {
		if code != exitOK || !strings.Contains(out, w) {
			t.Errorf("init -h: code=%d missing %q", code, w)
		}
	}
	for _, a := range [][]string{{"init", "extra"}, {"init", "--nope"}} {
		if c, _, _ := runCapture(t, a...); c != exitUsage {
			t.Errorf("%v = %d", a, c)
		}
	}
	if _, out, errs := runCapture(t, "-h"); !strings.Contains(out+errs, "  init ") {
		t.Errorf("root usage lacks init")
	}
}

// TestInitPlanListsNotADirectoryInPathAsRefuse pins that a payload entry behind a
// regular file in a directory position is a refuse line ("not a directory in path; not
// written"), not counted under create, beside a Modified refusal's "left in place" line,
// when the plan prompts (here because of an overwrite); and that such a Missing refusal alone, like a Modified one, asks nothing
// and refuses (exit 1) writing nothing. Mutation: dropping the Unwritable check from
// initPlan's Missing arm turns it red (counted under create, no refuse line, and the
// refusal-only run prompts).
func TestInitPlanListsNotADirectoryInPathAsRefuse(t *testing.T) {
	repo, _ := initBare(t)
	tg := initFullYes(t, repo, false)
	entries, err := install.ExpectedEntries(install.Target{Scope: install.ScopeRepo})
	if err != nil {
		t.Fatal(err)
	}
	var p string
	var shachar []string
	for _, e := range entries {
		if p == "" && strings.HasPrefix(e.Path, ".beads/formulas/") {
			p = e.Path
		}
		if strings.HasPrefix(e.Path, ".shachar/") {
			shachar = append(shachar, e.Path)
		}
	}
	if p == "" || len(shachar) < 2 {
		t.Fatal("fixture: need a .beads/formulas and two .shachar entries")
	}
	edited, leaf := shachar[0], shachar[1]
	if err := os.Remove(tg.Path(leaf)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tg.Path(leaf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(tg.Path(".beads/formulas")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tg.Path(".beads/formulas"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(tg.Path(edited))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tg.Path(edited), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	initSeams(t, true, strings.NewReader("n\n"))
	code, _, errs := runCapture(t, "--repo", repo, "init")
	if code != exitUsage {
		t.Fatalf("code=%d err=%q, want declined (%d)", code, errs, exitUsage)
	}
	for _, want := range []string{
		"  refuse     " + p + " (not a directory in path; not written)\n",
		"  refuse     " + leaf + " (not a regular file; left in place)\n",
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("plan lacks %q: %q", want, errs)
		}
	}
	if strings.Contains(errs, "create ") {
		t.Errorf("plan counts a certain refusal under create: %q", errs)
	}

	if err := os.WriteFile(tg.Path(edited), original, 0o644); err != nil {
		t.Fatal(err)
	}
	initSeams(t, false, initFailReader{t})
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}))
	if code != exitDrift || strings.Contains(errs, "Proceed?") || strings.Contains(errs, "pass --yes") {
		t.Fatalf("code=%d err=%q, want a refusal-only run that asks nothing (exit %d)", code, errs, exitDrift)
	}
	if len(d.Written) != 0 || len(d.Refused) == 0 {
		t.Errorf("doc = %+v, want refusals only", d)
	}
	for _, r := range d.Refused {
		if !strings.HasPrefix(r.Path, ".beads/formulas/") && r.Path != leaf {
			t.Errorf("unexpected refusal %+v", r)
		}
	}
	if b, err := os.ReadFile(tg.Path(".beads/formulas")); err != nil || string(b) != "file" {
		t.Errorf("the blocking file changed: %q %v", b, err)
	}
}

type initErrReader struct{ err error }

func (r initErrReader) Read([]byte) (int, error) { return 0, r.err }

func TestInitNoOpRecordsTheRelease(t *testing.T) {
	for _, user := range []bool{false, true} {
		for _, tc := range []struct{ name, first, second, want string }{
			{"dev-then-release", "dev", "1.3.0", "1.3.0"},
			{"older-then-newer", "1.0.0", "1.3.0", "1.3.0"},
			{"newer-record-stays", "2.0.0", "1.3.0", "2.0.0"},
			{"release-then-dev", "1.3.0", "dev", "1.3.0"},
		} {
			t.Run(fmt.Sprintf("user=%v/%s", user, tc.name), func(t *testing.T) {
				repo, _ := initBare(t)
				updateSetVersion(t, tc.first)
				initFullYes(t, repo, user)
				updateSetVersion(t, tc.second)
				code, d, errs := initJSON(t, initArgv(repo, user, []string{"--json"}, "--yes"))
				if code != exitOK || !d.AlreadyInstalled {
					t.Fatalf("code=%d err=%q doc=%+v", code, errs, d)
				}
				if got := updateRecorded(t, targetFor(t, repo, user)); got != tc.want {
					t.Errorf("recorded %q, want %q", got, tc.want)
				}
			})
		}
	}
}

func TestInitChecksTheScopeRootBeforePrompting(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "missing\x1b[31m")
	initSeams(t, true, initFailReader{t})
	code, _, errs := runCapture(t, "--repo", repo, "init")
	if code != exitError || !strings.Contains(errs, "scope root") || strings.Contains(errs, "\x1b") || strings.Contains(errs, "Proceed?") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
}

func TestInitConfirmReadErrorIsNotAnAbort(t *testing.T) {
	repo, home := initBare(t)
	initSeams(t, true, initErrReader{errors.New("boom")})
	code, _, errs := runCapture(t, initArgv(repo, false, nil)...)
	if code != exitError || !strings.Contains(errs, "cannot read the answer: boom; nothing written") || strings.Contains(errs, "aborted") {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	if !initEmpty(t, repo) || !initEmpty(t, home) {
		t.Error("repo or home not empty")
	}
}

// initProfile writes a persona profile so repo-scope init has one to activate.
func initProfile(t *testing.T, repo string) string {
	t.Helper()
	dir := filepath.Join(repo, ".pi", "persona-profiles")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	profile := `{"defaultProvider": "anthropic", "defaultModel": "claude-opus-5-5"}`
	if err := os.WriteFile(filepath.Join(dir, "claude.json"), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(repo, ".pi", "settings.json")
}

func TestInitYesActivatesSettingsAfterInstall(t *testing.T) {
	repo, _ := initBare(t)
	settings := initProfile(t, repo)
	code, d, errs := initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitOK || !d.OK || d.Activation == nil || !d.Activation.Changed || d.Activation.Profile != "claude" {
		t.Fatalf("code=%d stderr=%q doc=%+v activation=%+v", code, errs, d, d.Activation)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatalf("settings not written: %v", err)
	}
	code, d, _ = initJSON(t, initArgv(repo, false, []string{"--json"}, "--yes"))
	if code != exitOK || !d.AlreadyInstalled || len(d.Written) != 0 || d.Activation != nil {
		t.Fatalf("clean re-run takes the no-op path: code=%d doc=%+v activation=%+v", code, d, d.Activation)
	}
}

func TestInitYesActivatesSettingsWhenOnlySettingsDrifted(t *testing.T) {
	repo, _ := initBare(t)
	if c, _, e := runCapture(t, initArgv(repo, false, nil, "--yes")...); c != exitOK {
		t.Fatalf("first init %d %s", c, e)
	}
	settings := initProfile(t, repo)
	code, out, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...)
	if code != exitOK || !strings.Contains(out, "activated: .pi/settings.json (profile claude)") || strings.Contains(out, "already installed") {
		t.Fatalf("code=%d out=%q stderr=%q", code, out, errs)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatalf("drifted settings not written: %v", err)
	}
	// Stale settings are re-rendered; an unowned user key survives.
	if err := os.WriteFile(settings, []byte(`{"defaultProvider":"anthropic","theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, _, e := runCapture(t, initArgv(repo, false, nil, "--yes")...); c != exitOK {
		t.Fatalf("third init %d %s", c, e)
	}
	got, err := os.ReadFile(settings)
	if err != nil || !strings.Contains(string(got), `"theme"`) || !strings.Contains(string(got), "build-orchestrator") {
		t.Fatalf("settings not re-activated: %s %v", got, err)
	}
}

func TestInitPromptPlansAndGatesSettingsActivation(t *testing.T) {
	repo, _ := initBare(t)
	if c, _, e := runCapture(t, initArgv(repo, false, nil, "--yes")...); c != exitOK {
		t.Fatalf("first init %d %s", c, e)
	}
	settings := initProfile(t, repo)
	initSeams(t, true, strings.NewReader("n\n"))
	code, _, errs := runCapture(t, initArgv(repo, false, nil)...)
	if code != exitUsage || !strings.Contains(errs, "activate   .pi/settings.json (profile claude") || !strings.Contains(errs, "aborted") {
		t.Fatalf("declined: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(settings); err == nil {
		t.Fatal("declined prompt wrote settings")
	}
	initSeams(t, true, strings.NewReader("y\n"))
	if code, _, errs = runCapture(t, initArgv(repo, false, nil)...); code != exitOK {
		t.Fatalf("accepted: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatalf("accepted prompt did not write settings: %v", err)
	}
}

func TestInitUserScopeNeverActivatesSettings(t *testing.T) {
	repo, _ := initBare(t)
	settings := initProfile(t, repo)
	code, d, errs := initJSON(t, initArgv(repo, true, []string{"--json"}, "--yes"))
	if code != exitOK || d.Activation != nil {
		t.Fatalf("code=%d stderr=%q activation=%+v", code, errs, d.Activation)
	}
	if _, err := os.Stat(settings); err == nil {
		t.Fatal("--user wrote .pi/settings.json")
	}
}
