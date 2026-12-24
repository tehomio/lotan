// The `bench` command family: init, validate, plan, run, report, compare and
// snapshot over the agentic benchmark suite in internal/bench.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	tierladder "github.com/tehomio/lotan/internal/tiers"
)

const (
	benchSubcommand = "bench"

	benchInitAction     = "init"
	benchValidateAction = "validate"
	benchPlanAction     = "plan"
	benchRunAction      = "run"
	benchReportAction   = "report"
	benchCompareAction  = "compare"
	benchSnapshotAction = "snapshot"

	benchInitSchema     = "lotan.bench.init/v1"
	benchValidateSchema = "lotan.bench.validate/v1"
	benchPlanSchema     = "lotan.bench.plan/v1"
	benchRunSchema      = "lotan.bench.run/v1"

	// benchDefaultDataset is the dataset directory every action defaults to,
	// relative to the working directory.
	benchDefaultDataset = ".agents/benchmarks/golden"

	benchVerdictKeep = "keep"
)

// newBenchRunner builds the harness runner `bench run` drives. It is the one
// place the subreaper is switched on: it changes process-wide state, so only
// this entrypoint asks for it (a test swaps the factory for a runner without).
var newBenchRunner = func(pi string, keys map[string]string, hostAgentDir string, unsafeNoSandbox bool) evalcore.Runner {
	return &evalcore.PiRunner{Pi: pi, Keys: keys, HostAgentDir: hostAgentDir, EnableSubreaper: true, UnsafeNoSandbox: unsafeNoSandbox}
}

// runBenchSubcommand dispatches `bench <action>`. Every action but run reads
// and writes files only, resolves dataset paths against the caller's working
// directory and installs no telemetry (see run). run calls a model and so
// refuses (exit 2) without --approve-model-run. Exit 0: clean or a keep
// verdict; 1: invalid dataset or a reject, revise or run-more verdict; 2:
// usage, refusal or operational failure.
func runBenchSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: bench: an action is required\n", config.Program)
		benchUsage(stderr)
		return exitUsage
	}
	action, rest := argv[0], argv[1:]
	switch action {
	case "-h", "--help":
		benchUsage(stdout)
		return exitOK
	case benchInitAction:
		return runBenchInit(rest, opts, stdout, stderr)
	case benchValidateAction:
		return runBenchValidate(rest, opts, stdout, stderr)
	case benchPlanAction:
		return runBenchPlan(rest, opts, stdout, stderr)
	case benchRunAction:
		return runBenchRun(rest, opts, stdout, stderr)
	case benchReportAction:
		return runBenchReport(rest, opts, stdout, stderr)
	case benchCompareAction:
		return runBenchCompare(rest, opts, stdout, stderr)
	case benchSnapshotAction:
		return runBenchSnapshot(rest, opts, stdout, stderr)
	}
	scrubbedPrintf(stderr, "%s: bench: unknown action %q\n", config.Program, action)
	benchUsage(stderr)
	return exitUsage
}

// benchParse parses an action's flags and at most max positionals; min of
// them are required. A false second result means the returned code is final.
func benchParse(f *skillFlags, argv []string, min, max int, stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, benchUsage, stdout, stderr); !ok {
		return code, false
	}
	if f.fs.NArg() < min {
		scrubbedPrintf(stderr, "%s: bench: %d argument(s) required, got %d\n", config.Program, min, f.fs.NArg())
		benchUsage(stderr)
		return exitUsage, false
	}
	return refuseExtras(f.fs, max, benchUsage, stderr)
}

// benchDatasetDir resolves the dataset directory from the positional and
// --dataset spellings (which must agree when both are given). A directory
// that is a repository root holding the default dataset resolves to that
// dataset, so `bench validate <repo-root>` works.
func benchDatasetDir(positional, flag string) (string, error) {
	if positional != "" && flag != "" && filepath.Clean(positional) != filepath.Clean(flag) {
		return "", fmt.Errorf("the dataset path %q contradicts --dataset %q", positional, flag)
	}
	dir := positional
	if dir == "" {
		dir = flag
	}
	if dir == "" {
		dir = benchDefaultDataset
	}
	if benchFileExists(filepath.Join(dir, "bench.toml")) {
		return dir, nil
	}
	if nested := filepath.Join(dir, filepath.FromSlash(benchDefaultDataset)); benchFileExists(filepath.Join(nested, "bench.toml")) {
		return nested, nil
	}
	return dir, nil
}

func benchFileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// benchRepo is the repository root the dataset is checked against; empty when
// none can be discovered.
func benchRepo(opts options) string {
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return ""
	}
	return root
}

// benchValidated loads and validates the dataset at dir. A dataset that
// cannot be loaded or has defects returns its issues (never nil on failure).
func benchValidated(dir, repo string) (*bench.Dataset, []benchIssue) {
	rep, err := bench.Validate(dir, bench.ValidateOptions{RepoRoot: repo})
	if err != nil {
		return nil, []benchIssue{{Reason: err.Error()}}
	}
	var issues []benchIssue
	for _, i := range rep.Issues {
		issues = append(issues, benchIssue{Task: i.Task, File: i.File, Reason: i.Reason})
	}
	if _, err := pricing.LoadPrices(); err != nil {
		issues = append(issues, benchIssue{File: "prices.toml", Reason: err.Error()})
	}
	if len(issues) > 0 {
		return nil, issues
	}
	return rep.Dataset, nil
}

type benchIssue struct {
	Task   string `json:"task,omitempty"`
	File   string `json:"file,omitempty"`
	Reason string `json:"reason"`
}

func (i benchIssue) String() string {
	switch {
	case i.Task != "":
		return fmt.Sprintf("task %s (%s): %s", i.Task, i.File, i.Reason)
	case i.File != "":
		return fmt.Sprintf("%s: %s", i.File, i.Reason)
	}
	return i.Reason
}

// benchInvalid reports a dataset's issues and returns the validation-error exit.
func benchInvalid(dir string, issues []benchIssue, stderr io.Writer) int {
	for _, i := range issues {
		scrubbedPrintf(stderr, "%s: bench: %s: %s\n", config.Program, dir, i)
	}
	return exitTickFailed
}

type benchInitDoc struct {
	Schema string   `json:"schema"`
	Dir    string   `json:"dir"`
	Files  []string `json:"files"`
}

func runBenchInit(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchInitAction)
	force := f.fs.Bool("force", false, "overwrite scaffold files that already exist")
	if code, ok := benchParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	dir := benchDefaultDataset
	if f.fs.NArg() == 1 {
		dir = f.fs.Arg(0)
	}
	res, err := bench.Init(dir, bench.InitOptions{Force: *force})
	if err != nil {
		return admissionError(stderr, err)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "scaffolded %s\n", dir)
	for _, file := range res.Files {
		fmt.Fprintf(&text, "  %s\n", file)
	}
	if !evalEmit(f.json(opts), benchInitDoc{benchInitSchema, dir, res.Files}, text.String(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

type benchValidateDoc struct {
	Schema         string       `json:"schema"`
	Dataset        string       `json:"dataset"`
	DatasetID      string       `json:"dataset_id"`
	DatasetVersion string       `json:"dataset_version"`
	Tasks          int          `json:"tasks"`
	Valid          bool         `json:"valid"`
	Issues         []benchIssue `json:"issues"`
}

func runBenchValidate(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchValidateAction)
	dataset := f.fs.String("dataset", "", "dataset directory (default: "+benchDefaultDataset+")")
	if code, ok := benchParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	dir, err := benchDatasetDir(f.fs.Arg(0), *dataset)
	if err != nil {
		return admissionError(stderr, err)
	}
	if _, err := os.Stat(dir); err != nil {
		return admissionError(stderr, err)
	}
	d, issues := benchValidated(dir, benchRepo(opts))
	doc := benchValidateDoc{Schema: benchValidateSchema, Dataset: dir, Valid: len(issues) == 0, Issues: issues}
	if doc.Issues == nil {
		doc.Issues = []benchIssue{}
	}
	text := ""
	if d != nil {
		doc.DatasetID, doc.DatasetVersion, doc.Tasks = d.Manifest.DatasetID, d.Manifest.DatasetVersion, len(d.Tasks)
		text = fmt.Sprintf("%s %s: %d tasks, valid\n", doc.DatasetID, doc.DatasetVersion, doc.Tasks)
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

// benchRunFlags are the flags plan and run share.
type benchRunFlags struct {
	dataset, matrix, arms, candidate string
	tier, provider, model            string
	repeats                          int
}

func (r *benchRunFlags) register(f *skillFlags) {
	f.fs.StringVar(&r.dataset, "dataset", "", "dataset directory (default: "+benchDefaultDataset+")")
	f.fs.StringVar(&r.matrix, "matrix", "", "matrix: a built-in or bench.toml name, or a matrix .toml file (default: the dataset's default_matrix)")
	f.fs.StringVar(&r.arms, "arms", "", "comma-separated arms to keep, in matrix order")
	f.fs.StringVar(&r.candidate, "candidate", "", "overlay directory applied by an extra candidate arm")
	f.fs.StringVar(&r.tier, "tier", "", "tier-ladder tier that binds the model")
	f.fs.StringVar(&r.provider, "provider", "", "provider the tier binds (default: the ladder's default provider)")
	f.fs.StringVar(&r.model, "model", "", "<provider>/<model> route, overriding the tier binding")
	f.fs.IntVar(&r.repeats, "repeats", 0, "trials per task and arm (default: the dataset's default_repeats)")
}

// resolveMatrix applies --matrix, --candidate and --arms to dataset d.
func (r *benchRunFlags) resolveMatrix(d *bench.Dataset) (bench.Matrix, error) {
	m, err := bench.ResolveMatrix(d, r.matrix)
	if err != nil {
		return m, err
	}
	if r.candidate != "" {
		if m, err = m.WithCandidate(r.candidate); err != nil {
			return m, err
		}
	}
	if r.arms != "" {
		var names []string
		for _, n := range strings.Split(r.arms, ",") {
			names = append(names, strings.TrimSpace(n))
		}
		if m, err = m.Filter(names); err != nil {
			return m, err
		}
	}
	return m, m.Validate()
}

// bind resolves the model; a request naming neither tier nor model binds nothing.
// A tier binds from repo's layered ladder (config.TierLoadOptions): the core,
// the user layers and the checkout's committed layer.
func (r *benchRunFlags) bind(repo string, required bool) (*bench.ModelBinding, error) {
	if r.tier == "" && r.model == "" && !required {
		return nil, nil
	}
	var ladder *tierladder.Ladder
	if r.tier != "" {
		opts, err := config.TierLoadOptions(repo)
		if err != nil {
			return nil, err
		}
		l, err := tierladder.LoadLayered(opts)
		if err != nil {
			return nil, err
		}
		ladder = l
	}
	b, err := bench.Bind(ladder, bench.BindRequest{Tier: r.tier, Provider: r.provider, Model: r.model})
	if err != nil {
		return nil, err
	}
	return &b, nil
}

type benchPlanTask struct {
	ID      string `json:"id"`
	Surface string `json:"surface"`
	Tier    string `json:"tier"`
}

// benchPlanBlock is one matched (task, repeat) block of the schedule preview:
// every arm runs the task once, in the listed order.
type benchPlanBlock struct {
	Task     string   `json:"task"`
	Repeat   int      `json:"repeat"`
	ArmOrder []string `json:"arm_order"`
}

// benchGuardrails is bench.Guardrails with the CLI's snake_case JSON keys.
type benchGuardrails struct {
	MaxUSDDeltaPct   float64 `json:"max_usd_delta_pct"`
	MaxTokenTaxPct   float64 `json:"max_token_tax_pct"`
	MinCacheHitRatio float64 `json:"min_cache_hit_ratio"`
	MinPassPowKDelta float64 `json:"min_pass_pow_k_delta"`
	MaxSignTestP     float64 `json:"max_sign_test_p"`
}

type benchPlanDoc struct {
	Schema         string              `json:"schema"`
	Dataset        string              `json:"dataset"`
	DatasetID      string              `json:"dataset_id"`
	DatasetVersion string              `json:"dataset_version"`
	Matrix         string              `json:"matrix"`
	Arms           []string            `json:"arms"`
	Repeats        int                 `json:"repeats"`
	Tasks          []benchPlanTask     `json:"tasks"`
	Trials         int                 `json:"trials"`
	Blocks         []benchPlanBlock    `json:"blocks"`
	Binding        *bench.ModelBinding `json:"binding"`
	Guardrails     benchGuardrails     `json:"guardrails"`
}

func runBenchPlan(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchPlanAction)
	var rf benchRunFlags
	rf.register(f)
	if code, ok := benchParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	dir, err := benchDatasetDir(f.fs.Arg(0), rf.dataset)
	if err != nil {
		return admissionError(stderr, err)
	}
	repo := benchRepo(opts)
	d, issues := benchValidated(dir, repo)
	if d == nil {
		return benchInvalid(dir, issues, stderr)
	}
	m, err := rf.resolveMatrix(d)
	if err != nil {
		return admissionError(stderr, err)
	}
	repeats := rf.repeats
	if repeats == 0 {
		repeats = d.Manifest.DefaultRepeats
	}
	binding, err := rf.bind(repo, false)
	if err != nil {
		return admissionError(stderr, err)
	}
	ids := make([]string, 0, len(d.Tasks))
	doc := benchPlanDoc{Schema: benchPlanSchema, Dataset: dir, DatasetID: d.Manifest.DatasetID,
		DatasetVersion: d.Manifest.DatasetVersion, Matrix: m.Name, Arms: m.ArmNames(), Repeats: repeats,
		Tasks: []benchPlanTask{}, Blocks: []benchPlanBlock{}, Binding: binding, Guardrails: benchGuardrails(d.Manifest.Guardrails)}
	for _, t := range d.Tasks {
		ids = append(ids, t.ID)
		doc.Tasks = append(doc.Tasks, benchPlanTask{ID: t.ID, Surface: t.Surface, Tier: t.Tier})
	}
	trials, mapping, err := evalcore.AssignMatrixTrials(ids, doc.Arms, repeats)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc.Trials = len(trials)
	// The preview shows one sampled counterbalanced schedule; a run reshuffles.
	blockAt, repeatOf := map[int]int{}, map[string]int{}
	for _, tr := range trials {
		i, seen := blockAt[tr.Pair]
		if !seen {
			i = len(doc.Blocks)
			blockAt[tr.Pair] = i
			doc.Blocks = append(doc.Blocks, benchPlanBlock{Task: tr.Case, Repeat: repeatOf[tr.Case]})
			repeatOf[tr.Case]++
		}
		doc.Blocks[i].ArmOrder = append(doc.Blocks[i].ArmOrder, mapping[tr.ID])
	}
	var text strings.Builder
	fmt.Fprintf(&text, "%s %s: matrix %s, %d arms (%s), %d tasks, %d repeats, %d trials\n", doc.DatasetID,
		doc.DatasetVersion, doc.Matrix, len(doc.Arms), strings.Join(doc.Arms, ", "), len(doc.Tasks), repeats, doc.Trials)
	if binding != nil {
		fmt.Fprintf(&text, "model %s", binding.Model)
		if binding.Tier != "" {
			fmt.Fprintf(&text, " (tier %s)", binding.Tier)
		}
		text.WriteString("\n")
	}
	if !evalEmit(f.json(opts), doc, text.String(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

type benchRunDoc struct {
	Schema        string              `json:"schema"`
	RunID         string              `json:"run_id"`
	DatasetID     string              `json:"dataset_id"`
	Matrix        string              `json:"matrix"`
	Model         string              `json:"model"`
	Status        string              `json:"status"`
	Trials        int                 `json:"trials"`
	Verdict       string              `json:"verdict"`
	VerdictReason string              `json:"verdict_reason"`
	Arms          []bench.SnapshotArm `json:"arms"`
}

func runBenchRun(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchRunAction)
	var rf benchRunFlags
	rf.register(f)
	var (
		approve, unsafeNoSandbox bool
		judgeModel, pi, keyEnv   string
		parallel                 int
		timeout                  time.Duration
		maxCostUSD               float64
	)
	f.fs.BoolVar(&approve, "approve-model-run", false, "the operator approves spending model calls")
	f.fs.StringVar(&judgeModel, "judge-model", "", "the model that judges rubric tasks (default: dataset default_judge_model, else --model)")
	f.fs.StringVar(&pi, "pi", "pi", "the pi executable")
	f.fs.StringVar(&keyEnv, "api-key-env", "", "environment variable holding the provider API key (default: the provider's standard variable, or the local pi login when present)")
	f.fs.IntVar(&parallel, "parallel", 4, "trials run at once (1-8)")
	f.fs.DurationVar(&timeout, "timeout", 0, "per-trial timeout overriding each task's timeout_s")
	f.fs.Float64Var(&maxCostUSD, "max-cost-usd", 0, "fail-closed USD spend cap across the run (0 = uncapped)")
	f.fs.BoolVar(&unsafeNoSandbox, "unsafe-no-sandbox", false, "run trials and code graders without OS sandboxing")
	if code, ok := benchParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	// The approval gate is the first decision: nothing is read or started
	// without it.
	if !approve {
		scrubbedPrintf(stderr, "%s: bench run: run calls a model; pass --approve-model-run once the operator approves\n", config.Program)
		return exitUsage
	}
	dir, err := benchDatasetDir(f.fs.Arg(0), rf.dataset)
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
	m, err := rf.resolveMatrix(d)
	if err != nil {
		return admissionError(stderr, err)
	}
	binding, err := rf.bind(cfg.RepoRoot, true)
	if err != nil {
		return admissionError(stderr, err)
	}
	var hostDir string
	keys, err := bench.APIKeys(binding.Provider, keyEnv, os.Getenv)
	if err != nil {
		if keyEnv != "" {
			return admissionError(stderr, err)
		}
		var ok bool
		hostDir, ok = evalHostLoginWithFlag("bench run", "--api-key-env", approve, nil, stderr)
		if !ok {
			return exitUsage
		}
		if hostDir == "" {
			return admissionError(stderr, err)
		}
		keys = nil
	}
	prices, err := benchPrices(cfg.RepoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	gitSHA, _ := runGit("-C", cfg.RepoRoot, "rev-parse", "HEAD")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run, err := bench.Execute(ctx, d, m, bench.ExecOptions{
		ApproveModelRun: approve, Runner: newBenchRunner(pi, keys, hostDir, unsafeNoSandbox), Binding: *binding, JudgeModel: judgeModel,
		RepoRoot: cfg.RepoRoot, Repeats: rf.repeats, Parallel: parallel, Timeout: timeout,
		Prices: prices, MaxCostUSD: maxCostUSD, GitSHA: strings.TrimSpace(gitSHA), Progress: stderr,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	store, err := bench.Open(cfg.StateDir)
	if err != nil {
		return admissionError(stderr, err)
	}
	defer func() { _ = store.Close() }()
	if err := store.SaveRun(context.Background(), run); err != nil {
		return admissionError(stderr, err)
	}
	snap, err := bench.NewSnapshot(run, run.RunID)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc := benchRunDoc{Schema: benchRunSchema, RunID: run.RunID, DatasetID: run.DatasetID, Matrix: run.MatrixName,
		Model: run.Model, Status: run.Status, Trials: len(run.Trials), Verdict: run.Verdict,
		VerdictReason: run.VerdictReason, Arms: snap.Arms}
	text := fmt.Sprintf("run %s: %d trials, %s; verdict %s: %s\n", run.RunID, len(run.Trials), run.Status, run.Verdict, run.VerdictReason)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	return benchVerdictExit(run.Verdict, run.Status)
}

// benchPrices loads the embedded price table overlaid with ~/.lotan/prices.toml
// and the repository's prices.toml. A malformed override file returns an error
// so typos are not silently ignored during explicit benchmark runs.
func benchPrices(repoRoot string) (*pricing.PriceTable, error) {
	var paths []string
	if layout, err := config.ResolveLayout(repoRoot); err == nil {
		paths = []string{
			filepath.Join(filepath.Dir(layout.UserConfigPath), "prices.toml"),
			filepath.Join(layout.RepoDir, "prices.toml"),
		}
	}
	table, err := pricing.LoadPricesWithOverrides(paths...)
	if err != nil {
		return nil, err
	}
	return &table, nil
}

// benchVerdictExit is 0 for a complete run with a keep verdict and 1 for
// every other outcome.
func benchVerdictExit(verdict, status string) int {
	if verdict == benchVerdictKeep && (status == "" || status == bench.RunComplete) {
		return exitOK
	}
	return exitTickFailed
}

// benchStore opens the state directory's store read-only; a missing store is
// (nil, nil), since a snapshot file can stand in for a run.
func benchStore(opts options) (*bench.Store, error) {
	cfg, err := resolveConfig(opts)
	if err != nil {
		return nil, err
	}
	s, err := bench.OpenReadOnly(cfg.StateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return s, err
}

// benchSnapshotFile reads the committed snapshot id from the dataset's
// snapshots directory, or the snapshot file id names. ok is false when
// neither exists.
func benchSnapshotFile(dataset, id string) (bench.Snapshot, bool, error) {
	candidates := []string{filepath.Join(dataset, "snapshots", id+".json")}
	if strings.HasSuffix(id, ".json") {
		candidates = append(candidates, id)
	}
	for _, p := range candidates {
		file, err := os.Open(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return bench.Snapshot{}, false, err
		}
		s, err := bench.ReadSnapshot(file)
		_ = file.Close()
		return s, err == nil, err
	}
	return bench.Snapshot{}, false, nil
}

// benchResolve finds run-or-snapshot id: a stored run first, then a committed
// snapshot.
func benchResolve(ctx context.Context, store *bench.Store, dataset, id string) (*bench.Run, *bench.Snapshot, error) {
	if store != nil {
		run, err := store.GetRun(ctx, id)
		if err == nil {
			return &run, nil, nil
		}
		if !errors.Is(err, bench.ErrRunNotFound) {
			return nil, nil, err
		}
	}
	snap, ok, err := benchSnapshotFile(dataset, id)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, nil, fmt.Errorf("%s: no stored run or committed snapshot has this id", id)
	}
	return nil, &snap, nil
}

func benchFormat(format string) error {
	switch format {
	case bench.FormatTable, bench.FormatMarkdown, bench.FormatJSON:
		return nil
	}
	return fmt.Errorf("unknown --format %q (want %s or %s)", format, bench.FormatTable, bench.FormatMarkdown)
}

func runBenchReport(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchReportAction)
	runID := f.fs.String("run-id", "", "run or snapshot id (default: the latest stored run)")
	format := f.fs.String("format", bench.FormatTable, "text format: table or md")
	dataset := f.fs.String("dataset", "", "dataset directory holding snapshots/ (default: "+benchDefaultDataset+")")
	if code, ok := benchParse(f, argv, 0, 1, stdout, stderr); !ok {
		return code
	}
	if err := benchFormat(*format); err != nil {
		scrubbedPrintf(stderr, "%s: bench report: %v\n", config.Program, err)
		return exitUsage
	}
	id := *runID
	if f.fs.NArg() == 1 {
		if id != "" && id != f.fs.Arg(0) {
			scrubbedPrintf(stderr, "%s: bench report: the run id %q contradicts --run-id %q\n", config.Program, f.fs.Arg(0), id)
			return exitUsage
		}
		id = f.fs.Arg(0)
	}
	dir, err := benchDatasetDir("", *dataset)
	if err != nil {
		return admissionError(stderr, err)
	}
	ctx := context.Background()
	store, err := benchStore(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	if id == "" {
		if store != nil {
			runs, err := store.ListRuns(ctx)
			if err != nil {
				return admissionError(stderr, err)
			}
			if len(runs) > 0 {
				id = runs[0].RunID
			}
		}
		if id == "" {
			scrubbedPrintf(stderr, "%s: bench report: no benchmark run is stored; pass a run id or snapshot\n", config.Program)
			return exitUsage
		}
	}
	run, snap, err := benchResolve(ctx, store, dir, id)
	if err != nil {
		return admissionError(stderr, err)
	}
	var rep bench.RunReport
	if run != nil {
		rep, err = bench.ReportFromRun(*run)
	} else {
		rep = bench.ReportFromSnapshot(*snap)
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	var text bytes.Buffer
	if !f.json(opts) {
		if err := bench.WriteReport(&text, rep, *format); err != nil {
			return admissionError(stderr, err)
		}
	}
	if !evalEmit(f.json(opts) || *format == bench.FormatJSON, rep, text.String(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

func runBenchCompare(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchCompareAction)
	format := f.fs.String("format", bench.FormatTable, "text format: table or md")
	dataset := f.fs.String("dataset", "", "dataset directory holding snapshots/ and the guardrails (default: "+benchDefaultDataset+")")
	allowVersionMismatch := f.fs.Bool("allow-version-mismatch", false, "compare snapshots or runs of different dataset versions with a warning")
	if code, ok := benchParse(f, argv, 2, 2, stdout, stderr); !ok {
		return code
	}
	if err := benchFormat(*format); err != nil {
		scrubbedPrintf(stderr, "%s: bench compare: %v\n", config.Program, err)
		return exitUsage
	}
	dir, err := benchDatasetDir("", *dataset)
	if err != nil {
		return admissionError(stderr, err)
	}
	ctx := context.Background()
	store, err := benchStore(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	var snaps [2]bench.Snapshot
	for i, id := range f.fs.Args() {
		run, snap, err := benchResolve(ctx, store, dir, id)
		if err != nil {
			return admissionError(stderr, err)
		}
		if run != nil {
			s, err := bench.NewSnapshot(*run, run.RunID)
			if err != nil {
				return admissionError(stderr, err)
			}
			snap = &s
		}
		snaps[i] = *snap
	}
	guardrails := bench.DefaultGuardrails()
	if d, err := bench.Load(dir); err == nil {
		guardrails = d.Manifest.Guardrails
	}
	res, err := bench.CompareWithOptions(snaps[0], snaps[1], bench.CompareOptions{
		Guardrails:           guardrails,
		AllowVersionMismatch: *allowVersionMismatch,
	})
	if err != nil {
		return admissionError(stderr, err)
	}
	if res.Warning != "" {
		scrubbedPrintf(stderr, "%s: bench compare: warning: %s\n", config.Program, res.Warning)
	}
	var text bytes.Buffer
	if !f.json(opts) {
		if err := bench.WriteCompare(&text, res, *format); err != nil {
			return admissionError(stderr, err)
		}
	}
	if !evalEmit(f.json(opts) || *format == bench.FormatJSON, res, text.String(), stdout, stderr) {
		return exitError
	}
	return benchVerdictExit(res.Verdict, "")
}

func runBenchSnapshot(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(benchSnapshotAction)
	out := f.fs.String("out", "", "directory to write the snapshot into (default: <dataset>/snapshots)")
	name := f.fs.String("name", "", "snapshot id and file stem (default: the run id)")
	dataset := f.fs.String("dataset", "", "dataset directory (default: "+benchDefaultDataset+")")
	force := f.fs.Bool("force", false, "overwrite an existing snapshot file")
	if code, ok := benchParse(f, argv, 1, 1, stdout, stderr); !ok {
		return code
	}
	runID := f.fs.Arg(0)
	id := *name
	if id == "" {
		id = runID
	}
	dir, err := benchDatasetDir("", *dataset)
	if err != nil {
		return admissionError(stderr, err)
	}
	outDir := *out
	if outDir == "" {
		outDir = filepath.Join(dir, "snapshots")
	}
	store, err := benchStore(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if store == nil {
		scrubbedPrintf(stderr, "%s: bench snapshot: no benchmark run is stored\n", config.Program)
		return exitUsage
	}
	defer func() { _ = store.Close() }()
	run, err := store.GetRun(context.Background(), runID)
	if err != nil {
		return admissionError(stderr, err)
	}
	snap, err := bench.NewSnapshot(run, id)
	if err != nil {
		return admissionError(stderr, err)
	}
	var doc bytes.Buffer
	if err := bench.WriteSnapshot(&doc, snap); err != nil {
		return admissionError(stderr, err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return admissionError(stderr, err)
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if *force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	path := filepath.Join(outDir, id+".json")
	file, err := os.OpenFile(path, flags, 0o644)
	if errors.Is(err, os.ErrExist) {
		scrubbedPrintf(stderr, "%s: bench snapshot: %s already exists (use --force to overwrite)\n", config.Program, path)
		return exitUsage
	}
	if err != nil {
		return admissionError(stderr, err)
	}
	_, werr := file.Write(doc.Bytes())
	if err := errors.Join(werr, file.Close()); err != nil {
		return admissionError(stderr, err)
	}
	if f.json(opts) {
		// The document is the snapshot itself, schema lotan.bench.snapshot/v1.
		scrubbedPrintf(stdout, "%s", doc.String())
		return exitOK
	}
	scrubbedPrintf(stdout, "wrote %s\n", path)
	return exitOK
}

func benchUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s bench init [<dir>] [--force] [--json]
       %[1]s bench validate [<path>] [--dataset <dir>] [--json]
       %[1]s bench plan [<path>] [--dataset <dir>] [--matrix <name|file.toml>] [--arms a,b] [--candidate <dir>]
                        [--tier <t>] [--provider <p>] [--model <p/m>] [--repeats N] [--json]
       %[1]s bench run [<path>] --approve-model-run [--dataset <dir>] [--matrix <name|file.toml>] [--arms a,b]
                       [--candidate <dir>] [--tier <t>] [--provider <p>] [--model <p/m>] [--judge-model <m>]
                       [--repeats N] [--parallel N] [--timeout <dur>] [--max-cost-usd USD] [--api-key-env <VAR>]
                       [--pi <path>] [--unsafe-no-sandbox] [--json]
       %[1]s bench report [<run-id>] [--run-id <id>] [--format table|md] [--dataset <dir>] [--json]
       %[1]s bench compare <base> <head> [--format table|md] [--dataset <dir>] [--allow-version-mismatch] [--json]
       %[1]s bench snapshot <run-id> [--out <dir>] [--name <id>] [--dataset <dir>] [--force] [--json]

Scaffold, validate, plan, run, report, compare and snapshot an agentic benchmark
dataset (default %[2]s). <path> is a dataset directory or a
repository root holding the default dataset. report and compare take a stored
run id or a committed snapshot id (or snapshot file); runs are stored in
<state_dir>/bench.sqlite. --json is accepted before the subcommand
(%[1]s --json bench ...) and after the action.
Only run calls a model, and only with --approve-model-run.
Exit 0: clean or a keep verdict; 1: invalid dataset, or a reject, revise or
run-more verdict; 2: usage, refusal or operational failure.
`, config.Program, benchDefaultDataset)
	_, _ = io.WriteString(w, text)
}
