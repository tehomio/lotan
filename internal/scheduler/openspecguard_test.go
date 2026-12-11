package scheduler

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

// guardEpic is an epic record whose raw metadata is exactly metadata (nil
// leaves Metadata unset).
func guardEpic(id, metadata string) beads.Record {
	rec := beads.Record{ID: id}
	if metadata != "" {
		rec.Metadata = json.RawMessage(metadata)
	}
	return rec
}

// guardWorld is the shared Scheduler fixture with a fresh tick report.
func guardWorld(t *testing.T) (*world, *TickReport) {
	t.Helper()
	w := newWorld(t)
	return w, &TickReport{}
}

// lsTreeArgv is the exact read the guard makes for change on ref.
func lsTreeArgv(w *world, ref, change string) []string {
	return []string{"git", "-C", w.S.Config.RepoRoot, "ls-tree", "-d", "--name-only", ref, "--", "openspec/changes/" + change}
}

// TestOpenSpecHoldIgnoresEpicWithoutChange pins that an epic whose metadata
// names no openspec_change is not held and runs no command.
func TestOpenSpecHoldIgnoresEpicWithoutChange(t *testing.T) {
	w, report := guardWorld(t)
	hold := w.S.openSpecHold(report)
	for _, meta := range []string{"", `{}`, `null`, `{"openspec_change": 7}`, `{"openspec_change": null}`, `{"openspec_change": "  "}`, `["openspec_change"]`} {
		if cause, held := hold(guardEpic("tevel-e1", meta)); held || cause != "" {
			t.Errorf("metadata %q: held=%v cause=%q, want not held", meta, held, cause)
		}
	}
	if len(w.Runner.Calls) != 0 {
		t.Errorf("calls = %v, want none", w.Runner.Calls)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

// TestOpenSpecHoldHoldsActiveChange pins that a change directory present on
// the base ref holds the epic, with the exact cause and the exact argv.
func TestOpenSpecHoldHoldsActiveChange(t *testing.T) {
	w, report := guardWorld(t)
	ref := w.S.Config.Worktree.BaseRef
	w.Runner.Register(lsTreeArgv(w, ref, "foo"), "openspec/changes/foo\n", 0)

	cause, held := w.S.openSpecHold(report)(guardEpic("tevel-e1", `{"openspec_change":"foo"}`))

	if !held {
		t.Fatal("not held, want held")
	}
	if want := "openspec change foo is still active on " + ref; cause != want {
		t.Errorf("cause = %q, want %q", cause, want)
	}
	if len(w.Runner.Calls) != 1 || !slices.Equal(w.Runner.Calls[0], lsTreeArgv(w, ref, "foo")) {
		t.Errorf("calls = %v, want exactly [%v]", w.Runner.Calls, lsTreeArgv(w, ref, "foo"))
	}
	if n := len(w.Runner.CallOptions); n != 1 || !w.Runner.CallOptions[0].NoCheck {
		t.Errorf("options: %d calls, want one NoCheck call", n)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

// TestOpenSpecHoldReleasesArchivedChange pins that an absent change
// directory (exit 0, empty stdout) releases the epic.
func TestOpenSpecHoldReleasesArchivedChange(t *testing.T) {
	w, report := guardWorld(t)
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "", 0)

	if cause, held := w.S.openSpecHold(report)(guardEpic("tevel-e1", `{"openspec_change":"foo"}`)); held || cause != "" {
		t.Errorf("held=%v cause=%q, want not held", held, cause)
	}
	if len(w.Runner.Calls) != 1 {
		t.Errorf("calls = %v, want one", w.Runner.Calls)
	}
	if len(report.Errors) != 0 {
		t.Errorf("errors = %v, want none", report.Errors)
	}
}

// TestOpenSpecHoldUnreadableHoldsAndReports pins that a failed read holds
// the epic (fail closed) and reports one error naming the change and ref.
func TestOpenSpecHoldUnreadableHoldsAndReports(t *testing.T) {
	w, report := guardWorld(t)
	ref := w.S.Config.Worktree.BaseRef
	w.Runner.Register(lsTreeArgv(w, ref, "foo"), "", 128)

	cause, held := w.S.openSpecHold(report)(guardEpic("tevel-e1", `{"openspec_change":"foo"}`))

	if !held {
		t.Fatal("not held, want held")
	}
	if want := "openspec change foo could not be read from " + ref; cause != want {
		t.Errorf("cause = %q, want %q", cause, want)
	}
	if len(report.Errors) != 1 {
		t.Fatalf("errors = %v, want exactly one", report.Errors)
	}
	if msg := report.Errors[0]; !strings.HasPrefix(msg, "epic close: cannot read openspec/changes/foo on "+ref+": ") {
		t.Errorf("error = %q, want it to name foo and %s", msg, ref)
	}
}

// TestOpenSpecHoldRejectsUnsafeName pins that an unsafe change name holds the
// epic without running anything and reports one error per name.
func TestOpenSpecHoldRejectsUnsafeName(t *testing.T) {
	w, report := guardWorld(t)
	hold := w.S.openSpecHold(report)
	names := []string{"../x", "-x", "Foo"}
	for _, name := range names {
		meta, _ := json.Marshal(map[string]string{"openspec_change": name})
		cause, held := hold(guardEpic("tevel-e1", string(meta)))
		if !held {
			t.Errorf("%q: not held, want held", name)
		}
		if want := `names an invalid openspec change "` + name + `"`; cause != want {
			t.Errorf("%q: cause = %q, want %q", name, cause, want)
		}
		// A second epic naming the same change reports nothing new.
		hold(guardEpic("tevel-e2", string(meta)))
	}
	if len(w.Runner.Calls) != 0 {
		t.Errorf("calls = %v, want none", w.Runner.Calls)
	}
	if len(report.Errors) != len(names) {
		t.Fatalf("errors = %v, want one per name", report.Errors)
	}
	for i, name := range names {
		want := `epic tevel-e1: metadata openspec_change "` + name + `" is not a valid change name; held open`
		if report.Errors[i] != want {
			t.Errorf("error %d = %q, want %q", i, report.Errors[i], want)
		}
	}
}

// TestOpenSpecHoldReadsOncePerChangePerTick pins the per-tick memo: two
// epics naming one change cost one read, and a fresh openSpecHold reads again.
func TestOpenSpecHoldReadsOncePerChangePerTick(t *testing.T) {
	w, report := guardWorld(t)
	w.Runner.Register(lsTreeArgv(w, w.S.Config.Worktree.BaseRef, "foo"), "openspec/changes/foo\n", 0)

	hold := w.S.openSpecHold(report)
	for _, id := range []string{"tevel-e1", "tevel-e2"} {
		if _, held := hold(guardEpic(id, `{"openspec_change":"foo"}`)); !held {
			t.Errorf("%s: not held, want held", id)
		}
	}
	if len(w.Runner.Calls) != 1 {
		t.Fatalf("calls = %v, want one within a tick", w.Runner.Calls)
	}
	w.S.openSpecHold(report)(guardEpic("tevel-e1", `{"openspec_change":"foo"}`))
	if len(w.Runner.Calls) != 2 {
		t.Errorf("calls = %v, want a new read on the next tick", w.Runner.Calls)
	}
}

// TestOpenSpecHoldNeverFetchesOrWrites pins that every command the guard runs
// is a read-only ls-tree: never a fetch, an update-ref or a push.
func TestOpenSpecHoldNeverFetchesOrWrites(t *testing.T) {
	w, report := guardWorld(t)
	ref := w.S.Config.Worktree.BaseRef
	w.Runner.Register(lsTreeArgv(w, ref, "active"), "openspec/changes/active\n", 0)
	w.Runner.Register(lsTreeArgv(w, ref, "broken"), "", 128)

	hold := w.S.openSpecHold(report)
	for _, change := range []string{"active", "archived", "broken"} {
		hold(guardEpic("tevel-"+change, `{"openspec_change":"`+change+`"}`))
	}
	if len(w.Runner.Calls) == 0 {
		t.Fatal("no calls recorded, want the guard's reads")
	}
	for _, call := range w.Runner.Calls {
		if len(call) < 4 || call[3] != "ls-tree" {
			t.Errorf("call %v: want ls-tree at index 3", call)
		}
		for _, arg := range call {
			if arg == "fetch" || arg == "update-ref" || arg == "push" {
				t.Errorf("call %v contains %q", call, arg)
			}
		}
	}
}

// TestOpenSpecHoldDashLedBaseRefRefused pins that a base ref beginning with
// '-' is never passed to git: the epic is held and one error is reported.
func TestOpenSpecHoldDashLedBaseRefRefused(t *testing.T) {
	w, report := guardWorld(t)
	w.S.Config.Worktree.BaseRef = "-x"

	cause, held := w.S.openSpecHold(report)(guardEpic("tevel-e1", `{"openspec_change":"foo"}`))

	if !held {
		t.Fatal("not held, want held")
	}
	if want := "openspec change foo could not be read from -x"; cause != want {
		t.Errorf("cause = %q, want %q", cause, want)
	}
	if len(w.Runner.Calls) != 0 {
		t.Errorf("calls = %v, want none", w.Runner.Calls)
	}
	if len(report.Errors) != 1 {
		t.Errorf("errors = %v, want exactly one", report.Errors)
	}
}

// TestOpenSpecHoldFallsBackToNotes pins that an epic without metadata naming
// a change is held by an `openspec=<name>` or `openspec_change=<name>` notes
// token, that metadata wins over notes, and that an unsafe notes name is
// ignored rather than read.
func TestOpenSpecHoldFallsBackToNotes(t *testing.T) {
	for name, tc := range map[string]struct {
		metadata, notes, change string
	}{
		"openspec token":        {notes: "see openspec=foo for the design", change: "foo"},
		"openspec_change token": {notes: "openspec_change=foo", change: "foo"},
		"metadata wins":         {metadata: `{"openspec_change":"bar"}`, notes: "openspec=foo", change: "bar"},
		"unsafe token ignored":  {notes: "openspec=../etc"},
	} {
		t.Run(name, func(t *testing.T) {
			w, report := guardWorld(t)
			ref := w.S.Config.Worktree.BaseRef
			rec := guardEpic("tevel-e1", tc.metadata)
			rec.Notes = tc.notes
			if tc.change != "" {
				w.Runner.Register(lsTreeArgv(w, ref, tc.change), "openspec/changes/"+tc.change+"\n", 0)
			}
			_, held := w.S.openSpecHold(report)(rec)
			if held != (tc.change != "") {
				t.Fatalf("held = %v, want %v", held, tc.change != "")
			}
			if tc.change == "" && len(w.Runner.Calls) != 0 {
				t.Errorf("calls = %v, want none for an unsafe notes name", w.Runner.Calls)
			}
			if tc.change != "" && !slices.Equal(w.Runner.Calls[0], lsTreeArgv(w, ref, tc.change)) {
				t.Errorf("calls = %v, want a read of %s", w.Runner.Calls, tc.change)
			}
		})
	}
}
