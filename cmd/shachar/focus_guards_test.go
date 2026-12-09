package main

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// racingClient runs hook once, on the first Unfinished call, to land a
// concurrent focus between the CLI's board read and its write: focus set
// always lists the tracker (for its member count) before its recheck. It
// counts every Unfinished and Subtree call, so a test can pin that the
// recheck reuses the command's one listing.
type racingClient struct {
	*beads.Fake
	hook            func()
	fired           int
	unfinishedCalls int
	subtreeCalls    int
}

func (r *racingClient) Unfinished() ([]beads.Record, error) {
	r.unfinishedCalls++
	if r.fired == 0 {
		r.fired++
		r.hook()
	}
	return r.Fake.Unfinished()
}

func (r *racingClient) Subtree(root string) ([]beads.Record, error) {
	r.subtreeCalls++
	return r.Fake.Subtree(root)
}

func racedFocus(t *testing.T, racerEpic string, argv ...string) (opts options, rc *racingClient, code int, stdout, stderr string) {
	t.Helper()
	return racedFocusSetup(t, nil, racerEpic, argv...)
}

// racedFocusSetup is racedFocus with setup run on the fake before the command.
func racedFocusSetup(t *testing.T, setup func(*beads.Fake), racerEpic string, argv ...string) (opts options, rc *racingClient, code int, stdout, stderr string) {
	t.Helper()
	opts = admissionOptions(t)
	fake := focusDrainFake(t)
	if setup != nil {
		setup(fake)
	}
	rc = &racingClient{Fake: fake}
	rc.hook = func() {
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatalf("buildConfig: %v", err)
		}
		data := map[string]any{"epic": racerEpic, "set_by": "racer", events.FocusSetModeKey: events.FocusSetModeAdd}
		if _, err := store.New(cfg, nil).Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
			t.Fatalf("racer record: %v", err)
		}
	}
	newAdmissionBeads = func(config.Config) beads.Client { return rc }
	code, stdout, stderr = drainCmd(opts, append([]string{"add"}, argv...)...)
	if rc.fired != 1 {
		t.Fatalf("hook fired %d times, want 1", rc.fired)
	}
	return
}

func onlyRacerRecord(t *testing.T, opts options, epic string) {
	t.Helper()
	j := admissionJournal(t, opts)
	if len(j) != 1 || j[0].Event != events.FocusSet || j[0].Data["epic"] != epic || j[0].Data["set_by"] != "racer" {
		t.Fatalf("journal = %#v, want only the racer's focus.set for %s", j, epic)
	}
}

func TestFocusRecheckRefusesRacedOverlap(t *testing.T) {
	for _, tc := range []struct{ name, racer, focus, want string }{
		{"racer adds the parent", "P", "C", "C is beneath drain P" + overlapTail},
		{"racer adds the child", "C", "P", "P contains drain C" + overlapTail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, code, out, errOut := racedFocus(t, tc.racer, tc.focus)
			if code != exitError || out != "" || errOut != tc.want {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
			}
			onlyRacerRecord(t, opts, tc.racer)
		})
	}
	t.Run("racer adds the same epic", func(t *testing.T) {
		opts, _, code, out, errOut := racedFocus(t, "C", "C")
		if code != exitError || out != "" || !strings.HasPrefix(errOut, "C is already a drain (set by racer at ") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		onlyRacerRecord(t, opts, "C")
	})
	t.Run("racer adds a disjoint epic", func(t *testing.T) {
		opts, _, code, out, errOut := racedFocus(t, "A", "C")
		if code != exitOK || errOut != "" || !strings.Contains(out, "2 epic drain(s) are now active (A, C)") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		j := admissionJournal(t, opts)
		if len(j) != 2 || j[0].Data["epic"] != "A" || j[1].Data["epic"] != "C" || j[1].Data[events.FocusSetModeKey] != events.FocusSetModeAdd {
			t.Fatalf("journal = %#v", j)
		}
	})
}

// failingAllowance fails the failOn-th (1-based) recordFocusAllowance call and
// returns a pointer to the call count.
func failingAllowance(t *testing.T, failOn int) *int {
	t.Helper()
	previous := recordFocusAllowance
	calls := 0
	recordFocusAllowance = func(st *store.Store, data map[string]any) (events.Event, error) {
		calls++
		if calls == failOn {
			return events.Event{}, errors.New("boom")
		}
		return previous(st, data)
	}
	t.Cleanup(func() { recordFocusAllowance = previous })
	return &calls
}

func allowFixture(t *testing.T) options {
	t.Helper()
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	fake.ChildrenByParent["A"] = []beads.Record{beads.Bead("inA", "In A"), beads.Bead("inA2", "In A2"), beads.Bead("inA3", "In A3")}
	mustDrain(t, opts, "add", "A")
	return opts
}

func allowedRecords(t *testing.T, opts options) []events.Event {
	t.Helper()
	var got []events.Event
	for _, e := range admissionJournal(t, opts) {
		if e.Event == events.FocusBeadAllowed {
			got = append(got, e)
		}
	}
	return got
}

func TestFocusAllowReportsAPartialWrite(t *testing.T) {
	const line = "cleared inA for unattended work under A; the allowance ends with that drain\n"
	t.Run("second write fails", func(t *testing.T) {
		opts := allowFixture(t)
		calls := failingAllowance(t, 2)
		code, out, errOut := drainCmd(opts, "allow", "inA", "inA2", "inA3")
		want := config.Program + ": boom\n" + config.Program + ": 1 of 3 allowance(s) journaled before the failure; not journaled: inA2, inA3 — re-run `" + config.Program + " drain allow` for those\n"
		if code != exitError || out != line || errOut != want || *calls != 2 {
			t.Fatalf("code=%d stdout=%q stderr=%q calls=%d", code, out, errOut, *calls)
		}
		got := allowedRecords(t, opts)
		if len(got) != 1 || got[0].Data["bead"] != "inA" || got[0].Data[events.FocusAllowedEpicKey] != "A" {
			t.Fatalf("allowed = %#v", got)
		}
	})
	t.Run("first write fails", func(t *testing.T) {
		opts := allowFixture(t)
		calls := failingAllowance(t, 1)
		code, out, errOut := drainCmd(opts, "allow", "inA", "inA2")
		want := config.Program + ": boom\n" + config.Program + ": 0 of 2 allowance(s) journaled before the failure; not journaled: inA, inA2 — re-run `" + config.Program + " drain allow` for those\n"
		if code != exitError || out != "" || errOut != want || *calls != 1 || len(allowedRecords(t, opts)) != 0 {
			t.Fatalf("code=%d stdout=%q stderr=%q calls=%d", code, out, errOut, *calls)
		}
	})
	t.Run("no failure", func(t *testing.T) {
		opts := allowFixture(t)
		calls := failingAllowance(t, 0)
		code, out, errOut := drainCmd(opts, "allow", "inA", "inA2", "inA3")
		want := line +
			"cleared inA2 for unattended work under A; the allowance ends with that drain\n" +
			"cleared inA3 for unattended work under A; the allowance ends with that drain\n"
		if code != exitOK || out != want || errOut != "" || *calls != 3 || len(allowedRecords(t, opts)) != 3 {
			t.Fatalf("code=%d stdout=%q stderr=%q calls=%d", code, out, errOut, *calls)
		}
	})
}

func deepNewEpic(fake *beads.Fake, listed bool) {
	addChain(fake, "a", 40)
	if listed {
		listChain(fake, "a", 40)
	}
	fake.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"), beads.WithField("parent", "a1"))
	if listed {
		fake.ChildrenByParent["a1"] = append(fake.ChildrenByParent["a1"], fake.Records["NEW"])
	}
}

func TestFocusRecheckPastTheWalkBound(t *testing.T) {
	t.Run("raced too-deep, unrelated racer", func(t *testing.T) {
		opts, _, code, out, errOut := racedFocusSetup(t, func(f *beads.Fake) { deepNewEpic(f, false) }, "B", "NEW")
		if code != exitOK || errOut != "" || !strings.Contains(out, "2 epic drain(s) are now active (B, NEW)") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		j := admissionJournal(t, opts)
		if len(j) != 2 || j[0].Data["epic"] != "B" || j[0].Data["set_by"] != "racer" || j[1].Data["epic"] != "NEW" || j[1].Data[events.FocusSetModeKey] != events.FocusSetModeAdd {
			t.Fatalf("journal = %#v", j)
		}
	})
	t.Run("raced too-deep, related racer", func(t *testing.T) {
		opts, rc, code, out, errOut := racedFocusSetup(t, func(f *beads.Fake) { deepNewEpic(f, true) }, "a18", "NEW")
		if code != exitError || out != "" || errOut != "NEW is beneath drain a18"+overlapTail {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		onlyRacerRecord(t, opts, "a18")
		// The recheck's past-the-bound walk reuses the listing the member
		// count already fetched, rather than listing the tracker again.
		if rc.unfinishedCalls != 1 || rc.subtreeCalls != 0 {
			t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", rc.unfinishedCalls, rc.subtreeCalls)
		}
	})
}

func TestFocusRecheckLoadBoardError(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	rc := &racingClient{Fake: fake}
	rc.hook = func() {
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatalf("buildConfig: %v", err)
		}
		// A run directory whose name ScrubName would change makes LoadBoard fail.
		dir := cfg.RunDir("a\tb")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(journal.Path(dir), nil, 0o644); err != nil {
			t.Fatalf("journal: %v", err)
		}
	}
	newAdmissionBeads = func(config.Config) beads.Client { return rc }
	code, out, errOut := drainCmd(opts, "add", "A")
	if rc.fired != 1 {
		t.Fatalf("hook fired %d times, want 1", rc.fired)
	}
	if code != exitError || out != "" || !strings.HasPrefix(errOut, "shachar: store: load board:") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	for _, e := range admissionJournal(t, opts) {
		if e.Event == events.FocusSet {
			t.Fatalf("focus.set journaled: %#v", e)
		}
	}
}

func TestFocusCyclePathRefusals(t *testing.T) {
	epic := func(f *beads.Fake, id, parent string) {
		opts := []beads.BeadOption{beads.WithField("issue_type", "epic")}
		if parent != "" {
			opts = append(opts, beads.WithField("parent", parent))
		}
		f.Records[id] = beads.Bead(id, "Epic "+id, opts...)
	}
	t.Run("beneath", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		epic(fake, "X", "Y")
		epic(fake, "Y", "X")
		epic(fake, "NEW", "X")
		mustDrain(t, opts, "add", "Y")
		expectDrainRefusalText(t, opts, "NEW is beneath drain Y"+overlapTail, "add", "NEW")
	})
	t.Run("contains", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		epic(fake, "X", "Y")
		epic(fake, "Y", "X")
		epic(fake, "NEW", "X")
		epic(fake, "D", "NEW")
		mustDrain(t, opts, "add", "D")
		expectDrainRefusalText(t, opts, "NEW contains drain D"+overlapTail, "add", "NEW")
	})
}

// showCounter counts Show calls per id.
type showCounter struct {
	*beads.Fake
	shows map[string]int
}

func (s *showCounter) Show(id string) (beads.Record, error) {
	s.shows[id]++
	return s.Fake.Show(id)
}

func TestWalkFocusParentsChecksSeenBeforeHit(t *testing.T) {
	fake := beads.NewFake()
	fake.Records["P"] = beads.Bead("P", "P", beads.WithField("parent", "S"))
	client := &showCounter{Fake: fake, shows: map[string]int{}}
	found, failed, err := walkFocusParents(client, beads.Record{ID: "S", Parent: "P"}, func(id string) bool { return id == "S" })
	if found != "" || failed != "" || err != nil {
		t.Fatalf("found=%q failed=%q err=%v", found, failed, err)
	}
	if !reflect.DeepEqual(client.shows, map[string]int{"P": 1}) {
		t.Fatalf("shows = %v, want only P once", client.shows)
	}
}
