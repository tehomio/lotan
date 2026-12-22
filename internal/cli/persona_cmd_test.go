package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

const (
	personaBody  = "\n<role>\n\nYou do the work.\n\n</role>\n\n<boundaries>\n\nStay in scope.\n\n</boundaries>\n\n<workflow>\n\n1. Do the thing.\n\n</workflow>\n\n<escalation>\n\nHand back what is not yours.\n\n</escalation>\n"
	personaEvals = `{"schema_version":1,"persona":"demo","evals":[{"id":"c1","mode":"task","prompt":"Convert it.","expect":{"outcome":{"contains":["DONE"]}}}]}`
)

// demoPersona writes a standalone persona package named demo with body and
// extra files.
func demoPersona(t *testing.T, body string, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	files := map[string]string{"PERSONA.md": "---\nname: demo\ndescription: Converts demo files to widgets. Never edits gadgets.\n---\n" + body}
	for k, v := range extra {
		files[k] = v
	}
	writeFiles(t, dir, files)
	return dir
}

func TestPersonaLintAuditExitCodes(t *testing.T) {
	clean := demoPersona(t, personaBody, nil)
	broken := demoPersona(t, personaBody+brokenRef, nil)
	for _, action := range []string{"lint", "audit"} {
		if code, out, errs := runCapture(t, "persona", action, clean); code != exitOK || errs != "" || !strings.Contains(out, "0 errors") {
			t.Fatalf("%s clean: code=%d out=%q err=%q", action, code, out, errs)
		}
		if code, doc := bothJSON(t, 2, "persona", action, clean); code != exitOK || doc["errors"] != float64(0) {
			t.Fatalf("%s clean json: code=%d doc=%v", action, code, doc)
		}
		if code, out, _ := runCapture(t, "persona", action, broken); code != exitLintFindings || !strings.Contains(out, "link-missing") {
			t.Fatalf("%s finding: code=%d out=%q", action, code, out)
		}
		if code, doc := bothJSON(t, 2, "persona", action, broken); code != exitLintFindings || doc["errors"] == float64(0) {
			t.Fatalf("%s finding json: code=%d doc=%v", action, code, doc)
		}
	}
	code, doc := bothJSON(t, 2, "persona", "audit", clean, "--rubric")
	if code != exitOK || doc["standards_version"] == "" || len(doc["rubrics"].([]any)) == 0 {
		t.Fatalf("audit --rubric: code=%d doc=%v", code, doc)
	}
	if _, plain := bothJSON(t, 2, "persona", "audit", clean); plain["rubrics"] != nil {
		t.Errorf("rubrics must be opt-in: %v", plain["rubrics"])
	}
}

func TestPersonaStandards(t *testing.T) {
	if code, out, _ := runCapture(t, "persona", "standards"); code != exitOK || !strings.Contains(out, "standards ") || !strings.Contains(out, "rules:") {
		t.Fatalf("text: code=%d out=%q", code, out)
	}
	code, doc := bothJSON(t, 2, "persona", "standards")
	if code != exitOK || doc["schema"] != personaStandardsSchema || len(doc["rules"].([]any)) == 0 {
		t.Fatalf("json: code=%d doc=%v", code, doc)
	}
	bad := filepath.Join(t.TempDir(), "overlay.toml")
	writeFiles(t, filepath.Dir(bad), map[string]string{"overlay.toml": "schema_version = 99\n"})
	for _, argv := range [][]string{{"persona", "standards", "--standards", bad}, {"persona", "audit", demoPersona(t, personaBody, nil), "--standards", bad}} {
		if code, out, errs := runCapture(t, argv...); code != exitUsage || out != "" || errs == "" {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit 2 on stderr only", argv, code, out, errs)
		}
	}
}

func TestPersonaTestExitCodesAndRunScripts(t *testing.T) {
	dir := demoPersona(t, personaBody, map[string]string{"evals/scripts/test_fail.sh": "#!/bin/sh\necho boom\nexit 3\n"})
	if code, out, _ := runCapture(t, "persona", "test", dir); code != exitOK || !strings.Contains(out, "scripts_skipped: 1") || !strings.Contains(out, "scripts_run: 0") {
		t.Fatalf("standalone scripts must skip: code=%d out=%q", code, out)
	}
	if code, out, _ := runCapture(t, "persona", "test", dir, "--run-scripts"); code != exitLintFindings || !strings.Contains(out, "scripts_failed: 1") || !strings.Contains(out, "boom") {
		t.Fatalf("--run-scripts failure: code=%d out=%q", code, out)
	}
	if code, doc := bothJSON(t, 2, "persona", "test", dir, "--run-scripts"); code != exitLintFindings || doc["passed"] != false {
		t.Fatalf("--run-scripts json: code=%d doc=%v", code, doc)
	}
	if code, doc := bothJSON(t, 2, "persona", "test", demoPersona(t, personaBody, nil)); code != exitOK || doc["passed"] != true {
		t.Fatalf("clean json: code=%d doc=%v", code, doc)
	}
}

// TestPersonaUsageErrors pins each persona CLI guard by its diagnostic.
// exitUsage and exitError are both 2, so the exit code alone cannot tell a
// guard from the admission failure it would otherwise fall through to: every
// row must name the specific complaint.
func TestPersonaUsageErrors(t *testing.T) {
	dir := demoPersona(t, personaBody, nil)
	missing := filepath.Join(dir, "missing")
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"persona"}, "persona: an action is required"},
		{[]string{"persona", "--definitely-not-a-flag"}, `unknown action "--definitely-not-a-flag`},
		{[]string{"persona", "lint"}, "arguments are required: path"},
		{[]string{"persona", "lint", dir, dir}, "unrecognized arguments"},
		{[]string{"persona", "lint", "--bogus", dir}, "unrecognized arguments: --bogus"},
		{[]string{"persona", "lint", missing}, "no such file or directory"},
		{[]string{"persona", "test", dir, "--timeout", "0s"}, "--timeout must be positive"},
		{[]string{"persona", "test", missing}, "no such file or directory"},
		{[]string{"persona", "standards", dir}, "unrecognized arguments"},
		{[]string{"persona", "eval"}, "persona eval: an action is required"},
		{[]string{"persona", "eval", "grade"}, `persona eval: unknown action "grade`},
		{[]string{"persona", "eval", "prepare"}, "arguments are required: --persona"},
		{[]string{"persona", "eval", "prepare", "--persona", missing}, "no such file or directory"},
		{[]string{"persona", "eval", "run"}, "arguments are required: --plan"},
		{[]string{"persona", "eval", "run", "--plan", missing, "--approve-model-run", "--runner", "codex"}, `unsupported --runner "codex"`},
		{[]string{"persona", "eval", "score", "stray"}, "unrecognized arguments: stray"},
		{[]string{"persona", "eval", "score"}, "arguments are required: --plan"},
		{[]string{"persona", "eval", "score", "--plan", missing}, "no such file or directory"},
		{[]string{"persona", "eval", "calibrate"}, "arguments are required: --plan"},
		{[]string{"persona", "eval", "calibrate", "--plan", missing}, "arguments are required: --human"},
		{[]string{"persona", "eval", "calibrate", "--plan", missing, "--human", missing}, "no such file or directory"},
	} {
		code, out, errs := runCapture(t, tc.argv...)
		if code != exitUsage || out != "" || !strings.Contains(errs, tc.want) {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit %d on stderr containing %q", tc.argv, code, out, errs, exitUsage, tc.want)
		}
	}
	for _, argv := range [][]string{{"persona", "eval", "--help"}, {"persona", "lint", "-h"}} {
		if code, out, errs := runCapture(t, argv...); code != exitOK || errs != "" || !strings.Contains(out, "persona eval prepare") {
			t.Errorf("run(%v) = %d out=%q err=%q, want usage on stdout and nothing on stderr", argv, code, out, errs)
		}
	}
}

// TestPersonaInstallsNoTelemetry checks the offline persona family bypasses
// telemetry.Install, which would replace the process's current providers.
func TestPersonaInstallsNoTelemetry(t *testing.T) {
	telemetrytest.Install(t)
	before := telemetry.Current()
	if code, _, errs := runCapture(t, "persona", "lint", demoPersona(t, personaBody, nil)); code != exitOK {
		t.Fatalf("persona lint = %d: %q", code, errs)
	}
	if telemetry.Current() != before {
		t.Fatal("persona installed telemetry providers")
	}
}

func TestPersonaEvalLifecycleExitCodes(t *testing.T) {
	// The real runner switches the process into subreaper mode; keep that out
	// of the test binary but still check the entrypoint asks for it.
	real, ok := newPersonaTrialRunner("pi", nil, "", false).(*evalcore.PiRunner)
	if !ok || !real.EnableSubreaper {
		t.Fatalf("eval run must enable the subreaper on its PiRunner, got %#v", real)
	}
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newPersonaTrialRunner = old }
	}(newPersonaTrialRunner))
	newPersonaTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}

	persona := demoPersona(t, personaBody, map[string]string{"evals/evals.json": personaEvals})
	prepare := func(name string, extra ...string) string {
		t.Helper()
		plan := filepath.Join(t.TempDir(), name)
		argv := append([]string{"persona", "eval", "prepare", "--persona", persona, "--out", plan}, extra...)
		code, out, errs := runCapture(t, argv...)
		if code != exitOK || errs != "" || !strings.Contains(out, plan) {
			t.Fatalf("prepare: code=%d out=%q err=%q", code, out, errs)
		}
		return plan
	}
	plan := prepare("ablation", "--repeats", "2")
	old := demoPersona(t, personaBody+"\nBe terse.\n", nil)
	// --json before the subcommand and after the action yield one document.
	global, local := filepath.Join(t.TempDir(), "g"), filepath.Join(t.TempDir(), "l")
	for i, argv := range [][]string{
		{"--json", "persona", "eval", "prepare", "--persona", persona, "--baseline", old, "--out", global},
		{"persona", "eval", "prepare", "--json", "--persona", persona, "--baseline", old, "--out", local},
	} {
		code, out, _ := runCapture(t, argv...)
		doc := decode(t, out)
		if code != exitOK || doc["kind"] != "ab" || doc["trials"] != float64(2) || doc["plan"] != []string{global, local}[i] {
			t.Fatalf("A/B prepare json %d: code=%d doc=%v", i, code, doc)
		}
	}

	// Unapproved run refuses and launches nothing; so does an unset key.
	if code, _, errs := runCapture(t, "persona", "eval", "run", "--plan", plan, "--pi", fakePi(t, "DONE", 0)); code != exitUsage || !strings.Contains(errs, "approve-model-run") {
		t.Fatalf("unapproved run: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(plan, "records")); err == nil {
		t.Fatal("unapproved run created records/")
	}
	t.Setenv("PERSONA_TEST_KEY", "")
	if code, _, errs := runCapture(t, "persona", "eval", "run", "--plan", plan, "--approve-model-run", "--key-env", "PERSONA_TEST_KEY"); code != exitUsage || !strings.Contains(errs, "PERSONA_TEST_KEY") {
		t.Fatalf("unset key: code=%d err=%q", code, errs)
	}

	// Score before any trial ran: every trial is missing -> exit 1.
	if code, doc := bothJSON(t, 3, "persona", "eval", "score", "--plan", plan); code != exitLintFindings || doc["missing"] != float64(4) {
		t.Fatalf("score of unrun plan: code=%d doc=%v", code, doc)
	}

	pi := fakePi(t, "DONE", 0)
	code, out, errs := runCapture(t, "persona", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m", "--thinking", "low")
	if code != exitOK || !strings.Contains(out, "4 trials, 0 invalid") {
		t.Fatalf("run: code=%d out=%q err=%q", code, out, errs)
	}
	code, doc := bothJSON(t, 3, "persona", "eval", "score", "--plan", plan)
	if code != exitOK || doc["schema"] != "lotan.persona.eval.score/v1" || doc["invalid"] != float64(0) || doc["missing"] != float64(0) {
		t.Fatalf("score: code=%d doc=%v", code, doc)
	}

	var results []struct {
		Trial string `json:"trial"`
	}
	raw, _ := json.Marshal(doc["results"])
	if err := json.Unmarshal(raw, &results); err != nil || len(results) == 0 {
		t.Fatalf("score results: %v %s", err, raw)
	}
	verdicts := map[string]string{}
	for _, r := range results {
		verdicts[r.Trial] = "pass"
	}
	human := filepath.Join(t.TempDir(), "human.json")
	hb, _ := json.Marshal(map[string]any{"verdicts": verdicts})
	writeFiles(t, filepath.Dir(human), map[string]string{"human.json": string(hb)})
	code, doc = bothJSON(t, 3, "persona", "eval", "calibrate", "--plan", plan, "--human", human)
	if code != exitOK || doc["automated"].(map[string]any)["n"] != float64(4) {
		t.Fatalf("calibrate: code=%d doc=%v", code, doc)
	}
	if code, out, _ := runCapture(t, "persona", "eval", "calibrate", "--plan", plan, "--human", human); code != exitOK || !strings.Contains(out, "agreement") {
		t.Fatalf("calibrate text: code=%d out=%q", code, out)
	}

	// A run is once-only; a model override of a tier/model A/B is refused;
	// invalid trials (pi exits non-zero) exit 1.
	if code, _, _ := runCapture(t, "persona", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi); code != exitUsage {
		t.Errorf("rerun of a run plan: code=%d, want %d", code, exitUsage)
	}
	tier := prepare("tier", "--model", "prov/big", "--baseline-model", "prov/small")
	if code, _, errs := runCapture(t, "persona", "eval", "run", "--plan", tier, "--approve-model-run", "--pi", pi, "--model", "prov/other"); code != exitUsage || errs == "" {
		t.Errorf("model override of a tier/model plan: code=%d err=%q", code, errs)
	}
	bad := prepare("invalid")
	code, out, _ = runCapture(t, "--json", "persona", "eval", "run", "--plan", bad, "--approve-model-run", "--pi", fakePi(t, "DONE", 1))
	if doc := decode(t, out); code != exitLintFindings || doc["invalid"] != float64(2) {
		t.Fatalf("invalid trials: code=%d doc=%v", code, doc)
	}
	if code, _, _ := runCapture(t, "persona", "eval", "score", "--plan", bad); code != exitLintFindings {
		t.Errorf("score with invalid trials: code=%d, want %d", code, exitLintFindings)
	}
}

// TestPersonaAndContextEvalUseLocalPiLogin checks an approved persona or
// context run without --key-env borrows the local Pi login and seeds trials.
func TestPersonaAndContextEvalUseLocalPiLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	agent := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agent)
	writeFiles(t, agent, map[string]string{"auth.json": `{"demo":{"type":"api_key","key":"sk-host-login-123"}}`})
	pi := fakeLoginPi(t)
	oldPersona, oldContext := newPersonaTrialRunner, newContextTrialRunner
	t.Cleanup(func() { newPersonaTrialRunner, newContextTrialRunner = oldPersona, oldContext })
	newPersonaTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	newContextTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	persona := demoPersona(t, personaBody, map[string]string{"evals/evals.json": personaEvals})
	repo := demoContextRepo(t, map[string]string{".agents/context-evals/evals.json": contextEvals})
	for _, tc := range []struct {
		family  string
		prepare []string
	}{
		{"persona", []string{"persona", "eval", "prepare", "--persona", persona}},
		{"context", []string{"context", "eval", "prepare", "--repo", repo}},
	} {
		plan := filepath.Join(t.TempDir(), "plan")
		if code, out, errs := runCapture(t, append(tc.prepare, "--out", plan)...); code != exitOK || errs != "" || !strings.Contains(out, plan) {
			t.Fatalf("%s prepare: code=%d out=%q err=%q", tc.family, code, out, errs)
		}
		code, _, errs := runCapture(t, tc.family, "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
		if code != exitOK || !strings.Contains(errs, "no --key-env; trials use the local pi login in "+agent) {
			t.Fatalf("%s login run: code=%d err=%q", tc.family, code, errs)
		}
		files, _ := filepath.Glob(filepath.Join(plan, "records", "*.json"))
		var all strings.Builder
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			all.Write(b)
		}
		if len(files) == 0 || !strings.Contains(all.String(), "SEEDED") || strings.Contains(all.String(), "BARE") {
			t.Fatalf("%s login run did not seed trials: files=%d records=%s", tc.family, len(files), all.String())
		}
	}
}

func TestPersonaEvalRunUnsafeNoSandboxPassThrough(t *testing.T) {
	realUnsafe, ok := newPersonaTrialRunner("pi", nil, "", true).(*evalcore.PiRunner)
	if !ok || !realUnsafe.UnsafeNoSandbox {
		t.Fatalf("newPersonaTrialRunner(..., true) must set UnsafeNoSandbox, got %#v", realUnsafe)
	}
	var gotUnsafe []bool
	old := newPersonaTrialRunner
	t.Cleanup(func() { newPersonaTrialRunner = old })
	newPersonaTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) evalcore.Runner {
		gotUnsafe = append(gotUnsafe, unsafeNoSandbox)
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir())
	persona := demoPersona(t, personaBody, map[string]string{"evals/evals.json": personaEvals})
	pi := fakePi(t, "DONE", 0)
	for _, extra := range [][]string{nil, {"--unsafe-no-sandbox"}} {
		plan := filepath.Join(t.TempDir(), "plan")
		runCapture(t, "persona", "eval", "prepare", "--persona", persona, "--out", plan)
		argv := append([]string{"persona", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi}, extra...)
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("persona eval run %v: code=%d err=%q", extra, code, errs)
		}
	}
	if len(gotUnsafe) != 2 || gotUnsafe[0] || !gotUnsafe[1] {
		t.Fatalf("unsafeNoSandbox pass-through = %v, want [false true]", gotUnsafe)
	}
}
