package install

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func TestInstallRefusesLegacyConflictBeforeWritingLotan(t *testing.T) {
	pi := t.TempDir()
	legacyFile(t, pi, []byte("unrecognized"))
	target := Target{Scope: ScopeUser, Root: t.TempDir(), Harness: HarnessDirs{Pi: pi}}
	entries := []archive.Entry{{Path: ".shachar/harness/pi/extensions/lotan/index.js", Content: []byte("new")}}
	rep, err := Install(target, entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Refused) != 1 || rep.Refused[0].Path != legacyLotanPath {
		t.Fatalf("refusals = %+v", rep.Refused)
	}
	if _, err := os.Lstat(filepath.Join(pi, "extensions/lotan/index.js")); !os.IsNotExist(err) {
		t.Fatalf("Lotan was written or stat failed: %v", err)
	}
}
