// Package contexteval is the blinded evaluation engine behind `shachar context
// eval`. Prepare resolves a repository's context evals
// (.agents/context-evals/evals.json, see contextstd), snapshots the context
// files under evaluation (the evals file's targets, for example AGENTS.md or
// .agents/docs/ pages) of each arm, and writes a blinded plan: an ablation
// (the repository with its context files against the same repository without
// them) or an A/B (the candidate repository's context files against a
// baseline repository's, for example a checkout of the previous revision)
// into a 0700 plan directory with counterbalanced opaque trial IDs and ex-ante
// frozen case and rubric digests; only private/ names the arms and holds the
// context files each one carries. Run seeds every trial's work directory with
// its arm's context files and the case fixtures, executes it once through a
// pluggable evalcore.Runner and has a blinded LLM judge grade rubric cases
// from model-stripped records. Score grades the blind records offline across
// the four pillars before it joins the private mapping, then reports pass@k /
// pass^k, paired lift with a sign test, Wilson intervals, the context cost
// (always-loaded bytes, input and cache-write tokens, turns) and one mutually
// exclusive verdict, so a context edit has to prove a positive lift over what
// it costs. Calibrate compares human verdicts with the automated ones. Only
// Run calls a model, and only with explicit operator approval. The
// domain-neutral engine is internal/evalcore.
package contexteval

import (
	"fmt"

	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/evalcore"
)

// Report schemas.
const (
	PlanSchema      = "shachar.context.eval.plan/v1"
	MappingSchema   = "shachar.context.eval.mapping/v1"
	RecordSchema    = "shachar.context.eval.record/v1"
	JudgmentSchema  = "shachar.context.eval.judgment/v1"
	ScoreSchema     = "shachar.context.eval.score/v1"
	CalibrateSchema = "shachar.context.eval.calibrate/v1"
)

// Plan kinds.
const (
	// KindAblation compares the repository's context files with none.
	KindAblation = "ablation"
	// KindAB compares the context files of a candidate repository with those
	// of a baseline repository.
	KindAB = "ab"
)

// Arm names. They appear only under private/ and in Score's report.
const (
	ArmWithContext    = "with_context"
	ArmWithoutContext = "without_context"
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

// ErrRefused marks unsafe or invalid input, a tampered plan or a missing
// approval: nothing was started. The CLI maps it to exit 2. It is
// evalcore.ErrRefused, so a refusal from the shared engine matches too.
var ErrRefused = evalcore.ErrRefused

func refusef(format string, args ...any) error {
	return fmt.Errorf("context eval: %w: %s", ErrRefused, fmt.Sprintf(format, args...))
}

// Plan is plan.json: the blind half of a plan. It names no arm, model or
// thinking level, and none of the context files an arm carries.
type Plan struct {
	Schema        string            `json:"schema"`
	Repeats       int               `json:"repeats"`
	Targets       []string          `json:"targets"`
	Cases         []contextstd.Case `json:"cases"`
	CaseDigests   map[string]string `json:"case_digests"`
	RubricDigests map[string]string `json:"rubric_digests"`
	Trials        []Trial           `json:"trials"`
}

// Trial is one blind run: an opaque ID, its case and the matched pair it
// belongs to (both arms of a pair run the same case).
type Trial = evalcore.Trial

func (p *Plan) caseByID(id string) (contextstd.Case, bool) {
	for _, c := range p.Cases {
		if c.ID == id {
			return c, true
		}
	}
	return contextstd.Case{}, false
}

// Mapping is private/mapping.json: what each arm carries and which arm each
// trial ran.
type Mapping struct {
	Schema string            `json:"schema"`
	Kind   string            `json:"kind"`
	Arms   map[string]Arm    `json:"arms"`
	Trials map[string]string `json:"trials"`
}

// Arm is one side of the comparison. An arm without context (the ablation
// baseline) carries no file but shares the candidate's model and thinking
// level.
type Arm struct {
	// Context is whether the arm carries any context file.
	Context bool `json:"context"`
	// Source is the repository root the files were read from.
	Source string `json:"source,omitempty"`
	// SHA256 is the digest of the arm's file list (path and content digest of
	// each), the identity of the context under test.
	SHA256 string        `json:"sha256,omitempty"`
	Files  []ContextFile `json:"files"`
	// PromptSHA256 is the digest of private/arms/<arm>/system-prompt.md, the
	// session-start context (root AGENTS.md and harness entrypoints) a trial
	// appends to the agent's system prompt. Empty when the arm has no such
	// file. The other files are on-demand fixtures in the work directory.
	PromptSHA256 string `json:"prompt_sha256,omitempty"`
	Model        string `json:"model,omitempty"`
	Thinking     string `json:"thinking,omitempty"`
}

// ContextFile is one context file an arm carries, stored under
// private/arms/<arm>/files/<path>. A session-start entrypoint (see
// sessionStart) is loaded through the system prompt; any other file is seeded
// into every trial's work directory.
type ContextFile struct {
	// Path is the repo-relative slash path the file takes in the work
	// directory (or names the entrypoint in the system prompt).
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

// bytes is the total size of the arm's context files.
func (a Arm) bytes() int {
	n := 0
	for _, f := range a.Files {
		n += f.Bytes
	}
	return n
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

func caseDigest(c contextstd.Case) string { return evalcore.DigestJSON(c) }

// armDigest is the identity of a file list.
func armDigest(files []ContextFile) string { return evalcore.DigestJSON(files) }
