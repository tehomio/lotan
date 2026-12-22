package bench_test

import (
	"bytes"
	"os"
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

func TestSnapshotCarriesTheAdditiveFieldsDeterministically(t *testing.T) {
	snap := fakeSnapshot(t)
	if snap.HarnessVersion != "1.2.3" {
		t.Errorf("HarnessVersion = %q", snap.HarnessVersion)
	}
	var bare, full bench.SnapshotArm
	for _, a := range snap.Arms {
		if a.Arm == "bare" {
			bare = a
		} else {
			full = a
		}
	}
	if full.MedianTokens == nil || *full.MedianTokens != 150 || full.MedianUSD == nil || *full.MedianUSD != 0.02 ||
		full.CostPerPassUSD == nil || full.EfficiencyPassRate == nil || full.CacheKnown == nil || !*full.CacheKnown {
		t.Errorf("full-baseline additive fields = %+v", full)
	}
	if bare.MedianUSD != nil || bare.CostPerPassUSD != nil || bare.MedianTokens == nil {
		t.Errorf("an unpriced arm has token medians only: %+v", bare)
	}
	// t2/full-baseline's per-task cell medians.
	cell := snap.Tasks[1].Arms[1]
	if cell.MedianTokens == nil || *cell.MedianTokens != 160 || cell.MedianUSD == nil || *cell.MedianUSD != 0.03 {
		t.Errorf("task cell = %+v", cell)
	}
	first := writeSnapshot(t, snap)
	read, err := bench.ReadSnapshot(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, writeSnapshot(t, read)) {
		t.Error("read→write changed the bytes")
	}
	if strings.Contains(string(first), secretError) || strings.Contains(string(first), `"error"`) {
		t.Errorf("snapshot leaks a trial error:\n%s", first)
	}

	run := fakeRun("run-1", time.Now())
	run.HarnessVersion = secretPath
	if _, err := bench.NewSnapshot(run, "baseline-1"); err == nil {
		t.Error("NewSnapshot accepted a harness version that looks like a local path")
	}
}

func TestReadSnapshotAcceptsTheCommittedGoldenBaselineUnchanged(t *testing.T) {
	f, err := os.Open("../../.agents/benchmarks/golden/snapshots/baseline-2026-12.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s, err := bench.ReadSnapshot(f)
	if err != nil {
		t.Fatalf("golden baseline no longer reads: %v", err)
	}
	if s.HarnessVersion != "" || s.Arms[0].MedianUSD != nil || s.Arms[0].CacheKnown != nil {
		t.Errorf("legacy snapshot grew fields: %+v", s.Arms[0])
	}
}
