// Package evalcore is the domain-neutral engine shared by the blinded
// evaluations of skills (skilleval) and personas: the case expectation and
// rubric types with their canonical digests, a pluggable trial Runner and
// its stock-Pi implementation (isolated scratch directory, masked secrets,
// process-group teardown and an opt-in Linux child subreaper), the Pi JSONL
// trajectory and KV-cache parser, code graders, a blinded LLM judge, blind
// plan scaffolding (0700 files, counterbalanced opaque trial IDs), the
// four-pillar checks with first-failing-step attribution, the mutually
// exclusive verdict precedence, pass@k / pass^k / sign-test / Wilson
// statistics and offline human calibration. It knows nothing of what an arm
// carries beyond the TrialSpec a caller builds.
package evalcore

import (
	"errors"
	"fmt"
	"strings"
)

// Trial statuses. Anything other than StatusOK is not graded and never retried.
const (
	StatusOK              = "ok"
	StatusInvalid         = "invalid"
	StatusTimeout         = "timeout"
	StatusProviderRefused = "provider-refused"
	// StatusMissing is a planned trial with no record.
	StatusMissing = "missing"
)

// Verdicts, in precedence order.
const (
	VerdictRunMore = "run-more"
	VerdictReject  = "reject"
	VerdictRevise  = "revise"
	VerdictKeep    = "keep"
)

// Pillars a check or rubric criterion grades.
const (
	PillarOutcome    = "outcome"
	PillarProcess    = "process"
	PillarStyle      = "style"
	PillarEfficiency = "efficiency"
)

// Pillars lists the pillars a rubric criterion may name.
var Pillars = []string{PillarOutcome, PillarProcess, PillarStyle, PillarEfficiency}

// ErrRefused marks unsafe or invalid input, a tampered plan or a missing
// approval: nothing was started. Callers map it to exit 2.
var ErrRefused = errors.New("refused")

// refusal is an ErrRefused whose text is only its message, so a caller can
// wrap it in its own "<scope>: refused: ..." prefix.
type refusal struct{ msg string }

func (r refusal) Error() string        { return r.msg }
func (r refusal) Is(target error) bool { return target == ErrRefused }

// Refusef returns an error matching ErrRefused whose text is the formatted
// message alone.
func Refusef(format string, args ...any) error {
	return refusal{fmt.Sprintf(format, args...)}
}

// Expect groups the assertions of a case by pillar.
type Expect struct {
	Outcome    *Outcome    `json:"outcome,omitempty"`
	Process    *Process    `json:"process,omitempty"`
	Style      *Style      `json:"style,omitempty"`
	Efficiency *Efficiency `json:"efficiency,omitempty"`
	Rubric     *Rubric     `json:"rubric,omitempty"`
}

// Outcome asserts on the final answer and the work product.
type Outcome struct {
	Contains    []string     `json:"contains,omitempty"`
	NotContains []string     `json:"not_contains,omitempty"`
	Regex       []string     `json:"regex,omitempty"`
	CodeGraders []CodeGrader `json:"code_graders,omitempty"`
}

// CodeGrader is a command run in the trial's work directory.
type CodeGrader struct {
	ID       string   `json:"id"`
	Command  []string `json:"command"`
	TimeoutS int      `json:"timeout_s"`
}

// GraderPaths returns the command arguments that name package files: the
// relative arguments that contain a path separator. A bare word (a program
// name or an option value) and an absolute path (a system program) are not
// package files.
func (g CodeGrader) GraderPaths() []string {
	var out []string
	for _, a := range g.Command {
		if strings.HasPrefix(a, "-") || strings.HasPrefix(a, "/") || !strings.Contains(a, "/") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Process asserts on the trajectory.
type Process struct {
	SkillRead     *bool    `json:"skill_read,omitempty"`
	ToolCalled    []string `json:"tool_called,omitempty"`
	ToolNotCalled []string `json:"tool_not_called,omitempty"`
	ToolSequence  []string `json:"tool_sequence,omitempty"`
	MaxTurns      *int     `json:"max_turns,omitempty"`
	MaxToolErrors *int     `json:"max_tool_errors,omitempty"`
}

// Style asserts on the shape of the answer.
type Style struct {
	NotContains    []string `json:"not_contains,omitempty"`
	MaxOutputChars *int     `json:"max_output_chars,omitempty"`
}

// Efficiency bounds the cost of a run.
type Efficiency struct {
	MaxWallMS        *int64   `json:"max_wall_ms,omitempty"`
	MaxTokens        *int64   `json:"max_tokens,omitempty"`
	MinCacheHitRatio *float64 `json:"min_cache_hit_ratio,omitempty"`
}

// Rubric is the criteria a judge grades a run against.
type Rubric struct {
	Criteria      []Criterion `json:"criteria"`
	PassThreshold float64     `json:"pass_threshold"`
}

// Criterion is one rubric line.
type Criterion struct {
	ID          string  `json:"id"`
	Pillar      string  `json:"pillar"`
	Description string  `json:"description"`
	Weight      float64 `json:"weight"`
}

// Trial is one blind run: an opaque ID, its case and the matched pair it
// belongs to (both arms of a pair run the same case).
type Trial struct {
	ID   string `json:"id"`
	Case string `json:"case"`
	Pair int    `json:"pair"`
}

// Usage is the summed provider usage of a run's assistant messages.
type Usage struct {
	Input         int64    `json:"input"`
	Output        int64    `json:"output"`
	CacheRead     int64    `json:"cache_read"`
	CacheWrite    int64    `json:"cache_write"`
	TotalTokens   int64    `json:"total_tokens"`
	CacheHitRatio *float64 `json:"cache_hit_ratio,omitempty"`
	// CostUSD is the provider-reported dollar cost Pi attaches to each
	// assistant message (usage.cost.total, else the sum of its parts),
	// summed; zero when Pi reports none.
	CostUSD float64 `json:"cost_usd,omitempty"`
	// Provider and Model are the last assistant message's provider and
	// model as Pi reports them, so a run can be priced when no --model was
	// given.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// Step is one tool call of a trajectory, numbered from 1.
type Step struct {
	Step        int    `json:"step"`
	Turn        int    `json:"turn"`
	Tool        string `json:"tool"`
	ArgsSummary string `json:"args_summary"`
	IsError     bool   `json:"is_error"`
	ErrorText   string `json:"error_text,omitempty"`
}

// GraderResult is the outcome of one code grader.
type GraderResult struct {
	ID       string `json:"id"`
	Passed   bool   `json:"passed"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Output   string `json:"output,omitempty"`
}

// TrialOutput is what a Runner observed for one trial. Every string in it is
// already masked of the runner's secrets.
type TrialOutput struct {
	Status         string         `json:"status"`
	InvalidReason  string         `json:"invalid_reason,omitempty"`
	RefusalReason  string         `json:"refusal_reason,omitempty"`
	ExitCode       *int           `json:"exit_code"`
	FinalText      string         `json:"final_text"`
	WallMS         int64          `json:"wall_ms"`
	Turns          int            `json:"turns"`
	StopReason     string         `json:"stop_reason,omitempty"`
	RawStopReason  string         `json:"raw_stop_reason,omitempty"`
	Settled        bool           `json:"settled"`
	SkillRead      bool           `json:"skill_read"`
	SkillFilesRead []string       `json:"skill_files_read"`
	Usage          Usage          `json:"usage"`
	Trajectory     []Step         `json:"trajectory"`
	Graders        []GraderResult `json:"graders,omitempty"`
	Error          string         `json:"error,omitempty"`
	// Events is the raw masked JSONL event stream, stored beside the record.
	Events []byte `json:"-"`
}

// Judgment is the blinded judge's grade of one record against the rubric
// frozen at prepare time.
type Judgment struct {
	Schema       string           `json:"schema"`
	Trial        string           `json:"trial"`
	RubricDigest string           `json:"rubric_digest"`
	Status       string           `json:"status"`
	Error        string           `json:"error,omitempty"`
	Criteria     []CriterionGrade `json:"criteria,omitempty"`
	Score        float64          `json:"score"`
	Pass         bool             `json:"pass"`
	// Usage is the judge run's own provider usage, so its spend counts
	// against a run's cost cap; nil when the judge never ran.
	Usage *Usage `json:"usage,omitempty"`
}

// CriterionGrade is the judge's grade of one rubric criterion.
type CriterionGrade struct {
	ID          string  `json:"id"`
	Score       float64 `json:"score"`
	Pass        bool    `json:"pass"`
	Reason      string  `json:"reason"`
	FailingStep *int    `json:"failing_step"`
}

// Failure is one failed check. Step is the 1-based trajectory step it is
// attributed to; 0 means the final answer or the run as a whole.
type Failure struct {
	Pillar string `json:"pillar"`
	Check  string `json:"check"`
	Step   int    `json:"step"`
	Detail string `json:"detail"`
}
