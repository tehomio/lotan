package beads_test

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/process"
)

// TestStealthTrackerDirIsWherebdRuns: in stealth mode the bd workspace lives
// outside the checkout, so every bd call must run in the tracker directory.
func TestStealthTrackerDirIsWherebdRuns(t *testing.T) {
	r := &process.RecordingRunner{}
	r.Register([]string{"bd", "ready"}, "[]", 0)
	tracker := t.TempDir()
	if _, err := beads.NewCLIWithDir(r, tracker).Ready(); err != nil {
		t.Fatal(err)
	}
	opts := r.OptionsMatching("bd", "ready")
	if len(opts) != 1 {
		t.Fatalf("bd ready ran %d times, want once", len(opts))
	}
	if opts[0].Cwd != tracker {
		t.Fatalf("bd ready ran in %q, want %s", opts[0].Cwd, tracker)
	}
}
