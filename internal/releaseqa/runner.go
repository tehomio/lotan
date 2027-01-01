package releaseqa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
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

var (
	stableSemverTagRe = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
)

// Finding is one structured finding emitted by qa-breaker.
type Finding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"`
	Location  string `json:"location,omitempty"`
	Invariant string `json:"invariant,omitempty"`
	Repro     string `json:"repro,omitempty"`
	Observed  string `json:"observed,omitempty"`
	Expected  string `json:"expected,omitempty"`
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
	// StagingRequiredFor is the repository's [release.pipeline]
	// staging_required_for list, applied when Run computes the risk profile
	// itself (RiskProfile nil); nil keeps the built-in default triggers.
	StagingRequiredFor []string
	// AffectedSpecs overrides discovered OpenSpec files when non-empty.
	AffectedSpecs []string
	// PersonaFile overrides the resolved default qa-breaker persona path
	// (the checkout for the Lotan source repo, else UserCoreRoot / legacy home)
	// when set.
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
	if err := ValidateCostCap(opts.Prices, opts.Model, opts.MaxCostUSD); err != nil {
		return Report{}, err
	}

	repoRoot, err := filepath.Abs(opts.RepoRoot)
	if err != nil {
		return Report{}, evalcore.Refusef("repository root %q: %v", opts.RepoRoot, err)
	}
	personaPath := strings.TrimSpace(opts.PersonaFile)
	if personaPath == "" {
		personaPath = resolveDefaultPersonaPath(repoRoot)
	}
	if !isRegularFile(personaPath) {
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
			ChangedFiles:       changedFiles,
			DiffLines:          diffLines,
			StagingRequiredFor: opts.StagingRequiredFor,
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

// ParseVerdict parses qa-breaker's output contract fail-closed using a strict
// allowlist:
//   - Bare "No findings." (case-insensitive, optional trailing period) ->
//     StatusPassed, empty findings.
//   - Exactly one fenced JSON verdict block (exact lowercase "json" or empty
//     info string with no extra tokens, and only whitespace outside the fence)
//     containing a single JSON object {"findings":[...]} with no trailing data
//     and no duplicate keys at any level. Each finding must be a non-null JSON
//     object with only known string fields and exact lowercase severity
//     "must-fix" or "advisory" -> StatusFailed if any finding has severity
//     "must-fix", StatusPassed if empty or all findings are "advisory".
//   - Any other, ambiguous, or unparseable output fails closed.
func ParseVerdict(text string) (string, []Finding, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return StatusFailed, nil, errors.New("qa-breaker emitted empty output")
	}
	if isCleanNoFindings(trimmed) {
		return StatusPassed, []Finding{}, nil
	}

	jsonDoc, err := extractFindingsJSON(trimmed)
	if err != nil {
		return StatusFailed, nil, err
	}
	findings, err := decodeStrictFindingsJSON(jsonDoc)
	if err != nil {
		return StatusFailed, nil, err
	}
	if len(findings) == 0 {
		return StatusPassed, []Finding{}, nil
	}
	mustFix := 0
	for i := range findings {
		switch findings[i].Severity {
		case SeverityMustFix:
			mustFix++
		case SeverityAdvisory:
		default:
			return StatusFailed, findings, fmt.Errorf("qa-breaker finding %q has unrecognized severity %q", findings[i].ID, findings[i].Severity)
		}
	}
	if mustFix > 0 {
		return StatusFailed, findings, nil
	}
	return StatusPassed, findings, nil
}

func isCleanNoFindings(trimmed string) bool {
	return strings.EqualFold(trimmed, "No findings.") || strings.EqualFold(trimmed, "No findings")
}

type fencedBlock struct {
	lang string
	body string
}

func extractFindingsJSON(text string) (string, error) {
	lines := strings.Split(text, "\n")
	inFence := false
	var fenceChar byte
	var fenceLen int
	var fenceLang string
	var fenceBuf []string
	var blocks []fencedBlock
	var outside []string

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if !inFence {
			if ch, n, lang, ok := parseOpeningFence(trim); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				fenceLang = lang
				fenceBuf = fenceBuf[:0]
				continue
			}
			outside = append(outside, line)
			continue
		}
		if isClosingFence(trim, fenceChar, fenceLen) {
			inFence = false
			blocks = append(blocks, fencedBlock{
				lang: fenceLang,
				body: strings.Join(fenceBuf, "\n"),
			})
			continue
		}
		fenceBuf = append(fenceBuf, line)
	}
	if inFence {
		return "", errors.New("qa-breaker emitted an unclosed code block")
	}

	switch len(blocks) {
	case 0:
		return "", errors.New("qa-breaker output did not match contract ('No findings.' or fenced JSON findings block)")
	case 1:
	default:
		return "", errors.New("qa-breaker emitted multiple fenced blocks (ambiguous verdict)")
	}

	vb := blocks[0]
	if vb.lang != "" && vb.lang != "json" {
		return "", fmt.Errorf("qa-breaker verdict block must use a plain json fence, got %q", vb.lang)
	}

	if strings.TrimSpace(strings.Join(outside, "\n")) != "" {
		return "", errors.New("qa-breaker emitted non-whitespace content outside the single JSON block")
	}
	return vb.body, nil
}

func parseOpeningFence(trimmed string) (byte, int, string, bool) {
	if len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.ContainsRune(info, '`') {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

var allowedFindingKeys = map[string]struct{}{
	"id":        {},
	"severity":  {},
	"location":  {},
	"invariant": {},
	"repro":     {},
	"observed":  {},
	"expected":  {},
}

func decodeStrictFindingsJSON(jsonDoc string) ([]Finding, error) {
	if err := rejectDuplicateJSONKeys(jsonDoc); err != nil {
		return nil, err
	}

	var root map[string]json.RawMessage
	rootDec := json.NewDecoder(strings.NewReader(jsonDoc))
	if err := rootDec.Decode(&root); err != nil {
		return nil, fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
	}
	if rootDec.More() {
		return nil, errors.New("qa-breaker findings JSON contains trailing data")
	}
	var trailing any
	if err := rootDec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("qa-breaker findings JSON contains trailing data")
	}
	if root == nil {
		return nil, errors.New("qa-breaker findings JSON must be an object")
	}
	rawFindings, ok := root["findings"]
	if !ok || len(root) != 1 {
		return nil, errors.New("qa-breaker findings JSON must contain 'findings' as its only top-level key")
	}

	var rawItems []json.RawMessage
	if err := json.Unmarshal(rawFindings, &rawItems); err != nil {
		return nil, fmt.Errorf("qa-breaker findings must be a JSON array: %w", err)
	}
	if rawItems == nil {
		return nil, errors.New("qa-breaker findings must be a JSON array, not null")
	}
	for _, rawItem := range rawItems {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &obj); err != nil || obj == nil {
			return nil, errors.New("qa-breaker findings entries must be non-null JSON objects")
		}
		if len(obj) == 0 {
			return nil, errors.New("qa-breaker findings entries must be non-empty JSON objects")
		}
		for k, v := range obj {
			if _, known := allowedFindingKeys[k]; !known {
				return nil, fmt.Errorf("qa-breaker findings entry contains unknown key %q", k)
			}
			tv := bytes.TrimSpace(v)
			if len(tv) == 0 || tv[0] != '"' {
				return nil, fmt.Errorf("qa-breaker findings field %q must be a JSON string", k)
			}
		}
	}

	var parsed struct {
		Findings []Finding `json:"findings"`
	}
	strictDec := json.NewDecoder(strings.NewReader(jsonDoc))
	strictDec.DisallowUnknownFields()
	if err := strictDec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
	}
	if strictDec.More() {
		return nil, errors.New("qa-breaker findings JSON contains trailing data")
	}
	if err := strictDec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("qa-breaker findings JSON contains trailing data")
	}
	if len(parsed.Findings) != len(rawItems) {
		return nil, errors.New("qa-breaker findings list contained malformed entries")
	}
	return parsed.Findings, nil
}

func rejectDuplicateJSONKeys(body string) error {
	dec := json.NewDecoder(strings.NewReader(body))
	if err := checkJSONValue(dec); err != nil {
		return err
	}
	if tok, err := dec.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("qa-breaker findings JSON contains trailing data: %w", err)
		}
		return fmt.Errorf("qa-breaker findings JSON contains trailing data (%v)", tok)
	}
	return nil
}

func checkJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("qa-breaker findings JSON object key must be a string")
			}
			if seen[key] {
				return fmt.Errorf("qa-breaker findings JSON contains duplicate key %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
		}
		if endTok != json.Delim('}') {
			return errors.New("qa-breaker findings JSON expected closing '}'")
		}
	case '[':
		for dec.More() {
			if err := checkJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("qa-breaker findings JSON invalid: %w", err)
		}
		if endTok != json.Delim(']') {
			return errors.New("qa-breaker findings JSON expected closing ']'")
		}
	}
	return nil
}

func maskReport(rep *Report, secret string) {
	if secret == "" {
		return
	}
	queryEscaped := url.QueryEscape(secret)
	pathEscaped := url.PathEscape(secret)
	redact := func(s string) string {
		s = strings.ReplaceAll(s, secret, "***")
		if queryEscaped != "" && queryEscaped != secret {
			s = strings.ReplaceAll(s, queryEscaped, "***")
		}
		if pathEscaped != "" && pathEscaped != secret && pathEscaped != queryEscaped {
			s = strings.ReplaceAll(s, pathEscaped, "***")
		}
		return s
	}
	rep.RCEndpointURL = redact(rep.RCEndpointURL)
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

// ValidateEndpointURL checks that raw is a non-empty http:// or https:// URL
// without embedded userinfo credentials.
func ValidateEndpointURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", evalcore.Refusef("booted RC endpoint URL (--rc-endpoint-url) is required for layer 2 qa-breaker QA")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", evalcore.Refusef("invalid --rc-endpoint-url: must be an http:// or https:// URL")
	}
	if u.User != nil {
		return "", evalcore.Refusef("invalid --rc-endpoint-url: must not contain embedded userinfo credentials")
	}
	return trimmed, nil
}

// ValidateCostCap checks at admission time that when maxCostUSD > 0, model
// has an entry in prices so the USD spend cap can be enforced before starting
// any model call.
func ValidateCostCap(prices *pricing.PriceTable, model string, maxCostUSD float64) error {
	if maxCostUSD < 0 || math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) {
		return evalcore.Refusef("--max-cost-usd must be a finite amount >= 0")
	}
	if maxCostUSD == 0 {
		return nil
	}
	if !modelHasPrice(prices, model) {
		return evalcore.Refusef("qa-breaker cost cap $%.4f cannot be enforced: model %q is unpriced", maxCostUSD, model)
	}
	return nil
}

func modelHasPrice(prices *pricing.PriceTable, model string) bool {
	if prices == nil || strings.TrimSpace(model) == "" {
		return false
	}
	provider, bare, hasSlash := strings.Cut(model, "/")
	if !hasSlash {
		return false
	}
	zero := int64(0)
	counts := pricing.TokenCounts{
		Input:      &zero,
		Output:     &zero,
		CacheRead:  &zero,
		CacheWrite: &zero,
		Reasoning:  &zero,
	}
	for _, c := range [][2]string{{provider, model}, {provider, bare}} {
		if _, ok := prices.Cost(c[0], c[1], counts); ok {
			return true
		}
	}
	return false
}

// ValidateBaseRef validates that explicit (or the default base ref when empty)
// resolves to a commit in repoRoot.
func ValidateBaseRef(repoRoot, explicit, headSHA string) (string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return "", evalcore.Refusef("repository root is required")
	}
	resolvedHead, err := resolveHeadSHA(repoRoot, headSHA)
	if err != nil {
		return "", err
	}
	return resolveBaseRef(repoRoot, explicit, resolvedHead)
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
			"internal/cli/":             "openspec/specs/lotan/cli",
			"internal/config/":          "openspec/specs/lotan/configuration",
			"internal/lifecycleconfig/": "openspec/specs/lotan/configuration",
			"internal/bench/":           "openspec/specs/lotan/bench",
			"internal/releasegolden/":   "openspec/specs/lotan/bench",
			"internal/releaseplan/":     "openspec/specs/lotan/supervisor-server-actions",
			"internal/releasetrain/":    "openspec/specs/lotan/supervisor-server-actions",
			"internal/releaseqa/":       "openspec/specs/lotan/supervisor-server-actions",
			"internal/hubserver/":       "openspec/specs/lotan/supervisor-server-actions",
			"internal/hubsupervisor/":   "openspec/specs/lotan/supervisor-server-actions",
			"internal/hubstore/":        "openspec/specs/lotan/supervisor-server-actions",
			"internal/hubui/":           "openspec/specs/lotan/web",
			".lotan/":                   "openspec/specs/lotan/payload",
		}
		seen := make(map[string]bool)
		seenDomain := make(map[string]bool)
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
		addDomain := func(domainRel string) {
			if seenDomain[domainRel] {
				return
			}
			seenDomain[domainRel] = true
			domainFull := filepath.Join(repoRoot, filepath.FromSlash(domainRel))
			_ = filepath.WalkDir(domainFull, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() || d.Name() != "spec.md" {
					return nil
				}
				rel, err := filepath.Rel(repoRoot, p)
				if err != nil {
					return nil
				}
				add(filepath.ToSlash(rel))
				return nil
			})
		}
		for _, f := range changedFiles {
			if strings.HasPrefix(f, "openspec/specs/") && strings.HasSuffix(f, ".md") {
				add(f)
			}
			for prefix, domain := range domainMap {
				if strings.HasPrefix(f, prefix) {
					addDomain(domain)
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
	b.WriteString("- Strict final-message output contract (overrides the qa-breaker persona's default YAML `<output-contract>`; machine-parsed fail-closed — emit JSON, not YAML): your final message MUST be ONLY either:\n")
	b.WriteString("  1. Literally `No findings.` with no surrounding prose or other text when all probes pass with no findings; OR\n")
	b.WriteString("  2. Exactly one ```json fenced block (exact lowercase `json` info string, or empty info string, with no extra tokens) and NOTHING else outside the fence (whitespace only).\n")
	b.WriteString("     The block must contain a single JSON object `{\"findings\":[...]}` with no trailing data and no duplicate keys at any level. Each item in `findings` must be a non-null JSON object with only known string fields (`id`, `severity` of exact lowercase `must-fix` or `advisory`, `location`, `invariant`, `repro`, `observed`, `expected`). Put all explanatory detail inside the finding fields, never outside the fence.\n")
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

// resolveDefaultPersonaPath locates defaultPersonaRelPath using the same
// core-root resolution as the rest of Lotan (assetroots.Resolve): the checkout
// for the Lotan source repository, else the user core root
// (~/.lotan/user-assets), falling back to the legacy home-root install
// (~/.lotan/personas/qa-breaker.md) before returning the user core path.
func resolveDefaultPersonaPath(repoRoot string) string {
	rel := filepath.FromSlash(defaultPersonaRelPath)
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return filepath.Join(repoRoot, rel)
	}
	roots := assetroots.Resolve(config.Config{RepoRoot: repoRoot}, layout)
	primary := filepath.Join(roots.CoreRoot, rel)
	if isRegularFile(primary) {
		return primary
	}
	if roots.Scope != assetroots.ScopeSource && layout.HomeDir != "" {
		legacy := filepath.Join(layout.HomeDir, rel)
		if isRegularFile(legacy) {
			return legacy
		}
	}
	return primary
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
