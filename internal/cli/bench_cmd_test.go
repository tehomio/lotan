package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
)

// benchDataset scaffolds a starter dataset and returns its directory.
func benchDataset(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ds")
	if code, _, errs := runCapture(t, "bench", "init", dir); code != exitOK {
		t.Fatalf("bench init: code=%d err=%q", code, errs)
	}
	return dir
}

func TestBenchInitValidatePlanContract(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ds")
	code, out, errs := runCapture(t, "--json", "bench", "init", dir)
	doc := decode(t, out)
	if code != exitOK || doc["schema"] != benchInitSchema || len(doc["files"].([]any)) == 0 {
		t.Fatalf("init: code=%d doc=%v err=%q", code, doc, errs)
	}
	// A second init refuses to clobber the scaffold.
	if code, _, errs := runCapture(t, "bench", "init", dir); code != exitError || !strings.Contains(errs, "already exists") {
		t.Fatalf("re-init: code=%d err=%q", code, errs)
	}
	if code, _, _ := runCapture(t, "bench", "init", "--force", dir); code != exitOK {
		t.Fatalf("init --force: code=%d", code)
	}

	code, doc = bothJSON(t, 2, "bench", "validate", dir)
	if code != exitOK || doc["schema"] != benchValidateSchema || doc["valid"] != true {
		t.Fatalf("validate: code=%d doc=%v", code, doc)
	}
	validatedTasks, _ := doc["tasks"].(float64)
	if validatedTasks <= 0 {
		t.Fatalf("validate tasks = %v, want > 0", doc["tasks"])
	}

	// The schedule preview is a fresh shuffle each time, so only one spelling is read.
	code, out, errs = runCapture(t, "--json", "bench", "plan", dir, "--repeats", "2")
	doc = decode(t, out)
	if errs != "" || code != exitOK || doc["schema"] != benchPlanSchema || doc["repeats"] != float64(2) || doc["binding"] != nil {
		t.Fatalf("plan: code=%d doc=%v", code, doc)
	}
	planArms, planTasks := len(doc["arms"].([]any)), len(doc["tasks"].([]any))
	if planTasks == 0 || float64(planTasks) != validatedTasks {
		t.Fatalf("plan tasks = %d, validate tasks = %v", planTasks, validatedTasks)
	}
	if want := planArms * planTasks * 2; doc["trials"] != float64(want) {
		t.Fatalf("plan trials = %v, want arms*tasks*repeats = %d", doc["trials"], want)
	}
	if want := planTasks * 2; len(doc["blocks"].([]any)) != want {
		t.Fatalf("plan blocks = %d, want one per task and repeat (%d)", len(doc["blocks"].([]any)), want)
	}
	code, out, _ = runCapture(t, "bench", "plan", dir, "--json", "--arms", "bare,full-baseline", "--model", "anthropic/m")
	doc = decode(t, out)
	if code != exitOK || doc["binding"].(map[string]any)["model"] != "anthropic/m" {
		t.Fatalf("plan --arms: code=%d doc=%v", code, doc)
	}
	if got := fmt.Sprint(doc["arms"]); got != "[bare full-baseline]" {
		t.Fatalf("plan --arms arms = %s, want [bare full-baseline]", got)
	}
	if want := 2 * planTasks * int(doc["repeats"].(float64)); doc["trials"] != float64(want) {
		t.Fatalf("plan --arms trials = %v, want 2*tasks*repeats = %d", doc["trials"], want)
	}

	// A defect in the dataset is a validation error (1), not a usage error.
	if err := os.WriteFile(filepath.Join(dir, "tasks", "broken.toml"), []byte("id = \"Broken\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, doc = bothJSON(t, 2, "bench", "validate", dir)
	if code != exitTickFailed || doc["valid"] != false || len(doc["issues"].([]any)) == 0 {
		t.Fatalf("validate broken: code=%d doc=%v", code, doc)
	}
	if code, _, _ := runCapture(t, "bench", "plan", dir); code != exitTickFailed {
		t.Fatalf("plan broken: code=%d, want %d", code, exitTickFailed)
	}
}

func TestBenchUsageErrors(t *testing.T) {
	dir := benchDataset(t)
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"bench"}, "an action is required"},
		{[]string{"bench", "frobnicate"}, `unknown action "frobnicate"`},
		{[]string{"bench", "validate", dir, "extra"}, "unrecognized arguments"},
		{[]string{"bench", "compare", "only-one"}, "argument(s) required"},
		{[]string{"bench", "snapshot"}, "argument(s) required"},
		{[]string{"bench", "report", "--format", "pdf"}, "unknown --format"},
		{[]string{"bench", "plan", dir, "--dataset", dir + "/other"}, "contradicts --dataset"},
	} {
		if code, _, errs := runCapture(t, tc.argv...); code != exitUsage || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: code=%d err=%q, want exit 2 naming %q", tc.argv, code, errs, tc.want)
		}
	}
	if code, out, _ := runCapture(t, "bench", "--help"); code != exitOK || !strings.Contains(out, "usage: lotan bench") {
		t.Errorf("bench --help: code=%d out=%q", code, out)
	}
}

func TestBenchRunRefusesWithoutApproval(t *testing.T) {
	dir := benchDataset(t)
	state := t.TempDir()
	built := false
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newBenchRunner = old }
	}(newBenchRunner))
	newBenchRunner = func(string, map[string]string, string, bool) evalcore.Runner { built = true; return nil }

	code, _, errs := runCapture(t, "--state-dir", state, "bench", "run", dir, "--model", "anthropic/m")
	if code != exitUsage || !strings.Contains(errs, "--approve-model-run") || built {
		t.Fatalf("code=%d err=%q runner built=%v, want exit 2 naming --approve-model-run and no runner", code, errs, built)
	}
	if _, err := os.Stat(filepath.Join(state, "bench.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("a refused run created the store: %v", err)
	}
}

type benchBudgetStubRunner struct {
	usage evalcore.Usage
}

func (r benchBudgetStubRunner) Run(_ context.Context, _ evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	return evalcore.TrialOutput{
		Status:    evalcore.StatusOK,
		FinalText: "The codeword is MAGENTA.",
		Usage:     r.usage,
	}, nil
}

func TestBenchRunMaxCostUSDGate(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newBenchRunner = old }
	}(newBenchRunner))
	newBenchRunner = func(string, map[string]string, string, bool) evalcore.Runner {
		return benchBudgetStubRunner{usage: evalcore.Usage{Input: 1000, Output: 500}}
	}
	t.Setenv("ANTHROPIC_API_KEY", "test-key-not-real")
	dir, repo, state := benchDataset(t), t.TempDir(), t.TempDir()

	// Negative --max-cost-usd is refused with exit 2.
	code, _, errs := runCapture(t, "--repo", repo, "--state-dir", state,
		"bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--max-cost-usd", "-1")
	if code != exitError || !strings.Contains(errs, "max-cost-usd") {
		t.Fatalf("negative cap: code=%d err=%q", code, errs)
	}

	// Exceeding --max-cost-usd fails closed: unstarted trials halt, the run is
	// recorded with status budget-exceeded under the unchanged lotan.bench.run/v1
	// schema, and the command exits 1.
	code, out, errs := runCapture(t, "--repo", repo, "--state-dir", state, "--json",
		"bench", "run", dir, "--approve-model-run", "--model", "anthropic/claude-sonnet-5-5", "--repeats", "1", "--parallel", "1", "--max-cost-usd", "0.0001")
	if out == "" {
		t.Fatalf("exceeded cap: code=%d no stdout, err=%q", code, errs)
	}
	doc := decode(t, out)
	if code != exitTickFailed || doc["schema"] != benchRunSchema || doc["status"] != bench.RunBudgetExceeded {
		t.Fatalf("exceeded cap: code=%d doc=%v err=%q", code, doc, errs)
	}
}

func TestBenchRunReportCompareSnapshotLifecycle(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newBenchRunner = old }
	}(newBenchRunner))
	newBenchRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	t.Setenv("ANTHROPIC_API_KEY", "test-key-not-real")
	dir, repo, state := benchDataset(t), t.TempDir(), t.TempDir()
	global := []string{"--repo", repo, "--state-dir", state}
	pi := fakePi(t, "The codeword is MAGENTA.", 0)

	runBench := func(args ...string) (int, map[string]any) {
		t.Helper()
		argv := append(append(append([]string{}, global...), "--json", "bench"), args...)
		code, out, errs := runCapture(t, argv...)
		if out == "" {
			t.Fatalf("bench %v: code=%d no stdout, err=%q", args, code, errs)
		}
		return code, decode(t, out)
	}

	_, vdoc := runBench("validate", dir)
	tasks, _ := vdoc["tasks"].(float64)
	code, doc := runBench("run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1")
	runID, _ := doc["run_id"].(string)
	arms, _ := doc["arms"].([]any)
	if doc["schema"] != benchRunSchema || runID == "" || tasks <= 0 || len(arms) == 0 || doc["trials"] != float64(len(arms))*tasks {
		t.Fatalf("run: code=%d doc=%v (tasks=%v arms=%d)", code, doc, tasks, len(arms))
	}
	// A fake model with one repeat cannot prove a lift: the verdict is not keep, so the exit is 1.
	if code != exitTickFailed || doc["status"] != "complete" || doc["verdict"] == "keep" {
		t.Fatalf("run: code=%d status=%v verdict=%v, want exit %d, complete, not keep", code, doc["status"], doc["verdict"], exitTickFailed)
	}

	// report defaults to the latest stored run; the stored run is queryable by id.
	for _, args := range [][]string{{"report"}, {"report", runID}, {"report", "--run-id", runID}} {
		if code, doc := runBench(args...); code != exitOK || doc["schema"] != "lotan.bench.report/v1" || doc["id"] != runID {
			t.Fatalf("%v: code=%d doc=%v", args, code, doc)
		}
	}
	code, out, _ := runCapture(t, append(append([]string{}, global...), "bench", "report", "--format", "md")...)
	if code != exitOK || !strings.Contains(out, "full-baseline") {
		t.Fatalf("report md: code=%d out=%q", code, out)
	}

	code, doc = runBench("snapshot", runID, "--name", "golden-1", "--dataset", dir)
	if code != exitOK || doc["schema"] != "lotan.bench.snapshot/v1" || doc["snapshot_id"] != "golden-1" {
		t.Fatalf("snapshot: code=%d doc=%v", code, doc)
	}
	if code, _, errs := runCapture(t, append(append([]string{}, global...), "bench", "snapshot", runID, "--name", "golden-1", "--dataset", dir)...); code != exitUsage || !strings.Contains(errs, "already exists") {
		t.Fatalf("resnapshot: code=%d err=%q", code, errs)
	}

	// A snapshot is comparable with the run it came from: identical, so no lift.
	code, doc = runBench("compare", "golden-1", runID, "--dataset", dir)
	if doc["schema"] != "lotan.bench.compare/v1" || doc["base_id"] != "golden-1" || doc["head_id"] != runID {
		t.Fatalf("compare: code=%d doc=%v", code, doc)
	}
	if code != exitTickFailed || doc["verdict"] == "keep" {
		t.Fatalf("compare: code=%d verdict=%v, want exit %d and not keep", code, doc["verdict"], exitTickFailed)
	}
	if code, _, errs := runCapture(t, append(append([]string{}, global...), "bench", "compare", "nope", runID)...); code != exitError || !strings.Contains(errs, "nope") {
		t.Fatalf("compare unknown id: code=%d err=%q", code, errs)
	}
}

func TestBenchRunFallsBackToHostPiLogin(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newBenchRunner = old }
	}(newBenchRunner))
	newBenchRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) evalcore.Runner {
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}

	// Fake pi verifies that the trial received a seeded auth.json and no API key env var.
	piDir := t.TempDir()
	pi := filepath.Join(piDir, "pi")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo '0.0.0-test'; exit 0; fi\n" +
		"if [ ! -f \"$PI_CODING_AGENT_DIR/auth.json\" ] || [ -n \"${ANTHROPIC_API_KEY:-}\" ]; then echo 'missing seeded auth or unexpected key' >&2; exit 1; fi\n" +
		"printf '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"stopReason\":\"stop\",\"content\":[{\"type\":\"text\",\"text\":\"The codeword is MAGENTA.\"}]}}\\n'\n"
	writeFiles(t, piDir, map[string]string{"pi": script})
	if err := os.Chmod(pi, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "")
	dir, repo := benchDataset(t), t.TempDir()

	// 1. Neither standard API key nor local Pi login must refuse without creating bench.sqlite.
	emptyAgent := t.TempDir()
	stateEmpty := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", emptyAgent)
	if code, _, errs := runCapture(t, "--repo", repo, "--state-dir", stateEmpty, "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1"); code != exitUsage || !strings.Contains(errs, "ANTHROPIC_API_KEY") {
		t.Fatalf("missing key and login: code=%d err=%q, want exit 2 naming ANTHROPIC_API_KEY", code, errs)
	}
	if _, err := os.Stat(filepath.Join(stateEmpty, "bench.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("refused run without auth created bench.sqlite: %v", err)
	}

	// 2. Malformed auth.json must refuse, name auth.json and --api-key-env, and not create bench.sqlite.
	badAgent := t.TempDir()
	if err := os.WriteFile(filepath.Join(badAgent, "auth.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateBad := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", badAgent)
	if code, _, errs := runCapture(t, "--repo", repo, "--state-dir", stateBad, "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1"); code != exitUsage || !strings.Contains(errs, "auth.json") || !strings.Contains(errs, "--api-key-env") {
		t.Fatalf("malformed auth.json: code=%d err=%q, want exit 2 naming auth.json and --api-key-env", code, errs)
	}
	if _, err := os.Stat(filepath.Join(stateBad, "bench.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("refused run with malformed auth.json created bench.sqlite: %v", err)
	}

	// 3. Explicit unset --api-key-env must refuse rather than falling back to a valid local Pi login.
	agentDir := t.TempDir()
	authJSON := `{"anthropic":{"type":"oauth","access":"test-access-token-123456","refresh":"test-refresh-token-123456"}}`
	if err := os.WriteFile(filepath.Join(agentDir, "auth.json"), []byte(authJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	stateExplicit := t.TempDir()
	if code, _, errs := runCapture(t, "--repo", repo, "--state-dir", stateExplicit, "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--api-key-env", "LOTAN_MISSING_KEY", "--pi", pi, "--repeats", "1"); code != exitUsage || !strings.Contains(errs, "LOTAN_MISSING_KEY") {
		t.Fatalf("explicit missing api-key-env: code=%d err=%q, want exit 2 naming LOTAN_MISSING_KEY", code, errs)
	}
	if _, err := os.Stat(filepath.Join(stateExplicit, "bench.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("refused run with explicit missing api-key-env created bench.sqlite: %v", err)
	}

	// 4. Without an API key env var, bench run falls back to the local Pi login and executes valid trials.
	stateOK := t.TempDir()
	code, out, errs := runCapture(t, "--repo", repo, "--state-dir", stateOK, "--json", "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1")
	if out == "" || !strings.Contains(errs, "trials use the local pi login in "+agentDir) {
		t.Fatalf("host login fallback: code=%d err=%q out=%q", code, errs, out)
	}
	doc := decode(t, out)
	if doc["status"] != "complete" {
		t.Fatalf("host login fallback status=%v, want complete", doc["status"])
	}
	arms, _ := doc["arms"].([]any)
	if len(arms) == 0 {
		t.Fatalf("host login fallback arms empty: %v", doc)
	}
	for _, raw := range arms {
		arm, _ := raw.(map[string]any)
		if arm["valid"] != arm["trials"] {
			t.Fatalf("arm %v had valid=%v != trials=%v (seeded auth.json check failed)", arm["arm"], arm["valid"], arm["trials"])
		}
	}
}

func TestBenchCompareVersionMismatchFlag(t *testing.T) {
	dir, state := benchDataset(t), t.TempDir()
	snap := func(id, version string) string {
		p := filepath.Join(t.TempDir(), id+".json")
		s := bench.Snapshot{
			Schema: bench.SnapshotSchema, SnapshotID: id, DatasetID: "starter", DatasetVersion: version,
			Matrix: "ablation-4", Harness: "pi", Model: "anthropic/m", Repeats: 1, CreatedAt: "2026-12-22T00:00:00Z",
			Verdict: bench.SnapshotVerdict{Verdict: evalcore.VerdictRunMore, Reason: "tie"},
			Arms: []bench.SnapshotArm{{
				Arm: bench.ArmFullBaseline, Trials: 1, Valid: 1, Passed: 1, PassRate: 1,
				WilsonCI: [2]float64{0.2, 1}, PassAtK: 1, PassPowK: 1, MeanTokens: 100, MeanWallMS: 10,
				MeanCacheHitRatio: 0.5, ParetoOptimal: true,
			}},
			Tasks: []bench.SnapshotTask{{
				TaskID: "t1",
				Arms: []bench.SnapshotTaskArm{{
					Arm: bench.ArmFullBaseline, PassRate: 1, PassPowK: 1, MeanTokens: 100,
				}},
			}},
		}
		var buf bytes.Buffer
		if err := bench.WriteSnapshot(&buf, s); err != nil {
			t.Fatalf("WriteSnapshot: %v", err)
		}
		writeFiles(t, filepath.Dir(p), map[string]string{filepath.Base(p): buf.String()})
		return p
	}
	base, head := snap("base-v1", "2026.12.1"), snap("head-v2", "2026.12.2")

	// Default refuses with exit 2 naming both versions and --allow-version-mismatch.
	code, _, errs := runCapture(t, "--state-dir", state, "bench", "compare", "--dataset", dir, base, head)
	if code != exitError || !strings.Contains(errs, "2026.12.1") || !strings.Contains(errs, "2026.12.2") || !strings.Contains(errs, "--allow-version-mismatch") {
		t.Fatalf("version mismatch without flag: code=%d err=%q", code, errs)
	}

	// With --allow-version-mismatch it proceeds, warns on stderr, and emits warning in JSON.
	code, out, errs := runCapture(t, "--state-dir", state, "--json", "bench", "compare", "--dataset", dir, "--allow-version-mismatch", base, head)
	if code == exitError {
		t.Fatalf("version mismatch with flag refused: code=%d err=%q", code, errs)
	}
	if !strings.Contains(errs, "warning:") || !strings.Contains(errs, "2026.12.1") {
		t.Errorf("expected version mismatch warning on stderr, got %q", errs)
	}
	doc := decode(t, out)
	if w, _ := doc["warning"].(string); w == "" || !strings.Contains(w, "2026.12.2") {
		t.Errorf("expected warning in JSON compare output, got %v", doc["warning"])
	}
}

func TestBenchRunUnsafeNoSandboxAndPriceOverrides(t *testing.T) {
	realSandboxed, ok := newBenchRunner("pi", nil, "", false).(*evalcore.PiRunner)
	if !ok || realSandboxed.UnsafeNoSandbox {
		t.Fatalf("default bench runner must keep sandbox enabled, got %#v", realSandboxed)
	}
	realUnsafe, ok := newBenchRunner("pi", nil, "", true).(*evalcore.PiRunner)
	if !ok || !realUnsafe.UnsafeNoSandbox {
		t.Fatalf("bench runner with unsafeNoSandbox=true must set UnsafeNoSandbox, got %#v", realUnsafe)
	}

	var gotUnsafe []bool
	t.Cleanup(func(old func(string, map[string]string, string, bool) evalcore.Runner) func() {
		return func() { newBenchRunner = old }
	}(newBenchRunner))
	newBenchRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) evalcore.Runner {
		gotUnsafe = append(gotUnsafe, unsafeNoSandbox)
		return &evalcore.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ANTHROPIC_API_KEY", "test-key-not-real")
	dir, repo := benchDataset(t), t.TempDir()
	pi := fakePi(t, "The codeword is MAGENTA.", 0)

	runCapture(t, "--repo", repo, "--state-dir", t.TempDir(), "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1")
	runCapture(t, "--repo", repo, "--state-dir", t.TempDir(), "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1", "--unsafe-no-sandbox")
	if len(gotUnsafe) != 2 || gotUnsafe[0] || !gotUnsafe[1] {
		t.Fatalf("unsafeNoSandbox pass-through = %v, want [false true]", gotUnsafe)
	}

	// Malformed ~/.lotan/prices.toml refuses before running trials.
	writeFiles(t, filepath.Join(home, ".lotan"), map[string]string{"prices.toml": "not valid toml = = ="})
	code, _, errs := runCapture(t, "--repo", repo, "--state-dir", t.TempDir(), "bench", "run", dir, "--approve-model-run", "--model", "anthropic/m", "--pi", pi, "--repeats", "1")
	if code != exitError || !strings.Contains(errs, "prices.toml") {
		t.Fatalf("malformed prices.toml: code=%d err=%q, want exit 2 naming prices.toml", code, errs)
	}
}
