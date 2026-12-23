package bench_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

func fakeSnapshot(t *testing.T) bench.Snapshot {
	t.Helper()
	snap, err := bench.NewSnapshot(fakeRun("run-1", time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)), "baseline-1")
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func writeSnapshot(t *testing.T, s bench.Snapshot) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := bench.WriteSnapshot(&buf, s); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// @spec-ref: openspec/specs/lotan/bench/spec.md#Local SQLite Store & Committed Compact Golden Snapshots
func TestSnapshotIsDeterministicAndRoundTrips(t *testing.T) {
	snap := fakeSnapshot(t)
	first := writeSnapshot(t, snap)

	// Reordering the run's children changes nothing about the bytes.
	run := fakeRun("run-1", time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC))
	run.Arms[0], run.Arms[1] = run.Arms[1], run.Arms[0]
	run.Trials[0], run.Trials[3] = run.Trials[3], run.Trials[0]
	shuffled, err := bench.NewSnapshot(run, "baseline-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := writeSnapshot(t, shuffled); !bytes.Equal(first, got) {
		t.Fatalf("snapshot bytes depend on input order:\n%s\n---\n%s", first, got)
	}

	read, err := bench.ReadSnapshot(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if again := writeSnapshot(t, read); !bytes.Equal(first, again) {
		t.Fatalf("read→write changed the bytes:\n%s\n---\n%s", first, again)
	}

	// Per-task metrics are projected from valid trials; an unpriced arm has null USD.
	if snap.Arms[0].Arm != "bare" || snap.Arms[0].MeanUSD != nil || snap.Arms[1].MeanUSD == nil {
		t.Fatalf("arms = %+v", snap.Arms)
	}
	if len(snap.Tasks) != 2 || snap.Tasks[1].TaskID != "t2" || snap.Tasks[1].Arms[0].PassRate != 0 ||
		snap.Tasks[1].Arms[1].PassRate != 1 || *snap.Tasks[1].Arms[1].MeanUSD != 0.03 {
		t.Fatalf("tasks = %+v", snap.Tasks)
	}
}

// @spec-ref: openspec/specs/lotan/bench/spec.md#Local SQLite Store & Committed Compact Golden Snapshots
func TestSnapshotCarriesNoTranscriptsOrLocalPaths(t *testing.T) {
	out := string(writeSnapshot(t, fakeSnapshot(t)))
	for _, leak := range []string{secretTranscript, "TRANSCRIPT-SECRET", secretPath, "/home/", "final_text", "trajectory", "config_json"} {
		if strings.Contains(out, leak) {
			t.Errorf("snapshot leaks %q:\n%s", leak, out)
		}
	}

	run := fakeRun("run-1", time.Now())
	run.VerdictReason = "failed under " + secretPath
	if _, err := bench.NewSnapshot(run, "baseline-1"); err == nil {
		t.Error("NewSnapshot accepted a verdict reason carrying a local path")
	}
}

func TestReadSnapshotAcceptsOnlyTheLotanSchemaPrefix(t *testing.T) {
	good := string(writeSnapshot(t, fakeSnapshot(t)))
	if !strings.Contains(good, "lotan.bench.snapshot/v1") {
		t.Fatal("the written snapshot carries no lotan.bench.snapshot/v1 tag")
	}
	relabelled := strings.Replace(good, "lotan.bench.snapshot/v1", "shachar.bench.snapshot/v1", 1)
	if _, err := bench.ReadSnapshot(strings.NewReader(good)); err != nil {
		t.Errorf("ReadSnapshot refused the lotan snapshot: %v", err)
	}
	if _, err := bench.ReadSnapshot(strings.NewReader(relabelled)); err == nil {
		t.Error("ReadSnapshot accepted the legacy shachar.* snapshot")
	}
}

func TestReadSnapshotRefusesMalformedInput(t *testing.T) {
	good := string(writeSnapshot(t, fakeSnapshot(t)))
	for name, in := range map[string]string{
		"wrong schema":  strings.Replace(good, "lotan.bench.snapshot/v1", "lotan.bench.snapshot/v2", 1),
		"unknown field": strings.Replace(good, `"tier"`, `"transcript": "x", "tier"`, 1),
		"trailing data": good + `{}`,
		"local path":    strings.Replace(good, `"harness": "pi"`, `"harness": "/usr/local/bin/pi"`, 1),
	} {
		if _, err := bench.ReadSnapshot(strings.NewReader(in)); err == nil {
			t.Errorf("%s: ReadSnapshot accepted it", name)
		}
	}
}
