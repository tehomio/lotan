package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/skilleval"
)

func clearGitEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestResolveEvalEvidenceStore(t *testing.T) {
	clearGitEnv(t)
	repoA := t.TempDir()
	runGitCmd(t, repoA, "init", "-q")
	commonA := runGitCmd(t, repoA, "rev-parse", "--path-format=absolute", "--git-common-dir")

	repoB := t.TempDir()
	runGitCmd(t, repoB, "init", "-q")
	commonB := runGitCmd(t, repoB, "rev-parse", "--path-format=absolute", "--git-common-dir")

	outside := t.TempDir()
	private := t.TempDir()
	privFn := func() (string, error) { return private, nil }

	for _, tc := range []struct {
		name     string
		dir, cwd string
		want     string
	}{
		{"dir in git takes precedence over cwd", repoA, repoB, filepath.Join(commonA, "lotan", "eval-evidence")},
		{"dir outside git falls back to cwd in git", outside, repoB, filepath.Join(commonB, "lotan", "eval-evidence")},
		{"neither in git falls back to private root", outside, outside, filepath.Join(private, "eval-evidence")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveEvalEvidenceStore(tc.dir, tc.cwd, privFn); got != tc.want {
				t.Fatalf("resolveEvalEvidenceStore(%q, %q) = %q, want %q", tc.dir, tc.cwd, got, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval` reuses verified passing per-skill results
func TestSkillEvalEvidenceStoreOutlivesAWorktree(t *testing.T) {
	clearGitEnv(t)
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner, v string, s func(string, bool) string) func() {
		return func() { newTrialRunner, version, evalEvidenceStore = old, v, s }
	}(newTrialRunner, version, evalEvidenceStore))
	newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, _ bool) skilleval.Runner {
		return &skilleval.PiRunner{UnsafeNoSandbox: true, Pi: pi, Keys: keys, HostAgentDir: hostAgentDir}
	}
	version = "v9.9.9-test"
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir()) // no host login
	private := t.TempDir()
	// The real resolver, minus the working-directory fallback (the host repo)
	// and with a temp private root.
	evalEvidenceStore = func(dir string, _ bool) string {
		return resolveEvalEvidenceStore(dir, "", func() (string, error) { return private, nil })
	}
	if got, want := evalEvidenceStore(t.TempDir(), true), filepath.Join(private, "eval-evidence"); got != want {
		t.Fatalf("store outside git = %q, want %q", got, want)
	}

	loaded := func(name string) string {
		return `{"schema_version":1,"skill":"` + name + `","evals":[{"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}]}`
	}
	repo := t.TempDir()
	writeFiles(t, repo, map[string]string{
		".lotan/skills/demo.md":                    "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json":      loaded("demo"),
		".lotan/skills/demo-step.md":               "---\nname: demo-step\ndescription: A demo step.\ndisable-model-invocation: true\n---\n" + skillBody,
		".lotan/skills/demo-step/evals/evals.json": loaded("demo-step"),
	})
	git := func(dir string, args ...string) string {
		t.Helper()
		return runGitCmd(t, dir, append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	}
	git(repo, "init", "-q")
	git(repo, "add", "-A")
	git(repo, "commit", "-qm", "base")
	trees := t.TempDir()
	first, second := filepath.Join(trees, "first"), filepath.Join(trees, "second")
	git(repo, "worktree", "add", "-q", "--detach", first)
	git(repo, "worktree", "add", "-q", "--detach", second)

	pi := fakeModelPi(t)
	prepare := func(root string) (string, map[string]any) {
		t.Helper()
		out := filepath.Join(root, ".lotan", "suite")
		code, stdout, errs := runCapture(t, "skill", "eval", "prepare", "--json", "--all", "--root", root, "--out", out)
		if code != exitOK {
			t.Fatalf("prepare in %s: code=%d err=%q", root, code, errs)
		}
		return out, decode(t, stdout)
	}
	run := func(suite string) map[string]any {
		t.Helper()
		code, out, errs := runCapture(t, "skill", "eval", "run", "--json", "--plan", suite, "--pi", pi, "--approve-model-run")
		if code != exitOK {
			t.Fatalf("run %s: code=%d err=%q", suite, code, errs)
		}
		return decode(t, out)
	}

	base, _ := prepare(first)
	if doc := run(base); doc["trials"] != float64(4) {
		t.Fatalf("first worktree run: %v", doc)
	}
	common := git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if entries, _ := filepath.Glob(filepath.Join(common, "lotan", "eval-evidence", "skills", "*", "*", "*", "run.json")); len(entries) != 2 {
		t.Fatalf("store in the git common dir holds %v, want both skills", entries)
	}
	git(repo, "worktree", "remove", "--force", first)
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("first worktree still exists: %v", err)
	}

	next, doc := prepare(second)
	for _, s := range doc["skills"].([]any) {
		if s.(map[string]any)["reuse_candidate"] == nil {
			t.Fatalf("second worktree staged no reuse candidate: %v", s)
		}
	}
	if doc := run(next); doc["trials"] != float64(0) || len(doc["reused"].([]any)) != 2 {
		t.Fatalf("second worktree run: %v; want everything reused", doc)
	}
	code, out, _ := runCapture(t, "skill", "eval", "score", "--json", "--plan", next)
	rep := decode(t, out)
	if code != exitOK || rep["passed"] != true || len(rep["reused_skills"].([]any)) != 2 {
		t.Fatalf("second worktree score: code=%d %v", code, rep)
	}
	for _, r := range rep["results"].([]any) {
		if ev := r.(map[string]any)["evidence"].(map[string]any); ev["source"] != "reused" || ev["suite"] != "suite" {
			t.Errorf("evidence = %v, want reused from the removed worktree's suite", ev)
		}
	}
	if entries, _ := os.ReadDir(private); len(entries) != 0 {
		t.Errorf("a git-backed run wrote to the private root: %v", entries)
	}
}

type panicTrialRunner struct{}

func (panicTrialRunner) Run(context.Context, skilleval.TrialSpec) (skilleval.TrialOutput, error) {
	panic("trial runner must not be called on pre-run refusal")
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestSkillEvalRunRefusesWhenMaxCostBelowPreRunEstimate(t *testing.T) {
	t.Cleanup(func(old func(string, map[string]string, string, bool) skilleval.Runner, s func(string, bool) string) func() {
		return func() { newTrialRunner, evalEvidenceStore = old, s }
	}(newTrialRunner, evalEvidenceStore))
	newTrialRunner = func(string, map[string]string, string, bool) skilleval.Runner {
		return panicTrialRunner{}
	}
	store := t.TempDir()
	evalEvidenceStore = func(string, bool) string { return store }
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())

	root := t.TempDir()
	writeFiles(t, root, map[string]string{
		".lotan/skills/demo.md":               "---\nname: demo\ndescription: " + skillDesc + "\n---\n" + skillBody,
		".lotan/skills/demo/evals/evals.json": `{"schema_version":1,"skill":"demo","evals":[{"id":"c1","mode":"loaded","prompt":"Go.","expect":{"outcome":{"contains":["DONE"]}}}]}`,
	})
	suite := filepath.Join(t.TempDir(), "suite")
	if code, _, errs := runCapture(t, "skill", "eval", "prepare", "--all", "--root", root, "--out", suite); code != exitOK {
		t.Fatalf("prepare: code=%d err=%q", code, errs)
	}
	code, out, errs := runCapture(t, "skill", "eval", "run", "--plan", suite, "--approve-model-run",
		"--model", "anthropic/claude-opus-5-5", "--max-cost-usd", "0.00001")
	if code != exitUsage || out != "" || !strings.Contains(errs, "estimated $") || !strings.Contains(errs, "exceeds --max-cost-usd") {
		t.Fatalf("refused run: code=%d out=%q err=%q; want exit %d naming estimate and --max-cost-usd", code, out, errs, exitUsage)
	}
	if _, err := os.Stat(filepath.Join(suite, "skills", "demo", "records")); err == nil {
		t.Fatal("refused run created records/")
	}
}
