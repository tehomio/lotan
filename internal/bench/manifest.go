package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/evalcore"
)

const (
	// SchemaVersion is the only bench.toml schema_version this package reads.
	SchemaVersion = 1
	// SnapshotSchema is the schema tag of a committed compact snapshot.
	SnapshotSchema = "lotan.bench.snapshot/v1"

	manifestFile = "bench.toml"
	tasksDir     = "tasks"
	snapshotsDir = "snapshots"

	// Task surfaces and fixture tiers.
	SurfaceContext = "context"
	SurfaceSkill   = "skill"
	SurfacePersona = "persona"
	SurfaceCross   = "cross-surface"
	TierMicro      = "micro"
	TierWorktree   = "repo-worktree"

	// Manifest kinds.
	KindGolden            = "golden"
	KindReleaseRegression = "release-regression"

	// Regression tiers, lifecycle statuses, and risk-weight bounds.
	RegressionTierDeterministic = "deterministic"
	RegressionTierAgentic       = "agentic"
	RegressionStatusActive      = "active"
	RegressionStatusGraduated   = "graduated"
	DefaultRegressionRiskWeight = 5
	MinRegressionRiskWeight     = 1
	MaxRegressionRiskWeight     = 10

	maxFileBytes    = 1 << 20
	maxTimeoutS     = 3600
	defaultRepeats  = 3
	gitCheckTimeout = 30 * time.Second
)

// ErrInvalid wraps every refusal of a malformed dataset: unreadable or
// missing files, TOML that does not decode strictly, an unsupported schema
// version. The CLI maps it to its refusal exit status; semantic defects of a
// loadable dataset are Issues instead.
var ErrInvalid = errors.New("invalid benchmark dataset")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var (
	idRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

	surfaces           = []string{SurfaceContext, SurfaceSkill, SurfacePersona, SurfaceCross}
	tiers              = []string{TierMicro, TierWorktree}
	pillars            = []string{evalcore.PillarOutcome, evalcore.PillarProcess, evalcore.PillarStyle, evalcore.PillarEfficiency}
	manifestKinds      = []string{KindGolden, KindReleaseRegression}
	regressionTiers    = []string{RegressionTierDeterministic, RegressionTierAgentic}
	regressionStatuses = []string{RegressionStatusActive, RegressionStatusGraduated}
)

// Manifest is the parsed bench.toml.
type Manifest struct {
	SchemaVersion  int    `toml:"schema_version"`
	DatasetID      string `toml:"dataset_id"`
	DatasetVersion string `toml:"dataset_version"`
	// Kind optionally distinguishes dataset families ("" | "golden" | "release-regression").
	Kind           string `toml:"kind"`
	DefaultMatrix  string `toml:"default_matrix"`
	DefaultRepeats int    `toml:"default_repeats"`
	// DefaultJudgeModel is the optional judge model for graded pillars.
	DefaultJudgeModel string     `toml:"default_judge_model"`
	Guardrails        Guardrails `toml:"guardrails"`
	Matrices          []Matrix   `toml:"matrices"`
}

// Guardrails are the cost and quality limits a candidate verdict enforces.
type Guardrails struct {
	MaxUSDDeltaPct   float64 `toml:"max_usd_delta_pct"`
	MaxTokenTaxPct   float64 `toml:"max_token_tax_pct"`
	MinCacheHitRatio float64 `toml:"min_cache_hit_ratio"`
	MinPassPowKDelta float64 `toml:"min_pass_pow_k_delta"`
	// MaxSignTestP is the largest paired sign-test p-value at which a
	// pass-rate delta counts as significant; 1.0 disables the gate.
	MaxSignTestP float64 `toml:"max_sign_test_p"`
}

// DefaultGuardrails are applied for every guardrail bench.toml leaves unset.
func DefaultGuardrails() Guardrails {
	return Guardrails{MaxUSDDeltaPct: 25, MaxTokenTaxPct: 30, MinCacheHitRatio: 0.25, MinPassPowKDelta: 0, MaxSignTestP: 0.10}
}

// Task is one tasks/<id>.toml.
type Task struct {
	ID         string          `toml:"id"`
	Title      string          `toml:"title"`
	Surface    string          `toml:"surface"`
	Tier       string          `toml:"tier"`
	Prompt     string          `toml:"prompt"`
	TimeoutS   int             `toml:"timeout_s"`
	Fixture    Fixture         `toml:"fixture"`
	Persona    *Persona        `toml:"persona"`
	Regression *RegressionMeta `toml:"regression"`
	Expect     Expect          `toml:"expect"`

	file string // dataset-relative path, for diagnostics
}

// RegressionMeta carries optional release-regression bug-bead metadata for a task.
type RegressionMeta struct {
	BeadID         string   `toml:"bead_id"`
	CommitSHA      string   `toml:"commit_sha"`
	EscapedVersion string   `toml:"escaped_version"`
	RegressionTier string   `toml:"regression_tier"`
	Status         string   `toml:"status"`
	GraduatedTest  string   `toml:"graduated_test"`
	Components     []string `toml:"components"`
	RiskWeight     int      `toml:"risk_weight"`
	CreatedAt      string   `toml:"created_at"`
	ReplayCommand  []string `toml:"replay_command"`
}

// Fixture locates a task's starting files: a dataset-relative directory
// (micro) or a pinned 40-character commit SHA of the host repository
// (repo-worktree).
type Fixture struct {
	Dir string `toml:"dir"`
	Ref string `toml:"ref"`
}

// Persona names the persona an arm mounts for the task.
type Persona struct {
	Name string `toml:"name"`
}

// Expect groups a task's assertions by pillar.
type Expect struct {
	Outcome    *Outcome    `toml:"outcome"`
	Process    *Process    `toml:"process"`
	Style      *Style      `toml:"style"`
	Efficiency *Efficiency `toml:"efficiency"`
	Rubric     *Rubric     `toml:"rubric"`
}

// Outcome asserts on the final answer and the work product.
type Outcome struct {
	Contains    []string     `toml:"contains"`
	NotContains []string     `toml:"not_contains"`
	Regex       []string     `toml:"regex"`
	CodeGraders []CodeGrader `toml:"code_graders"`
}

// CodeGrader is a command run in the trial's work directory.
type CodeGrader struct {
	ID       string   `toml:"id"`
	Command  []string `toml:"command"`
	TimeoutS int      `toml:"timeout_s"`
}

// Process asserts on the trajectory.
type Process struct {
	SkillRead     *bool    `toml:"skill_read"`
	ToolCalled    []string `toml:"tool_called"`
	ToolNotCalled []string `toml:"tool_not_called"`
	ToolSequence  []string `toml:"tool_sequence"`
	MaxTurns      *int     `toml:"max_turns"`
	MaxToolErrors *int     `toml:"max_tool_errors"`
}

// Style asserts on the shape of the answer.
type Style struct {
	NotContains    []string `toml:"not_contains"`
	MaxOutputChars *int     `toml:"max_output_chars"`
}

// Efficiency bounds the cost of a run.
type Efficiency struct {
	MaxWallMS        *int64   `toml:"max_wall_ms"`
	MaxTokens        *int64   `toml:"max_tokens"`
	MinCacheHitRatio *float64 `toml:"min_cache_hit_ratio"`
}

// Rubric is an optional blinded-judge rubric. Digest, when set, pins the
// rubric: validation fails if the criteria drift from it.
type Rubric struct {
	PassThreshold float64     `toml:"pass_threshold"`
	Digest        string      `toml:"digest"`
	Criteria      []Criterion `toml:"criteria"`
}

// Criterion is one rubric line.
type Criterion struct {
	ID          string  `toml:"id"`
	Pillar      string  `toml:"pillar"`
	Description string  `toml:"description"`
	Weight      float64 `toml:"weight"`
}

// ComputeDigest is the canonical rubric digest of r, the value Digest pins.
func (r Rubric) ComputeDigest() string {
	er := evalcore.Rubric{PassThreshold: r.PassThreshold}
	for _, c := range r.Criteria {
		er.Criteria = append(er.Criteria, evalcore.Criterion{ID: c.ID, Pillar: c.Pillar, Description: c.Description, Weight: c.Weight})
	}
	return evalcore.RubricDigest(er)
}

// Dataset is a loaded benchmark dataset.
type Dataset struct {
	// Root is the dataset directory as given to Load.
	Root     string
	Manifest Manifest
	// Tasks are sorted by ID.
	Tasks []Task
}

// Issue is one defect found by Validate.
type Issue struct {
	// Task is the offending task ID, empty for a dataset-level defect.
	Task string
	// File is the dataset-relative file the defect belongs to.
	File   string
	Reason string
}

func (i Issue) String() string {
	if i.Task != "" {
		return fmt.Sprintf("task %s (%s): %s", i.Task, i.File, i.Reason)
	}
	return fmt.Sprintf("%s: %s", i.File, i.Reason)
}

// Report is the result of Validate.
type Report struct {
	Dataset *Dataset
	Issues  []Issue
}

// OK reports whether the dataset has no issues.
func (r *Report) OK() bool { return len(r.Issues) == 0 }

// ValidateOptions tunes Validate.
type ValidateOptions struct {
	// RepoRoot is the host git repository that repo-worktree refs and persona
	// files are checked against. Empty skips those two existence checks (the
	// ref's format is still enforced).
	RepoRoot string
}

// Load reads and strictly decodes bench.toml and tasks/*.toml under root. It
// checks only what makes the files unreadable (syntax, unknown keys, types,
// schema version); Validate checks the rest.
func Load(root string) (*Dataset, error) {
	mb, err := readCapped(filepath.Join(root, manifestFile))
	if err != nil {
		return nil, invalidf("%s: %v", manifestFile, err)
	}
	// Decode over the defaults so an absent [guardrails] table (or key) keeps them.
	m := Manifest{Guardrails: DefaultGuardrails()}
	if err := decodeStrict(mb, &m); err != nil {
		return nil, invalidf("%s: %v", manifestFile, err)
	}
	if m.SchemaVersion != SchemaVersion {
		return nil, invalidf("%s: schema_version %d is not supported (want %d)", manifestFile, m.SchemaVersion, SchemaVersion)
	}
	if m.DefaultMatrix == "" {
		m.DefaultMatrix = MatrixAblation4
	}
	if m.DefaultRepeats == 0 {
		m.DefaultRepeats = defaultRepeats
	}
	d := &Dataset{Root: root, Manifest: m}

	entries, err := os.ReadDir(filepath.Join(root, tasksDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, invalidf("%s: %v", tasksDir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		rel := tasksDir + "/" + e.Name()
		tb, err := readCapped(filepath.Join(root, tasksDir, e.Name()))
		if err != nil {
			return nil, invalidf("%s: %v", rel, err)
		}
		var t Task
		md, err := decodeStrictMeta(tb, &t)
		if err != nil {
			return nil, invalidf("%s: %v", rel, err)
		}
		if t.Regression != nil && !md.IsDefined("regression", "risk_weight") {
			t.Regression.RiskWeight = DefaultRegressionRiskWeight
		}
		t.file = rel
		d.Tasks = append(d.Tasks, t)
	}
	sort.SliceStable(d.Tasks, func(i, j int) bool { return d.Tasks[i].file < d.Tasks[j].file })
	return d, nil
}

// Validate loads the dataset at root and checks it offline: manifest values,
// matrices, every task (fixture paths, pinned refs, rubric digests, graders)
// and committed snapshots. A non-nil error means the dataset could not be
// loaded (it matches ErrInvalid for malformed content); defects of a loaded
// dataset are in Report.Issues.
func Validate(root string, opts ValidateOptions) (*Report, error) {
	d, err := Load(root)
	if err != nil {
		return nil, err
	}
	return &Report{Dataset: d, Issues: d.check(opts)}, nil
}

func (d *Dataset) check(opts ValidateOptions) []Issue {
	var issues []Issue
	add := func(task, file, format string, args ...any) {
		issues = append(issues, Issue{Task: task, File: file, Reason: fmt.Sprintf(format, args...)})
	}
	m := d.Manifest
	if !idRE.MatchString(m.DatasetID) {
		add("", manifestFile, "dataset_id %q must match %s", m.DatasetID, idRE)
	}
	if strings.TrimSpace(m.DatasetVersion) == "" {
		add("", manifestFile, "dataset_version is required")
	}
	if m.Kind != "" && !slices.Contains(manifestKinds, m.Kind) {
		add("", manifestFile, "kind %q must be empty or one of %s", m.Kind, strings.Join(manifestKinds, ", "))
	}
	if m.DefaultRepeats < 1 {
		add("", manifestFile, "default_repeats must be >= 1, got %d", m.DefaultRepeats)
	}
	g := m.Guardrails
	if g.MaxUSDDeltaPct < 0 || g.MaxTokenTaxPct < 0 {
		add("", manifestFile, "guardrails max_usd_delta_pct and max_token_tax_pct must be >= 0")
	}
	if g.MinCacheHitRatio < 0 || g.MinCacheHitRatio > 1 {
		add("", manifestFile, "guardrails.min_cache_hit_ratio must be within [0, 1]")
	}
	if !(g.MaxSignTestP > 0 && g.MaxSignTestP <= 1) {
		add("", manifestFile, "guardrails.max_sign_test_p must be within (0, 1], got %v", g.MaxSignTestP)
	}
	seenMatrix := map[string]bool{MatrixAblation4: true}
	for _, mx := range m.Matrices {
		if mx.Name == MatrixAblation4 {
			add("", manifestFile, "matrix %q is built in and cannot be redeclared", mx.Name)
		} else if seenMatrix[mx.Name] {
			add("", manifestFile, "matrix %q is declared twice", mx.Name)
		}
		seenMatrix[mx.Name] = true
		if err := mx.Validate(); err != nil {
			add("", manifestFile, "%v", err)
		}
	}
	if !seenMatrix[m.DefaultMatrix] {
		add("", manifestFile, "default_matrix %q is neither built in nor declared in [[matrices]]", m.DefaultMatrix)
	}

	if len(d.Tasks) == 0 {
		add("", tasksDir, "no tasks/*.toml found")
	}
	seen := map[string]bool{}
	for i := range d.Tasks {
		t := &d.Tasks[i]
		if seen[t.ID] && t.ID != "" {
			add(t.ID, t.file, "duplicate task id")
		}
		seen[t.ID] = true
		for _, reason := range d.checkTask(t, opts) {
			add(t.ID, t.file, "%s", reason)
		}
	}
	issues = append(issues, d.checkSnapshots()...)
	return issues
}

func (d *Dataset) checkTask(t *Task, opts ValidateOptions) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	stem := strings.TrimSuffix(filepath.Base(t.file), ".toml")
	switch {
	case !idRE.MatchString(t.ID):
		add("id %q must match %s", t.ID, idRE)
	case t.ID != stem:
		add("id %q must equal the file name %q", t.ID, stem)
	}
	if strings.TrimSpace(t.Title) == "" {
		add("title is required")
	}
	if strings.TrimSpace(t.Prompt) == "" {
		add("prompt is required")
	}
	if !slices.Contains(surfaces, t.Surface) {
		add("surface %q must be one of %s", t.Surface, strings.Join(surfaces, ", "))
	}
	if t.TimeoutS < 1 || t.TimeoutS > maxTimeoutS {
		add("timeout_s %d must be within [1, %d]", t.TimeoutS, maxTimeoutS)
	}
	switch t.Tier {
	case TierMicro:
		if t.Fixture.Ref != "" {
			add("fixture.ref is only valid for tier %q", TierWorktree)
		}
		if t.Fixture.Dir != "" {
			if reason := d.checkFixtureDir(t.Fixture.Dir); reason != "" {
				add("%s", reason)
			}
		}
	case TierWorktree:
		if t.Fixture.Dir != "" {
			add("fixture.dir is only valid for tier %q", TierMicro)
		}
		if !shaRE.MatchString(t.Fixture.Ref) {
			add("fixture.ref %q must be a pinned 40-character lowercase hex commit SHA", t.Fixture.Ref)
		} else if opts.RepoRoot != "" {
			if err := commitExists(opts.RepoRoot, t.Fixture.Ref); err != nil {
				add("fixture.ref %s is not a commit in the repository: %v", t.Fixture.Ref, err)
			}
		}
	default:
		add("tier %q must be one of %s", t.Tier, strings.Join(tiers, ", "))
	}

	if t.Persona != nil && !idRE.MatchString(t.Persona.Name) {
		add("persona.name %q must match %s", t.Persona.Name, idRE)
	} else if t.Surface == SurfacePersona && t.Persona == nil {
		add("surface %q requires a [persona] table", SurfacePersona)
	} else if t.Persona != nil && opts.RepoRoot != "" {
		p := filepath.Join(opts.RepoRoot, ".lotan", "personas", t.Persona.Name+".md")
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			add("persona %q has no .lotan/personas/%s.md in the repository", t.Persona.Name, t.Persona.Name)
		}
	}
	if d.Manifest.Kind == KindReleaseRegression && t.Regression == nil {
		add("dataset kind %q requires a [regression] table", KindReleaseRegression)
	}
	if t.Regression != nil {
		out = append(out, d.checkRegression(t.Regression)...)
	}
	return append(out, checkExpect(t.Expect)...)
}

func (d *Dataset) checkRegression(r *RegressionMeta) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	if !idRE.MatchString(r.BeadID) {
		add("regression.bead_id %q must match %s", r.BeadID, idRE)
	}
	if r.CommitSHA != "" && !shaRE.MatchString(r.CommitSHA) {
		add("regression.commit_sha %q must be a pinned 40-character lowercase hex commit SHA", r.CommitSHA)
	}
	if strings.TrimSpace(r.EscapedVersion) == "" {
		add("regression.escaped_version is required")
	}
	if !slices.Contains(regressionTiers, r.RegressionTier) {
		add("regression.regression_tier %q must be one of %s", r.RegressionTier, strings.Join(regressionTiers, ", "))
	}
	if !slices.Contains(regressionStatuses, r.Status) {
		add("regression.status %q must be one of %s", r.Status, strings.Join(regressionStatuses, ", "))
	}
	if r.Status == RegressionStatusGraduated && strings.TrimSpace(r.GraduatedTest) == "" {
		add("regression.graduated_test is required when regression.status is %q", RegressionStatusGraduated)
	}
	if r.RiskWeight < MinRegressionRiskWeight || r.RiskWeight > MaxRegressionRiskWeight {
		add("regression.risk_weight %d must be within [%d, %d]", r.RiskWeight, MinRegressionRiskWeight, MaxRegressionRiskWeight)
	}
	if r.CreatedAt != "" {
		if _, err := time.Parse(time.RFC3339, r.CreatedAt); err != nil {
			add("regression.created_at %q must be RFC3339: %v", r.CreatedAt, err)
		}
	}
	for _, c := range r.Components {
		if strings.TrimSpace(c) == "" {
			add("regression.components entries must be non-empty")
			break
		}
	}
	if r.RegressionTier == RegressionTierDeterministic {
		if len(r.ReplayCommand) == 0 || strings.TrimSpace(r.ReplayCommand[0]) == "" {
			add("regression.replay_command is required for regression_tier %q", RegressionTierDeterministic)
		}
	}
	if len(r.ReplayCommand) > 0 && strings.TrimSpace(r.ReplayCommand[0]) != "" {
		if reason := d.checkDatasetFile("regression.replay_command[0]", r.ReplayCommand[0]); reason != "" {
			add("%s", reason)
		}
	}
	return out
}

// checkDatasetFile returns why rel is not a usable regular file inside the dataset, or "".
func (d *Dataset) checkDatasetFile(field, rel string) string {
	if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return fmt.Sprintf("%s %q must be a relative path inside the dataset", field, rel)
	}
	root, err := filepath.EvalSymlinks(d.Root)
	if err != nil {
		return fmt.Sprintf("dataset root is unreadable: %v", err)
	}
	p, err := filepath.EvalSymlinks(filepath.Join(d.Root, filepath.FromSlash(rel)))
	if err != nil {
		return fmt.Sprintf("%s %q does not exist", field, rel)
	}
	if r, err := filepath.Rel(root, p); err != nil || !filepath.IsLocal(r) {
		return fmt.Sprintf("%s %q resolves outside the dataset", field, rel)
	}
	if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
		return fmt.Sprintf("%s %q is not a regular file", field, rel)
	}
	return ""
}

func checkExpect(e Expect) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if e.Outcome == nil && e.Process == nil && e.Style == nil && e.Efficiency == nil && e.Rubric == nil {
		add("expect must declare at least one assertion")
	}
	if o := e.Outcome; o != nil {
		for _, re := range o.Regex {
			if _, err := regexp.Compile(re); err != nil {
				add("expect.outcome.regex %q does not compile: %v", re, err)
			}
		}
		ids := map[string]bool{}
		for _, g := range o.CodeGraders {
			switch {
			case !idRE.MatchString(g.ID):
				add("code grader id %q must match %s", g.ID, idRE)
			case ids[g.ID]:
				add("code grader %q is declared twice", g.ID)
			}
			ids[g.ID] = true
			if len(g.Command) == 0 || strings.TrimSpace(g.Command[0]) == "" {
				add("code grader %q needs a command", g.ID)
			}
			if g.TimeoutS < 1 || g.TimeoutS > maxTimeoutS {
				add("code grader %q timeout_s %d must be within [1, %d]", g.ID, g.TimeoutS, maxTimeoutS)
			}
		}
	}
	if p := e.Process; p != nil {
		if p.MaxTurns != nil && *p.MaxTurns < 1 {
			add("expect.process.max_turns must be >= 1")
		}
		if p.MaxToolErrors != nil && *p.MaxToolErrors < 0 {
			add("expect.process.max_tool_errors must be >= 0")
		}
	}
	if s := e.Style; s != nil && s.MaxOutputChars != nil && *s.MaxOutputChars < 1 {
		add("expect.style.max_output_chars must be >= 1")
	}
	if f := e.Efficiency; f != nil {
		if f.MaxTokens != nil && *f.MaxTokens < 1 {
			add("expect.efficiency.max_tokens must be >= 1")
		}
		if f.MaxWallMS != nil && *f.MaxWallMS < 1 {
			add("expect.efficiency.max_wall_ms must be >= 1")
		}
		if f.MinCacheHitRatio != nil && (*f.MinCacheHitRatio < 0 || *f.MinCacheHitRatio > 1) {
			add("expect.efficiency.min_cache_hit_ratio must be within [0, 1]")
		}
	}
	if r := e.Rubric; r != nil {
		out = append(out, checkRubric(r)...)
	}
	return out
}

func checkRubric(r *Rubric) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if r.PassThreshold <= 0 || r.PassThreshold > 1 {
		add("expect.rubric.pass_threshold %v must be within (0, 1]", r.PassThreshold)
	}
	if len(r.Criteria) == 0 {
		add("expect.rubric needs at least one criterion")
	}
	ids := map[string]bool{}
	for _, c := range r.Criteria {
		switch {
		case !idRE.MatchString(c.ID):
			add("rubric criterion id %q must match %s", c.ID, idRE)
		case ids[c.ID]:
			add("rubric criterion %q is declared twice", c.ID)
		}
		ids[c.ID] = true
		if !slices.Contains(pillars, c.Pillar) {
			add("rubric criterion %q pillar %q must be one of %s", c.ID, c.Pillar, strings.Join(pillars, ", "))
		}
		if strings.TrimSpace(c.Description) == "" {
			add("rubric criterion %q needs a description", c.ID)
		}
		if c.Weight <= 0 {
			add("rubric criterion %q weight must be > 0", c.ID)
		}
	}
	if r.Digest != "" {
		if got := r.ComputeDigest(); got != r.Digest {
			add("expect.rubric.digest %s does not match the rubric (computed %s)", r.Digest, got)
		}
	}
	return out
}

// checkFixtureDir returns why dir is not a usable fixture directory, or "".
func (d *Dataset) checkFixtureDir(dir string) string {
	if filepath.IsAbs(dir) || !filepath.IsLocal(dir) {
		return fmt.Sprintf("fixture.dir %q must be a relative path inside the dataset", dir)
	}
	root, err := filepath.EvalSymlinks(d.Root)
	if err != nil {
		return fmt.Sprintf("dataset root is unreadable: %v", err)
	}
	p, err := filepath.EvalSymlinks(filepath.Join(d.Root, dir))
	if err != nil {
		return fmt.Sprintf("fixture.dir %q does not exist", dir)
	}
	if rel, err := filepath.Rel(root, p); err != nil || !filepath.IsLocal(rel) {
		return fmt.Sprintf("fixture.dir %q resolves outside the dataset", dir)
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return fmt.Sprintf("fixture.dir %q is not a directory", dir)
	}
	return ""
}

// checkSnapshots validates each committed snapshots/*.json: a regular file
// under the size cap, valid JSON, the snapshot schema, an id equal to the file
// name, and this dataset's id.
func (d *Dataset) checkSnapshots() []Issue {
	var issues []Issue
	entries, err := os.ReadDir(filepath.Join(d.Root, snapshotsDir))
	if err != nil {
		return nil // an absent snapshots/ directory is fine
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rel := snapshotsDir + "/" + e.Name()
		bad := func(format string, args ...any) {
			issues = append(issues, Issue{File: rel, Reason: fmt.Sprintf(format, args...)})
		}
		b, err := readCapped(filepath.Join(d.Root, rel))
		if err != nil {
			bad("%v", err)
			continue
		}
		var h struct {
			Schema    string `json:"schema"`
			SnapID    string `json:"snapshot_id"`
			DatasetID string `json:"dataset_id"`
		}
		if err := json.Unmarshal(b, &h); err != nil {
			bad("not valid JSON: %v", err)
			continue
		}
		switch {
		case h.Schema != SnapshotSchema:
			bad("schema %q is not %q", h.Schema, SnapshotSchema)
		case h.SnapID != strings.TrimSuffix(e.Name(), ".json"):
			bad("snapshot_id %q must equal the file name", h.SnapID)
		case h.DatasetID != d.Manifest.DatasetID:
			bad("dataset_id %q does not match the manifest's %q", h.DatasetID, d.Manifest.DatasetID)
		}
	}
	return issues
}

// commitExists reports whether sha names a commit in the repository at repo,
// using only local git object lookups.
func commitExists(repo, sha string) error {
	ctx, cancel := context.WithTimeout(context.Background(), gitCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "cat-file", "-e", sha+"^{commit}")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// readCapped reads a regular file of at most maxFileBytes.
func readCapped(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxFileBytes)
	}
	return b, nil
}

// decodeStrict decodes TOML into v and refuses keys v does not declare.
func decodeStrict(b []byte, v any) error {
	_, err := decodeStrictMeta(b, v)
	return err
}

func decodeStrictMeta(b []byte, v any) (toml.MetaData, error) {
	md, err := toml.Decode(string(b), v)
	if err != nil {
		return md, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		keys := make([]string, len(un))
		for i, k := range un {
			keys[i] = k.String()
		}
		return md, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	return md, nil
}
