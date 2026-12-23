package releaseqa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/releaseplan"
)

const (
	// ReportSchema is the schema id of a Layer 2 qa-breaker RC QA report.
	ReportSchema = "lotan.release.qa.run/v1"

	// DefaultTimeout is the default wall-clock cap for Layer 2 qa-breaker QA.
	DefaultTimeout = 15 * time.Minute
	// MaxTimeout is the hard wall-clock ceiling for Layer 2 qa-breaker QA.
	MaxTimeout = 15 * time.Minute

	// StatusPassed indicates qa-breaker completed cleanly with zero must-fix
	// findings and left the repository working tree untouched.
	StatusPassed = "passed"
	// StatusFailed indicates a must-fix finding, dirty working tree, timeout,
	// budget overrun, or invalid/unparseable agent verdict.
	StatusFailed = "failed"

	// SeverityMustFix blocks RC qualification.
	SeverityMustFix = "must-fix"
	// SeverityAdvisory records a non-blocking observation.
	SeverityAdvisory = "advisory"

	defaultPersonaRelPath = ".lotan/personas/qa-breaker.md"
	maxDiffFixtureBytes   = 256 << 10
	maxSpecFixtureBytes   = 32 << 10
)

var stableSemverTagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// Finding is one structured finding emitted by qa-breaker.
type Finding struct {
	ID        string `yaml:"id" json:"id"`
	Severity  string `yaml:"severity" json:"severity"`
	Location  string `yaml:"location" json:"location,omitempty"`
	Invariant string `yaml:"invariant" json:"invariant,omitempty"`
	Repro     string `yaml:"repro" json:"repro,omitempty"`
	Observed  string `yaml:"observed" json:"observed,omitempty"`
	Expected  string `yaml:"expected" json:"expected,omitempty"`
}

// Report is the lotan.release.qa.run/v1 document returned by Run.
type Report struct {
	Schema              string                   `json:"schema"`
	Status              string                   `json:"status"`
	BaseRef             string                   `json:"base_ref"`
	HeadSHA             string                   `json:"head_sha"`
	RCEndpointURL       string                   `json:"rc_endpoint_url"`
	ReadinessOutputPath string                   `json:"readiness_output_path,omitempty"`
	ChangedFiles        []string                 `json:"changed_files"`
	Risk                *releaseplan.RiskProfile `json:"risk,omitempty"`
	AffectedSpecs       []string                 `json:"affected_specs,omitempty"`
	DirtyTree           bool                     `json:"dirty_tree,omitempty"`
	Findings            []Finding                `json:"findings"`
	WallMS              int64                    `json:"wall_ms"`
	CostUSD             float64                  `json:"cost_usd"`
	Error               string                   `json:"error,omitempty"`
}

// Options configures Run.
type Options struct {
	// ApproveModelRun must be true; otherwise Run refuses with
	// evalcore.ErrRefused without starting any model call.
	ApproveModelRun bool
	// Runner executes the isolated qa-breaker trial.
	Runner evalcore.Runner
	// Model is the resolved Pi route (<provider>/<model>).
	Model string
	// Thinking is the optional reasoning effort passed to Pi.
	Thinking string
	// RepoRoot is the checked-out repository root. Read-only: verified via
	// git status --porcelain before and after the run.
	RepoRoot string
	// BaseRef is the last stable tag or commit for the diff range
	// <BaseRef>..<HeadSHA>. When empty, Run resolves the latest stable vX.Y.Z
	// tag reachable from <HeadSHA>^ (falling back to <HeadSHA>~1).
	BaseRef string
	// HeadSHA is the RC commit SHA. When empty, resolved from HEAD.
	HeadSHA string
	// RCEndpointURL is the booted RC sandbox endpoint URL (required).
	RCEndpointURL string
	// RCProbeToken is the ephemeral bearer token for the booted RC (required).
	RCProbeToken string
	// ReadinessOutputPath is the optional path for the lotan.release.readiness/v1
	// attestation document, included in the isolated brief.
	ReadinessOutputPath string
	// RiskProfile is the active ReleasePlan risk breakdown; computed from the
	// diff when nil.
	RiskProfile *releaseplan.RiskProfile
	// AffectedSpecs overrides discovered OpenSpec files when non-empty.
	AffectedSpecs []string
	// PersonaFile overrides <RepoRoot>/.lotan/personas/qa-breaker.md when set.
	PersonaFile string
	// Timeout bounds the qa-breaker run (0 defaults to DefaultTimeout = 15m;
	// values > MaxTimeout or < 0 are refused).
	Timeout time.Duration
	// MaxCostUSD caps USD spend for the qa-breaker run (0 disables cap;
	// negative/NaN/Inf is refused).
	MaxCostUSD float64
	// Prices computes USD spend from trial token usage when non-nil.
	Prices *pricing.PriceTable
	// Now overrides the clock for deterministic tests when non-nil.
	Now func() time.Time
}

// Run executes a context-isolated, repo-read-only, diff-scoped qa-breaker RC QA
// run against the booted RC endpoint under the <=15m cap.
func Run(ctx context.Context, opts Options) (Report, error) {
	if !opts.ApproveModelRun {
		return Report{}, evalcore.Refusef("layer 2 qa-breaker RC QA calls a model; pass --approve-model-run once the operator approves")
	}
	if opts.Runner == nil {
		return Report{}, evalcore.Refusef("qa-breaker runner is required")
	}
	if strings.TrimSpace(opts.RepoRoot) == "" {
		return Report{}, evalcore.Refusef("repository root is required")
	}
	endpoint, err := ValidateEndpointURL(opts.RCEndpointURL)
	if err != nil {
		return Report{}, err
	}
	token := strings.TrimSpace(opts.RCProbeToken)
	if token == "" {
		return Report{}, evalcore.Refusef("ephemeral RC probe token is required for layer 2 qa-breaker QA")
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	if timeout < 0 || timeout > MaxTimeout {
		return Report{}, evalcore.Refusef("layer 2 qa-breaker timeout %v must be within (0, %v]", timeout, MaxTimeout)
	}
	if opts.MaxCostUSD < 0 || math.IsNaN(opts.MaxCostUSD) || math.IsInf(opts.MaxCostUSD, 0) {
		return Report{}, evalcore.Refusef("--max-cost-usd must be a finite amount >= 0")
	}

	repoRoot, err := filepath.Abs(opts.RepoRoot)
	if err != nil {
		return Report{}, evalcore.Refusef("repository root %q: %v", opts.RepoRoot, err)
	}
	personaPath := strings.TrimSpace(opts.PersonaFile)
	if personaPath == "" {
		personaPath = filepath.Join(repoRoot, filepath.FromSlash(defaultPersonaRelPath))
	}
	info, err := os.Stat(personaPath)
	if err != nil || !info.Mode().IsRegular() {
		return Report{}, evalcore.Refusef("qa-breaker persona file %q is missing or not a regular file", personaPath)
	}

	headSHA, err := resolveHeadSHA(repoRoot, opts.HeadSHA)
	if err != nil {
		return Report{}, err
	}
	baseRef, err := resolveBaseRef(repoRoot, opts.BaseRef, headSHA)
	if err != nil {
		return Report{}, err
	}

	diffText, changedFiles, diffLines, err := buildDiffInputs(repoRoot, baseRef, headSHA)
	if err != nil {
		return Report{}, err
	}
	risk := opts.RiskProfile
	if risk == nil {
		scored := releaseplan.ScoreCandidate(releaseplan.Candidate{
			ChangedFiles: changedFiles,
			DiffLines:    diffLines,
		})
		risk = &scored
	}
	specPaths, specsBody := collectAffectedSpecs(repoRoot, changedFiles, opts.AffectedSpecs)

	// Record repository working tree state and HEAD before running qa-breaker
	// so we can verify read-only enforcement after exit.
	beforeStatus, err := gitStatusPorcelain(repoRoot)
	if err != nil {
		return Report{}, fmt.Errorf("releaseqa: pre-run git status: %w", err)
	}
	beforeHEAD, err := runGitCmd(repoRoot, "rev-parse", "HEAD")
	if err != nil {
		return Report{}, fmt.Errorf("releaseqa: pre-run git rev-parse HEAD: %w", err)
	}

	// Allocate isolated ephemeral probe directory strictly under
	// ${TMPDIR:-/tmp}/lotan-rc-qa-XXXXXX and clean it up on exit.
	probeDir, err := os.MkdirTemp("", "lotan-rc-qa-")
	if err != nil {
		return Report{}, fmt.Errorf("releaseqa: create probe dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(probeDir) }()

	// Write strictly isolated context fixtures (never builder transcripts, PR
	// chatter, or build logs).
	briefDir, err := os.MkdirTemp("", "lotan-rc-qa-brief-")
	if err != nil {
		return Report{}, fmt.Errorf("releaseqa: create brief dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(briefDir) }()

	diffPath := filepath.Join(briefDir, "rc.diff")
	if err := os.WriteFile(diffPath, []byte(diffText), 0o600); err != nil {
		return Report{}, fmt.Errorf("releaseqa: write diff fixture: %w", err)
	}
	riskBytes, err := json.MarshalIndent(risk, "", "  ")
	if err != nil {
		return Report{}, fmt.Errorf("releaseqa: encode risk profile: %w", err)
	}
	riskPath := filepath.Join(briefDir, "release-plan-risk.json")
	if err := os.WriteFile(riskPath, append(riskBytes, '\n'), 0o600); err != nil {
		return Report{}, fmt.Errorf("releaseqa: write risk fixture: %w", err)
	}
	specsPath := filepath.Join(briefDir, "affected-specs.md")
	if err := os.WriteFile(specsPath, []byte(specsBody), 0o600); err != nil {
		return Report{}, fmt.Errorf("releaseqa: write specs fixture: %w", err)
	}

	prompt := buildIsolatedPrompt(baseRef, headSHA, endpoint, token, probeDir, opts.ReadinessOutputPath, changedFiles, risk, specPaths)
	spec := evalcore.TrialSpec{
		ID:                     "rc-qa-" + shortSHA(headSHA),
		Prompt:                 prompt,
		Model:                  opts.Model,
		Thinking:               opts.Thinking,
		Timeout:                timeout,
		AppendSystemPromptFile: personaPath,
		// qa-breaker Pi isolation: mask edit/write while keeping bash for ephemeral probes.
		ExcludeTools:     []string{"edit", "write"},
		Secrets:          []string{token},
		BlockedReadPaths: []string{repoRoot},
		Fixtures: []evalcore.Fixture{
			{Rel: "rc.diff", Src: diffPath},
			{Rel: "release-plan-risk.json", Src: riskPath},
			{Rel: "affected-specs.md", Src: specsPath},
		},
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, runErr := opts.Runner.Run(runCtx, spec)
	wallMS := nowFn().Sub(start).Milliseconds()

	afterStatus, statusErr := gitStatusPorcelain(repoRoot)
	afterHEAD, headErr := runGitCmd(repoRoot, "rev-parse", "HEAD")

	rep := Report{
		Schema:              ReportSchema,
		Status:              StatusFailed,
		BaseRef:             baseRef,
		HeadSHA:             headSHA,
		RCEndpointURL:       endpoint,
		ReadinessOutputPath: opts.ReadinessOutputPath,
		ChangedFiles:        nonNilSlice(changedFiles),
		Risk:                risk,
		AffectedSpecs:       nonNilSlice(specPaths),
		Findings:            []Finding{},
		WallMS:              wallMS,
	}

	finalize := func(r Report) (Report, error) {
		maskReport(&r, token)
		return r, nil
	}

	cost, costKnown := trialCostUSD(opts.Prices, opts.Model, out.Usage)
	if costKnown {
		rep.CostUSD = cost
	}

	// Enforce repository read-only invariant first (fail closed on any tree or HEAD mutation).
	if statusErr != nil {
		rep.Error = fmt.Sprintf("post-run git status check failed: %v", statusErr)
		return finalize(rep)
	}
	if headErr != nil {
		rep.Error = fmt.Sprintf("post-run git rev-parse HEAD check failed: %v", headErr)
		return finalize(rep)
	}
	if beforeStatus != afterStatus || strings.TrimSpace(beforeHEAD) != strings.TrimSpace(afterHEAD) {
		rep.DirtyTree = true
		rep.Error = "repository working tree or HEAD changed during qa-breaker run (read-only contract violated)"
		return finalize(rep)
	}
	if runErr != nil {
		rep.Error = fmt.Sprintf("qa-breaker execution failed: %v", runErr)
		return finalize(rep)
	}
	if out.Status != evalcore.StatusOK {
		reason := out.InvalidReason
		if reason == "" {
			reason = string(out.Status)
		}
		if out.Error != "" {
			rep.Error = fmt.Sprintf("qa-breaker trial %s: %s", reason, strings.TrimSpace(out.Error))
		} else {
			rep.Error = fmt.Sprintf("qa-breaker trial did not succeed: %s", reason)
		}
		return finalize(rep)
	}
	if opts.MaxCostUSD > 0 {
		if !costKnown {
			rep.Error = fmt.Sprintf("qa-breaker cost cap $%.4f cannot be enforced: model %q is unpriced", opts.MaxCostUSD, opts.Model)
			return finalize(rep)
		}
		if rep.CostUSD > opts.MaxCostUSD {
			rep.Error = fmt.Sprintf("qa-breaker cost $%.4f exceeded cap $%.4f", rep.CostUSD, opts.MaxCostUSD)
			return finalize(rep)
		}
	}

	verdict, findings, parseErr := ParseVerdict(out.FinalText)
	rep.Findings = nonNilFindings(findings)
	if parseErr != nil {
		rep.Status = StatusFailed
		rep.Error = parseErr.Error()
		return finalize(rep)
	}
	rep.Status = verdict
	if verdict != StatusPassed {
		rep.Error = fmt.Sprintf("qa-breaker reported %d must-fix finding(s)", countMustFix(findings))
	}
	return finalize(rep)
}

// ParseVerdict parses qa-breaker's output contract fail-closed.
//   - "No findings." -> StatusPassed, nil findings.
//   - A YAML block containing `findings:` -> StatusFailed if any finding has
//     severity "must-fix" (or an unknown/empty severity), StatusPassed if all
//     findings are "advisory".
//   - Any other/unparseable output fails closed with an error.
func ParseVerdict(text string) (string, []Finding, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return StatusFailed, nil, errors.New("qa-breaker emitted empty output")
	}
	if isCleanNoFindings(trimmed) {
		return StatusPassed, []Finding{}, nil
	}

	yamlDoc, err := extractFindingsYAML(trimmed)
	if err != nil {
		return StatusFailed, nil, err
	}
	var parsed struct {
		Findings []Finding `yaml:"findings"`
	}
	if err := yaml.Unmarshal([]byte(yamlDoc), &parsed); err != nil {
		return StatusFailed, nil, fmt.Errorf("qa-breaker findings YAML invalid: %w", err)
	}
	if len(parsed.Findings) == 0 {
		return StatusPassed, []Finding{}, nil
	}
	mustFix := 0
	for i := range parsed.Findings {
		sev := strings.ToLower(strings.TrimSpace(parsed.Findings[i].Severity))
		parsed.Findings[i].Severity = sev
		switch sev {
		case SeverityMustFix:
			mustFix++
		case SeverityAdvisory:
		default:
			return StatusFailed, parsed.Findings, fmt.Errorf("qa-breaker finding %q has unrecognized severity %q", parsed.Findings[i].ID, parsed.Findings[i].Severity)
		}
	}
	if mustFix > 0 {
		return StatusFailed, parsed.Findings, nil
	}
	return StatusPassed, parsed.Findings, nil
}

func isCleanNoFindings(trimmed string) bool {
	return strings.EqualFold(trimmed, "No findings.") || strings.EqualFold(trimmed, "No findings")
}

func extractFindingsYAML(text string) (string, error) {
	lines := strings.Split(text, "\n")
	inFence := false
	var fenceBuf []string
	var fencedBlocks []string
	var unfencedFindingsLines []int

	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			if !inFence {
				inFence = true
				fenceBuf = fenceBuf[:0]
			} else {
				inFence = false
				block := strings.Join(fenceBuf, "\n")
				if strings.Contains(block, "findings:") {
					fencedBlocks = append(fencedBlocks, block)
				}
			}
			continue
		}
		if inFence {
			fenceBuf = append(fenceBuf, line)
		} else if strings.HasPrefix(trim, "findings:") {
			unfencedFindingsLines = append(unfencedFindingsLines, i)
		}
	}
	if inFence && strings.Contains(strings.Join(fenceBuf, "\n"), "findings:") {
		return "", errors.New("qa-breaker emitted an unclosed findings code block")
	}

	switch len(fencedBlocks) {
	case 0:
		if len(unfencedFindingsLines) == 0 {
			return "", errors.New("qa-breaker output did not match contract ('No findings.' or YAML findings block)")
		}
		if len(unfencedFindingsLines) > 1 {
			return "", errors.New("qa-breaker emitted multiple findings blocks (ambiguous verdict)")
		}
		return strings.Join(lines[unfencedFindingsLines[0]:], "\n"), nil
	case 1:
		if len(unfencedFindingsLines) > 0 {
			return "", errors.New("qa-breaker emitted multiple findings blocks (ambiguous verdict)")
		}
		return fencedBlocks[0], nil
	default:
		return "", errors.New("qa-breaker emitted multiple findings blocks (ambiguous verdict)")
	}
}

func maskReport(rep *Report, secret string) {
	if secret == "" {
		return
	}
	redact := func(s string) string {
		return strings.ReplaceAll(s, secret, "***")
	}
	rep.Error = redact(rep.Error)
	for i := range rep.Findings {
		f := &rep.Findings[i]
		f.ID = redact(f.ID)
		f.Severity = redact(f.Severity)
		f.Location = redact(f.Location)
		f.Invariant = redact(f.Invariant)
		f.Repro = redact(f.Repro)
		f.Observed = redact(f.Observed)
		f.Expected = redact(f.Expected)
	}
}

func countMustFix(findings []Finding) int {
	n := 0
	for _, f := range findings {
		if f.Severity == SeverityMustFix {
			n++
		}
	}
	return n
}

// ValidateEndpointURL checks that raw is a non-empty http:// or https:// URL.
func ValidateEndpointURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", evalcore.Refusef("booted RC endpoint URL (--rc-endpoint-url) is required for layer 2 qa-breaker QA")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", evalcore.Refusef("invalid --rc-endpoint-url %q: must be an http:// or https:// URL", raw)
	}
	return trimmed, nil
}

func validateGitRef(ref, flagName string) error {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || trimmed != ref || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\x00\r\n") {
		return evalcore.Refusef("invalid %s %q: must be a non-empty git ref not starting with '-'", flagName, ref)
	}
	return nil
}

func resolveHeadSHA(repoRoot, explicit string) (string, error) {
	if explicit != "" {
		if err := validateGitRef(explicit, "--head-sha"); err != nil {
			return "", err
		}
		out, err := runGitCmd(repoRoot, "rev-parse", "--verify", explicit+"^{commit}")
		if err != nil {
			return "", evalcore.Refusef("invalid head SHA %q: %v", explicit, err)
		}
		return strings.TrimSpace(out), nil
	}
	out, err := runGitCmd(repoRoot, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(out) == "" {
		return "", evalcore.Refusef("could not resolve HEAD commit SHA in %s", repoRoot)
	}
	return strings.TrimSpace(out), nil
}

func resolveBaseRef(repoRoot, explicit, headSHA string) (string, error) {
	if explicit != "" {
		if err := validateGitRef(explicit, "--base"); err != nil {
			return "", err
		}
		if _, err := runGitCmd(repoRoot, "rev-parse", "--verify", explicit+"^{commit}"); err != nil {
			return "", evalcore.Refusef("invalid --base ref %q: not a valid git commit", explicit)
		}
		return explicit, nil
	}
	// Prefer the newest stable semver tag (vX.Y.Z, excluding -rc/-nightly) reachable from headSHA^.
	if tagsRaw, err := runGitCmd(repoRoot, "tag", "--merged", headSHA+"^", "--sort=-v:refname", "v[0-9]*.[0-9]*.[0-9]*"); err == nil {
		for _, line := range strings.Split(tagsRaw, "\n") {
			tag := strings.TrimSpace(line)
			if stableSemverTagRe.MatchString(tag) {
				return tag, nil
			}
		}
	}
	// Fall back to headSHA~1 when no stable tag exists in the repository (e.g., fresh test repos).
	if parent, err := runGitCmd(repoRoot, "rev-parse", "--verify", headSHA+"~1^{commit}"); err == nil && strings.TrimSpace(parent) != "" {
		return strings.TrimSpace(parent), nil
	}
	return "", evalcore.Refusef("could not determine last stable tag before %s (pass --base <ref>)", shortSHA(headSHA))
}

func buildDiffInputs(repoRoot, baseRef, headSHA string) (string, []string, int, error) {
	rangeExpr := baseRef + ".." + headSHA
	namesRaw, err := runGitCmd(repoRoot, "diff", "--name-only", rangeExpr, "--")
	if err != nil {
		return "", nil, 0, fmt.Errorf("releaseqa: git diff --name-only %s: %w", rangeExpr, err)
	}
	var files []string
	for _, line := range strings.Split(namesRaw, "\n") {
		if f := strings.TrimSpace(line); f != "" {
			files = append(files, f)
		}
	}
	diffLines := 0
	if numstat, err := runGitCmd(repoRoot, "diff", "--numstat", rangeExpr, "--"); err == nil {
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
	diffRaw, err := runGitCmd(repoRoot, "diff", rangeExpr, "--")
	if err != nil {
		return "", nil, 0, fmt.Errorf("releaseqa: git diff %s: %w", rangeExpr, err)
	}
	if len(diffRaw) > maxDiffFixtureBytes {
		diffRaw = diffRaw[:maxDiffFixtureBytes] + "\n... [diff truncated at 256 KiB]\n"
	}
	return diffRaw, files, diffLines, nil
}

func collectAffectedSpecs(repoRoot string, changedFiles, explicit []string) ([]string, string) {
	var paths []string
	if len(explicit) > 0 {
		paths = append(paths, explicit...)
	} else {
		domainMap := map[string]string{
			"internal/cli/":             "openspec/specs/lotan/cli/spec.md",
			"internal/config/":          "openspec/specs/lotan/configuration/spec.md",
			"internal/lifecycleconfig/": "openspec/specs/lotan/configuration/spec.md",
			"internal/bench/":           "openspec/specs/lotan/bench/spec.md",
			"internal/releasegolden/":   "openspec/specs/lotan/bench/spec.md",
			"internal/releaseplan/":     "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/releasetrain/":    "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/releaseqa/":       "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/hubserver/":       "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/hubsupervisor/":   "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/hubstore/":        "openspec/specs/lotan/supervisor-server-actions/spec.md",
			"internal/hubui/":           "openspec/specs/lotan/web/spec.md",
			".lotan/":                   "openspec/specs/lotan/payload/spec.md",
		}
		seen := make(map[string]bool)
		add := func(rel string) {
			if seen[rel] {
				return
			}
			full := filepath.Join(repoRoot, filepath.FromSlash(rel))
			if st, err := os.Stat(full); err == nil && st.Mode().IsRegular() {
				seen[rel] = true
				paths = append(paths, rel)
			}
		}
		for _, f := range changedFiles {
			if strings.HasPrefix(f, "openspec/specs/") && strings.HasSuffix(f, ".md") {
				add(f)
			}
			for prefix, spec := range domainMap {
				if strings.HasPrefix(f, prefix) {
					add(spec)
				}
			}
		}
		slices.Sort(paths)
	}

	var b strings.Builder
	if len(paths) == 0 {
		b.WriteString("No matching OpenSpec files were discovered for the changed paths.\n")
		return paths, b.String()
	}
	for _, rel := range paths {
		if b.Len() >= maxSpecFixtureBytes {
			break
		}
		full := rel
		if !filepath.IsAbs(full) {
			full = filepath.Join(repoRoot, filepath.FromSlash(rel))
		}
		raw, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n", rel)
		remaining := maxSpecFixtureBytes - b.Len()
		if len(raw) > remaining {
			b.Write(raw[:remaining])
			b.WriteString("\n... [spec excerpt truncated]\n\n")
			break
		}
		b.Write(raw)
		b.WriteString("\n\n")
	}
	return paths, b.String()
}

func buildIsolatedPrompt(
	baseRef, headSHA, endpointURL, probeToken, probeDir, readinessOut string,
	changedFiles []string, risk *releaseplan.RiskProfile, specPaths []string,
) string {
	var b strings.Builder
	b.WriteString("Perform Layer 2 context-isolated, repo-read-only, diff-scoped Release Candidate QA against the booted RC.\n\n")
	b.WriteString("Strictly isolated inputs (all present in your scratch workspace):\n")
	fmt.Fprintf(&b, "- Diff range: %s..%s (full diff in `rc.diff`; %d changed files)\n", baseRef, headSHA, len(changedFiles))
	if risk != nil {
		fmt.Fprintf(&b, "- ReleasePlan risk: train=%s score=%d staging=%v (details in `release-plan-risk.json`)\n",
			risk.TrainKind, risk.Score, risk.RequiresStaging)
	}
	if len(specPaths) > 0 {
		fmt.Fprintf(&b, "- Affected OpenSpec specs (%d): %s (excerpts in `affected-specs.md`)\n", len(specPaths), strings.Join(specPaths, ", "))
	} else {
		b.WriteString("- Affected OpenSpec specs: see `affected-specs.md`\n")
	}
	fmt.Fprintf(&b, "- Booted RC endpoint URL: %s\n", endpointURL)
	fmt.Fprintf(&b, "- Ephemeral RC probe token (Bearer): %s\n", probeToken)
	fmt.Fprintf(&b, "- Ephemeral probe scratch directory: %s\n", probeDir)
	if readinessOut != "" {
		fmt.Fprintf(&b, "- Readiness attestation output path (orchestrator-written): %s\n", readinessOut)
	}
	b.WriteString("\nConstraints:\n")
	b.WriteString("- Probe the live booted RC endpoint strictly for regressions and contract violations introduced by the diff in `rc.diff`.\n")
	b.WriteString("- Keep all ephemeral probe files strictly under the ephemeral probe scratch directory; never modify the repository.\n")
	b.WriteString("- Follow the qa-breaker <output-contract> exactly: reply `No findings.` when all probes pass, or emit the YAML `findings:` block.\n")
	return b.String()
}

func gitStatusPorcelain(repoRoot string) (string, error) {
	return runGitCmd(repoRoot, "status", "--porcelain")
}

func runGitCmd(repoRoot string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", repoRoot}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func trialCostUSD(prices *pricing.PriceTable, model string, u evalcore.Usage) (float64, bool) {
	if prices != nil && model != "" {
		provider, bare, hasSlash := strings.Cut(model, "/")
		var candidates [][2]string
		if hasSlash {
			candidates = append(candidates, [2]string{provider, model}, [2]string{provider, bare})
		}
		zero := int64(0)
		counts := pricing.TokenCounts{
			Input:      &u.Input,
			Output:     &u.Output,
			CacheRead:  &u.CacheRead,
			CacheWrite: &u.CacheWrite,
			Reasoning:  &zero,
		}
		for _, c := range candidates {
			if cost, ok := prices.Cost(c[0], c[1], counts); ok {
				return cost, true
			}
		}
	}
	if u.CostUSD > 0 && !math.IsNaN(u.CostUSD) && !math.IsInf(u.CostUSD, 0) {
		return u.CostUSD, true
	}
	return 0, false
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func nonNilFindings(in []Finding) []Finding {
	if in == nil {
		return []Finding{}
	}
	return in
}
