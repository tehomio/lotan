// This file executes a benchmark: it materializes every arm's surfaces
// (strip and overlay) into trial specs, runs the counterbalanced N-arm matrix
// on a bounded worker pool, judges rubric tasks blindly, grades every trial
// and decides the run.

package bench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/pricing"
)

// JudgmentSchema is the schema tag of a benchmark trial's judgment.
const JudgmentSchema = "lotan.bench.judgment/v1"

// Run statuses.
const (
	RunComplete       = "complete"
	RunCancelled      = "cancelled"
	RunBudgetExceeded = "budget-exceeded"

	pricesFile = "prices.toml"
)

// Surface layout of a repository, relative to its root. Context files load
// through harness context discovery; skills mount as an explicit --skill
// catalog of skillCatalogDir/<name>/SKILL.md (whose wrappers may read the
// neutral sources under skillSourceDir); personas append
// personaDir/<name>.md to the system prompt.
var (
	contextPaths    = []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", ".agents/docs"}
	skillCatalogDir = ".agents/skills"
	skillSourceDir  = ".lotan/skills"
	personaDir      = ".lotan/personas"
)

// stripPaths are removed from every repo-worktree trial before its arm's
// surfaces are seeded, so an arm sees exactly the surfaces it mounts, at the
// host repository's current revision rather than the pinned fixture's.
func stripPaths() []string {
	return append(slices.Clone(contextPaths), skillCatalogDir, skillSourceDir, personaDir)
}

// ExecOptions configures Execute.
type ExecOptions struct {
	// ApproveModelRun is the operator's explicit approval to spend model
	// calls. Without it Execute refuses and starts nothing.
	ApproveModelRun bool
	// Runner runs the trials (an evalcore.HarnessRunner names the harness).
	Runner evalcore.Runner
	// JudgeRunner grades rubric tasks; nil uses Runner.
	JudgeRunner evalcore.Runner
	// Binding is the model every trial runs (see Bind).
	Binding ModelBinding
	// JudgeModel grades rubric tasks; empty uses Manifest.DefaultJudgeModel,
	// else Binding.Model.
	JudgeModel string
	// RepoRoot is the host repository whose surfaces the arms mount and
	// whose commits repo-worktree tasks check out.
	RepoRoot string
	// Repeats per task and arm; zero uses the manifest's default_repeats.
	Repeats int
	// Parallel is the worker count (clamped to [1, evalcore.MaxParallelWorkers]).
	Parallel int
	// Timeout overrides every task's timeout_s (and bounds each judgment)
	// when positive.
	Timeout time.Duration
	// Prices prices usage; nil loads the embedded table.
	Prices *pricing.PriceTable
	// MaxCostUSD caps total USD spend across the run (0 is uncapped). When
	// positive, the run fails closed: unpriced models or reaching the cap
	// halt unstarted trials and mark the run RunBudgetExceeded.
	MaxCostUSD float64
	// TaskFilter restricts Execute to the named task IDs when non-empty.
	// Unknown task IDs are refused with evalcore.ErrRefused.
	TaskFilter []string
	// RunID names the run; empty generates one.
	RunID string
	// GitSHA is the host repository revision recorded with the run.
	GitSHA string
	// Now stamps the run; nil uses time.Now.
	Now func() time.Time
	// Progress, when set, gets one line per finished trial and judgment.
	Progress io.Writer
}

// trialPlan is one planned trial: its spec and where it belongs.
type trialPlan struct {
	trial        evalcore.Trial
	arm          string
	armHasSkills bool
	task         *Task
	spec         evalcore.TrialSpec
}

// Execute runs matrix m over every task of dataset d and returns the graded,
// decided run, ready for Store.SaveRun. Every arm and task is materialized
// before any trial starts, so a missing persona, overlay or surface refuses
// the run (ErrRefused) with nothing started. Trial order is the
// counterbalanced evalcore.AssignMatrixTrials schedule; trials carry opaque
// IDs and no arm name. Trials of a cancelled context are recorded missing and
// the run's status is RunCancelled.
func Execute(ctx context.Context, d *Dataset, m Matrix, opts ExecOptions) (Run, error) {
	if !opts.ApproveModelRun {
		return Run{}, evalcore.Refusef("run calls a model; pass --approve-model-run once the operator approves")
	}
	if opts.Runner == nil {
		return Run{}, evalcore.Refusef("no runner")
	}
	if err := m.Validate(); err != nil {
		return Run{}, evalcore.Refusef("%v", err)
	}
	if len(d.Tasks) == 0 {
		return Run{}, evalcore.Refusef("dataset %s has no tasks", d.Manifest.DatasetID)
	}
	if opts.Binding.Model == "" {
		return Run{}, evalcore.Refusef("no model is bound")
	}
	if opts.JudgeRunner == nil {
		opts.JudgeRunner = opts.Runner
	}
	if opts.Repeats == 0 {
		opts.Repeats = d.Manifest.DefaultRepeats
	}
	if opts.Repeats < 1 {
		return Run{}, evalcore.Refusef("repeats must be at least 1, got %d", opts.Repeats)
	}
	if opts.MaxCostUSD < 0 || math.IsNaN(opts.MaxCostUSD) || math.IsInf(opts.MaxCostUSD, 0) {
		return Run{}, evalcore.Refusef("--max-cost-usd must be a finite amount >= 0 (0 is uncapped)")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	prices, err := loadBenchPrices(opts)
	if err != nil {
		return Run{}, err
	}
	filtered, err := filterDatasetTasks(d, opts.TaskFilter)
	if err != nil {
		return Run{}, err
	}
	d = filtered
	repo, err := filepath.Abs(opts.RepoRoot)
	if err != nil {
		return Run{}, evalcore.Refusef("repository root %s: %v", opts.RepoRoot, err)
	}
	datasetRoot, err := filepath.Abs(d.Root)
	if err != nil {
		return Run{}, evalcore.Refusef("dataset root %s: %v", d.Root, err)
	}
	created := opts.Now().UTC()
	runID := opts.RunID
	if runID == "" {
		runID = "run-" + created.Format("20060102-150405") + "-" + evalcore.RandHex(3)
	}
	if !idRE.MatchString(runID) {
		return Run{}, evalcore.Refusef("run id %q must match %s", runID, idRE)
	}

	arms := map[string]armSurfaces{}
	for _, a := range m.Arms {
		s, err := materializeArm(repo, a)
		if err != nil {
			return Run{}, err
		}
		arms[a.Name] = s
	}
	plans, err := planTrials(d, datasetRoot, repo, m, arms, opts)
	if err != nil {
		return Run{}, err
	}
	if err := preflightBench(ctx, d, opts); err != nil {
		return Run{}, err
	}

	specs := make([]evalcore.TrialSpec, len(plans))
	for i, p := range plans {
		specs[i] = p.spec
	}
	stopCtx, stopCancel := context.WithCancel(ctx)
	defer stopCancel()
	b := &benchBudget{max: opts.MaxCostUSD, prices: *prices, stop: stopCancel}
	runner := evalcore.Runner(gatedRunner{r: opts.Runner, stop: stopCtx})
	results := evalcore.RunParallel(ctx, runner, specs, opts.Parallel, func(r evalcore.ParallelResult) {
		p := plans[r.Index]
		if !errors.Is(r.Err, errNotStarted) && (ctx.Err() == nil || !errors.Is(r.Err, ctx.Err())) {
			b.charge(opts.Binding.Provider, opts.Binding.Model, r.Output.Usage)
		}
		progress(opts.Progress, "%s %s %s %s", p.trial.ID, p.task.ID, p.arm, resultStatus(r))
	})

	harness := "custom"
	if h, ok := opts.Runner.(evalcore.HarnessRunner); ok {
		harness = h.Name()
	}
	harnessVersion := ""
	if vh, ok := opts.Runner.(evalcore.VersionedHarnessRunner); ok {
		harnessVersion = vh.HarnessVersion()
	}
	jModel := judgeModel(d, opts)
	run := Run{RunRecord: RunRecord{
		RunID: runID, DatasetID: d.Manifest.DatasetID, DatasetVersion: d.Manifest.DatasetVersion,
		MatrixName: m.Name, GitSHA: opts.GitSHA, Harness: harness, HarnessVersion: harnessVersion,
		Model: opts.Binding.Model, Tier: opts.Binding.Tier, Repeats: opts.Repeats, CreatedAt: created, Status: RunComplete,
		ConfigJSON: mustJSON(runConfig{Matrix: m, Binding: opts.Binding, JudgeModel: jModel,
			Repeats: opts.Repeats, Parallel: opts.Parallel, TimeoutS: int(opts.Timeout / time.Second),
			MaxCostUSD: opts.MaxCostUSD, Guardrails: d.Manifest.Guardrails}),
	}}
	for i, r := range results {
		rec, graders, judgment := gradeResult(ctx, plans[i], r, *prices, jModel, b, opts)
		run.Trials = append(run.Trials, rec)
		run.Graders = append(run.Graders, graders...)
		if judgment != nil {
			run.Judgments = append(run.Judgments, *judgment)
		}
		if rec.Status == evalcore.StatusMissing {
			run.Status = RunCancelled
		}
	}
	if b.exceeded {
		run.Status = RunBudgetExceeded
	}
	slices.SortFunc(run.Trials, func(a, b TrialRecord) int { return strings.Compare(a.TrialID, b.TrialID) })

	names := m.ArmNames()
	run.Arms = Summarize(run.Trials, names, opts.Repeats)
	MarkPareto(run.Arms)
	base, head := VerdictArms(names)
	c, err := CompareArms(run.Trials, run.Arms, base, head, d.Manifest.Guardrails)
	if err != nil {
		return Run{}, err
	}
	run.Verdict, run.VerdictReason = c.Verdict, c.Reason
	if b.exceeded && b.reason != "" {
		run.VerdictReason = b.reason
	}
	return run, nil
}

// runConfig is the run's resolved configuration as stored; it holds no key.
type runConfig struct {
	Matrix     Matrix       `json:"matrix"`
	Binding    ModelBinding `json:"binding"`
	JudgeModel string       `json:"judge_model"`
	Repeats    int          `json:"repeats"`
	Parallel   int          `json:"parallel"`
	TimeoutS   int          `json:"timeout_s,omitempty"`
	MaxCostUSD float64      `json:"max_cost_usd,omitempty"`
	Guardrails Guardrails   `json:"guardrails"`
}

func judgeModel(d *Dataset, opts ExecOptions) string {
	if opts.JudgeModel != "" {
		return opts.JudgeModel
	}
	if d != nil && d.Manifest.DefaultJudgeModel != "" {
		return d.Manifest.DefaultJudgeModel
	}
	return opts.Binding.Model
}

func preflightBench(ctx context.Context, d *Dataset, opts ExecOptions) error {
	var tools []string
	seen := map[string]bool{}
	hasRubric := false
	for _, t := range d.Tasks {
		if t.Expect.Rubric != nil {
			hasRubric = true
		}
		if t.Expect.Outcome == nil {
			continue
		}
		for _, g := range t.Expect.Outcome.CodeGraders {
			if len(g.Command) == 0 || g.Command[0] == "" || seen[g.Command[0]] {
				continue
			}
			seen[g.Command[0]] = true
			tools = append(tools, g.Command[0])
		}
	}
	if pr, ok := opts.Runner.(evalcore.PreflightRunner); ok {
		if err := pr.Preflight(ctx, tools); err != nil {
			return err
		}
	}
	if hasRubric && opts.JudgeRunner != opts.Runner {
		if jpr, ok := opts.JudgeRunner.(evalcore.PreflightRunner); ok {
			if err := jpr.Preflight(ctx, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func resultStatus(r evalcore.ParallelResult) string {
	switch {
	case r.Err != nil && (errors.Is(r.Err, errNotStarted) || errors.Is(r.Err, context.Canceled) || errors.Is(r.Err, context.DeadlineExceeded)):
		return evalcore.StatusMissing
	case r.Err != nil:
		return evalcore.StatusInvalid
	}
	return r.Output.Status
}

// loadBenchPrices loads opts.Prices when set, else the embedded table layered
// with ~/.lotan/prices.toml. Under a cost cap an unreadable override refuses
// the run so the cap never prices with an unintended table.
func loadBenchPrices(opts ExecOptions) (*pricing.PriceTable, error) {
	if opts.Prices != nil {
		return opts.Prices, nil
	}
	var paths []string
	if root, err := fspath.PrivateRoot(); err == nil {
		paths = append(paths, filepath.Join(root, pricesFile))
	}
	table, err := pricing.LoadPricesWithOverrides(paths...)
	if err != nil {
		if opts.MaxCostUSD > 0 {
			return nil, evalcore.Refusef("--max-cost-usd needs a usable price table: %v", err)
		}
		if table, err = pricing.LoadPrices(); err != nil {
			return nil, fmt.Errorf("bench: loading prices: %w", err)
		}
	}
	return &table, nil
}

// filterDatasetTasks returns a shallow copy of d restricted to the IDs in
// filter (in dataset order), or d unchanged when filter is empty.
func filterDatasetTasks(d *Dataset, filter []string) (*Dataset, error) {
	if len(filter) == 0 {
		return d, nil
	}
	want := make(map[string]bool, len(filter))
	for _, id := range filter {
		if strings.TrimSpace(id) == "" {
			return nil, evalcore.Refusef("task filter contains an empty task id")
		}
		want[id] = true
	}
	tasks := make([]Task, 0, len(want))
	found := make(map[string]bool, len(want))
	for _, t := range d.Tasks {
		if want[t.ID] {
			tasks = append(tasks, t)
			found[t.ID] = true
		}
	}
	var missing []string
	for id := range want {
		if !found[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, evalcore.Refusef("task filter: unknown task(s): %s", strings.Join(missing, ", "))
	}
	cp := *d
	cp.Tasks = tasks
	return &cp, nil
}

// benchBudget tracks a run's spend against ExecOptions.MaxCostUSD. Its methods
// are called from RunParallel's serialized callback and sequential judging.
type benchBudget struct {
	max      float64
	prices   pricing.PriceTable
	spent    float64
	exceeded bool
	reason   string
	stop     context.CancelFunc
}

func (b *benchBudget) charge(provider, model string, u evalcore.Usage) float64 {
	if b == nil {
		return 0
	}
	components := u.Input + u.Output + u.CacheRead + u.CacheWrite
	if components+u.TotalTokens == 0 && u.CostUSD == 0 {
		return 0
	}
	usd, ok := CostFromUsage(b.prices, provider, model, u)
	if !ok {
		if b.max > 0 && !b.exceeded {
			name := model
			if name == "" {
				name = provider
			}
			b.halt(fmt.Sprintf("no price for model %q: --max-cost-usd cannot be enforced; add it to ~/.lotan/prices.toml", name))
		}
		return 0
	}
	b.spent += usd
	if b.max > 0 && b.spent >= b.max && !b.exceeded {
		b.halt(fmt.Sprintf("spent $%.4f, reaching --max-cost-usd $%.4f", b.spent, b.max))
	}
	return usd
}

func (b *benchBudget) halt(reason string) {
	b.exceeded, b.reason = true, reason
	if b.stop != nil {
		b.stop()
	}
}

// errNotStarted marks a trial the budget stopped before it started.
var errNotStarted = errors.New("not started: the run was stopped")

// gatedRunner starts a trial only while stop is live, so a budget stop cancels
// unstarted work while trials already in flight finish cleanly under ctx.
type gatedRunner struct {
	r    evalcore.Runner
	stop context.Context
}

func (g gatedRunner) Run(ctx context.Context, spec evalcore.TrialSpec) (evalcore.TrialOutput, error) {
	if g.stop.Err() != nil || ctx.Err() != nil {
		return evalcore.TrialOutput{}, errNotStarted
	}
	return g.r.Run(ctx, spec)
}

// armSurfaces is what one arm mounts, resolved against the host repository
// and the arm's overlay.
type armSurfaces struct {
	arm Arm
	// fixtures seed the work directory with context files and skill sources.
	fixtures []evalcore.Fixture
	catalog  []evalcore.SkillDir
	overlay  string
}

// materializeArm resolves an arm's mounted surfaces: the host repository's,
// then the overlay's for the same surfaces (copied later, so they win; an
// overlay skill replaces the host skill of the same name).
func materializeArm(repo string, a Arm) (armSurfaces, error) {
	s := armSurfaces{arm: a}
	roots := []string{repo}
	if a.Overlay != "" {
		o, err := filepath.Abs(a.Overlay)
		if err != nil {
			return s, evalcore.Refusef("arm %s overlay %s: %v", a.Name, a.Overlay, err)
		}
		if st, err := os.Stat(o); err != nil || !st.IsDir() {
			return s, evalcore.Refusef("arm %s overlay %s is not a directory", a.Name, a.Overlay)
		}
		s.overlay = o
		roots = append(roots, o)
	}
	skills := map[string]string{}
	for _, root := range roots {
		var rels []string
		if a.Context {
			rels = append(rels, contextPaths...)
		}
		if a.Skills {
			rels = append(rels, skillSourceDir)
			entries, _ := os.ReadDir(filepath.Join(root, filepath.FromSlash(skillCatalogDir)))
			for _, e := range entries {
				dir := filepath.Join(root, filepath.FromSlash(skillCatalogDir), e.Name())
				if st, err := os.Stat(filepath.Join(dir, "SKILL.md")); err == nil && st.Mode().IsRegular() {
					skills[e.Name()] = dir
				}
			}
		}
		for _, rel := range rels {
			src, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil {
				continue // an absent surface is simply not mounted
			}
			s.fixtures = append(s.fixtures, evalcore.Fixture{Rel: rel, Src: src})
		}
	}
	for _, name := range sortedKeys(skills) {
		s.catalog = append(s.catalog, evalcore.SkillDir{Name: name, Dir: skills[name]})
	}
	return s, nil
}

// personaFile resolves the persona prompt an arm mounts for t: the overlay's
// when it has one, else the host repository's. Empty when the arm mounts no
// persona or the task names none.
func (s armSurfaces) personaFile(repo string, t *Task) (string, error) {
	if !s.arm.Persona || t.Persona == nil {
		return "", nil
	}
	for _, root := range []string{s.overlay, repo} {
		if root == "" {
			continue
		}
		p := filepath.Join(root, filepath.FromSlash(personaDir), t.Persona.Name+".md")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", evalcore.Refusef("task %s: arm %s mounts persona %q but %s/%s.md does not exist", t.ID, s.arm.Name,
		t.Persona.Name, personaDir, t.Persona.Name)
}

// planTrials assigns the blind schedule and builds every trial's spec.
func planTrials(d *Dataset, datasetRoot, repo string, m Matrix, arms map[string]armSurfaces, opts ExecOptions) ([]trialPlan, error) {
	tasks := map[string]*Task{}
	ids := make([]string, 0, len(d.Tasks))
	for i := range d.Tasks {
		t := &d.Tasks[i]
		if tasks[t.ID] != nil {
			return nil, evalcore.Refusef("task %s is declared twice", t.ID)
		}
		tasks[t.ID] = t
		ids = append(ids, t.ID)
	}
	var trials []evalcore.Trial
	var mapping map[string]string
	var err error
	for range 5 {
		if trials, mapping, err = evalcore.AssignMatrixTrials(ids, m.ArmNames(), opts.Repeats); !errors.Is(err, evalcore.ErrTrialIDCollision) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	plans := make([]trialPlan, 0, len(trials))
	for _, tr := range trials {
		t, arm := tasks[tr.Case], arms[mapping[tr.ID]]
		spec, err := trialSpec(tr.ID, t, arm, datasetRoot, repo, opts)
		if err != nil {
			return nil, err
		}
		plans = append(plans, trialPlan{trial: tr, arm: arm.arm.Name, armHasSkills: arm.arm.Skills, task: t, spec: spec})
	}
	return plans, nil
}

// trialSpec builds one trial: the task's starting files (a micro fixture
// directory, or a detached worktree of the pinned ref with every surface
// stripped), then the arm's surfaces, its mount, skill catalog and persona,
// the bound model and the task's code graders (run verbatim in the work
// directory, never with a provider key).
func trialSpec(id string, t *Task, a armSurfaces, datasetRoot, repo string, opts ExecOptions) (evalcore.TrialSpec, error) {
	spec := evalcore.TrialSpec{
		ID: id, Prompt: t.Prompt, Model: opts.Binding.Model, Thinking: opts.Binding.Thinking,
		Timeout: time.Duration(t.TimeoutS) * time.Second, Catalog: a.catalog,
		Mount:            &evalcore.MountSpec{AllowContextDiscovery: a.arm.Context},
		BlockedReadPaths: []string{repo},
	}
	if opts.Timeout > 0 {
		spec.Timeout = opts.Timeout
	}
	switch t.Tier {
	case TierWorktree:
		spec.Worktree = &evalcore.WorktreeFixture{RepoRoot: repo, Ref: t.Fixture.Ref, StripPaths: stripPaths()}
	case TierMicro:
		if t.Fixture.Dir != "" {
			spec.Fixtures = append(spec.Fixtures, evalcore.Fixture{Rel: ".", Src: filepath.Join(datasetRoot, filepath.FromSlash(t.Fixture.Dir))})
		}
	default:
		return spec, evalcore.Refusef("task %s: unknown tier %q", t.ID, t.Tier)
	}
	spec.Fixtures = append(spec.Fixtures, a.fixtures...)
	p, err := a.personaFile(repo, t)
	if err != nil {
		return spec, err
	}
	spec.AppendSystemPromptFile = p
	if o := t.Expect.Outcome; o != nil {
		for _, g := range o.CodeGraders {
			spec.Graders = append(spec.Graders, evalcore.CodeGrader{ID: g.ID, Command: g.Command, TimeoutS: g.TimeoutS})
		}
	}
	return spec, nil
}

// gradeResult turns one runner result into its stored records: it judges a
// valid trial of a rubric task blindly (a judgment that is not ok makes the
// trial invalid), grades it, and prices its usage.
func gradeResult(ctx context.Context, p trialPlan, r evalcore.ParallelResult, prices pricing.PriceTable, jModel string, b *benchBudget, opts ExecOptions) (TrialRecord, []GraderRecord, *JudgmentRecord) {
	out := r.Output
	switch {
	case r.Err != nil && errors.Is(r.Err, errNotStarted):
		reason := "not-started"
		if b != nil && b.exceeded {
			reason = RunBudgetExceeded
		}
		out = evalcore.TrialOutput{Status: evalcore.StatusMissing, InvalidReason: reason, Error: r.Err.Error()}
	case r.Err != nil && resultStatus(r) == evalcore.StatusMissing:
		out = evalcore.TrialOutput{Status: evalcore.StatusMissing, InvalidReason: "not-started", Error: r.Err.Error()}
	case r.Err != nil:
		out = evalcore.TrialOutput{Status: evalcore.StatusInvalid, InvalidReason: "runner-error", Error: r.Err.Error()}
	}
	expect, rubric := evalExpect(p.task.Expect)

	var judgment *evalcore.Judgment
	var jrec *JudgmentRecord
	if rubric != nil && out.Status == evalcore.StatusOK {
		if b != nil && b.exceeded {
			out.Status, out.InvalidReason, out.Error = evalcore.StatusMissing, RunBudgetExceeded, b.reason
		} else {
			digest := evalcore.RubricDigest(*rubric)
			req := evalcore.BlindJudgeRequest(JudgmentSchema, p.trial.ID, p.task.Prompt, *rubric, digest, out)
			timeout := opts.Timeout
			if timeout <= 0 {
				timeout = evalcore.DefaultTimeout
			}
			j := evalcore.Judge(ctx, opts.JudgeRunner, jModel, timeout, req)
			if j.Usage != nil {
				b.charge("", jModel, *j.Usage)
			}
			judgment = &j
			jrec = &JudgmentRecord{TrialID: p.trial.ID, RubricDigest: j.RubricDigest, Status: j.Status,
				Score: finiteOr(j.Score, 0), Passed: j.Pass, CriteriaJSON: mustJSON(j.Criteria), Error: j.Error}
			progress(opts.Progress, "%s judge %s", p.trial.ID, j.Status)
			if j.Status != evalcore.StatusOK {
				out.Status, out.InvalidReason = evalcore.StatusInvalid, "judge-invalid"
			}
		}
	}

	rec := TrialRecord{
		TrialID: p.trial.ID, TaskID: p.task.ID, Surface: p.task.Surface, Arm: p.arm, BlockIdx: p.trial.Pair,
		Status: out.Status, InvalidReason: out.InvalidReason, Error: out.Error, WallMS: out.WallMS, Turns: out.Turns,
		InputTokens: out.Usage.Input, OutputTokens: out.Usage.Output, CacheReadTokens: out.Usage.CacheRead,
		CacheWriteTokens: out.Usage.CacheWrite, TotalTokens: out.Usage.TotalTokens,
		FinalText: out.FinalText, TrajectoryJSON: mustJSON(nonNil(out.Trajectory)), FailuresJSON: "[]",
	}
	if out.Usage.CacheHitRatio != nil {
		rec.CacheHitRatio = finiteOr(*out.Usage.CacheHitRatio, 0)
	}
	if out.Status == evalcore.StatusOK {
		failures := gradeTrialWithSkills(expect, &out, judgment, p.armHasSkills)
		qualityOK, effOK := evalcore.PillarPass(failures)
		rec.Passed = qualityOK
		rec.EfficiencyPassed = effOK
		rec.FailuresJSON = mustJSON(nonNil(failures))
		if usd, ok := CostFromUsage(prices, opts.Binding.Provider, opts.Binding.Model, out.Usage); ok {
			rec.USDCost = &usd
		}
	}
	graders := make([]GraderRecord, 0, len(out.Graders))
	seen := map[string]bool{}
	for _, g := range out.Graders {
		if seen[g.ID] {
			continue
		}
		seen[g.ID] = true
		graders = append(graders, GraderRecord{TrialID: p.trial.ID, GraderID: g.ID, Passed: g.Passed,
			ExitCode: g.ExitCode, TimedOut: g.TimedOut, Output: g.Output})
	}
	return rec, graders, jrec
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func progress(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}
