package skilleval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/skillstd"
)

// DefaultTimeout is the per-trial deadline when RunOptions.Timeout is zero.
const DefaultTimeout = evalcore.DefaultTimeout

// The runner contract is evalcore's.
type (
	// Runner executes one isolated trial. An error means the trial could
	// not be run at all; Run records it as invalid and never retries it.
	Runner = evalcore.Runner
	// SkillDir is a skill snapshot a runner loads, by name.
	SkillDir = evalcore.SkillDir
	// Fixture is a case input seeded into the trial's work directory.
	Fixture = evalcore.Fixture
	// TrialSpec is everything a runner needs for one trial. It carries no
	// arm name: Skill is nil for a no-skill arm and for a judge.
	TrialSpec = evalcore.TrialSpec
	// PiRunner runs trials with stock Pi; see evalcore.PiRunner.
	PiRunner = evalcore.PiRunner
)

// PiFlags are the stock Pi flags of every trial; see evalcore.PiFlags.
var PiFlags = evalcore.PiFlags

// RunOptions configures Run and RunSuite.
type RunOptions struct {
	// ApproveModelRun is the operator's explicit approval to spend model
	// calls. Without it Run refuses and starts nothing.
	ApproveModelRun bool
	Runner          Runner
	// JudgeRunner grades rubric cases; nil uses Runner.
	JudgeRunner Runner
	Model       string
	JudgeModel  string
	Timeout     time.Duration
	// JudgeOnly skips the trials and judges existing records.
	JudgeOnly bool
	// Parallel is the number of trials run at once, 1..MaxParallel; zero
	// is 1. Judging stays sequential.
	Parallel int
	// MaxCostUSD caps the run's cumulative dollar spend over trials and
	// judgments; zero is uncapped. Once reached, or on a call that cannot
	// be priced, no further trial or judgment starts.
	MaxCostUSD float64
	// Prices prices the calls; nil loads the embedded table under the
	// user's ~/.lotan/prices.toml.
	Prices *pricing.PriceTable
	// Progress, when set, gets one line per trial and judgment.
	Progress io.Writer
	// RunnerVersion is the eval runner's build (the stamped lotan
	// version, or dev+<vcs revision> of a clean build); empty is unknown,
	// and a suite run with an unknown runner reuses nothing.
	RunnerVersion string
	// UnsafeNoSandbox records that the Runner runs trials without OS
	// sandboxing; it is part of a suite run's identity.
	UnsafeNoSandbox bool
	// Credentials names where the trials' provider credentials come from
	// (key-env variable names, the host login, or none) without any value;
	// empty is unknown and reuses nothing.
	Credentials string
	// EvidenceStore is the durable evidence store a suite run publishes
	// every run skill's verified evidence to, passing or not; "" is none.
	// A publish failure is a progress warning, never a run error.
	EvidenceStore string
	// BeforeSpend, when set, is called after pre-run cost estimation and
	// --max-cost-usd pre-run refusal whenever at least one trial or
	// judgment will run. A non-nil error refuses before any record is
	// created. A returned cap of 0 keeps MaxCostUSD; a positive cap
	// tightens the runtime budget via min(MaxCostUSD, cap).
	BeforeSpend func(Estimate) (maxCostUSD float64, err error)
}

// MaxParallel caps RunOptions.Parallel.
const MaxParallel = evalcore.MaxParallelWorkers

// RunSummary counts what Run did. Invalid > 0, ProviderRefused > 0,
// JudgeInvalid > 0 or BudgetExceeded is exit 1 for the CLI.
type RunSummary struct {
	Trials           int     `json:"trials"`
	Invalid          int     `json:"invalid"`
	ProviderRefused  int     `json:"provider_refused"`
	Judged           int     `json:"judged"`
	JudgeInvalid     int     `json:"judge_invalid"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd,omitempty"`
	EstimateBasis    string  `json:"estimate_basis,omitempty"`
	// BudgetExceeded means --max-cost-usd stopped the run: the trials and
	// judgments it never started are missing, so Score cannot pass it.
	BudgetExceeded bool   `json:"budget_exceeded,omitempty"`
	BudgetReason   string `json:"budget_reason,omitempty"`
}

// Failed reports whether the run is not a clean, complete one.
func (s RunSummary) Failed() bool {
	return s.Invalid > 0 || s.ProviderRefused > 0 || s.JudgeInvalid > 0 || s.BudgetExceeded
}

// Text renders the summary for a terminal.
func (s RunSummary) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d trials, %d invalid, %d judged, %d judge invalid", s.Trials, s.Invalid, s.Judged, s.JudgeInvalid)
	if s.ProviderRefused > 0 {
		fmt.Fprintf(&b, ", %d provider-refused", s.ProviderRefused)
	}
	if s.EstimateBasis != "" {
		if s.EstimateBasis == EstimateBasisUnknown {
			b.WriteString(", estimated unknown")
		} else {
			fmt.Fprintf(&b, ", estimated $%.4f (%s)", s.EstimatedCostUSD, s.EstimateBasis)
		}
	}
	b.WriteByte('\n')
	if s.BudgetExceeded {
		fmt.Fprintf(&b, "budget exceeded: %s; unstarted trials are missing\n", s.BudgetReason)
	}
	return b.String()
}

// RequireApproval refuses without the operator's approval to call a model.
func RequireApproval(approved bool) error {
	if !approved {
		return refusef("run calls a model; pass --approve-model-run once the operator approves")
	}
	return nil
}

// runUnit is one plan of a run: a single-skill run has one, a suite one per
// skill.
type runUnit struct {
	// name prefixes the progress lines of a suite's units; "" for a single
	// plan.
	name    string
	dir     string
	plan    *Plan
	mapping *Mapping
	sum     RunSummary
}

// Run executes every trial of the plan once, then judges every rubric case.
// It refuses (ErrRefused) without approval, on a malformed or tampered plan
// and when records already exist: a plan is run once.
func Run(ctx context.Context, planDir string, opts RunOptions) (RunSummary, error) {
	if err := RequireApproval(opts.ApproveModelRun); err != nil {
		return RunSummary{}, err
	}
	if err := checkRunOptions(&opts); err != nil {
		return RunSummary{}, err
	}
	planDir, err := filepath.Abs(planDir)
	if err != nil {
		return RunSummary{}, refusef("--plan: %v", err)
	}
	plan, mapping, err := loadForRun(planDir)
	if err != nil {
		return RunSummary{}, err
	}
	u := &runUnit{dir: planDir, plan: plan, mapping: mapping}
	units := []*runUnit{u}
	if err := verifyRecords(units, opts.JudgeOnly); err != nil {
		return RunSummary{}, err
	}
	if err := preflightUnits(ctx, units, opts); err != nil {
		return RunSummary{}, err
	}
	prices, err := loadPrices(opts)
	if err != nil {
		return RunSummary{}, err
	}
	id := runIdentity(ctx, opts)
	est, capUSD, err := gatePreRun(units, opts, id, prices)
	if err != nil {
		return RunSummary{}, err
	}
	if err := createRecords(units, opts.JudgeOnly); err != nil {
		return RunSummary{}, err
	}
	b := &budget{max: capUSD, prices: prices}
	err = execute(ctx, units, opts, b)
	sum := u.sum
	sum.CostUSD, sum.BudgetExceeded, sum.BudgetReason = b.spent, b.exceeded, b.reason
	sum.EstimatedCostUSD, sum.EstimateBasis = est.USD, est.Basis
	if opts.JudgeOnly {
		return sum, err
	}
	completed := time.Now().UTC().Format(time.RFC3339Nano)
	if werr := writeRunManifest(u, "", nil, id, completed); werr != nil {
		err = errors.Join(err, fmt.Errorf("skill eval run: %w", werr))
	}
	return sum, err
}

// checkRunOptions fills defaults and refuses out-of-range options.
func checkRunOptions(opts *RunOptions) error {
	if opts.Runner == nil {
		return refusef("no runner")
	}
	if opts.JudgeRunner == nil {
		opts.JudgeRunner = opts.Runner
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Timeout < 0 {
		return refusef("--timeout must be positive")
	}
	if opts.Parallel == 0 {
		opts.Parallel = 1
	}
	if opts.Parallel < 1 || opts.Parallel > MaxParallel {
		return refusef("--parallel must be between 1 and %d", MaxParallel)
	}
	return validCap(opts.MaxCostUSD)
}

// verifyRecords refuses before anything starts: a judge-only run needs every
// unit's records, a fresh run needs none to exist yet.
func verifyRecords(units []*runUnit, judgeOnly bool) error {
	for _, u := range units {
		records := filepath.Join(u.dir, "records")
		info, err := os.Lstat(records)
		switch {
		case judgeOnly && (err != nil || !info.IsDir()):
			return refusef("%s: --judge-only needs the records of a run", u.dir)
		case !judgeOnly && err == nil:
			return refusef("%s already exists; trials run once, prepare a new plan to rerun", records)
		}
	}
	return nil
}

// createRecords creates every unit's private records directory for a fresh run.
func createRecords(units []*runUnit, judgeOnly bool) error {
	if judgeOnly {
		return nil
	}
	for _, u := range units {
		if err := mkdirPrivate(filepath.Join(u.dir, "records")); err != nil {
			return fmt.Errorf("skill eval run: %w", err)
		}
	}
	return nil
}

// preflightUnits runs PreflightRunner.Preflight before creating records/ or
// launching any trial or judgment, so sandbox or tool refusals return
// evalcore.ErrRefused rather than being recorded as invalid trials.
func preflightUnits(ctx context.Context, units []*runUnit, opts RunOptions) error {
	var tools []string
	seen := map[string]bool{}
	hasRubric := false
	for _, u := range units {
		for _, c := range u.plan.Cases {
			if c.Expect.Rubric != nil {
				hasRubric = true
			}
			if opts.JudgeOnly || c.Expect.Outcome == nil {
				continue
			}
			for _, g := range c.Expect.Outcome.CodeGraders {
				if len(g.Command) == 0 || g.Command[0] == "" || seen[g.Command[0]] {
					continue
				}
				seen[g.Command[0]] = true
				tools = append(tools, g.Command[0])
			}
		}
	}
	if !opts.JudgeOnly {
		if pr, ok := opts.Runner.(evalcore.PreflightRunner); ok {
			if err := pr.Preflight(ctx, tools); err != nil {
				return err
			}
		}
	}
	if hasRubric && (opts.JudgeOnly || opts.JudgeRunner != opts.Runner) {
		if jpr, ok := opts.JudgeRunner.(evalcore.PreflightRunner); ok {
			if err := jpr.Preflight(ctx, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// execute runs the units' trials (unless judge-only) and then judges them,
// all against one budget.
func execute(ctx context.Context, units []*runUnit, opts RunOptions, b *budget) error {
	if !opts.JudgeOnly {
		if err := runTrials(ctx, units, opts, b); err != nil {
			return err
		}
	}
	for _, u := range units {
		if err := judgeAll(ctx, u, opts, b); err != nil {
			return err
		}
	}
	return nil
}

func loadForRun(planDir string) (*Plan, *Mapping, error) {
	plan, err := loadPlan(planDir)
	if err != nil {
		return nil, nil, err
	}
	mapping, err := loadMapping(planDir, plan)
	if err != nil {
		return nil, nil, err
	}
	for arm, a := range mapping.Arms {
		if a.Skill {
			if err := verifySnapshot(filepath.Join(planDir, "private", "arms", arm, a.Name), a.SHA256); err != nil {
				return nil, nil, err
			}
		}
	}
	for _, c := range mapping.Catalog {
		if !nameRE.MatchString(c.Name) {
			return nil, nil, refusef("%s: malformed catalog skill %q", planDir, c.Name)
		}
		if err := verifySnapshot(filepath.Join(planDir, "private", "catalog", c.Name), c.SHA256); err != nil {
			return nil, nil, err
		}
	}
	return plan, mapping, nil
}

func verifySnapshot(dir, want string) error {
	p := skillPackage{files: map[string]packageFile{}}
	var total int64
	if err := snapshotDir(dir, "", p.files, &total); err != nil {
		return err
	}
	if p.digest() != want {
		return refusef("%s does not match its frozen digest", dir)
	}
	return nil
}

// trialJob is one trial of a unit, in RunParallel's input order.
type trialJob struct {
	unit  *runUnit
	trial Trial
}

// runTrials runs every unit's trials once through evalcore.RunParallel and
// writes each record as it finishes. Under a budget stop no further trial
// starts; a trial that never started has no record, so Score reports it
// missing.
func runTrials(ctx context.Context, units []*runUnit, opts RunOptions, b *budget) error {
	var (
		jobs  []trialJob
		specs []TrialSpec
	)
	for _, u := range units {
		for _, t := range u.plan.Trials {
			jobs = append(jobs, trialJob{unit: u, trial: t})
			specs = append(specs, trialSpec(u, t, opts))
		}
	}
	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	b.stop = cancel
	var writeErr error
	evalcore.RunParallel(ctx, gatedRunner{r: opts.Runner, stop: stop}, specs, opts.Parallel, func(res evalcore.ParallelResult) {
		if writeErr != nil || errors.Is(res.Err, errNotStarted) || (ctx.Err() != nil && errors.Is(res.Err, ctx.Err())) {
			return
		}
		j := jobs[res.Index]
		if err := writeRecord(j, res.Output, res.Err, opts.Progress); err != nil {
			writeErr = err
			cancel()
			return
		}
		j.unit.sum.CostUSD += b.charge(opts.Model, res.Output.Usage)
	})
	if writeErr != nil {
		return writeErr
	}
	return ctx.Err()
}

// trialSpec is the runner's view of one trial: no arm name, only the arm's
// skill (if any), the catalog, the case fixtures and graders.
func trialSpec(u *runUnit, t Trial, opts RunOptions) TrialSpec {
	var catalog []SkillDir
	for _, c := range u.mapping.Catalog {
		catalog = append(catalog, SkillDir{Name: c.Name, Dir: filepath.Join(u.dir, "private", "catalog", c.Name)})
	}
	inputs := filepath.Join(u.dir, "inputs")
	c, _ := u.plan.caseByID(t.Case)
	arm := u.mapping.Trials[t.ID]
	spec := TrialSpec{ID: t.ID, Prompt: c.Prompt, Catalog: catalog, GraderRoot: inputs,
		Model: opts.Model, Timeout: opts.Timeout}
	if a := u.mapping.Arms[arm]; a.Skill {
		spec.Skill = &SkillDir{Name: a.Name, Dir: filepath.Join(u.dir, "private", "arms", arm, a.Name)}
		if c.Mode == skillstd.ModeLoaded {
			spec.Prompt = "/skill:" + a.Name + " " + c.Prompt
		}
	}
	for _, f := range c.Fixtures {
		spec.Fixtures = append(spec.Fixtures, Fixture{Rel: f, Src: filepath.Join(inputs, filepath.FromSlash(f))})
	}
	if c.Expect.Outcome != nil {
		spec.Graders = c.Expect.Outcome.CodeGraders
	}
	return spec
}

// writeRecord persists one finished trial; a runner error is an invalid
// trial, never retried.
func writeRecord(j trialJob, out TrialOutput, runErr error, w io.Writer) error {
	u, t := j.unit, j.trial
	c, _ := u.plan.caseByID(t.Case)
	if runErr != nil {
		out = TrialOutput{Status: StatusInvalid, InvalidReason: "runner-error", Error: runErr.Error()}
	}
	if out.SkillFilesRead == nil {
		out.SkillFilesRead = []string{}
	}
	if out.Trajectory == nil {
		out.Trajectory = []Step{}
	}
	rec := Record{Schema: RecordSchema, Trial: t.ID, Case: c.ID, Mode: c.Mode,
		CaseDigest: u.plan.CaseDigests[c.ID], TrialOutput: out}
	if err := writePrivateJSON(filepath.Join(u.dir, "records", t.ID+".json"), rec); err != nil {
		return fmt.Errorf("skill eval run: %w", err)
	}
	if err := writePrivate(filepath.Join(u.dir, "records", t.ID+".jsonl"), out.Events, 0o600); err != nil {
		return fmt.Errorf("skill eval run: %w", err)
	}
	u.sum.Trials++
	switch out.Status {
	case StatusOK:
	case StatusProviderRefused:
		u.sum.ProviderRefused++
	default:
		u.sum.Invalid++
	}
	progress(w, "%s%s %s %s", u.prefix(), t.ID, c.Mode, out.Status)
	return nil
}

func judgeAll(ctx context.Context, u *runUnit, opts RunOptions, b *budget) error {
	dir := filepath.Join(u.dir, "judgments")
	model := opts.JudgeModel
	if model == "" {
		model = opts.Model
	}
	for _, t := range u.plan.Trials {
		c, _ := u.plan.caseByID(t.Case)
		if c.Expect.Rubric == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if b.exceeded {
			return nil // the budget is spent: unjudged trials stay invalid in Score
		}
		path := filepath.Join(dir, t.ID+".json")
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		rec, err := readRecord(u.dir, t.ID)
		if err != nil || rec.Status != StatusOK {
			continue // a missing or invalid trial is not judged; Score reports it
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("skill eval run: %w", err)
		}
		req := evalcore.BlindJudgeRequest(JudgmentSchema, rec.Trial, c.Prompt, *c.Expect.Rubric, u.plan.RubricDigests[c.ID], rec.TrialOutput)
		j := evalcore.Judge(ctx, opts.JudgeRunner, model, opts.Timeout, req)
		if err := writePrivateJSON(path, j); err != nil {
			return fmt.Errorf("skill eval run: %w", err)
		}
		u.sum.Judged++
		if j.Status != StatusOK {
			u.sum.JudgeInvalid++
		}
		if j.Usage != nil {
			u.sum.CostUSD += b.charge(model, *j.Usage)
		}
		progress(opts.Progress, "%s%s judge %s", u.prefix(), t.ID, j.Status)
	}
	return nil
}

// prefix is a suite unit's "<skill> " progress prefix.
func (u *runUnit) prefix() string {
	if u.name == "" {
		return ""
	}
	return u.name + " "
}

func readRecord(planDir, id string) (Record, error) {
	var rec Record
	err := readJSON(filepath.Join(planDir, "records", id+".json"), maxRecordBytes, &rec)
	return rec, err
}

func progress(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}
