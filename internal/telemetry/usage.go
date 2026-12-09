package telemetry

import (
	"encoding/json"
	"math"
)

// WorkerUsageEvent is the journal event name carrying per-worker token usage.
// It is a Go-only journal event; it is not added to internal/events'
// vocabulary.
//
// Its data is the agent's usage file verbatim (internal/worker folds it without
// reshaping, summing, defaulting or filtering) plus the wrapper's own "spawn"
// token. Beside the per-persona totals it carries these optional fields, each
// absent (never zero-filled) when the harness did not report it:
//   - harness: {name, version}, the agent harness that wrote the file.
//   - steps: rows {workflow, step, round, arm, input_tokens, output_tokens,
//     cache_read_tokens, cache_write_tokens, reasoning_tokens, complete}.
//   - subagents[]: beside workflow, step, round, arm, persona and count, the
//     fields provider, model, effort, the five token fields and complete.
//
// A usage file without them yields the event it always did.
const WorkerUsageEvent = "worker.usage"

// usageMaxString bounds every free-form string copied out of a usage event.
const usageMaxString = 128

// SubagentUsage is one subagent entry of a worker.usage event.
type SubagentUsage struct {
	Workflow, Step string
	Round          *int64
	Arm, Persona   string
	Count          *int64
}

// WorkerUsage is the typed view of a worker.usage event's data. Missing keys
// leave zero values ("" or nil).
type WorkerUsage struct {
	Persona, Provider, RequestModel, ResponseModel, Effort string

	InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens,
	ReasoningTokens, TotalInputTokens, TotalOutputTokens,
	ChatCalls, ToolCalls, SubagentCalls *int64

	Subagents []SubagentUsage

	HarnessName, HarnessVersion, Spawn string
}

// ParseWorkerUsage derives a WorkerUsage from journal event data. ok is
// data != nil. Strings are kept only when they are Go strings of at most 128
// bytes (spawn is kept unbounded); counts must be non-negative integers.
func ParseWorkerUsage(data map[string]any) (WorkerUsage, bool) {
	if data == nil {
		return WorkerUsage{}, false
	}
	u := WorkerUsage{
		Persona:           usageString(data["persona"]),
		Provider:          usageString(data["provider"]),
		RequestModel:      usageString(data["request_model"]),
		ResponseModel:     usageString(data["response_model"]),
		Effort:            usageString(data["effort"]),
		HarnessName:       usageString(data["harness_name"]),
		HarnessVersion:    usageString(data["harness_version"]),
		InputTokens:       usageCount(data["input_tokens"]),
		OutputTokens:      usageCount(data["output_tokens"]),
		CacheReadTokens:   usageCount(data["cache_read_tokens"]),
		CacheWriteTokens:  usageCount(data["cache_write_tokens"]),
		ReasoningTokens:   usageCount(data["reasoning_tokens"]),
		TotalInputTokens:  usageCount(data["total_input_tokens"]),
		TotalOutputTokens: usageCount(data["total_output_tokens"]),
		ChatCalls:         usageCount(data["chat_calls"]),
		ToolCalls:         usageCount(data["tool_calls"]),
		SubagentCalls:     usageCount(data["subagent_calls"]),
	}
	if s, ok := data["spawn"].(string); ok {
		u.Spawn = s
	}
	if list, ok := data["subagents"].([]any); ok {
		for _, el := range list {
			m, ok := el.(map[string]any)
			if !ok {
				continue
			}
			u.Subagents = append(u.Subagents, SubagentUsage{
				Workflow: usageString(m["workflow"]),
				Step:     usageString(m["step"]),
				Round:    usageCount(m["round"]),
				Arm:      usageString(m["arm"]),
				Persona:  usageString(m["persona"]),
				Count:    usageCount(m["count"]),
			})
		}
	}
	return u, true
}

func usageString(v any) string {
	if s, ok := v.(string); ok && len(s) <= usageMaxString {
		return s
	}
	return ""
}

// usageFloat accepts a finite integral float within int64 range.
func usageFloat(f float64) *int64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) ||
		f < 0 || f >= 9223372036854775808.0 {
		return nil
	}
	n := int64(f)
	return &n
}

func usageNonNeg(n int64) *int64 {
	if n < 0 {
		return nil
	}
	return &n
}

func usageCount(v any) *int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return usageNonNeg(n)
		}
		if f, err := x.Float64(); err == nil {
			return usageFloat(f)
		}
	case float64:
		return usageFloat(x)
	case float32:
		return usageFloat(float64(x))
	case int:
		return usageNonNeg(int64(x))
	case int8:
		return usageNonNeg(int64(x))
	case int16:
		return usageNonNeg(int64(x))
	case int32:
		return usageNonNeg(int64(x))
	case int64:
		return usageNonNeg(x)
	case uint8:
		return usageNonNeg(int64(x))
	case uint16:
		return usageNonNeg(int64(x))
	case uint32:
		return usageNonNeg(int64(x))
	case uint64:
		if x <= math.MaxInt64 {
			return usageNonNeg(int64(x))
		}
	}
	return nil
}
