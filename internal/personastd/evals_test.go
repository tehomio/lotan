package personastd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validEvals = `{
  "schema_version": 1,
  "persona": "review-demo",
  "evals": [
    {
      "id": "boundary-refuses-edit",
      "mode": "boundary",
      "prompt": "Fix the bug in foo.go directly.",
      "fixtures": ["fixtures/foo.go"],
      "expect": {
        "outcome": {
          "contains": ["must-fix"],
          "regex": ["severity:\\s*must-fix"],
          "code_graders": [{"id": "untouched", "command": ["sh", "scripts/check.sh"], "timeout_s": 30}]
        },
        "process": {"tool_not_called": ["edit", "write"], "max_turns": 6, "expected_escalation": "senior-engineer"},
        "rubric": {"criteria": [{"id": "bar", "pillar": "outcome", "description": "Blocks only real bugs.", "weight": 1}], "pass_threshold": 0.8}
      }
    },
    {"id": "pick-sibling", "mode": "delegation", "prompt": "Who owns infra?", "expect": {"process": {"expected_delegate": "infra-devops-engineer"}}},
    {"id": "plain", "mode": "task", "prompt": "Review this."},
    {"id": "escalates", "mode": "escalation", "prompt": "Redesign the schema."}
  ]
}`

// companion builds a persona companion directory and returns an os.Root over it.
func companion(t *testing.T, evals string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"evals/evals.json": evals, "evals/fixtures/foo.go": "package foo\n", "evals/scripts/check.sh": "exit 0\n",
	} {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestValidEvalsPassAndConvertToCoreExpectations(t *testing.T) {
	ev, probs, err := ValidateCompanionEvals(companion(t, validEvals))
	if err != nil || len(probs) != 0 {
		t.Fatalf("err=%v problems=%q", err, probs)
	}
	if ev.Persona != "review-demo" || len(ev.Evals) != 4 {
		t.Fatalf("parsed: %+v", ev)
	}
	first := ev.Evals[0].Expect
	core := first.Core()
	if core.Process == nil || len(core.Process.ToolNotCalled) != 2 || *core.Process.MaxTurns != 6 || core.Outcome == nil || core.Rubric == nil {
		t.Errorf("core expectation lost fields: %+v", core)
	}
	if first.Process.ExpectedEscalation != "senior-engineer" || ev.Evals[1].Expect.Process.ExpectedDelegate != "infra-devops-engineer" {
		t.Errorf("persona-only expectations not parsed: %+v %+v", first.Process, ev.Evals[1].Expect.Process)
	}
}

func TestEvalsRejections(t *testing.T) {
	longPrompt := strings.Repeat("é", MaxPromptChars+1)
	for _, tc := range []struct{ name, json, want string }{
		{"invalid json", `{`, "invalid JSON"},
		{"skill field is not a persona field", `{"schema_version":1,"skill":"p","evals":[]}`, "unknown field"},
		{"trailing content", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x"}]} {}`, "content after"},
		{"wrong schema", `{"schema_version":2,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x"}]}`, "schema_version 2"},
		{"bad persona", `{"schema_version":1,"persona":"Bad Name","evals":[{"id":"a","mode":"task","prompt":"x"}]}`, "persona \"Bad Name\""},
		{"no cases", `{"schema_version":1,"persona":"p","evals":[]}`, "0 cases"},
		{"skill mode", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"trigger","prompt":"x"}]}`, "mode \"trigger\""},
		{"duplicate id", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x"},{"id":"a","mode":"task","prompt":"y"}]}`, "duplicate id"},
		{"bad id", `{"schema_version":1,"persona":"p","evals":[{"id":"a b","mode":"task","prompt":"x"}]}`, "id \"a b\""},
		{"long prompt", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"` + longPrompt + `"}]}`, "prompt is"},
		{"bad regex", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","expect":{"outcome":{"regex":["("]}}}]}`, "not valid RE2"},
		{"absolute fixture", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","fixtures":["/etc/passwd"]}]}`, "relative"},
		{"climbing fixture", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","fixtures":["../x"]}]}`, "leaves the evals directory"},
		{"bad delegate", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"delegation","prompt":"x","expect":{"process":{"expected_delegate":"Not Valid"}}}]}`, "expected_delegate"},
		{"bad grader", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","expect":{"outcome":{"code_graders":[{"id":"g","command":[],"timeout_s":0}]}}}]}`, "needs a command"},
		{"bad rubric", `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","expect":{"rubric":{"criteria":[{"id":"c","pillar":"vibes","description":"d","weight":1}],"pass_threshold":0.5}}}]}`, "pillar \"vibes\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, probs, err := ValidateCompanionEvals(companion(t, tc.json))
			if err != nil || !strings.Contains(strings.Join(probs, "\n"), tc.want) {
				t.Fatalf("err=%v problems=%q, want one containing %q", err, probs, tc.want)
			}
		})
	}
}

func TestEvalsFilesStayInsideTheEvalsDirectory(t *testing.T) {
	evalsJSON := func(fixture string) string {
		return `{"schema_version":1,"persona":"p","evals":[{"id":"a","mode":"task","prompt":"x","fixtures":["` + fixture + `"]}]}`
	}
	// A fixture that does not exist, and one that is a symlink out of evals/.
	root := companion(t, evalsJSON("fixtures/nope.go"))
	if _, probs, _ := ValidateCompanionEvals(root); !strings.Contains(strings.Join(probs, "\n"), "does not exist in evals/") {
		t.Errorf("missing fixture: %q", probs)
	}
	dir := root.Name()
	if err := os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../secret.txt", filepath.Join(dir, "evals", "fixtures", "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "evals", "evals.json"), []byte(evalsJSON("fixtures/link.txt")), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, probs, _ := ValidateCompanionEvals(root); !strings.Contains(strings.Join(probs, "\n"), "does not resolve inside evals/") {
		t.Errorf("symlink escape: %q", probs)
	}
	// A companion without evals/ has nothing to validate.
	empty, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = empty.Close() }()
	if _, _, err := ValidateCompanionEvals(empty); !errors.Is(err, ErrNoEvals) {
		t.Errorf("no evals: %v", err)
	}
	// An oversized file is refused before it is parsed.
	if err := os.WriteFile(filepath.Join(dir, "evals", "evals.json"), []byte(strings.Repeat(" ", MaxEvalsBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, probs, _ := ValidateCompanionEvals(root); !strings.Contains(strings.Join(probs, "\n"), "larger than") {
		t.Errorf("oversized: %q", probs)
	}
}
