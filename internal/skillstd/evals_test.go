package skillstd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validEvals = `{
  "schema_version": 1,
  "skill": "demo",
  "evals": [
    {
      "id": "cold-trigger",
      "mode": "trigger",
      "prompt": "Please do the demo thing.",
      "fixtures": ["fixtures/in.txt"],
      "expect": {
        "outcome": {
          "contains": ["done"],
          "regex": ["^OK: [0-9]+$"],
          "code_graders": [{"id": "check", "command": ["sh", "evals/check.sh"], "timeout_s": 30}]
        },
        "process": {"max_turns": 8},
        "rubric": {"criteria": [{"id": "diagnosis", "pillar": "outcome", "description": "Finds the cause.", "weight": 1}], "pass_threshold": 0.8}
      }
    },
    {"id": "anti", "mode": "anti-trigger", "prompt": "Unrelated request."},
    {"id": "loaded", "mode": "loaded", "prompt": "Use it.", "expect": {"process": {"skill_read": true}}}
  ]
}`

func evalsPackage(t *testing.T, evals string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"evals/evals.json": evals, "fixtures/in.txt": "x", "evals/check.sh": "exit 0\n",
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

func TestValidEvalsPassAndDefaultSkillRead(t *testing.T) {
	ev, probs, err := ValidateEvals(evalsPackage(t, validEvals))
	if err != nil || len(probs) != 0 {
		t.Fatalf("err=%v problems=%q", err, probs)
	}
	want := []string{"true", "false", "true"}
	for i, c := range ev.Evals {
		got := "nil"
		if v := c.ExpectedSkillRead(); v != nil {
			got = map[bool]string{true: "true", false: "false"}[*v]
		}
		if got != want[i] {
			t.Errorf("case %s skill_read = %s, want %s", c.ID, got, want[i])
		}
	}
	// loaded without an explicit setting is unchecked.
	if v := (Case{Mode: ModeLoaded}).ExpectedSkillRead(); v != nil {
		t.Errorf("loaded default = %v, want nil", *v)
	}
}

func TestEvalsRejections(t *testing.T) {
	longPrompt := strings.Repeat("é", MaxPromptChars+1)
	for _, tc := range []struct{ name, json, want string }{
		{"not JSON", "{", "invalid JSON"},
		{"trailing content", validEvals + "{}", "content after"},
		{"unknown field", `{"schema_version":1,"skill":"d","evals":[],"extra":1}`, "unknown field"},
		{"wrong schema", `{"schema_version":2,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p"}]}`, "schema_version 2"},
		{"no cases", `{"schema_version":1,"skill":"d","evals":[]}`, "0 cases"},
		{"bad id", `{"schema_version":1,"skill":"d","evals":[{"id":"a b","mode":"loaded","prompt":"p"}]}`, "must match"},
		{"duplicate id", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p"},{"id":"a","mode":"loaded","prompt":"p"}]}`, "duplicate id"},
		{"bad mode", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"warm","prompt":"p"}]}`, "mode \"warm\""},
		{"empty prompt", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":""}]}`, "prompt is 0 characters"},
		{"long prompt", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"` + longPrompt + `"}]}`, "prompt is 8001"},
		{"bad regex", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"outcome":{"regex":["(?<=x)y"]}}}]}`, "not valid RE2"},
		{"escaping fixture", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","fixtures":["../outside"]}]}`, "leaves the skill package"},
		{"absolute fixture", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","fixtures":["/etc/passwd"]}]}`, "relative"},
		{"missing fixture", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","fixtures":["fixtures/gone.txt"]}]}`, "does not exist"},
		{"missing grader script", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"outcome":{"code_graders":[{"id":"g","command":["sh","evals/none.sh"],"timeout_s":5}]}}}]}`, "does not exist"},
		{"grader timeout", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"outcome":{"code_graders":[{"id":"g","command":["true"],"timeout_s":0}]}}}]}`, "timeout_s"},
		{"rubric pillar", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"rubric":{"criteria":[{"id":"c","pillar":"vibes","description":"d","weight":1}],"pass_threshold":0.5}}}]}`, "pillar \"vibes\""},
		{"rubric threshold", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"rubric":{"criteria":[{"id":"c","pillar":"outcome","description":"d","weight":1}],"pass_threshold":0}}}]}`, "pass_threshold"},
		{"cache ratio", `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","expect":{"efficiency":{"min_cache_hit_ratio":1.5}}}]}`, "min_cache_hit_ratio"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, probs, err := ValidateEvals(evalsPackage(t, tc.json))
			if err != nil || !strings.Contains(strings.Join(probs, "\n"), tc.want) {
				t.Fatalf("err=%v problems=%q, want one containing %q", err, probs, tc.want)
			}
		})
	}
}

func TestEvalsFileBoundsAndConfinement(t *testing.T) {
	big := `{"schema_version":1,"skill":"d","evals":[],"pad":"` + strings.Repeat("x", MaxEvalsBytes) + `"}`
	if _, probs, _ := ValidateEvals(evalsPackage(t, big)); len(probs) != 1 || !strings.Contains(probs[0], "larger than") {
		t.Errorf("oversized file: %q", probs)
	}
	empty, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = empty.Close() }()
	if _, _, err := ValidateEvals(empty); !errors.Is(err, ErrNoEvals) {
		t.Errorf("absent evals: err = %v", err)
	}

	// A fixture symlinked out of the package is refused, not followed.
	root := evalsPackage(t, `{"schema_version":1,"skill":"d","evals":[{"id":"a","mode":"loaded","prompt":"p","fixtures":["fixtures/link.txt"]}]}`)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root.Name(), "fixtures", "link.txt")); err != nil {
		t.Fatal(err)
	}
	_, probs, err := ValidateEvals(root)
	if err != nil || len(probs) != 1 || !strings.Contains(probs[0], "does not resolve inside the package") {
		t.Fatalf("symlink escape: err=%v problems=%q", err, probs)
	}
}

func TestRubricDigestIsCanonical(t *testing.T) {
	a := Rubric{PassThreshold: 0.8, Criteria: []Criterion{
		{ID: "b", Pillar: "style", Description: "B", Weight: 2},
		{ID: "a", Pillar: "outcome", Description: "A", Weight: 1},
	}}
	reordered := Rubric{PassThreshold: 0.8, Criteria: []Criterion{a.Criteria[1], a.Criteria[0]}}
	if RubricDigest(a) != RubricDigest(reordered) || len(RubricDigest(a)) != 64 {
		t.Fatalf("digest is not order-independent: %s vs %s", RubricDigest(a), RubricDigest(reordered))
	}
	changed := a
	changed.Criteria = append([]Criterion(nil), a.Criteria...)
	changed.Criteria[0].Weight = 3
	if RubricDigest(a) == RubricDigest(changed) {
		t.Error("digest ignores a changed weight")
	}
	if a.Criteria[0].ID != "b" {
		t.Error("RubricDigest reordered its argument")
	}
}
