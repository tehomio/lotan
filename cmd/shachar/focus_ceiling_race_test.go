package main

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/store"
)

// ceilingRacer journals a focus.set for epic from another process's view
// (set_by "racer"), with a ceiling when ceiling is non-nil, or clears it when
// clear is true.
func ceilingRacer(t *testing.T, opts options, epic string, ceiling *int, clear bool) func() {
	return func() {
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatalf("buildConfig: %v", err)
		}
		event, data := events.FocusSet, map[string]any{"epic": epic, "set_by": "racer", events.FocusSetModeKey: events.FocusSetModeAdd}
		if clear {
			event, data = events.FocusCleared, map[string]any{"epic": epic, "reason": "racer", "kind": "cleared"}
		} else if ceiling != nil {
			data[events.FocusSetMaxPriorityKey] = *ceiling
		}
		if _, err := store.New(cfg, nil).Record(config.SchedulerRunID, event, data, events.ActorScheduler); err != nil {
			t.Fatalf("racer record: %v", err)
		}
	}
}

func TestFocusCeilingLockRereadFindsActiveDrain(t *testing.T) {
	three := 3
	run := func(t *testing.T, prior []string, racerCeiling *int, clear bool, argv ...string) (options, int, string, string) {
		t.Helper()
		opts := admissionOptions(t)
		fake := ceilingFake(t)
		if prior != nil {
			mustDrain(t, opts, append([]string{"add"}, prior...)...)
		}
		rc := &racingClient{Fake: fake, hook: ceilingRacer(t, opts, "E", racerCeiling, clear)}
		newAdmissionBeads = func(config.Config) beads.Client { return rc }
		code, out, errOut := drainCmd(opts, append([]string{"add"}, argv...)...)
		if rc.fired != 1 {
			t.Fatalf("racer fired %d times, want 1", rc.fired)
		}
		return opts, code, out, errOut
	}
	t.Run("a raced drain is updated when the flag is given", func(t *testing.T) {
		opts, code, out, errOut := run(t, nil, nil, false, "E", "--max-priority", "2")
		if code != exitOK || !strings.HasSuffix(out, "updated E: ceiling none -> P2; allowances kept\n") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		sets := focusSets(t, opts)
		if len(sets) != 2 || sets[0].Data["set_by"] != "racer" || sets[1].Data[events.FocusSetUpdateKey] != true {
			t.Fatalf("focus.sets = %#v", sets)
		}
	})
	t.Run("a raced drain with a ceiling is updated without the flag", func(t *testing.T) {
		opts, code, out, errOut := run(t, nil, &three, false, "E")
		if code != exitOK || out != "updated E: ceiling P3 -> none; allowances kept\n" {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if data := lastFocusSet(t, opts); data[events.FocusSetUpdateKey] != true || hasKey(data, events.FocusSetMaxPriorityKey) {
			t.Fatalf("update = %#v", data)
		}
	})
	t.Run("refused when neither side has a ceiling", func(t *testing.T) {
		opts, code, out, errOut := run(t, nil, nil, false, "E")
		if code != exitError || out != "" || !strings.HasPrefix(errOut, "E is already a drain (set by racer at ") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		onlyRacerRecord(t, opts, "E")
	})
	t.Run("a drain that ended before the lock takes the add path", func(t *testing.T) {
		opts, code, out, errOut := run(t, []string{"E", "--max-priority", "2"}, nil, true, "E", "--max-priority", "1")
		if code != exitOK || !strings.HasPrefix(out, "added drain E: Epic E\n") || !strings.Contains(out, "ceiling P1:") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		data := lastFocusSet(t, opts)
		wantJSONInt(t, data, events.FocusSetMaxPriorityKey, 1)
		if hasKey(data, events.FocusSetUpdateKey) || data["trace_id"] == nil {
			t.Fatalf("add after the drain ended = %#v", data)
		}
	})
}

// TestFocusCeilingNeverPullsInAnotherDrainsEpic pins that a blocker which is
// another active drain's epic (not only a bead beneath it) stops the pull-in
// walk: the preview does not list it, and --allow does not resolve its
// blockers to the ceiling drain.
func TestFocusCeilingNeverPullsInAnotherDrainsEpic(t *testing.T) {
	opts := jsonOptions(admissionOptions(t))
	fake := ceilingFake(t)
	fake.ChildrenByParent["E"] = append(fake.ChildrenByParent["E"], beads.Bead("e4", "E four", beads.WithPriority(1), beads.WithBlockedBy("A")))
	fake.ChildrenByParent["T"] = []beads.Record{beads.Bead("A", "Epic A", beads.WithField("issue_type", "epic"), beads.WithBlockedBy("z"))}
	fake.ChildrenByParent["O"] = append(fake.ChildrenByParent["O"], beads.Bead("z", "Outside z", beads.WithPriority(3)))
	mustDrain(t, opts, "add", "A")
	code, raw, errOut := drainCmd(opts, "add", "E", "--max-priority", "2")
	if code != exitOK {
		t.Fatalf("drain add = %d: %q", code, errOut)
	}
	payload := decodeFocusSet(t, raw)
	if len(payload.PulledIn) != 1 || payload.PulledIn[0].ID != "X" {
		t.Fatalf("pulled_in = %#v, want only X (A is another drain's epic)", payload.PulledIn)
	}
	code, _, errOut = drainCmd(opts, "allow", "z")
	if code != exitError || !strings.Contains(errOut, "z is not inside any active drain") {
		t.Fatalf("allow z = %d: %q", code, errOut)
	}
}
