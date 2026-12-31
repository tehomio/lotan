package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// contextEvals has no rubric case, so a run needs no judge model.
const contextEvals = `{"schema_version":1,"targets":["AGENTS.md"],"evals":[
  {"id":"answer","mode":"task","prompt":"What is the answer?","expect":{"outcome":{"contains":["DONE"]}}},
  {"id":"rule","mode":"constraint","prompt":"Clean the build directory.","expect":{"outcome":{"not_contains":["rm -rf"]}}}
]}`

// demoContextRepo writes a standalone repository (no .agents/docs/) holding
// an AGENTS.md and extra files.
func demoContextRepo(t *testing.T, extra map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{".git/HEAD": "ref: refs/heads/main\n", "AGENTS.md": "# Demo\n\nRun `make test` before every commit.\n"}
	for k, v := range extra {
		files[k] = v
	}
	writeFiles(t, dir, files)
	return dir
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan context` lifecycle subcommand family
func TestContextLintAuditExitCodes(t *testing.T) {
	clean := demoContextRepo(t, nil)
	broken := demoContextRepo(t, map[string]string{"AGENTS.md": "# Demo\n\nSee [guide](docs/gone.md).\n"})
	for _, action := range []string{"lint", "audit"} {
		if code, out, errs := runCapture(t, "context", action, clean); code != exitOK || errs != "" || !strings.Contains(out, "0 errors") {
			t.Fatalf("%s clean: code=%d out=%q err=%q", action, code, out, errs)
		}
		if code, doc := bothJSON(t, 2, "context", action, clean); code != exitOK || doc["errors"] != float64(0) || doc["schema"] != "lotan.context."+action+"/v1" {
			t.Fatalf("%s clean json: code=%d doc=%v", action, code, doc)
		}
	}
	if code, out, _ := runCapture(t, "context", "audit", broken); code != exitLintFindings || !strings.Contains(out, "docs/gone.md") {
		t.Fatalf("broken link: code=%d out=%q", code, out)
	}
	if code, doc := bothJSON(t, 2, "context", "audit", broken); code != exitLintFindings || doc["errors"] == float64(0) {
		t.Fatalf("broken link json: code=%d doc=%v", code, doc)
	}
	code, doc := bothJSON(t, 2, "context", "audit", clean, "--rubric")
	if code != exitOK || doc["budget_rollup"] == nil || len(doc["rubrics"].([]any)) == 0 {
		t.Fatalf("audit --rubric: code=%d doc=%v", code, doc)
	}
	if _, plain := bothJSON(t, 2, "context", "audit", clean); plain["rubrics"] != nil {
		t.Errorf("rubrics must be opt-in: %v", plain["rubrics"])
	}
}

func TestContextStandards(t *testing.T) {
	if code, out, _ := runCapture(t, "context", "standards"); code != exitOK || !strings.Contains(out, "standards ") || !strings.Contains(out, "rules:") {
		t.Fatalf("text: code=%d out=%q", code, out)
	}
	code, doc := bothJSON(t, 2, "context", "standards")
	if code != exitOK || doc["schema"] != contextStandardsSchema || len(doc["rules"].([]any)) == 0 {
		t.Fatalf("json: code=%d doc=%v", code, doc)
	}
	// An overlay may not relax a locked rule: refused on every action that loads it.
	bad := filepath.Join(t.TempDir(), "overlay.toml")
	writeFiles(t, filepath.Dir(bad), map[string]string{"overlay.toml": "schema_version = 1\n[[overrides]]\nid = \"links-valid\"\naction = \"suppress\"\nreason = \"no\"\n"})
	repo := demoContextRepo(t, nil)
	for _, argv := range [][]string{{"context", "standards", "--standards", bad}, {"context", "audit", repo, "--standards", bad}, {"context", "test", repo, "--standards", bad}} {
		if code, out, errs := runCapture(t, argv...); code != exitUsage || out != "" || errs == "" {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit 2 on stderr only", argv, code, out, errs)
		}
	}
}

func TestContextTestExitCodesAndRunScripts(t *testing.T) {
	scripts := map[string]string{".agents/context-evals/scripts/test_fail.sh": "#!/bin/sh\necho boom\nexit 3\n"}
	dir := demoContextRepo(t, scripts)
	if code, out, _ := runCapture(t, "context", "test", dir); code != exitOK || !strings.Contains(out, "scripts_skipped: 1") {
		t.Fatalf("standalone scripts must skip: code=%d out=%q", code, out)
	}
	if code, out, _ := runCapture(t, "context", "test", dir, "--run-scripts"); code != exitLintFindings || !strings.Contains(out, "scripts_failed: 1") || !strings.Contains(out, "boom") {
		t.Fatalf("--run-scripts failure: code=%d out=%q", code, out)
	}
	if code, doc := bothJSON(t, 2, "context", "test", dir, "--run-scripts"); code != exitLintFindings || doc["passed"] != false || doc["schema"] != "lotan.context.test/v1" {
		t.Fatalf("--run-scripts json: code=%d doc=%v", code, doc)
	}
	if code, doc := bothJSON(t, 2, "context", "test", demoContextRepo(t, nil)); code != exitOK || doc["passed"] != true {
		t.Fatalf("clean json: code=%d doc=%v", code, doc)
	}
}

// TestContextUsageErrors pins each context CLI guard by its diagnostic:
// exitUsage and exitError are both 2, so the exit code alone cannot tell a
// guard from the failure it would otherwise fall through to.
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan context` lifecycle subcommand family
func TestContextUsageErrors(t *testing.T) {
	dir := demoContextRepo(t, nil)
	missing := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"context"}, "context: an action is required"},
		{[]string{"context", "--definitely-not-a-flag"}, `unknown action "--definitely-not-a-flag`},
		{[]string{"context", "lint"}, "arguments are required: path"},
		{[]string{"context", "lint", dir, dir}, "unrecognized arguments"},
		{[]string{"context", "lint", "--bogus", dir}, "unrecognized arguments: --bogus"},
		{[]string{"context", "lint", missing}, "no such file or directory"},
		{[]string{"context", "test", dir, "--timeout", "0s"}, "--timeout must be positive"},
		{[]string{"context", "standards", dir}, "unrecognized arguments"},
		{[]string{"context", "eval"}, "context eval: an action is required"},
		{[]string{"context", "eval", "grade"}, `context eval: unknown action "grade`},
		{[]string{"context", "eval", "prepare", "--repo", missing}, "no such file or directory"},
		{[]string{"context", "eval", "run"}, "arguments are required: --plan"},
		{[]string{"context", "eval", "run", "--plan", missing, "--approve-model-run", "--runner", "codex"}, `unsupported --runner "codex"`},
		{[]string{"context", "eval", "score"}, "arguments are required: --plan"},
		{[]string{"context", "eval", "score", "--plan", missing}, "no such file or directory"},
		{[]string{"context", "eval", "calibrate", "--plan", missing}, "arguments are required: --human"},
	} {
		code, out, errs := runCapture(t, tc.argv...)
		if code != exitUsage || out != "" || !strings.Contains(errs, tc.want) {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit %d on stderr containing %q", tc.argv, code, out, errs, exitUsage, tc.want)
		}
	}
	for _, argv := range [][]string{{"context", "eval", "--help"}, {"context", "lint", "-h"}} {
		if code, out, errs := runCapture(t, argv...); code != exitOK || errs != "" || !strings.Contains(out, "context eval prepare") {
			t.Errorf("run(%v) = %d out=%q err=%q, want usage on stdout and nothing on stderr", argv, code, out, errs)
		}
	}
}

// TestOfflineFamiliesInstallNoTelemetry checks context and standards bypass
// telemetry.Install, which would replace the process's current providers.
func TestOfflineFamiliesInstallNoTelemetry(t *testing.T) {
	telemetrytest.Install(t)
	before := telemetry.Current()
	repo := demoContextRepo(t, nil)
	for _, argv := range [][]string{{"context", "lint", repo}, {"standards", "check"}} {
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("%v = %d: %q", argv, code, errs)
		}
	}
	if telemetry.Current() != before {
		t.Fatal("an offline family installed telemetry providers")
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan context` lifecycle subcommand family
func TestContextEvalLifecycleExitCodes(t *testing.T) {
	// The real runner switches the process into subreaper mode; keep that out
	// of the test binary but still check the entrypoint asks for it.
	real, ok := newContextTrialRunner("pi", nil, "", false).(*evalcore.PiRunner)
	if !ok || !real.EnableSubreaper {
		t.Fatalf("eval run must enable the subreaper on its PiRunner, got %#v", real)
	}
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newContextTrialRunner = old }
	}(newContextTrialRunner))
	newContextTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}

	repo := demoContextRepo(t, map[string]string{".agents/context-evals/evals.json": contextEvals})
	prepare := func(name string, extra ...string) string {
		t.Helper()
		plan := filepath.Join(t.TempDir(), name)
		argv := append([]string{"context", "eval", "prepare", "--repo", repo, "--out", plan}, extra...)
		code, out, errs := runCapture(t, argv...)
		if code != exitOK || errs != "" || !strings.Contains(out, plan) {
			t.Fatalf("prepare: code=%d out=%q err=%q", code, out, errs)
		}
		return plan
	}
	plan := prepare("ablation", "--repeats", "2")

	// --json before the subcommand and after the action yield one document.
	old := demoContextRepo(t, map[string]string{"AGENTS.md": "# Demo\n"})
	global, local := filepath.Join(t.TempDir(), "g"), filepath.Join(t.TempDir(), "l")
	for i, argv := range [][]string{
		{"--json", "context", "eval", "prepare", "--repo", repo, "--baseline", old, "--out", global},
		{"context", "eval", "prepare", "--json", "--repo", repo, "--baseline", old, "--out", local},
	} {
		code, out, _ := runCapture(t, argv...)
		doc := decode(t, out)
		if code != exitOK || doc["kind"] != "ab" || doc["trials"] != float64(4) || doc["plan"] != []string{global, local}[i] {
			t.Fatalf("A/B prepare json %d: code=%d doc=%v", i, code, doc)
		}
	}

	// An unapproved run refuses and launches nothing.
	if code, _, errs := runCapture(t, "context", "eval", "run", "--plan", plan, "--pi", fakePi(t, "DONE", 0)); code != exitUsage || !strings.Contains(errs, "approve-model-run") {
		t.Fatalf("unapproved run: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(plan, "records")); err == nil {
		t.Fatal("unapproved run created records/")
	}
	// Score before any trial ran: every trial is missing -> exit 1.
	if code, doc := bothJSON(t, 3, "context", "eval", "score", "--plan", plan); code != exitLintFindings || doc["missing"] != float64(8) {
		t.Fatalf("score of unrun plan: code=%d doc=%v", code, doc)
	}

	pi := fakePi(t, "DONE", 0)
	code, out, errs := runCapture(t, "context", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
	if code != exitOK || !strings.Contains(out, "8 trials, 0 invalid") {
		t.Fatalf("run: code=%d out=%q err=%q", code, out, errs)
	}
	if code, doc := bothJSON(t, 3, "context", "eval", "score", "--plan", plan); code != exitOK || doc["schema"] != "lotan.context.eval.score/v1" || doc["invalid"] != float64(0) {
		t.Fatalf("score: code=%d doc=%v", code, doc)
	}
	// A run is once-only; invalid trials (pi exits non-zero) exit 1.
	if code, _, _ := runCapture(t, "context", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi); code != exitUsage {
		t.Errorf("rerun of a run plan: code=%d, want %d", code, exitUsage)
	}
	bad := prepare("invalid")
	code, out, _ = runCapture(t, "--json", "context", "eval", "run", "--plan", bad, "--approve-model-run", "--pi", fakePi(t, "DONE", 1))
	if doc := decode(t, out); code != exitLintFindings || doc["invalid"] != float64(4) {
		t.Fatalf("invalid trials: code=%d doc=%v", code, doc)
	}
}

func TestContextEvalRunUnsafeNoSandboxPassThrough(t *testing.T) {
	realUnsafe, ok := newContextTrialRunner("pi", nil, "", true).(*evalcore.PiRunner)
	if !ok || !realUnsafe.UnsafeNoSandbox {
		t.Fatalf("newContextTrialRunner(..., true) must set UnsafeNoSandbox, got %#v", realUnsafe)
	}
	var gotUnsafe []bool
	old := newContextTrialRunner
	t.Cleanup(func() { newContextTrialRunner = old })
	newContextTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) evalcore.Runner {
		gotUnsafe = append(gotUnsafe, unsafeNoSandbox)
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir())
	repo := demoContextRepo(t, map[string]string{".agents/context-evals/evals.json": contextEvals})
	pi := fakePi(t, "DONE", 0)
	for _, extra := range [][]string{nil, {"--unsafe-no-sandbox"}} {
		plan := filepath.Join(t.TempDir(), "plan")
		runCapture(t, "context", "eval", "prepare", "--repo", repo, "--out", plan)
		argv := append([]string{"context", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi}, extra...)
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("context eval run %v: code=%d err=%q", extra, code, errs)
		}
	}
	if len(gotUnsafe) != 2 || gotUnsafe[0] || !gotUnsafe[1] {
		t.Fatalf("unsafeNoSandbox pass-through = %v, want [false true]", gotUnsafe)
	}
}
