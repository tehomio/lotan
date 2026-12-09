package beads

import (
	"encoding/json"
	"errors"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"reflect"
	"testing"
)

func TestTransitionRetirement(t *testing.T) {
	e := RetiredRootEntry{Root: "root-1", Generation: 1, Reason: BuildTransitionReasonPolicyDrift, PolicyBase: "0123456789012345678901234567890123456789", RetiredAt: "2026-01-01T00:00:00Z"}
	meta, err := UpsertRetiredRoot(nil, e)
	if err != nil {
		t.Fatal(err)
	}
	again, err := UpsertRetiredRoot(&meta, e)
	if err != nil || len(again.RetiredRoots) != 1 {
		t.Fatal(again, err)
	}
	conflict := e
	conflict.Pin = "other"
	if _, err = UpsertRetiredRoot(&meta, conflict); err == nil {
		t.Fatal("accepted conflict")
	}
	marker := RetiredRootMarker{SchemaVersion: 1, Status: "retired", GoalBead: "goal-1", Generation: 1, Reason: e.Reason, PolicyBase: e.PolicyBase, RetiredAt: e.RetiredAt}
	goalJSON, _ := MergeMetadataJSON(json.RawMessage(`{"other":1}`), BuildTransitionMetadataKey, meta)
	rootJSON, _ := MergeMetadataJSON(nil, BuildTransitionRetiredMetadataKey, marker)
	goal := Record{ID: "goal-1", Metadata: goalJSON}
	root := Record{ID: e.Root, Status: StatusClosed, Metadata: rootJSON}
	if goal.NextBuildGeneration() != 2 || !root.IsRetiredBuildRoot(goal.ID) || !IsAuthoritativeRetiredRoot(goal, root) {
		t.Fatal("valid retirement rejected")
	}
	root.Status = StatusOpen
	if IsAuthoritativeRetiredRoot(goal, root) || root.IsRetiredBuildRoot(goal.ID) {
		t.Fatal("open root accepted")
	}
	if (Record{Metadata: json.RawMessage(`[]`)}).NextBuildGeneration() != 1 {
		t.Fatal("invalid metadata accepted")
	}
	if _, err := MergeMetadataJSON(json.RawMessage(`[]`), "x", 1); err == nil {
		t.Fatal("array accepted")
	}
	f := NewFake()
	if err := f.SetMetadata("goal-1", goalJSON); err != nil {
		t.Fatal(err)
	}
	got, err := f.Show("goal-1")
	if err != nil || got.NextBuildGeneration() != 2 {
		t.Fatal(got, err)
	}
}

func TestSetMetadataCLIAndFake(t *testing.T) {
	runner := &process.RecordingRunner{}
	cli := NewCLI(runner, "")
	if err := cli.SetMetadata("-id", json.RawMessage(` { "x" : 1 } `)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(runner.Calls, [][]string{{"bd", "update", `--metadata={"x":1}`, "--", "-id"}}) {
		t.Fatal(runner.Calls)
	}
	f := NewFake()
	for _, tc := range []struct{ id, raw string }{{" ", "{}"}, {"x", "[]"}, {"x", "null"}, {"x", "{"}} {
		if !errors.Is(cli.SetMetadata(tc.id, json.RawMessage(tc.raw)), errs.ErrBeads) || !errors.Is(f.SetMetadata(tc.id, json.RawMessage(tc.raw)), errs.ErrBeads) {
			t.Fatal(tc)
		}
	}
	if len(runner.Calls) != 1 {
		t.Fatal(runner.Calls)
	}
	raw := json.RawMessage(` {"x": 1} `)
	if err := f.SetMetadata("x", raw); err != nil {
		t.Fatal(err)
	}
	raw[2] = 'z'
	got, err := f.Show("x")
	if err != nil || string(got.Metadata) != `{"x":1}` || string(f.MetadataWrites["x"][0]) != `{"x":1}` {
		t.Fatal(got, err)
	}
}

func TestTransitionValidationAndAuthority(t *testing.T) {
	e := RetiredRootEntry{Root: "root", Generation: 2, Reason: BuildTransitionReasonPolicyDrift, PolicyBase: "0123456789012345678901234567890123456789", RetiredAt: "2026-01-01T00:00:00Z", Pin: "pin", Worktree: "tree", Branch: "branch"}
	m := RetiredRootMarker{SchemaVersion: 1, Status: "retired", GoalBead: "goal", Generation: 2, Reason: e.Reason, PolicyBase: e.PolicyBase, RetiredAt: e.RetiredAt}
	meta, err := UpsertRetiredRoot(nil, e)
	if err != nil {
		t.Fatal(err)
	}
	goal := Bead("goal", "goal", WithBuildTransition(meta))
	root := Bead("root", "root", WithRetiredRootMarker(m))
	root.Status = StatusClosed
	if !IsAuthoritativeRetiredRoot(goal, root) {
		t.Fatal("valid pair rejected")
	}
	for _, tc := range []struct {
		name       string
		goal, root Record
	}{
		{"open", goal, func() Record { r := root; r.Status = StatusOpen; return r }()},
		{"wrong goal", Bead("other", "", WithBuildTransition(meta)), root},
		{"missing entry", Bead("goal", ""), root},
		{"bad marker", goal, Record{ID: "root", Status: StatusClosed, Metadata: json.RawMessage(`{"build_transition_retired":{}}`)}},
		{"different generation", goal, func() Record {
			n := m
			n.Generation = 3
			r := Bead("root", "", WithRetiredRootMarker(n))
			r.Status = StatusClosed
			return r
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if IsAuthoritativeRetiredRoot(tc.goal, tc.root) {
				t.Fatal("accepted invalid pair")
			}
		})
	}
	for _, change := range []func(*RetiredRootEntry){func(e *RetiredRootEntry) { e.Pin = "bad" }, func(e *RetiredRootEntry) { e.PolicyBase = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }, func(e *RetiredRootEntry) { e.Worktree = "bad" }, func(e *RetiredRootEntry) { e.Branch = "bad" }} {
		bad := e
		change(&bad)
		if _, err := UpsertRetiredRoot(&meta, bad); err == nil {
			t.Fatal("accepted conflict", bad)
		}
	}
	duplicate := meta
	duplicate.RetiredRoots = append(append([]RetiredRootEntry(nil), meta.RetiredRoots...), e)
	if duplicate.Validate() == nil {
		t.Fatal("accepted duplicate")
	}
	for _, raw := range []string{"", `null`, `[]`, `{"build_transition":null}`, `{"build_transition":{}}`, `{"build_transition":`} {
		r := Record{Metadata: json.RawMessage(raw)}
		if r.NextBuildGeneration() != 1 || r.RetiredRoots() != nil {
			t.Fatal(raw)
		}
	}
	merged, err := MergeMetadataJSON(json.RawMessage(`{"unrelated":{"ok":true}}`), "new", 2)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(merged, &obj) != nil || string(obj["unrelated"]) != `{"ok":true}` {
		t.Fatal(string(merged))
	}
}

func TestRetirementValidationRejectsInvalidFields(t *testing.T) {
	good := RetiredRootMarker{SchemaVersion: 1, Status: "retired", GoalBead: "goal", Generation: 1, Reason: "policy-drift", PolicyBase: "0123456789012345678901234567890123456789", RetiredAt: "2026-01-01T00:00:00Z"}
	changes := []func(*RetiredRootMarker){func(m *RetiredRootMarker) { m.SchemaVersion = 2 }, func(m *RetiredRootMarker) { m.Status = "open" }, func(m *RetiredRootMarker) { m.GoalBead = "-bad" }, func(m *RetiredRootMarker) { m.Generation = 0 }, func(m *RetiredRootMarker) { m.Reason = "other" }, func(m *RetiredRootMarker) { m.PolicyBase = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" }, func(m *RetiredRootMarker) { m.RetiredAt = "yesterday" }}
	for i, change := range changes {
		bad := good
		change(&bad)
		if bad.Validate() == nil {
			t.Fatal("accepted invalid marker", i)
		}
		root := Bead("root", "", WithRetiredRootMarker(bad))
		root.Status = StatusClosed
		if root.IsRetiredBuildRoot("goal") {
			t.Fatal("accepted invalid marker", i)
		}
	}
	root := Bead("root", "", WithRetiredRootMarker(good))
	root.Status = StatusClosed
	for _, id := range []string{"", "-bad", "other"} {
		if root.IsRetiredBuildRoot(id) {
			t.Fatal(id)
		}
	}
}

func TestRetirementHistoryCopiesAndAdvances(t *testing.T) {
	first := RetiredRootEntry{Root: "root-1", Generation: 1, Reason: "policy-drift", PolicyBase: "0123456789012345678901234567890123456789", RetiredAt: "2026-01-01T00:00:00Z"}
	one, err := UpsertRetiredRoot(nil, first)
	if err != nil {
		t.Fatal(err)
	}
	second := first
	second.Root = "root-2"
	second.Generation = 3
	history, err := UpsertRetiredRoot(&one, second)
	if err != nil || history.NextGeneration != 4 || len(one.RetiredRoots) != 1 {
		t.Fatal(history, err)
	}
	goal := Bead("goal", "", WithBuildTransition(history))
	copyRoots := goal.RetiredRoots()
	copyRoots[0].Root = "changed"
	if goal.RetiredRoots()[0].Root != "root-1" {
		t.Fatal("history aliased")
	}
	retry := first
	retry.RetiredAt = "2026-02-01T00:00:00Z"
	same, err := UpsertRetiredRoot(&history, retry)
	if err != nil || same.RetiredRoots[0].RetiredAt != first.RetiredAt {
		t.Fatal(same, err)
	}
}
