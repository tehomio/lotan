package runrecord

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// usageFixture is the usage-format fixture the Lotan adapter publishes
// (contract worker-usage-fields), read in place and never copied.
const usageFixture = "../../.shachar/harness/lotan/test/testdata/worker-usage.json"

// spawned is a run.spawned with the given token and persona binding.
func spawned(sec int, token, persona, model string) events.Event {
	return ev(sec, events.RunSpawned, map[string]any{
		"spawn": token, "persona": persona, "provider": "anthropic", "model": model, "effort": "high", "tier": "capable",
	})
}

// usage is a worker.usage carrying data, stamped with token.
func usage(sec int, token string, data map[string]any) events.Event {
	data["spawn"] = token
	return ev(sec, workerUsageEvent, data)
}

// findRow returns the token row with the given persona, step and subagent
// flag.
func findRow(t *testing.T, rows []TokenRow, persona, workflow, step string, subagent bool) TokenRow {
	t.Helper()
	for _, r := range rows {
		if r.Persona == persona && r.Workflow == workflow && r.Step == step && r.Subagent == subagent {
			return r
		}
	}
	t.Fatalf("no token row for %s %s.%s subagent=%v in %+v", persona, workflow, step, subagent, rows)
	return TokenRow{}
}

func wantTokens(t *testing.T, r TokenRow, want [5]*int64, complete bool) {
	t.Helper()
	got := [5]*int64{r.Input, r.Output, r.CacheRead, r.CacheWrite, r.Reasoning}
	for i := range got {
		if (got[i] == nil) != (want[i] == nil) || got[i] != nil && *got[i] != *want[i] {
			t.Errorf("%s %s.%s field %s = %v, want %v", r.Persona, r.Workflow, r.Step, tokenFields[i], deref(got[i]), deref(want[i]))
		}
	}
	if r.Complete != complete {
		t.Errorf("%s %s.%s complete = %v, want %v", r.Persona, r.Workflow, r.Step, r.Complete, complete)
	}
}

func n(v int64) *int64 { return &v }

func TestFoldJoinsPublishedUsageFixture(t *testing.T) {
	data := readObject(t, usageFixture)
	r := Fold(journal(
		ev(0, events.RunClaimed, nil),
		spawned(1, "s1", "senior-engineer", "claude-x"),
		usage(50, "s1", data),
		ev(60, events.RunArchived, nil),
	), Inputs{})

	impl := findRow(t, r.Tokens, "senior-engineer", "build", "implement", false)
	if impl.Provider != "anthropic" || impl.Model != "claude-x" || impl.Effort != "high" || impl.Tier != "capable" {
		t.Errorf("own row identity %+v: want the spawn's", impl)
	}
	wantTokens(t, impl, [5]*int64{n(300), n(30), n(120), n(90), n(11)}, true)
	wantTokens(t, findRow(t, r.Tokens, "senior-engineer", "build", "verify", false),
		[5]*int64{n(50), n(5), n(10), n(0), nil}, false)

	reviewer := findRow(t, r.Tokens, "reviewer", "build", "implement", true)
	if reviewer.Provider != "openai" || reviewer.Model != "openai/gpt-x" || reviewer.Tier != "" {
		t.Errorf("subagent identity %+v: want the entry's, with no tier", reviewer)
	}
	wantTokens(t, reviewer, [5]*int64{n(11), n(7), n(3), n(2), nil}, false)
	wantTokens(t, findRow(t, r.Tokens, "worker", "build", "implement", true), [5]*int64{n(40), n(4), n(6), n(5), n(4)}, true)
	wantTokens(t, findRow(t, r.Tokens, "other", "build", "other", true), [5]*int64{n(3), n(3), n(0), n(0), nil}, false)
	if len(r.Tokens) != 6 {
		t.Errorf("%d token rows, want 2 own steps and 4 subagent entries: %+v", len(r.Tokens), r.Tokens)
	}

	wantCount(t, CountSubagentSpawns, r.Counts.SubagentSpawns, 5)
	if h := r.Fingerprint.Harness; h == nil || *h != (Harness{Name: "pi", Version: "1.7.0"}) {
		t.Errorf("harness = %v, want the usage's", deref(h))
	}
	wantNoGaps(t, r, GapTokensSpawn, GapTokensSteps, GapTokensSubagents, GapCountSubagentSpawns, GapFingerprintHarness)
}

func TestUsageJoinsBySpawnTokenNotLatestSpawn(t *testing.T) {
	own := func(in int64) map[string]any {
		return map[string]any{"steps": []any{map[string]any{
			"workflow": "build", "step": "implement", "input_tokens": in, "output_tokens": int64(1),
			"cache_read_tokens": int64(0), "cache_write_tokens": int64(0), "reasoning_tokens": int64(0), "complete": true,
		}}}
	}
	r := Fold(journal(
		ev(0, events.RunClaimed, nil),
		spawned(1, "s1", "architect", "m1"),
		spawned(2, "s2", "engineer", "m2"),
		usage(3, "s1", own(10)),
		usage(4, "s2", own(20)),
		usage(5, "s9", own(30)),
		ev(6, events.RunArchived, nil),
	), Inputs{})
	wantTokens(t, findRow(t, r.Tokens, "architect", "build", "implement", false), [5]*int64{n(10), n(1), n(0), n(0), n(0)}, true)
	wantTokens(t, findRow(t, r.Tokens, "engineer", "build", "implement", false), [5]*int64{n(20), n(1), n(0), n(0), n(0)}, true)
	if row := findRow(t, r.Tokens, "", "build", "implement", false); row.Model != "" {
		t.Errorf("unmatched usage row %+v: want an empty identity", row)
	}
	wantGaps(t, r, GapTokensSpawn)
}

func TestGroupedRowIsCompleteOnlyWhenEveryMemberIs(t *testing.T) {
	step := func(complete bool, reasoning any) map[string]any {
		entry := map[string]any{
			"workflow": "build", "step": "verify", "input_tokens": int64(5), "output_tokens": int64(1),
			"cache_read_tokens": int64(2), "cache_write_tokens": int64(0), "complete": complete,
		}
		if reasoning != nil {
			entry["reasoning_tokens"] = reasoning
		}
		return map[string]any{"steps": []any{entry}}
	}
	r := Fold(journal(
		ev(0, events.RunClaimed, nil),
		spawned(1, "s1", "engineer", "m"),
		usage(2, "s1", step(true, int64(3))),
		usage(3, "s1", step(false, nil)),
		ev(4, events.RunArchived, nil),
	), Inputs{})
	wantTokens(t, findRow(t, r.Tokens, "engineer", "build", "verify", false), [5]*int64{n(10), n(2), n(4), n(0), n(3)}, false)
}

func TestSpawnWithoutUsageNullsSubagentSpawns(t *testing.T) {
	r := Fold(journal(
		ev(0, events.RunClaimed, nil),
		spawned(1, "s1", "engineer", "m"),
		usage(2, "s1", map[string]any{"subagents": []any{map[string]any{"persona": "scout", "count": int64(2)}}}),
		ev(3, events.RunRevived, map[string]any{"spawn": "s2"}),
		ev(4, events.RunArchived, nil),
	), Inputs{})
	if r.Counts.SubagentSpawns != nil {
		t.Errorf("subagent_spawns = %d with a revive that reported no usage", *r.Counts.SubagentSpawns)
	}
	wantGaps(t, r, GapCountSubagentSpawns, GapTokensSteps, GapTokensSubagents)
}
