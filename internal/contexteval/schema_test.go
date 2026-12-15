package contexteval

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A plan written under the legacy shachar.* schema tags and one relabelled
// lotan.* are both readable.
func TestScoreAcceptsEitherSchemaPrefix(t *testing.T) {
	res := prepare(t, PrepareOptions{Repo: repoWith(t, "# Demo\n\nREPLY: forty-two\n", nil)})
	if _, err := Score(res.Dir); errors.Is(err, ErrRefused) {
		t.Fatalf("Score of the legacy plan refused: %v", err)
	}
	for _, rel := range []string{"plan.json", "private/mapping.json"} {
		p := filepath.Join(res.Dir, filepath.FromSlash(rel))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"shachar.context.eval.`) {
			t.Fatalf("%s carries no shachar.context.eval schema tag", rel)
		}
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(string(b), `"shachar.context.eval.`, `"lotan.context.eval.`)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Score(res.Dir); errors.Is(err, ErrRefused) {
		t.Fatalf("Score of the lotan-labelled plan refused: %v", err)
	}
}
