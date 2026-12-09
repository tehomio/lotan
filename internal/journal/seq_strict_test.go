package journal

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// TestStrictSeqRejectsEveryNonIntegerSeq: a journal line whose seq is anything
// but an int64 JSON integer is skipped by Read AND ignored by the next Append's
// seq computation. Every bad value means 9 (higher than the good line's seq 3),
// so a lenient coercion would show [3 9] and next seq 10.
func TestStrictSeqRejectsEveryNonIntegerSeq(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seqField string // the `"seq":...,` fragment; empty = key absent
		want     []int64
		wantNext int64
	}{
		{"string", `"seq":"9",`, []int64{3}, 4},
		{"fraction literal", `"seq":9.0,`, []int64{3}, 4},
		{"exponent literal", `"seq":9e0,`, []int64{3}, 4},
		{"true", `"seq":true,`, []int64{3}, 4},
		{"null", `"seq":null,`, []int64{3}, 4},
		{"empty array", `"seq":[],`, []int64{3}, 4},
		{"empty object", `"seq":{},`, []int64{3}, 4},
		{"padded string", `"seq":" 9",`, []int64{3}, 4},
		{"arabic-indic digit string", `"seq":"٩",`, []int64{3}, 4},
		{"past int64", `"seq":9223372036854775808,`, []int64{3}, 4},
		{"absent", ``, []int64{3}, 4},
		// Positive control: proves the harness can see a higher seq.
		{"integer 9 (control)", `"seq":9,`, []int64{3, 9}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), JournalFilename)
			good := `{"actor":"scheduler","data":{},"event":"run.claimed","run":"r","seq":3,"ts":"2026-07-28T12:00:00+00:00"}` + "\n"
			bad := `{` + tc.seqField + `"actor":"scheduler","data":{},"event":"run.spawned","run":"r","ts":"2026-07-28T12:00:01+00:00"}` + "\n"
			if err := os.WriteFile(path, []byte(good+bad), 0o644); err != nil {
				t.Fatal(err)
			}
			records, err := Read(path)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			got := []int64{}
			for _, r := range records {
				got = append(got, r.Seq)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Read seqs = %v, want %v", got, tc.want)
			}
			next, err := Append(path, Entry{Run: "r", Actor: events.ActorScheduler, Event: events.RunAdopted}, nil)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if next.Seq != tc.wantNext {
				t.Fatalf("next Append Seq = %d, want %d", next.Seq, tc.wantNext)
			}
		})
	}
}
