package journal

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// nonFiniteStrictLine builds one journal line for run-x carrying seq and the
// given raw (already-JSON-text) value for data.x.
func nonFiniteStrictLine(seq string, x string) string {
	return `{"seq":` + seq + `,"actor":"scheduler","data":{"x":` + x + `},` +
		`"event":"run.lost","run":"run-x","ts":"2026-01-01T00:00:00+00:00"}` + "\n"
}

// TestNonFiniteStrictDataLineIsDroppedByBothReaders pins that a line whose
// data carries a bare NaN/Infinity/-Infinity token is not valid JSON and is
// dropped by Read AND by Append's next-seq scan. The bad line's seq (5) is
// deliberately the highest, so a tolerant reader is observable: it would yield
// [1,5,2] and hand out 6. The 1.5 row is the positive control: valid JSON
// with the same shape is read, so the drop is down to the token alone.
func TestNonFiniteStrictDataLineIsDroppedByBothReaders(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		wantSeqs    []int64
		wantNext    int64
	}{
		{"NaN", "NaN", []int64{1, 2}, 3},
		{"Infinity", "Infinity", []int64{1, 2}, 3},
		{"-Infinity", "-Infinity", []int64{1, 2}, 3},
		{"positive control 1.5", "1.5", []int64{1, 5, 2}, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), JournalFilename)
			content := nonFiniteStrictLine("1", "0") + nonFiniteStrictLine("5", tc.value) + nonFiniteStrictLine("2", "0")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := Read(path)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			seqs := []int64{}
			for _, e := range got {
				seqs = append(seqs, e.Seq)
			}
			if !reflect.DeepEqual(seqs, tc.wantSeqs) {
				t.Errorf("Read seqs = %v, want %v", seqs, tc.wantSeqs)
			}
			e, err := Append(path, Entry{Run: "run-x", Actor: events.ActorScheduler, Event: events.RunClaimed}, nil)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if e.Seq != tc.wantNext {
				t.Errorf("next seq = %d, want %d", e.Seq, tc.wantNext)
			}
		})
	}
}
