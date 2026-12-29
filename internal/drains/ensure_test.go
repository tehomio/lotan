package drains

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// ensureWorld is a tracker with epic "e" holding task "t", and a state store.
func ensureWorld(t *testing.T) (config.Config, *store.Store, *beads.Fake) {
	t.Helper()
	cfg := config.Config{StateDir: t.TempDir()}
	f := beads.NewFake()
	f.Records["e"] = beads.Record{ID: "e", IssueType: "epic"}
	f.ChildrenByParent["e"] = []beads.Record{{ID: "t"}}
	return cfg, store.New(cfg, nil), f
}

func focusSets(t *testing.T, st *store.Store) []events.Event {
	t.Helper()
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func TestEnsureEpicAddsWithCeilingAndEventShape(t *testing.T) {
	_, st, f := ensureWorld(t)
	ceiling := 2
	res, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "e", MaxPriority: &ceiling, Note: "research:x", SetBy: "research"})
	if err != nil || res.Outcome != EnsureAdded {
		t.Fatalf("result %+v, error %v", res, err)
	}
	if res.Entry.ID != "e" || res.Entry.Kind != KindEpic || res.Entry.MaxPriority == nil || *res.Entry.MaxPriority != 2 || res.Entry.Note != "research:x" || res.Entry.SetBy != "research" {
		t.Fatalf("entry %+v", res.Entry)
	}
	if res.Record.ID != "e" || len(res.Unfinished) != 1 || !reflect.DeepEqual(res.Focuses, []string{"e"}) {
		t.Fatalf("result %+v", res)
	}
	records := focusSets(t, st)
	if len(records) != 1 || records[0].Event != events.FocusSet {
		t.Fatalf("records %v", records)
	}
	want := map[string]any{"epic": "e", "set_by": "research", "note": "research:x", "mode": "add", "max_priority": json.Number("2"), "trace_id": records[0].Data["trace_id"]}
	if tid, _ := records[0].Data["trace_id"].(string); tid == "" || !reflect.DeepEqual(records[0].Data, want) {
		t.Fatalf("data %v, want %v", records[0].Data, want)
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestEnsureEpicIsIdempotentAndKeepsExistingDrain(t *testing.T) {
	cfg, st, f := ensureWorld(t)
	two, four := 2, 4
	if _, err := Add(st, f, cfg, AddRequest{ID: "e", MaxPriority: &two, Note: "mine", SetBy: "human"}); err != nil {
		t.Fatal(err)
	}
	for name, ceiling := range map[string]*int{"no ceiling": nil, "other ceiling": &four} {
		t.Run(name, func(t *testing.T) {
			res, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "e", MaxPriority: ceiling, Note: "other", SetBy: "research"})
			if err != nil || res.Outcome != EnsureAlreadyDrained || res.ConflictingID != "e" {
				t.Fatalf("result %+v, error %v", res, err)
			}
			if res.Entry.MaxPriority == nil || *res.Entry.MaxPriority != 2 || res.Entry.Note != "mine" || res.Entry.SetBy != "human" {
				t.Fatalf("entry changed: %+v", res.Entry)
			}
			if !reflect.DeepEqual(res.Focuses, []string{"e"}) {
				t.Fatalf("focuses %v", res.Focuses)
			}
			if n := len(focusSets(t, st)); n != 1 {
				t.Fatalf("journal has %d records, want 1", n)
			}
		})
	}
}

func TestEnsureEpicAlreadyDrainedWithNoUnfinishedChildren(t *testing.T) {
	cfg, st, f := ensureWorld(t)
	if _, err := Add(st, f, cfg, AddRequest{ID: "e"}); err != nil {
		t.Fatal(err)
	}
	f.Statuses["t"] = "closed" // the drain is in closeout: nothing unfinished beneath it
	res, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "e"})
	if err != nil || res.Outcome != EnsureAlreadyDrained || res.Entry.ID != "e" || !reflect.DeepEqual(res.Focuses, []string{"e"}) {
		t.Fatalf("result %+v, error %v", res, err)
	}
	if n := len(focusSets(t, st)); n != 1 {
		t.Fatalf("journal has %d records, want 1", n)
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Drains are disjoint
// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestEnsureEpicOverlapSkipsWriteNothing(t *testing.T) {
	cfg, st, f := ensureWorld(t)
	f.Records["sub"] = beads.Record{ID: "sub", IssueType: "epic", Parent: "e"}
	f.ChildrenByParent["e"] = append(f.ChildrenByParent["e"], beads.Record{ID: "sub", IssueType: "epic"})
	f.ChildrenByParent["sub"] = []beads.Record{{ID: "st"}}
	if _, err := Add(st, f, cfg, AddRequest{ID: "e"}); err != nil {
		t.Fatal(err)
	}
	res, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "sub"})
	if err != nil || res.Outcome != EnsureBeneathActiveDrain || res.ConflictingID != "e" || !reflect.DeepEqual(res.Focuses, []string{"e"}) {
		t.Fatalf("beneath: %+v, error %v", res, err)
	}
	if err := Remove(st, "e", "human", "swap"); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(st, f, cfg, AddRequest{ID: "sub"}); err != nil {
		t.Fatal(err)
	}
	res, err = EnsureEpic(st, f, EnsureEpicRequest{ID: "e"})
	if err != nil || res.Outcome != EnsureContainsActiveDrain || res.ConflictingID != "sub" || !reflect.DeepEqual(res.Focuses, []string{"sub"}) {
		t.Fatalf("contains: %+v, error %v", res, err)
	}
	if n := len(focusSets(t, st)); n != 3 { // add e, clear e, add sub
		t.Fatalf("journal has %d records, want 3", n)
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Accepted Research epics enroll safely and idempotently
func TestEnsureEpicNoUnfinishedNonEpicChildren(t *testing.T) {
	for name, setup := range map[string]func(f *beads.Fake){
		"childless":         func(f *beads.Fake) { delete(f.ChildrenByParent, "e") },
		"all children done": func(f *beads.Fake) { f.Statuses["t"] = "closed" },
		"only empty sub-epic": func(f *beads.Fake) {
			f.ChildrenByParent["e"] = []beads.Record{{ID: "sub", IssueType: "epic"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, st, f := ensureWorld(t)
			setup(f)
			res, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "e"})
			if err != nil || res.Outcome != EnsureNoUnfinishedChildren || res.Record.ID != "e" || res.Unfinished == nil || len(res.Focuses) != 0 {
				t.Fatalf("result %+v, error %v", res, err)
			}
			if n := len(focusSets(t, st)); n != 0 {
				t.Fatalf("journal has %d records, want 0", n)
			}
		})
	}
}

func TestEnsureEpicRefusals(t *testing.T) {
	_, st, f := ensureWorld(t)
	f.Records["task"] = beads.Record{ID: "task"}
	f.Records["closed"] = beads.Record{ID: "closed", IssueType: "epic"}
	f.Statuses["closed"] = "closed"
	f.Records["held"] = beads.Record{ID: "held", IssueType: "epic"}
	f.Statuses["held"] = "blocked"
	f.ShowErrors = map[string]error{"gone": errors.New("not found")}
	bad := 5
	neg := -1
	for _, tc := range []struct {
		req  EnsureEpicRequest
		want error
	}{
		{EnsureEpicRequest{ID: "task"}, ErrNotEpic},
		{EnsureEpicRequest{ID: "closed"}, ErrClosed},
		{EnsureEpicRequest{ID: "held"}, ErrClosed},
		{EnsureEpicRequest{ID: "e", MaxPriority: &bad}, ErrCeilingRange},
		{EnsureEpicRequest{ID: "e", MaxPriority: &neg}, ErrCeilingRange},
	} {
		if _, err := EnsureEpic(st, f, tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("%+v: got %v, want %v", tc.req, err, tc.want)
		}
	}
	if _, err := EnsureEpic(st, f, EnsureEpicRequest{ID: "gone"}); err == nil {
		t.Fatal("show failure: want error")
	}
	if n := len(focusSets(t, st)); n != 0 {
		t.Fatalf("journal has %d records, want 0", n)
	}
}

// racingClient runs once on the first tracker listing — after EnsureEpic's
// first board read and before it takes the lock — as a concurrent writer would.
type racingClient struct {
	*beads.Fake
	once func()
}

func (c *racingClient) Unfinished() ([]beads.Record, error) {
	if c.once != nil {
		run := c.once
		c.once = nil
		run()
	}
	return c.Fake.Unfinished()
}

func TestEnsureEpicRereadsBoardUnderLock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		racer   string // epic the concurrent writer drains
		outcome EnsureEpicOutcome
		other   string
		focuses []string
		writes  int
	}{
		{"same epic", "e", EnsureAlreadyDrained, "e", []string{"e"}, 1},
		{"unrelated drain", "x", EnsureAdded, "", []string{"x", "e"}, 2},
		{"parent drain", "p", EnsureBeneathActiveDrain, "p", []string{"p"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, st, f := ensureWorld(t)
			f.Records["e"] = beads.Record{ID: "e", IssueType: "epic", Parent: "p"}
			f.Records["p"] = beads.Record{ID: "p", IssueType: "epic"}
			f.Records["x"] = beads.Record{ID: "x", IssueType: "epic"}
			var raceErr error
			client := &racingClient{Fake: f, once: func() { _, raceErr = Add(st, f, cfg, AddRequest{ID: tc.racer}) }}
			res, err := EnsureEpic(st, client, EnsureEpicRequest{ID: "e"})
			if raceErr != nil || err != nil {
				t.Fatalf("racer %v, error %v", raceErr, err)
			}
			if res.Outcome != tc.outcome || res.ConflictingID != tc.other || !reflect.DeepEqual(res.Focuses, tc.focuses) {
				t.Fatalf("result %+v", res)
			}
			if n := len(focusSets(t, st)); n != tc.writes {
				t.Fatalf("journal has %d records, want %d", n, tc.writes)
			}
		})
	}
}
