package cli

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/model"
)

func gatedRun() model.RunState {
	return model.RunState{
		RunID: "run-g", BeadID: "bead-g", Lifecycle: model.LifecycleRunning, ParkFlagged: true,
		HumanGate: &model.HumanGate{
			Kind: "needs-spec", Action: "request Research (web console or lotan-research)",
			Blockers: []string{"tevel-z9"},
		},
		ParkedAt: "2026-01-02T03:04:05Z",
	}
}

// topLevelKeys is the object's keys in document order.
func topLevelKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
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

func statusJSON(t *testing.T, board model.Board) ([]byte, map[string]json.RawMessage) {
	t.Helper()
	raw, err := json.Marshal(newStatusPayload(board, nil, 0))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return raw, m
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists human-gated parks
func TestStatusHumanGatedListsThePendingPark(t *testing.T) {
	raw, m := statusJSON(t, boardOf(gatedRun()))
	var got []map[string]any
	if err := json.Unmarshal(m["human_gated"], &got); err != nil {
		t.Fatalf("human_gated = %s: %v", m["human_gated"], err)
	}
	want := []map[string]any{{
		"run_id": "run-g", "bead_id": "bead-g", "blockers": []any{"tevel-z9"}, "kind": "needs-spec",
		"action": "request Research (web console or lotan-research)", "parked_at": "2026-01-02T03:04:05Z",
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("human_gated = %v, want %v", got, want)
	}
	keys := topLevelKeys(t, raw)
	i := slices.Index(keys, "exhausted")
	if i < 0 || i+1 >= len(keys) || keys[i+1] != "human_gated" {
		t.Errorf("key order = %v, want human_gated right after exhausted", keys)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists human-gated parks
func TestStatusHumanGatedIsAnEmptyListWhenNothingIsPending(t *testing.T) {
	alerted := gatedRun()
	alerted.HumanAlertedAt = alerted.ParkedAt
	archived := gatedRun()
	archived.Lifecycle = model.LifecycleArchived
	ungated := gatedRun()
	ungated.HumanGate = nil
	for name, board := range map[string]model.Board{
		"alerted": boardOf(alerted), "inactive": boardOf(archived), "no gate": boardOf(ungated), "empty board": {},
	} {
		_, m := statusJSON(t, board)
		if got := string(m["human_gated"]); got != "[]" {
			t.Errorf("%s: human_gated = %s, want []", name, got)
		}
	}
}
