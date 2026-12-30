// The `skill eval` actions: prepare, run, waive, score and calibrate.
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
	"os/user"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/skilleval"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	evalPrepareAction   = "prepare"
	evalRunAction       = "run"
	evalWaiveAction     = "waive"
	evalScoreAction     = "score"
	evalCalibrateAction = "calibrate"

	evalRunnerPi = "pi"
)

// newTrialRunner builds the runner `skill eval run` drives. It is the one
// place the subreaper is switched on: it changes process-wide state, so only
// this entrypoint asks for it (a test swaps the factory for a runner without).
var newTrialRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) skilleval.Runner {
	return &skilleval.PiRunner{Pi: pi, Keys: keys, HostAgentDir: hostAgentDir, EnableSubreaper: true, UnsafeNoSandbox: unsafeNoSandbox}
}

// evalEvidenceStore resolves the default skill eval evidence store for a
// directory (with the working directory as a git fallback when cwdFallback).
// TestMain swaps it so no test writes to the host repository's git dir or
// the real $HOME.
var evalEvidenceStore = func(dir string, cwdFallback bool) string {
	cwd := ""
	if cwdFallback {
		cwd, _ = os.Getwd()
	}
	return resolveEvalEvidenceStore(dir, cwd, fspath.PrivateRoot)
}

// resolveEvalEvidenceStore is <git-common-dir>/lotan/eval-evidence of the
// repository holding dir, else of the one holding cwd (when set), else
// <private root>/eval-evidence; "" when none resolves.
func resolveEvalEvidenceStore(dir, cwd string, privateRoot func() (string, error)) string {
	for _, d := range []string{dir, cwd} {
		if d == "" {
			continue
		}
		if store, ok := skilleval.GitEvidenceStore(d); ok {
			return store
		}
	}
	if root, err := privateRoot(); err == nil && root != "" {
		return filepath.Join(root, "eval-evidence")
	}
	return ""
}

// evalHostLogin decides whether an approved run borrows the local Pi login.
// Without an approved run or with --key-env the login is not read at all.
// It returns the host agent dir to seed from ("" when none), and ok=false
// when an unusable login means the run must not start.
func evalHostLogin(scope string, approve bool, keyEnv []string, stderr io.Writer) (string, bool) {
	return evalHostLoginWithFlag(scope, "--key-env", approve, keyEnv, stderr)
}

func evalHostLoginWithFlag(scope, flagName string, approve bool, keyEnv []string, stderr io.Writer) (string, bool) {
	if !approve || len(keyEnv) > 0 {
		return "", true
	}
	home, _ := os.UserHomeDir()
	dir := evalcore.HostPiAgentDir(os.Getenv, home)
	if dir == "" {
		return "", true
	}
	present, err := evalcore.HostPiLogin(dir)
	if err != nil {
		scrubbedPrintf(stderr, "%s: %s: %v; fix it or pass %s\n", config.Program, scope, err, flagName)
		return "", false
	}
	if !present {
		return "", true
	}
	scrubbedPrintf(stderr, "%s: %s: no %s; trials use the local pi login in %s\n", config.Program, scope, flagName, dir)
	return dir, true
}

func runSkillEval(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: skill eval: an action is required\n", config.Program)
		skillUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		skillUsage(stdout)
		return exitOK
	case evalPrepareAction:
		return runEvalPrepare(rest, opts, stdout, stderr)
	case evalRunAction:
		return runEvalRun(rest, opts, stdout, stderr)
	case evalWaiveAction:
		return runEvalWaive(rest, opts, stdout, stderr)
	case evalScoreAction:
		return runEvalScore(rest, opts, stdout, stderr)
	case evalCalibrateAction:
		return runEvalCalibrate(rest, opts, stdout, stderr)
	case evalBudgetAction:
		return runEvalBudget(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: skill eval: unknown action %q\n", config.Program, action)
	skillUsage(stderr)
	return exitUsage
}

// requiredFlag names a string flag evalParse insists on.
type requiredFlag struct {
	name  string
	value *string
}

// evalParse parses an eval action's flags, which take no positional, and
// requires each named flag to be set. A false second result means the
// returned code is final.
func evalParse(f *skillFlags, argv []string, required []requiredFlag, stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, skillUsage, stdout, stderr); !ok {
		return code, false
	}
	if code, ok := refuseExtras(f.fs, 0, skillUsage, stderr); !ok {
		return code, false
	}
	for _, r := range required {
		if *r.value == "" {
			scrubbedPrintf(stderr, "%s: the following arguments are required: --%s\n", config.Program, r.name)
			skillUsage(stderr)
			return exitUsage, false
		}
	}
	return exitOK, true
}

// evalEmit prints an eval result as text or as the CLI's JSON document.
func evalEmit(asJSON bool, payload any, text string, stdout, stderr io.Writer) bool {
	if !asJSON {
		scrubbedPrintf(stdout, "%s", text)
		return true
	}
	doc, err := encodeJSONDocument(payload)
	if err != nil {
		admissionError(stderr, err)
		return false
	}
	scrubbedPrintf(stdout, "%s\n", doc)
	return true
}

func runEvalPrepare(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalPrepareAction)
	var (
		o     skilleval.PrepareOptions
		suite skilleval.SuiteOptions
	)
	f.fs.StringVar(&o.Skill, "skill", "", "the candidate skill: a package directory, a .md file or an owned skill")
	f.fs.StringVar(&o.Baseline, "baseline", "", "a baseline skill, for an A/B plan (default: ablation against no skill)")
	f.fs.StringVar(&o.Cases, "cases", "", "an evals.json file (default: the candidate's evals/evals.json)")
	f.fs.StringVar(&o.Catalog, "catalog", "", "a directory of sibling skills every arm also carries")
	f.fs.StringVar(&o.Out, "out", "", "the plan directory to create (default: .lotan/eval-runs/<skill|suite>-<ts>-<rand>)")
	f.fs.IntVar(&o.Repeats, "repeats", 1, "trials per case and arm")
	f.fs.BoolVar(&suite.All, "all", false, "corpus mode: every owned skill and workflow under --root")
	f.fs.StringArrayVar(&suite.Filters, "filter", nil, "corpus mode: owned skill names matching this glob; repeatable, narrows --all and --affected")
	f.fs.StringVar(&suite.Affected, "affected", "", "corpus mode: the blast radius of the changes since this git ref")
	f.fs.StringVar(&suite.Root, "root", ".", "corpus mode: the source root holding .lotan/{skills,workflows}")
	f.fs.BoolVar(&suite.NoReuse, "no-reuse", false, "corpus mode: force a full run; reuse no earlier passing result")
	f.fs.StringArrayVar(&suite.ReuseFrom, "reuse-from", nil, "corpus mode: an earlier suite directory to reuse passing results from; repeatable (default: every .lotan/eval-runs/*/ suite)")
	if code, ok := evalParse(f, argv, nil, stdout, stderr); !ok {
		return code
	}
	corpus := suite.All || f.fs.Changed("filter") || f.fs.Changed("affected")
	switch {
	case !corpus && (suite.NoReuse || len(suite.ReuseFrom) > 0):
		return evalUsage(stderr, "--no-reuse and --reuse-from apply to corpus mode (--all, --filter or --affected)")
	case suite.NoReuse && len(suite.ReuseFrom) > 0:
		return evalUsage(stderr, "--no-reuse and --reuse-from contradict; pass one")
	case corpus && o.Skill != "":
		return evalUsage(stderr, "--skill cannot be combined with --all, --filter or --affected")
	case corpus && (o.Baseline != "" || o.Cases != ""):
		return evalUsage(stderr, "--baseline and --cases apply to a single --skill, not to corpus mode")
	case !corpus && f.fs.Changed("root"):
		return evalUsage(stderr, "--root applies to corpus mode (--all, --filter or --affected)")
	case !corpus && o.Skill == "":
		return evalUsage(stderr, "the following arguments are required: --skill (or --all, --filter or --affected)")
	}
	if corpus {
		suite.Catalog, suite.Out, suite.Repeats = o.Catalog, o.Out, o.Repeats
		if !suite.NoReuse {
			root := suite.Root
			if root == "" {
				root = "."
			}
			suite.EvidenceStore = evalEvidenceStore(root, false)
		}
		res, err := skilleval.PrepareSuite(suite)
		if err != nil {
			return admissionError(stderr, err)
		}
		text := fmt.Sprintf("suite %s (%s): %d skills, %d cases, %d trials\n", res.Dir, res.Mode, len(res.Skills), res.TotalCases, res.TotalTrials)
		if len(res.Skills) == 0 {
			text = fmt.Sprintf("suite %s (%s): 0 skills: no owned skill differs from %s (or %s)\n", res.Dir, res.Mode, res.AffectedRef, skilleval.MainRef)
		}
		reused := 0
		for _, e := range res.Skills {
			if e.ReuseCandidate != nil {
				reused++
			}
		}
		if reused > 0 {
			text += fmt.Sprintf("%d skills staged for reuse of an earlier passing result\n", reused)
		}
		if len(res.ExcludedIdenticalToMain) > 0 {
			text += fmt.Sprintf("excluded, identical to %s: %s\n", skilleval.MainRef, strings.Join(res.ExcludedIdenticalToMain, ", "))
		}
		if !evalEmit(f.json(opts), res, text, stdout, stderr) {
			return exitError
		}
		return exitOK
	}
	res, err := skilleval.Prepare(o)
	if err != nil {
		return admissionError(stderr, err)
	}
	text := fmt.Sprintf("%s plan %s: %d cases, %d trials\n", res.Kind, res.Dir, res.Cases, res.Trials)
	if !evalEmit(f.json(opts), res, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

// evalUsage reports a refused eval command line and returns exit 2.
func evalUsage(stderr io.Writer, msg string) int {
	scrubbedPrintf(stderr, "%s: skill eval: %s\n", config.Program, msg)
	skillUsage(stderr)
	return exitUsage
}

func runEvalRun(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalRunAction)
	var (
		plan, model, judgeModel string
		runner, pi, beadID      string
		approve, judgeOnly      bool
		unsafeNoSandbox         bool
		keyEnv                  []string
		timeout                 time.Duration
		parallel                int
		maxCost                 float64
	)
	f.fs.StringVar(&plan, "plan", "", "the plan or suite directory")
	f.fs.BoolVar(&approve, "approve-model-run", false, "the operator approves spending model calls")
	f.fs.StringVar(&runner, "runner", evalRunnerPi, "the trial runner (only pi)")
	f.fs.StringVar(&pi, "pi", "pi", "the pi executable")
	f.fs.StringVar(&model, "model", "", "the model the trials run")
	f.fs.StringVar(&judgeModel, "judge-model", "", "the model that judges rubric cases (default: --model)")
	f.fs.StringArrayVar(&keyEnv, "key-env", nil, "an environment variable holding a provider key, passed to pi and masked in records; repeatable; without it trials use the local pi login when one exists")
	f.fs.DurationVar(&timeout, "timeout", skilleval.DefaultTimeout, "per-trial timeout")
	f.fs.BoolVar(&judgeOnly, "judge-only", false, "judge the records of an earlier run instead of running trials")
	f.fs.IntVar(&parallel, "parallel", 1, fmt.Sprintf("trials run at once (1..%d)", skilleval.MaxParallel))
	f.fs.Float64Var(&maxCost, "max-cost-usd", 0, "refuse before starting if the estimated cost exceeds this cap, and stop starting trials and judgments once spend reaches it (0: uncapped)")
	f.fs.StringVar(&beadID, "bead", "", "bead id for epic eval budget tracking and enforcement (default: $LOTAN_RUN)")
	f.fs.BoolVar(&unsafeNoSandbox, "unsafe-no-sandbox", false, "run trials and code graders without OS sandboxing")
	if code, ok := evalParse(f, argv, []requiredFlag{{"plan", &plan}}, stdout, stderr); !ok {
		return code
	}
	if err := skilleval.RequireApproval(approve); err != nil {
		return admissionError(stderr, err)
	}
	beadID = strings.TrimSpace(beadID)
	if beadID == "" {
		beadID = strings.TrimSpace(worker.DefaultRunID())
	}
	if beadID != "" {
		if !beads.ValidID(beadID) {
			return evalUsage(stderr, fmt.Sprintf("run: invalid --bead %q", beadID))
		}
		if err := validateRunID(beadID, externalRun); err != nil {
			return evalUsage(stderr, fmt.Sprintf("run: invalid --bead %q: %v", beadID, err))
		}
	}
	if parallel < 1 || parallel > skilleval.MaxParallel {
		return evalUsage(stderr, fmt.Sprintf("run: --parallel must be between 1 and %d", skilleval.MaxParallel))
	}
	if runner != evalRunnerPi {
		scrubbedPrintf(stderr, "%s: skill eval run: unsupported --runner %q (only %q)\n", config.Program, runner, evalRunnerPi)
		return exitUsage
	}
	keys := map[string]string{}
	for _, name := range keyEnv {
		value := os.Getenv(name)
		if value == "" {
			scrubbedPrintf(stderr, "%s: skill eval run: --key-env %s is not set\n", config.Program, name)
			return exitUsage
		}
		keys[name] = value
	}
	isSuite, err := skilleval.IsSuite(plan)
	if err != nil {
		return admissionError(stderr, err)
	}
	hostDir, ok := evalHostLogin("skill eval run", approve, keyEnv, stderr)
	if !ok {
		return exitUsage
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ro := skilleval.RunOptions{
		ApproveModelRun: approve, Runner: newTrialRunner(pi, keys, hostDir, unsafeNoSandbox), Model: model, JudgeModel: judgeModel,
		Timeout: timeout, JudgeOnly: judgeOnly, Parallel: parallel, MaxCostUSD: maxCost, Progress: stderr,
		RunnerVersion: evalRunnerVersion(), UnsafeNoSandbox: unsafeNoSandbox, Credentials: evalCredentials(keyEnv, hostDir),
		EvidenceStore: evalEvidenceStore(plan, true),
	}
	var (
		gate       *epicBudgetGate
		actualCost float64
	)
	if beadID != "" {
		gate = newEpicBudgetGate(ctx, opts, beadID, plan, maxCost, stderr)
		ro.BeforeSpend = gate.beforeSpend
		defer func() {
			gate.settle(actualCost, stderr)
		}()
	}
	if isSuite {
		sum, err := skilleval.RunSuite(ctx, plan, ro)
		actualCost = sum.CostUSD
		if err != nil {
			return admissionError(stderr, err)
		}
		sum.BudgetReason = gate.formatBudgetReason(sum.BudgetExceeded, sum.BudgetReason)
		gate.settle(actualCost, stderr)
		eb := gate.summary(stderr)
		payload := struct {
			skilleval.SuiteRunSummary
			EpicBudget *epicBudgetSummary `json:"epic_budget,omitempty"`
		}{SuiteRunSummary: sum, EpicBudget: eb}
		if !evalEmit(f.json(opts), payload, appendEpicBudgetText(sum.Text(), eb), stdout, stderr) {
			return exitError
		}
		if sum.Failed() {
			return exitLintFindings
		}
		return exitOK
	}
	sum, err := skilleval.Run(ctx, plan, ro)
	actualCost = sum.CostUSD
	if err != nil {
		return admissionError(stderr, err)
	}
	sum.BudgetReason = gate.formatBudgetReason(sum.BudgetExceeded, sum.BudgetReason)
	gate.settle(actualCost, stderr)
	eb := gate.summary(stderr)
	payload := struct {
		skilleval.RunSummary
		EpicBudget *epicBudgetSummary `json:"epic_budget,omitempty"`
	}{RunSummary: sum, EpicBudget: eb}
	if !evalEmit(f.json(opts), payload, appendEpicBudgetText(sum.Text(), eb), stdout, stderr) {
		return exitError
	}
	if sum.Failed() {
		return exitLintFindings
	}
	return exitOK
}

func appendEpicBudgetText(text string, eb *epicBudgetSummary) string {
	if eb == nil {
		return text
	}
	return text + fmt.Sprintf("epic budget %s: spent $%.4f / $%.4f (remaining $%.4f)\n",
		eb.Epic, eb.SpentUSD, eb.BudgetUSD, eb.RemainingUSD)
}

// evalRunnerVersion is the eval runner's identity for skill eval reuse:
// the stamped build version, else dev+<vcs.revision> of a clean build, else
// "" (unknown: go run and dirty builds never reuse).
func evalRunnerVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, modified string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" || modified != "false" {
		return ""
	}
	return "dev+" + rev
}

// evalCredentials names the trials' credential source without any value.
func evalCredentials(keyEnv []string, hostDir string) string {
	switch {
	case len(keyEnv) > 0:
		names := slices.Clone(keyEnv)
		slices.Sort(names)
		return "key-env:" + strings.Join(slices.Compact(names), ",")
	case hostDir != "":
		return "host-login"
	}
	return "none"
}

func runEvalScore(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalScoreAction)
	var plan string
	f.fs.StringVar(&plan, "plan", "", "the plan or suite directory")
	if code, ok := evalParse(f, argv, []requiredFlag{{"plan", &plan}}, stdout, stderr); !ok {
		return code
	}
	isSuite, err := skilleval.IsSuite(plan)
	if err != nil {
		return admissionError(stderr, err)
	}
	if isSuite {
		rep, err := skilleval.ScoreSuite(plan)
		if err != nil {
			return admissionError(stderr, err)
		}
		if !evalEmit(f.json(opts), rep, rep.Text(), stdout, stderr) {
			return exitError
		}
		if !rep.Passed {
			return exitLintFindings
		}
		return exitOK
	}
	rep, err := skilleval.Score(plan)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !evalEmit(f.json(opts), rep, rep.Text(), stdout, stderr) {
		return exitError
	}
	if rep.Invalid > 0 || rep.Missing > 0 || rep.UnwaivedProviderRefused() > 0 {
		return exitLintFindings
	}
	return exitOK
}

func runEvalWaive(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalWaiveAction)
	var plan, trial, caseID, skill, reason, by string
	f.fs.StringVar(&plan, "plan", "", "the plan or suite directory")
	f.fs.StringVar(&trial, "trial", "", "the provider-refused trial id to waive")
	f.fs.StringVar(&caseID, "case", "", "waive all provider-refused trials of this case id")
	f.fs.StringVar(&skill, "skill", "", "suite mode: the skill name (required with --case)")
	f.fs.StringVar(&reason, "reason", "", "human reason for waiving the provider-refused trial(s)")
	f.fs.StringVar(&by, "by", "", "human operator recording the waiver (default: current OS user)")
	if code, ok := evalParse(f, argv, []requiredFlag{{"plan", &plan}, {"reason", &reason}}, stdout, stderr); !ok {
		return code
	}
	if os.Getenv(worker.EnvRun) != "" {
		scrubbedPrintf(stderr, "%s: skill eval waive: refused: $%s is set; only a human operator outside a worker pane may waive a provider-refused trial\n", config.Program, worker.EnvRun)
		return exitUsage
	}
	if strings.TrimSpace(by) == "" {
		by = currentOperatorName()
		if by == "" {
			scrubbedPrintf(stderr, "%s: skill eval waive: cannot determine current OS user; pass --by <name>\n", config.Program)
			return exitUsage
		}
	}
	isSuite, err := skilleval.IsSuite(plan)
	if err != nil {
		return admissionError(stderr, err)
	}
	wo := skilleval.WaiveOptions{
		Trial:  trial,
		Case:   caseID,
		Skill:  skill,
		Reason: reason,
		Actor:  by,
	}
	var res skilleval.WaiveResult
	if isSuite {
		res, err = skilleval.WaiveSuite(plan, wo)
	} else {
		res, err = skilleval.Waive(plan, wo)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	if !evalEmit(f.json(opts), res, res.Text(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

// currentOperatorName returns the current OS username for default --by attribution.
func currentOperatorName() string {
	if u, err := user.Current(); err == nil {
		if name := strings.TrimSpace(u.Username); name != "" {
			return name
		}
	}
	return strings.TrimSpace(os.Getenv("USER"))
}

func runEvalCalibrate(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(evalCalibrateAction)
	var plan, human string
	f.fs.StringVar(&plan, "plan", "", "the plan directory")
	f.fs.StringVar(&human, "human", "", "the human verdicts file")
	if code, ok := evalParse(f, argv, []requiredFlag{{"plan", &plan}, {"human", &human}}, stdout, stderr); !ok {
		return code
	}
	rep, err := skilleval.Calibrate(plan, human)
	if err != nil {
		return admissionError(stderr, err)
	}
	if !evalEmit(f.json(opts), rep, rep.Text(), stdout, stderr) {
		return exitError
	}
	return exitOK
}
