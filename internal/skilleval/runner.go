package skilleval

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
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

// RunOptions configures Run.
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
	// Progress, when set, gets one line per trial and judgment.
	Progress io.Writer
}

// RunSummary counts what Run did. Invalid > 0 is exit 1 for the CLI.
type RunSummary struct {
	Trials       int `json:"trials"`
	Invalid      int `json:"invalid"`
	Judged       int `json:"judged"`
	JudgeInvalid int `json:"judge_invalid"`
}

// Run executes every trial of the plan once, then judges every rubric case.
// It refuses (ErrRefused) without approval, on a malformed or tampered plan
// and when records already exist: a plan is run once.
func Run(ctx context.Context, planDir string, opts RunOptions) (RunSummary, error) {
	var sum RunSummary
	if !opts.ApproveModelRun {
		return sum, refusef("run calls a model; pass --approve-model-run once the operator approves")
	}
	if opts.Runner == nil {
		return sum, refusef("no runner")
	}
	if opts.JudgeRunner == nil {
		opts.JudgeRunner = opts.Runner
	}
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Timeout < 0 {
		return sum, refusef("--timeout must be positive")
	}
	plan, mapping, err := loadForRun(planDir)
	if err != nil {
		return sum, err
	}
	records := filepath.Join(planDir, "records")
	if opts.JudgeOnly {
		if info, err := os.Lstat(records); err != nil || !info.IsDir() {
			return sum, refusef("%s: --judge-only needs the records of a run", planDir)
		}
	} else {
		if _, err := os.Lstat(records); err == nil {
			return sum, refusef("%s already exists; trials run once, prepare a new plan to rerun", records)
		}
		if err := mkdirPrivate(records); err != nil {
			return sum, fmt.Errorf("skill eval run: %w", err)
		}
		if err := runTrials(ctx, planDir, plan, mapping, opts, &sum); err != nil {
			return sum, err
		}
	}
	return sum, judgeAll(ctx, planDir, plan, opts, &sum)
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

func runTrials(ctx context.Context, planDir string, plan *Plan, mapping *Mapping, opts RunOptions, sum *RunSummary) error {
	var catalog []SkillDir
	for _, c := range mapping.Catalog {
		catalog = append(catalog, SkillDir{Name: c.Name, Dir: filepath.Join(planDir, "private", "catalog", c.Name)})
	}
	inputs := filepath.Join(planDir, "inputs")
	for _, t := range plan.Trials {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, _ := plan.caseByID(t.Case)
		arm := mapping.Trials[t.ID]
		spec := TrialSpec{ID: t.ID, Prompt: c.Prompt, Catalog: catalog, GraderRoot: inputs,
			Model: opts.Model, Timeout: opts.Timeout}
		if a := mapping.Arms[arm]; a.Skill {
			spec.Skill = &SkillDir{Name: a.Name, Dir: filepath.Join(planDir, "private", "arms", arm, a.Name)}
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
		out, err := opts.Runner.Run(ctx, spec)
		if err != nil {
			out = TrialOutput{Status: StatusInvalid, InvalidReason: "runner-error", Error: err.Error()}
		}
		if out.SkillFilesRead == nil {
			out.SkillFilesRead = []string{}
		}
		if out.Trajectory == nil {
			out.Trajectory = []Step{}
		}
		rec := Record{Schema: RecordSchema, Trial: t.ID, Case: c.ID, Mode: c.Mode,
			CaseDigest: plan.CaseDigests[c.ID], TrialOutput: out}
		if err := writePrivateJSON(filepath.Join(planDir, "records", t.ID+".json"), rec); err != nil {
			return fmt.Errorf("skill eval run: %w", err)
		}
		if err := writePrivate(filepath.Join(planDir, "records", t.ID+".jsonl"), out.Events, 0o600); err != nil {
			return fmt.Errorf("skill eval run: %w", err)
		}
		sum.Trials++
		if out.Status != StatusOK {
			sum.Invalid++
		}
		progress(opts.Progress, "%s %s %s", t.ID, c.Mode, out.Status)
	}
	return nil
}

func judgeAll(ctx context.Context, planDir string, plan *Plan, opts RunOptions, sum *RunSummary) error {
	dir := filepath.Join(planDir, "judgments")
	model := opts.JudgeModel
	if model == "" {
		model = opts.Model
	}
	for _, t := range plan.Trials {
		c, _ := plan.caseByID(t.Case)
		if c.Expect.Rubric == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(dir, t.ID+".json")
		if _, err := os.Lstat(path); err == nil {
			continue
		}
		rec, err := readRecord(planDir, t.ID)
		if err != nil || rec.Status != StatusOK {
			continue // a missing or invalid trial is not judged; Score reports it
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("skill eval run: %w", err)
		}
		req := evalcore.BlindJudgeRequest(JudgmentSchema, rec.Trial, c.Prompt, *c.Expect.Rubric, plan.RubricDigests[c.ID], rec.TrialOutput)
		j := evalcore.Judge(ctx, opts.JudgeRunner, model, opts.Timeout, req)
		if err := writePrivateJSON(path, j); err != nil {
			return fmt.Errorf("skill eval run: %w", err)
		}
		sum.Judged++
		if j.Status != StatusOK {
			sum.JudgeInvalid++
		}
		progress(opts.Progress, "%s judge %s", t.ID, j.Status)
	}
	return nil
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
