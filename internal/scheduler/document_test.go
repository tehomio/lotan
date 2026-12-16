package scheduler

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func fullDocumentReport() *TickReport {
	row := []map[string]any{{"run": "r1", "n": 1}}
	r := &TickReport{
		HomeTab: "home", SlavesTab: "slaves", Domain: "infra", Owns: "infra", BillingMode: "api",
		Foreign: 1, Unattributed: 2, ForeignPanes: row, ForeignRuns: row,
		UnattributedRuns: row, MaxPanes: 4, Active: 3, FreeSlots: 1, ReadyCandidates: 5,
		Questions: []map[string]string{{"question_id": "q1"}},
		Blocked:   row, Exhausted: row, Stalled: row, StuckHandoffs: row, Runs: row,
		Focuses:          []map[string]any{{"epic": "e1", "remaining": 3}},
		Pauses:           []map[string]any{{"scope": "global", "set_by": "aaron"}},
		Rejections:       []map[string]string{{"bead": "b", "reason": "x"}},
		OpenPullRequests: row, PromptsSupervisor: "abc", PromptsSupervisorSkill: "def", Errors: []string{"boom"},
	}
	r.Add("spawn", "r1", "d1")
	r.Add("revive", "r2", "d2")
	return r
}

// assertZeroDocumentShape pins that a bare TickReport renders no focus key
// and [] (never null) for every list field.
func assertZeroDocumentShape(t *testing.T, got map[string]any) {
	t.Helper()
	if _, ok := got["focus"]; ok {
		t.Fatalf("zero report has a %q key, want it absent", "focus")
	}
	for _, k := range []string{"focuses", "pauses", "foreign_panes", "foreign_runs", "unattributed_runs", "actions", "questions", "blocked", "exhausted", "human_gated", "stalled", "stuck_handoffs", "runs", "rejections", "open_pull_requests", "errors"} {
		l, ok := got[k].([]any)
		if !ok || len(l) != 0 {
			t.Fatalf("zero %s = %#v, want []", k, got[k])
		}
	}
}

// documentKeyOrder is THE --json key order of a tick report, and the order
// its stream record nests: one key per TickReportDocument field, in
// declaration order.
var documentKeyOrder = []string{
	"home_tab", "slaves_tab", "domain", "owns", "billing_mode", "foreign", "unattributed",
	"foreign_panes", "foreign_runs", "unattributed_runs", "max_panes", "active",
	"free_slots", "ready_candidates", "actions", "questions", "blocked",
	"exhausted", "human_gated", "stalled", "stuck_handoffs", "runs", "focuses", "pauses", "rejections",
	"open_pull_requests", "prompts_supervisor", "prompts_supervisor_skill", "errors", "needs_input",
	"is_blocked", "is_exhausted", "is_stalled",
}

// topLevelKeys returns raw's top-level object keys in the order they appear.
func topLevelKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		t.Fatalf("document does not open an object: %v %v", tok, err)
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tok.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// TestTickReportDocumentPinsKeyOrderAndValues pins the whole document: the key
// set AND order (an extra key is as much a break as a missing one), and every
// value, including the derived booleans and the actions' map shape.
func TestTickReportDocumentPinsKeyOrderAndValues(t *testing.T) {
	row := []any{map[string]any{"run": "r1", "n": 1.0}}
	want := map[string]any{
		"home_tab": "home", "slaves_tab": "slaves", "domain": "infra", "owns": "infra", "billing_mode": "api",
		"foreign": 1.0, "unattributed": 2.0, "foreign_panes": row, "foreign_runs": row,
		"unattributed_runs": row, "max_panes": 4.0, "active": 3.0, "free_slots": 1.0,
		"ready_candidates": 5.0,
		"actions": []any{
			map[string]any{"kind": "spawn", "run_id": "r1", "detail": "d1"},
			map[string]any{"kind": "revive", "run_id": "r2", "detail": "d2"},
		},
		"questions": []any{map[string]any{"question_id": "q1"}},
		"blocked":   row, "exhausted": row, "human_gated": []any{}, "stalled": row, "stuck_handoffs": row, "runs": row,
		"focuses":            []any{map[string]any{"epic": "e1", "remaining": 3.0}},
		"pauses":             []any{map[string]any{"scope": "global", "set_by": "aaron"}},
		"rejections":         []any{map[string]any{"bead": "b", "reason": "x"}},
		"open_pull_requests": row, "prompts_supervisor": "abc", "prompts_supervisor_skill": "def", "errors": []any{"boom"},
		"needs_input": true, "is_blocked": true, "is_exhausted": true, "is_stalled": true,
	}
	for name, r := range map[string]*TickReport{"full": fullDocumentReport(), "zero": {}} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(r.Document())
			if err != nil {
				t.Fatal(err)
			}
			if got := topLevelKeys(t, raw); !slices.Equal(got, documentKeyOrder) {
				t.Fatalf("keys =\n%v\nwant\n%v", got, documentKeyOrder)
			}
			var got map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if name == "zero" {
				assertZeroDocumentShape(t, got)
				return
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("values differ\n got %v\nwant %v", got, want)
			}
		})
	}
}

func TestHumanGatedDocument(t *testing.T) {
	empty, err := json.Marshal((&TickReport{}).Document())
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(empty, &m); err != nil {
		t.Fatal(err)
	}
	if string(m["human_gated"]) != "[]" {
		t.Errorf("empty human_gated = %s", m["human_gated"])
	}
	if _, has := m["human_gate_notice"]; has {
		t.Error("document carries human_gate_notice")
	}

	park := HumanGatedPark{RunID: "r", BeadID: "b", Blockers: []string{"x"}, Kind: GateKindNeedsSpec, Action: "act", ParkedAt: "t"}
	doc := (&TickReport{HumanGated: []HumanGatedPark{park}, HumanGateNotice: "n"}).Document()
	if len(doc.HumanGated) != 1 || !reflect.DeepEqual(doc.HumanGated[0], HumanGatedSummary(park)) {
		t.Fatalf("HumanGated = %v", doc.HumanGated)
	}
	if got := len(doc.HumanGated[0]); got != 6 {
		t.Errorf("entry has %d keys, want 6", got)
	}
	if nilBlockers := HumanGatedSummary(HumanGatedPark{}); nilBlockers["blockers"] == nil {
		t.Error("blockers is nil, want an empty list")
	}
}
