// Exercise the count-only tracker-to-disposition lookup on synthetic ledgers.

package baseline

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReviewSource(t *testing.T) {
	const object = `[{"metadata":{"openspec_change":"the-change"}}]`
	const encoded = `[{"metadata":"{\"openspec_change\":\"the-change\"}"}]`
	const content = "classification: ignored outside the fence\n" +
		"```yaml disposition-round\nround: 1\nfindings:\n- id: first\n  classification: critical\n  summary: do not retain this text\n- id: second\n  classification: material\n  summary: |\n    classification: ignored inside prose\n```\n" +
		"```yaml disposition-round\nround: 2\nfindings:\n- id: third\n  classification: material\n- id: fourth\n  classification: advisory\n```\n"
	for _, tc := range []struct {
		name, response, path, body string
		runErr                     error
		want                       bool
	}{
		{name: "live-object", response: object, path: "the-change", body: content, want: true},
		{name: "archived-encoded", response: encoded, path: "archive/2026-11-30-the-change", body: content, want: true},
		{name: "quoted-classifications", response: object, path: "the-change", body: strings.NewReplacer(
			"classification: material", `classification: "material" # inline comment`,
			"classification: advisory", `classification: 'advisory'`,
			"classification: critical", `classification: "criti\x63al"`,
		).Replace(content), want: true},
		{name: "missing-metadata", response: `[{"metadata":{}}]`, path: "the-change", body: content},
		{name: "bad-change-name", response: `[{"metadata":{"openspec_change":"../the-change"}}]`, path: "the-change", body: content},
		{name: "failing-bd", response: object, path: "the-change", body: content, runErr: errors.New("bd failed")},
		{name: "missing-ledger", response: object},
		{name: "unknown-classification", response: object, path: "the-change", body: strings.Replace(content, "classification: advisory", `classification: "unknown"`, 1)},
		{name: "malformed-classification", response: object, path: "the-change", body: strings.Replace(content, "classification: advisory", `classification: "advisory`, 1)},
		{name: "missing-classification", response: object, path: "the-change", body: strings.Replace(content, "  classification: advisory\n", "", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if tc.path != "" {
				dir := filepath.Join(repo, "openspec", "changes", tc.path)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeBaselineFixture(t, filepath.Join(dir, "review-dispositions.md"), []byte(tc.body))
			}
			src := BdReviewSource{Repo: repo, Bd: "/stub/bd", Run: func(ctx context.Context, argv []string, dir string) ([]byte, error) {
				if !slices.Equal(argv, []string{"/stub/bd", "show", "tevel-mol1", "--json"}) || dir != repo {
					t.Fatalf("unexpected bd invocation: %v in %q", argv, dir)
				}
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("bd invocation not bounded by a deadline")
				}
				return []byte(tc.response), tc.runErr
			}}
			counts, rounds, ok := src.ResearchCounts(t.Context(), "tevel-mol1")
			if ok != tc.want {
				t.Fatalf("observed = %v, want %v (counts %v, rounds %d)", ok, tc.want, counts, rounds)
			}
			if tc.want && (rounds != 2 || !maps.Equal(counts, map[string]int{"research:critical": 1, "research:material": 2, "research:advisory": 1})) {
				t.Fatalf("incorrect disposition projection: %v, %d rounds", counts, rounds)
			}
			if !tc.want && (counts != nil || rounds != 0) {
				t.Fatalf("unavailable source yielded a partial projection: %v, %d rounds", counts, rounds)
			}
		})
	}
}
