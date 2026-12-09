package webview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
)

// fixedNow is the clock every fixture composes at.
var fixedNow = time.Date(2026, 5, 20, 12, 0, 0, 0, time.UTC)

// ev is one journal line's event, actor and data.
type ev struct {
	event string
	actor string
	data  map[string]any
}

// fixture accumulates journals under a temp state dir and the tracker records
// that go with them. The board comes from store.LoadBoard, never built by hand.
type fixture struct {
	t            *testing.T
	st           *store.Store
	cfg          config.Config
	seq          map[string]int
	all          []beads.Record
	registration *fleets.Registration
	goals        map[string]string
	stamp        time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	return &fixture{
		t: t, cfg: cfg, st: store.New(cfg, nil), seq: map[string]int{},
		goals: map[string]string{},
		stamp: time.Date(2026, 5, 20, 8, 0, 0, 0, time.UTC),
	}
}

// journal appends events to one run's journal as literal JSONL lines with a
// strictly increasing seq and timestamp.
func (f *fixture) journal(runID string, evs ...ev) {
	f.t.Helper()
	path := f.st.JournalPath(runID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() {
		if err := fh.Close(); err != nil {
			f.t.Errorf("I/O: %v", err)
		}
	}()
	for _, e := range evs {
		f.seq[runID]++
		f.stamp = f.stamp.Add(time.Minute)
		actor := e.actor
		if actor == "" {
			actor = events.ActorScheduler
		}
		data := e.data
		if data == nil {
			data = map[string]any{}
		}
		line, err := json.Marshal(map[string]any{
			"actor": actor, "data": data, "event": e.event, "run": runID,
			"seq": f.seq[runID], "ts": events.FormatTS(f.stamp),
		})
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err := fh.Write(append(line, '\n')); err != nil {
			f.t.Fatal(err)
		}
	}
}

// run journals a run claimed for bead in domain, then the extra events.
func (f *fixture) run(runID, bead, domain string, extra ...ev) {
	f.t.Helper()
	evs := []ev{{event: events.RunClaimed, data: map[string]any{"bead": bead, "title": "title of " + bead, "domain": domain}}}
	f.journal(runID, append(evs, extra...)...)
}

func spawned(pane string) ev {
	return ev{event: events.RunSpawned, data: map[string]any{"pane_id": pane}}
}

func marker(event, reason string) ev {
	return ev{event: event, data: map[string]any{"reason": reason}}
}

func (f *fixture) board() model.Board {
	f.t.Helper()
	b, err := f.st.LoadBoard()
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *fixture) inputs() Inputs {
	return Inputs{Board: f.board(), Registration: f.registration, Selection: config.DefaultSelection(),
		Mode: config.SelectionModeDrains, Unfinished: f.all, ResearchGoals: f.goals, Now: fixedNow, RefreshSeconds: 10}
}

func reg(name string, maxPriority *int) *fleets.Registration {
	return &fleets.Registration{Domain: name, TabBase: name + "-tab", Source: "/src/" + name, MaxPriority: maxPriority}
}

func intp(n int) *int { return &n }

func (f *fixture) bead(id, status string, labels ...string) {
	f.all = append(f.all, beads.Record{ID: id, Title: "title of " + id, Status: status, Priority: intp(2), Labels: labels})
}

func focusSet(epic string, add bool, note string) ev {
	d := map[string]any{"epic": epic, "note": note, "set_by": "tester"}
	if add {
		d[events.FocusSetModeKey] = events.FocusSetModeAdd
	}
	return ev{event: events.FocusSet, actor: events.ActorHuman, data: d}
}

func question(id, text string, options ...string) ev {
	d := map[string]any{"question_id": id, "question": text}
	if options != nil {
		d["options"] = options
	}
	return ev{event: events.InputRequested, actor: events.ActorWorker, data: d}
}

func researchRequested(bead, title, domain string) ev {
	return ev{event: events.ResearchRequested, actor: events.ActorHuman,
		data: map[string]any{"bead": bead, "title": title, "domain": domain}}
}

func (f *fixture) sched(evs ...ev) { f.journal(config.SchedulerRunID, evs...) }

// addDrain journals a one-bead drain and a capped epic drain.
func (f *fixture) addDrain() {
	f.registration = reg("alpha", nil)
	epic := focusSet("d-e1", true, "outer epic")
	epic.data[events.FocusSetMaxPriorityKey] = 2
	bead := focusSet("d-b1", true, "loose bead")
	bead.data[events.FocusSetDrainKindKey] = events.FocusSetDrainKindBead
	f.sched(epic, bead)
	f.run("run-d1", "d-a4", "alpha", spawned("pane-d1"), marker(events.RunBlocked, "waiting on review"))
}

// addAttention journals the attention fixture: one run per attention state in
// alpha, a healthy asking run, a run no fleet owns, a scheduler question, a
// pending research request and a failing tick.
func (f *fixture) addAttention() {
	f.registration = reg("alpha", nil)
	f.run("run-a-blocked", "t-1", "alpha", spawned("pane-1"), marker(events.RunBlocked, "needs a decision"))
	f.run("run-a-exhausted", "t-2", "alpha", spawned("pane-2"), marker(events.RunExhausted, "out of attempts"))
	f.run("run-a-stalled", "t-3", "alpha", spawned("pane-3"), marker(events.RunStalled, "screen unchanged"))
	f.run("run-a-handoff", "t-4", "alpha", spawned("pane-4"),
		ev{event: events.RunHandoffStuck, data: map[string]any{"kind": "forced", "reason": "pane never closed"}})
	f.run("run-a-ok", "t-5", "alpha", spawned("pane-5"), question("q-1", "which way?", "left", "right"))
	f.run("run-u", "t-6", "gamma", spawned("pane-6"), question("q-2", "who owns me?"))
	f.sched(
		question("q-3", "scheduler asks"),
		researchRequested("t-7", "spec me", "alpha"),
		researchRequested("t-8", "another request", "gamma"),
		ev{event: events.SchedulerTickFailed, data: map[string]any{"error": "bd unreachable"}},
	)
	f.bead("t-7", "open", "needs-spec")
	f.run("run-parked", "t-9", "gamma", spawned("pane-9"), marker(events.RunLost, "pane gone"), marker(events.RunBlocked, "on hold"))
}
