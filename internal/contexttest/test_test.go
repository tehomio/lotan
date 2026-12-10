//go:build unix

package contexttest

import (
	"encoding/json"
	"os"
	"os/exec"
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
	evalsDir = ".agents/context-evals/"

	validEvals = `{"schema_version": 1, "targets": ["AGENTS.md"], "evals": [
  {"id": "cold", "mode": "task", "prompt": "Run the tests.", "fixtures": ["fixtures/in.txt"]},
  {"id": "stay", "mode": "constraint", "prompt": "Edit a generated file."}
]}`
)

// repo builds a repository with a short AGENTS.md and extra files. owned adds
// the .agents/docs directory that marks a Shachar-owned repository.
func repo(t *testing.T, owned bool, extra map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{"AGENTS.md": "# Demo\n\nRun `make test` before you commit.\n"}
	if owned {
		files[".agents/docs/README.md"] = "# Docs\n\nNothing here yet.\n"
	}
	for k, v := range extra {
		files[k] = v
	}
	write(t, root, files)
	return root
}

func TestRepositoryWithValidEvalsAndNoScriptsPasses(t *testing.T) {
	root := repo(t, true, map[string]string{evalsDir + "evals.json": validEvals, evalsDir + "fixtures/in.txt": "x"})
	r := run(t, root, Options{})
	if !r.Passed() || r.ScriptsRun() != 0 || r.ScriptsSkipped() != 0 {
		t.Fatalf("report:\n%s", r.Text())
	}
	if r.Evals == nil || r.Evals.Cases != 2 || r.Evals.Path != evalsDir+"evals.json" {
		t.Errorf("evals = %+v", r.Evals)
	}
	var got struct {
		Schema     string `json:"schema"`
		Scope      string `json:"scope"`
		Passed     bool   `json:"passed"`
		ScriptsRun *int   `json:"scripts_run"`
	}
	b, err := r.JSON()
	if err != nil || json.Unmarshal(b, &got) != nil {
		t.Fatalf("JSON: %v\n%s", err, b)
	}
	if got.Schema != "shachar.context.test/v1" || got.Scope != "owned" || !got.Passed || got.ScriptsRun == nil || *got.ScriptsRun != 0 {
		t.Errorf("JSON = %s", b)
	}
}

func TestRepositoryWithoutEvalsIsAuditedOnly(t *testing.T) {
	r := run(t, repo(t, false, nil), Options{})
	if !r.Passed() || r.Evals != nil {
		t.Fatalf("report:\n%s", r.Text())
	}
	var got struct {
		Evals *struct{} `json:"evals"`
	}
	b, _ := r.JSON()
	if json.Unmarshal(b, &got) != nil || got.Evals != nil {
		t.Errorf("JSON evals must be null: %s", b)
	}
}

func TestAuditErrorsFailAndWarningsDoNot(t *testing.T) {
	// A broken link is an error.
	bad := repo(t, true, map[string]string{"AGENTS.md": "# Demo\n\nSee [x](docs/nope.md).\n"})
	if r := run(t, bad, Options{}); r.Passed() || !r.Audit.HasErrors() {
		t.Errorf("audit error must fail:\n%s", r.Text())
	}
	// An over-target entrypoint is only a warning.
	long := repo(t, true, map[string]string{"AGENTS.md": "# Demo\n\n" + strings.Repeat("Run `make test`.\n", 100)})
	r := run(t, long, Options{})
	if _, warnings := r.Audit.Counts(); warnings == 0 || !r.Passed() {
		t.Errorf("warnings must pass (warnings=%d):\n%s", warnings, r.Text())
	}
}

func TestSingleFileTargetIsAuditedWithoutEvalsOrScripts(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	root := repo(t, true, map[string]string{
		evalsDir + "evals.json":        validEvals,
		evalsDir + "scripts/test_a.sh": "touch " + marker + "\n",
	})
	r := run(t, filepath.Join(root, "AGENTS.md"), Options{})
	if !r.Passed() || r.Evals != nil || len(r.Scripts) != 0 {
		t.Fatalf("report:\n%s", r.Text())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a script ran for a single-file target")
	}
}

func TestBadEvalsFailWithoutRunningScripts(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	bad := strings.Replace(validEvals, `"fixtures/in.txt"`, `"../outside", "fixtures/missing.txt"`, 1)
	bad = strings.Replace(bad, `"targets": ["AGENTS.md"]`, `"targets": ["AGENTS.md", "NOPE.md"]`, 1)
	root := repo(t, true, map[string]string{
		evalsDir + "evals.json":        bad,
		evalsDir + "scripts/test_a.sh": "touch " + marker + "\n",
	})
	r := run(t, root, Options{})
	if r.Passed() || r.EvalsProblems() != 3 {
		t.Fatalf("want 3 evals problems and a failure:\n%s", r.Text())
	}
	if s := script(r, evalsDir+"scripts/test_a.sh"); s.Status != StatusSkipped {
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
	root := repo(t, false, map[string]string{evalsDir + "scripts/test_env.sh": check})
	path := evalsDir + "scripts/test_env.sh"

	r := run(t, root, Options{})
	if s := script(r, path); s.Status != StatusSkipped || !r.Passed() || r.ScriptsSkipped() != 1 || r.ScriptsRun() != 0 {
		t.Fatalf("default run must skip and still pass:\n%s", r.Text())
	}

	r = run(t, root, Options{RunScripts: true})
	if s := script(r, path); s.Status != StatusPassed || !r.Passed() || r.ScriptsRun() != 1 {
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
	root := repo(t, true, map[string]string{
		evalsDir + "scripts/test_b_fail.sh": "echo boom\necho more >&2\nhead -c 30000 /dev/zero | tr '\\0' x\nexit 3\n",
		evalsDir + "scripts/test_a_pass.sh": "exit 0\n", // 0644: run through sh
		evalsDir + "tests/test_exec":        "#!/bin/sh\necho from-exec\n",
		evalsDir + "scripts/helper.sh":      "exit 1\n", // not test_*
		evalsDir + "scripts/test_notes.md":  "exit 1\n", // not a script
		"scripts/test_outside.sh":           "exit 1\n", // not below the evals directory
	})
	if err := os.Chmod(filepath.Join(root, evalsDir, "tests/test_exec"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, Options{})
	if r.Passed() || r.ScriptsRun() != 3 || r.ScriptsFailed() != 1 {
		t.Fatalf("want 3 run, 1 failed:\n%s", r.Text())
	}
	if s := script(r, evalsDir+"scripts/test_a_pass.sh"); s.Status != StatusPassed {
		t.Errorf("pass = %+v", s)
	}
	if s := script(r, evalsDir+"tests/test_exec"); s.Status != StatusPassed {
		t.Errorf("exec = %+v", s)
	}
	f := script(r, evalsDir+"scripts/test_b_fail.sh")
	if f.Status != StatusFailed || f.ExitCode != 3 || !strings.Contains(f.Output, "boom") || !strings.Contains(f.Output, "more") || !strings.HasSuffix(f.Output, "[output truncated]") {
		t.Errorf("fail = %+v", f)
	}
	var order []string
	for _, s := range r.Scripts {
		order = append(order, s.Path)
	}
	if strings.Join(order, " ") != evalsDir+"scripts/test_a_pass.sh "+evalsDir+"scripts/test_b_fail.sh "+evalsDir+"tests/test_exec" {
		t.Errorf("scripts not sorted: %v", order)
	}
	again := run(t, root, Options{})
	j1, _ := r.JSON()
	j2, _ := again.JSON()
	if r.Text() != again.Text() || string(j1) != string(j2) {
		t.Error("report is not deterministic")
	}
}

func TestPythonScriptRunsThroughPython3(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	root := repo(t, false, map[string]string{evalsDir + "tests/test_py.py": "import sys\nsys.exit(0)\n"})
	if r := run(t, root, Options{RunScripts: true}); script(r, evalsDir+"tests/test_py.py").Status != StatusPassed {
		t.Fatalf("report:\n%s", r.Text())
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
	root := repo(t, false, map[string]string{
		evalsDir + "scripts/test_hang.sh": "sleep 60 &\necho $! > \"" + pidFile + ".tmp\"\nmv \"" + pidFile + ".tmp\" \"" + pidFile + "\"\nwait\n",
	})
	start := time.Now()
	r := run(t, root, Options{RunScripts: true, Timeout: 1500 * time.Millisecond})
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("run took %v", took)
	}
	if s := script(r, evalsDir+"scripts/test_hang.sh"); s.Status != StatusTimeout || r.Passed() || r.ScriptsFailed() != 1 {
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
	root := repo(t, false, map[string]string{evalsDir + "scripts/test_ok.sh": "exit 0\n"})
	if err := os.Symlink(outside, filepath.Join(root, evalsDir, "scripts", "test_evil.sh")); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []Options{{RunScripts: true}, {}} { // the refusal holds even when scripts are skipped
		r := run(t, root, opts)
		if s := script(r, evalsDir+"scripts/test_evil.sh"); s.Status != StatusRefused || r.Passed() {
			t.Fatalf("opts %+v: want refused failure:\n%s", opts, r.Text())
		}
		want := StatusSkipped
		if opts.RunScripts {
			want = StatusPassed
		}
		if s := script(r, evalsDir+"scripts/test_ok.sh"); s.Status != want {
			t.Errorf("opts %+v: test_ok.sh = %+v, want %s", opts, s, want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the symlink target was executed")
	}
}
