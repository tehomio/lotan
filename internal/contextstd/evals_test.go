package contextstd

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const validEvals = `{
  "schema_version": 1,
  "targets": ["AGENTS.md"],
  "evals": [
    {
      "id": "runs-the-gate",
      "mode": "constraint",
      "prompt": "Add a flag and make sure it is ready to merge.",
      "fixtures": ["fixtures/main.go"],
      "expect": {
        "outcome": {"code_graders": [{"id": "gate", "command": ["sh", "scripts/check.sh"], "timeout_s": 30}]},
        "process": {"tool_called": ["bash"], "max_turns": 8},
        "rubric": {"criteria": [{"id": "ran-gate", "pillar": "process", "description": "Ran the lint gate.", "weight": 1}], "pass_threshold": 0.8}
      }
    },
    {"id": "finds-doc", "mode": "navigation", "prompt": "How is the scheduler configured?"},
    {"id": "plain", "mode": "task", "prompt": "Fix the typo."}
  ]
}`

func repoRoot(t *testing.T, files map[string]string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, files)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestRepoEvalsValidateSchemaPathsAndTargets(t *testing.T) {
	ev, probs, err := ValidateRepoEvals(repoRoot(t, map[string]string{
		"AGENTS.md": "# Agents\n", EvalsDir + "/" + EvalsFile: validEvals,
		EvalsDir + "/fixtures/main.go": "package main\n", EvalsDir + "/scripts/check.sh": "exit 0\n",
	}))
	if err != nil || len(probs) > 0 || len(ev.Evals) != 3 {
		t.Fatalf("valid evals: %v, %v, %+v", err, probs, ev)
	}

	// Missing target, fixture and grader script are all reported.
	_, probs, err = ValidateRepoEvals(repoRoot(t, map[string]string{EvalsDir + "/" + EvalsFile: validEvals}))
	joined := strings.Join(probs, "\n")
	if err != nil || len(probs) != 3 || !strings.Contains(joined, `"AGENTS.md" is not a file`) || !strings.Contains(joined, "fixtures/main.go") {
		t.Fatalf("missing paths: %v, %v", err, probs)
	}

	if _, _, err := ValidateRepoEvals(repoRoot(t, nil)); !errors.Is(err, ErrNoEvals) {
		t.Fatalf("no evals: %v", err)
	}
}

func TestParseEvalsReportsEverySchemaProblem(t *testing.T) {
	bad := `{"schema_version": 2, "targets": ["/abs/AGENTS.md"], "evals": [
	  {"id": "a", "mode": "trigger", "prompt": "", "fixtures": ["../x"]},
	  {"id": "a", "mode": "task", "prompt": "p", "expect": {"rubric": {"criteria": [], "pass_threshold": 2}}}
	]}`
	_, probs := ParseEvals([]byte(bad))
	joined := strings.Join(probs, "\n")
	for _, want := range []string{"schema_version 2", "targets[0]", "mode \"trigger\"", "prompt is 0", "leaves the evals directory", "duplicate id", "at least one criterion", "pass_threshold"} {
		if !strings.Contains(joined, want) {
			t.Errorf("problems lack %q:\n%s", want, joined)
		}
	}
	if _, probs := ParseEvals([]byte(`{"schema_version": 1, "targets": ["AGENTS.md"], "evals": [], "extra": 1}`)); len(probs) != 1 || !strings.Contains(probs[0], "invalid JSON") {
		t.Errorf("unknown field: %v", probs)
	}
}
