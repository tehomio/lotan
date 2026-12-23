// The `persona eval` actions: prepare, run, score and calibrate.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/personaeval"
)

// newPersonaTrialRunner builds the runner `persona eval run` drives. It is the
// one place the subreaper is switched on: it changes process-wide state, so
// only this entrypoint asks for it (a test swaps the factory for a runner
// without).
var newPersonaTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) evalcore.Runner {
	return &evalcore.PiRunner{Pi: pi, Keys: keys, HostAgentDir: hostAgentDir, EnableSubreaper: true, UnsafeNoSandbox: unsafeNoSandbox}
}

func runPersonaEval(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: persona eval: an action is required\n", config.Program)
		personaUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		personaUsage(stdout)
		return exitOK
	case evalPrepareAction:
		return runPersonaEvalPrepare(rest, opts, stdout, stderr)
	case evalRunAction:
		return runPersonaEvalRun(rest, opts, stdout, stderr)
	case evalScoreAction:
		return runPersonaEvalScore(rest, opts, stdout, stderr)
	case evalCalibrateAction:
		return runPersonaEvalCalibrate(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: persona eval: unknown action %q\n", config.Program, action)
	personaUsage(stderr)
	return exitUsage
}

// personaEvalParse parses an eval action's flags, which take no positional,
// and requires each named flag to be set. A false second result means the
// returned code is final.
func personaEvalParse(f *skillFlags, argv []string, required []requiredFlag, stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, personaUsage, stdout, stderr); !ok {
		return code, false
	}
	if code, ok := refuseExtras(f.fs, 0, personaUsage, stderr); !ok {
		return code, false
	}
	for _, r := range required {
		if *r.value == "" {
			scrubbedPrintf(stderr, "%s: the following arguments are required: --%s\n", config.Program, r.name)
			personaUsage(stderr)
			return exitUsage, false
		}
	}
	return exitOK, true
}

func runPersonaEvalPrepare(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalPrepareAction)
	var o personaeval.PrepareOptions
	f.fs.StringVar(&o.Persona, "persona", "", "the candidate persona: a path, or a bare name in the enclosing Shachar repository")
	f.fs.StringVar(&o.Baseline, "baseline", "", "a baseline persona, for a prompt A/B (default: ablation against no persona)")
	f.fs.StringVar(&o.Model, "model", "", "pin the candidate arm (and both ablation arms) to this model")
	f.fs.StringVar(&o.Thinking, "thinking", "", "pin the candidate arm (and both ablation arms) to this thinking level")
	f.fs.StringVar(&o.BaselineModel, "baseline-model", "", "the old arm's model, for a tier/model A/B")
	f.fs.StringVar(&o.BaselineThinking, "baseline-thinking", "", "the old arm's thinking level, for a tier/model A/B")
	f.fs.StringVar(&o.Cases, "cases", "", "an evals.json file (default: the candidate's evals/evals.json)")
	f.fs.StringVar(&o.Roster, "roster", "", "a Shachar repository root whose sibling personas delegation cases offer")
	f.fs.StringVar(&o.Out, "out", "", "the plan directory to create (default: .lotan/eval-runs/persona-<name>-<ts>-<rand>)")
	f.fs.IntVar(&o.Repeats, "repeats", 1, "trials per case and arm")
	if code, ok := personaEvalParse(f, argv, []requiredFlag{{"persona", &o.Persona}}, stdout, stderr); !ok {
		return code
	}
	res, err := personaeval.Prepare(o)
	if err != nil {
		return admissionError(stderr, err)
	}
	text := fmt.Sprintf("%s plan %s: %d cases, %d trials\n", res.Kind, res.Dir, res.Cases, res.Trials)
	if !evalEmit(f.json(opts), res, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

func runPersonaEvalRun(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalRunAction)
	var (
		plan, model, thinking, judgeModel string
		runner, pi                        string
		approve, judgeOnly                bool
		unsafeNoSandbox                   bool
		keyEnv                            []string
		timeout                           time.Duration
	)
	f.fs.StringVar(&plan, "plan", "", "the plan directory")
	f.fs.BoolVar(&approve, "approve-model-run", false, "the operator approves spending model calls")
	f.fs.StringVar(&runner, "runner", evalRunnerPi, "the trial runner (only pi)")
	f.fs.StringVar(&pi, "pi", "pi", "the pi executable")
	f.fs.StringVar(&model, "model", "", "override the model of every arm (refused on a tier/model A/B)")
	f.fs.StringVar(&thinking, "thinking", "", "override the thinking level of every arm (refused on a tier/model A/B)")
	f.fs.StringVar(&judgeModel, "judge-model", "", "the model that judges rubric cases (default: --model)")
	f.fs.StringArrayVar(&keyEnv, "key-env", nil, "an environment variable holding a provider key, passed to pi and masked in records; repeatable; without it trials use the local pi login when one exists")
	f.fs.DurationVar(&timeout, "timeout", personaeval.DefaultTimeout, "per-trial timeout")
	f.fs.BoolVar(&judgeOnly, "judge-only", false, "judge the records of an earlier run instead of running trials")
	f.fs.BoolVar(&unsafeNoSandbox, "unsafe-no-sandbox", false, "run trials and code graders without OS sandboxing")
	if code, ok := personaEvalParse(f, argv, []requiredFlag{{"plan", &plan}}, stdout, stderr); !ok {
		return code
	}
	if runner != evalRunnerPi {
		scrubbedPrintf(stderr, "%s: persona eval run: unsupported --runner %q (only %q)\n", config.Program, runner, evalRunnerPi)
		return exitUsage
	}
	keys := map[string]string{}
	for _, name := range keyEnv {
		value := os.Getenv(name)
		if value == "" {
			scrubbedPrintf(stderr, "%s: persona eval run: --key-env %s is not set\n", config.Program, name)
			return exitUsage
		}
		keys[name] = value
	}
	hostDir, ok := evalHostLogin("persona eval run", approve, keyEnv, stderr)
	if !ok {
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sum, err := personaeval.Run(ctx, plan, personaeval.RunOptions{
		ApproveModelRun: approve, Runner: newPersonaTrialRunner(pi, keys, hostDir, unsafeNoSandbox), Model: model, Thinking: thinking,
		JudgeModel: judgeModel, Timeout: timeout, JudgeOnly: judgeOnly, Progress: stderr,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	text := fmt.Sprintf("%d trials, %d invalid, %d judged, %d judge invalid\n", sum.Trials, sum.Invalid, sum.Judged, sum.JudgeInvalid)
	if !evalEmit(f.json(opts), sum, text, stdout, stderr) {
		return exitError
	}
	if sum.Invalid > 0 || sum.JudgeInvalid > 0 {
		return exitLintFindings
	}
	return exitOK
}

func runPersonaEvalScore(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalScoreAction)
	var plan string
	f.fs.StringVar(&plan, "plan", "", "the plan directory")
	if code, ok := personaEvalParse(f, argv, []requiredFlag{{"plan", &plan}}, stdout, stderr); !ok {
		return code
	}
	rep, err := personaeval.Score(plan)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !evalEmit(f.json(opts), rep, rep.Text(), stdout, stderr) {
		return exitError
	}
	if rep.Invalid > 0 || rep.Missing > 0 {
		return exitLintFindings
	}
	return exitOK
}

func runPersonaEvalCalibrate(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalCalibrateAction)
	var plan, human string
	f.fs.StringVar(&plan, "plan", "", "the plan directory")
	f.fs.StringVar(&human, "human", "", "the human verdicts file")
	if code, ok := personaEvalParse(f, argv, []requiredFlag{{"plan", &plan}, {"human", &human}}, stdout, stderr); !ok {
		return code
	}
	rep, err := personaeval.Calibrate(plan, human)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !evalEmit(f.json(opts), rep, rep.Text(), stdout, stderr) {
		return exitError
	}
	return exitOK
}
