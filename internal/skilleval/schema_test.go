package skilleval

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A plan written under the lotan.* schema tags is readable; one relabelled to
// the legacy shachar.* ones is refused.
func TestScoreAcceptsOnlyTheLotanSchemaPrefix(t *testing.T) {
	skill := standalone(t, filepath.Join(t.TempDir(), "demo"), `{"schema_version":1,"skill":"demo","evals":[{"id":"c","mode":"loaded","prompt":"p"}]}`)
	res := prepare(t, PrepareOptions{Skill: skill})
	if _, err := Score(res.Dir); errors.Is(err, ErrRefused) {
		t.Fatalf("Score of the lotan plan refused: %v", err)
	}
	for _, rel := range []string{"plan.json", "private/mapping.json"} {
		p := filepath.Join(res.Dir, filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"lotan.skill.eval.`) {
			t.Fatalf("%s carries no lotan.skill.eval schema tag", rel)
		}
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(string(b), `"lotan.skill.eval.`, `"shachar.skill.eval.`)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Score(res.Dir); !errors.Is(err, ErrRefused) {
		t.Fatalf("Score of the legacy-labelled plan = %v, want a refusal", err)
	}
}
