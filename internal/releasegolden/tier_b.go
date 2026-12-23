package releasegolden

import (
	"context"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
)

const (
	// DefaultTierBMaxTasks is the default RC task slice cap for Tier B.
	DefaultTierBMaxTasks = 8
	// DefaultTierBMaxCostUSD is the default RC USD spend cap for Tier B.
	DefaultTierBMaxCostUSD = 5.0
	// DefaultTierBRepeats is the default RC repeat count for Tier B.
	DefaultTierBRepeats = 1
)

// TierBOptions configures RunTierB.
type TierBOptions struct {
	// ApproveModelRun must be true; otherwise RunTierB refuses with
	// evalcore.ErrRefused without starting any trial.
	ApproveModelRun bool
	// Runner executes the agentic trials.
	Runner evalcore.Runner
	// Binding is the bound model for the run.
	Binding bench.ModelBinding
	// RepoRoot is the host repository whose RC surfaces are mounted over each
	// task's pinned fixture.ref.
	RepoRoot string
	// Overlay is an optional directory of candidate RC surfaces mounted over RepoRoot.
	Overlay string
	// ChangedFiles drives SelectTierBSlice component-match priority.
	ChangedFiles []string
	// MaxTasks caps the number of selected tasks (0 selects all active Tier B tasks).
	MaxTasks int
	// MaxCostUSD caps total USD spend across the run (0 defaults to
	// DefaultTierBMaxCostUSD = $5.00; negative/NaN/Inf is refused).
	MaxCostUSD float64
	// Repeats per task (0 defaults to DefaultTierBRepeats = 1 for RC runs).
	Repeats int
	// Parallel is the worker count passed to bench.Execute.
	Parallel int
	// Timeout overrides per-task timeout when positive.
	Timeout time.Duration
	// Prices overrides the price table when non-nil.
	Prices *pricing.PriceTable
	// Store, when non-nil, persists the underlying bench.Run to bench.sqlite.
	Store *bench.Store
	// RunID names the underlying bench.Run; empty generates one.
	RunID string
	// GitSHA is the RC commit SHA recorded with the run.
	GitSHA string
	// Now stamps the run and recency ranking; nil uses time.Now.
	Now func() time.Time
	// Progress receives per-trial progress lines when non-nil.
	Progress io.Writer
}

// RunTierB selects a deterministic slice of active Tier B agentic regression
// tasks and runs them through bench.Execute with explicit model-run approval
// and a fail-closed USD spend cap.
func RunTierB(ctx context.Context, d *bench.Dataset, opts TierBOptions) (RunReport, error) {
	if !opts.ApproveModelRun {
		return RunReport{}, evalcore.Refusef("tier B agentic golden run calls a model; pass --approve-model-run once the operator approves")
	}
	if d == nil {
		return RunReport{}, evalcore.Refusef("dataset is required")
	}
	maxCost := opts.MaxCostUSD
	if maxCost == 0 {
		maxCost = DefaultTierBMaxCostUSD
	}
	if maxCost < 0 || math.IsNaN(maxCost) || math.IsInf(maxCost, 0) {
		return RunReport{}, evalcore.Refusef("--max-cost-usd must be a finite amount > 0")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	selected := SelectTierBSlice(d.Tasks, opts.ChangedFiles, opts.MaxTasks, now)
	if len(selected) == 0 {
		return RunReport{
			Schema:     RunSchema,
			Tier:       bench.RegressionTierAgentic,
			DatasetID:  d.Manifest.DatasetID,
			Status:     RunStatusSkipped,
			TasksTotal: 0,
			CostUSD:    0,
			Results:    []TaskResult{},
		}, nil
	}

	taskIDs := make([]string, len(selected))
	beadByTask := make(map[string]string, len(selected))
	for i, rt := range selected {
		taskIDs[i] = rt.TaskID
		if rt.Task.Regression != nil {
			beadByTask[rt.TaskID] = rt.Task.Regression.BeadID
		}
	}

	repeats := opts.Repeats
	if repeats == 0 {
		repeats = DefaultTierBRepeats
	}

	matrix := bench.Matrix{
		Name: "release-golden",
		Arms: []bench.Arm{
			{Name: bench.ArmBare},
			{Name: bench.ArmFullBaseline, Context: true, Skills: true, Persona: true},
		},
	}
	headArm := bench.ArmFullBaseline
	if opts.Overlay != "" {
		matrix.Arms = []bench.Arm{
			{Name: bench.ArmFullBaseline, Context: true, Skills: true, Persona: true},
			{Name: bench.ArmCandidate, Context: true, Skills: true, Persona: true, Overlay: opts.Overlay},
		}
		headArm = bench.ArmCandidate
	}

	start := time.Now()
	run, err := bench.Execute(ctx, d, matrix, bench.ExecOptions{
		ApproveModelRun: opts.ApproveModelRun,
		Runner:          opts.Runner,
		Binding:         opts.Binding,
		RepoRoot:        opts.RepoRoot,
		Repeats:         repeats,
		Parallel:        opts.Parallel,
		Timeout:         opts.Timeout,
		Prices:          opts.Prices,
		MaxCostUSD:      maxCost,
		TaskFilter:      taskIDs,
		RunID:           opts.RunID,
		GitSHA:          opts.GitSHA,
		Now:             nowFn,
		Progress:        opts.Progress,
	})
	if err != nil {
		return RunReport{}, err
	}
	if opts.Store != nil {
		if err := opts.Store.SaveRun(ctx, run); err != nil {
			return RunReport{}, fmt.Errorf("releasegolden: save bench run: %w", err)
		}
	}

	gradersByTrial := make(map[string][]GraderResult)
	for _, g := range run.Graders {
		gradersByTrial[g.TrialID] = append(gradersByTrial[g.TrialID], GraderResult{
			ID:       g.GraderID,
			Passed:   g.Passed,
			ExitCode: g.ExitCode,
			TimedOut: g.TimedOut,
			Output:   g.Output,
		})
	}

	var totalCost float64
	trialsByTask := make(map[string][]bench.TrialRecord, len(selected))
	for _, tr := range run.Trials {
		if tr.USDCost != nil {
			totalCost += *tr.USDCost
		}
		if tr.Arm == headArm {
			trialsByTask[tr.TaskID] = append(trialsByTask[tr.TaskID], tr)
		}
	}

	report := RunReport{
		Schema:     RunSchema,
		Tier:       bench.RegressionTierAgentic,
		DatasetID:  d.Manifest.DatasetID,
		RunID:      run.RunID,
		Status:     RunStatusPassed,
		TasksTotal: len(selected),
		WallMS:     time.Since(start).Milliseconds(),
		CostUSD:    totalCost,
		Results:    make([]TaskResult, 0, len(selected)),
	}

	for _, rt := range selected {
		trs := trialsByTask[rt.TaskID]
		res := TaskResult{
			TaskID: rt.TaskID,
			BeadID: beadByTask[rt.TaskID],
			Passed: len(trs) > 0,
		}
		for _, tr := range trs {
			res.WallMS += tr.WallMS
			if tr.USDCost != nil {
				res.CostUSD += *tr.USDCost
			}
			res.Graders = append(res.Graders, gradersByTrial[tr.TrialID]...)
			if tr.Status != evalcore.StatusOK || !tr.Passed {
				res.Passed = false
				if tr.Status == evalcore.StatusTimeout {
					res.TimedOut = true
				}
				if res.Error == "" {
					if tr.Error != "" {
						res.Error = tr.Error
					} else if tr.InvalidReason != "" {
						res.Error = tr.InvalidReason
					} else {
						res.Error = "trial failed deterministic grading"
					}
				}
			}
		}
		if len(trs) == 0 {
			res.Error = "no trials recorded"
		}
		report.Results = append(report.Results, res)
		if res.Passed {
			report.Passed++
		} else {
			report.Failed++
		}
	}

	switch run.Status {
	case bench.RunBudgetExceeded:
		report.Status = bench.RunBudgetExceeded
	case bench.RunCancelled:
		report.Status = bench.RunCancelled
	default:
		if report.Failed > 0 {
			report.Status = RunStatusFailed
		}
	}
	return report, nil
}
