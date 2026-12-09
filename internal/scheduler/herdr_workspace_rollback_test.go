package scheduler

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
)

type rollbackFailingClose struct{ *multiplexer.Fake }

func (m rollbackFailingClose) ClosePane(string, string) error { return errors.New("close refused") }

// rollbackUnwritableJournal makes the next Record fail, skipping as root.
func rollbackUnwritableJournal(t *testing.T, w *world) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only file")
	}
	w.record(config.SchedulerRunID, events.Note, map[string]any{"message": "seed"}, events.ActorScheduler)
	if err := os.Chmod(w.S.Store.JournalPath(config.SchedulerRunID), 0o400); err != nil {
		t.Fatal(err)
	}
}

// rollbackRecordingMux remembers the new workspace and the panes it came with,
// read from the fake right after creation, before any rollback can close them.
type rollbackRecordingMux struct {
	*multiplexer.Fake
	group multiplexer.GroupID
	panes []string
}

func (m *rollbackRecordingMux) NewGroup(name, cwd string) (multiplexer.GroupID, error) {
	id, err := m.Fake.NewGroup(name, cwd)
	if err != nil {
		return id, err
	}
	m.group = id
	m.panes = rollbackPanesIn(m.Fake, id)
	return id, nil
}

func rollbackPanesIn(f *multiplexer.Fake, group multiplexer.GroupID) []string {
	tabs := map[multiplexer.TabID]bool{}
	for _, tab := range f.Tabs {
		if tab.Group == group {
			tabs[tab.TabID] = true
		}
	}
	var left []string
	for _, p := range f.Panes {
		if tabs[p.TabID] {
			left = append(left, p.PaneID)
		}
	}
	return left
}

func rollbackPlacer(t *testing.T, w *world) *placer {
	t.Helper()
	return w.S.newPlacer(herdrSnapshot(t, w), "", "Rust", "Rust-slaves")
}

func TestRollbackClosesWorkspaceWhoseNoteFailed(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	rollbackUnwritableJournal(t, w)
	p := rollbackPlacer(t, w)
	rec := &rollbackRecordingMux{Fake: w.Mux}
	w.S.Mux = rec

	var report TickReport
	id, err := p.ensureGroup(&report)
	group, newPanes := rec.group, rec.panes

	if err == nil || id != "" || p.group != "" {
		t.Fatalf("ensureGroup = %q, %v (group %q); want an error and no group", id, err, p.group)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, `created workspace "Rust" (id `) ||
		!strings.Contains(msg, "so it was closed again for the next tick to recreate: ") {
		t.Errorf("error = %q", msg)
	}
	if len(newPanes) == 0 {
		t.Fatal("the fake created no pane for the new workspace")
	}
	if got := w.Mux.Closed; !slices.Equal(got, newPanes) {
		t.Errorf("closed = %v, want exactly the new workspace's panes %v", got, newPanes)
	}
	if left := rollbackPanesIn(w.Mux, group); len(left) != 0 {
		t.Errorf("panes left in the new workspace: %v", left)
	}
}

func TestRollbackReportsWhenCloseFails(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	rollbackUnwritableJournal(t, w)
	w.S.Mux = rollbackFailingClose{w.Mux}
	p := rollbackPlacer(t, w)

	var report TickReport
	id, err := p.ensureGroup(&report)

	if err == nil || id != "" {
		t.Fatalf("ensureGroup = %q, %v; want an error", id, err)
	}
	if !strings.Contains(err.Error(), "and could not close it again (close refused): close it by hand") {
		t.Errorf("error = %q", err)
	}
}

func TestRollbackHappyPathUnchanged(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	p := rollbackPlacer(t, w)

	var report TickReport
	id, err := p.ensureGroup(&report)

	if err != nil || id == "" {
		t.Fatalf("ensureGroup = %q, %v", id, err)
	}
	if len(w.Mux.Closed) != 0 {
		t.Errorf("closed = %v, want none", w.Mux.Closed)
	}
	noted := slices.ContainsFunc(w.journal(config.SchedulerRunID), func(ev events.Event) bool {
		return ev.Event == events.Note && ev.Data[createdWorkspaceIDKey] == string(id)
	})
	if !noted {
		t.Errorf("no created-workspace note for %s: %v", id, w.journal(config.SchedulerRunID))
	}
}

func TestRollbackTickClosesUnprovenWorkspaceThenRecreatesIt(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.ready(rustBead()...)
	rec := &rollbackRecordingMux{Fake: w.Mux}
	w.S.Mux = rec
	rollbackUnwritableJournal(t, w)

	report, err := w.tickErr(rustContext(), nil)

	if err == nil || !strings.Contains(err.Error(), "so it was closed again for the next tick to recreate: ") {
		t.Fatalf("tick err = %v; want the rollback error from Tick's returned error", err)
	}
	if len(report.Errors) != 0 {
		t.Errorf("report errors = %q, want none", report.Errors)
	}
	if rec.group == "" || len(rec.panes) == 0 {
		t.Fatal("the tick never created a workspace")
	}
	if got := w.Mux.Closed; !slices.Equal(got, rec.panes) {
		t.Errorf("closed = %v, want the new workspace's panes %v", got, rec.panes)
	}
	if left := rollbackPanesIn(w.Mux, rec.group); len(left) != 0 {
		t.Errorf("panes left in the new workspace: %v", left)
	}

	// herdr drops a workspace with its last pane; the fake keeps the empty group.
	w.Mux.Groups = slices.DeleteFunc(w.Mux.Groups, func(g multiplexer.GroupInfo) bool { return g.Group == rec.group })
	if err := os.Chmod(w.S.Store.JournalPath(config.SchedulerRunID), 0o600); err != nil {
		t.Fatal(err)
	}
	// The failed placement released tevel-r1 rather than leaving it claimed with
	// no pane (tevel-mmt3jw.67), so the next tick places that same bead again.
	if !slices.Equal(w.Beads.Released, []string{"tevel-r1"}) {
		t.Fatalf("released = %v, want [tevel-r1]", w.Beads.Released)
	}
	w.tickAs(rustContext(), nil)
	if got := w.Beads.Claimed; !slices.Equal(got, []string{"tevel-r1", "tevel-r1"}) {
		t.Errorf("claimed = %v, want tevel-r1 claimed again", got)
	}

	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	proven := slices.ContainsFunc(w.journal(config.SchedulerRunID), func(ev events.Event) bool {
		return ev.Event == events.Note && ev.Data[createdWorkspaceIDKey] == string(tab.Group) &&
			strings.HasPrefix(fmt.Sprint(ev.Data["message"]), `created workspace "Rust"`)
	})
	if !proven {
		t.Errorf("no created-workspace note for %s: %v", tab.Group, w.journal(config.SchedulerRunID))
	}
	if g, ok := w.Mux.Group(tab.Group); !ok || g.Name != "Rust" {
		t.Errorf("workspace %s = %+v, %v; want a Rust workspace", tab.Group, g, ok)
	}
}
