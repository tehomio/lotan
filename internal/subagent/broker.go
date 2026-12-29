// Package subagent implements the in-pane subagent broker and stdio MCP server
// for Antigravity (agy) workers with 4-layer tier resolution, overlay agent
// selection, read-only role enforcement, and configurable cross-family Claude
// failover.
package subagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/tiers"
	"github.com/tehomio/lotan/internal/usage"
)

const (
	// SchemaRunV1 is the JSON schema identifier emitted by `lotan subagent run --json`.
	SchemaRunV1 = "lotan.subagent.run/v1"

	// BackendAgy3P runs `agy --no-server` (prompt via stdin) on a 3p-* Claude binding.
	BackendAgy3P = "agy-3p"
	// BackendPiAnthropic runs `pi -p --` on an Anthropic binding.
	BackendPiAnthropic = "pi-anthropic"
	// BackendAgyGemini runs `agy --no-server` (prompt via stdin) on a Gemini binding.
	BackendAgyGemini = "agy-gemini"

	// FamilyAuto selects the target family automatically (cross-family for review personas).
	FamilyAuto = "auto"
	// FamilyGemini is the native Gemini family in agy-tiers.toml.
	FamilyGemini = "gemini"
	// FamilyClaude is the 3p Claude family in agy-tiers.toml.
	FamilyClaude = "claude"

	// DefaultTimeout is the fallback subprocess timeout when neither --timeout nor
	// $LOTAN_SPAWN_BUDGET_SECONDS is set.
	DefaultTimeout = 10 * time.Minute

	// EnvAgyFamily carries the parent worker's active Antigravity family.
	EnvAgyFamily = "LOTAN_AGY_FAMILY"
	// EnvAgyGeminiDir overrides the staged ~/.gemini root for sandboxed agy calls.
	EnvAgyGeminiDir = "LOTAN_AGY_GEMINI_DIR"
	// EnvAgyAppDataDir overrides the writable agy app-data-dir for sandboxed agy calls.
	EnvAgyAppDataDir = "LOTAN_AGY_APP_DATA_DIR"
	// EnvSpawnBudget carries the default subagent timeout in seconds.
	EnvSpawnBudget = "LOTAN_SPAWN_BUDGET_SECONDS"
	// EnvUsageFile optionally overrides the usage snapshot path.
	EnvUsageFile = "LOTAN_USAGE_FILE"
	// EnvSubagentConfig carries the host-resolved subagent broker settings
	// ([antigravity] claude_review_order and [usage] stale_after_seconds) projected
	// into a worker pane because a sandbox masks ~/.lotan and never re-exposes any
	// config.toml. Its value is the JSON object ConfigEnvValue renders.
	EnvSubagentConfig = "LOTAN_SUBAGENT_CONFIG"

	reasonQuotaHalted    = "quota-halted"
	reasonRateLimited    = "rate-limited"
	reasonQuotaExhausted = "quota-exhausted"
	reasonAuthUnavail    = "auth-unavailable"
	reasonBinaryMissing  = "binary-unavailable"
	reasonNoBinding      = "no-binding"
	reasonTimedOut       = "timed-out"
	reasonNonZeroExit    = "exit-nonzero"

	roleAuthor = "author"
	roleReview = "review"

	piAnthropicHaltPct = 95.0
	maxOutputBytes     = 16 << 20
)

// ErrUsage marks invalid caller inputs (unknown persona, invalid family, empty
// prompt) that the CLI maps to exit code 2 without invoking any model.
var ErrUsage = errors.New("subagent: invalid request")

var personaNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var defaultPiTools = []string{"read", "bash", "edit", "write", "grep", "find", "ls"}

// CommandResult is the outcome of one subprocess invocation.
type CommandResult struct {
	ReturnCode int
	Stdout     string
	Stderr     string
	TimedOut   bool
	StartErr   error
}

// Runner executes one subprocess with process-group isolation and timeout kill.
type Runner interface {
	Run(ctx context.Context, argv []string, stdin string, cwd string, timeout time.Duration) CommandResult
}

// Request configures one subagent broker execution.
type Request struct {
	Persona       string
	Prompt        string
	Cwd           string
	Family        string
	ParentFamily  string
	NoCrossFamily bool
	Timeout       time.Duration

	LoadOptions            tiers.LoadOptions
	TolerateUnreadableHome bool
	RepoKey                string
	ClaudeReviewOrder      []string
	StaleAfter             time.Duration
	HomeDir                string
	LotanHome              string
	UsageFile              string
	AgyGeminiDir           string
	AgyAppDataDir          string
	AgyBinary              string
	PiBinary               string

	LookPath func(string) (string, error)
	Runner   Runner
	Now      func() time.Time
}

// Attempt records one backend evaluation or execution during a Run call.
type Attempt struct {
	Backend  string `json:"backend"`
	Family   string `json:"family"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Skipped  bool   `json:"skipped,omitempty"`
	Reason   string `json:"reason,omitempty"`
	ExitCode int    `json:"exit_code"`
}

// Result is the `lotan.subagent.run/v1` response returned by Run.
type Result struct {
	Schema          string    `json:"schema"`
	Persona         string    `json:"persona"`
	Role            string    `json:"role"`
	RequestedFamily string    `json:"requested_family"`
	ResolvedFamily  string    `json:"resolved_family"`
	Backend         string    `json:"backend"`
	Model           string    `json:"model"`
	Effort          string    `json:"effort"`
	CrossFamily     bool      `json:"cross_family"`
	Degraded        bool      `json:"degraded"`
	Attempts        []Attempt `json:"attempts"`
	ExitCode        int       `json:"exit_code"`
	Output          string    `json:"output"`
}

// EnvConfig holds the host-resolved broker settings projected into a worker
// pane via EnvSubagentConfig when a sandbox hides ~/.lotan and its config.toml
// layers.
type EnvConfig struct {
	ClaudeReviewOrder []string `json:"claude_review_order"`
	StaleAfterSeconds float64  `json:"stale_after_seconds"`
}

// ConfigEnvValue renders order and staleAfterSeconds as the EnvSubagentConfig
// value the worker launcher exports. Invalid orders or non-finite staleness
// return "" so the launcher never exports a malformed value; negative staleness
// clamps to 0 to match [usage] stale_after_seconds.
func ConfigEnvValue(order []string, staleAfterSeconds float64) string {
	if !validClaudeReviewOrder(order) || math.IsNaN(staleAfterSeconds) || math.IsInf(staleAfterSeconds, 0) {
		return ""
	}
	if staleAfterSeconds < 0 {
		staleAfterSeconds = 0
	}
	data, err := json.Marshal(EnvConfig{
		ClaudeReviewOrder: order,
		StaleAfterSeconds: staleAfterSeconds,
	})
	if err != nil {
		return ""
	}
	return string(data)
}

// ParseConfigEnv decodes and validates an EnvSubagentConfig JSON value.
// The error message never echoes any part of raw.
func ParseConfigEnv(raw string) (EnvConfig, error) {
	const refused = `not a valid {"claude_review_order":[...],"stale_after_seconds":<seconds>} object`
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg EnvConfig
	if err := dec.Decode(&cfg); err != nil {
		return EnvConfig{}, errors.New(refused)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return EnvConfig{}, errors.New(refused)
	}
	if !validClaudeReviewOrder(cfg.ClaudeReviewOrder) ||
		math.IsNaN(cfg.StaleAfterSeconds) || math.IsInf(cfg.StaleAfterSeconds, 0) ||
		cfg.StaleAfterSeconds < 0 {
		return EnvConfig{}, errors.New(refused)
	}
	return cfg, nil
}

func validClaudeReviewOrder(order []string) bool {
	if len(order) == 0 {
		return false
	}
	seen := make(map[string]bool, len(order))
	for _, b := range order {
		if b != config.ClaudeReviewAgy && b != config.ClaudeReviewPi {
			return false
		}
		if seen[b] {
			return false
		}
		seen[b] = true
	}
	return true
}

type personaMeta struct {
	Role         string
	Tools        string
	ExcludeTools string
	ReviewShell  bool
}

// Run resolves the requested persona against the 4-layer tier ladder, adapter
// manifest, overlays, and read-only quota snapshot, then executes the subagent
// with cross-family Claude failover when applicable.
func Run(ctx context.Context, req Request) (Result, error) {
	if err := validateRequestBasic(req); err != nil {
		return Result{}, err
	}
	loadOpts := req.LoadOptions
	tolerateUnreadableHome := req.TolerateUnreadableHome || os.Getenv(assetroots.EnvAssetsRoot) != ""
	ladder, droppedHome, err := loadLadderWithSandboxFallback(loadOpts, tolerateUnreadableHome)
	if err != nil {
		return Result{}, err
	}
	if droppedHome {
		loadOpts.GlobalDir, loadOpts.RepoHomeDir = "", ""
	}
	p, ok := ladder.Persona(req.Persona)
	if !ok {
		return Result{}, fmt.Errorf("%w: unknown persona %q", ErrUsage, req.Persona)
	}

	meta, err := loadPersonaMeta(loadOpts, ladder, req.Persona, tolerateUnreadableHome)
	if err != nil {
		return Result{}, err
	}

	parentFamily, targetFamily, err := resolveFamilies(ladder, req, meta.Role)
	if err != nil {
		return Result{}, err
	}

	homeDir := req.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	agyAgent := resolveAgyAgent(homeDir, req.AgyGeminiDir, req.RepoKey, req.Persona)
	now := time.Now()
	if req.Now != nil {
		now = req.Now()
	}
	staleAfter := req.StaleAfter
	if staleAfter <= 0 {
		staleAfter = time.Duration(config.DefaultUsage().StaleAfterSeconds * float64(time.Second))
	}
	snap, hasSnap := readQuotaSnapshot(req, homeDir, now)

	runner := req.Runner
	if runner == nil {
		runner = execRunner{}
	}
	lookPath := req.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	timeout := resolveTimeout(req.Timeout)

	res := Result{
		Schema:          SchemaRunV1,
		Persona:         req.Persona,
		Role:            meta.Role,
		RequestedFamily: targetFamily,
		Attempts:        []Attempt{},
	}

	// Cross-family Claude reviews iterate [antigravity] claude_review_order and
	// degrade to same-family agy Gemini if every configured Claude backend is
	// unavailable/halted/exhausted.
	if meta.Role == roleReview && targetFamily == FamilyClaude {
		return runClaudeReviewWithFailover(
			ctx, req, ladder, p, meta, agyAgent, parentFamily,
			snap, hasSnap, now, staleAfter, timeout, runner, lookPath, res,
		)
	}

	return runSingleAgy(ctx, req, ladder, meta, agyAgent, parentFamily, targetFamily, false, timeout, runner, res)
}

func validateRequestBasic(req Request) error {
	if strings.TrimSpace(req.Persona) == "" {
		return fmt.Errorf("%w: persona is required", ErrUsage)
	}
	if !personaNameRe.MatchString(req.Persona) {
		return fmt.Errorf("%w: invalid persona %q (want lowercase letters, digits and hyphens)", ErrUsage, req.Persona)
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return fmt.Errorf("%w: prompt is required", ErrUsage)
	}
	if req.Family != "" && req.Family != FamilyAuto && req.Family != FamilyGemini && req.Family != FamilyClaude {
		return fmt.Errorf("%w: invalid family %q (want auto, gemini, or claude)", ErrUsage, req.Family)
	}
	if req.ParentFamily != "" && req.ParentFamily != FamilyGemini && req.ParentFamily != FamilyClaude {
		return fmt.Errorf("%w: invalid parent family %q (want gemini or claude)", ErrUsage, req.ParentFamily)
	}
	if req.Cwd != "" {
		info, err := os.Stat(req.Cwd)
		if err != nil {
			return fmt.Errorf("%w: invalid cwd %q: %v", ErrUsage, req.Cwd, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: invalid cwd %q: not a directory", ErrUsage, req.Cwd)
		}
	}
	return nil
}

func loadLadderWithSandboxFallback(opts tiers.LoadOptions, tolerateUnreadableHome bool) (*tiers.Ladder, bool, error) {
	load := func(o tiers.LoadOptions) (*tiers.Ladder, error) {
		ladder, err := tiers.LoadLayered(o)
		if err != nil {
			return nil, err
		}
		if err := ladder.ValidateAgy(); err != nil {
			return nil, err
		}
		if err := adapters.ValidatePersonaFloors(ladder); err != nil {
			return nil, err
		}
		return ladder, nil
	}
	ladder, err := load(opts)
	if err != nil && tolerateUnreadableHome && errors.Is(err, fs.ErrPermission) {
		opts.GlobalDir, opts.RepoHomeDir = "", ""
		ladder, err = load(opts)
		return ladder, true, err
	}
	return ladder, false, err
}

func loadPersonaMeta(opts tiers.LoadOptions, ladder *tiers.Ladder, persona string, tolerateUnreadableHome bool) (personaMeta, error) {
	meta := personaMeta{}
	coreRoot := opts.CoreRoot
	if coreRoot == "" {
		coreRoot = opts.RepoRoot
	}
	if coreRoot != "" {
		adapterPath := filepath.Join(coreRoot, filepath.FromSlash(tiers.AdapterPath))
		if data, err := os.ReadFile(adapterPath); err == nil {
			var doc struct {
				ReviewShell []string          `toml:"review_shell"`
				Roles       map[string]string `toml:"roles"`
				Persona     struct {
					Pi map[string]struct {
						Tools        string `toml:"tools"`
						ExcludeTools string `toml:"excludeTools"`
					} `toml:"pi"`
				} `toml:"persona"`
			}
			if _, err := toml.Decode(string(data), &doc); err != nil {
				return personaMeta{}, fmt.Errorf("subagent: parse %s: %w", tiers.AdapterPath, err)
			}
			if r, ok := doc.Roles[persona]; ok {
				meta.Role = r
			}
			if slices.Contains(doc.ReviewShell, persona) {
				meta.ReviewShell = true
			}
			if piCfg, ok := doc.Persona.Pi[persona]; ok {
				meta.Tools = piCfg.Tools
				meta.ExcludeTools = piCfg.ExcludeTools
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return personaMeta{}, fmt.Errorf("subagent: read %s: %w", tiers.AdapterPath, err)
		}
	}

	if opts.GlobalDir != "" || opts.RepoHomeDir != "" {
		ovl, err := overlay.LoadLayered(overlay.UserLayers(opts.GlobalDir, opts.RepoHomeDir), overlay.CoreIndex{})
		if err != nil && (!tolerateUnreadableHome || !errors.Is(err, fs.ErrPermission)) {
			return personaMeta{}, err
		}
		for _, asset := range ovl.Assets {
			if asset.Kind == overlay.Persona && asset.Name == persona {
				if asset.Metadata.Role != "" {
					meta.Role = asset.Metadata.Role
				}
				if asset.Metadata.ExcludeTools != "" {
					meta.ExcludeTools = asset.Metadata.ExcludeTools
				}
			}
		}
	}

	if meta.Role == "" {
		if r, ok := ladder.OverlayRole(persona); ok && r != "" {
			meta.Role = r
		} else if slices.Contains(ladder.ReviewPersonas(), persona) {
			meta.Role = roleReview
		} else {
			meta.Role = roleAuthor
		}
	}
	return meta, nil
}

func resolveFamilies(ladder *tiers.Ladder, req Request, role string) (parentFamily, targetFamily string, err error) {
	parentFamily = req.ParentFamily
	if parentFamily == "" {
		parentFamily = strings.TrimSpace(os.Getenv(EnvAgyFamily))
	}
	if parentFamily == "" {
		parentFamily = ladder.AgyDefaultFamily()
	}
	if parentFamily == "" {
		parentFamily = FamilyGemini
	}

	if req.Family != "" && req.Family != FamilyAuto {
		if !slices.Contains(ladder.AgyFamilies(), req.Family) {
			return "", "", fmt.Errorf("%w: unknown agy family %q", ErrUsage, req.Family)
		}
		return parentFamily, req.Family, nil
	}

	if role == roleReview && !req.NoCrossFamily {
		if cf, ok := ladder.AgyCrossFamily(parentFamily); ok {
			return parentFamily, cf, nil
		}
	}
	return parentFamily, parentFamily, nil
}

func resolveAgyAgent(homeDir, agyGeminiDir, repoKey, persona string) string {
	if repoKey != "" {
		h8 := adapters.AgyOverlayHash(repoKey)
		ovl := "agy-ovl-" + h8 + "-" + persona
		dirs := make([]string, 0, 2)
		if agyGeminiDir != "" {
			dirs = append(dirs, filepath.Join(agyGeminiDir, "config", "plugins", "lotan", "agents"))
		}
		if homeDir != "" {
			dirs = append(dirs, filepath.Join(homeDir, ".gemini", "config", "plugins", "lotan", "agents"))
		}
		for _, dir := range dirs {
			if info, err := os.Stat(filepath.Join(dir, ovl+".md")); err == nil && !info.IsDir() {
				return ovl
			}
		}
	}
	return "agy-" + persona
}

func readQuotaSnapshot(req Request, homeDir string, now time.Time) (usage.Snapshot, bool) {
	lotanHome := req.LotanHome
	if lotanHome == "" && homeDir != "" {
		lotanHome = filepath.Join(homeDir, ".lotan")
	}
	usageFile := req.UsageFile
	if usageFile == "" {
		usageFile = strings.TrimSpace(os.Getenv(EnvUsageFile))
	}
	if usageFile != "" {
		if filepath.Base(usageFile) == usage.SnapshotFileName {
			snap, err := usage.ReadSnapshot(filepath.Dir(usageFile), now)
			return snap, err == nil
		}
		if snap, ok := readSnapshotFile(usageFile, now); ok {
			return snap, true
		}
		// Non-snapshot LOTAN_USAGE_FILE (e.g. worker-usage.json) falls back to ~/.lotan/usage.json.
	}
	if lotanHome == "" {
		return usage.Snapshot{}, false
	}
	snap, err := usage.ReadSnapshot(lotanHome, now)
	return snap, err == nil
}

func readSnapshotFile(path string, now time.Time) (usage.Snapshot, bool) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return usage.Snapshot{}, false
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, usage.MaxSnapshotBytes+1))
	if err != nil || len(raw) > usage.MaxSnapshotBytes {
		return usage.Snapshot{}, false
	}
	snap, err := usage.DecodeSnapshot(raw, now)
	return snap, err == nil
}

func runSingleAgy(
	ctx context.Context,
	req Request,
	ladder *tiers.Ladder,
	meta personaMeta,
	agyAgent, parentFamily, family string,
	degraded bool,
	timeout time.Duration,
	runner Runner,
	res Result,
) (Result, error) {
	binding, ok := ladder.AgyBinding(req.Persona, family)
	if !ok {
		return Result{}, fmt.Errorf("subagent: persona %q has no agy binding for family %q", req.Persona, family)
	}
	backend := BackendAgyGemini
	if family == FamilyClaude {
		backend = BackendAgy3P
	}
	argv := buildAgyArgv(req, agyAgent, binding, meta)
	cmdRes := runner.Run(ctx, argv, req.Prompt, req.Cwd, timeout)
	attempt := Attempt{
		Backend:  backend,
		Family:   family,
		Model:    binding.Model,
		Effort:   binding.Effort,
		ExitCode: cmdRes.ReturnCode,
	}
	if cmdRes.ReturnCode != 0 {
		attempt.Reason = classifyFailureReason(backend, cmdRes)
	}
	res.Attempts = append(res.Attempts, attempt)
	res.ResolvedFamily = family
	res.Backend = backend
	res.Model = binding.Model
	res.Effort = binding.Effort
	res.Degraded = degraded
	if degraded {
		res.CrossFamily = false
	} else {
		res.CrossFamily = parentFamily != "" && family != parentFamily
	}
	res.ExitCode = cmdRes.ReturnCode
	res.Output = extractAgyOutput(cmdRes)
	return res, nil
}

func runClaudeReviewWithFailover(
	ctx context.Context,
	req Request,
	ladder *tiers.Ladder,
	p tiers.Persona,
	meta personaMeta,
	agyAgent, parentFamily string,
	snap usage.Snapshot,
	hasSnap bool,
	now time.Time,
	staleAfter, timeout time.Duration,
	runner Runner,
	lookPath func(string) (string, error),
	res Result,
) (Result, error) {
	order := req.ClaudeReviewOrder
	if len(order) == 0 {
		order = config.DefaultAntigravity().ClaudeReviewOrder
	}

	for _, backendKind := range order {
		switch backendKind {
		case config.ClaudeReviewAgy:
			done, out, err := tryAgyClaude(ctx, req, ladder, meta, agyAgent, parentFamily, snap, hasSnap, now, staleAfter, timeout, runner, &res)
			if err != nil {
				return Result{}, err
			}
			if done {
				return out, nil
			}
		case config.ClaudeReviewPi:
			done, out := tryPiAnthropic(ctx, req, p, meta, parentFamily, snap, hasSnap, now, staleAfter, timeout, runner, lookPath, &res)
			if done {
				return out, nil
			}
		}
	}

	// Every configured Claude backend was halted, unavailable, or exhausted:
	// degrade to same-family agy Gemini with explicit metadata.
	return runSingleAgy(ctx, req, ladder, meta, agyAgent, parentFamily, FamilyGemini, true, timeout, runner, res)
}

func tryAgyClaude(
	ctx context.Context,
	req Request,
	ladder *tiers.Ladder,
	meta personaMeta,
	agyAgent, parentFamily string,
	snap usage.Snapshot,
	hasSnap bool,
	now time.Time,
	staleAfter, timeout time.Duration,
	runner Runner,
	res *Result,
) (bool, Result, error) {
	binding, ok := ladder.AgyBinding(req.Persona, FamilyClaude)
	if !ok {
		res.Attempts = append(res.Attempts, Attempt{
			Backend: BackendAgy3P,
			Family:  FamilyClaude,
			Skipped: true,
			Reason:  reasonNoBinding,
		})
		return false, Result{}, nil
	}
	if hasSnap && snap.Antigravity != nil {
		quota := throttle.AgyLimits(*snap.Antigravity, now, staleAfter)
		if room, _ := quota.Allowance(FamilyClaude, 1, 0); room <= 0 {
			res.Attempts = append(res.Attempts, Attempt{
				Backend: BackendAgy3P,
				Family:  FamilyClaude,
				Model:   binding.Model,
				Effort:  binding.Effort,
				Skipped: true,
				Reason:  reasonQuotaHalted,
			})
			return false, Result{}, nil
		}
	}

	argv := buildAgyArgv(req, agyAgent, binding, meta)
	cmdRes := runner.Run(ctx, argv, req.Prompt, req.Cwd, timeout)
	if cmdRes.ReturnCode == 0 {
		res.Attempts = append(res.Attempts, Attempt{
			Backend:  BackendAgy3P,
			Family:   FamilyClaude,
			Model:    binding.Model,
			Effort:   binding.Effort,
			ExitCode: 0,
		})
		res.ResolvedFamily = FamilyClaude
		res.Backend = BackendAgy3P
		res.Model = binding.Model
		res.Effort = binding.Effort
		res.CrossFamily = parentFamily != "" && parentFamily != FamilyClaude
		res.Degraded = false
		res.ExitCode = 0
		res.Output = extractAgyOutput(cmdRes)
		return true, *res, nil
	}

	reason := classifyFailureReason(BackendAgy3P, cmdRes)
	res.Attempts = append(res.Attempts, Attempt{
		Backend:  BackendAgy3P,
		Family:   FamilyClaude,
		Model:    binding.Model,
		Effort:   binding.Effort,
		Reason:   reason,
		ExitCode: cmdRes.ReturnCode,
	})
	if isFailoverReason(BackendAgy3P, reason) {
		return false, Result{}, nil
	}

	res.ResolvedFamily = FamilyClaude
	res.Backend = BackendAgy3P
	res.Model = binding.Model
	res.Effort = binding.Effort
	res.CrossFamily = parentFamily != "" && parentFamily != FamilyClaude
	res.Degraded = false
	res.ExitCode = cmdRes.ReturnCode
	res.Output = extractAgyOutput(cmdRes)
	return true, *res, nil
}

func tryPiAnthropic(
	ctx context.Context,
	req Request,
	p tiers.Persona,
	meta personaMeta,
	parentFamily string,
	snap usage.Snapshot,
	hasSnap bool,
	now time.Time,
	staleAfter, timeout time.Duration,
	runner Runner,
	lookPath func(string) (string, error),
	res *Result,
) (bool, Result) {
	binding, ok := p.Bindings[string(usage.Anthropic)]
	if !ok || binding.Model == "" || binding.Effort == "" {
		res.Attempts = append(res.Attempts, Attempt{
			Backend: BackendPiAnthropic,
			Family:  FamilyClaude,
			Skipped: true,
			Reason:  reasonNoBinding,
		})
		return false, Result{}
	}
	piBin := req.PiBinary
	if piBin == "" {
		piBin = config.WorkerHarnessPi
	}
	if _, err := lookPath(piBin); err != nil {
		res.Attempts = append(res.Attempts, Attempt{
			Backend: BackendPiAnthropic,
			Family:  FamilyClaude,
			Model:   binding.Model,
			Effort:  binding.Effort,
			Skipped: true,
			Reason:  reasonBinaryMissing,
		})
		return false, Result{}
	}
	if hasSnap && allPiAnthropicHalted(snap, now, staleAfter) {
		res.Attempts = append(res.Attempts, Attempt{
			Backend: BackendPiAnthropic,
			Family:  FamilyClaude,
			Model:   binding.Model,
			Effort:  binding.Effort,
			Skipped: true,
			Reason:  reasonQuotaHalted,
		})
		return false, Result{}
	}

	promptFile := resolvePiPersonaPrompt(req, req.HomeDir)
	argv := buildPiArgv(piBin, binding, meta, promptFile, req.Prompt)
	cmdRes := runner.Run(ctx, argv, "", req.Cwd, timeout)
	if cmdRes.ReturnCode == 0 {
		res.Attempts = append(res.Attempts, Attempt{
			Backend:  BackendPiAnthropic,
			Family:   FamilyClaude,
			Model:    binding.Model,
			Effort:   binding.Effort,
			ExitCode: 0,
		})
		res.ResolvedFamily = FamilyClaude
		res.Backend = BackendPiAnthropic
		res.Model = binding.Model
		res.Effort = binding.Effort
		res.CrossFamily = parentFamily != "" && parentFamily != FamilyClaude
		res.Degraded = false
		res.ExitCode = 0
		res.Output = strings.TrimSpace(cmdRes.Stdout)
		return true, *res
	}

	reason := classifyFailureReason(BackendPiAnthropic, cmdRes)
	res.Attempts = append(res.Attempts, Attempt{
		Backend:  BackendPiAnthropic,
		Family:   FamilyClaude,
		Model:    binding.Model,
		Effort:   binding.Effort,
		Reason:   reason,
		ExitCode: cmdRes.ReturnCode,
	})
	if isFailoverReason(BackendPiAnthropic, reason) {
		return false, Result{}
	}

	res.ResolvedFamily = FamilyClaude
	res.Backend = BackendPiAnthropic
	res.Model = binding.Model
	res.Effort = binding.Effort
	res.CrossFamily = parentFamily != "" && parentFamily != FamilyClaude
	res.Degraded = false
	res.ExitCode = cmdRes.ReturnCode
	res.Output = extractPlainOutput(cmdRes)
	return true, *res
}

func allPiAnthropicHalted(snap usage.Snapshot, now time.Time, staleAfter time.Duration) bool {
	view := snap.At(now, staleAfter)
	for _, rot := range view.Rotations {
		if rot.Provider != usage.Anthropic {
			continue
		}
		if len(rot.Members) == 0 {
			return false
		}
		for _, m := range rot.Members {
			if m.Status != usage.StatusFresh || m.Sample == nil {
				return false
			}
			fiveHalted := m.Sample.FiveHour.Present && m.Sample.FiveHour.Utilization >= piAnthropicHaltPct
			sevenHalted := m.Sample.SevenDay.Present && m.Sample.SevenDay.Utilization >= piAnthropicHaltPct
			if !fiveHalted && !sevenHalted {
				return false
			}
		}
		return true
	}
	return false
}

// buildAgyArgv constructs argv for `agy` without putting the prompt on argv.
// Verified against agy 1.6.5 (`agy --help` and CLI probes):
//   - `-p`/`--print` is a value flag whose parser rejects flag-like prompt values
//     (`Error: -p took "--dangerously-skip-permissions" as its prompt`) and rejects
//     positional prompts after `--` (`Prompts are read only from -p/--print,
//     -i/--prompt-interactive, or stdin`).
//   - Piping the non-empty prompt on stdin with `--no-server --output-format json`
//     enters non-interactive print mode without ever exposing the prompt to flag parsing.
func buildAgyArgv(req Request, agyAgent string, binding tiers.Binding, meta personaMeta) []string {
	agyBin := req.AgyBinary
	if agyBin == "" {
		agyBin = config.WorkerHarnessAgy
	}
	argv := []string{agyBin, "--no-server"}
	if req.AgyGeminiDir != "" {
		argv = append(argv, "--gemini-dir", req.AgyGeminiDir)
	}
	if req.AgyAppDataDir != "" {
		argv = append(argv, "--app-data-dir", req.AgyAppDataDir)
	}
	if meta.Role == roleAuthor || meta.ReviewShell {
		argv = append(argv, "--dangerously-skip-permissions")
	}
	argv = append(argv,
		"--agent", agyAgent,
		"--model", binding.Model,
		"--effort", binding.Effort,
		"--output-format", "json",
	)
	return argv
}

// buildPiArgv constructs argv for `pi -p` with an explicit `--` end-of-options
// separator before the prompt. Verified against pi 1.12.0 (`pi --help`:
// `--  End option parsing; treat remaining arguments as messages/files` and
// example `pi -p -- "- Summarize these points"`, plus probe with
// `-- "--tools=read,bash,edit,write"`).
func buildPiArgv(piBin string, binding tiers.Binding, meta personaMeta, promptFile, prompt string) []string {
	argv := []string{
		piBin, "-p", "--no-session",
		"--model", string(usage.Anthropic) + "/" + binding.Model,
		"--thinking", binding.Effort,
	}
	if tools := piToolsForPersona(meta); tools != "" {
		argv = append(argv, "--tools", tools)
	}
	if promptFile != "" {
		argv = append(argv, "--append-system-prompt", promptFile)
	}
	argv = append(argv, "--", prompt)
	return argv
}

func piToolsForPersona(meta personaMeta) string {
	base := defaultPiTools
	if strings.TrimSpace(meta.Tools) != "" {
		base = splitCSV(meta.Tools)
	}
	excluded := make(map[string]bool)
	for _, t := range splitCSV(meta.ExcludeTools) {
		excluded[t] = true
	}
	if meta.Role == roleReview {
		excluded["edit"] = true
		excluded["write"] = true
		if !meta.ReviewShell {
			excluded["bash"] = true
		}
	}
	out := make([]string, 0, len(base))
	for _, t := range base {
		if !excluded[t] {
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func resolvePiPersonaPrompt(req Request, homeDir string) string {
	candidates := make([]string, 0, 4)
	if req.LoadOptions.RepoRoot != "" {
		candidates = append(candidates, filepath.Join(req.LoadOptions.RepoRoot, ".agents", "agents", req.Persona+".md"))
	}
	if piDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); piDir != "" {
		candidates = append(candidates, filepath.Join(piDir, "agents", "lotan", req.Persona+".md"))
	} else if homeDir != "" {
		candidates = append(candidates, filepath.Join(homeDir, ".pi", "agent", "agents", "lotan", req.Persona+".md"))
	}
	coreRoot := req.LoadOptions.CoreRoot
	if coreRoot == "" {
		coreRoot = req.LoadOptions.RepoRoot
	}
	if coreRoot != "" {
		candidates = append(candidates, filepath.Join(coreRoot, ".lotan", "personas", req.Persona+".md"))
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func classifyFailureReason(backend string, res CommandResult) string {
	if res.TimedOut {
		return reasonTimedOut
	}
	if res.StartErr != nil {
		return reasonBinaryMissing
	}
	combined := strings.ToLower(res.Stderr + "\n" + res.Stdout)
	switch {
	case strings.Contains(combined, "429"),
		strings.Contains(combined, "too many requests"),
		strings.Contains(combined, "rate limit"),
		strings.Contains(combined, "rate_limit"):
		return reasonRateLimited
	case strings.Contains(combined, "resource_exhausted"),
		strings.Contains(combined, "quota"),
		strings.Contains(combined, "exhausted"),
		strings.Contains(combined, "overloaded"),
		strings.Contains(combined, "capacity"):
		return reasonQuotaExhausted
	case backend == BackendPiAnthropic && (strings.Contains(combined, "unauthorized") ||
		strings.Contains(combined, "401") ||
		strings.Contains(combined, "api key") ||
		strings.Contains(combined, "api_key") ||
		strings.Contains(combined, "no credentials") ||
		strings.Contains(combined, "not authenticated") ||
		strings.Contains(combined, "auth")):
		return reasonAuthUnavail
	default:
		return reasonNonZeroExit
	}
}

func isFailoverReason(backend, reason string) bool {
	switch reason {
	case reasonRateLimited, reasonQuotaExhausted, reasonBinaryMissing:
		return true
	case reasonAuthUnavail:
		return backend == BackendPiAnthropic
	default:
		return false
	}
}

func extractAgyOutput(res CommandResult) string {
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed != "" && strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			for _, k := range []string{"output", "response", "result", "text"} {
				if s, ok := obj[k].(string); ok {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	return extractPlainOutput(res)
}

func extractPlainOutput(res CommandResult) string {
	if s := strings.TrimSpace(res.Stdout); s != "" {
		return s
	}
	return strings.TrimSpace(res.Stderr)
}

func resolveTimeout(explicit time.Duration) time.Duration {
	if explicit > 0 {
		return explicit
	}
	if raw := strings.TrimSpace(os.Getenv(EnvSpawnBudget)); raw != "" {
		if secs, err := strconv.ParseFloat(raw, 64); err == nil && secs > 0 {
			return time.Duration(secs * float64(time.Second))
		}
	}
	return DefaultTimeout
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, argv []string, stdin string, cwd string, timeout time.Duration) CommandResult {
	if len(argv) == 0 {
		return CommandResult{ReturnCode: 127, StartErr: errors.New("subagent: empty argv")}
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = cwd
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process) }
	cmd.WaitDelay = 100 * time.Millisecond

	var stdout, stderr cappedBuffer
	stdout.limit = maxOutputBytes
	stderr.limit = maxOutputBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return CommandResult{
			ReturnCode: 127,
			Stderr:     err.Error(),
			StartErr:   err,
		}
	}
	pgid := cmd.Process.Pid
	err := cmd.Wait()
	// Reap any background grandchildren left in the child's process group
	// (e.g. `sleep 300 &`) even after a normal leader exit. POSIX keeps a PGID
	// bound while any member remains alive, so signaling -pgid immediately after
	// Wait() kills surviving grandchildren and returns ESRCH when none exist.
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	if runCtx.Err() == context.DeadlineExceeded {
		return CommandResult{
			ReturnCode: 124,
			Stderr:     runCtx.Err().Error(),
			TimedOut:   true,
		}
	}
	if cmd.ProcessState == nil {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		return CommandResult{
			ReturnCode: 127,
			Stderr:     msg,
			StartErr:   err,
		}
	}
	return CommandResult{
		ReturnCode: cmd.ProcessState.ExitCode(),
		Stdout:     stdout.buf.String(),
		Stderr:     stderr.buf.String(),
	}
}

func killProcessGroup(p *os.Process) error {
	if p == nil || p.Pid <= 0 {
		return nil
	}
	err := syscall.Kill(-p.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

type cappedBuffer struct {
	limit int
	buf   bytes.Buffer
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	rem := c.limit - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			c.buf.Write(p[:rem])
		} else {
			c.buf.Write(p)
		}
	}
	return len(p), nil
}
