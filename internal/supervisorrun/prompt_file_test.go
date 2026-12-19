package supervisorrun

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPromptFilePathStaysInsideThePromptDir(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"question:../../etc:run:q", "approval:/abs/../x", ""} {
		if got := filepath.Dir(PromptFilePath(home, key)); got != PromptFileDir(home) {
			t.Errorf("PromptFilePath(%q) is in %q, want %q", key, got, PromptFileDir(home))
		}
	}
}

func TestSymlinkedPromptDirIsRefusedAndNothingLaunches(t *testing.T) {
	g := newPromptRig(t)
	target := filepath.Join(g.home, "elsewhere")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(PromptFileDir(g.home)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, PromptFileDir(g.home)); err != nil {
		t.Fatal(err)
	}
	g.src.set(nil, q1)
	g.start()
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	rec := g.state().PromptPanes[QuestionPromptKey("r1", "run-a", "q1")]
	if len(g.launchKeys()) != 0 || len(entries) != 0 || rec.Spawns != 1 || rec.PaneID != "" {
		t.Fatalf("launches = %q, files through the symlink = %d, record = %+v; want a counted failed attempt and nothing written", g.launchKeys(), len(entries), rec)
	}
}
