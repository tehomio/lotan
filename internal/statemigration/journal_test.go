package statemigration

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Each case is the real journal of a completed migration with exactly one defect.
func TestStateMigrationJournalRefusesOneDefectAtATime(t *testing.T) {
	cases := map[string]struct {
		mutate func(t *testing.T, doc map[string]any, raw []byte) []byte
		want   string
	}{
		"an unknown field": {func(t *testing.T, doc map[string]any, _ []byte) []byte {
			doc["unexpected"] = true
			return marshal(t, doc)
		}, "corrupt"},
		"valid JSON past the size cap": {func(_ *testing.T, _ map[string]any, raw []byte) []byte {
			return append(bytes.TrimRight(raw, "\n"), bytes.Repeat([]byte(" "), maxJournalBytes)...)
		}, "too large"},
		"another version": {func(t *testing.T, doc map[string]any, _ []byte) []byte {
			doc["version"] = 2
			return marshal(t, doc)
		}, "unknown kind or version"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			root := newRepo(t)
			putLegacy(t, root, defaultLegacy())
			l := layoutFor(t, root)
			mustApply(t, l, Migrate)
			path := filepath.Join(l.MigrationDir, l.RepoKey+".json")
			raw := []byte(readFile(t, path))
			if _, err := readJournal(l); err != nil {
				t.Fatalf("the unmodified journal is refused: %v", err)
			}
			var doc map[string]any
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, c.mutate(t, doc, raw), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readJournal(l)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("readJournal = %v; want a refusal mentioning %q", err, c.want)
			}
		})
	}
}

func marshal(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
