package hubclient

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/hubpb"
)

// Benchmark request kinds a BenchRunRequest accepts; empty tries a stored run
// first, then a snapshot.
const (
	benchKindRun      = "run"
	benchKindSnapshot = "snapshot"

	defaultBenchLimit = 50
)

// benchGoldenDir is where the committed golden benchmark dataset lives,
// relative to the repository root.
var (
	benchGoldenDir    = filepath.Join(".agents", "benchmarks", "golden")
	benchSnapshotsDir = filepath.Join(benchGoldenDir, "snapshots")
)

// openBenchStore opens the local run store read-only. A repository that never
// ran a benchmark has none: that is (nil, nil), not an error.
func (a *Actions) openBenchStore() (*bench.Store, error) {
	s, err := bench.OpenReadOnly(a.Config.StateDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "benchmark store unavailable: %v", err)
	}
	return s, nil
}

// readSnapshots returns the committed snapshots, newest first. A missing
// directory or an unreadable or invalid file contributes nothing.
func (a *Actions) readSnapshots() []bench.Snapshot {
	dir := filepath.Join(a.Config.RepoRoot, benchSnapshotsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []bench.Snapshot
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		s, err := bench.ReadSnapshot(f)
		_ = f.Close()
		if err != nil {
			continue
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(x, y bench.Snapshot) int {
		if c := strings.Compare(y.CreatedAt, x.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(x.SnapshotID, y.SnapshotID)
	})
	return out
}

// BenchList lists up to limit committed snapshots and up to limit stored
// runs, newest first. A repository without benchmarks yields empty lists.
func (a *Actions) BenchList(ctx context.Context, limit int) (*hubpb.BenchListResult, error) {
	if limit <= 0 {
		limit = defaultBenchLimit
	}
	out := &hubpb.BenchListResult{Snapshots: []*hubpb.BenchSnapshotSummary{}, Runs: []*hubpb.BenchRunSummary{}}
	for _, s := range a.readSnapshots() {
		if len(out.Snapshots) == limit {
			break
		}
		out.Snapshots = append(out.Snapshots, &hubpb.BenchSnapshotSummary{
			Id: s.SnapshotID, DatasetId: s.DatasetID, DatasetVersion: s.DatasetVersion, GitSha: s.GitSHA,
			CreatedAt: s.CreatedAt, Harness: s.Harness, HarnessVersion: s.HarnessVersion, Model: s.Model, Tier: s.Tier, Matrix: s.Matrix,
			Repeats: int32(s.Repeats), //nolint:gosec // bounded by bench.toml validation
			Verdict: s.Verdict.Verdict, VerdictReason: s.Verdict.Reason,
		})
	}
	store, err := a.openBenchStore()
	if err != nil || store == nil {
		return out, err
	}
	defer func() { _ = store.Close() }()
	runs, err := store.ListRuns(ctx)
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "benchmark store unavailable: %v", err)
	}
	for _, r := range runs {
		if len(out.Runs) == limit {
			break
		}
		out.Runs = append(out.Runs, &hubpb.BenchRunSummary{
			Id: r.RunID, Source: benchKindRun, DatasetId: r.DatasetID, DatasetVersion: r.DatasetVersion,
			GitSha: r.GitSHA, CreatedAt: r.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"), Harness: r.Harness,
			HarnessVersion: r.HarnessVersion, Model: r.Model, Tier: r.Tier, Matrix: r.MatrixName,
			Repeats: int32(r.Repeats), //nolint:gosec // bounded by bench.toml validation
			Status:  r.Status, Verdict: r.Verdict, VerdictReason: r.VerdictReason,
		})
	}
	return out, nil
}

// benchSource is a run or snapshot resolved to its snapshot projection.
type benchSource struct {
	snap   bench.Snapshot
	source string
	status string
}

// resolveBench finds id as a stored run (kind run or empty) and then as a
// snapshot (kind snapshot or empty).
func (a *Actions) resolveBench(ctx context.Context, id, kind string) (benchSource, error) {
	if id == "" {
		return benchSource{}, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "benchmark id is required")
	}
	if kind != "" && kind != benchKindRun && kind != benchKindSnapshot {
		return benchSource{}, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "kind must be run or snapshot")
	}
	if kind != benchKindSnapshot {
		store, err := a.openBenchStore()
		if err != nil {
			return benchSource{}, err
		}
		if store != nil {
			run, err := store.GetRun(ctx, id)
			_ = store.Close()
			switch {
			case err == nil:
				snap, err := bench.NewSnapshot(run, run.RunID)
				if err != nil {
					return benchSource{}, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "run %s cannot be summarised: %v", id, err)
				}
				return benchSource{snap: snap, source: benchKindRun, status: run.Status}, nil
			case !errors.Is(err, bench.ErrRunNotFound):
				return benchSource{}, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "benchmark store unavailable: %v", err)
			}
		}
	}
	if kind != benchKindRun {
		for _, s := range a.readSnapshots() {
			if s.SnapshotID == id {
				return benchSource{snap: s, source: benchKindSnapshot}, nil
			}
		}
	}
	return benchSource{}, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "no benchmark %s %q", cmpKind(kind), id)
}

func cmpKind(kind string) string {
	if kind == "" {
		return "run or snapshot"
	}
	return kind
}

// BenchRun returns one stored run or snapshot with its arm and task metrics.
func (a *Actions) BenchRun(ctx context.Context, id, kind string) (*hubpb.BenchRunDetail, error) {
	src, err := a.resolveBench(ctx, id, kind)
	if err != nil {
		return nil, err
	}
	s := src.snap
	d := &hubpb.BenchRunDetail{
		Summary: &hubpb.BenchRunSummary{
			Id: id, Source: src.source, DatasetId: s.DatasetID, DatasetVersion: s.DatasetVersion, GitSha: s.GitSHA,
			CreatedAt: s.CreatedAt, Harness: s.Harness, HarnessVersion: s.HarnessVersion, Model: s.Model, Tier: s.Tier, Matrix: s.Matrix,
			Repeats: int32(s.Repeats), //nolint:gosec // bounded by bench.toml validation
			Status:  src.status, Verdict: s.Verdict.Verdict, VerdictReason: s.Verdict.Reason,
		},
		Arms:  []*hubpb.BenchArmSummary{},
		Tasks: []*hubpb.BenchTaskArmMetric{},
	}
	for _, arm := range s.Arms {
		m := &hubpb.BenchArmSummary{
			Arm: arm.Arm, Trials: int32(arm.Trials), Valid: int32(arm.Valid), Passed: int32(arm.Passed), //nolint:gosec // trial counts are small
			PassRate: arm.PassRate, WilsonLo: arm.WilsonCI[0], WilsonHi: arm.WilsonCI[1],
			PassAtK: arm.PassAtK, PassPowK: arm.PassPowK, MeanTokens: arm.MeanTokens,
			MeanWallMs: arm.MeanWallMS, MeanCacheHitRatio: arm.MeanCacheHitRatio, ParetoOptimal: arm.ParetoOptimal,
		}
		if arm.MeanUSD != nil {
			m.MeanUsd, m.UsdKnown = *arm.MeanUSD, true
		}
		if arm.MedianTokens != nil {
			m.MedianTokens = *arm.MedianTokens
			m.MedianKnown = !m.UsdKnown || arm.MedianUSD != nil
		}
		if arm.MedianUSD != nil {
			m.MedianUsd = *arm.MedianUSD
		}
		if arm.CostPerPassUSD != nil {
			m.CostPerPassUsd, m.CostPerPassKnown = *arm.CostPerPassUSD, true
		}
		if arm.EfficiencyPassRate != nil {
			m.EfficiencyPassRate, m.EfficiencyKnown = *arm.EfficiencyPassRate, true
		}
		d.Arms = append(d.Arms, m)
	}
	for _, t := range s.Tasks {
		for _, arm := range t.Arms {
			m := &hubpb.BenchTaskArmMetric{
				TaskId: t.TaskID, Arm: arm.Arm, PassRate: arm.PassRate, PassPowK: arm.PassPowK, MeanTokens: arm.MeanTokens,
			}
			if arm.MeanUSD != nil {
				m.MeanUsd, m.UsdKnown = *arm.MeanUSD, true
			}
			if arm.MedianTokens != nil {
				m.MedianTokens = *arm.MedianTokens
				m.MedianKnown = !m.UsdKnown || arm.MedianUSD != nil
			}
			if arm.MedianUSD != nil {
				m.MedianUsd = *arm.MedianUSD
			}
			d.Tasks = append(d.Tasks, m)
		}
	}
	return d, nil
}

// BenchCompare compares head with base, each a stored run or a snapshot, using
// the golden dataset's guardrails when its dataset_id matches base (falling
// back to bench.DefaultGuardrails). Runs of different datasets or unapproved
// dataset version mismatches are refused as INVALID.
func (a *Actions) BenchCompare(ctx context.Context, baseID, headID string, allowVersionMismatch bool) (*hubpb.BenchCompareResult, error) {
	base, err := a.resolveBench(ctx, baseID, "")
	if err != nil {
		return nil, err
	}
	head, err := a.resolveBench(ctx, headID, "")
	if err != nil {
		return nil, err
	}
	guardrails := bench.DefaultGuardrails()
	if d, err := bench.Load(filepath.Join(a.Config.RepoRoot, benchGoldenDir)); err == nil && d.Manifest.DatasetID == base.snap.DatasetID {
		guardrails = d.Manifest.Guardrails
	}
	c, err := bench.CompareWithOptions(base.snap, head.snap, bench.CompareOptions{
		Guardrails:           guardrails,
		AllowVersionMismatch: allowVersionMismatch,
	})
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "%v", err)
	}
	out := &hubpb.BenchCompareResult{
		BaseId: c.BaseID, HeadId: c.HeadID, Verdict: c.Verdict, VerdictReason: c.Reason, SignTestP: c.SignTestP,
		DatasetId: c.DatasetID, BaseDatasetVersion: c.BaseDatasetVersion, HeadDatasetVersion: c.HeadDatasetVersion,
		Warning: c.Warning, Arm: c.Arm, OnlyBase: c.OnlyBase, OnlyHead: c.OnlyHead,
		Wins: int32(c.Wins), Losses: int32(c.Losses), Ties: int32(c.Ties), //nolint:gosec // task counts are small
		ArmDeltas: []*hubpb.BenchArmDelta{}, TaskDeltas: []*hubpb.BenchTaskDelta{},
	}
	for _, d := range c.ArmDeltas {
		m := &hubpb.BenchArmDelta{
			Arm: d.Arm, BasePassRate: d.BasePassRate, HeadPassRate: d.HeadPassRate, PassRateDelta: d.PassRateDelta,
			PassPowKDelta: d.PassPowKDelta, MeanTokensDelta: d.MeanTokensDelta, BasePareto: d.BasePareto, HeadPareto: d.HeadPareto,
		}
		if d.MeanUSDDelta != nil {
			m.MeanUsdDelta, m.UsdKnown = *d.MeanUSDDelta, true
		}
		if d.MedianTokensDelta != nil {
			m.MedianTokensDelta = *d.MedianTokensDelta
			m.MedianKnown = !m.UsdKnown || d.MedianUSDDelta != nil
		}
		if d.MedianUSDDelta != nil {
			m.MedianUsdDelta = *d.MedianUSDDelta
		}
		out.ArmDeltas = append(out.ArmDeltas, m)
	}
	for _, d := range c.TaskDeltas {
		out.TaskDeltas = append(out.TaskDeltas, &hubpb.BenchTaskDelta{
			TaskId: d.TaskID, Arm: d.Arm, BasePassRate: d.BasePassRate, HeadPassRate: d.HeadPassRate, Delta: d.Delta,
		})
	}
	return out, nil
}
