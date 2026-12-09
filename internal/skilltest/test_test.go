//go:build unix

package skilltest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func run(t *testing.T, target string, opts Options) Report {
	t.Helper()
	r, err := Run(target, opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func script(r Report, path string) ScriptResult {
	for _, s := range r.Scripts {
		if s.Path == path {
			return s
		}
	}
	return ScriptResult{Status: "<not discovered>"}
}

const (
	goodDesc = "Converts demo files to widgets. Not for gadgets."
	goodBody = "\n<when-to-use>\n\nUse for demo files.\n\n</when-to-use>\n\n<workflow>\n\n1. Do the thing.\n\n</workflow>\n\n<stop-conditions>\n\nStop when the file is missing.\n\n</stop-conditions>\n"

	validEvals = `{"schema_version": 1, "skill": "demo", "evals": [
  {"id": "cold", "mode": "trigger", "prompt": "Convert my demo file.", "fixtures": ["fixtures/in.txt"]},
  {"id": "anti", "mode": "anti-trigger", "prompt": "Unrelated request."}
]}`
)

func skillFile(name, body string) string {
	return "---\nname: " + name + "\ndescription: " + goodDesc + "\n---\n" + body
}

// standalone builds a standalone package with extra files and returns its dir.
func standalone(t *testing.T, body string, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	files := map[string]string{"SKILL.md": skillFile("demo", body)}
	for k, v := range extra {
		files[k] = v
	}
	write(t, dir, files)
	return dir
}

// owned builds a Shachar source root with one owned skill, "alpha", whose
// package directory holds extra (paths relative to it).
func owned(t *testing.T, body string, extra map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"cmd/shachar/main.go":           "module x\n",
		".shachar/workflows/keep.txt":   "x\n",
		".shachar/skills/alpha.md":      "# Alpha\n" + body,
		".agents/skills/alpha/SKILL.md": fmt.Sprintf("---\nname: alpha\ndescription: %q\n---\n\nRead `.shachar/skills/alpha.md` now.\n", goodDesc),
	}
	for k, v := range extra {
		files[".shachar/skills/alpha/"+k] = v
	}
	write(t, root, files)
	return root
}

func TestSkillWithValidEvalsAndNoScriptsPasses(t *testing.T) {
	dir := standalone(t, goodBody, map[string]string{"evals/evals.json": validEvals, "fixtures/in.txt": "x"})
	r := run(t, dir, Options{})
	if !r.Passed() || r.ScriptsRun() != 0 || r.ScriptsSkipped() != 0 {
		t.Fatalf("report:\n%s", r.Text())
	}
	if len(r.Evals) != 1 || r.Evals[0].Cases != 2 || r.Evals[0].Path != "evals/evals.json" {
		t.Errorf("evals = %+v", r.Evals)
	}
	var got struct {
		Schema     string `json:"schema"`
		Passed     bool   `json:"passed"`
		ScriptsRun *int   `json:"scripts_run"`
	}
	b, err := r.JSON()
	if err != nil || json.Unmarshal(b, &got) != nil {
		t.Fatalf("JSON: %v\n%s", err, b)
	}
	if got.Schema != "shachar.skill.test/v1" || !got.Passed || got.ScriptsRun == nil || *got.ScriptsRun != 0 {
		t.Errorf("JSON = %s", b)
	}
}

func TestAuditErrorsFailAndWarningsDoNot(t *testing.T) {
	// A broken link is an error on an owned skill.
	root := owned(t, strings.Replace(goodBody, "Do the thing.", "See [x](alpha/nope.md).", 1), nil)
	if r := run(t, root, Options{}); r.Passed() || !r.Audit.HasErrors() {
		t.Errorf("owned audit error must fail:\n%s", r.Text())
	}
	// A missing canonical structure is only a warning on a standalone skill.
	r := run(t, standalone(t, "\n# Demo\n\nJust prose.\n", nil), Options{})
	if _, warnings := r.Audit.Counts(); warnings == 0 || !r.Passed() {
		t.Errorf("standalone warnings must pass (warnings=%d):\n%s", warnings, r.Text())
	}
}

func TestBadEvalsFailWithoutRunningScripts(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	badEvals := strings.Replace(validEvals, `"fixtures/in.txt"`, `"../outside", "fixtures/missing.txt"`, 1)
	root := owned(t, goodBody, map[string]string{
		"evals/evals.json":  badEvals,
		"scripts/test_a.sh": "touch " + marker + "\n",
	})
	r := run(t, root, Options{})
	if r.Passed() || r.EvalsProblems() != 2 {
		t.Fatalf("want 2 evals problems and a failure:\n%s", r.Text())
	}
	if s := script(r, ".shachar/skills/alpha/scripts/test_a.sh"); s.Status != StatusSkipped {
		t.Errorf("script = %+v, want skipped", s)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a script ran although evals were invalid")
	}
}

func TestStandaloneScriptsSkipByDefaultAndRunScrubbed(t *testing.T) {
	t.Setenv("SHACHAR_TEST_SECRET", "hunter2")
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	realTmp := t.TempDir()
	t.Setenv("TMPDIR", realTmp)
	check := `[ -z "${SHACHAR_TEST_SECRET+x}" ] || { echo "secret leaked"; exit 11; }
[ "$HOME" != "` + realHome + `" ] || { echo "real HOME"; exit 12; }
[ -n "$TMPDIR" ] && [ "$TMPDIR" != "` + realTmp + `" ] && [ -d "$TMPDIR" ] && echo ok > "$TMPDIR/f" || { echo "bad TMPDIR"; exit 13; }
echo ok > "$HOME/f" || { echo "HOME not writable"; exit 15; }
[ -n "$PATH" ] || exit 14
`
	dir := standalone(t, goodBody, map[string]string{"scripts/test_env.sh": check})

	r := run(t, dir, Options{})
	if s := script(r, "scripts/test_env.sh"); s.Status != StatusSkipped || !r.Passed() || r.ScriptsSkipped() != 1 || r.ScriptsRun() != 0 {
		t.Fatalf("default run must skip and still pass:\n%s", r.Text())
	}

	r = run(t, dir, Options{RunScripts: true})
	if s := script(r, "scripts/test_env.sh"); s.Status != StatusPassed || !r.Passed() || r.ScriptsRun() != 1 {
		t.Fatalf("--run-scripts: %+v\n%s", s, r.Text())
	}
	if entries, _ := os.ReadDir(realHome); len(entries) != 0 {
		t.Errorf("script wrote into the real HOME: %v", entries)
	}
	if entries, _ := os.ReadDir(realTmp); len(entries) != 0 {
		t.Errorf("script wrote into the real TMPDIR: %v", entries)
	}
}

func TestOwnedScriptsAutoRunAndReportDeterministically(t *testing.T) {
	exec := "#!/bin/sh\necho from-exec\n"
	root := owned(t, goodBody, map[string]string{
		"scripts/test_b_fail.sh": "echo boom\necho more >&2\nhead -c 30000 /dev/zero | tr '\\0' x\nexit 3\n",
		"scripts/test_a_pass.sh": "exit 0\n",
		"tests/test_exec":        exec,
		"scripts/helper.sh":      "exit 1\n", // not test_*
		"scripts/test_notes.md":  "exit 1\n", // not a script
	})
	if err := os.Chmod(filepath.Join(root, ".shachar/skills/alpha/tests/test_exec"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, Options{})
	base := ".shachar/skills/alpha/"
	if r.Passed() || r.ScriptsRun() != 3 || r.ScriptsFailed() != 1 {
		t.Fatalf("want 3 run, 1 failed:\n%s", r.Text())
	}
	if s := script(r, base+"scripts/test_a_pass.sh"); s.Status != StatusPassed {
		t.Errorf("pass = %+v", s)
	}
	if s := script(r, base+"tests/test_exec"); s.Status != StatusPassed {
		t.Errorf("exec = %+v", s)
	}
	f := script(r, base+"scripts/test_b_fail.sh")
	if f.Status != StatusFailed || f.ExitCode != 3 || !strings.Contains(f.Output, "boom") || !strings.Contains(f.Output, "more") || !strings.HasSuffix(f.Output, "[output truncated]") {
		t.Errorf("fail = %+v", f)
	}
	var order []string
	for _, s := range r.Scripts {
		order = append(order, s.Path)
	}
	if strings.Join(order, " ") != base+"scripts/test_a_pass.sh "+base+"scripts/test_b_fail.sh "+base+"tests/test_exec" {
		t.Errorf("scripts not sorted: %v", order)
	}
	again := run(t, root, Options{})
	j1, _ := r.JSON()
	j2, _ := again.JSON()
	if r.Text() != again.Text() || string(j1) != string(j2) {
		t.Error("report is not deterministic")
	}
}

// alive reports whether pid is a running process. A killed process whose
// parent never reaps it (an orphan under a container's non-init PID 1) stays a
// zombie and still answers signal 0, so a zombie counts as dead.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// Reaped between the signal and the read, or no procfs: signal 0
		// is all we have.
		return syscall.Kill(pid, 0) == nil
	}
	// The state field follows the parenthesised command name, which may itself
	// contain parentheses or spaces.
	i := strings.LastIndexByte(string(stat), ')')
	if i < 0 || i+2 >= len(stat) {
		return true
	}
	return stat[i+2] != 'Z' && stat[i+2] != 'X'
}

func TestTimedOutScriptFailsAndItsProcessGroupIsKilled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	dir := standalone(t, goodBody, map[string]string{
		"scripts/test_hang.sh": "sleep 60 &\necho $! > \"" + pidFile + ".tmp\"\nmv \"" + pidFile + ".tmp\" \"" + pidFile + "\"\nwait\n",
	})
	start := time.Now()
	r := run(t, dir, Options{RunScripts: true, Timeout: 1500 * time.Millisecond})
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("run took %v", took)
	}
	if s := script(r, "scripts/test_hang.sh"); s.Status != StatusTimeout || r.Passed() || r.ScriptsFailed() != 1 {
		t.Fatalf("want timeout failure:\n%s", r.Text())
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Error("the script's background child survived the timeout")
	}
}

func TestSymlinkedScriptIsRefusedNotFollowed(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	outside := filepath.Join(t.TempDir(), "evil.sh")
	if err := os.WriteFile(outside, []byte("touch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := standalone(t, goodBody, map[string]string{"scripts/test_ok.sh": "exit 0\n"})
	if err := os.Symlink(outside, filepath.Join(dir, "scripts", "test_evil.sh")); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []Options{{RunScripts: true}, {}} { // the refusal holds even when scripts are skipped
		r := run(t, dir, opts)
		if s := script(r, "scripts/test_evil.sh"); s.Status != StatusRefused || r.Passed() {
			t.Fatalf("opts %+v: want refused failure:\n%s", opts, r.Text())
		}
		want := StatusSkipped
		if opts.RunScripts {
			want = StatusPassed
		}
		if s := script(r, "scripts/test_ok.sh"); s.Status != want {
			t.Errorf("opts %+v: test_ok.sh = %+v, want %s", opts, s, want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the symlink target was executed")
	}
}
