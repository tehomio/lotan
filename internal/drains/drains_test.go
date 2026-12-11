package drains

import (
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

func TestAdmissionAndRemoval(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	st := store.New(cfg, nil)
	f := beads.NewFake()
	f.Records["e"] = beads.Record{ID: "e", IssueType: "epic"}
	f.Records["child"] = beads.Record{ID: "child", Parent: "e"}
	f.Records["grand"] = beads.Record{ID: "grand", Parent: "child"}
	if _, err := Add(st, f, cfg, AddRequest{ID: "child"}); !errors.Is(err, ErrBeadNeedsDrainsMode) {
		t.Fatalf("legacy: %v", err)
	}
	cfg.Selection.Mode = config.SelectionModeDrains
	n := 2
	if _, err := Add(st, f, cfg, AddRequest{ID: "child", MaxPriority: &n}); !errors.Is(err, ErrCeilingOnBead) {
		t.Fatalf("ceiling: %v", err)
	}
	if e, err := Add(st, f, cfg, AddRequest{ID: "e", SetBy: "human", MaxPriority: &n}); err != nil || e.Kind != KindEpic || e.MaxPriority == nil {
		t.Fatalf("epic %+v %v", e, err)
	}
	for _, id := range []string{"child", "grand"} {
		if _, err := Add(st, f, cfg, AddRequest{ID: id}); !errors.Is(err, ErrUnderActiveDrain) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if err := Remove(st, "e", "human", "done"); err != nil {
		t.Fatal(err)
	}
	if e, err := Add(st, f, cfg, AddRequest{ID: "child"}); err != nil || e.Kind != KindBead {
		t.Fatalf("bead %+v %v", e, err)
	}
	if _, err := Add(st, f, cfg, AddRequest{ID: "child"}); !errors.Is(err, ErrAlreadyDrained) {
		t.Fatalf("duplicate: %v", err)
	}
	f.Statuses["grand"] = "closed"
	if _, err := Add(st, f, cfg, AddRequest{ID: "grand"}); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
	if err := Remove(st, "child", "human", "done"); err != nil {
		t.Fatal(err)
	}
	list, err := List(st)
	if err != nil || len(list) != 0 {
		t.Fatalf("list %v %v", list, err)
	}
	if err := Remove(st, "child", "human", ""); !errors.Is(err, ErrNotDrained) {
		t.Fatalf("missing: %v", err)
	}
}

func TestEntriesSortsAllowancesWithoutMutatingBoard(t *testing.T) {
	board := model.Board{Focuses: []model.Focus{{Epic: "a", Allowed: []string{"z", "a"}}, {Epic: "b", Bead: true}}}
	got := Entries(board)
	if got[0].Allowed[0] != "a" || board.Focuses[0].Allowed[0] != "z" || got[1].Kind != KindBead {
		t.Fatalf("entries: %+v board: %+v", got, board)
	}
}

func TestEpicCeilingBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ceiling int
		valid   bool
	}{{"minimum", 0, true}, {"maximum", 4, true}, {"below", -1, false}, {"above", 5, false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{StateDir: t.TempDir()}
			st := store.New(cfg, nil)
			f := beads.NewFake()
			f.Records["e"] = beads.Record{ID: "e", IssueType: "epic"}
			entry, err := Add(st, f, cfg, AddRequest{ID: "e", MaxPriority: &tc.ceiling})
			if !tc.valid {
				if !errors.Is(err, ErrCeilingRange) {
					t.Fatalf("ceiling %d: got %v, want ErrCeilingRange", tc.ceiling, err)
				}
				return
			}
			if err != nil || entry.MaxPriority == nil || *entry.MaxPriority != tc.ceiling {
				t.Fatalf("entry: %+v, error: %v", entry, err)
			}
			records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
			if err != nil || len(records) != 1 {
				t.Fatalf("records: %v, error: %v", records, err)
			}
			if got := records[0].Data[events.FocusSetMaxPriorityKey]; got != json.Number(strconv.Itoa(tc.ceiling)) {
				t.Fatalf("emitted ceiling: %v, want %d", got, tc.ceiling)
			}
		})
	}
}

func TestJournalEventShapes(t *testing.T) {
	cfg := config.Config{StateDir: t.TempDir()}
	cfg.Selection.Mode = config.SelectionModeDrains
	st := store.New(cfg, nil)
	f := beads.NewFake()
	f.Records["e"] = beads.Record{ID: "e", IssueType: "epic"}
	ceiling := 3
	if _, err := Add(st, f, cfg, AddRequest{ID: "e", SetBy: "alice", Note: "why", MaxPriority: &ceiling}); err != nil {
		t.Fatal(err)
	}
	if _, err := Add(st, f, cfg, AddRequest{ID: "task", SetBy: "bob", Note: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := Remove(st, "task", "bob", "done"); err != nil {
		t.Fatal(err)
	}
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil || len(records) != 3 {
		t.Fatalf("records: %v %v", records, err)
	}
	e, b, c := records[0], records[1], records[2]
	for _, tc := range []struct {
		name  string
		event events.Event
		want  map[string]any
	}{
		{"epic", e, map[string]any{"epic": "e", "set_by": "alice", "note": "why", "mode": "add", "max_priority": json.Number("3")}},
		{"bead", b, map[string]any{"epic": "task", "set_by": "bob", "note": "one", "mode": "add", "drain_kind": "bead"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace, ok := tc.event.Data["trace_id"].(string)
			if !ok || trace == "" {
				t.Fatalf("missing trace ID: %+v", tc.event)
			}
			tc.want["trace_id"] = trace
			if tc.event.Event != events.FocusSet || !reflect.DeepEqual(tc.event.Data, tc.want) {
				t.Fatalf("event: %+v, want data: %+v", tc.event, tc.want)
			}
		})
	}
	if c.Event != events.FocusCleared || c.Data["epic"] != "task" || c.Data["reason"] != "done" || c.Data["kind"] != "cleared" || len(c.Data) != 3 {
		t.Fatalf("clear event: %+v", c)
	}
}

func TestEntriesAttachACopyOfTheEpicsCloseout(t *testing.T) {
	board := model.Board{
		Focuses:       []model.Focus{{Epic: "a"}, {Epic: "b"}},
		EpicCloseouts: map[string]model.EpicCloseout{"a": {Epic: "a", Stage: model.CloseoutPROpen, PRNumber: 7}, "other": {Epic: "other"}},
	}
	got := Entries(board)
	if got[0].Closeout == nil || got[0].Closeout.Stage != model.CloseoutPROpen || got[0].Closeout.PRNumber != 7 {
		t.Fatalf("closeout of a = %+v", got[0].Closeout)
	}
	if got[1].Closeout != nil {
		t.Fatalf("closeout of b = %+v, want none", got[1].Closeout)
	}
	got[0].Closeout.PRNumber = 9
	if board.EpicCloseouts["a"].PRNumber != 7 {
		t.Fatal("the entry's closeout aliases the board's")
	}
}
