package evalcore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// Judge prompt bounds: the prompt is one argv string, and Linux caps a
// single argument at 128 KiB.
const (
	maxJudgeTrajectory = 24 << 10
	maxJudgeFinal      = 48 << 10
)

// judgeReply is the strict JSON a judge must answer with.
type judgeReply struct {
	Criteria     []CriterionGrade `json:"criteria"`
	OverallScore float64          `json:"overall_score"`
	Pass         bool             `json:"pass"`
}

// judgeReplyWire accepts the echoed rubric-criterion metadata fields
// (pillar, description, weight) that the prompt includes in RUBRIC CRITERIA
// while keeping DisallowUnknownFields strict against arbitrary keys.
type judgeReplyWire struct {
	Criteria     []judgeCriterionWire `json:"criteria"`
	OverallScore float64              `json:"overall_score"`
	Pass         bool                 `json:"pass"`
}

type judgeCriterionWire struct {
	ID          string   `json:"id"`
	Pillar      string   `json:"pillar,omitempty"`
	Description string   `json:"description,omitempty"`
	Weight      *float64 `json:"weight,omitempty"`
	Score       float64  `json:"score"`
	Pass        bool     `json:"pass"`
	Reason      string   `json:"reason"`
	FailingStep *int     `json:"failing_step"`
}

// JudgeRequest is everything the blinded judge sees of one trial: the task,
// the frozen rubric and the record's trajectory and final answer. It has no
// field for an arm, a skill or persona name, a model, a thinking level, a
// system prompt or a private path, so none of them can reach the judge.
type JudgeRequest struct {
	// Schema is the schema the returned Judgment carries.
	Schema string
	Trial  string
	// Task is the case prompt the trial ran.
	Task         string
	Rubric       Rubric
	RubricDigest string
	Trajectory   []Step
	FinalText    string
}

// BlindJudgeRequest builds the judge's view of a trial's output: only its
// trajectory and final answer travel, never its usage, skill reads, grader
// output, errors or raw events.
func BlindJudgeRequest(schema, trial, task string, rubric Rubric, digest string, out TrialOutput) JudgeRequest {
	return JudgeRequest{Schema: schema, Trial: trial, Task: task, Rubric: rubric, RubricDigest: digest,
		Trajectory: out.Trajectory, FinalText: out.FinalText}
}

// Judge grades one blind record against its frozen rubric with a separate
// runner invocation that carries no skill, catalog, system prompt, excluded
// tools or thinking level: only the judge's own model and timeout. The
// prompt holds the request alone. The score is recomputed from the criterion
// scores and weights, so the pass threshold is the frozen one, not the
// judge's opinion of it.
func Judge(ctx context.Context, r Runner, model string, timeout time.Duration, req JudgeRequest) Judgment {
	j := Judgment{Schema: req.Schema, Trial: req.Trial, RubricDigest: req.RubricDigest, Status: StatusInvalid}
	if got := RubricDigest(req.Rubric); got != req.RubricDigest {
		j.Error = "rubric does not match its frozen digest"
		return j
	}
	out, err := r.Run(ctx, TrialSpec{ID: req.Trial + "-judge", Prompt: judgePrompt(req), Model: model, Timeout: timeout})
	if err != nil {
		j.Error = err.Error()
		return j
	}
	usage := out.Usage
	j.Usage = &usage
	switch {
	case out.Status != StatusOK:
		reason := out.InvalidReason
		if reason == "" {
			reason = out.RefusalReason
		}
		j.Error = "judge run " + out.Status + ": " + reason
		return j
	}
	reply, err := parseJudgeReply(out.FinalText, req.Rubric)
	if err != nil {
		j.Error = err.Error()
		return j
	}
	var sum, weights float64
	for _, cr := range req.Rubric.Criteria {
		for _, g := range reply.Criteria {
			if g.ID == cr.ID {
				sum += cr.Weight * g.Score
			}
		}
		weights += cr.Weight
	}
	j.Status, j.Criteria = StatusOK, reply.Criteria
	j.Score = sum / weights
	j.Pass = j.Score >= req.Rubric.PassThreshold
	return j
}

func judgePrompt(req JudgeRequest) string {
	var b strings.Builder
	b.WriteString("You are a blinded evaluation judge. Grade the agent run below against every rubric criterion. ")
	b.WriteString("You do not know which variant produced it; grade only what the run shows. ")
	b.WriteString("Reply with exactly one JSON object and nothing else:\n")
	b.WriteString(`{"criteria":[{"id":"<criterion id>","score":<0..1>,"pass":<bool>,"reason":"<one sentence>","failing_step":<trajectory step number or null>}],"overall_score":<0..1>,"pass":<bool>}`)
	fmt.Fprintf(&b, "\n\nTASK:\n%s\n\nRUBRIC CRITERIA (pass threshold %g):\n%s\n\nTRAJECTORY:\n%s\n\nFINAL ANSWER:\n%s\n",
		req.Task, req.Rubric.PassThreshold, mustJSON(req.Rubric.Criteria),
		truncate(mustJSON(req.Trajectory), maxJudgeTrajectory), truncate(req.FinalText, maxJudgeFinal))
	return b.String()
}

// mustJSON renders v compactly for a prompt.
func mustJSON(v any) string {
	b, _ := json.Marshal(v) // plain structs: cannot fail
	return string(b)
}

// parseJudgeReply decodes the reply strictly (an optional ```json fence
// aside) and requires exactly one grade per rubric criterion.
func parseJudgeReply(text string, r Rubric) (judgeReply, error) {
	var wire judgeReplyWire
	text = strings.TrimSpace(text)
	if body, ok := strings.CutPrefix(text, "```json"); ok {
		text = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(body), "```"))
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return judgeReply{}, fmt.Errorf("judge reply is not the required JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return judgeReply{}, errors.New("judge reply has content after the JSON object")
	}
	reply := judgeReply{
		Criteria:     make([]CriterionGrade, 0, len(wire.Criteria)),
		OverallScore: wire.OverallScore,
		Pass:         wire.Pass,
	}
	for _, g := range wire.Criteria {
		reply.Criteria = append(reply.Criteria, CriterionGrade{
			ID:          g.ID,
			Score:       g.Score,
			Pass:        g.Pass,
			Reason:      g.Reason,
			FailingStep: g.FailingStep,
		})
	}
	want := map[string]bool{}
	for _, c := range r.Criteria {
		want[c.ID] = true
	}
	got := map[string]bool{}
	for _, g := range reply.Criteria {
		if !want[g.ID] || got[g.ID] {
			return reply, fmt.Errorf("judge graded unknown or duplicate criterion %q", g.ID)
		}
		if g.Score < 0 || g.Score > 1 || math.IsNaN(g.Score) {
			return reply, fmt.Errorf("judge score for %q is outside [0, 1]", g.ID)
		}
		got[g.ID] = true
	}
	if len(got) != len(want) {
		return reply, errors.New("judge did not grade every rubric criterion")
	}
	return reply, nil
}
