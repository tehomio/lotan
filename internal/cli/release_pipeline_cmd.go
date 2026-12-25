// The release pipeline CLI sub-verbs (`lotan release plan|qualify|status|promote|waive`)
// complement legacy run-teardown (`lotan release [--run ...]`) in
// lifecycle_release_cmd.go, emitting versioned lotan.release.*/v1 JSON documents.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/releasegolden"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releaseqa"
	tierladder "github.com/tehomio/lotan/internal/tiers"
)

const (
	releasePlanVerb    = "plan"
	releaseQualifyVerb = "qualify"
	releaseStatusVerb  = "status"
	releasePromoteVerb = "promote"
	releaseWaiveVerb   = "waive"
	releaseGoldenVerb  = "golden"

	releasePlanSchema    = "lotan.release.plan/v1"
	releaseQualifySchema = "lotan.release.qualify/v1"
	releaseStatusSchema  = "lotan.release.status/v1"
	releasePromoteSchema = "lotan.release.promote/v1"
	releaseWaiveSchema   = "lotan.release.waive/v1"

	releaseDefaultBase          = "origin/main"
	releaseDefaultGoldenDataset = ".agents/benchmarks/release-regression"
	releaseMaxWaiverReasonBytes = 1024
)

type releasePlanDoc struct {
	Schema       string                           `json:"schema"`
	Mode         string                           `json:"mode"`
	HubRepo      string                           `json:"hub_repo,omitempty"`
	Base         string                           `json:"base,omitempty"`
	HeadSHA      string                           `json:"head_sha,omitempty"`
	Component    string                           `json:"component,omitempty"`
	Archetype    string                           `json:"archetype,omitempty"`
	ChangedFiles []string                         `json:"changed_files,omitempty"`
	DiffLines    int                              `json:"diff_lines,omitempty"`
	Risk         *releaseplan.RiskProfile         `json:"risk,omitempty"`
	Collisions   []releaseplan.MigrationCollision `json:"collisions"`
	Plan         json.RawMessage                  `json:"plan,omitempty"`
	Plans        json.RawMessage                  `json:"plans,omitempty"`
}

func runReleasePlan(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(releaseSubcommand + " " + releasePlanVerb)
	var (
		hubRepo, base, component, title, targetVersion string
		localMode, propose                             bool
	)
	f.fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (e.g. owner/repo)")
	f.fs.BoolVar(&localMode, "local", false, "compute risk profile and migration collisions locally without contacting lotan-server")
	f.fs.StringVar(&base, "base", releaseDefaultBase, "base git ref for local diff and migration comparison")
	f.fs.StringVar(&component, "component", "", "component name (for staged-monorepo repositories)")
	f.fs.BoolVar(&propose, "propose", false, "propose a release plan to lotan-server")
	f.fs.StringVar(&title, "title", "", "candidate PR/release title (default: HEAD commit subject)")
	f.fs.StringVar(&targetVersion, "target-version", "", "optional target version for proposed plan")
	if code, ok := releaseParseFlags(f, argv, stdout, stderr); !ok {
		return code
	}
	if localMode && propose {
		scrubbedPrintf(stderr, "%s: release plan: --local and --propose cannot be combined\n", config.Program)
		return exitUsage
	}
	if localMode {
		return runReleasePlanLocal(opts, base, component, title, f.json(opts), stdout, stderr)
	}
	if propose {
		return runReleasePlanPropose(opts, hubRepo, base, component, title, targetVersion, f.json(opts), stdout, stderr)
	}
	return runReleasePlanList(opts, hubRepo, component, f.json(opts), stdout, stderr)
}

func runReleasePlanLocal(opts options, base, component, title string, asJSON bool, stdout, stderr io.Writer) int {
	repoRoot, err := discoverRepo(opts.repo)
	if err != nil {
		return admissionError(stderr, err)
	}
	pipeline, err := resolveReleasePipelineConfig(repoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	doc, err := buildLocalReleasePlan(repoRoot, base, component, title, pipeline)
	if err != nil {
		return admissionError(stderr, err)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "release plan (local): train=%s score=%d staging=%v collisions=%d\n",
		doc.Risk.TrainKind, doc.Risk.Score, doc.Risk.RequiresStaging, len(doc.Collisions))
	for _, r := range doc.Risk.Reasons {
		fmt.Fprintf(&text, "  - %s\n", r)
	}
	for _, c := range doc.Collisions {
		fmt.Fprintf(&text, "  ! collision: %s\n", c.Detail)
	}
	if !evalEmit(asJSON, doc, text.String(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

func runReleasePlanPropose(opts options, hubRepo, base, component, title, targetVersion string, asJSON bool, stdout, stderr io.Writer) int {
	repoID, err := resolveReleaseHubRepo(hubRepo, opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return admissionError(stderr, err)
	}
	payload := map[string]any{
		"component":     component,
		"targetVersion": targetVersion,
	}
	var localDoc *releasePlanDoc
	if repoRoot, repoErr := discoverRepo(opts.repo); repoErr == nil {
		pipeline, err := resolveReleasePipelineConfig(repoRoot)
		if err != nil {
			return admissionError(stderr, err)
		}
		if err := validateGitBaseRef(base); err != nil {
			return admissionError(stderr, err)
		}
		if d, err := buildLocalReleasePlan(repoRoot, base, component, title, pipeline); err == nil {
			localDoc = &d
			payload["archetype"] = d.Archetype
			payload["changedFiles"] = d.ChangedFiles
			payload["diffLines"] = d.DiffLines
			payload["title"] = title
			if title == "" {
				if subj, ok := runGit("-C", repoRoot, "log", "-1", "--format=%s", "HEAD"); ok {
					payload["title"] = strings.TrimSpace(subj)
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := client.call(ctx, serverAction{
		method: "POST",
		path:   releaseHubPath(repoID, "release-plans"),
		body:   payload,
	})
	if err != nil {
		return releaseHubFailure(err, asJSON, stdout, stderr)
	}
	doc := releasePlanDoc{
		Schema:     releasePlanSchema,
		Mode:       "hub",
		HubRepo:    repoID,
		Component:  component,
		Collisions: []releaseplan.MigrationCollision{},
		Plan:       json.RawMessage(raw),
	}
	if localDoc != nil {
		doc.HeadSHA = localDoc.HeadSHA
		doc.Archetype = localDoc.Archetype
		doc.Risk = localDoc.Risk
		doc.Collisions = localDoc.Collisions
	}
	text := fmt.Sprintf("proposed release plan for %s\n", repoID)
	if !evalEmit(asJSON, doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

func runReleasePlanList(opts options, hubRepo, component string, asJSON bool, stdout, stderr io.Writer) int {
	repoID, err := resolveReleaseHubRepo(hubRepo, opts)
	if err != nil {
		return admissionError(stderr, fmt.Errorf("%w (or pass --local for offline planning)", err))
	}
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return admissionError(stderr, err)
	}
	path := releaseHubPath(repoID, "release-plans")
	if component != "" {
		path += "?component=" + url.QueryEscape(component)
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := client.call(ctx, serverAction{method: "GET", path: path})
	if err != nil {
		return releaseHubFailure(err, asJSON, stdout, stderr)
	}
	doc := releasePlanDoc{
		Schema:     releasePlanSchema,
		Mode:       "hub",
		HubRepo:    repoID,
		Component:  component,
		Collisions: []releaseplan.MigrationCollision{},
		Plans:      json.RawMessage(raw),
	}
	text := fmt.Sprintf("release plans for %s: %s\n", repoID, strings.TrimSpace(string(raw)))
	if !evalEmit(asJSON, doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

func validateGitBaseRef(base string) error {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" || trimmed != base || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\x00\r\n") {
		return fmt.Errorf("invalid --base ref %q: must be a non-empty git ref not starting with '-'", base)
	}
	return nil
}

func buildLocalReleasePlan(repoRoot, base, component, title string, pipeline lifecycleconfig.ReleasePipeline) (releasePlanDoc, error) {
	if err := validateGitBaseRef(base); err != nil {
		return releasePlanDoc{}, err
	}
	if _, ok := runGit("-C", repoRoot, "rev-parse", "--verify", base+"^{commit}"); !ok {
		return releasePlanDoc{}, fmt.Errorf("invalid --base ref %q: not a valid git commit (pass --base <ref>)", base)
	}
	headSHA, ok := runGit("-C", repoRoot, "rev-parse", "HEAD")
	if !ok || strings.TrimSpace(headSHA) == "" {
		return releasePlanDoc{}, errors.New("could not resolve HEAD commit SHA")
	}
	headSHA = strings.TrimSpace(headSHA)
	if title == "" {
		if subj, ok := runGit("-C", repoRoot, "log", "-1", "--format=%s", "HEAD"); ok {
			title = strings.TrimSpace(subj)
		}
	}
	changedFiles, diffLines, err := gitDiffStats(repoRoot, base)
	if err != nil {
		return releasePlanDoc{}, err
	}

	riskPaths := releaseplan.RiskPaths{
		SoloPrefixes:   pipeline.RiskPaths.SoloPrefixes.Value,
		SoloTokens:     pipeline.RiskPaths.SoloTokens.Value,
		MigrationFiles: pipeline.RiskPaths.MigrationFiles.Value,
		ProtoFiles:     pipeline.RiskPaths.ProtoFiles.Value,
	}

	var mainVersions []int
	var mergeBaseVersions []int
	var headMigrationFiles map[string][]byte
	var collisions []releaseplan.MigrationCollision
	if baseFiles := gitMigrationFiles(repoRoot, base); len(baseFiles) > 0 {
		if mv, err := releaseplan.DetectMigrationVersionsFromFiles(baseFiles); err == nil {
			mainVersions = mv
		}
	}
	if mb, ok := runGit("-C", repoRoot, "merge-base", base, "HEAD"); ok && strings.TrimSpace(mb) != "" {
		if mbFiles := gitMigrationFiles(repoRoot, strings.TrimSpace(mb)); len(mbFiles) > 0 {
			if mbv, err := releaseplan.DetectMigrationVersionsFromFiles(mbFiles); err == nil {
				mergeBaseVersions = mbv
			}
		}
	}
	if headFiles := worktreeMigrationFiles(repoRoot); len(headFiles) > 0 {
		headMigrationFiles = headFiles
		if hv, err := releaseplan.DetectMigrationVersionsFromFiles(headFiles); err == nil {
			collisions = releaseplan.CheckMigrationCollisions(mainVersions, []releaseplan.MigrationCandidate{
				{Ref: "HEAD", Versions: hv, BaseVersions: mergeBaseVersions},
			})
		} else {
			collisions = append(collisions, releaseplan.MigrationCollision{
				Code:   releaseplan.ReasonMigrationVersionCollision,
				Ref:    "HEAD",
				Detail: err.Error(),
			})
		}
	}
	if collisions == nil {
		collisions = []releaseplan.MigrationCollision{}
	}

	profile := releaseplan.ScoreCandidate(releaseplan.Candidate{
		Title:                 title,
		ChangedFiles:          changedFiles,
		DiffLines:             diffLines,
		MigrationFiles:        headMigrationFiles,
		MainMigrationVersions: mainVersions,
		RiskPaths:             riskPaths,
	})
	if changedFiles == nil {
		changedFiles = []string{}
	}
	return releasePlanDoc{
		Schema:       releasePlanSchema,
		Mode:         "local",
		Base:         base,
		HeadSHA:      headSHA,
		Component:    component,
		Archetype:    pipeline.Archetype.Value,
		ChangedFiles: changedFiles,
		DiffLines:    diffLines,
		Risk:         &profile,
		Collisions:   collisions,
	}, nil
}

func gitMigrationFiles(repoRoot, ref string) map[string][]byte {
	out, ok := runGit("-C", repoRoot, "ls-tree", "--name-only", ref, "internal/hubstore/")
	if !ok {
		return nil
	}
	files := map[string][]byte{}
	for _, line := range strings.Split(out, "\n") {
		p := strings.TrimSpace(line)
		if !releaseplan.IsMigrationFile(p) {
			continue
		}
		if content, ok := runGit("-C", repoRoot, "show", ref+":"+p); ok && strings.TrimSpace(content) != "" {
			files[p] = []byte(content)
		}
	}
	return files
}

func worktreeMigrationFiles(repoRoot string) map[string][]byte {
	dir := filepath.Join(repoRoot, "internal", "hubstore")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	files := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		p := "internal/hubstore/" + entry.Name()
		if !releaseplan.IsMigrationFile(p) {
			continue
		}
		if raw, err := os.ReadFile(filepath.Join(dir, entry.Name())); err == nil {
			files[p] = raw
		}
	}
	return files
}

func gitDiffStats(repoRoot, base string) ([]string, int, error) {
	rangeExpr := base + "...HEAD"
	namesRaw, ok := runGit("-C", repoRoot, "diff", "--name-only", rangeExpr, "--")
	if !ok {
		// Fall back to two-dot diff when base has no merge-base with HEAD.
		rangeExpr = base + "..HEAD"
		namesRaw, ok = runGit("-C", repoRoot, "diff", "--name-only", rangeExpr, "--")
		if !ok {
			return nil, 0, fmt.Errorf("git diff against %q failed (pass --base <ref>)", base)
		}
	}
	var files []string
	for _, line := range strings.Split(namesRaw, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			files = append(files, s)
		}
	}
	diffLines := 0
	if numstat, ok := runGit("-C", repoRoot, "diff", "--numstat", rangeExpr, "--"); ok {
		for _, line := range strings.Split(numstat, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if a, err := strconv.Atoi(fields[0]); err == nil {
				diffLines += a
			}
			if d, err := strconv.Atoi(fields[1]); err == nil {
				diffLines += d
			}
		}
	}
	return files, diffLines, nil
}

type releaseQualifyDoc struct {
	Schema      string                   `json:"schema"`
	HubRepo     string                   `json:"hub_repo,omitempty"`
	Layer       string                   `json:"layer"`
	Readiness   releaseplan.Readiness    `json:"readiness"`
	QA          *releaseqa.Report        `json:"qa,omitempty"`
	TierA       *releasegolden.RunReport `json:"tier_a,omitempty"`
	TierB       *releasegolden.RunReport `json:"tier_b,omitempty"`
	Posted      bool                     `json:"posted,omitempty"`
	HubResponse json.RawMessage          `json:"hub_response,omitempty"`
}

func runReleaseQualify(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(releaseSubcommand + " " + releaseQualifyVerb)
	var (
		hubRepo, planID, component, rcTag, layer, dataset string
		baseRef, rcEndpointURL, rcProbeToken              string
		rcProbeTokenFile, readinessOut                    string
		rcBin, rcServerBin, model, modelTier, provider    string
		pi, keyEnv                                        string
		cycle, maxTasks, parallel                         int
		timeout                                           time.Duration
		maxCostUSD                                        float64
		approve, post, unsafeNoSandbox                    bool
	)
	f.fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (required with --post unless configured)")
	f.fs.StringVar(&planID, "plan", "", "release plan id")
	f.fs.StringVar(&component, "component", "", "component name")
	f.fs.StringVar(&rcTag, "rc-tag", "", "RC prerelease tag (e.g. v0.19.0-rc.1.abc1234)")
	f.fs.IntVar(&cycle, "cycle", 1, "RC qualification cycle number (1..max_rc_cycles)")
	f.fs.StringVar(&layer, "layer", "1", "qualification layer: 1, 2, or all")
	f.fs.StringVar(&dataset, "dataset", "", "golden regression dataset dir (default: [release.pipeline].golden_dataset_dir)")
	f.fs.StringVar(&baseRef, "base", "", "base git ref / last stable tag for Layer 2 diff-scoped qa-breaker QA")
	f.fs.StringVar(&rcEndpointURL, "rc-endpoint-url", "", "booted RC sandbox endpoint URL for Layer 2 qa-breaker QA")
	f.fs.StringVar(&rcProbeToken, "rc-probe-token", "", "ephemeral bearer token for the booted RC endpoint")
	f.fs.StringVar(&rcProbeTokenFile, "rc-probe-token-file", "", "path to file holding the ephemeral bearer token for the booted RC endpoint")
	f.fs.StringVar(&readinessOut, "readiness-out", "", "optional path to write the lotan.release.readiness/v1 JSON attestation")
	f.fs.StringVar(&rcBin, "rc-bin", "", "path to RC lotan binary (exported as LOTAN_RC_BIN)")
	f.fs.StringVar(&rcServerBin, "rc-server-bin", "", "path to RC lotan-server binary (exported as LOTAN_RC_SERVER_BIN)")
	f.fs.BoolVar(&approve, "approve-model-run", false, "operator approves spending model calls (required for layer 2 or all)")
	f.fs.DurationVar(&timeout, "timeout", 0, "wall-clock cap for Layer 2 qa-breaker QA + Tier B (<=15m; 0 uses configured default)")
	f.fs.Float64Var(&maxCostUSD, "max-cost-usd", 0, "fail-closed USD spend cap for Layer 2 qa-breaker / Tier B")
	f.fs.IntVar(&maxTasks, "max-tasks", 0, "maximum Tier B tasks to run (0 uses configured default)")
	f.fs.StringVar(&model, "model", "", "<provider>/<model> route for Layer 2 qa-breaker / Tier B")
	f.fs.StringVar(&modelTier, "model-tier", "", "tier-ladder tier for Layer 2 qa-breaker / Tier B (default: capable)")
	f.fs.StringVar(&provider, "provider", "", "provider for --model-tier")
	f.fs.StringVar(&pi, "pi", "pi", "the pi executable for Layer 2 qa-breaker / Tier B")
	f.fs.StringVar(&keyEnv, "api-key-env", "", "environment variable holding the provider API key")
	f.fs.IntVar(&parallel, "parallel", 4, "Tier B trials run at once (1-8)")
	f.fs.BoolVar(&unsafeNoSandbox, "unsafe-no-sandbox", false, "run Layer 2 trials without OS sandboxing")
	f.fs.BoolVar(&post, "post", false, "post the lotan.release.readiness/v1 attestation to lotan-server")
	if code, ok := releaseParseFlags(f, argv, stdout, stderr); !ok {
		return code
	}

	switch layer {
	case "1", "2", "all":
	default:
		scrubbedPrintf(stderr, "%s: release qualify: --layer %q must be 1, 2, or all\n", config.Program, layer)
		return exitUsage
	}
	needsModel := layer == "2" || layer == "all"
	if needsModel && !approve {
		scrubbedPrintf(stderr, "%s: release qualify: layer %s calls a model; pass --approve-model-run once the operator approves\n", config.Program, layer)
		return exitUsage
	}

	repoRoot := benchRepo(opts)
	pipeline, err := resolveReleasePipelineConfig(repoRoot)
	if err != nil {
		return admissionError(stderr, err)
	}
	if cycle < 1 || cycle > pipeline.MaxRCCycles.Value {
		scrubbedPrintf(stderr, "%s: release qualify: --cycle %d must be within [1, %d]\n", config.Program, cycle, pipeline.MaxRCCycles.Value)
		return exitUsage
	}

	headSHA := ""
	if repoRoot != "" {
		if sha, ok := runGit("-C", repoRoot, "rev-parse", "HEAD"); ok {
			headSHA = strings.TrimSpace(sha)
		}
	}
	if headSHA == "" {
		headSHA = "0000000000000000000000000000000000000000"
	}

	dsDir := resolveGoldenDatasetDir(repoRoot, dataset, pipeline)
	if _, err := os.Stat(dsDir); err != nil {
		return admissionError(stderr, fmt.Errorf("release qualify: golden dataset %q: %w", dsDir, err))
	}
	loadedDS, issues := benchValidated(dsDir, repoRoot)
	if loadedDS == nil {
		return benchInvalid(dsDir, issues, stderr)
	}

	var (
		validatedEndpoint string
		probeToken        string
		agenticCap        time.Duration
		l2Cfg             config.Config
		effMaxTasks       int
		effMaxCost        float64
		effModelTier      string
		qaBinding         bench.ModelBinding
		qaKeys            map[string]string
		qaHostDir         string
		l2Prices          *pricing.PriceTable
	)
	if needsModel {
		if timeout < 0 || timeout > releaseqa.MaxTimeout {
			return admissionError(stderr, fmt.Errorf("release qualify: --timeout %v must be within (0, %v]", timeout, releaseqa.MaxTimeout))
		}
		if maxCostUSD < 0 || math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) {
			return admissionError(stderr, errors.New("release qualify: --max-cost-usd must be a finite amount >= 0"))
		}
		validatedEndpoint, err = releaseqa.ValidateEndpointURL(rcEndpointURL)
		if err != nil {
			return admissionError(stderr, err)
		}
		probeToken, err = resolveRCProbeToken(rcProbeToken, rcProbeTokenFile)
		if err != nil {
			return admissionError(stderr, err)
		}
		if probeToken == "" {
			return admissionError(stderr, errors.New("release qualify: ephemeral RC probe token (--rc-probe-token or --rc-probe-token-file) is required for layer 2 qa-breaker QA"))
		}
		if timeout > 0 {
			agenticCap = timeout
		} else {
			agenticCap = time.Duration(pipeline.AgenticTimeoutMinutes.Value) * time.Minute
			if agenticCap <= 0 || agenticCap > releaseqa.MaxTimeout {
				agenticCap = releaseqa.MaxTimeout
			}
		}
		l2Cfg, err = resolveConfig(opts)
		if err != nil {
			return admissionError(stderr, err)
		}
		effMaxTasks = maxTasks
		if effMaxTasks == 0 {
			effMaxTasks = pipeline.TierBMaxTasks.Value
		}
		effMaxCost = maxCostUSD
		if effMaxCost == 0 {
			if l2Cfg.ReleasePipeline.GoldenMaxCostUSD > 0 {
				effMaxCost = l2Cfg.ReleasePipeline.GoldenMaxCostUSD
			} else {
				effMaxCost = pipeline.TierBMaxCostUSD.Value
			}
		}
		effModel := model
		effModelTier = modelTier
		if effModel == "" && effModelTier == "" {
			if l2Cfg.ReleasePipeline.GoldenModel != "" {
				effModel = l2Cfg.ReleasePipeline.GoldenModel
			} else {
				effModelTier = "capable"
			}
		}
		var (
			qaCode int
			ok     bool
		)
		qaBinding, qaKeys, qaHostDir, qaCode, ok = resolveLayer2ModelAuth(l2Cfg, effModel, effModelTier, provider, keyEnv, approve, stderr)
		if !ok {
			return qaCode
		}
		l2Prices, err = benchPrices(l2Cfg.RepoRoot)
		if err != nil {
			return admissionError(stderr, err)
		}
		if err := releaseqa.ValidateCostCap(l2Prices, qaBinding.Model, effMaxCost); err != nil {
			return admissionError(stderr, err)
		}
		if _, err := releaseqa.ValidateBaseRef(l2Cfg.RepoRoot, baseRef, headSHA); err != nil {
			return admissionError(stderr, err)
		}
	}

	readiness := releaseplan.Readiness{
		Schema:      releaseplan.ReadinessSchemaV1,
		HeadSHA:     headSHA,
		RCTag:       rcTag,
		PlanID:      planID,
		Component:   component,
		Cycle:       cycle,
		Layer1:      "skipped",
		Layer2:      "skipped",
		GoldenTierA: "skipped",
		GoldenTierB: "skipped",
		Verdict:     releaseplan.StatusPassed,
	}
	doc := releaseQualifyDoc{
		Schema: releaseQualifySchema,
		Layer:  layer,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if layer == "1" || layer == "all" {
		l1Start := time.Now()
		tierATimeout := time.Duration(pipeline.TierATimeoutMinutes.Value) * time.Minute
		rep, err := releasegolden.RunTierA(ctx, loadedDS, releasegolden.TierAOptions{
			RepoRoot:    repoRoot,
			RCBin:       rcBin,
			RCServerBin: rcServerBin,
			RCVersion:   rcTag,
			RCSHA:       headSHA,
			Timeout:     tierATimeout,
			Progress:    stderr,
		})
		if err != nil {
			return admissionError(stderr, err)
		}
		doc.TierA = &rep
		switch {
		case rep.TasksTotal == 0:
			scrubbedPrintf(stderr, "%s: release qualify: no active tier A golden tasks in %s\n", config.Program, dsDir)
			readiness.GoldenTierA = "skipped"
			readiness.Layer1 = releaseplan.StatusFailed
			readiness.Verdict = releaseplan.StatusFailed
		case rep.Status == releasegolden.RunStatusPassed:
			readiness.GoldenTierA = releaseplan.StatusPassed
			readiness.Layer1 = releaseplan.StatusPassed
		default:
			readiness.GoldenTierA = releaseplan.StatusFailed
			readiness.Layer1 = releaseplan.StatusFailed
			readiness.Verdict = releaseplan.StatusFailed
		}
		readiness.Layer1DurationMS = time.Since(l1Start).Milliseconds()
	}

	if needsModel {
		l2Start := time.Now()
		l2Ctx, l2Cancel := context.WithTimeout(ctx, agenticCap)
		defer l2Cancel()

		qaRunner := newBenchRunner(pi, qaKeys, qaHostDir, unsafeNoSandbox)
		qaRep, err := releaseqa.Run(l2Ctx, releaseqa.Options{
			ApproveModelRun:     approve,
			Runner:              qaRunner,
			Model:               qaBinding.Model,
			Thinking:            qaBinding.Thinking,
			RepoRoot:            l2Cfg.RepoRoot,
			BaseRef:             baseRef,
			HeadSHA:             headSHA,
			RCEndpointURL:       validatedEndpoint,
			RCProbeToken:        probeToken,
			ReadinessOutputPath: readinessOut,
			Timeout:             agenticCap,
			MaxCostUSD:          effMaxCost,
			Prices:              l2Prices,
		})
		if err != nil {
			return admissionError(stderr, err)
		}
		doc.QA = &qaRep
		readiness.GoldenCostUSD += qaRep.CostUSD

		remainingCost := effMaxCost - qaRep.CostUSD
		if effMaxCost > 0 && remainingCost <= 0 {
			scrubbedPrintf(stderr, "%s: release qualify: layer 2 USD budget exhausted ($%.4f / $%.4f); marking Tier B failed\n",
				config.Program, qaRep.CostUSD, effMaxCost)
			readiness.GoldenTierB = releaseplan.StatusFailed
		} else {
			tierBMaxCost := remainingCost
			if tierBMaxCost < 0 {
				tierBMaxCost = 0
			}
			rep, code, ok := executeGoldenTierB(l2Ctx, loadedDS, l2Cfg, goldenTierBParams{
				approve:         approve,
				model:           qaBinding.Model,
				modelTier:       effModelTier,
				provider:        provider,
				pi:              pi,
				keyEnv:          keyEnv,
				changedFiles:    qaRep.ChangedFiles,
				maxTasks:        effMaxTasks,
				maxCostUSD:      tierBMaxCost,
				repeats:         releasegolden.DefaultTierBRepeats,
				parallel:        parallel,
				unsafeNoSandbox: unsafeNoSandbox,
				gitSHA:          headSHA,
			}, stderr)
			if !ok {
				return code
			}
			doc.TierB = &rep
			readiness.GoldenCostUSD += rep.CostUSD
			switch {
			case rep.Status == releasegolden.RunStatusSkipped || rep.TasksTotal == 0:
				readiness.GoldenTierB = "skipped"
			case rep.Status == releasegolden.RunStatusPassed:
				readiness.GoldenTierB = releaseplan.StatusPassed
			default:
				readiness.GoldenTierB = releaseplan.StatusFailed
			}
		}

		readiness.Layer2 = deriveLayer2Status(qaRep.Status, readiness.GoldenTierB)
		if readiness.Layer2 != releaseplan.StatusPassed {
			readiness.Verdict = releaseplan.StatusFailed
		}
		readiness.Layer2DurationMS = time.Since(l2Start).Milliseconds()
	}

	doc.Readiness = readiness
	if strings.TrimSpace(readinessOut) != "" {
		raw, err := json.MarshalIndent(readiness, "", "  ")
		if err != nil {
			return admissionError(stderr, fmt.Errorf("release qualify: marshal readiness: %w", err))
		}
		if err := os.WriteFile(readinessOut, append(raw, '\n'), 0o644); err != nil {
			return admissionError(stderr, fmt.Errorf("release qualify: write --readiness-out %q: %w", readinessOut, err))
		}
	}
	if post {
		repoID, err := resolveReleaseHubRepo(hubRepo, opts)
		if err != nil {
			return admissionError(stderr, err)
		}
		client, err := newSupervisorActionClient(stderr)
		if err != nil {
			return admissionError(stderr, err)
		}
		postCtx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
		defer cancel()
		raw, err := client.call(postCtx, serverAction{
			method: "POST",
			path:   releaseHubPath(repoID, "release-qualifications"),
			body: map[string]any{
				"planId":      readiness.PlanID,
				"headSha":     readiness.HeadSHA,
				"rcTag":       readiness.RCTag,
				"component":   readiness.Component,
				"cycle":       readiness.Cycle,
				"attestation": readiness,
			},
		})
		if err != nil {
			return releaseHubFailure(err, f.json(opts), stdout, stderr)
		}
		doc.HubRepo = repoID
		doc.Posted = true
		doc.HubResponse = json.RawMessage(raw)
	}

	text := fmt.Sprintf("release qualify (%s): verdict=%s head=%s layer1=%s layer2=%s tierA=%s tierB=%s\n",
		layer, readiness.Verdict, shortSHA(readiness.HeadSHA), readiness.Layer1, readiness.Layer2, readiness.GoldenTierA, readiness.GoldenTierB)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	if readiness.Verdict != releaseplan.StatusPassed {
		return exitTickFailed
	}
	return exitOK
}

type releaseStatusDoc struct {
	Schema         string                           `json:"schema"`
	HubRepo        string                           `json:"hub_repo,omitempty"`
	PipelineConfig *lifecycleconfig.ReleasePipeline `json:"pipeline_config,omitempty"`
	Plans          json.RawMessage                  `json:"plans,omitempty"`
	Qualifications json.RawMessage                  `json:"qualifications,omitempty"`
	Promotions     json.RawMessage                  `json:"promotions,omitempty"`
}

func runReleaseStatus(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(releaseSubcommand + " " + releaseStatusVerb)
	var hubRepo, component string
	f.fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (e.g. owner/repo)")
	f.fs.StringVar(&component, "component", "", "filter release plans by component")
	if code, ok := releaseParseFlags(f, argv, stdout, stderr); !ok {
		return code
	}

	doc := releaseStatusDoc{Schema: releaseStatusSchema}
	if repoRoot := benchRepo(opts); repoRoot != "" {
		pipeline, err := resolveReleasePipelineConfig(repoRoot)
		if err != nil {
			return admissionError(stderr, err)
		}
		doc.PipelineConfig = &pipeline
	}

	explicitRepo := strings.TrimSpace(hubRepo) != ""
	repoID, repoErr := resolveReleaseHubRepo(hubRepo, opts)
	client, clientErr := newSupervisorActionClient(stderr)
	if explicitRepo {
		if repoErr != nil {
			return admissionError(stderr, repoErr)
		}
		if clientErr != nil {
			return admissionError(stderr, clientErr)
		}
	}
	if repoErr == nil && clientErr == nil {
		doc.HubRepo = repoID
		ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
		defer cancel()
		plansPath := releaseHubPath(repoID, "release-plans")
		if component != "" {
			plansPath += "?component=" + url.QueryEscape(component)
		}
		plans, err := client.call(ctx, serverAction{method: "GET", path: plansPath})
		if err != nil {
			return releaseHubFailure(err, f.json(opts), stdout, stderr)
		}
		quals, err := client.call(ctx, serverAction{method: "GET", path: releaseHubPath(repoID, "release-qualifications")})
		if err != nil {
			return releaseHubFailure(err, f.json(opts), stdout, stderr)
		}
		promos, err := client.call(ctx, serverAction{method: "GET", path: releaseHubPath(repoID, "release-promotions")})
		if err != nil {
			return releaseHubFailure(err, f.json(opts), stdout, stderr)
		}
		doc.Plans = json.RawMessage(plans)
		doc.Qualifications = json.RawMessage(quals)
		doc.Promotions = json.RawMessage(promos)
	}

	var text strings.Builder
	if doc.HubRepo != "" {
		fmt.Fprintf(&text, "release status (%s)\n", doc.HubRepo)
	} else {
		text.WriteString("release status (local)\n")
	}
	if doc.PipelineConfig != nil {
		fmt.Fprintf(&text, "  archetype=%s deterministic_cap=%dm agentic_cap=%dm max_rc_cycles=%d golden_dataset=%s\n",
			doc.PipelineConfig.Archetype.Value,
			doc.PipelineConfig.DeterministicTimeoutMinutes.Value,
			doc.PipelineConfig.AgenticTimeoutMinutes.Value,
			doc.PipelineConfig.MaxRCCycles.Value,
			doc.PipelineConfig.GoldenDatasetDir.Value)
	}
	if !evalEmit(f.json(opts), doc, text.String(), stdout, stderr) {
		return exitError
	}
	return exitOK
}

type releasePromoteDoc struct {
	Schema  string          `json:"schema"`
	HubRepo string          `json:"hub_repo"`
	PlanID  string          `json:"plan_id"`
	HeadSHA string          `json:"head_sha,omitempty"`
	Note    string          `json:"note,omitempty"`
	Result  json.RawMessage `json:"result"`
}

func runReleasePromote(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(releaseSubcommand + " " + releasePromoteVerb)
	var hubRepo, planID, headSHA, note string
	f.fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (required)")
	f.fs.StringVar(&planID, "plan", "", "release plan id (required)")
	f.fs.StringVar(&headSHA, "head-sha", "", "optional commit SHA to promote (defaults to plan RC head)")
	f.fs.StringVar(&note, "note", "", "optional promotion note")
	if code, ok := releaseParseFlags(f, argv, stdout, stderr); !ok {
		return code
	}
	if strings.TrimSpace(hubRepo) == "" {
		return refuseUsage(stderr, "release promote: --hub-repo is required", releaseUsage)
	}
	if strings.TrimSpace(planID) == "" {
		return refuseUsage(stderr, "release promote: --plan is required", releaseUsage)
	}
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return admissionError(stderr, err)
	}
	headSHA = strings.TrimSpace(headSHA)
	body := map[string]string{"note": note}
	if headSHA != "" {
		body["headSha"] = headSHA
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := client.call(ctx, serverAction{
		method: "POST",
		path:   releaseHubPath(hubRepo, "release-plans", planID, "promote"),
		body:   body,
	})
	if err != nil {
		return releaseHubFailure(err, f.json(opts), stdout, stderr)
	}
	doc := releasePromoteDoc{
		Schema:  releasePromoteSchema,
		HubRepo: hubRepo,
		PlanID:  planID,
		HeadSHA: headSHA,
		Note:    note,
		Result:  json.RawMessage(raw),
	}
	text := fmt.Sprintf("promoted release plan %s (%s)\n", planID, hubRepo)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

type releaseWaiveDoc struct {
	Schema  string          `json:"schema"`
	HubRepo string          `json:"hub_repo"`
	QualID  string          `json:"qual_id"`
	HeadSHA string          `json:"head_sha"`
	Reason  string          `json:"reason"`
	Result  json.RawMessage `json:"result"`
}

func runReleaseWaive(argv []string, opts options, stdout, stderr io.Writer) int {
	f := newSkillFlags(releaseSubcommand + " " + releaseWaiveVerb)
	var hubRepo, qualID, headSHA, reason string
	f.fs.StringVar(&hubRepo, "hub-repo", "", "hub repository id (required)")
	f.fs.StringVar(&qualID, "qual", "", "qualification id (required)")
	f.fs.StringVar(&headSHA, "head-sha", "", "commit SHA pinned by the waiver (required)")
	f.fs.StringVar(&reason, "reason", "", "audit reason for the waiver (required, <=1024B)")
	if code, ok := releaseParseFlags(f, argv, stdout, stderr); !ok {
		return code
	}
	if strings.TrimSpace(hubRepo) == "" {
		return refuseUsage(stderr, "release waive: --hub-repo is required", releaseUsage)
	}
	if strings.TrimSpace(qualID) == "" {
		return refuseUsage(stderr, "release waive: --qual is required", releaseUsage)
	}
	if strings.TrimSpace(headSHA) == "" {
		return refuseUsage(stderr, "release waive: --head-sha is required", releaseUsage)
	}
	if strings.TrimSpace(reason) == "" {
		return refuseUsage(stderr, "release waive: --reason is required", releaseUsage)
	}
	if len(reason) > releaseMaxWaiverReasonBytes {
		return refuseUsage(stderr, fmt.Sprintf("release waive: --reason exceeds %d bytes", releaseMaxWaiverReasonBytes), releaseUsage)
	}
	client, err := newSupervisorActionClient(stderr)
	if err != nil {
		return admissionError(stderr, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorActionTimeout)
	defer cancel()
	raw, err := client.call(ctx, serverAction{
		method: "POST",
		path:   releaseHubPath(hubRepo, "release-qualifications", qualID, "waive"),
		body:   map[string]string{"headSha": headSHA, "reason": reason},
	})
	if err != nil {
		return releaseHubFailure(err, f.json(opts), stdout, stderr)
	}
	doc := releaseWaiveDoc{
		Schema:  releaseWaiveSchema,
		HubRepo: hubRepo,
		QualID:  qualID,
		HeadSHA: headSHA,
		Reason:  reason,
		Result:  json.RawMessage(raw),
	}
	text := fmt.Sprintf("waived qualification %s for %s (%s)\n", qualID, shortSHA(headSHA), hubRepo)
	if !evalEmit(f.json(opts), doc, text, stdout, stderr) {
		return exitError
	}
	return exitOK
}

func releaseParseFlags(f *skillFlags, argv []string, stdout, stderr io.Writer) (int, bool) {
	if code, ok := parseSubcommand(f.fs, argv, releaseUsage, stdout, stderr); !ok {
		return code, false
	}
	return refuseExtras(f.fs, 0, releaseUsage, stderr)
}

func releaseHubPath(repoID string, tail ...string) string {
	p := "/api/v1/repos/" + url.PathEscape(repoID)
	for _, seg := range tail {
		p += "/" + url.PathEscape(seg)
	}
	return p
}

func releaseHubFailure(err error, asJSON bool, stdout, stderr io.Writer) int {
	var he *hubActionError
	if errors.As(err, &he) {
		scrubbedPrintf(stderr, "%s: %v\n", config.Program, he)
		if asJSON && len(he.body) > 0 {
			_, _ = stdout.Write(he.body)
			if he.body[len(he.body)-1] != '\n' {
				_, _ = io.WriteString(stdout, "\n")
			}
		}
		return exitTickFailed
	}
	return admissionError(stderr, err)
}

func resolveReleaseHubRepo(explicit string, opts options) (string, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		return id, nil
	}
	if cfg, err := resolveConfig(opts); err == nil {
		if id := strings.TrimSpace(cfg.ReleasePipeline.HubRepoID); id != "" {
			return id, nil
		}
		if id, err := hubRepoIDFor(cfg); err == nil && id != "" {
			return id, nil
		}
	}
	return "", errors.New("hub repository id is required (pass --hub-repo or set [release_pipeline] hub_repo_id)")
}

func resolveReleasePipelineConfig(repoRoot string) (lifecycleconfig.ReleasePipeline, error) {
	if repoRoot == "" {
		return lifecycleconfig.ResolveReleasePipelineLayered(lifecycleconfig.ResolveOptions{})
	}
	lcOpts, err := config.LifecycleOptions(repoRoot)
	if err != nil {
		return lifecycleconfig.ReleasePipeline{}, err
	}
	return lifecycleconfig.ResolveReleasePipelineLayered(lcOpts)
}

func resolveGoldenDatasetDir(repoRoot, explicit string, pipeline lifecycleconfig.ReleasePipeline) string {
	if d := strings.TrimSpace(explicit); d != "" {
		return d
	}
	d := strings.TrimSpace(pipeline.GoldenDatasetDir.Value)
	if d == "" {
		d = releaseDefaultGoldenDataset
	}
	d = filepath.FromSlash(d)
	if repoRoot != "" && !filepath.IsAbs(d) {
		return filepath.Join(repoRoot, d)
	}
	return d
}

func deriveLayer2Status(qaStatus, tierBStatus string) string {
	if qaStatus != releaseqa.StatusPassed {
		return releaseplan.StatusFailed
	}
	if tierBStatus == releaseplan.StatusFailed {
		return releaseplan.StatusFailed
	}
	return releaseplan.StatusPassed
}

func resolveRCProbeToken(inline, filePath string) (string, error) {
	inline = strings.TrimSpace(inline)
	filePath = strings.TrimSpace(filePath)
	if inline != "" && filePath != "" {
		return "", errors.New("release qualify: --rc-probe-token and --rc-probe-token-file cannot be combined")
	}
	if filePath != "" {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			return "", fmt.Errorf("release qualify: read --rc-probe-token-file %q: %w", filePath, err)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("release qualify: --rc-probe-token-file %q is empty", filePath)
		}
		return tok, nil
	}
	return inline, nil
}

func resolveLayer2ModelAuth(
	cfg config.Config, model, modelTier, provider, keyEnv string, approve bool, stderr io.Writer,
) (bench.ModelBinding, map[string]string, string, int, bool) {
	var ladder *tierladder.Ladder
	if modelTier != "" {
		l, err := tierladder.Load(cfg.RepoRoot)
		if err != nil {
			return bench.ModelBinding{}, nil, "", admissionError(stderr, err), false
		}
		ladder = l
	}
	binding, err := bench.Bind(ladder, bench.BindRequest{Tier: modelTier, Provider: provider, Model: model})
	if err != nil {
		return bench.ModelBinding{}, nil, "", admissionError(stderr, err), false
	}
	var hostDir string
	keys, err := bench.APIKeys(binding.Provider, keyEnv, os.Getenv)
	if err != nil {
		if keyEnv != "" {
			return bench.ModelBinding{}, nil, "", admissionError(stderr, err), false
		}
		var ok bool
		hostDir, ok = evalHostLoginWithFlag("release qualify", "--api-key-env", approve, nil, stderr)
		if !ok {
			return bench.ModelBinding{}, nil, "", exitUsage, false
		}
		if hostDir == "" {
			return bench.ModelBinding{}, nil, "", admissionError(stderr, err), false
		}
		keys = nil
	}
	return binding, keys, hostDir, exitOK, true
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
