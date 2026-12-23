// The `lotan release golden` command family: validate, scaffold, run, and
// graduate over the two-tier Golden Bug-Bead Regression Suite in
// internal/releasegolden.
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
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/releasegolden"
	tierladder "github.com/tehomio/lotan/internal/tiers"
)

const (
	releaseGoldenValidateAction = "validate"
	releaseGoldenScaffoldAction = "scaffold"
	releaseGoldenRunAction      = "run"
	releaseGoldenGraduateAction = "graduate"

	releaseGoldenValidateSchema = "lotan.release.golden.validate/v1"
	releaseGoldenScaffoldSchema = "lotan.release.golden.scaffold/v1"
	releaseGoldenGraduateSchema = "lotan.release.golden.graduate/v1"
)

func runReleaseGolden(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: release golden: an action is required\n", config.Program)
		releaseGoldenUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		releaseGoldenUsage(stdout)
		return exitOK
	case releaseGoldenValidateAction:
		return runReleaseGoldenValidate(rest, opts, stdout, stderr)
	case releaseGoldenScaffoldAction:
		return runReleaseGoldenScaffold(rest, opts, stdout, stderr)
	case releaseGoldenRunAction:
		return runReleaseGoldenRun(rest, opts, stdout, stderr)
	case releaseGoldenGraduateAction:
		return runReleaseGoldenGraduate(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: release golden: unknown action %q\n", config.Program, action)
	releaseGoldenUsage(stderr)
	return exitUsage
}

func goldenParse(f *skillFlags, argv []string, min, max int, stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, releaseGoldenUsage, stdout, stderr); !ok {
		return code, false
	}
	if f.fs.NArg() < min {
		scrubbedPrintf(stderr, "%s: release golden: %d argument(s) required, got %d\n", config.Program, min, f.fs.NArg())
		releaseGoldenUsage(stderr)
		return exitUsage, false
	}
	return refuseExtras(f.fs, max, releaseGoldenUsage, stderr)
}

func goldenDatasetDir(positional, flag string, opts options) (string, error) {
	if positional != "" && flag != "" && filepath.Clean(positional) != filepath.Clean(flag) {
		return "", fmt.Errorf("the dataset path %q contradicts --dataset %q", positional, flag)
	}
	dir := positional
	if dir == "" {
		dir = flag
	}
	if dir == "" {
		repoRoot := benchRepo(opts)
		pipeline, err := resolveReleasePipelineConfig(repoRoot)
		if err != nil {
			return "", err
		}
		dir = resolveGoldenDatasetDir(repoRoot, "", pipeline)
	}
	if benchFileExists(filepath.Join(dir, "bench.toml")) {
		return dir, nil
	}
	if nested := filepath.Join(dir, filepath.FromSlash(releaseDefaultGoldenDataset)); benchFileExists(filepath.Join(nested, "bench.toml")) {
		return nested, nil
	}
	return dir, nil
}

type releaseGoldenValidateDoc struct {
	Schema         string       `json:"schema"`
	Dataset        string       `json:"dataset"`
	DatasetID      string       `json:"dataset_id"`
	DatasetVersion string       `json:"dataset_version"`
	Kind           string       `json:"kind,omitempty"`
	Tasks          int          `json:"tasks"`
	ActiveTierA    int          `json:"active_tier_a"`
	ActiveTierB    int          `json:"active_tier_b"`
	Graduated      int          `json:"graduated"`
	Valid          bool         `json:"valid"`
	Issues         []benchIssue `json:"issues"`
}

func runReleaseGoldenValidate(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags("release golden " + releaseGoldenValidateAction)
	dataset := f.fs.String("dataset", "", "dataset directory (default: "+releaseDefaultGoldenDataset+")")
	if code, ok := goldenParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	dir, err := goldenDatasetDir(f.fs.Arg(0), *dataset, opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if _, err := os.Stat(dir); err != nil {
		return admissionError(stderr, err)
	}
	d, issues := benchValidated(dir, benchRepo(opts))
	doc := releaseGoldenValidateDoc{
		Schema:  releaseGoldenValidateSchema,
		Dataset: dir,
		Valid:   len(issues) == 0,
		Issues:  issues,
	}
	if doc.Issues == nil {
		doc.Issues = []benchIssue{}
	}
	text := ""
	if d != nil {
		doc.DatasetID = d.Manifest.DatasetID
		doc.DatasetVersion = d.Manifest.DatasetVersion
		doc.Kind = d.Manifest.Kind
		doc.Tasks = len(d.Tasks)
		for _, t := range d.Tasks {
			if t.Regression == nil {
				continue
			}
			if t.Regression.Status == bench.RegressionStatusGraduated {
				doc.Graduated++
				continue
			}
			switch t.Regression.RegressionTier {
			case bench.RegressionTierDeterministic:
				doc.ActiveTierA++
			case bench.RegressionTierAgentic:
				doc.ActiveTierB++
			}
		}
		text = fmt.Sprintf("%s %s: %d tasks (tierA=%d tierB=%d graduated=%d), valid\n",
			doc.DatasetID, doc.DatasetVersion, doc.Tasks, doc.ActiveTierA, doc.ActiveTierB, doc.Graduated)
	} else {
		var b strings.Builder
		for _, i := range issues {
			fmt.Fprintf(&b, "%s\n", i)
		}
		fmt.Fprintf(&b, "%s: %d issue(s)\n", dir, len(issues))
		text = b.String()
	}
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	if !doc.Valid {
		return exitTickFailed
	}
	return exitOK
}

type releaseGoldenScaffoldDoc struct {
	Schema   string   `json:"schema"`
	Dataset  string   `json:"dataset"`
	TaskID   string   `json:"task_id"`
	TaskFile string   `json:"task_file"`
	Files    []string `json:"files"`
}

func runReleaseGoldenScaffold(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags("release golden " + releaseGoldenScaffoldAction)
	var (
		dataset, bead, commit, escaped, tier, title, components string
		risk                                                    int
		force                                                   bool
	)
	f.fs.StringVar(&dataset, "dataset", "", "dataset directory (default: "+releaseDefaultGoldenDataset+")")
	f.fs.StringVar(&bead, "bead", "", "confirmed bug bead id (required)")
	f.fs.StringVar(&commit, "commit", "", "40-hex pre-fix commit SHA (required for agentic tier)")
	f.fs.StringVar(&escaped, "escaped", "", "version in which the bug escaped (required)")
	f.fs.StringVar(&tier, "tier", bench.RegressionTierDeterministic, "regression tier: deterministic or agentic")
	f.fs.StringVar(&title, "title", "", "regression summary title (required)")
	f.fs.StringVar(&components, "components", "", "comma-separated subsystem component tags")
	f.fs.IntVar(&risk, "risk", 0, "risk weight 1..10 (default 5)")
	f.fs.BoolVar(&force, "force", false, "overwrite an existing task file")
	if code, ok := goldenParse(f, argv, 0, 0, stdout, stderr); !ok {
		return code
	}
	dir, err := goldenDatasetDir("", dataset, opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	var compList []string
	if strings.TrimSpace(components) != "" {
		for _, c := range strings.Split(components, ",") {
			if trimmed := strings.TrimSpace(c); trimmed != "" {
				compList = append(compList, trimmed)
			}
		}
	}
	res, err := releasegolden.ScaffoldTask(releasegolden.ScaffoldOptions{
		DatasetRoot:    dir,
		BeadID:         bead,
		CommitSHA:      commit,
		EscapedVersion: escaped,
		Tier:           tier,
		Title:          title,
		Components:     compList,
		RiskWeight:     risk,
		RepoRoot:       benchRepo(opts),
		Force:          force,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := releaseGoldenScaffoldDoc{
		Schema:   releaseGoldenScaffoldSchema,
		Dataset:  dir,
		TaskID:   res.TaskID,
		TaskFile: res.TaskFile,
		Files:    res.Files,
	}
	text := fmt.Sprintf("scaffolded %s (%s)\n", res.TaskID, res.TaskFile)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

type goldenTierBParams struct {
	approve         bool
	model           string
	modelTier       string
	provider        string
	overlay         string
	pi              string
	keyEnv          string
	changedFiles    []string
	maxTasks        int
	maxCostUSD      float64
	repeats         int
	parallel        int
	timeout         time.Duration
	unsafeNoSandbox bool
	gitSHA          string
}

func runReleaseGoldenRun(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags("release golden " + releaseGoldenRunAction)
	var (
		dataset, tier                                string
		rcBin, rcServerBin, rcVersion, rcSHA         string
		model, modelTier, provider, overlay, pi, key string
		changedFiles                                 []string
		maxTasks, repeats, parallel                  int
		maxCostUSD                                   float64
		timeout                                      time.Duration
		approve, unsafeNoSandbox                     bool
	)
	f.fs.StringVar(&dataset, "dataset", "", "dataset directory (default: "+releaseDefaultGoldenDataset+")")
	f.fs.StringVar(&tier, "tier", bench.RegressionTierDeterministic, "regression tier: deterministic or agentic")
	f.fs.StringVar(&rcBin, "rc-bin", "", "path to RC lotan binary (Tier A: LOTAN_RC_BIN)")
	f.fs.StringVar(&rcServerBin, "rc-server-bin", "", "path to RC lotan-server binary (Tier A: LOTAN_RC_SERVER_BIN)")
	f.fs.StringVar(&rcVersion, "rc-version", "", "RC version string (Tier A: LOTAN_RC_VERSION)")
	f.fs.StringVar(&rcSHA, "rc-sha", "", "RC commit SHA (Tier A: LOTAN_RC_SHA)")
	f.fs.DurationVar(&timeout, "timeout", 0, "wall-clock timeout (Tier A cap <=5m; Tier B per-trial override)")
	f.fs.BoolVar(&approve, "approve-model-run", false, "operator approves spending model calls (required for --tier agentic)")
	f.fs.IntVar(&maxTasks, "max-tasks", releasegolden.DefaultTierBMaxTasks, "Tier B task slice cap (0 = all active tasks)")
	f.fs.Float64Var(&maxCostUSD, "max-cost-usd", 0, "Tier B fail-closed USD spend cap (default $5.00)")
	f.fs.StringSliceVar(&changedFiles, "changed-file", nil, "changed file path for Tier B component-match slicing (repeatable)")
	f.fs.StringVar(&model, "model", "", "<provider>/<model> route for Tier B")
	f.fs.StringVar(&modelTier, "model-tier", "", "tier-ladder tier for Tier B")
	f.fs.StringVar(&provider, "provider", "", "provider for --model-tier")
	f.fs.StringVar(&overlay, "overlay", "", "optional candidate surface overlay directory for Tier B")
	f.fs.IntVar(&repeats, "repeats", releasegolden.DefaultTierBRepeats, "Tier B repeats per task")
	f.fs.IntVar(&parallel, "parallel", 4, "Tier B trials run at once (1-8)")
	f.fs.StringVar(&key, "api-key-env", "", "environment variable holding the provider API key")
	f.fs.StringVar(&pi, "pi", "pi", "the pi executable")
	f.fs.BoolVar(&unsafeNoSandbox, "unsafe-no-sandbox", false, "run Tier B trials without OS sandboxing")
	if code, ok := goldenParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}

	switch tier {
	case bench.RegressionTierDeterministic:
		return runReleaseGoldenTierA(f, opts, dataset, rcBin, rcServerBin, rcVersion, rcSHA, timeout, stdout, stderr)
	case bench.RegressionTierAgentic:
		// Approval gate is the first decision: refuse before reading dataset or starting anything.
		if !approve {
			scrubbedPrintf(stderr, "%s: release golden run: tier agentic calls a model; pass --approve-model-run once the operator approves\n", config.Program)
			return exitUsage
		}
		dir, err := goldenDatasetDir(f.fs.Arg(0), dataset, opts)
		if err != nil {
			return admissionError(stderr, err)
		}
		cfg, err := resolveConfig(opts)
		if err != nil {
			return admissionError(stderr, err)
		}
		d, issues := benchValidated(dir, cfg.RepoRoot)
		if d == nil {
			return benchInvalid(dir, issues, stderr)
		}
		pipeline, err := resolveReleasePipelineConfig(cfg.RepoRoot)
		if err != nil {
			return admissionError(stderr, err)
		}
		effModel := model
		if effModel == "" && modelTier == "" {
			effModel = cfg.ReleasePipeline.GoldenModel
		}
		effMaxTasks := maxTasks
		if !f.fs.Changed("max-tasks") && pipeline.TierBMaxTasks.Value > 0 {
			effMaxTasks = pipeline.TierBMaxTasks.Value
		}
		effMaxCost := maxCostUSD
		if effMaxCost == 0 {
			if cfg.ReleasePipeline.GoldenMaxCostUSD > 0 {
				effMaxCost = cfg.ReleasePipeline.GoldenMaxCostUSD
			} else if pipeline.TierBMaxCostUSD.Value > 0 {
				effMaxCost = pipeline.TierBMaxCostUSD.Value
			}
		}
		gitSHA, _ := runGit("-C", cfg.RepoRoot, "rev-parse", "HEAD")
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		rep, code, ok := executeGoldenTierB(ctx, d, cfg, goldenTierBParams{
			approve:         approve,
			model:           effModel,
			modelTier:       modelTier,
			provider:        provider,
			overlay:         overlay,
			pi:              pi,
			keyEnv:          key,
			changedFiles:    changedFiles,
			maxTasks:        effMaxTasks,
			maxCostUSD:      effMaxCost,
			repeats:         repeats,
			parallel:        parallel,
			timeout:         timeout,
			unsafeNoSandbox: unsafeNoSandbox,
			gitSHA:          strings.TrimSpace(gitSHA),
		}, stderr)
		if !ok {
			return code
		}
		text := fmt.Sprintf("golden tier %s (%s): %s (%d/%d passed, $%.4f, %dms)\n",
			rep.Tier, rep.DatasetID, rep.Status, rep.Passed, rep.TasksTotal, rep.CostUSD, rep.WallMS)
		if !evalEmit(f.json(opts), rep, text, stdout, stderr) {
			return exitError
		}
		if rep.Status != releasegolden.RunStatusPassed && rep.Status != releasegolden.RunStatusSkipped {
			return exitTickFailed
		}
		return exitOK
	default:
		scrubbedPrintf(stderr, "%s: release golden run: --tier %q must be deterministic or agentic\n", config.Program, tier)
		return exitUsage
	}
}

func runReleaseGoldenTierA(
	f *skillFlags, opts options, dataset, rcBin, rcServerBin, rcVersion, rcSHA string,
	timeout time.Duration, stdout, stderr io.Writer,
) int {
	dir, err := goldenDatasetDir(f.fs.Arg(0), dataset, opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	repoRoot := benchRepo(opts)
	d, issues := benchValidated(dir, repoRoot)
	if d == nil {
		return benchInvalid(dir, issues, stderr)
	}
	pipeline, err := resolveReleasePipelineConfig(repoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	if timeout == 0 && pipeline.TierATimeoutMinutes.Value > 0 {
		timeout = time.Duration(pipeline.TierATimeoutMinutes.Value) * time.Minute
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := releasegolden.RunTierA(ctx, d, releasegolden.TierAOptions{
		RepoRoot:    repoRoot,
		RCBin:       rcBin,
		RCServerBin: rcServerBin,
		RCVersion:   rcVersion,
		RCSHA:       rcSHA,
		Timeout:     timeout,
		Progress:    stderr,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	text := fmt.Sprintf("golden tier %s (%s): %s (%d/%d passed, %dms)\n",
		rep.Tier, rep.DatasetID, rep.Status, rep.Passed, rep.TasksTotal, rep.WallMS)
	if !evalEmit(f.json(opts), rep, text, stdout, stderr) {
		return exitError
	}
	if rep.Status != releasegolden.RunStatusPassed {
		return exitTickFailed
	}
	return exitOK
}

func executeGoldenTierB(
	ctx context.Context, d *bench.Dataset, cfg config.Config, p goldenTierBParams, stderr io.Writer,
) (releasegolden.RunReport, int, bool) {
	var ladder *tierladder.Ladder
	if p.modelTier != "" {
		l, err := tierladder.Load(cfg.RepoRoot)
		if err != nil {
			return releasegolden.RunReport{}, admissionError(stderr, err), false
		}
		ladder = l
	}
	binding, err := bench.Bind(ladder, bench.BindRequest{Tier: p.modelTier, Provider: p.provider, Model: p.model})
	if err != nil {
		return releasegolden.RunReport{}, admissionError(stderr, err), false
	}
	var hostDir string
	keys, err := bench.APIKeys(binding.Provider, p.keyEnv, os.Getenv)
	if err != nil {
		if p.keyEnv != "" {
			return releasegolden.RunReport{}, admissionError(stderr, err), false
		}
		var ok bool
		hostDir, ok = evalHostLoginWithFlag("release golden run", "--api-key-env", p.approve, nil, stderr)
		if !ok {
			return releasegolden.RunReport{}, exitUsage, false
		}
		if hostDir == "" {
			return releasegolden.RunReport{}, admissionError(stderr, err), false
		}
		keys = nil
	}
	prices, err := benchPrices(cfg.RepoRoot)
	if err != nil {
		return releasegolden.RunReport{}, admissionError(stderr, err), false
	}
	store, err := bench.Open(cfg.StateDir)
	if err != nil {
		return releasegolden.RunReport{}, admissionError(stderr, err), false
	}
	defer func() { _ = store.Close() }()

	rep, err := releasegolden.RunTierB(ctx, d, releasegolden.TierBOptions{
		ApproveModelRun: p.approve,
		Runner:          newBenchRunner(p.pi, keys, hostDir, p.unsafeNoSandbox),
		Binding:         binding,
		RepoRoot:        cfg.RepoRoot,
		Overlay:         p.overlay,
		ChangedFiles:    p.changedFiles,
		MaxTasks:        p.maxTasks,
		MaxCostUSD:      p.maxCostUSD,
		Repeats:         p.repeats,
		Parallel:        p.parallel,
		Timeout:         p.timeout,
		Prices:          prices,
		Store:           store,
		GitSHA:          p.gitSHA,
		Progress:        stderr,
	})
	if err != nil {
		return releasegolden.RunReport{}, admissionError(stderr, err), false
	}
	return rep, exitOK, true
}

type releaseGoldenGraduateDoc struct {
	Schema        string `json:"schema"`
	Dataset       string `json:"dataset"`
	TaskID        string `json:"task_id"`
	TaskFile      string `json:"task_file"`
	Status        string `json:"status"`
	GraduatedTest string `json:"graduated_test"`
}

func runReleaseGoldenGraduate(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags("release golden " + releaseGoldenGraduateAction)
	var dataset, taskID, testSym string
	f.fs.StringVar(&dataset, "dataset", "", "dataset directory (default: "+releaseDefaultGoldenDataset+")")
	f.fs.StringVar(&taskID, "task", "", "regression task id to graduate (required)")
	f.fs.StringVar(&testSym, "test", "", "permanent unit or integration test symbol (required)")
	if code, ok := goldenParse(f, argv, 0, 0, stdout, stderr); !ok {
		return code
	}
	dir, err := goldenDatasetDir("", dataset, opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	res, err := releasegolden.GraduateTask(releasegolden.GraduateOptions{
		DatasetRoot:   dir,
		TaskID:        taskID,
		GraduatedTest: testSym,
		RepoRoot:      benchRepo(opts),
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := releaseGoldenGraduateDoc{
		Schema:        releaseGoldenGraduateSchema,
		Dataset:       dir,
		TaskID:        res.TaskID,
		TaskFile:      res.TaskFile,
		Status:        res.Status,
		GraduatedTest: res.GraduatedTest,
	}
	text := fmt.Sprintf("graduated %s -> %s\n", res.TaskID, res.GraduatedTest)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

func releaseGoldenUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s release golden validate [<path>] [--dataset <dir>] [--json]
       %[1]s release golden scaffold --bead <id> [--commit <sha40>] --escaped <ver>
                                     --tier deterministic|agentic --title <text>
                                     [--components a,b] [--risk N] [--dataset <dir>] [--force] [--json]
       %[1]s release golden run [<path>] --tier deterministic [--dataset <dir>]
                                [--rc-bin <path>] [--rc-server-bin <path>] [--rc-version <ver>]
                                [--rc-sha <sha>] [--timeout <dur>] [--json]
       %[1]s release golden run [<path>] --tier agentic --approve-model-run [--dataset <dir>]
                                [--max-tasks N] [--max-cost-usd USD] [--changed-file <path>]
                                [--model <p/m>] [--model-tier <t>] [--provider <p>] [--overlay <dir>]
                                [--repeats N] [--parallel N] [--timeout <dur>] [--api-key-env <VAR>]
                                [--pi <path>] [--unsafe-no-sandbox] [--json]
       %[1]s release golden graduate --task <id> --test <symbol> [--dataset <dir>] [--json]
`, config.Program)
	_, _ = io.WriteString(w, text)
}
