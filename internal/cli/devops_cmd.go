package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/term"
)

const (
	devopsSubcommand = "devops"
	devopsRecordVerb = "record"
	devopsCheckVerb  = "check"
	devopsStatusVerb = "status"
	devopsReportVerb = "report"

	// exitDevOpsBreach is the exit code `lotan devops check` returns on an SLO
	// breach, or on open regressions when `--fail-on-regression` is set; usage,
	// config and parse failures exit 2.
	exitDevOpsBreach = 1

	devopsCheckSchema  = "lotan.devops.check/v1"
	devopsStatusSchema = "lotan.devops.status/v1"
	devopsReportSchema = "lotan.devops.report-view/v1"

	devopsPushTimeout = 30 * time.Second
)

// devopsStdin is the input stream for `--input -`; tests override it to feed
// piped test output without replacing os.Stdin.
var devopsStdin io.Reader = os.Stdin

// devopsSQLitePath returns the local standalone DevOps SQLite path for layout.
func devopsSQLitePath(layout config.Layout) string {
	return filepath.Join(layout.RepoDir, "devops.sqlite")
}

// devopsRepoLabel returns a non-empty repository label for standalone DevOps
// records and metrics.
func devopsRepoLabel(repoRoot string) string {
	if base := filepath.Base(repoRoot); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return "repo"
}

// resolveRepoDevOpsSLO resolves the committable [devops] SLO table for
// repoRoot across Core -> Global -> Repo -> HomeLocal. When the checkout has
// no installed core lifecycle.toml (e.g. a lightweight CI checkout), it falls
// back to decoding .agents/lifecycle.toml directly, or returns a disabled
// default when absent.
func resolveRepoDevOpsSLO(repoRoot string) (lifecycleconfig.DevOps, error) {
	opts, err := config.LifecycleOptions(repoRoot)
	if err != nil {
		return lifecycleconfig.DevOps{}, err
	}
	corePath := filepath.Join(opts.CoreRoot, ".lotan", "adapters", "lifecycle.toml")
	if _, statErr := os.Stat(corePath); statErr == nil {
		return lifecycleconfig.ResolveDevOpsLayered(opts)
	}
	if opts.RepoRoot == "" {
		return lifecycleconfig.DevOps{}, nil
	}
	raw, readErr := os.ReadFile(filepath.Join(opts.RepoRoot, lifecycleRepoPath))
	if errors.Is(readErr, os.ErrNotExist) {
		return lifecycleconfig.DevOps{}, nil
	}
	if readErr != nil {
		return lifecycleconfig.DevOps{}, readErr
	}
	return lifecycleconfig.ParseDevOpsFromTOML(raw)
}

// runDevOpsSubcommand dispatches `lotan devops record|check|status|report`.
func runDevOpsSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case devopsRecordVerb:
			return runDevOpsRecord(argv[1:], opts, stdout, stderr)
		case devopsCheckVerb:
			return runDevOpsCheck(argv[1:], opts, stdout, stderr)
		case devopsStatusVerb:
			return runDevOpsStatusOrReport(false, argv[1:], opts, stdout, stderr)
		case devopsReportVerb:
			return runDevOpsStatusOrReport(true, argv[1:], opts, stdout, stderr)
		case "-h", "--help":
			devopsUsage(stdout)
			return exitOK
		}
	}
	const verbs = "record, check, status, report"
	if len(argv) == 0 {
		scrubbedPrintf(stderr, "%s: devops needs a verb (%s)\n", config.Program, verbs)
	} else {
		scrubbedPrintf(stderr, "%s: unknown devops verb %q (want %s)\n", config.Program, argv[0], verbs)
	}
	devopsUsage(stderr)
	return exitUsage
}

func devopsUsage(w io.Writer) {
	lines := []string{
		fmt.Sprintf("usage: %s devops record --format junit|go-test-json|generic [--suite NAME] [--workflow W] [--run-id ID] [--attempt N] [--branch B] [--sha SHA] [--input PATH|-] [--output PATH] [--store] [--push] [--ingest-url URL] [--hub-repo R] [--token-env VAR | --token-file PATH] [--json]", config.Program),
		fmt.Sprintf("       %s devops check [--input REPORT.json|-] [--suite NAME] [--window 7d|14d|30d] [--hub-repo R] [--local] [--fail-on-regression] [--json]", config.Program),
		fmt.Sprintf("       %s devops status [--window 7d|14d|30d] [--hub-repo R] [--local] [--refresh] [--json]", config.Program),
		fmt.Sprintf("       %s devops report [--window 7d|14d|30d] [--hub-repo R] [--local] [--refresh] [--json]", config.Program),
	}
	for _, l := range lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return
		}
	}
}

func parseDevOpsWindow(raw string) (string, time.Duration, error) {
	if raw == "" {
		raw = "7d"
	}
	switch raw {
	case "7d":
		return "7d", 7 * 24 * time.Hour, nil
	case "14d":
		return "14d", 14 * 24 * time.Hour, nil
	case "30d":
		return "30d", 30 * 24 * time.Hour, nil
	default:
		return "", 0, fmt.Errorf("window must be 7d, 14d or 30d (got %q)", raw)
	}
}

func runDevOpsRecord(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		format     string
		suite      string
		workflow   string
		runID      string
		attempt    = 1
		branch     string
		sha        string
		conclusion string
		input      = "-"
		output     string
		storeLocal bool
		push       bool
		ingestURL  string
		hubRepo    string
		tokenEnv   string
		tokenFile  string
		asJSON     = opts.json
	)
	fs := newSubcommandFlags(devopsSubcommand + " " + devopsRecordVerb)
	fs.StringVar(&format, "format", "", "input format: junit, go-test-json or generic (required)")
	fs.StringVar(&suite, "suite", "", "test suite name (required for junit and go-test-json)")
	fs.StringVar(&workflow, "workflow", "", "CI workflow name")
	fs.StringVar(&runID, "run-id", "", "CI run identifier")
	fs.IntVar(&attempt, "attempt", 1, "run attempt number (>= 1)")
	fs.StringVar(&branch, "branch", "", "git branch name")
	fs.StringVar(&sha, "sha", "", "head commit SHA (7..64 hex characters)")
	fs.StringVar(&conclusion, "conclusion", "", "run conclusion (success|failure|cancelled|timed_out|skipped|unknown)")
	fs.StringVar(&input, "input", "-", "input file path, or - for stdin")
	fs.StringVar(&output, "output", "", "write lotan.devops.report/v1 JSON to PATH")
	fs.BoolVar(&storeLocal, "store", false, "persist the report into local devops.sqlite")
	fs.BoolVar(&push, "push", false, "POST the report to the hub ingest endpoint")
	fs.StringVar(&ingestURL, "ingest-url", "", "override the hub ingest URL for --push")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id for --push when using [server]")
	fs.StringVar(&tokenEnv, "token-env", "", "environment variable holding the ingest Bearer token")
	fs.StringVar(&tokenFile, "token-file", "", "file holding the ingest Bearer token")
	fs.BoolVar(&asJSON, "json", opts.json, "print the report JSON to stdout")

	if code, ok := parseNoPositional(fs, argv, devopsUsage, stdout, stderr); !ok {
		return code
	}
	if format == "" {
		scrubbedPrintf(stderr, "%s: devops record: --format is required (junit, go-test-json or generic)\n", config.Program)
		return exitUsage
	}
	if tokenEnv != "" && tokenFile != "" {
		scrubbedPrintf(stderr, "%s: devops record: --token-env and --token-file are mutually exclusive\n", config.Program)
		return exitUsage
	}

	rc, err := openDevOpsInput(input)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
		return exitError
	}
	defer func() { _ = rc.Close() }()

	now := time.Now().UTC()
	var rep devops.Report
	switch format {
	case devops.SourceJUnit, devops.SourceGoTestJSON:
		if strings.TrimSpace(suite) == "" {
			scrubbedPrintf(stderr, "%s: devops record: --suite is required for --format %s\n", config.Program, format)
			return exitUsage
		}
		var (
			cases   []devops.TestCase
			totalMS int64
		)
		if format == devops.SourceJUnit {
			cases, totalMS, err = devops.ParseJUnit(rc)
		} else {
			cases, totalMS, err = devops.ParseGoTestJSON(rc)
		}
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
			return exitError
		}
		hasFail := false
		for i := range cases {
			if cases[i].Suite == "" {
				cases[i].Suite = suite
			}
			if cases[i].Status == devops.StatusFail {
				hasFail = true
			}
		}
		if conclusion == "" {
			if hasFail {
				conclusion = devops.ConclusionFailure
			} else {
				conclusion = devops.ConclusionSuccess
			}
		}
		rep = devops.Report{
			Schema:      devops.ReportSchemaV1,
			RunID:       runID,
			Attempt:     attempt,
			Workflow:    workflow,
			Suite:       suite,
			Branch:      branch,
			HeadSHA:     sha,
			Conclusion:  conclusion,
			StartedAt:   now.Add(-time.Duration(max(0, totalMS)) * time.Millisecond),
			CompletedAt: now,
			DurationMS:  totalMS,
			Source:      format,
			Tests:       cases,
		}
	case devops.SourceGeneric:
		rep, err = devops.ParseGenericJSON(io.LimitReader(rc, devops.MaxIngestBytes+1))
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
			return exitError
		}
		if suite != "" {
			rep.Suite = suite
		}
		if workflow != "" {
			rep.Workflow = workflow
		}
		if runID != "" {
			rep.RunID = runID
		}
		if fs.Changed("attempt") {
			rep.Attempt = attempt
		}
		if branch != "" {
			rep.Branch = branch
		}
		if sha != "" {
			rep.HeadSHA = sha
		}
		if conclusion != "" {
			rep.Conclusion = conclusion
		}
		if rep.CompletedAt.IsZero() {
			rep.CompletedAt = now
		}
	default:
		scrubbedPrintf(stderr, "%s: devops record: unsupported --format %q (want junit, go-test-json or generic)\n", config.Program, format)
		return exitUsage
	}

	if (storeLocal || push) && rep.RunID == "" {
		rep.RunID = fmt.Sprintf("local-%d", now.UnixNano())
	}
	if err := devops.ValidateReport(rep); err != nil {
		scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
		return exitError
	}

	encoded, err := encodeJSONDocument(rep)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
		return exitError
	}
	encoded = append(encoded, '\n')

	if output != "" {
		if err := os.WriteFile(output, encoded, 0o644); err != nil {
			scrubbedPrintf(stderr, "%s: devops record: write %s: %v\n", config.Program, output, err)
			return exitError
		}
	}

	if storeLocal {
		if err := storeLocalDevOpsReport(context.Background(), opts, rep, now); err != nil {
			scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
			return exitError
		}
	}

	if push {
		if err := pushDevOpsReport(context.Background(), opts, stderr, encoded, ingestURL, hubRepo, tokenEnv, tokenFile); err != nil {
			scrubbedPrintf(stderr, "%s: devops record: %v\n", config.Program, err)
			return exitError
		}
	}

	if output == "" || asJSON {
		if _, err := stdout.Write(encoded); err != nil {
			return exitUsage
		}
	}
	return exitOK
}

func openDevOpsInput(path string) (io.ReadCloser, error) {
	if path == "" || path == "-" {
		return io.NopCloser(devopsStdin), nil
	}
	return os.Open(path)
}

func storeLocalDevOpsReport(ctx context.Context, opts options, rep devops.Report, now time.Time) error {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return err
	}
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return err
	}
	if err := fspath.EnsurePrivateDir(layout.RepoDir); err != nil {
		return err
	}
	st, err := hubstore.OpenDevOpsSQLite(ctx, devopsSQLitePath(layout))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return persistDevOpsReport(ctx, st, layout.RepoKey, rep, now)
}

func persistDevOpsReport(ctx context.Context, st hubstore.DevOpsStore, hubRepoID string, rep devops.Report, now time.Time) error {
	completed := rep.CompletedAt
	if completed.IsZero() {
		completed = now
	}
	started := rep.StartedAt
	if started.IsZero() {
		started = completed.Add(-time.Duration(max(0, rep.DurationMS)) * time.Millisecond)
	}
	wf := rep.Workflow
	if wf == "" {
		wf = rep.Suite
	}
	if wf == "" {
		wf = "default"
	}
	if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
		HubRepoID:   hubRepoID,
		RunID:       rep.RunID,
		Attempt:     rep.Attempt,
		Workflow:    wf,
		Branch:      rep.Branch,
		HeadSHA:     rep.HeadSHA,
		Event:       rep.Event,
		Conclusion:  rep.Conclusion,
		Source:      rep.Source,
		StartedAt:   started.UTC(),
		CompletedAt: completed.UTC(),
		DurationMS:  rep.DurationMS,
		QueueMS:     rep.QueueMS,
		CacheHit:    rep.CacheHit,
		IngestedAt:  now.UTC(),
	}); err != nil {
		return fmt.Errorf("store run: %w", err)
	}
	if len(rep.Jobs) > 0 {
		jobs := make([]hubstore.DevOpsJob, 0, len(rep.Jobs))
		for i, j := range rep.Jobs {
			jobID := j.JobID
			if jobID == "" {
				jobID = fmt.Sprintf("job-%d", i+1)
			}
			jobs = append(jobs, hubstore.DevOpsJob{
				HubRepoID:     hubRepoID,
				RunID:         rep.RunID,
				Attempt:       rep.Attempt,
				JobID:         jobID,
				JobName:       j.Name,
				RunnerClass:   j.RunnerClass,
				Conclusion:    j.Conclusion,
				StartedAt:     started.UTC(),
				CompletedAt:   completed.UTC(),
				QueueMS:       j.QueueMS,
				RunMS:         j.RunMS,
				CacheHit:      j.CacheHit,
				SlowestStep:   j.SlowestStep,
				SlowestStepMS: j.SlowestStepMS,
			})
		}
		if err := st.UpsertDevOpsJobs(ctx, jobs); err != nil {
			return fmt.Errorf("store jobs: %w", err)
		}
	}
	if len(rep.Tests) > 0 {
		tests := make([]hubstore.DevOpsTest, 0, len(rep.Tests))
		for _, tc := range rep.Tests {
			suite := tc.Suite
			if suite == "" {
				suite = rep.Suite
			}
			tests = append(tests, hubstore.DevOpsTest{
				HubRepoID:   hubRepoID,
				RunID:       rep.RunID,
				Attempt:     rep.Attempt,
				Suite:       suite,
				TestName:    tc.QualifiedName(),
				PackageName: tc.Package,
				Status:      tc.Status,
				DurationMS:  tc.DurationMS,
				RetryCount:  tc.RetryCount,
				HeadSHA:     rep.HeadSHA,
				RecordedAt:  completed.UTC(),
			})
		}
		if err := st.UpsertDevOpsTests(ctx, tests); err != nil {
			return fmt.Errorf("store tests: %w", err)
		}
	}
	return nil
}

func pushDevOpsReport(ctx context.Context, opts options, stderr io.Writer, body []byte, ingestURL, hubRepo, tokenEnv, tokenFile string) error {
	targetURL := strings.TrimSpace(ingestURL)
	cfgTokenEnv := tokenEnv
	cfgTokenFile := tokenFile

	if targetURL == "" {
		if sc, err := resolveSupervisorScope(opts); err == nil {
			if sc.Config.DevOps.IngestURL != "" {
				targetURL = sc.Config.DevOps.IngestURL
				if cfgTokenEnv == "" && cfgTokenFile == "" {
					cfgTokenEnv = sc.Config.DevOps.IngestTokenEnv
					cfgTokenFile = sc.Config.DevOps.IngestTokenFile
				}
			}
		}
	}
	var token string
	if targetURL == "" && hubRepo != "" {
		client, err := newSupervisorActionClient(stderr)
		if err != nil {
			return fmt.Errorf("push: %w", err)
		}
		targetURL = client.base + "/api/v1/repos/" + url.PathEscape(hubRepo) + "/devops/ingest"
		if cfgTokenEnv == "" && cfgTokenFile == "" && client.token != nil {
			token = client.token()
		}
	}
	if targetURL == "" {
		return errors.New("push requires --ingest-url, [supervisor.devops] ingest_url, or --hub-repo with [server] enabled")
	}
	if !config.IsSafeEndpointURL(targetURL) {
		return errors.New("push URL must be an https URL (or loopback http) with a host and no user info")
	}
	if token == "" {
		var err error
		token, err = readDevOpsPushToken(cfgTokenEnv, cfgTokenFile)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, devopsPushTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("building ingest request failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	httpClient := netutil.NewHTTPClient(devopsPushTimeout, true)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("push failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		var doc struct{ Error, Message string }
		if json.Unmarshal(reply, &doc) == nil && doc.Message != "" {
			return fmt.Errorf("ingest refused (HTTP %d): %s", resp.StatusCode, doc.Message)
		}
		return fmt.Errorf("ingest refused (HTTP %d)", resp.StatusCode)
	}
	return nil
}

func readDevOpsPushToken(tokenEnv, tokenFile string) (string, error) {
	if tokenEnv != "" && tokenFile != "" {
		return "", errors.New("ingest token env and file are mutually exclusive")
	}
	if tokenEnv != "" {
		v := strings.TrimSpace(os.Getenv(tokenEnv))
		if v == "" {
			return "", fmt.Errorf("ingest token environment variable %s is unset or empty", tokenEnv)
		}
		return v, nil
	}
	if tokenFile != "" {
		expanded, ok := fspath.ExpandUser(tokenFile)
		if !ok {
			return "", errors.New("cannot expand home directory for ingest token file")
		}
		raw, err := os.ReadFile(expanded)
		if err != nil {
			return "", fmt.Errorf("read ingest token file: %w", err)
		}
		v := strings.TrimSpace(string(raw))
		if v == "" {
			return "", errors.New("ingest token file is empty")
		}
		return v, nil
	}
	return "", errors.New("push requires a Bearer token (--token-env, --token-file, or [supervisor.devops])")
}

// ---- check ----

type devopsViolationView struct {
	Indicator string `json:"indicator"`
	Test      string `json:"test,omitempty"`
	ValueMS   int64  `json:"value_ms"`
	LimitMS   int64  `json:"limit_ms"`
}

type devopsCheckDocument struct {
	Schema          string                `json:"schema"`
	Enabled         bool                  `json:"enabled"`
	Passed          bool                  `json:"passed"`
	Suite           string                `json:"suite,omitempty"`
	Window          string                `json:"window,omitempty"`
	Violations      []devopsViolationView `json:"violations"`
	SLOs            []devopsSummarySLO    `json:"slos"`
	OpenRegressions int                   `json:"open_regressions"`
}

func runDevOpsCheck(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		input            string
		suite            string
		windowRaw        = "7d"
		hubRepo          string
		localOnly        bool
		failOnRegression bool
		asJSON           = opts.json
	)
	fs := newSubcommandFlags(devopsSubcommand + " " + devopsCheckVerb)
	fs.StringVar(&input, "input", "", "check a single lotan.devops.report/v1 JSON file (or - for stdin)")
	fs.StringVar(&suite, "suite", "", "test suite name to check against [devops.suites.<name>]")
	fs.StringVar(&windowRaw, "window", "7d", "rolling window for store/hub checks (7d, 14d or 30d)")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id to query instead of local store")
	fs.BoolVar(&localOnly, "local", false, "force reading local devops.sqlite")
	fs.BoolVar(&failOnRegression, "fail-on-regression", false, "exit 1 when open regressions exist")
	fs.BoolVar(&asJSON, "json", opts.json, "print the check result as JSON")

	if code, ok := parseNoPositional(fs, argv, devopsUsage, stdout, stderr); !ok {
		return code
	}
	windowName, windowDur, err := parseDevOpsWindow(windowRaw)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
		return exitUsage
	}

	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
		return exitError
	}
	slo, err := resolveRepoDevOpsSLO(repoRoot)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
		return exitError
	}

	doc := devopsCheckDocument{
		Schema:     devopsCheckSchema,
		Enabled:    slo.Enabled.Value,
		Passed:     true,
		Suite:      suite,
		Window:     windowName,
		Violations: []devopsViolationView{},
		SLOs:       []devopsSummarySLO{},
	}
	if !slo.Enabled.Value {
		return writeDevOpsCheck(doc, asJSON, stdout, stderr)
	}

	if input != "" {
		rc, err := openDevOpsInput(input)
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
			return exitError
		}
		rep, err := devops.ParseGenericJSON(io.LimitReader(rc, devops.MaxIngestBytes+1))
		_ = rc.Close()
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
			return exitError
		}
		effSuite := suite
		if effSuite == "" {
			effSuite = rep.Suite
		}
		doc.Suite = effSuite
		lim := reportLimitsFor(slo, effSuite, rep.Workflow)
		for _, v := range devops.CheckReport(rep, lim) {
			doc.Violations = append(doc.Violations, devopsViolationView{
				Indicator: v.Indicator, Test: v.Test, ValueMS: v.ValueMS, LimitMS: v.LimitMS,
			})
		}
		if failOnRegression {
			openCount, err := loadOpenRegressionCount(context.Background(), stderr, repoRoot, hubRepo, localOnly)
			if err != nil {
				scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
				return exitError
			}
			doc.OpenRegressions = openCount
		}
		doc.Passed = len(doc.Violations) == 0 && (!failOnRegression || doc.OpenRegressions == 0)
		return writeDevOpsCheck(doc, asJSON, stdout, stderr)
	}

	snap, err := loadDevOpsSnapshot(context.Background(), opts, stderr, repoRoot, slo, windowName, windowDur, hubRepo, localOnly, false)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
		return exitError
	}
	doc.OpenRegressions = snap.Summary.OpenRegressions
	breached := false
	for _, s := range snap.Summary.SLOs {
		if suite != "" && s.Subject != suite {
			continue
		}
		doc.SLOs = append(doc.SLOs, s)
		if s.Breached {
			breached = true
		}
	}
	doc.Passed = !breached && (!failOnRegression || doc.OpenRegressions == 0)
	return writeDevOpsCheck(doc, asJSON, stdout, stderr)
}

func reportLimitsFor(slo lifecycleconfig.DevOps, suite, workflow string) devops.ReportLimits {
	var lim devops.ReportLimits
	if suite != "" {
		if s, ok := slo.Suites[suite]; ok {
			if s.Value.MaxDurationSeconds != nil {
				lim.MaxDurationMS = int64(*s.Value.MaxDurationSeconds) * 1000
			}
			if s.Value.MaxTestSeconds != nil {
				lim.MaxTestMS = int64(*s.Value.MaxTestSeconds) * 1000
			}
		}
		return lim
	}
	lim.MaxRunMS = int64(slo.CIWallP90Seconds.Value) * 1000
	lim.MaxQueueMS = int64(slo.CIQueueP90Seconds.Value) * 1000
	if workflow != "" {
		if w, ok := slo.Workflows[workflow]; ok {
			if w.Value.WallP90Seconds != nil {
				lim.MaxRunMS = int64(*w.Value.WallP90Seconds) * 1000
			}
			if w.Value.QueueP90Seconds != nil {
				lim.MaxQueueMS = int64(*w.Value.QueueP90Seconds) * 1000
			}
		}
	}
	return lim
}

func writeDevOpsCheck(doc devopsCheckDocument, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON {
		encoded, err := encodeJSONDocument(doc)
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops check: %v\n", config.Program, err)
			return exitError
		}
		if _, err := stdout.Write(append(encoded, '\n')); err != nil {
			return exitUsage
		}
	} else {
		var b strings.Builder
		switch {
		case !doc.Enabled:
			b.WriteString("devops check: disabled (pass)\n")
		case doc.Passed:
			b.WriteString("devops check: pass\n")
		default:
			b.WriteString("devops check: FAIL\n")
		}
		for _, v := range doc.Violations {
			if v.Test != "" {
				fmt.Fprintf(&b, "  - %s test %s: %dms > %dms\n", v.Indicator, v.Test, v.ValueMS, v.LimitMS)
			} else {
				fmt.Fprintf(&b, "  - %s: %dms > %dms\n", v.Indicator, v.ValueMS, v.LimitMS)
			}
		}
		for _, s := range doc.SLOs {
			if s.Breached {
				fmt.Fprintf(&b, "  - slo %s (%s): breached (%s)\n", s.Indicator, s.Subject, strings.Join(s.Reasons, "; "))
			}
		}
		if doc.OpenRegressions > 0 {
			fmt.Fprintf(&b, "  - open regressions: %d\n", doc.OpenRegressions)
		}
		if _, err := io.WriteString(stdout, term.ScrubTerminalText(b.String())); err != nil {
			return exitUsage
		}
	}
	if !doc.Passed {
		return exitDevOpsBreach
	}
	return exitOK
}

// ---- status & report ----

type devopsSummaryLatency struct {
	P50MS float64 `json:"p50Ms"`
	P90MS float64 `json:"p90Ms"`
}

type devopsSummarySLO struct {
	Indicator            string   `json:"indicator"`
	Subject              string   `json:"subject"`
	Samples              int      `json:"samples"`
	Insufficient         bool     `json:"insufficient"`
	P50MS                float64  `json:"p50Ms"`
	P90MS                float64  `json:"p90Ms"`
	CacheHitRatio        float64  `json:"cacheHitRatio"`
	ComplianceRatio      float64  `json:"complianceRatio"`
	TargetCompliance     float64  `json:"targetCompliance"`
	ErrorBudgetRemaining float64  `json:"errorBudgetRemaining"`
	Breached             bool     `json:"breached"`
	Reasons              []string `json:"reasons"`
}

type devopsSummaryOffender struct {
	Suite           string  `json:"suite"`
	Package         string  `json:"package"`
	Name            string  `json:"name"`
	Executions      int     `json:"executions"`
	FlakyExecutions int     `json:"flakyExecutions"`
	FlakeRate       float64 `json:"flakeRate"`
	WastedMinutes   float64 `json:"wastedMinutes"`
}

type devopsSummaryBody struct {
	HubRepoID       string                  `json:"hubRepoId"`
	Window          string                  `json:"window"`
	GeneratedAt     time.Time               `json:"generatedAt"`
	HasData         bool                    `json:"hasData"`
	Runs            int                     `json:"runs"`
	Wall            devopsSummaryLatency    `json:"wall"`
	Run             devopsSummaryLatency    `json:"run"`
	Queue           devopsSummaryLatency    `json:"queue"`
	CacheHitRatio   *float64                `json:"cacheHitRatio"`
	RerunRate       float64                 `json:"rerunRate"`
	FlakeRate       float64                 `json:"flakeRate"`
	FlakeWasteMins  float64                 `json:"flakeWasteMinutes"`
	TopFlakes       []devopsSummaryOffender `json:"topFlakes"`
	OpenRegressions int                     `json:"openRegressions"`
	SLOs            []devopsSummarySLO      `json:"slos"`
	TestExecutions  int                     `json:"testExecutions"`
	FlakyExecutions int                     `json:"flakyExecutions"`
	RerunWasteMins  float64                 `json:"rerunWasteMinutes"`
}

type devopsRegressionItem struct {
	RegressionID  string     `json:"regressionId"`
	Fingerprint   string     `json:"fingerprint"`
	Kind          string     `json:"kind"`
	Subject       string     `json:"subject"`
	Status        string     `json:"status"`
	Severity      string     `json:"severity"`
	FirstBadSHA   string     `json:"firstBadSha"`
	LastGoodSHA   string     `json:"lastGoodSha"`
	FirstBadRunID string     `json:"firstBadRunId"`
	BeforeValue   float64    `json:"beforeValue"`
	AfterValue    float64    `json:"afterValue"`
	DeltaPct      float64    `json:"deltaPct"`
	PValue        float64    `json:"pValue"`
	WastedMinutes float64    `json:"wastedMinutes"`
	BeadID        string     `json:"beadId"`
	DetectedAt    time.Time  `json:"detectedAt"`
	LastSeenAt    time.Time  `json:"lastSeenAt"`
	ResolvedAt    *time.Time `json:"resolvedAt"`
}

type devopsViewDocument struct {
	Schema      string                 `json:"schema"`
	Source      string                 `json:"source"`
	Summary     devopsSummaryBody      `json:"summary"`
	Regressions []devopsRegressionItem `json:"regressions"`
}

func runDevOpsStatusOrReport(fullReport bool, argv []string, opts options, stdout, stderr io.Writer) int {
	verb := devopsStatusVerb
	schema := devopsStatusSchema
	if fullReport {
		verb = devopsReportVerb
		schema = devopsReportSchema
	}
	var (
		windowRaw = "7d"
		hubRepo   string
		localOnly bool
		refresh   bool
		asJSON    = opts.json
	)
	fs := newSubcommandFlags(devopsSubcommand + " " + verb)
	fs.StringVar(&windowRaw, "window", "7d", "reporting window (7d, 14d or 30d)")
	fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id to query")
	fs.BoolVar(&localOnly, "local", false, "force reading local devops.sqlite")
	fs.BoolVar(&refresh, "refresh", false, "poll GitHub Actions via gh into local devops.sqlite first")
	fs.BoolVar(&asJSON, "json", opts.json, "print the document as JSON")

	if code, ok := parseNoPositional(fs, argv, devopsUsage, stdout, stderr); !ok {
		return code
	}
	windowName, windowDur, err := parseDevOpsWindow(windowRaw)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops %s: %v\n", config.Program, verb, err)
		return exitUsage
	}

	var (
		repoRoot string
		slo      lifecycleconfig.DevOps
	)
	if localOnly || hubRepo == "" {
		repoRoot, err = discoverRepo(opts.repo)
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops %s: %v\n", config.Program, verb, err)
			return exitError
		}
		slo, err = resolveRepoDevOpsSLO(repoRoot)
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops %s: %v\n", config.Program, verb, err)
			return exitError
		}
	}

	snap, err := loadDevOpsSnapshot(context.Background(), opts, stderr, repoRoot, slo, windowName, windowDur, hubRepo, localOnly, refresh)
	if err != nil {
		scrubbedPrintf(stderr, "%s: devops %s: %v\n", config.Program, verb, err)
		return exitError
	}
	snap.Schema = schema
	if asJSON {
		encoded, err := encodeJSONDocument(snap)
		if err != nil {
			scrubbedPrintf(stderr, "%s: devops %s: %v\n", config.Program, verb, err)
			return exitError
		}
		if _, err := stdout.Write(append(encoded, '\n')); err != nil {
			return exitUsage
		}
		return exitOK
	}
	text := renderDevOpsView(snap, fullReport)
	if _, err := io.WriteString(stdout, term.ScrubTerminalText(text)); err != nil {
		return exitUsage
	}
	return exitOK
}

func loadOpenRegressionCount(ctx context.Context, stderr io.Writer, repoRoot, hubRepo string, localOnly bool) (int, error) {
	if hubRepo != "" && !localOnly {
		regs, err := fetchHubDevOpsRegressions(ctx, stderr, hubRepo)
		if err != nil {
			return 0, err
		}
		return len(regs), nil
	}
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return 0, err
	}
	dbPath := devopsSQLitePath(layout)
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	st, err := hubstore.OpenDevOpsSQLite(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = st.Close() }()
	open, err := st.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: layout.RepoKey, Status: "open", Limit: 500})
	if err != nil {
		return 0, err
	}
	return len(open), nil
}

func loadDevOpsSnapshot(ctx context.Context, opts options, stderr io.Writer, repoRoot string, slo lifecycleconfig.DevOps, windowName string, windowDur time.Duration, hubRepo string, localOnly, refresh bool) (devopsViewDocument, error) {
	if hubRepo != "" && !localOnly {
		return fetchHubDevOpsSnapshot(ctx, stderr, hubRepo, windowName)
	}
	return loadLocalDevOpsSnapshot(ctx, opts, repoRoot, slo, windowName, windowDur, refresh)
}

func fetchHubDevOpsSnapshot(ctx context.Context, stderr io.Writer, hubRepo, windowName string) (devopsViewDocument, error) {
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return devopsViewDocument{}, err
	}
	sumRaw, err := client.call(ctx, serverAction{
		method: http.MethodGet,
		path:   "/api/v1/repos/" + url.PathEscape(hubRepo) + "/devops/summary?window=" + url.QueryEscape(windowName),
	})
	if err != nil {
		return devopsViewDocument{}, err
	}
	var sum devopsSummaryBody
	if err := json.Unmarshal(sumRaw, &sum); err != nil {
		return devopsViewDocument{}, fmt.Errorf("decoding hub summary: %w", err)
	}
	if sum.TopFlakes == nil {
		sum.TopFlakes = []devopsSummaryOffender{}
	}
	if sum.SLOs == nil {
		sum.SLOs = []devopsSummarySLO{}
	}
	regs, err := fetchHubDevOpsRegressionsWithClient(ctx, client, hubRepo)
	if err != nil {
		return devopsViewDocument{}, err
	}
	return devopsViewDocument{Source: "hub", Summary: sum, Regressions: regs}, nil
}

func fetchHubDevOpsRegressions(ctx context.Context, stderr io.Writer, hubRepo string) ([]devopsRegressionItem, error) {
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return nil, err
	}
	return fetchHubDevOpsRegressionsWithClient(ctx, client, hubRepo)
}

func fetchHubDevOpsRegressionsWithClient(ctx context.Context, client *hubAPIClient, hubRepo string) ([]devopsRegressionItem, error) {
	raw, err := client.call(ctx, serverAction{
		method: http.MethodGet,
		path:   "/api/v1/repos/" + url.PathEscape(hubRepo) + "/devops/regressions?status=open",
	})
	if err != nil {
		return nil, err
	}
	var doc struct {
		Regressions []devopsRegressionItem `json:"regressions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decoding hub regressions: %w", err)
	}
	if doc.Regressions == nil {
		return []devopsRegressionItem{}, nil
	}
	return doc.Regressions, nil
}

func loadLocalDevOpsSnapshot(ctx context.Context, opts options, repoRoot string, slo lifecycleconfig.DevOps, windowName string, windowDur time.Duration, refresh bool) (devopsViewDocument, error) {
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return devopsViewDocument{}, err
	}
	now := time.Now().UTC()
	dbPath := devopsSQLitePath(layout)
	emptyDoc := devopsViewDocument{
		Source: "local",
		Summary: devopsSummaryBody{
			HubRepoID:   layout.RepoKey,
			Window:      windowName,
			GeneratedAt: now,
			TopFlakes:   []devopsSummaryOffender{},
			SLOs:        []devopsSummarySLO{},
		},
		Regressions: []devopsRegressionItem{},
	}
	if !refresh {
		if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
			return emptyDoc, nil
		}
	} else {
		if err := fspath.EnsurePrivateDir(layout.RepoDir); err != nil {
			return devopsViewDocument{}, err
		}
	}
	st, err := hubstore.OpenDevOpsSQLite(ctx, dbPath)
	if err != nil {
		return devopsViewDocument{}, err
	}
	defer func() { _ = st.Close() }()

	if refresh {
		cfg, err := resolveConfig(opts)
		if err != nil {
			return devopsViewDocument{}, err
		}
		gh := forge.NewGitHub(cfg.Forge, nil, repoRoot)
		col, err := collectForgeActions(ctx, gh, st, layout.RepoKey, slo.DefaultBranch.Value, now)
		if err != nil {
			return devopsViewDocument{}, err
		}
		for _, r := range col.Runs {
			if err := st.UpsertDevOpsRun(ctx, r); err != nil {
				return devopsViewDocument{}, err
			}
		}
		if len(col.Jobs) > 0 {
			if err := st.UpsertDevOpsJobs(ctx, col.Jobs); err != nil {
				return devopsViewDocument{}, err
			}
		}
	}

	since := now.Add(-windowDur)
	runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: layout.RepoKey, Since: since, Limit: 5000})
	if err != nil {
		return devopsViewDocument{}, err
	}
	tests, err := st.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: layout.RepoKey, Since: since, Limit: 20000})
	if err != nil {
		return devopsViewDocument{}, err
	}
	open, err := st.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: layout.RepoKey, Status: "open", Limit: 500})
	if err != nil {
		return devopsViewDocument{}, err
	}

	records := make([]devops.RunRecord, 0, len(runs))
	total := make([]float64, 0, len(runs))
	runDur := map[string]int64{}
	for _, r := range runs {
		records = append(records, devops.RunRecord{
			RunID: r.RunID, Attempt: r.Attempt, Workflow: r.Workflow, Branch: r.Branch,
			HeadSHA: r.HeadSHA, Conclusion: r.Conclusion, CompletedAt: r.CompletedAt,
			DurationMS: r.DurationMS, QueueMS: r.QueueMS, CacheHit: r.CacheHit,
		})
		total = append(total, float64(r.DurationMS))
		runDur[r.RunID+"#"+strconv.Itoa(r.Attempt)] = r.DurationMS
	}
	testRecs := make([]devops.TestRecord, 0, len(tests))
	for _, tc := range tests {
		testRecs = append(testRecs, devops.TestRecord{
			RunID: tc.RunID, Attempt: tc.Attempt, HeadSHA: tc.HeadSHA,
			RunDurationMS: runDur[tc.RunID+"#"+strconv.Itoa(tc.Attempt)],
			Test: devops.TestCase{
				Suite: tc.Suite, Name: tc.TestName, Package: tc.PackageName,
				Status: tc.Status, DurationMS: tc.DurationMS, RetryCount: tc.RetryCount,
			},
		})
	}
	flakes := devops.ScoreFlakes(records, testRecs, devops.FlakeOptions{MaxOffenders: 10})
	offenders := make([]devopsSummaryOffender, 0, len(flakes.Offenders))
	for _, o := range flakes.Offenders {
		offenders = append(offenders, devopsSummaryOffender(o))
	}

	runObs, queueObs := devops.SplitQueue(records)
	cacheObs := devops.CacheObservations(records)
	var cacheRatio *float64
	if len(cacheObs) > 0 {
		sum := 0.0
		for _, o := range cacheObs {
			sum += o.Value
		}
		v := sum / float64(len(cacheObs))
		cacheRatio = &v
	}

	slos := evaluateLocalDevOpsSLOs(slo, records, tests, now, windowDur)
	regs := make([]devopsRegressionItem, 0, len(open))
	for _, g := range open {
		regs = append(regs, devopsRegressionItem{
			RegressionID: g.RegressionID, Fingerprint: g.Fingerprint, Kind: g.Kind, Subject: g.Subject,
			Status: g.Status, Severity: g.Severity, FirstBadSHA: g.FirstBadSHA, LastGoodSHA: g.LastGoodSHA,
			FirstBadRunID: g.FirstBadRunID, BeforeValue: g.BeforeValue, AfterValue: g.AfterValue,
			DeltaPct: g.DeltaPct, PValue: g.PValue, WastedMinutes: g.WastedMinutes, BeadID: g.BeadID,
			DetectedAt: g.DetectedAt, LastSeenAt: g.LastSeenAt, ResolvedAt: g.ResolvedAt,
		})
	}

	return devopsViewDocument{
		Source: "local",
		Summary: devopsSummaryBody{
			HubRepoID:       layout.RepoKey,
			Window:          windowName,
			GeneratedAt:     now,
			HasData:         len(runs) > 0 || len(tests) > 0,
			Runs:            len(runs),
			Wall:            localLatencyView(total),
			Run:             localLatencyView(sloValues(runObs)),
			Queue:           localLatencyView(sloValues(queueObs)),
			CacheHitRatio:   cacheRatio,
			RerunRate:       flakes.RerunRate,
			FlakeRate:       flakes.FlakeRate,
			FlakeWasteMins:  flakes.TotalWastedMinutes(),
			TopFlakes:       offenders,
			OpenRegressions: len(regs),
			SLOs:            slos,
			TestExecutions:  flakes.TestExecutions,
			FlakyExecutions: flakes.FlakyExecutions,
			RerunWasteMins:  flakes.RerunWastedMinutes,
		},
		Regressions: regs,
	}, nil
}

func sloValues(obs []devops.SLOObservation) []float64 {
	out := make([]float64, 0, len(obs))
	for _, o := range obs {
		out = append(out, o.Value)
	}
	return out
}

func localLatencyView(xs []float64) devopsSummaryLatency {
	if len(xs) == 0 {
		return devopsSummaryLatency{}
	}
	return devopsSummaryLatency{P50MS: devops.Percentile(xs, 0.5), P90MS: devops.Percentile(xs, 0.9)}
}

func evaluateLocalDevOpsSLOs(slo lifecycleconfig.DevOps, records []devops.RunRecord, tests []hubstore.DevOpsTest, now time.Time, window time.Duration) []devopsSummarySLO {
	out := []devopsSummarySLO{}
	if !slo.Enabled.Value {
		return out
	}
	targetComp := slo.MinSLOComplianceRatio.Value
	appendEval := func(t devops.SLOTarget, obs []devops.SLOObservation) {
		res, err := devops.EvaluateSLO(t, obs, now, window)
		if err != nil {
			return
		}
		reasons := res.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		out = append(out, devopsSummarySLO{
			Indicator: res.Indicator, Subject: res.Subject, Samples: res.Samples, Insufficient: res.Insufficient,
			P50MS: res.P50, P90MS: res.P90, CacheHitRatio: res.Ratio, ComplianceRatio: res.ComplianceRatio,
			TargetCompliance: res.TargetCompliance, ErrorBudgetRemaining: res.ErrorBudgetRemaining,
			Breached: res.Breached, Reasons: reasons,
		})
	}
	runObs, queueObs := devops.SplitQueue(records)
	if slo.CIWallP50Seconds.Value > 0 || slo.CIWallP90Seconds.Value > 0 {
		appendEval(devops.SLOTarget{
			Indicator: devops.IndicatorCIWall, P50Max: float64(slo.CIWallP50Seconds.Value) * 1000,
			P90Max: float64(slo.CIWallP90Seconds.Value) * 1000, TargetCompliance: targetComp,
		}, runObs)
	}
	if slo.CIQueueP90Seconds.Value > 0 {
		appendEval(devops.SLOTarget{
			Indicator: devops.IndicatorCIQueue, P90Max: float64(slo.CIQueueP90Seconds.Value) * 1000,
			TargetCompliance: targetComp,
		}, queueObs)
	}
	if slo.MinCacheHitRatio.Value > 0 {
		appendEval(devops.SLOTarget{
			Indicator: devops.IndicatorCacheHit, MinRatio: slo.MinCacheHitRatio.Value,
			TargetCompliance: targetComp,
		}, devops.CacheObservations(records))
	}

	// Suite rolling p90 / max_duration SLOs.
	suiteNames := make([]string, 0, len(slo.Suites))
	for name := range slo.Suites {
		suiteNames = append(suiteNames, name)
	}
	slices.Sort(suiteNames)
	type suiteExecKey struct {
		runID   string
		attempt int
	}
	for _, name := range suiteNames {
		s := slo.Suites[name].Value
		var p90Lim float64
		if s.P90Seconds != nil {
			p90Lim = float64(*s.P90Seconds) * 1000
		} else if s.MaxDurationSeconds != nil {
			p90Lim = float64(*s.MaxDurationSeconds) * 1000
		}
		if p90Lim <= 0 {
			continue
		}
		byRun := map[suiteExecKey]devops.SLOObservation{}
		for _, tc := range tests {
			if tc.Suite != name || tc.Status == devops.StatusSkip {
				continue
			}
			k := suiteExecKey{tc.RunID, tc.Attempt}
			cur := byRun[k]
			cur.Value += float64(tc.DurationMS)
			if tc.RecordedAt.After(cur.At) {
				cur.At = tc.RecordedAt
			}
			byRun[k] = cur
		}
		obs := make([]devops.SLOObservation, 0, len(byRun))
		for _, o := range byRun {
			obs = append(obs, o)
		}
		appendEval(devops.SLOTarget{
			Indicator: devops.IndicatorTestSuite, Subject: name, P90Max: p90Lim, TargetCompliance: targetComp,
		}, obs)
	}
	return out
}

func renderDevOpsView(doc devopsViewDocument, full bool) string {
	var b strings.Builder
	s := doc.Summary
	fmt.Fprintf(&b, "devops (%s, window=%s):\n", doc.Source, s.Window)
	if !s.HasData {
		b.WriteString("  no data recorded in window\n")
		return b.String()
	}
	fmt.Fprintf(&b, "  runs: %d  wall p50/p90: %.0fms/%.0fms  run p50/p90: %.0fms/%.0fms  queue p50/p90: %.0fms/%.0fms\n",
		s.Runs, s.Wall.P50MS, s.Wall.P90MS, s.Run.P50MS, s.Run.P90MS, s.Queue.P50MS, s.Queue.P90MS)
	if s.CacheHitRatio != nil {
		fmt.Fprintf(&b, "  cache hit ratio: %.1f%%\n", *s.CacheHitRatio*100)
	}
	fmt.Fprintf(&b, "  rerun rate: %.1f%%  flake rate: %.2f%%  wasted minutes: %.1f  open regressions: %d\n",
		s.RerunRate*100, s.FlakeRate*100, s.FlakeWasteMins, s.OpenRegressions)
	if !full {
		return b.String()
	}
	if len(s.SLOs) > 0 {
		b.WriteString("  slos:\n")
		for _, slo := range s.SLOs {
			state := "ok"
			if slo.Insufficient {
				state = "insufficient"
			} else if slo.Breached {
				state = "BREACHED"
			}
			label := slo.Indicator
			if slo.Subject != "" {
				label += " (" + slo.Subject + ")"
			}
			fmt.Fprintf(&b, "    - %s: %s (samples=%d compliance=%.1f%% budget=%.1f%%)\n",
				label, state, slo.Samples, slo.ComplianceRatio*100, slo.ErrorBudgetRemaining*100)
		}
	}
	if len(s.TopFlakes) > 0 {
		b.WriteString("  top flakes:\n")
		for _, f := range s.TopFlakes {
			fmt.Fprintf(&b, "    - %s/%s: %.1f%% (%d/%d, %.1f min wasted)\n",
				f.Suite, f.Name, f.FlakeRate*100, f.FlakyExecutions, f.Executions, f.WastedMinutes)
		}
	}
	if len(doc.Regressions) > 0 {
		b.WriteString("  open regressions:\n")
		for _, r := range doc.Regressions {
			fmt.Fprintf(&b, "    - [%s] %s %s: %.1f -> %.1f (%+.1f%%) sha=%s\n",
				r.Severity, r.Kind, r.Subject, r.BeforeValue, r.AfterValue, r.DeltaPct*100, r.FirstBadSHA)
		}
	}
	return b.String()
}
