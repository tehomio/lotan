package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

// fakeInstance is the instance a world's multiplexer.Fake reports until a test
// changes Fake.Instance.
var fakeInstance = muxInstance{id: multiplexer.FakeServerInstance}

const restartedInstance = "fake-instance-2"

// bindingNotes are the journal notes that carry a created workspace id.
func bindingNotes(w *world) []events.Event {
	var out []events.Event
	for _, ev := range w.journal(config.SchedulerRunID) {
		if ev.Event == events.Note {
			if _, ok := ev.Data["workspace_id"]; ok {
				out = append(out, ev)
			}
		}
	}
	return out
}

// provenWorld ticks once so the board creates and proves the "Rust" workspace,
// then seeds an orphan pane in it; it returns the world, the group and the orphan.
func provenWorld(t *testing.T) (*world, multiplexer.GroupID, string) {
	t.Helper()
	w := newHerdrWorld(t, worldHeadless())
	w.ready(rustBead()...)
	w.tickAs(rustContext(), nil)
	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	return w, tab.Group, w.Mux.AddPane(tab.TabID, ownerOrphanTitle)
}

func newBead(id string) []beads.Record { return []beads.Record{domainBead(id, "Do "+id, "rust")} }

// placedInto reports whether a spawn since index from landed in group.
func placedInto(w *world, from int, group multiplexer.GroupID) bool {
	for _, spawn := range w.Mux.Spawns[from:] {
		if tab, _ := w.Mux.Tab(spawn.TabID); tab.Group == group {
			return true
		}
	}
	return false
}

// T1 and T2: a herdr restart under the same endpoint restores the workspace id
// and label, yet the proof does not carry over; changing back restores it.
func TestHerdrServerRestartDropsTheProofWithoutRevoking(t *testing.T) {
	w, group, orphan := provenWorld(t)
	created := bindingNotes(w)
	if len(created) != 1 {
		t.Fatalf("binding notes = %v, want one", created)
	}
	data := created[0].Data
	if len(data) != 5 || data["herdr_instance"] != multiplexer.FakeServerInstance {
		t.Fatalf("creation note data = %v, want message, workspace_id, workspace_label, herdr_endpoint, herdr_instance", data)
	}

	w.Mux.Instance = restartedInstance
	spawned := len(w.Mux.Spawns)
	w.ready(newBead("tevel-r2")...)
	report := w.tickAs(rustContext(), nil)

	if ownerAdopted(report) {
		t.Errorf("adopted after a server restart: %v", report.Actions)
	}
	if !slices.Contains(report.Errors, ownerRefusal(orphan, string(group))) {
		t.Errorf("errors = %q, want the unproven refusal", report.Errors)
	}
	if revs := revocationNotes(w); len(revs) != 0 {
		t.Errorf("revocation notes = %v, want none", revs)
	}
	if !placedInto(w, spawned, group) {
		t.Errorf("no worker placed into the restored workspace %s; spawns = %v", group, w.Mux.Spawns[spawned:])
	}

	// T2: not a permanent revocation.
	w.Mux.Instance = multiplexer.FakeServerInstance
	w.Beads.ReadyBeads = nil
	report = w.tickAs(rustContext(), nil)
	if !ownerAdopted(report) {
		t.Errorf("not adoptable again under the original instance; errors = %q", report.Errors)
	}
}

// T3
func TestHerdrUnmeasurableInstanceFailsClosedForAdoptionOnly(t *testing.T) {
	w, group, orphan := provenWorld(t)
	w.Mux.InstanceErr = errors.New("boom")
	spawned := len(w.Mux.Spawns)
	w.ready(newBead("tevel-r2")...)

	report := w.tickAs(rustContext(), nil)

	want := fmt.Sprintf(`could not identify the herdr server instance to check who created workspace "Rust" (id %s): boom`, group)
	if !slices.Contains(report.Errors, want) {
		t.Errorf("errors = %q, want %q", report.Errors, want)
	}
	if ownerAdopted(report) {
		t.Errorf("adopted with an unmeasurable instance (pane %s)", orphan)
	}
	if revs := revocationNotes(w); len(revs) != 0 {
		t.Errorf("revocation notes = %v, want none", revs)
	}
	if got := len(bindingNotes(w)); got != 1 {
		t.Errorf("binding notes = %d, want the single creation note", got)
	}
	if !placedInto(w, spawned, group) {
		t.Errorf("placement broken by an unmeasurable instance; spawns = %v", w.Mux.Spawns[spawned:])
	}
}

// alternatingMux answers ServerInstance "a", "b", "a", "b"...
type alternatingMux struct {
	multiplexer.Client
	calls int
}

func (m *alternatingMux) ServerInstance(bool) (string, error) {
	m.calls++
	return []string{"a", "b"}[(m.calls-1)%2], nil
}

// T4
func TestHerdrInstanceChangingDuringTheSnapshotIsUnproven(t *testing.T) {
	w, group, _ := provenWorld(t)
	w.S.Mux = &alternatingMux{Client: w.Mux}
	w.Beads.ReadyBeads = nil

	report := w.tickAs(rustContext(), nil)

	if ownerAdopted(report) {
		t.Errorf("adopted: %v", report.Actions)
	}
	found := false
	for _, e := range report.Errors {
		if strings.Contains(e, "changed while the snapshot was taken") &&
			strings.Contains(e, fmt.Sprintf("(id %s)", group)) {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %q, want the changed-while-snapshotting report", report.Errors)
	}
}

// T5 (table row is in TestLatestWorkspaceProof's neighbours below).
func TestHerdrLegacyNoteWithoutInstanceProvesNothing(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	orphan := ownerSeed(w)
	w.record(config.SchedulerRunID, events.Note,
		without(bound("g9", "Rust", ownerEndpoint), "herdr_instance"), events.ActorScheduler)

	report := w.tickAs(rustContext(), nil)

	if ownerAdopted(report) || !slices.Contains(report.Errors, ownerRefusal(orphan, "g9")) {
		t.Errorf("legacy note proved: actions = %v errors = %q", report.Actions, report.Errors)
	}
}

// T5 and T6
func TestLatestWorkspaceProofIsScopedToTheInstance(t *testing.T) {
	const E = "session:e"
	at := func(data map[string]any, instance string) events.Event {
		return events.Event{Event: events.Note, Actor: events.ActorScheduler, Data: with(data, "herdr_instance", instance)}
	}
	cases := []struct {
		name     string
		records  []events.Event
		instance string
		want     string
	}{
		{"legacy note without the key", []events.Event{{Event: events.Note, Actor: events.ActorScheduler,
			Data: without(bound("g1", "Rust", E), "herdr_instance")}}, "A", ""},
		{"non-string instance", []events.Event{at(bound("g1", "Rust", E), "A")}, "7", ""},
		{"creation under A proves under A", []events.Event{at(bound("g1", "Rust", E), "A")}, "A", "g1"},
		{"creation under A is ignored under B", []events.Event{at(bound("g1", "Rust", E), "A")}, "B", ""},
		{"revocation under B does not clear A", []events.Event{
			at(bound("g1", "Rust", E), "A"), at(revoke("g1", "Rust", E), "B")}, "A", "g1"},
		{"revocation under A clears A", []events.Event{
			at(bound("g1", "Rust", E), "A"), at(revoke("g1", "Rust", E), "A")}, "A", ""},
		{"creation under B does not supersede A", []events.Event{
			at(bound("g1", "Rust", E), "A"), at(bound("g2", "Rust", E), "B")}, "A", "g1"},
		{"unknown instance proves nothing", []events.Event{at(bound("g1", "Rust", E), "")}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := latestWorkspaceProof(tc.records, "Rust", E, tc.instance); got != tc.want {
				t.Errorf("latestWorkspaceProof = %q, want %q", got, tc.want)
			}
		})
	}
}

// revocation notes carry the instance they were observed under.
func TestHerdrRevocationCarriesTheInstance(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.record(config.SchedulerRunID, events.Note, bound("g5", "Rust", ownerEndpoint), events.ActorScheduler)
	w.Beads.ReadyBeads = nil

	w.tickAs(rustContext(), nil)

	revs := revocationNotes(w)
	if len(revs) != 1 || revs[0].Data["herdr_instance"] != multiplexer.FakeServerInstance {
		t.Errorf("revocation notes = %v, want one carrying herdr_instance", revs)
	}
}

// countingMux counts ServerInstance calls reaching the wrapped client.
type countingMux struct {
	multiplexer.Client
	calls int
}

func (m *countingMux) ServerInstance(reuse bool) (string, error) {
	m.calls++
	return m.Client.ServerInstance(reuse)
}

// T7
func TestServerInstanceIsNotAskedWhenNothingCanBeProven(t *testing.T) {
	t.Run("unbound herdr", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		w.S.MuxEndpoint = ""
		w.Beads.ReadyBeads = rustBead()
		w.tickAs(rustContext(), nil)
		if w.Mux.InstanceCalls != 0 {
			t.Errorf("ServerInstance calls = %d, want 0", w.Mux.InstanceCalls)
		}
	})
	t.Run("zellij", func(t *testing.T) {
		w := newWorld(t)
		counter := &countingMux{Client: w.S.Mux}
		w.S.Mux = counter
		w.tick()
		if counter.calls != 0 {
			t.Errorf("ServerInstance calls = %d, want 0", counter.calls)
		}
	})
}

// T8
func TestBoundHerdrTickMeasuresTheInstanceTwice(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.Beads.ReadyBeads = nil
	w.tickAs(rustContext(), nil)
	if w.Mux.InstanceCalls != 2 {
		t.Errorf("ServerInstance calls = %d, want 2", w.Mux.InstanceCalls)
	}
	if want := []bool{true, false}; !slices.Equal(w.Mux.InstanceReuse, want) {
		t.Errorf("InstanceReuse = %v, want %v", w.Mux.InstanceReuse, want)
	}
}

// T9
func TestEnsureGroupWithAnUnknownInstanceCreatesButNeverProves(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.Mux.InstanceErr = errors.New("boom")
	p := w.S.newPlacer(herdrSnapshot(t, w), "", "Rust", "Rust-slaves")
	var report TickReport
	id, err := p.ensureGroup(&report)
	if err != nil || id == "" {
		t.Fatalf("ensureGroup = %q, %v; want a created workspace", id, err)
	}
	wantReport := fmt.Sprintf(`could not identify the herdr server instance that created workspace "Rust" (id %s), `+
		`so it is never proven and no orphan pane in it is adopted; `+
		`close it and the next placement re-creates it: boom`, id)
	if len(report.Errors) != 1 || report.Errors[0] != wantReport {
		t.Errorf("errors = %q, want exactly %q", report.Errors, wantReport)
	}
	w.Mux.InstanceErr = nil
	notes := bindingNotes(w)
	if len(notes) != 1 {
		t.Fatalf("binding notes = %v, want one", notes)
	}
	if v, ok := notes[0].Data["herdr_instance"]; !ok || v != "" {
		t.Errorf("note data = %v, want herdr_instance present and empty", notes[0].Data)
	}

	w.Mux.PutTab(multiplexer.TabInfo{TabID: multiplexer.TabID(string(id) + ":t50"), Name: "Rust-slaves-1", Position: 2, Group: id})
	orphan := w.Mux.AddPane(multiplexer.TabID(string(id)+":t50"), ownerOrphanTitle)
	for _, instance := range []string{multiplexer.FakeServerInstance, ""} {
		w.Mux.Instance = instance
		w.Beads.ReadyBeads = nil
		got := w.tickAs(rustContext(), nil)
		if ownerAdopted(got) {
			t.Errorf("instance %q: adopted; actions = %v", instance, got.Actions)
		}
		if instance != "" && !slices.Contains(got.Errors, ownerRefusal(orphan, string(id))) {
			t.Errorf("instance %q: errors = %q, want the refusal", instance, got.Errors)
		}
	}
}

type instanceAnswer struct {
	id  string
	err error
}

// scriptedMux answers ServerInstance from answers in order, then the last one
// again.
type scriptedMux struct {
	multiplexer.Client
	answers []instanceAnswer
	calls   int
	log     []string // "ServerInstance(reuse)", "ServerInstance(fresh)" and "NewGroup", in call order
}

func (m *scriptedMux) NewGroup(name, cwd string) (multiplexer.GroupID, error) {
	m.log = append(m.log, "NewGroup")
	return m.Client.NewGroup(name, cwd)
}

func (m *scriptedMux) ServerInstance(reuse bool) (string, error) {
	if reuse {
		m.log = append(m.log, "ServerInstance(reuse)")
	} else {
		m.log = append(m.log, "ServerInstance(fresh)")
	}
	a := m.answers[min(m.calls, len(m.answers)-1)]
	m.calls++
	return a.id, a.err
}

// createdNoteInstance ticks a fresh headless herdr world whose ServerInstance
// follows answers, and returns the world, the report and the instance the
// single creation note carries.
func createdNoteInstance(t *testing.T, answers ...instanceAnswer) (*world, TickReport, any) {
	t.Helper()
	w := newHerdrWorld(t, worldHeadless())
	w.ready(rustBead()...)
	mux := &scriptedMux{Client: w.Mux, answers: answers}
	w.S.Mux = mux
	report := w.tickAs(rustContext(), nil)
	// Two snapshot-bracket measurements (reuse, then fresh), then the creation
	// bracket (reuse, then fresh) must surround NewGroup.
	wantLog := []string{"ServerInstance(reuse)", "ServerInstance(fresh)", "ServerInstance(reuse)", "NewGroup", "ServerInstance(fresh)"}
	if len(mux.log) < len(wantLog) || !slices.Equal(mux.log[:len(wantLog)], wantLog) {
		t.Fatalf("call log = %v, want prefix %v", mux.log, wantLog)
	}
	notes := bindingNotes(w)
	if len(notes) != 1 {
		t.Fatalf("binding notes = %v, want one", notes)
	}
	v, ok := notes[0].Data["herdr_instance"]
	if !ok {
		t.Fatalf("note data = %v, want herdr_instance present", notes[0].Data)
	}
	return w, report, v
}

const createdReportMarker = "that created workspace"

func TestEnsureGroupBindsTheInstanceMeasuredAroundNewGroup(t *testing.T) {
	boom := errors.New("boom")
	w, report, got := createdNoteInstance(t,
		instanceAnswer{err: boom}, instanceAnswer{err: boom}, instanceAnswer{id: multiplexer.FakeServerInstance})
	if got != multiplexer.FakeServerInstance {
		t.Errorf("herdr_instance = %v, want %q", got, multiplexer.FakeServerInstance)
	}
	for _, e := range report.Errors {
		if strings.Contains(e, createdReportMarker) {
			t.Errorf("unexpected creation report %q", e)
		}
	}
	w.S.Mux = w.Mux
	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	w.Mux.AddPane(tab.TabID, ownerOrphanTitle)
	w.Beads.ReadyBeads = nil
	if next := w.tickAs(rustContext(), nil); !ownerAdopted(next) {
		t.Errorf("orphan not adopted in the workspace; errors = %q", next.Errors)
	}
}

func TestEnsureGroupBindsToTheInstanceAfterARestartBeforeNewGroup(t *testing.T) {
	_, _, got := createdNoteInstance(t,
		instanceAnswer{id: "A"}, instanceAnswer{id: "A"}, instanceAnswer{id: "B"})
	if got != "B" {
		t.Errorf("herdr_instance = %v, want B", got)
	}
}

func TestEnsureGroupDoesNotBindWhenTheInstanceChangesAcrossNewGroup(t *testing.T) {
	_, report, got := createdNoteInstance(t,
		instanceAnswer{id: "A"}, instanceAnswer{id: "A"}, instanceAnswer{id: "A"}, instanceAnswer{id: "B"})
	if got != "" {
		t.Errorf("herdr_instance = %v, want empty", got)
	}
	found := false
	for _, e := range report.Errors {
		if strings.Contains(e, createdReportMarker) &&
			strings.Contains(e, "the herdr server changed while the workspace was created") {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %q, want the changed-while-creating report", report.Errors)
	}
}

func TestMeasureAroundArms(t *testing.T) {
	ok := func() error { return nil }
	t.Run("after-call error", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		afterBoom := errors.New("afterBoom")
		w.S.Mux = &scriptedMux{Client: w.Mux, answers: []instanceAnswer{{id: "A"}, {err: afterBoom}}}
		got, err := w.S.measureAround("x", ok)
		if err != nil || got.id != "" || !errors.Is(got.err, afterBoom) {
			t.Errorf("measureAround = %+v, %v; want id empty and afterBoom", got, err)
		}
	})
	t.Run("empty answers", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		w.Mux.Instance = ""
		got, err := w.S.measureAround("x", ok)
		if err != nil || got.id != "" || got.err == nil ||
			got.err.Error() != "the multiplexer reported no server instance" {
			t.Errorf("measureAround = %+v, %v; want the no-instance error", got, err)
		}
	})
	t.Run("op error stops the after-call", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		opBoom := errors.New("opBoom")
		got, err := w.S.measureAround("x", func() error { return opBoom })
		if !errors.Is(err, opBoom) || got != (muxInstance{}) {
			t.Errorf("measureAround = %+v, %v; want opBoom", got, err)
		}
		if w.Mux.InstanceCalls != 1 {
			t.Errorf("ServerInstance calls = %d, want 1", w.Mux.InstanceCalls)
		}
		if want := []bool{true}; !slices.Equal(w.Mux.InstanceReuse, want) {
			t.Errorf("InstanceReuse = %v, want %v", w.Mux.InstanceReuse, want)
		}
		// The failed op did not move the resolving call off the next
		// bracket's after-call.
		got, err = w.S.measureAround("x", ok)
		if want := []bool{true, true, false}; !slices.Equal(w.Mux.InstanceReuse, want) {
			t.Errorf("InstanceReuse = %v, want %v", w.Mux.InstanceReuse, want)
		}
		if err != nil || got.id == "" {
			t.Errorf("measureAround = %+v, %v; want a non-empty id", got, err)
		}
	})
	t.Run("after-call never reuses", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		for range 2 {
			if got, err := w.S.measureAround("x", ok); err != nil || got.id == "" {
				t.Fatalf("measureAround = %+v, %v; want a non-empty id", got, err)
			}
		}
		if want := []bool{true, false, true, false}; !slices.Equal(w.Mux.InstanceReuse, want) {
			t.Errorf("InstanceReuse = %v, want %v", w.Mux.InstanceReuse, want)
		}
	})
	t.Run("unbound", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		w.S.MuxEndpoint = ""
		got, err := w.S.measureAround("x", ok)
		if err != nil || got != (muxInstance{}) || w.Mux.InstanceCalls != 0 {
			t.Errorf("measureAround = %+v, %v, calls %d; want zero and no calls", got, err, w.Mux.InstanceCalls)
		}
	})
}

// realCLIWorld is a headless herdr world whose Mux is a real herdr.CLI over a
// RecordingRunner, with `herdr status server` answering running at a fake
// socket file. It returns the world, the runner and the socket path.
func realCLIWorld(t *testing.T) (*world, *process.RecordingRunner, string) {
	t.Helper()
	w := newHerdrWorld(t, worldHeadless())
	p := filepath.Join(t.TempDir(), "herdr.sock")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &process.RecordingRunner{}
	registerStatus(t, r, true, p)
	w.S.Mux = herdr.NewCLI(r, "", map[string]string{}, 2)
	return w, r, p
}

func registerStatus(t *testing.T, r *process.RecordingRunner, running bool, socket string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"running": running, "socket": socket})
	if err != nil {
		t.Fatal(err)
	}
	r.Register([]string{herdr.Bin, "status", "server"}, string(b), 0)
}

func statInstance(t *testing.T, path string) string {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d:%d:%d.%09d", st.Dev, st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
}

func wantStatusCalls(t *testing.T, r *process.RecordingRunner, want int, when string) {
	t.Helper()
	if n := len(r.CallsMatching(herdr.Bin, "status")); n != want {
		t.Fatalf("%s: status ran %d times, want %d", when, n, want)
	}
}

// measureAround over a real herdr.CLI: the first bracket caches the socket
// path, the second's before-call reuses it without asking herdr, and its
// after-call asks herdr again, so a change made by the op is seen.
func TestMeasureAroundWithARealHerdrCLI(t *testing.T) {
	ok := func() error { return nil }
	t.Run("steady server binds the socket identity", func(t *testing.T) {
		w, r, p := realCLIWorld(t)
		want := statInstance(t, p)
		for i := 1; i <= 2; i++ {
			got, err := w.S.measureAround("x", ok)
			if err != nil || got.err != nil || got.id != want {
				t.Fatalf("bracket %d: measureAround = %+v, %v; want id %q", i, got, err, want)
			}
		}
		// Cold first bracket resolves twice; the second reuses the cached path.
		wantStatusCalls(t, r, 3, "after two brackets")
	})
	t.Run("after-call sees a moved path", func(t *testing.T) {
		w, r, p := realCLIWorld(t)
		if got, err := w.S.measureAround("x", ok); err != nil || got.id != statInstance(t, p) {
			t.Fatalf("priming bracket = %+v, %v", got, err)
		}
		q := filepath.Join(t.TempDir(), "moved.sock")
		if err := os.WriteFile(q, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := w.S.measureAround("the op ran", func() error {
			registerStatus(t, r, true, q)
			return nil
		})
		if err != nil || got.id != "" || got.err == nil ||
			got.err.Error() != "the herdr server changed while the op ran" {
			t.Fatalf("measureAround = %+v, %v; want empty id and the changed-while error", got, err)
		}
		wantStatusCalls(t, r, 3, "the before-call reused P; the after-call asked herdr")
	})
	t.Run("after-call sees the server not running", func(t *testing.T) {
		w, r, p := realCLIWorld(t)
		if got, err := w.S.measureAround("x", ok); err != nil || got.id != statInstance(t, p) {
			t.Fatalf("priming bracket = %+v, %v", got, err)
		}
		got, err := w.S.measureAround("x", func() error {
			registerStatus(t, r, false, p) // P is still on disk
			return nil
		})
		if err != nil || got.id != "" || !errors.Is(got.err, errs.ErrHerdr) ||
			got.err.Error() != "herdr status server: the server is not running" {
			t.Fatalf("measureAround = %+v, %v; want empty id and the not-running error", got, err)
		}
		wantStatusCalls(t, r, 3, "the before-call reused P; the after-call asked herdr")
	})
}

func TestInstanceErrorIsSilentWithoutALabelledWorkspace(t *testing.T) {
	silent := func(t *testing.T, report TickReport) {
		t.Helper()
		for _, e := range report.Errors {
			if strings.Contains(e, "could not identify the herdr server instance") {
				t.Errorf("unexpected report %q", e)
			}
		}
	}
	t.Run("no workspace", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		w.Beads.ReadyBeads = nil
		w.Mux.InstanceErr = errors.New("boom")
		silent(t, w.tickAs(rustContext(), nil))
	})
	t.Run("home pane in a workspace", func(t *testing.T) {
		w := newHerdrWorld(t)
		// A labelled workspace exists, so only the home-pane early return
		// keeps findGroup from reporting it.
		if _, err := w.Mux.NewGroup("Rust", w.S.Config.RepoRoot); err != nil {
			t.Fatalf("NewGroup: %v", err)
		}
		w.Beads.ReadyBeads = nil
		w.Mux.InstanceErr = errors.New("boom")
		home := "g1:p1"
		silent(t, w.tickAs(&FleetContext{Domain: "rust", TabBase: "Rust", HomePaneID: &home}, nil))
	})
}
