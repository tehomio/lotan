package hubclient

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

// fakeBenchRun is a stored run of dataset over two arms and two tasks, where
// the full-baseline arm passes passFull of them.
func fakeBenchRun(id, dataset string, created time.Time, passFull int) bench.Run {
	usd := 0.01
	trial := func(task, arm string, passed bool) bench.TrialRecord {
		tr := bench.TrialRecord{
			TrialID: task + "-" + arm, TaskID: task, Surface: "context", Arm: arm,
			Status: "ok", Passed: passed, TotalTokens: 100, CacheHitRatio: 0.5, FailuresJSON: "[]",
		}
		if arm == "full-baseline" {
			tr.USDCost = &usd
		}
		return tr
	}
	rate := float64(passFull) / 2
	return bench.Run{
		RunRecord: bench.RunRecord{
			RunID: id, DatasetID: dataset, DatasetVersion: "1", MatrixName: "ablation-4",
			GitSHA: "0123456789abcdef0123456789abcdef01234567", Harness: "pi", HarnessVersion: "1.11.0", Model: "m", Tier: "balanced",
			Repeats: 1, CreatedAt: created, Status: "complete", Verdict: "keep", VerdictReason: "lift", ConfigJSON: "{}",
		},
		Arms: []bench.ArmSummary{
			{Arm: "full-baseline", Trials: 2, Valid: 2, Passed: passFull, PassRate: rate, PassAtK: rate, PassPowK: rate,
				MeanTokens: 100, MeanUSD: 0.01, USDKnown: true, MeanCacheHitRatio: 0.5, CacheKnown: true, ParetoOptimal: true,
				MedianTokens: 90, MedianUSD: 0.009, MedianKnown: true, CostPerPassUSD: 0.02, CostPerPassKnown: true,
				EfficiencyPassRate: 0.75, EfficiencyKnown: true},
			{Arm: "bare", Trials: 2, Valid: 2, Passed: 1, PassRate: 0.5, PassAtK: 0.5, PassPowK: 0.5,
				MeanTokens: 100, MedianTokens: 95, MedianKnown: true},
		},
		Trials: []bench.TrialRecord{
			trial("t1", "bare", true), trial("t1", "full-baseline", passFull > 0),
			trial("t2", "bare", false), trial("t2", "full-baseline", passFull > 1),
		},
	}
}

// storeFakeBenchRun saves run into the bench.sqlite under stateDir.
func storeFakeBenchRun(t *testing.T, stateDir string, run bench.Run) {
	t.Helper()
	s, err := bench.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SaveRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}

// writeFakeBenchSnapshot commits run as snapshot id under repoRoot.
func writeFakeBenchSnapshot(t *testing.T, repoRoot, id string, run bench.Run) {
	t.Helper()
	snap, err := bench.NewSnapshot(run, id)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := bench.WriteSnapshot(&buf, snap); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(repoRoot, benchSnapshotsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeFakeBenchManifest writes a minimal golden bench.toml with the given
// dataset_id and min_cache_hit_ratio guardrail.
func writeFakeBenchManifest(t *testing.T, repoRoot, datasetID string, minCacheHitRatio float64) {
	t.Helper()
	dir := filepath.Join(repoRoot, benchGoldenDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("schema_version = 1\ndataset_id = %q\ndataset_version = \"1\"\n\n[guardrails]\nmin_cache_hit_ratio = %g\n",
		datasetID, minCacheHitRatio)
	if err := os.WriteFile(filepath.Join(dir, "bench.toml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
