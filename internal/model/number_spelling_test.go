package model

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/journal"
)

// TestEnvelopeAndFoldSpellNumbersAlike: the event envelope (actor) and the
// fold (blocked_by elements) render a JSON number as its literal text, through
// the one events.ScalarText.
func TestEnvelopeAndFoldSpellNumbersAlike(t *testing.T) {
	path := filepath.Join(t.TempDir(), journal.JournalFilename)
	line := `{"actor":1e3,"data":{"reason":"x","blocked_by":[1e3, 3.00, -0, 12345678901234567890]},"event":"run.blocked","run":"tevel-a1","seq":1,"ts":"2026-07-28T12:00:00+00:00"}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	records, err := journal.Read(path)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("Read returned %d records, want 1", len(records))
	}
	if records[0].Actor != "1e3" {
		t.Fatalf("Actor = %q, want %q", records[0].Actor, "1e3")
	}
	want := []string{"1e3", "3.00", "-0", "12345678901234567890"}
	if got := Replay("tevel-a1", records).BlockedBy; !reflect.DeepEqual(got, want) {
		t.Fatalf("BlockedBy = %q, want %q", got, want)
	}
}
