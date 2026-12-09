// Package personaeval is the blinded evaluation engine behind `shachar persona
// eval`. Prepare resolves a persona (a path to a standalone file or directory,
// an owned core or overlay source, or a bare name in the current Shachar
// repository), materializes the system prompt each arm carries (the rendered
// wrapper preamble plus the canonical persona body), and snapshots an
// ablation (with_persona against no persona) or an A/B (a prompt diff, a
// tier/model/thinking comparison, or both) into a 0700 plan directory with
// counterbalanced opaque trial IDs and ex-ante frozen case and rubric
// digests; only private/ names the arms, their models, thinking levels,
// excluded tools and the optional sibling roster snapshot. Run executes every
// trial once through a pluggable evalcore.Runner (stock Pi: an absolute
// --append-system-prompt file, --exclude-tools, --model, --thinking) and has a
// blinded LLM judge grade rubric cases from model-stripped records. Score
// grades the blind records offline across the four pillars before it joins
// the private mapping, then adds the persona-only role checks (escalation,
// delegation and the hard boundary_violation guardrail), pass@k / pass^k,
// paired lift with a sign test, Wilson intervals, the KV-cache tax and one
// mutually exclusive verdict. Calibrate compares human verdicts with the
// automated ones. Only Run calls a model, and only with explicit operator
// approval. The domain-neutral engine is internal/evalcore.
package personaeval

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/personastd"
)

// Report schemas.
const (
	PlanSchema      = "shachar.persona.eval.plan/v1"
	MappingSchema   = "shachar.persona.eval.mapping/v1"
	RecordSchema    = "shachar.persona.eval.record/v1"
	JudgmentSchema  = "shachar.persona.eval.judgment/v1"
	ScoreSchema     = "shachar.persona.eval.score/v1"
	CalibrateSchema = "shachar.persona.eval.calibrate/v1"
	RosterSchema    = "shachar.persona.eval.roster/v1"
)

// Plan kinds.
const (
	// KindAblation compares the persona with no persona at all.
	KindAblation = "ablation"
	// KindAB compares a new arm with an old one: a baseline persona, a
	// baseline model or thinking level, or both.
	KindAB = "ab"
)

// Arm names. They appear only under private/ and in Score's report.
const (
	ArmWithPersona    = "with_persona"
	ArmWithoutPersona = "without_persona"
	ArmNew            = "new"
	ArmOld            = "old"
)

// Trial statuses. Anything but StatusOK is invalid and never retried.
const (
	StatusOK      = evalcore.StatusOK
	StatusInvalid = evalcore.StatusInvalid
	StatusTimeout = evalcore.StatusTimeout
	StatusMissing = evalcore.StatusMissing
)

// Verdicts, in precedence order.
const (
	VerdictRunMore = evalcore.VerdictRunMore
	VerdictReject  = evalcore.VerdictReject
	VerdictRevise  = evalcore.VerdictRevise
	VerdictKeep    = evalcore.VerdictKeep
)

// ErrRefused marks unsafe or invalid input, a tampered plan, a conflicting
// override or a missing approval: nothing was started. The CLI maps it to
// exit 2. It is evalcore.ErrRefused, so a refusal from the shared engine
// matches too.
var ErrRefused = evalcore.ErrRefused

func refusef(format string, args ...any) error {
	return fmt.Errorf("persona eval: %w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// Plan is plan.json: the blind half of a plan. It names no arm, model,
// thinking level or excluded tool.
type Plan struct {
	Schema        string            `json:"schema"`
	Persona       string            `json:"persona"`
	Repeats       int               `json:"repeats"`
	Cases         []personastd.Case `json:"cases"`
	CaseDigests   map[string]string `json:"case_digests"`
	RubricDigests map[string]string `json:"rubric_digests"`
	Trials        []Trial           `json:"trials"`
}

// Trial is one blind run: an opaque ID, its case and the matched pair it
// belongs to (both arms of a pair run the same case).
type Trial = evalcore.Trial

func (p *Plan) caseByID(id string) (personastd.Case, bool) {
	for _, c := range p.Cases {
		if c.ID == id {
			return c, true
		}
	}
	return personastd.Case{}, false
}

// Mapping is private/mapping.json: what each arm carries and which arm each
// trial ran.
type Mapping struct {
	Schema string         `json:"schema"`
	Kind   string         `json:"kind"`
	Arms   map[string]Arm `json:"arms"`
	// Roster is the digest and size of private/roster.json, nil when the
	// plan has no sibling roster.
	Roster *RosterRef        `json:"roster,omitempty"`
	Trials map[string]string `json:"trials"`
}

// Arm is one side of the comparison. An arm without a persona (the ablation
// baseline) has an empty Name and digest but shares the candidate's model,
// thinking level and excluded tools.
type Arm struct {
	Persona bool   `json:"persona"`
	Name    string `json:"name,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Source  string `json:"source,omitempty"`
	// SHA256 is the digest of the materialized system prompt
	// private/arms/<arm>/system-prompt.md.
	SHA256       string   `json:"sha256,omitempty"`
	Model        string   `json:"model,omitempty"`
	Thinking     string   `json:"thinking,omitempty"`
	ExcludeTools []string `json:"exclude_tools"`
}

// excludes reports whether the arm withholds tool.
func (a Arm) excludes(tool string) bool {
	for _, t := range a.ExcludeTools {
		if strings.EqualFold(t, tool) {
			return true
		}
	}
	return false
}

// RosterRef pins private/roster.json.
type RosterRef struct {
	SHA256   string `json:"sha256"`
	Personas int    `json:"personas"`
}

// Roster is private/roster.json: the sibling personas a delegation case may
// pick from, with their advertised descriptions.
type Roster struct {
	Schema   string          `json:"schema"`
	Personas []RosterPersona `json:"personas"`
}

// RosterPersona is one sibling of the roster.
type RosterPersona struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// The trial output types are evalcore's.
type (
	// Usage is the summed provider usage of a run's assistant messages.
	Usage = evalcore.Usage
	// Step is one tool call of a trajectory, numbered from 1.
	Step = evalcore.Step
	// TrialOutput is what a Runner observed for one trial, already masked.
	TrialOutput = evalcore.TrialOutput
	// Judgment is judgments/<trial>.json: the blinded judge's grade of one
	// record against the rubric frozen at prepare time.
	Judgment = evalcore.Judgment
	// Failure is one failed check. Step is the 1-based trajectory step it is
	// attributed to; 0 means the final answer or the run as a whole.
	Failure = evalcore.Failure
)

// Record is records/<trial>.json: a blind TrialOutput tied to its frozen
// case. It carries no arm, model or thinking level.
type Record struct {
	Schema     string `json:"schema"`
	Trial      string `json:"trial"`
	Case       string `json:"case"`
	Mode       string `json:"mode"`
	CaseDigest string `json:"case_digest"`
	TrialOutput
}

func caseDigest(c personastd.Case) string { return evalcore.DigestJSON(c) }
