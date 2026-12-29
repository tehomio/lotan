package telemetry_test

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/telemetry"
)

func usageI(n int64) *int64 { return &n }

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Worker usage summary fields (R6)
func TestParseWorkerUsageToleratesMissingKeys(t *testing.T) {
	if _, ok := telemetry.ParseWorkerUsage(nil); ok {
		t.Error("nil data ok")
	}
	u, ok := telemetry.ParseWorkerUsage(map[string]any{})
	if !ok || !reflect.DeepEqual(u, telemetry.WorkerUsage{}) {
		t.Errorf("empty = %+v, %v", u, ok)
	}
	u, _ = telemetry.ParseWorkerUsage(map[string]any{"persona": "p", "input_tokens": 9})
	want := telemetry.WorkerUsage{Persona: "p", InputTokens: usageI(9)}
	if !reflect.DeepEqual(u, want) {
		t.Errorf("partial = %+v", u)
	}

	accept := map[string]any{"a": json.Number("12"), "b": float64(3), "c": 4, "d": int64(5)}
	wantN := map[string]int64{"a": 12, "b": 3, "c": 4, "d": 5}
	for k, v := range accept {
		u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": v})
		if u.ChatCalls == nil || *u.ChatCalls != wantN[k] {
			t.Errorf("%T(%v) = %v, want %d", v, v, u.ChatCalls, wantN[k])
		}
	}
	if u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": uint64(math.MaxInt64)}); u.ChatCalls == nil || *u.ChatCalls != math.MaxInt64 {
		t.Errorf("uint64(MaxInt64) = %v", u.ChatCalls)
	}
	for _, v := range []any{json.Number("1.5"), "7", true, -1, nil, float64(-2), []any{1}, uint64(1) << 63} {
		u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": v})
		if u.ChatCalls != nil {
			t.Errorf("%T(%v) accepted as %d", v, v, *u.ChatCalls)
		}
	}

	for _, v := range []any{float32(3), uint8(1), int8(1), json.Number("3.0"), json.Number("1e3"), uint16(2), int16(2), int32(2), uint32(2), uint64(4)} {
		u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": v})
		if u.ChatCalls == nil {
			t.Errorf("%T(%v) rejected", v, v)
		}
	}
	if u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": json.Number("1e3")}); u.ChatCalls == nil || *u.ChatCalls != 1000 {
		t.Errorf("1e3 = %v", u.ChatCalls)
	}
	for _, v := range []any{float64(9.3e18), float64(1 << 63), math.NaN(), math.Inf(1), math.Inf(-1),
		json.Number("-5"), json.Number("-5.0"), json.Number("9.3e18"), json.Number("NaN"), float32(-1), float32(1.5), int8(-1), json.Number("abc")} {
		u, _ := telemetry.ParseWorkerUsage(map[string]any{"chat_calls": v})
		if u.ChatCalls != nil {
			t.Errorf("%T(%v) accepted as %d", v, v, *u.ChatCalls)
		}
	}

	longSpawn := strings.Repeat("s", 500)
	if u, _ := telemetry.ParseWorkerUsage(map[string]any{"spawn": longSpawn}); u.Spawn != longSpawn {
		t.Errorf("spawn of %d bytes not kept unbounded: %d", len(longSpawn), len(u.Spawn))
	}
	if u, _ := telemetry.ParseWorkerUsage(map[string]any{"spawn": strings.Repeat("s", 129)}); len(u.Spawn) != 129 {
		t.Errorf("129-byte spawn len = %d", len(u.Spawn))
	}

	full := map[string]any{
		"persona": "p", "provider": "pr", "request_model": "rm", "response_model": "rs",
		"effort": "high", "harness_name": "h", "harness_version": "1", "spawn": "s1",
		"input_tokens": 1, "output_tokens": 2, "cache_read_tokens": 3, "cache_write_tokens": 4,
		"reasoning_tokens": 5, "total_input_tokens": 6, "total_output_tokens": 7,
		"chat_calls": 8, "tool_calls": 9, "subagent_calls": 10,
		"subagents": []any{map[string]any{"workflow": "w", "step": "s", "round": 2, "arm": "a", "persona": "q", "count": 3}},
	}
	u, _ = telemetry.ParseWorkerUsage(full)
	want = telemetry.WorkerUsage{
		Persona: "p", Provider: "pr", RequestModel: "rm", ResponseModel: "rs", Effort: "high",
		InputTokens: usageI(1), OutputTokens: usageI(2), CacheReadTokens: usageI(3), CacheWriteTokens: usageI(4),
		ReasoningTokens: usageI(5), TotalInputTokens: usageI(6), TotalOutputTokens: usageI(7),
		ChatCalls: usageI(8), ToolCalls: usageI(9), SubagentCalls: usageI(10),
		Subagents:   []telemetry.SubagentUsage{{Workflow: "w", Step: "s", Round: usageI(2), Arm: "a", Persona: "q", Count: usageI(3)}},
		HarnessName: "h", HarnessVersion: "1", Spawn: "s1",
	}
	if !reflect.DeepEqual(u, want) {
		t.Errorf("full = %+v", u)
	}

	u, _ = telemetry.ParseWorkerUsage(map[string]any{"subagents": []any{"x", 3, nil, map[string]any{"step": "s"}}})
	if len(u.Subagents) != 1 || u.Subagents[0].Step != "s" {
		t.Errorf("mixed subagents = %+v", u.Subagents)
	}
	u, _ = telemetry.ParseWorkerUsage(map[string]any{"subagents": "nope"})
	if u.Subagents != nil {
		t.Errorf("non-list subagents = %+v", u.Subagents)
	}
}
