// Package skilleval is the blinded evaluation engine behind `shachar skill
// eval`. Prepare snapshots a candidate skill and its comparison arm (no skill
// for an ablation, a baseline skill for an A/B) into a 0700 plan directory
// with counterbalanced opaque trial IDs and ex-ante frozen case and rubric
// digests; only private/ names the arms. Run executes every trial once
// through a pluggable Runner (stock Pi in v1) in an isolated scratch
// directory, recording the masked JSONL trajectory, KV-cache usage and
// code-grader results, then has a blinded LLM judge grade rubric cases. Score
// grades the blind records offline across the outcome, process, style and
// efficiency pillars before it joins the private arm mapping, and returns
// pass@k, pass^k, paired lift, efficiency deltas and one verdict. Calibrate
// compares human verdicts with the automated ones. Only Run calls a model, and
// only with explicit operator approval. The domain-neutral engine (runner,
// transcript, graders, judge, pillar checks, verdict precedence, statistics
// and calibration) is internal/evalcore; this package adds the skill arms,
// the skill_read activation pillar and the skill eval schemas.
package skilleval

import (
	"fmt"
	"os"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/skillstd"
)

// Report schemas.
const (
	PlanSchema      = "lotan.skill.eval.plan/v1"
	MappingSchema   = "lotan.skill.eval.mapping/v1"
	RecordSchema    = "lotan.skill.eval.record/v1"
	JudgmentSchema  = "lotan.skill.eval.judgment/v1"
	ScoreSchema     = "lotan.skill.eval.score/v1"
	CalibrateSchema = "lotan.skill.eval.calibrate/v1"
	WaiverSchema    = "lotan.skill.eval.waiver/v1"
	WaiveSchema     = "lotan.skill.eval.waive/v1"
)

// Plan kinds.
const (
	// KindAblation compares the skill with no skill at all.
	KindAblation = "ablation"
	// KindAB compares a new version of a skill with a baseline version.
	KindAB = "ab"
)

// Arm names. They appear only under private/ and in Score's report.
const (
	ArmWithSkill    = "with_skill"
	ArmWithoutSkill = "without_skill"
	ArmOld          = "old"
	ArmNew          = "new"
)

// Trial statuses. Anything other than StatusOK is not graded and never retried.
const (
	StatusOK              = evalcore.StatusOK
	StatusInvalid         = evalcore.StatusInvalid
	StatusTimeout         = evalcore.StatusTimeout
	StatusProviderRefused = evalcore.StatusProviderRefused
)

// Verdicts, in precedence order.
const (
	VerdictRunMore = evalcore.VerdictRunMore
	VerdictReject  = evalcore.VerdictReject
	VerdictRevise  = evalcore.VerdictRevise
	VerdictKeep    = evalcore.VerdictKeep
)

// ErrRefused marks unsafe or invalid input, a tampered plan or a missing
// approval: nothing was started. The CLI maps it to exit 2. It is
// evalcore.ErrRefused, so a refusal from the shared engine matches too.
var ErrRefused = evalcore.ErrRefused

func refusef(format string, args ...any) error {
	return fmt.Errorf("skill eval: %w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// Plan is plan.json: the blind half of a plan. It names no arm.
type Plan struct {
	Schema        string            `json:"schema"`
	Skill         string            `json:"skill"`
	Repeats       int               `json:"repeats"`
	Cases         []skillstd.Case   `json:"cases"`
	CaseDigests   map[string]string `json:"case_digests"`
	RubricDigests map[string]string `json:"rubric_digests"`
	Trials        []Trial           `json:"trials"`
}

// Trial is one blind run: an opaque ID, its case and the matched pair it
// belongs to (both arms of a pair run the same case).
type Trial = evalcore.Trial

func (p *Plan) caseByID(id string) (skillstd.Case, bool) {
	for _, c := range p.Cases {
		if c.ID == id {
			return c, true
		}
	}
	return skillstd.Case{}, false
}

// Mapping is private/mapping.json: which arm each trial ran.
type Mapping struct {
	Schema  string            `json:"schema"`
	Kind    string            `json:"kind"`
	Arms    map[string]Arm    `json:"arms"`
	Catalog []CatalogSkill    `json:"catalog"`
	Trials  map[string]string `json:"trials"`
}

// Arm is one side of the comparison. An arm without a skill has an empty
// Name and digest.
type Arm struct {
	Skill  bool   `json:"skill"`
	Name   string `json:"name,omitempty"`
	Source string `json:"source,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// CatalogSkill is a sibling skill every arm carries, so the candidate
// competes for activation the way it would in a real catalog.
type CatalogSkill struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	SHA256 string `json:"sha256"`
}

// The trial output types are evalcore's.
type (
	// Usage is the summed provider usage of a run's assistant messages.
	Usage = evalcore.Usage
	// Step is one tool call of a trajectory, numbered from 1.
	Step = evalcore.Step
	// GraderResult is the outcome of one code grader.
	GraderResult = evalcore.GraderResult
	// TrialOutput is what a Runner observed for one trial, already masked.
	TrialOutput = evalcore.TrialOutput
	// Judgment is judgments/<trial>.json: the blinded judge's grade of one
	// record against the rubric frozen at prepare time.
	Judgment = evalcore.Judgment
	// CriterionGrade is the judge's grade of one rubric criterion.
	CriterionGrade = evalcore.CriterionGrade
)

// Record is records/<trial>.json: a blind TrialOutput tied to its frozen case.
type Record struct {
	Schema     string `json:"schema"`
	Trial      string `json:"trial"`
	Case       string `json:"case"`
	Mode       string `json:"mode"`
	CaseDigest string `json:"case_digest"`
	TrialOutput
}

// maxRecordBytes bounds one record or judgment file.
const maxRecordBytes = evalcore.MaxRecordBytes

func caseDigest(c skillstd.Case) string { return evalcore.DigestJSON(c) }

func mkdirPrivate(path string) error { return evalcore.MkdirPrivate(path) }

// writePrivateJSON creates path (which must not exist) 0600 with v as
// indented JSON.
func writePrivateJSON(path string, v any) error { return evalcore.WritePrivateJSON(path, v) }

func writePrivate(path string, data []byte, mode os.FileMode) error {
	return evalcore.WritePrivate(path, data, mode)
}

// readJSON decodes a bounded regular file, refusing symlinks and unknown
// fields.
func readJSON(path string, limit int64, v any) error { return evalcore.ReadJSON(path, limit, v) }
