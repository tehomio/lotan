package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/skilleval"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	skillDesc = "Converts demo files to widgets. Not for gadgets."
	skillBody = "\n<when-to-use>\n\nUse for demo files.\n\n</when-to-use>\n\n<workflow>\n\n1. Do the thing.\n\n</workflow>\n\n<stop-conditions>\n\nStop when the file is missing.\n\n</stop-conditions>\n"
	brokenRef = "\n[gone](references/gone.md)\n"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// demoSkill writes a standalone package named demo with body and extra files.
func demoSkill(t *testing.T, body string, extra map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "demo")
	files := map[string]string{"SKILL.md": "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + body}
	for k, v := range extra {
		files[k] = v
	}
	writeFiles(t, dir, files)
	return dir
}

func decode(t *testing.T, doc string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, doc)
	}
	return m
}

// bothJSON runs argv with the subcommand --json (inserted after the action
// words) and with the global --json, and requires identical documents.
func bothJSON(t *testing.T, action int, argv ...string) (int, map[string]any) {
	t.Helper()
	local := append(append(append([]string{}, argv[:action]...), "--json"), argv[action:]...)
	codeL, outL, errL := runCapture(t, local...)
	codeG, outG, errG := runCapture(t, append([]string{"--json"}, argv...)...)
	if codeL != codeG || outL != outG || outL == "" {
		t.Fatalf("global/local --json differ: %d %q (%q) vs %d %q (%q)", codeL, outL, errL, codeG, outG, errG)
	}
	return codeL, decode(t, outL)
}

func TestSkillLintExitCodes(t *testing.T) {
	dir := demoSkill(t, skillBody, nil)
	if code, out, errs := runCapture(t, "skill", "lint", dir); code != exitOK || !strings.Contains(out, "0 errors, 0 warnings") || errs != "" {
		t.Fatalf("clean: code=%d out=%q err=%q", code, out, errs)
	}
	if code, doc := bothJSON(t, 2, "skill", "lint", dir); code != exitOK || doc["errors"] != float64(0) {
		t.Fatalf("clean json: code=%d doc=%v", code, doc)
	}
	writeFiles(t, dir, map[string]string{"SKILL.md": "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody + brokenRef})
	if code, out, _ := runCapture(t, "skill", "lint", filepath.Join(dir, "SKILL.md")); code != exitLintFindings || !strings.Contains(out, "error [link-missing]") {
		t.Fatalf("finding: code=%d out=%q", code, out)
	}
	if code, doc := bothJSON(t, 2, "skill", "lint", dir); code != exitLintFindings || doc["errors"] == float64(0) {
		t.Fatalf("finding json: code=%d doc=%v", code, doc)
	}
}

func TestSkillAuditExitCodesRubricAndStandards(t *testing.T) {
	clean, broken := demoSkill(t, skillBody, nil), demoSkill(t, skillBody+brokenRef, nil)
	if code, out, errs := runCapture(t, "skill", "audit", clean); code != exitOK || errs != "" || !strings.Contains(out, "0 errors") {
		t.Fatalf("clean audit: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCapture(t, "skill", "audit", broken); code != exitLintFindings || !strings.Contains(out, "link-missing") {
		t.Fatalf("audit finding: code=%d out=%q", code, out)
	}
	code, doc := bothJSON(t, 2, "skill", "audit", clean, "--rubric")
	if code != exitOK || doc["standards_version"] == "" || len(doc["rubrics"].([]any)) == 0 {
		t.Fatalf("audit --rubric --json: code=%d doc=%v", code, doc)
	}
	if _, plain := bothJSON(t, 2, "skill", "audit", clean); plain["rubrics"] != nil {
		t.Errorf("rubrics must be opt-in: %v", plain["rubrics"])
	}
	bad := filepath.Join(t.TempDir(), "overlay.toml")
	writeFiles(t, filepath.Dir(bad), map[string]string{"overlay.toml": "schema_version = 99\n"})
	for _, argv := range [][]string{{"skill", "audit", clean, "--standards", bad}, {"skill", "standards", "--standards", bad}} {
		if code, out, errs := runCapture(t, argv...); code != exitUsage || out != "" || errs == "" {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit 2 on stderr only", argv, code, out, errs)
		}
	}

	if code, out, _ := runCapture(t, "skill", "standards"); code != exitOK || !strings.Contains(out, "standards ") || !strings.Contains(out, "rules:") {
		t.Fatalf("standards text: code=%d out=%q", code, out)
	}
	code, doc = bothJSON(t, 2, "skill", "standards")
	if code != exitOK || doc["schema"] != skillStandardsSchema || len(doc["rules"].([]any)) == 0 || len(doc["sources"].([]any)) == 0 {
		t.Fatalf("standards json: code=%d doc=%v", code, doc)
	}
}

func TestSkillTestExitCodesAndRunScripts(t *testing.T) {
	failing := map[string]string{"scripts/test_fail.sh": "#!/bin/sh\necho boom\nexit 3\n"}
	dir := demoSkill(t, skillBody, failing)
	if code, out, _ := runCapture(t, "skill", "test", dir); code != exitOK || !strings.Contains(out, "scripts_skipped: 1") || !strings.Contains(out, "scripts_run: 0") {
		t.Fatalf("standalone scripts must skip: code=%d out=%q", code, out)
	}
	if code, out, _ := runCapture(t, "skill", "test", dir, "--run-scripts"); code != exitLintFindings || !strings.Contains(out, "scripts_failed: 1") || !strings.Contains(out, "boom") {
		t.Fatalf("--run-scripts failure: code=%d out=%q", code, out)
	}
	code, doc := bothJSON(t, 2, "skill", "test", dir, "--run-scripts")
	if code != exitLintFindings || doc["passed"] != false {
		t.Fatalf("--run-scripts json: code=%d doc=%v", code, doc)
	}
	code, doc = bothJSON(t, 2, "skill", "test", demoSkill(t, skillBody, nil))
	if code != exitOK || doc["passed"] != true {
		t.Fatalf("clean test json: code=%d doc=%v", code, doc)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill test --require-evals` enforces per-skill eval presence and mode coverage
func TestSkillTestRequireEvals(t *testing.T) {
	dir := demoSkill(t, skillBody, nil)
	// Off (the default) a package without evals passes and the JSON carries no flag.
	code, doc := bothJSON(t, 2, "skill", "test", dir)
	if _, ok := doc["require_evals"]; code != exitOK || doc["passed"] != true || ok {
		t.Fatalf("default: code=%d doc=%v", code, doc)
	}
	code, out, _ := runCapture(t, "skill", "test", dir, "--require-evals")
	if code != exitLintFindings || !strings.Contains(out, "missing required evals/evals.json") {
		t.Fatalf("--require-evals without evals: code=%d out=%q", code, out)
	}
	code, doc = bothJSON(t, 2, "skill", "test", dir, "--require-evals")
	if code != exitLintFindings || doc["passed"] != false || doc["require_evals"] != true {
		t.Fatalf("--require-evals json: code=%d doc=%v", code, doc)
	}
	complete := `{"schema_version": 1, "skill": "demo", "evals": [
 {"id": "t", "mode": "trigger", "prompt": "Convert my demo file."},
 {"id": "a", "mode": "anti-trigger", "prompt": "Unrelated request."},
 {"id": "l", "mode": "loaded", "prompt": "Use demo.", "expect": {"outcome": {"contains": ["widget"]}}}
]}`
	dir = demoSkill(t, skillBody, map[string]string{"evals/evals.json": complete})
	if code, doc = bothJSON(t, 2, "skill", "test", dir, "--require-evals"); code != exitOK || doc["passed"] != true || doc["require_evals"] != true {
		t.Fatalf("complete evals: code=%d doc=%v", code, doc)
	}
}

func TestSkillUsageErrors(t *testing.T) {
	dir := demoSkill(t, skillBody, nil)
	missing := filepath.Join(dir, "missing")
	for _, argv := range [][]string{
		{"skill"}, {"skill", "check", dir},
		{"skill", "lint"}, {"skill", "lint", dir, dir}, {"skill", "lint", missing}, {"skill", "lint", "--bogus", dir},
		{"skill", "audit"}, {"skill", "audit", missing}, {"skill", "audit", dir, "--standards"},
		{"skill", "test"}, {"skill", "test", missing}, {"skill", "test", dir, "--timeout", "0s"},
		{"skill", "standards", dir},
		{"skill", "eval"}, {"skill", "eval", "grade"},
		{"skill", "eval", "prepare"}, {"skill", "eval", "prepare", "--skill", missing},
		{"skill", "eval", "run"}, {"skill", "eval", "run", "--plan", missing, "--approve-model-run", "--runner", "codex"},
		{"skill", "eval", "waive"}, {"skill", "eval", "waive", "--plan", missing}, {"skill", "eval", "waive", "--plan", missing, "--reason", "ok"},
		{"skill", "eval", "score"}, {"skill", "eval", "score", "--plan", missing},
		{"skill", "eval", "calibrate", "--plan", missing}, {"skill", "eval", "calibrate", "--plan", missing, "--human", missing},
	} {
		if code, out, errs := runCapture(t, argv...); code != exitUsage || out != "" || errs == "" {
			t.Errorf("run(%v) = %d out=%q err=%q, want exit %d on stderr only", argv, code, out, errs, exitUsage)
		}
	}
	for _, argv := range [][]string{{"skill", "-h"}, {"skill", "eval", "--help"}, {"skill", "lint", "-h"}} {
		if code, out, _ := runCapture(t, argv...); code != exitOK || !strings.Contains(out, "skill eval prepare") {
			t.Errorf("run(%v) = %d out=%q, want usage on stdout", argv, code, out)
		}
	}
}

// fakePi writes a pi that answers every trial with answer and exits with code.
func fakePi(t *testing.T, answer string, code int) string {
	t.Helper()
	event, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": answer}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	writeFiles(t, filepath.Dir(path), map[string]string{"pi": "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '0.0.0-test'; exit 0; fi\nprintf '%s\\n' '" + string(event) + "'\nexit " + string(rune('0'+code)) + "\n"})
	return path
}

func TestSkillEvalLifecycleExitCodes(t *testing.T) {
	// The real runner switches the process into subreaper mode; keep that out
	// of the test binary but still check the entrypoint asks for it.
	real, ok := newTrialRunner("pi", nil, "", false).(*skilleval.PiRunner)
	if !ok || !real.EnableSubreaper {
		t.Fatalf("eval run must enable the subreaper on its PiRunner, got %#v", real)
	}
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner) func() {
		return func() { newTrialRunner = old }
	}(newTrialRunner))
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}

	cases := `{"schema_version":1,"skill":"demo","evals":[{"id":"c1","mode":"trigger","prompt":"Convert it.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	skill := demoSkill(t, skillBody, map[string]string{"evals/evals.json": cases})
	prepare := func(name string, extra ...string) string {
		t.Helper()
		plan := filepath.Join(t.TempDir(), name)
		argv := append([]string{"skill", "eval", "prepare", "--skill", skill, "--out", plan}, extra...)
		code, out, errs := runCapture(t, argv...)
		if code != exitOK || errs != "" || !strings.Contains(out, plan) {
			t.Fatalf("prepare: code=%d out=%q err=%q", code, out, errs)
		}
		return plan
	}
	plan := prepare("ablation", "--repeats", "2")
	// --json before the subcommand and after the action yield one document.
	global, local := filepath.Join(t.TempDir(), "g"), filepath.Join(t.TempDir(), "l")
	for i, argv := range [][]string{
		{"--json", "skill", "eval", "prepare", "--skill", skill, "--baseline", skill, "--out", global},
		{"skill", "eval", "prepare", "--json", "--skill", skill, "--baseline", skill, "--out", local},
	} {
		code, out, _ := runCapture(t, argv...)
		doc := decode(t, out)
		if code != exitOK || doc["kind"] != "ab" || doc["trials"] != float64(2) || doc["plan"] != []string{global, local}[i] {
			t.Fatalf("A/B prepare json %d: code=%d doc=%v", i, code, doc)
		}
	}

	// Unapproved run refuses and launches nothing; so does an unset key.
	if code, _, errs := runCapture(t, "skill", "eval", "run", "--plan", plan, "--pi", fakePi(t, "DONE", 0)); code != exitUsage || !strings.Contains(errs, "approve-model-run") {
		t.Fatalf("unapproved run: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(plan, "records")); err == nil {
		t.Fatal("unapproved run created records/")
	}
	t.Setenv("SKILL_TEST_KEY", "")
	if code, _, errs := runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--key-env", "SKILL_TEST_KEY"); code != exitUsage || !strings.Contains(errs, "SKILL_TEST_KEY") {
		t.Fatalf("unset key: code=%d err=%q", code, errs)
	}

	// Score before any trial ran: every trial is missing -> exit 1.
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", plan); code != exitLintFindings || doc["missing"] != float64(4) {
		t.Fatalf("score of unrun plan: code=%d doc=%v", code, doc)
	}

	pi := fakePi(t, "DONE", 0)
	code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
	if code != exitOK || !strings.Contains(out, "4 trials, 0 invalid") || !strings.Contains(errs, "ok") {
		t.Fatalf("run: code=%d out=%q err=%q", code, out, errs)
	}
	code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", plan)
	if code != exitOK || doc["invalid"] != float64(0) || doc["missing"] != float64(0) || doc["verdict"] == "" {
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
	code, doc = bothJSON(t, 3, "skill", "eval", "calibrate", "--plan", plan, "--human", human)
	if code != exitOK || doc["automated"].(map[string]any)["n"] != float64(4) {
		t.Fatalf("calibrate: code=%d doc=%v", code, doc)
	}
	if code, out, _ := runCapture(t, "skill", "eval", "calibrate", "--plan", plan, "--human", human); code != exitOK || !strings.Contains(out, "agreement") {
		t.Fatalf("calibrate text: code=%d out=%q", code, out)
	}

	// A run is once-only, and invalid trials (pi exits non-zero) exit 1.
	if code, _, _ := runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi); code != exitUsage {
		t.Errorf("rerun of a run plan: code=%d, want %d", code, exitUsage)
	}
	bad := prepare("invalid")
	code, out, _ = runCapture(t, "--json", "skill", "eval", "run", "--plan", bad, "--approve-model-run", "--pi", fakePi(t, "DONE", 1))
	if doc := decode(t, out); code != exitLintFindings || doc["invalid"] != float64(2) {
		t.Fatalf("invalid trials: code=%d doc=%v", code, doc)
	}
	if code, _, _ := runCapture(t, "skill", "eval", "score", "--plan", bad); code != exitLintFindings {
		t.Errorf("score with invalid trials: code=%d, want %d", code, exitLintFindings)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestSkillEvalCorpusMode(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner) func() {
		return func() { newTrialRunner = old }
	}(newTrialRunner))
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir()) // no operator price overrides
	loaded := func(name string) string {
		return `{"schema_version":1,"skill":"` + name + `","evals":[{"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".lotan/skills/demo.md":                    "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json":      loaded("demo"),
		".lotan/skills/demo-step.md":               "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody,
		".lotan/skills/demo-step/evals/evals.json": loaded("demo-step"),
	})
	skill := filepath.Join(root, ".lotan/skills/demo.md")
	prepare := func(extra ...string) (int, string, string, string) {
		t.Helper()
		out := filepath.Join(t.TempDir(), "suite")
		code, stdout, errs := runCapture(t, append([]string{"skill", "eval", "prepare", "--out", out}, extra...)...)
		return code, stdout, errs, out
	}
	for _, argv := range [][]string{
		{"--skill", skill, "--all", "--root", root},
		{"--all", "--cases", skill, "--root", root},
		{"--filter", "no-such-*", "--root", root},
		{"--affected", "HEAD", "--root", root}, // not a git repository
		{"--root", root},
	} {
		code, out, errs, dir := prepare(argv...)
		if _, err := os.Stat(dir); code != exitUsage || out != "" || errs == "" || err == nil {
			t.Errorf("prepare %v = %d out=%q err=%q (dir created: %t), want a refusal", argv, code, out, errs, err == nil)
		}
	}

	code, out, errs, suite := prepare("--all", "--root", root, "--json")
	if doc := decode(t, out); code != exitOK || doc["schema"] != skilleval.SuiteSchema || len(doc["skills"].([]any)) != 2 {
		t.Fatalf("prepare --all: code=%d doc=%v err=%q", code, doc, errs)
	}
	for _, argv := range [][]string{
		{"--plan", suite},
		{"--plan", suite, "--approve-model-run", "--parallel", "9"},
		{"--plan", suite, "--approve-model-run", "--parallel", "0"},
		{"--plan", suite, "--approve-model-run", "--max-cost-usd", "-1"},
	} {
		if code, _, errs := runCapture(t, append([]string{"skill", "eval", "run", "--pi", fakePi(t, "DONE", 0)}, argv...)...); code != exitUsage || errs == "" {
			t.Errorf("run %v = %d err=%q, want exit %d", argv, code, errs, exitUsage)
		}
	}
	if _, err := os.Stat(filepath.Join(suite, "skills", "demo", "records")); err == nil {
		t.Fatal("a refused run created records/")
	}

	// A model the cap cannot price stops the run after its first trial.
	code, out, _ = runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--approve-model-run",
		"--pi", fakePiSpending(t, "DONE"), "--max-cost-usd", "1")
	if doc := decode(t, out); code != exitLintFindings || doc["schema"] != skilleval.SuiteRunSchema || doc["budget_exceeded"] != true || doc["trials"] != float64(1) {
		t.Fatalf("capped run: code=%d doc=%v", code, doc)
	}
	code, out, _ = runCapture(t, "skill", "eval", "score", "--json", "--plan", suite)
	if doc := decode(t, out); code != exitLintFindings || doc["passed"] != false || doc["missing"] != float64(3) {
		t.Fatalf("score of a capped run: code=%d doc=%v", code, doc)
	}

	_, _, _, suite = prepare("--filter", "demo*", "--root", root)
	if code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run", "--pi", fakePi(t, "DONE", 0), "--parallel", "2"); code != exitOK {
		t.Fatalf("suite run: code=%d out=%q err=%q", code, out, errs)
	}
	code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", suite)
	if code != exitOK || doc["schema"] != skilleval.SuiteScoreSchema || doc["passed"] != true || doc["passed_skills"] != float64(2) {
		t.Fatalf("suite score: code=%d doc=%v", code, doc)
	}
	child := filepath.Join(suite, "skills", "demo-step", "plan.json")
	writeFiles(t, filepath.Dir(child), map[string]string{"plan.json": "{}"})
	if code, _, errs := runCapture(t, "skill", "eval", "score", "--plan", suite); code != exitUsage || !strings.Contains(errs, "plan_sha256") {
		t.Errorf("tampered suite score: code=%d err=%q, want a refusal", code, errs)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval prepare` supports corpus selection and blast-radius expansion
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval score` aggregates suite verdicts and enforces tamper checks
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSkillEvalCorpusReuseAndEmptyAffected(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner, v string) func() {
		return func() { newTrialRunner, version = old, v }
	}(newTrialRunner, version))
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir()) // no host login
	loaded := func(name string) string {
		return `{"schema_version":1,"skill":"` + name + `","evals":[{"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	}
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".lotan/skills/demo.md":                    "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json":      loaded("demo"),
		".lotan/skills/demo-step.md":               "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody,
		".lotan/skills/demo-step/evals/evals.json": loaded("demo-step"),
	})
	git := func(args ...string) {
		t.Helper()
		runGitCmd(t, root, append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "base")
	pi := fakeModelPi(t)
	dir := t.TempDir()
	prepare := func(name string, extra ...string) (int, map[string]any, string) {
		t.Helper()
		out := filepath.Join(dir, name)
		code, stdout, _ := runCapture(t, append([]string{"skill", "eval", "prepare", "--json", "--root", root, "--out", out}, extra...)...)
		if code != exitOK {
			return code, nil, out
		}
		return code, decode(t, stdout), out
	}
	run := func(suite string, extra ...string) (int, map[string]any) {
		t.Helper()
		code, out, errs := runCapture(t, append([]string{"skill", "eval", "run", "--json", "--plan", suite, "--pi", pi}, extra...)...)
		if out == "" {
			return code, map[string]any{"stderr": errs}
		}
		return code, decode(t, out)
	}

	for _, argv := range [][]string{
		{"--skill", filepath.Join(root, ".lotan/skills/demo.md"), "--no-reuse"},
		{"--all", "--no-reuse", "--reuse-from", dir},
		{"--affected", "HEAD", "--filter", "no-such-*"},
	} {
		if code, _, out := prepare("refused", argv...); code != exitUsage {
			t.Errorf("prepare %v = %d, want exit %d", argv, code, exitUsage)
		} else if _, err := os.Stat(out); err == nil {
			t.Errorf("refused prepare %v created %s", argv, out)
		}
	}

	// An --affected selection with nothing differing is a passing no-op.
	code, doc, empty := prepare("empty", "--affected", "HEAD")
	if code != exitOK || doc["skills"] == nil || len(doc["skills"].([]any)) != 0 {
		t.Fatalf("prepare --affected HEAD on a clean repo: code=%d doc=%v", code, doc)
	}
	if code, _ := run(empty); code != exitUsage {
		t.Errorf("unapproved empty run = %d, want %d", code, exitUsage)
	}
	if code, doc := run(empty, "--approve-model-run", "--max-cost-usd", "25"); code != exitOK || doc["trials"] != float64(0) {
		t.Fatalf("empty run: code=%d doc=%v", code, doc)
	}
	code, out, _ := runCapture(t, "skill", "eval", "score", "--json", "--plan", empty)
	if doc := decode(t, out); code != exitOK || doc["passed"] != true || doc["skills"] != float64(0) {
		t.Fatalf("empty score: code=%d doc=%v", code, doc)
	}

	// A stamped build without --model reuses the unchanged skill via its resolved default model; the edited one runs.
	version = "v9.9.9-test"
	_, _, base := prepare("base", "--all", "--no-reuse")
	if code, doc := run(base, "--approve-model-run"); code != exitOK || doc["trials"] != float64(4) {
		t.Fatalf("base run: code=%d doc=%v", code, doc)
	}
	writeFiles(t, root, map[string]string{".lotan/skills/demo-step.md": "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody + "\nRevised.\n"})
	_, _, next := prepare("next", "--all", "--reuse-from", base)
	if code, doc := run(next, "--approve-model-run"); code != exitOK || doc["trials"] != float64(2) || len(doc["reused"].([]any)) != 1 {
		t.Fatalf("reusing run: code=%d doc=%v; want demo-step alone run", code, doc)
	}
	code, out, _ = runCapture(t, "skill", "eval", "score", "--json", "--plan", next)
	var rep struct {
		Passed  bool `json:"passed"`
		Results []struct {
			Name     string `json:"name"`
			Evidence struct {
				Source string `json:"source"`
				Suite  string `json:"suite"`
				Commit string `json:"commit"`
			} `json:"evidence"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || code != exitOK || !rep.Passed || len(rep.Results) != 2 {
		t.Fatalf("reusing score: code=%d %v\n%s", code, err, out)
	}
	head := runGitCmd(t, root, "rev-parse", "HEAD")
	for _, r := range rep.Results {
		want := map[string][2]string{"demo": {"reused", "base"}, "demo-step": {"run", "next"}}[r.Name]
		if r.Evidence.Source != want[0] || r.Evidence.Suite != want[1] || r.Evidence.Commit != head {
			t.Errorf("%s evidence = %+v, want %s from %s@%s", r.Name, r.Evidence, want[0], want[1], head)
		}
	}
	if code, text, _ := runCapture(t, "skill", "eval", "score", "--plan", next); code != exitOK || !strings.Contains(text, "reused base@"+head[:12]) {
		t.Errorf("score text = %q, want the reused source suite and commit", text)
	}

	// An unstamped dev build (no clean vcs revision) reuses nothing.
	// Not even from a suite the same dev build ran.
	version = "dev"
	_, _, dev := prepare("dev", "--all", "--no-reuse")
	if code, doc := run(dev, "--approve-model-run"); code != exitOK || doc["trials"] != float64(4) {
		t.Fatalf("dev-build base run: code=%d doc=%v", code, doc)
	}
	_, _, dev2 := prepare("dev2", "--all", "--reuse-from", dev)
	if code, doc := run(dev2, "--approve-model-run"); code != exitOK || doc["trials"] != float64(4) || len(doc["reused"].([]any)) != 0 {
		t.Fatalf("dev-build reusing run: code=%d doc=%v; want everything run", code, doc)
	}
}

// fakeLoginPi answers SEEDED when its agent dir holds an auth.json (a seeded
// host login) and BARE otherwise.
func fakeLoginPi(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pi")
	script := "#!/bin/sh\nif [ -f \"$PI_CODING_AGENT_DIR/auth.json\" ]; then a=SEEDED; else a=BARE; fi\n" +
		"printf '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"stopReason\":\"stop\",\"content\":[{\"type\":\"text\",\"text\":\"DONE %s\"}]}}\\n' \"$a\"\n"
	writeFiles(t, filepath.Dir(path), map[string]string{"pi": script})
	return path
}

func TestSkillEvalUsesLocalPiLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	agent := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", agent)
	t.Setenv("EVAL_HOST_LOGIN_KEY", "sk-test-value")
	pi := fakeLoginPi(t)
	// Forward hostAgentDir without EnableSubreaper, as the lifecycle tests do,
	// so this test never sets the subreaper process-wide.
	oldTrial := newTrialRunner
	t.Cleanup(func() { newTrialRunner = oldTrial })
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	cases := `{"schema_version":1,"skill":"demo","evals":[{"id":"c1","mode":"trigger","prompt":"Convert it.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	skill := demoSkill(t, skillBody, map[string]string{"evals/evals.json": cases})
	prepare := func() string {
		t.Helper()
		plan := filepath.Join(t.TempDir(), "plan")
		if code, out, errs := runCapture(t, "skill", "eval", "prepare", "--skill", skill, "--out", plan); code != exitOK || !strings.Contains(out, plan) || errs != "" {
			t.Fatalf("prepare: code=%d out=%q err=%q", code, out, errs)
		}
		return plan
	}
	answers := func(plan string) string {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(plan, "records", "*.json"))
		var all strings.Builder
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			all.Write(b)
		}
		return all.String()
	}

	writeFiles(t, agent, map[string]string{"auth.json": `{"demo":{"type":"api_key","key":"sk-host-login-123"}}`})
	plan := prepare()
	code, _, errs := runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
	if code != exitOK || !strings.Contains(errs, "trials use the local pi login in "+agent) || !strings.Contains(answers(plan), "SEEDED") {
		t.Fatalf("login run: code=%d err=%q", code, errs)
	}

	plan = prepare()
	code, _, errs = runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m", "--key-env", "EVAL_HOST_LOGIN_KEY")
	if code != exitOK || strings.Contains(errs, "local pi login") || strings.Contains(answers(plan), "SEEDED") || !strings.Contains(answers(plan), "BARE") {
		t.Fatalf("key-env run: code=%d err=%q", code, errs)
	}

	// An unapproved run never reads the login, so an unusable store must not
	// surface there: the refusal is the approval, not the login.
	writeFiles(t, agent, map[string]string{"auth.json": "not json"})
	plan = prepare()
	code, _, errs = runCapture(t, "skill", "eval", "run", "--plan", plan, "--pi", pi, "--model", "m")
	if code != exitUsage || !strings.Contains(errs, "approve-model-run") || strings.Contains(errs, "auth.json") || strings.Contains(errs, "local pi login") {
		t.Fatalf("unapproved run with an unusable store: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(plan, "records")); err == nil {
		t.Fatal("unapproved run created records/")
	}

	// An approved run with the same unusable store refuses before any trial.
	plan = prepare()
	code, _, errs = runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
	if code != exitUsage || !strings.Contains(errs, filepath.Join(agent, "auth.json")) {
		t.Fatalf("unusable store: code=%d err=%q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(plan, "records")); err == nil {
		t.Fatal("unusable store created records/")
	}
}

func TestSkillEvalRunUnsafeNoSandboxPassThrough(t *testing.T) {
	realUnsafe, ok := newTrialRunner("pi", nil, "", true).(*skilleval.PiRunner)
	if !ok || !realUnsafe.UnsafeNoSandbox {
		t.Fatalf("newTrialRunner(..., true) must set UnsafeNoSandbox, got %#v", realUnsafe)
	}
	var gotUnsafe []bool
	old := newTrialRunner
	t.Cleanup(func() { newTrialRunner = old })
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) skilleval.Runner {
		gotUnsafe = append(gotUnsafe, unsafeNoSandbox)
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir())
	cases := `{"schema_version":1,"skill":"demo","evals":[{"id":"c1","mode":"trigger","prompt":"Convert it.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	skill := demoSkill(t, skillBody, map[string]string{"evals/evals.json": cases})
	pi := fakePi(t, "DONE", 0)
	for _, extra := range [][]string{nil, {"--unsafe-no-sandbox"}} {
		plan := filepath.Join(t.TempDir(), "plan")
		runCapture(t, "skill", "eval", "prepare", "--skill", skill, "--out", plan)
		argv := append([]string{"skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi}, extra...)
		if code, _, errs := runCapture(t, argv...); code != exitOK {
			t.Fatalf("skill eval run %v: code=%d err=%q", extra, code, errs)
		}
	}
	if len(gotUnsafe) != 2 || gotUnsafe[0] || !gotUnsafe[1] {
		t.Fatalf("unsafeNoSandbox pass-through = %v, want [false true]", gotUnsafe)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` records provider safety refusals and accepts tamper-checked human waivers
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval score` aggregates suite verdicts and enforces tamper checks
// @spec-ref: openspec/specs/lotan/cli/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSkillEvalProviderRefusalAndWaive(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner, v string) func() {
		return func() { newTrialRunner, version = old, v }
	}(newTrialRunner, version))
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())

	pi := fakeRefusalPi(t, "REFUSE_ME", "Cyber safeguards flagged this message")

	// 1. Single-plan lifecycle: provider-refused -> unwaived score exit 1 ->
	// $LOTAN_RUN refusal exit 2 -> non-refused trial refusal exit 2 ->
	// waive by --trial (default --by) -> score exit 0 -> tamper exit 2.
	cases := `{"schema_version":1,"skill":"demo","evals":[
		{"id":"ok-case","mode":"loaded","prompt":"Convert it.","expect":{"outcome":{"contains":["DONE"]}}},
		{"id":"refused-case","mode":"loaded","prompt":"REFUSE_ME secret check.","expect":{"outcome":{"contains":["DONE"]}}}
	]}`
	skill := demoSkill(t, skillBody, map[string]string{"evals/evals.json": cases})
	plan := filepath.Join(t.TempDir(), "single")
	if code, _, errs := runCapture(t, "skill", "eval", "prepare", "--skill", skill, "--out", plan); code != exitOK {
		t.Fatalf("prepare single: code=%d err=%q", code, errs)
	}
	code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", plan, "--approve-model-run", "--pi", pi, "--model", "m")
	if code != exitLintFindings || !strings.Contains(out, "0 invalid") || !strings.Contains(out, "2 provider-refused") {
		t.Fatalf("single run with refusal: code=%d out=%q err=%q", code, out, errs)
	}
	code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", plan)
	if code != exitLintFindings || doc["provider_refused"] != float64(2) || doc["waived"] != float64(0) || doc["invalid"] != float64(0) || doc["missing"] != float64(0) {
		t.Fatalf("unwaived single score: code=%d doc=%v", code, doc)
	}

	var results []struct {
		Trial  string `json:"trial"`
		Case   string `json:"case"`
		Status string `json:"status"`
	}
	raw, _ := json.Marshal(doc["results"])
	if err := json.Unmarshal(raw, &results); err != nil {
		t.Fatal(err)
	}
	var refusedTrials []string
	var okTrial string
	for _, r := range results {
		switch r.Status {
		case skilleval.StatusProviderRefused:
			refusedTrials = append(refusedTrials, r.Trial)
		case skilleval.StatusOK:
			okTrial = r.Trial
		}
	}
	if len(refusedTrials) != 2 || okTrial == "" {
		t.Fatalf("unexpected trial statuses: refused=%v ok=%q", refusedTrials, okTrial)
	}

	// Worker pane ($LOTAN_RUN set) must be refused with exit 2 and write no waivers/.
	t.Setenv(worker.EnvRun, "worker-pane-1")
	if code, out, errs := runCapture(t, "skill", "eval", "waive", "--plan", plan, "--trial", refusedTrials[0], "--reason", "human verified"); code != exitUsage || out != "" || !strings.Contains(errs, worker.EnvRun) {
		t.Fatalf("waive inside $LOTAN_RUN: code=%d out=%q err=%q, want exit %d naming %s", code, out, errs, exitUsage, worker.EnvRun)
	}
	if _, err := os.Stat(filepath.Join(plan, "waivers")); err == nil {
		t.Fatal("refused $LOTAN_RUN waive created waivers/")
	}
	t.Setenv(worker.EnvRun, "")

	// Non-provider-refused trial is refused with exit 2.
	if code, out, errs := runCapture(t, "skill", "eval", "waive", "--plan", plan, "--trial", okTrial, "--reason", "not refused"); code != exitUsage || out != "" || errs == "" {
		t.Fatalf("waive non-refused trial: code=%d out=%q err=%q, want exit %d", code, out, errs, exitUsage)
	}

	// Waive first refused trial with default --by (current OS user).
	code, wdoc := bothJSONWaiveOne(t, plan, refusedTrials[0], "provider false positive")
	if code != exitOK || wdoc["schema"] != skilleval.WaiveSchema {
		t.Fatalf("waive first trial: code=%d doc=%v", code, wdoc)
	}
	waivers := wdoc["waivers"].([]any)
	if len(waivers) != 1 || waivers[0].(map[string]any)["actor"] == "" {
		t.Fatalf("waive default --by: waivers=%v", waivers)
	}

	// Duplicate waiver is refused with exit 2.
	if code, _, errs := runCapture(t, "skill", "eval", "waive", "--plan", plan, "--trial", refusedTrials[0], "--reason", "again"); code != exitUsage || errs == "" {
		t.Fatalf("duplicate waive: code=%d err=%q, want exit %d", code, errs, exitUsage)
	}

	// One refused trial still unwaived -> score exits 1.
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", plan); code != exitLintFindings || doc["provider_refused"] != float64(2) || doc["waived"] != float64(1) {
		t.Fatalf("partially waived single score: code=%d doc=%v", code, doc)
	}

	// Waive second refused trial -> score exits 0.
	if code, out, errs := runCapture(t, "skill", "eval", "waive", "--plan", plan, "--trial", refusedTrials[1], "--reason", "provider false positive", "--by", "aaron"); code != exitOK || !strings.Contains(out, refusedTrials[1]) {
		t.Fatalf("waive second trial: code=%d out=%q err=%q", code, out, errs)
	}
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", plan); code != exitOK || doc["provider_refused"] != float64(2) || doc["waived"] != float64(2) {
		t.Fatalf("fully waived single score: code=%d doc=%v", code, doc)
	}

	// Tampered waiver file -> score exits 2.
	tampered := filepath.Join(plan, "waivers", refusedTrials[0]+".json")
	b, err := os.ReadFile(tampered)
	if err != nil {
		t.Fatal(err)
	}
	mutated := strings.Replace(string(b), `"status": "provider-refused"`, `"status": "ok"`, 1)
	if mutated == string(b) {
		t.Fatalf("expected status field in waiver JSON:\n%s", b)
	}
	if err := os.WriteFile(tampered, []byte(mutated), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCapture(t, "skill", "eval", "score", "--plan", plan); code != exitUsage || errs == "" {
		t.Fatalf("tampered single waiver score: code=%d err=%q, want exit %d", code, errs, exitUsage)
	}

	// 2. Suite lifecycle: provider-refused -> unwaived suite score exit 1 ->
	// waive by --skill/--case -> suite score exit 0 -> reuse of waived skill ->
	// tamper of reused waiver exit 2.
	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".lotan/skills/demo.md":                    "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json":      `{"schema_version":1,"skill":"demo","evals":[{"id":"c1","mode":"loaded","prompt":"REFUSE_ME secret check.","expect":{"outcome":{"contains":["DONE"]}}}]}`,
		".lotan/skills/demo-step.md":               "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody,
		".lotan/skills/demo-step/evals/evals.json": `{"schema_version":1,"skill":"demo-step","evals":[{"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}]}`,
	})
	git := func(args ...string) {
		t.Helper()
		runGitCmd(t, root, append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "base")

	version = "v9.9.9-test"
	suitesDir := t.TempDir()
	base := filepath.Join(suitesDir, "base")
	if code, _, errs := runCapture(t, "skill", "eval", "prepare", "--all", "--no-reuse", "--root", root, "--out", base); code != exitOK {
		t.Fatalf("prepare base suite: code=%d err=%q", code, errs)
	}
	code, out, errs = runCapture(t, "skill", "eval", "run", "--plan", base, "--approve-model-run", "--pi", pi)
	if code != exitLintFindings || !strings.Contains(out, "2 provider-refused") {
		t.Fatalf("base suite run: code=%d out=%q err=%q", code, out, errs)
	}
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", base); code != exitLintFindings || doc["passed"] != false || doc["provider_refused"] != float64(2) || doc["waived"] != float64(0) {
		t.Fatalf("unwaived base suite score: code=%d doc=%v", code, doc)
	}

	// Waive demo's refused case in suite mode.
	code, out, errs = runCapture(t, "skill", "eval", "waive", "--json", "--plan", base, "--skill", "demo", "--case", "c1", "--reason", "verified safety filter false positive", "--by", "aaron")
	if code != exitOK {
		t.Fatalf("suite waive: code=%d out=%q err=%q", code, out, errs)
	}
	wdoc = decode(t, out)
	if wdoc["schema"] != skilleval.WaiveSchema || wdoc["skill"] != "demo" || len(wdoc["waivers"].([]any)) != 2 {
		t.Fatalf("suite waive json: %v", wdoc)
	}
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", base); code != exitOK || doc["passed"] != true || doc["provider_refused"] != float64(2) || doc["waived"] != float64(2) {
		t.Fatalf("waived base suite score: code=%d doc=%v", code, doc)
	}

	// Edit demo-step so next suite reuses the human-waived demo skill with 0 fresh trials for demo.
	writeFiles(t, root, map[string]string{".lotan/skills/demo-step.md": "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody + "\nRevised.\n"})
	next := filepath.Join(suitesDir, "next")
	if code, _, errs := runCapture(t, "skill", "eval", "prepare", "--all", "--reuse-from", base, "--root", root, "--out", next); code != exitOK {
		t.Fatalf("prepare next suite: code=%d err=%q", code, errs)
	}
	code, out, errs = runCapture(t, "skill", "eval", "run", "--json", "--plan", next, "--approve-model-run", "--pi", pi)
	if doc := decode(t, out); code != exitOK || doc["trials"] != float64(2) || len(doc["reused"].([]any)) != 1 {
		t.Fatalf("reusing suite run: code=%d doc=%v err=%q", code, doc, errs)
	}
	if code, doc := bothJSON(t, 3, "skill", "eval", "score", "--plan", next); code != exitOK || doc["passed"] != true || doc["provider_refused"] != float64(2) || doc["waived"] != float64(2) {
		t.Fatalf("reused waived suite score: code=%d doc=%v", code, doc)
	}

	// Tampering with a reused waiver under reused/demo/waivers/ exits 2.
	reusedWaivers, err := filepath.Glob(filepath.Join(next, "reused", "demo", "waivers", "*.json"))
	if err != nil || len(reusedWaivers) == 0 {
		t.Fatalf("expected reused waivers under %s: %v %v", next, reusedWaivers, err)
	}
	if err := os.WriteFile(reusedWaivers[0], []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCapture(t, "skill", "eval", "score", "--plan", next); code != exitUsage || errs == "" {
		t.Fatalf("tampered reused waiver score: code=%d err=%q, want exit %d", code, errs, exitUsage)
	}
}

func bothJSONWaiveOne(t *testing.T, plan, trial, reason string) (int, map[string]any) {
	t.Helper()
	code, out, errs := runCapture(t, "skill", "eval", "waive", "--json", "--plan", plan, "--trial", trial, "--reason", reason)
	if code != exitOK {
		t.Fatalf("waive --json: code=%d out=%q err=%q", code, out, errs)
	}
	return code, decode(t, out)
}
