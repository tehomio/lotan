package evalcore

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// EvaluatePillars runs the outcome, process, style and efficiency
// assertions of e against one valid trial output, plus the judge's verdict
// when the case has a rubric (j nil when it has none). Process failures are
// attributed to the trajectory step where they happened; a failed judgment
// to the earliest failing step the judge named.
func EvaluatePillars(e Expect, out *TrialOutput, j *Judgment) []Failure {
	f := []Failure{}
	add := func(pillar, check string, step int, format string, args ...any) {
		f = append(f, Failure{Pillar: pillar, Check: check, Step: step, Detail: fmt.Sprintf(format, args...)})
	}
	text, lower := out.FinalText, strings.ToLower(out.FinalText)
	if o := e.Outcome; o != nil {
		for _, s := range o.Contains {
			if !strings.Contains(lower, strings.ToLower(s)) {
				add(PillarOutcome, "contains", 0, "final answer lacks %q", s)
			}
		}
		for _, s := range o.NotContains {
			if strings.Contains(lower, strings.ToLower(s)) {
				add(PillarOutcome, "not_contains", 0, "final answer contains %q", s)
			}
		}
		for _, re := range o.Regex {
			if rx, err := regexp.Compile(re); err != nil || !rx.MatchString(text) {
				add(PillarOutcome, "regex", 0, "final answer does not match %q", re)
			}
		}
		for _, g := range o.CodeGraders {
			if !graderPassed(out.Graders, g.ID) {
				add(PillarOutcome, "code_grader", 0, "code grader %s failed", g.ID)
			}
		}
	}
	if j != nil && !j.Pass {
		step := 0
		for _, g := range j.Criteria {
			if !g.Pass && g.FailingStep != nil && *g.FailingStep > 0 && (step == 0 || *g.FailingStep < step) {
				step = *g.FailingStep
			}
		}
		add(PillarOutcome, "rubric", step, "judge score %.2f is below the rubric threshold", j.Score)
	}
	if p := e.Process; p != nil {
		f = append(f, checkProcess(p, out)...)
	}
	if s := e.Style; s != nil {
		for _, w := range s.NotContains {
			if strings.Contains(lower, strings.ToLower(w)) {
				add(PillarStyle, "not_contains", 0, "final answer contains %q", w)
			}
		}
		if s.MaxOutputChars != nil && utf8.RuneCountInString(text) > *s.MaxOutputChars {
			add(PillarStyle, "max_output_chars", 0, "final answer is over %d characters", *s.MaxOutputChars)
		}
	}
	if ef := e.Efficiency; ef != nil {
		if ef.MaxWallMS != nil && out.WallMS > *ef.MaxWallMS {
			add(PillarEfficiency, "max_wall_ms", 0, "took %d ms (limit %d)", out.WallMS, *ef.MaxWallMS)
		}
		if ef.MaxTokens != nil && out.Usage.TotalTokens > *ef.MaxTokens {
			add(PillarEfficiency, "max_tokens", 0, "used %d tokens (limit %d)", out.Usage.TotalTokens, *ef.MaxTokens)
		}
		if m := ef.MinCacheHitRatio; m != nil && (out.Usage.CacheHitRatio == nil || *out.Usage.CacheHitRatio < *m) {
			add(PillarEfficiency, "min_cache_hit_ratio", 0, "cache hit ratio below %.2f", *m)
		}
	}
	return f
}

func graderPassed(results []GraderResult, id string) bool {
	for _, g := range results {
		if g.ID == id {
			return g.Passed
		}
	}
	return false
}

// checkProcess runs the critical-step trajectory assertions (skill_read is
// the caller's: it depends on the arm), attributing each failure to the step
// where it happened.
func checkProcess(p *Process, out *TrialOutput) []Failure {
	var f []Failure
	steps := out.Trajectory
	for _, tool := range p.ToolCalled {
		if indexTool(steps, tool, 0) < 0 {
			f = append(f, Failure{PillarProcess, "tool_called", 0, fmt.Sprintf("%s was never called", tool)})
		}
	}
	for _, tool := range p.ToolNotCalled {
		if i := indexTool(steps, tool, 0); i >= 0 {
			f = append(f, Failure{PillarProcess, "tool_not_called", steps[i].Step, fmt.Sprintf("%s was called", tool)})
		}
	}
	if len(p.ToolSequence) > 0 {
		at, last := 0, 0
		for _, tool := range p.ToolSequence {
			i := indexTool(steps, tool, at)
			if i < 0 {
				step := min(last+1, len(steps))
				f = append(f, Failure{PillarProcess, "tool_sequence", step,
					fmt.Sprintf("expected %s after step %d", tool, last)})
				break
			}
			at, last = i+1, steps[i].Step
		}
	}
	if p.MaxTurns != nil && out.Turns > *p.MaxTurns {
		step := 0
		for _, s := range steps {
			if s.Turn > *p.MaxTurns {
				step = s.Step
				break
			}
		}
		f = append(f, Failure{PillarProcess, "max_turns", step, fmt.Sprintf("%d turns (limit %d)", out.Turns, *p.MaxTurns)})
	}
	if p.MaxToolErrors != nil {
		n := 0
		for _, s := range steps {
			if s.IsError {
				if n++; n > *p.MaxToolErrors {
					f = append(f, Failure{PillarProcess, "max_tool_errors", s.Step,
						fmt.Sprintf("tool error %d exceeds the limit %d: %s", n, *p.MaxToolErrors, s.ErrorText)})
					break
				}
			}
		}
	}
	return f
}

func indexTool(steps []Step, tool string, from int) int {
	for i := from; i < len(steps); i++ {
		if steps[i].Tool == tool {
			return i
		}
	}
	return -1
}

// PillarPass reports whether failures leave the task-comparable quality
// pillars (outcome, process, style) and the efficiency pillar passing. A
// failure of any other pillar affects neither.
func PillarPass(failures []Failure) (quality, efficiency bool) {
	quality, efficiency = true, true
	for _, f := range failures {
		switch f.Pillar {
		case PillarOutcome, PillarProcess, PillarStyle:
			quality = false
		case PillarEfficiency:
			efficiency = false
		}
	}
	return quality, efficiency
}

// FirstFailingStep returns the failure attributed to the earliest trajectory
// step, else the first failure (a whole-run failure), nil when none failed.
func FirstFailingStep(failures []Failure) *Failure {
	if len(failures) == 0 {
		return nil
	}
	first := failures[0]
	for _, f := range failures {
		if f.Step > 0 && (first.Step == 0 || f.Step < first.Step) {
			first = f
		}
	}
	return &first
}
