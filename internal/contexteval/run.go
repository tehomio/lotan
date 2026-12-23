package contexteval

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
)

// DefaultTimeout is the per-trial deadline when RunOptions.Timeout is zero.
const DefaultTimeout = evalcore.DefaultTimeout

// RunOptions configures Run.
type RunOptions struct {
	// ApproveModelRun is the operator's explicit approval to spend model
	// calls. Without it Run refuses and starts nothing.
	ApproveModelRun bool
	// Runner runs the trials; the CLI passes an evalcore.PiRunner with
	// EnableSubreaper set.
	Runner evalcore.Runner
	// JudgeRunner grades rubric cases; nil uses Runner.
	JudgeRunner evalcore.Runner
	// Model and Thinking override both arms uniformly.
	Model, Thinking string
	// JudgeModel grades rubric cases; empty uses Model (else Pi's default),
	// never an arm's pinned model.
	JudgeModel string
	Timeout    time.Duration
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
// Each trial appends its arm's session-start context (root AGENTS.md and
// harness entrypoints) to the system prompt and seeds its work directory with
// the arm's other context files and the case fixtures. It refuses (ErrRefused) without approval, on a malformed or
// tampered plan and when records already exist: a plan is run once.
func Run(ctx context.Context, planDir string, opts RunOptions) (RunSummary, error) {
	var sum RunSummary
	planDir, err := filepath.Abs(planDir)
	if err != nil {
		return sum, refusef("%s: %v", planDir, err)
	}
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
	if err := checkRunFlags(opts.Model, opts.Thinking); err != nil {
		return sum, err
	}
	if err := checkRunFlags(opts.JudgeModel, ""); err != nil {
		return sum, err
	}
	plan, err := loadPlan(planDir)
	if err != nil {
		return sum, err
	}
	mapping, err := loadMapping(planDir, plan)
	if err != nil {
		return sum, err
	}
	if err := loadPrivate(planDir, mapping); err != nil {
		return sum, err
	}
	records := filepath.Join(planDir, "records")
	if opts.JudgeOnly {
		if info, err := os.Lstat(records); err != nil || !info.IsDir() {
			return sum, refusef("%s: --judge-only needs the records of a run", planDir)
		}
		if err := preflightPlan(ctx, plan, opts); err != nil {
			return sum, err
		}
	} else {
		if _, err := os.Lstat(records); err == nil {
			return sum, refusef("%s already exists; trials run once, prepare a new plan to rerun", records)
		}
		if err := preflightPlan(ctx, plan, opts); err != nil {
			return sum, err
		}
		if err := evalcore.MkdirPrivate(records); err != nil {
			return sum, fmt.Errorf("context eval run: %w", err)
		}
		if err := runTrials(ctx, planDir, plan, mapping, opts, &sum); err != nil {
			return sum, err
		}
	}
	return sum, judgeAll(ctx, planDir, plan, opts, &sum)
}

func preflightPlan(ctx context.Context, plan *Plan, opts RunOptions) error {
	var tools []string
	seen := map[string]bool{}
	hasRubric := false
	for _, c := range plan.Cases {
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

func runTrials(ctx context.Context, planDir string, plan *Plan, mapping *Mapping, opts RunOptions, sum *RunSummary) error {
	inputs := filepath.Join(planDir, "inputs")
	for _, t := range plan.Trials {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, _ := plan.caseByID(t.Case)
		name := mapping.Trials[t.ID]
		a := mapping.Arms[name]
		spec := evalcore.TrialSpec{ID: t.ID, Prompt: c.Prompt, GraderRoot: inputs,
			Model: a.Model, Thinking: a.Thinking, Timeout: opts.Timeout}
		if opts.Model != "" {
			spec.Model = opts.Model
		}
		if opts.Thinking != "" {
			spec.Thinking = opts.Thinking
		}
		if a.PromptSHA256 != "" {
			spec.AppendSystemPromptFile = armPrompt(planDir, name)
		}
		for _, f := range a.Files {
			if sessionStart(f.Path) {
				continue // loaded through the system prompt, not seeded
			}
			spec.Fixtures = append(spec.Fixtures, evalcore.Fixture{Rel: f.Path, Src: armFile(planDir, name, f.Path)})
		}
		for _, f := range c.Fixtures {
			spec.Fixtures = append(spec.Fixtures, evalcore.Fixture{Rel: f, Src: filepath.Join(inputs, filepath.FromSlash(f))})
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
		if err := evalcore.WritePrivateJSON(filepath.Join(planDir, "records", t.ID+".json"), rec); err != nil {
			return fmt.Errorf("context eval run: %w", err)
		}
		if err := evalcore.WritePrivate(filepath.Join(planDir, "records", t.ID+".jsonl"), out.Events, 0o600); err != nil {
			return fmt.Errorf("context eval run: %w", err)
		}
		sum.Trials++
		if out.Status != StatusOK {
			sum.Invalid++
		}
		progress(opts.Progress, "%s %s %s", t.ID, c.Mode, out.Status)
	}
	return nil
}

// judgeAll grades every valid record of a rubric case. The judge sees only
// the task, the frozen rubric, the trajectory and the final answer
// (evalcore.BlindJudgeRequest): never an arm, context file, model or thinking
// level.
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
			return fmt.Errorf("context eval run: %w", err)
		}
		req := evalcore.BlindJudgeRequest(JudgmentSchema, rec.Trial, c.Prompt, *c.Expect.Rubric,
			plan.RubricDigests[c.ID], rec.TrialOutput)
		j := evalcore.Judge(ctx, opts.JudgeRunner, model, opts.Timeout, req)
		if err := evalcore.WritePrivateJSON(path, j); err != nil {
			return fmt.Errorf("context eval run: %w", err)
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
	err := evalcore.ReadJSON(filepath.Join(planDir, "records", id+".json"), evalcore.MaxRecordBytes, &rec)
	return rec, err
}

func progress(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}
