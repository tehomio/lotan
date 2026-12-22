package bench_test

import (
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

// secretTranscript and secretPath are planted in a fake run's raw fields; no
// snapshot may ever carry them.
const (
	secretTranscript = "TRANSCRIPT-SECRET the agent said hello"
	secretPath       = "/home/someone/private/worktree"
	secretError      = "ERROR-SECRET stack trace"
)

func fakeUSD(v float64) *float64 { return &v }

// fakeRun is a two-arm, two-task run with one trial per task and arm.
func fakeRun(id string, created time.Time) bench.Run {
	trial := func(task, arm string, passed bool, tokens int64, usd *float64) bench.TrialRecord {
		return bench.TrialRecord{
			TrialID: task + "-" + arm + "-0", TaskID: task, Surface: "context", Arm: arm,
			Status: "ok", Passed: passed, WallMS: 1200, Turns: 3, TotalTokens: tokens,
			CacheHitRatio: 0.5, USDCost: usd, FinalText: secretTranscript,
			TrajectoryJSON: `["` + secretPath + `"]`, FailuresJSON: "[]",
			EfficiencyPassed: true, Error: secretError,
		}
	}
	return bench.Run{
		RunRecord: bench.RunRecord{
			RunID: id, DatasetID: "golden", DatasetVersion: "1", MatrixName: "ablation-4",
			GitSHA: "0123456789abcdef0123456789abcdef01234567", Harness: "pi", HarnessVersion: "1.2.3", Model: "anthropic/claude",
			Tier: "balanced", Repeats: 1, CreatedAt: created, Status: "complete",
			Verdict: "keep", VerdictReason: "positive lift", ConfigJSON: `{"worktree":"` + secretPath + `"}`,
		},
		Arms: []bench.ArmSummary{
			{Arm: "full-baseline", Trials: 2, Valid: 2, Passed: 2, PassRate: 1, WilsonLo: 0.34, WilsonHi: 1,
				PassAtK: 1, PassPowK: 1, MeanTokens: 150, MeanUSD: 0.02, USDKnown: true, MeanWallMS: 1200,
				MeanCacheHitRatio: 0.5, ParetoOptimal: true, MedianTokens: 150, MedianUSD: 0.02, MedianKnown: true,
				CostPerPassUSD: 0.02, CostPerPassKnown: true, CacheKnown: true, EfficiencyPassRate: 1, EfficiencyKnown: true},
			{Arm: "bare", Trials: 2, Valid: 2, Passed: 1, PassRate: 0.5, WilsonLo: 0.09, WilsonHi: 0.91,
				PassAtK: 0.5, PassPowK: 0.5, MeanTokens: 100, MeanWallMS: 1200, MedianTokens: 100, MedianKnown: true,
				EfficiencyPassRate: 1, EfficiencyKnown: true},
		},
		Trials: []bench.TrialRecord{
			trial("t1", "bare", true, 100, nil),
			trial("t1", "full-baseline", true, 140, fakeUSD(0.01)),
			trial("t2", "bare", false, 100, nil),
			trial("t2", "full-baseline", true, 160, fakeUSD(0.03)),
		},
		Graders: []bench.GraderRecord{
			{TrialID: "t1-bare-0", GraderID: "outcome", Passed: true, Output: secretTranscript},
		},
		Judgments: []bench.JudgmentRecord{
			{TrialID: "t1-bare-0", RubricDigest: "abc", Status: "ok", Score: 0.9, Passed: true, CriteriaJSON: "[]"},
		},
	}
}
