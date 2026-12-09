package runrecord

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
)

// SchemaVersion is the only record schema version this package reads or
// writes.
const SchemaVersion = 1

// Closed set of record origins.
const (
	OriginScheduler = "scheduler"
	OriginManual    = "manual"
)

// Closed set of workflows a record describes.
const (
	WorkflowResearch = "research"
	WorkflowBuild    = "build"
	WorkflowDeploy   = "deploy"
)

// Closed set of Build lanes. LaneNone, the empty string, is the lane of every
// non-Build record. LaneUnknown is valid only together with the gap GapLane.
const (
	LaneNone    = ""
	LaneDirect  = "direct"
	LaneSingle  = "single"
	LaneMulti   = "multi"
	LaneUnknown = "unknown"
)

// Closed set of run outcomes.
const (
	OutcomeCompleted  = "completed"
	OutcomeSuperseded = "superseded"
	OutcomeBlocked    = "blocked"
	OutcomeExhausted  = "exhausted"
	OutcomeAbandoned  = "abandoned"
)

// The five time class names, in contract order. Each is both the JSON key of
// a TimeClasses field and the suffix of its gap path.
const (
	ClassHumanWait         = "human_wait"
	ClassCIMergeWait       = "ci_merge_wait"
	ClassSchedulerOverhead = "scheduler_overhead"
	ClassAgentActive       = "agent_active"
	ClassUnattributed      = "unattributed"
)

// Count names: the JSON keys of Counts and the suffixes of its gap paths.
const (
	CountSpawns         = "spawns"
	CountSubagentSpawns = "subagent_spawns"
	CountReviewRounds   = "review_rounds"
	CountQuestions      = "questions"
	CountRespawns       = "respawns"
	CountStalls         = "stalls"
	CountLost           = "lost"
	CountRevives        = "revives"
)

// Quality signal names: the JSON keys of Quality and the suffixes of its gap
// paths.
const (
	QualityReviewFindings   = "review_findings"
	QualityCIRedFirstPush   = "ci_red_first_push"
	QualityForeignCommits   = "foreign_commits"
	QualityChangesRequested = "changes_requested"
	QualityDeployFailed     = "deploy_failed"
)

// The exported closed sets. They are variables only because Go has no constant
// slices: callers read them and never modify them.
var (
	// Origins lists the valid record origins.
	Origins = []string{OriginScheduler, OriginManual}
	// Workflows lists the valid record workflows.
	Workflows = []string{WorkflowResearch, WorkflowBuild, WorkflowDeploy}
	// Lanes lists the valid lanes, the empty lane included.
	Lanes = []string{LaneNone, LaneDirect, LaneSingle, LaneMulti, LaneUnknown}
	// Outcomes lists the valid run outcomes.
	Outcomes = []string{OutcomeCompleted, OutcomeSuperseded, OutcomeBlocked, OutcomeExhausted, OutcomeAbandoned}
	// ClassNames lists the five time classes in contract order.
	ClassNames = []string{ClassHumanWait, ClassCIMergeWait, ClassSchedulerOverhead, ClassAgentActive, ClassUnattributed}
	// CountNames lists the eight counts in contract order.
	CountNames = []string{
		CountSpawns, CountSubagentSpawns, CountReviewRounds, CountQuestions,
		CountRespawns, CountStalls, CountLost, CountRevives,
	}
	// ReviewFindingKeys is the closed set of quality.review_findings keys,
	// each of the form source:severity. The build severities are those of
	// the Build review disposition validator; the research ones are the
	// classification of a finding in a Research disposition round.
	ReviewFindingKeys = []string{
		"build:must-fix", "build:should-fix", "build:nit",
		"research:critical", "research:material", "research:advisory",
	}
)

// Gap paths. A path names the record field a fold could not derive; every lane
// task spells a gap through one of these constants.
const (
	GapWorkflow  = "workflow"
	GapLane      = "lane"
	GapOutcome   = "outcome"
	GapStartedAt = "started_at"
	GapEndedAt   = "ended_at"
	// GapTime marks timestamps that were out of order and clamped.
	GapTime = "time"

	GapTimeHumanWait         = "time." + ClassHumanWait
	GapTimeCIMergeWait       = "time." + ClassCIMergeWait
	GapTimeSchedulerOverhead = "time." + ClassSchedulerOverhead
	GapTimeAgentActive       = "time." + ClassAgentActive
	GapTimeUnattributed      = "time." + ClassUnattributed
	GapTimeWorkerEnd         = "time.worker_end"

	GapStepsPhase           = "steps.phase"
	GapStepsPhaseUnverified = "steps.phase.unverified"
	GapStepsMolecule        = "steps.molecule"

	GapWorkflowsParentMolecule = "workflows.parent_molecule"
	GapWorkflowsOutcome        = "workflows.outcome"

	GapCountSpawns         = "counts." + CountSpawns
	GapCountSubagentSpawns = "counts." + CountSubagentSpawns
	GapCountReviewRounds   = "counts." + CountReviewRounds
	GapCountQuestions      = "counts." + CountQuestions
	GapCountRespawns       = "counts." + CountRespawns
	GapCountStalls         = "counts." + CountStalls
	GapCountLost           = "counts." + CountLost
	GapCountRevives        = "counts." + CountRevives

	GapTokens          = "tokens"
	GapTokensSteps     = "tokens.steps"
	GapTokensSubagents = "tokens.subagents"
	GapTokensSpawn     = "tokens.spawn"

	GapQualityReviewFindings   = "quality." + QualityReviewFindings
	GapQualityCIRedFirstPush   = "quality." + QualityCIRedFirstPush
	GapQualityForeignCommits   = "quality." + QualityForeignCommits
	GapQualityChangesRequested = "quality." + QualityChangesRequested
	GapQualityDeployFailed     = "quality." + QualityDeployFailed

	GapPRMergeSHA = "pr.merge_sha"

	GapFingerprintShacharVersion = "fingerprint.shachar_version"
	GapFingerprintHarness        = "fingerprint.harness"
	GapFingerprintFiles          = "fingerprint.files"
	GapFingerprintFilesDrift     = "fingerprint.files.drift"
	GapFingerprintFilesSkills    = "fingerprint.files.skills"
)

// Record is one run record. Every top-level key is always encoded; the lists
// gaps, workflows, steps, phases and tokens encode as [] when empty, never as
// null. Times encode as RFC3339Nano UTC strings.
type Record struct {
	SchemaVersion int       `json:"schema_version"`
	Run           string    `json:"run"`
	Origin        string    `json:"origin"`
	Derived       bool      `json:"derived"`
	Gaps          []string  `json:"gaps"`
	Controlled    bool      `json:"controlled"`
	Workflow      string    `json:"workflow"`
	Lane          string    `json:"lane"`
	Outcome       string    `json:"outcome"`
	GoalBead      string    `json:"goal_bead"`
	MoleculeRoot  string    `json:"molecule_root"`
	StartedAt     time.Time `json:"started_at"`
	EndedAt       time.Time `json:"ended_at"`
	WallSeconds   float64   `json:"wall_seconds"`

	Time       TimeClasses `json:"time"`
	TimeDetail TimeDetail  `json:"time_detail"`
	Counts     Counts      `json:"counts"`

	Workflows []WorkflowRow `json:"workflows"`
	Steps     []StepRow     `json:"steps"`
	Phases    []PhaseRow    `json:"phases"`
	Tokens    []TokenRow    `json:"tokens"`

	Quality     Quality     `json:"quality"`
	PR          PR          `json:"pr"`
	Fingerprint Fingerprint `json:"fingerprint"`
}

// TimeClasses holds seconds per time class. A nil class is not derivable and
// must be named in the record's gaps as time.<class>.
type TimeClasses struct {
	HumanWait         *float64 `json:"human_wait"`
	CIMergeWait       *float64 `json:"ci_merge_wait"`
	SchedulerOverhead *float64 `json:"scheduler_overhead"`
	AgentActive       *float64 `json:"agent_active"`
	Unattributed      *float64 `json:"unattributed"`
}

// named lists the classes in contract order beside their names.
func (t TimeClasses) named() [5]struct {
	name string
	v    *float64
} {
	return [5]struct {
		name string
		v    *float64
	}{
		{ClassHumanWait, t.HumanWait},
		{ClassCIMergeWait, t.CIMergeWait},
		{ClassSchedulerOverhead, t.SchedulerOverhead},
		{ClassAgentActive, t.AgentActive},
		{ClassUnattributed, t.Unattributed},
	}
}

// Sum is the total of the non-null classes.
func (t TimeClasses) Sum() float64 {
	var s float64
	for _, c := range t.named() {
		if c.v != nil {
			s += *c.v
		}
	}
	return s
}

// HasNull reports whether any class is null.
func (t TimeClasses) HasNull() bool {
	for _, c := range t.named() {
		if c.v == nil {
			return true
		}
	}
	return false
}

// TimeDetail holds sub-totals of a time class. DependencyWait is part of
// scheduler_overhead and is never a sixth class.
type TimeDetail struct {
	DependencyWait float64 `json:"dependency_wait"`
}

// Counts holds the eight run counts. A nil count could not be observed, is
// named in the gaps as counts.<name> and is never zero.
type Counts struct {
	Spawns         *int64 `json:"spawns"`
	SubagentSpawns *int64 `json:"subagent_spawns"`
	ReviewRounds   *int64 `json:"review_rounds"`
	Questions      *int64 `json:"questions"`
	Respawns       *int64 `json:"respawns"`
	Stalls         *int64 `json:"stalls"`
	Lost           *int64 `json:"lost"`
	Revives        *int64 `json:"revives"`
}

// named lists the counts in contract order beside their names.
func (c Counts) named() [8]struct {
	name string
	v    *int64
} {
	return [8]struct {
		name string
		v    *int64
	}{
		{CountSpawns, c.Spawns}, {CountSubagentSpawns, c.SubagentSpawns},
		{CountReviewRounds, c.ReviewRounds}, {CountQuestions, c.Questions},
		{CountRespawns, c.Respawns}, {CountStalls, c.Stalls},
		{CountLost, c.Lost}, {CountRevives, c.Revives},
	}
}

// WorkflowRow is one workflow invocation. ParentMolecule is nil, with the gap
// workflows.parent_molecule, when the parent step's molecule cannot be
// resolved, and points at the empty string for a top-level invocation.
type WorkflowRow struct {
	Molecule       string    `json:"molecule"`
	Workflow       string    `json:"workflow"`
	ParentStep     string    `json:"parent_step"`
	ParentMolecule *string   `json:"parent_molecule"`
	StartedAt      time.Time `json:"started_at"`
	EndedAt        time.Time `json:"ended_at"`
	Outcome        string    `json:"outcome"`
	Origin         string    `json:"origin"`
}

// StepRow is keyed by molecule, workflow, step and arm, never by step alone.
type StepRow struct {
	Molecule string      `json:"molecule"`
	Workflow string      `json:"workflow"`
	Step     string      `json:"step"`
	Arm      string      `json:"arm"`
	Phase    string      `json:"phase"`
	Rounds   int64       `json:"rounds"`
	Time     TimeClasses `json:"time"`
}

// PhaseRow rolls step rows up per workflow and phase across invocations.
type PhaseRow struct {
	Workflow string      `json:"workflow"`
	Phase    string      `json:"phase"`
	Rounds   int64       `json:"rounds"`
	Time     TimeClasses `json:"time"`
}

// TokenRow is keyed by persona, provider, model, effort, tier, workflow, step
// and subagent. A nil token field means no grouped member reported it; Complete
// is false when any grouped usage row or spawn did not report a field or was
// itself incomplete.
type TokenRow struct {
	Persona    string `json:"persona"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Effort     string `json:"effort"`
	Tier       string `json:"tier"`
	Workflow   string `json:"workflow"`
	Step       string `json:"step"`
	Subagent   bool   `json:"subagent"`
	Input      *int64 `json:"input"`
	Output     *int64 `json:"output"`
	CacheRead  *int64 `json:"cache_read"`
	CacheWrite *int64 `json:"cache_write"`
	Reasoning  *int64 `json:"reasoning"`
	Complete   bool   `json:"complete"`
}

// Quality holds the typed quality signals. ReviewFindings holds counts only,
// keyed by ReviewFindingKeys; nil encodes null. ChangesRequested is one
// integer count, never a boolean. A nil signal is not observed and is named in
// the gaps as quality.<signal>.
type Quality struct {
	ReviewFindings   map[string]int64 `json:"review_findings"`
	CIRedFirstPush   *bool            `json:"ci_red_first_push"`
	ForeignCommits   *int64           `json:"foreign_commits"`
	ChangesRequested *int64           `json:"changes_requested"`
	DeployFailed     *bool            `json:"deploy_failed"`
}

// PR holds the pull-request facts of the run; a nil field is not observed.
type PR struct {
	Number   *int64     `json:"number"`
	MergeSHA *string    `json:"merge_sha"`
	MergedAt *time.Time `json:"merged_at"`
}

// MarshalJSON encodes the record with every top-level list as a list, never
// null, and every time as UTC, so a plain json.Marshal of a Record gives the
// same document as Marshal.
func (r Record) MarshalJSON() ([]byte, error) {
	type plain Record // no methods: avoids recursing into MarshalJSON
	p := plain(r)
	p.StartedAt = p.StartedAt.UTC()
	p.EndedAt = p.EndedAt.UTC()
	p.Gaps = nonNil(p.Gaps)
	p.Steps = nonNil(p.Steps)
	p.Phases = nonNil(p.Phases)
	p.Tokens = nonNil(p.Tokens)
	p.Workflows = make([]WorkflowRow, len(r.Workflows))
	for i, w := range r.Workflows {
		w.StartedAt, w.EndedAt = w.StartedAt.UTC(), w.EndedAt.UTC()
		p.Workflows[i] = w
	}
	if r.PR.MergedAt != nil {
		m := r.PR.MergedAt.UTC()
		p.PR.MergedAt = &m
	}
	p.Fingerprint.Personas = nonNil(p.Fingerprint.Personas)
	p.Fingerprint.Drift = nonNil(p.Fingerprint.Drift)
	return json.Marshal(p)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Marshal encodes r as the indented JSON of record.json, with a trailing
// newline. It refuses a record whose schema_version Unmarshal would refuse.
func Marshal(r Record) ([]byte, error) {
	if r.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("runrecord: schema_version %d, want %d", r.SchemaVersion, SchemaVersion)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("runrecord: marshal: %w", err)
	}
	return append(b, '\n'), nil
}

// Unmarshal decodes record.json. It refuses any schema_version other than
// SchemaVersion, a missing one included. Decoded times are in UTC.
func Unmarshal(data []byte) (Record, error) {
	var probe struct {
		SchemaVersion *int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return Record{}, fmt.Errorf("runrecord: decode: %w", err)
	}
	if probe.SchemaVersion == nil || *probe.SchemaVersion != SchemaVersion {
		return Record{}, fmt.Errorf("runrecord: unsupported schema_version, want %d", SchemaVersion)
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{}, fmt.Errorf("runrecord: decode: %w", err)
	}
	r.StartedAt, r.EndedAt = r.StartedAt.UTC(), r.EndedAt.UTC()
	for i := range r.Workflows {
		r.Workflows[i].StartedAt = r.Workflows[i].StartedAt.UTC()
		r.Workflows[i].EndedAt = r.Workflows[i].EndedAt.UTC()
	}
	if r.PR.MergedAt != nil {
		m := r.PR.MergedAt.UTC()
		r.PR.MergedAt = &m
	}
	return r, nil
}

// sumTolerance is the relative tolerance within which the time classes must
// sum to wall_seconds.
const sumTolerance = 1e-6

// Validate reports every violated record invariant, joined, or nil. It checks
// the closed values of origin, workflow, lane and outcome; that a lane is set
// only on a build record and unknown only with the gap lane; that review
// finding keys are in ReviewFindingKeys and counts are non-negative; that
// every null time class and null count is named in the gaps; that the non-null
// time classes sum to wall_seconds within a relative 1e-6; and that
// time_detail.dependency_wait does not exceed scheduler_overhead. Phase values
// are not checked here.
func (r Record) Validate() error {
	var errs []error
	errs = append(errs, r.closedValueErrs()...)
	errs = append(errs, r.laneErrs()...)
	errs = append(errs, r.timeGapErrs()...)
	errs = append(errs, r.countErrs()...)
	errs = append(errs, r.qualityErrs()...)
	errs = append(errs, r.timeSumErrs()...)
	errs = append(errs, r.dependencyWaitErrs()...)
	return errors.Join(errs...)
}

// gapped reports whether path is named in the record's gaps.
func (r Record) gapped(path string) bool { return slices.Contains(r.Gaps, path) }

// closedValueErrs checks origin, workflow, lane and outcome against their
// closed value sets.
func (r Record) closedValueErrs() []error {
	var errs []error
	check := func(field, v string, allowed []string) {
		if !slices.Contains(allowed, v) {
			errs = append(errs, fmt.Errorf("%s %q is not one of %v", field, v, allowed))
		}
	}
	check("origin", r.Origin, Origins)
	check("workflow", r.Workflow, Workflows)
	check("lane", r.Lane, Lanes)
	check("outcome", r.Outcome, Outcomes)
	return errs
}

// laneErrs checks that a lane is set only on a build record and unknown only
// with the gap lane.
func (r Record) laneErrs() []error {
	var errs []error
	if r.Lane != LaneNone && r.Workflow != WorkflowBuild {
		errs = append(errs, fmt.Errorf("lane %q on a %q record: lane is empty unless the workflow is build", r.Lane, r.Workflow))
	}
	if r.Lane == LaneUnknown && !r.gapped(GapLane) {
		errs = append(errs, fmt.Errorf("lane %q requires gap %q", r.Lane, GapLane))
	}
	return errs
}

// timeGapErrs checks that every null time class is named in the gaps.
func (r Record) timeGapErrs() []error {
	var errs []error
	for _, c := range r.Time.named() {
		if c.v == nil && !r.gapped("time."+c.name) {
			errs = append(errs, fmt.Errorf("null time class %s requires gap time.%s", c.name, c.name))
		}
	}
	return errs
}

// countErrs checks that every null count is named in the gaps and that no
// count is negative.
func (r Record) countErrs() []error {
	var errs []error
	for _, c := range r.Counts.named() {
		switch {
		case c.v == nil && !r.gapped("counts."+c.name):
			errs = append(errs, fmt.Errorf("null count %s requires gap counts.%s", c.name, c.name))
		case c.v != nil && *c.v < 0:
			errs = append(errs, fmt.Errorf("count counts.%s is negative: %d", c.name, *c.v))
		}
	}
	return errs
}

// qualityErrs checks the review finding keys and the non-negative quality
// counters. Finding keys are visited in sorted order so the joined error is
// deterministic.
func (r Record) qualityErrs() []error {
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(r.Quality.ReviewFindings)) {
		if !slices.Contains(ReviewFindingKeys, k) {
			errs = append(errs, fmt.Errorf("review_findings key %q is not one of %v", k, ReviewFindingKeys))
		} else if n := r.Quality.ReviewFindings[k]; n < 0 {
			errs = append(errs, fmt.Errorf("review_findings %q is negative: %d", k, n))
		}
	}
	if v := r.Quality.ForeignCommits; v != nil && *v < 0 {
		errs = append(errs, fmt.Errorf("quality.foreign_commits is negative: %d", *v))
	}
	if v := r.Quality.ChangesRequested; v != nil && *v < 0 {
		errs = append(errs, fmt.Errorf("quality.changes_requested is negative: %d", *v))
	}
	return errs
}

// timeSumErrs checks that the non-null time classes sum to wall_seconds.
func (r Record) timeSumErrs() []error {
	sum := r.Time.Sum()
	if !(math.Abs(sum-r.WallSeconds) <= sumTolerance*math.Max(math.Abs(sum), math.Abs(r.WallSeconds))) {
		return []error{fmt.Errorf("time classes sum to %v, want wall_seconds %v", sum, r.WallSeconds)}
	}
	return nil
}

// dependencyWaitErrs checks that dependency_wait fits within
// scheduler_overhead.
func (r Record) dependencyWaitErrs() []error {
	dep := r.TimeDetail.DependencyWait
	switch over := r.Time.SchedulerOverhead; {
	case over == nil && dep != 0:
		return []error{fmt.Errorf("time_detail.dependency_wait %v with a null scheduler_overhead", dep)}
	case over != nil && dep > *over*(1+sumTolerance):
		return []error{fmt.Errorf("time_detail.dependency_wait %v exceeds scheduler_overhead %v", dep, *over)}
	}
	return nil
}
