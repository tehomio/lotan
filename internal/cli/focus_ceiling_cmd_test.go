package cli

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
)

// ceilingFake seeds epic E with e1 (P1), e2 (P2, blocked by the outside P4
// bead X under O) and e3 (P4, above a P2 ceiling), plus epics A and B with one
// P1 bead each blocked by the outside y. It installs the fake as the focus
// command's tracker.
func ceilingFake(t *testing.T) *beads.Fake {
	t.Helper()
	fake := beads.NewFake()
	for _, e := range []string{"E", "A", "B"} {
		fake.Records[e] = beads.Bead(e, "Epic "+e, beads.WithField("issue_type", "epic"))
	}
	fake.ChildrenByParent["E"] = []beads.Record{
		beads.Bead("e1", "E one", beads.WithPriority(1)),
		beads.Bead("e2", "E two", beads.WithPriority(2), beads.WithBlockedBy("X")),
		beads.Bead("e3", "E three", beads.WithPriority(4)),
	}
	fake.ChildrenByParent["A"] = []beads.Record{beads.Bead("a1", "A one", beads.WithPriority(1), beads.WithBlockedBy("y"))}
	fake.ChildrenByParent["B"] = []beads.Record{beads.Bead("b1", "B one", beads.WithPriority(1), beads.WithBlockedBy("y"))}
	fake.ChildrenByParent["O"] = []beads.Record{
		beads.Bead("X", "Outside X", beads.WithPriority(4), beads.WithLabels([]string{"no-auto"})),
		beads.Bead("y", "Outside y", beads.WithPriority(3), beads.WithLabels([]string{"no-auto"})),
	}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	return fake
}

func jsonOptions(opts options) options {
	opts.json = true
	return opts
}

// lastFocusSet returns the data of the journal's last focus.set.
func lastFocusSet(t *testing.T, opts options) map[string]any {
	t.Helper()
	sets := focusSets(t, opts)
	if len(sets) == 0 {
		t.Fatal("no focus.set journaled")
	}
	return sets[len(sets)-1].Data
}

func wantJSONInt(t *testing.T, data map[string]any, key string, want int) {
	t.Helper()
	if got := fmt.Sprint(data[key]); got != fmt.Sprint(want) {
		t.Fatalf("%s = %v, want %d (data %#v)", key, data[key], want, data)
	}
}

func decodeFocusSet(t *testing.T, raw string) focusSetPayload {
	t.Helper()
	var payload focusSetPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
	return payload
}

func expectNothingJournaled(t *testing.T, opts options, before int, argv ...string) string {
	t.Helper()
	code, out, errOut := drainCmd(opts, argv...)
	if code != exitUsage || out != "" || errOut == "" {
		t.Fatalf("drain %v = %d stdout=%q stderr=%q, want exit 2 with a diagnostic", argv, code, out, errOut)
	}
	if got := len(admissionJournal(t, opts)); got != before {
		t.Fatalf("drain %v journaled %d record(s), want %d", argv, got, before)
	}
	return errOut
}

func TestFocusCeilingRejectsBadValue(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	for _, bad := range []string{"p2", "P2", "P5", "5", "-1", "2.0", "high", ""} {
		t.Run(bad, func(t *testing.T) {
			errOut := expectNothingJournaled(t, opts, 0, "add", "E", "--max-priority", bad)
			if !strings.Contains(errOut, "--max-priority") {
				t.Fatalf("stderr = %q, want it to name --max-priority", errOut)
			}
		})
	}
}

func TestDrainCeilingRejectedOnRemoveAndAllow(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2")
	for _, argv := range [][]string{
		{"remove", "E", "--max-priority", "2"},
		{"allow", "e1", "--max-priority", "2"},
	} {
		errOut := expectNothingJournaled(t, opts, 1, argv...)
		if !strings.Contains(errOut, "--max-priority") {
			t.Fatalf("drain %v stderr = %q", argv, errOut)
		}
	}
}

func TestFocusCeilingAddJournalsMaxPriority(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2", "--note", "why")
	data := lastFocusSet(t, opts)
	wantJSONInt(t, data, events.FocusSetMaxPriorityKey, 2)
	if data[events.FocusSetModeKey] != events.FocusSetModeAdd || data["note"] != "why" || data["trace_id"] == "" || data[events.FocusSetUpdateKey] != nil {
		t.Fatalf("focus.set = %#v", data)
	}
	t.Run("absent without the flag", func(t *testing.T) {
		opts := admissionOptions(t)
		mustDrain(t, opts, "add", "A")
		if data := lastFocusSet(t, opts); hasKey(data, events.FocusSetMaxPriorityKey) || hasKey(data, events.FocusSetUpdateKey) {
			t.Fatalf("ceiling-less focus.set = %#v", data)
		}
	})
}

func hasKey(data map[string]any, key string) bool {
	_, ok := data[key]
	return ok
}

func TestFocusCeilingRefocusJournalsUpdateKeepsAllowances(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2", "--note", "first")
	mustDrain(t, opts, "allow", "X")
	out := mustDrain(t, opts, "add", "E", "--max-priority", "1")
	if !strings.HasSuffix(out, "updated E: ceiling P2 -> P1; allowances kept\n") {
		t.Fatalf("stdout = %q", out)
	}
	data := lastFocusSet(t, opts)
	wantJSONInt(t, data, events.FocusSetMaxPriorityKey, 1)
	if data[events.FocusSetUpdateKey] != true || data[events.FocusSetModeKey] != events.FocusSetModeAdd || data["epic"] != "E" || hasKey(data, "note") {
		t.Fatalf("update focus.set = %#v", data)
	}
	board, err := focusLockStoreFor(t, opts).LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Focuses) != 1 || board.Focuses[0].MaxPriority == nil || *board.Focuses[0].MaxPriority != 1 ||
		!reflect.DeepEqual(board.Focuses[0].Allowed, []string{"X"}) || board.Focuses[0].Note != "first" {
		t.Fatalf("board focuses = %#v", board.Focuses)
	}
}

func TestFocusCeilingRefocusWithoutFlagRemovesCeiling(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2")
	out := mustDrain(t, opts, "add", "E")
	if out != "updated E: ceiling P2 -> none; allowances kept\n" {
		t.Fatalf("stdout = %q", out)
	}
	data := lastFocusSet(t, opts)
	if data[events.FocusSetUpdateKey] != true || hasKey(data, events.FocusSetMaxPriorityKey) {
		t.Fatalf("update focus.set = %#v", data)
	}
	board, err := focusLockStoreFor(t, opts).LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Focuses) != 1 || board.Focuses[0].MaxPriority != nil {
		t.Fatalf("board focuses = %#v", board.Focuses)
	}
}

func TestFocusCeilingRefocusCeilinglessWithoutFlagStillRefused(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E")
	before := admissionJournal(t, opts)
	code, out, errOut := drainCmd(opts, "add", "E")
	if code != exitError || out != "" || !strings.HasPrefix(errOut, "E is already a drain (set by ") ||
		!strings.HasSuffix(errOut, "; `"+config.Program+" drain remove E` ends it\n") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	if after := admissionJournal(t, opts); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed on refusal: %#v -> %#v", before, after)
	}
}

func TestFocusCeilingRefocusWithNoteIsRejected(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2")
	for _, argv := range [][]string{
		{"add", "E", "--max-priority", "1", "--note", "narrow"},
		{"add", "E", "--note", "drop it"},
	} {
		errOut := expectNothingJournaled(t, opts, 1, argv...)
		if !strings.Contains(errOut, "--note applies only when adding a drain") {
			t.Fatalf("drain %v stderr = %q", argv, errOut)
		}
	}
	t.Run("a refused ceiling-less re-focus keeps today's message", func(t *testing.T) {
		opts := admissionOptions(t)
		mustDrain(t, opts, "add", "A")
		code, out, errOut := drainCmd(opts, "add", "A", "--note", "again")
		if code != exitError || out != "" || !strings.HasPrefix(errOut, "A is already a drain (set by ") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		if got := len(admissionJournal(t, opts)); got != 1 {
			t.Fatalf("journal has %d record(s), want 1", got)
		}
	})
}

func TestFocusCeilingPreviewListsOutsideBlockersTextAndJSON(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	out := mustDrain(t, opts, "add", "E", "--max-priority", "2")
	want := "added drain E: Epic E\n" +
		"  3 unfinished bead(s) beneath it join the queue; 1 epic drain(s) are now active (E)\n" +
		"  ceiling P2: 2 within, 1 above the ceiling left untouched, 1 blocker(s) pulled in\n" +
		"    pulled in from outside: X P4 Outside X\n" +
		"  1 of them are labelled no-auto and will NOT be started until you clear each one:\n" +
		"    " + config.Program + " drain allow X\n"
	if out != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", out, want)
	}
	jsonOpts := jsonOptions(admissionOptions(t))
	code, raw, errOut := drainCmd(jsonOpts, "add", "E", "--max-priority", "2")
	if code != exitOK {
		t.Fatalf("drain add --json = %d: %q", code, errOut)
	}
	payload := decodeFocusSet(t, raw)
	four := 4
	wantPayload := focusSetPayload{
		Epic: "E", Unfinished: 3, AwaitingConsent: []string{"X"}, Focuses: []string{"E"},
		MaxPriority: new(int), AboveCeiling: 1, PulledIn: []focusPulledIn{{ID: "X", Title: "Outside X", Priority: &four, Rank: 2}},
	}
	*wantPayload.MaxPriority = 2
	if !reflect.DeepEqual(payload, wantPayload) {
		t.Fatalf("payload = %#v, want %#v", payload, wantPayload)
	}
}

func TestFocusCeilingRefocusPrintsNewCeilingPreview(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "1")
	out := mustDrain(t, opts, "add", "E", "--max-priority", "2")
	want := "  ceiling P2: 2 within, 1 above the ceiling left untouched, 1 blocker(s) pulled in\n" +
		"    pulled in from outside: X P4 Outside X\n" +
		"  1 of them are labelled no-auto and will NOT be started until you clear each one:\n" +
		"    " + config.Program + " drain allow X\n" +
		"updated E: ceiling P1 -> P2; allowances kept\n"
	if out != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", out, want)
	}
	mustDrain(t, opts, "allow", "X")
	code, raw, errOut := drainCmd(jsonOptions(opts), "add", "E", "--max-priority", "3")
	if code != exitOK {
		t.Fatalf("drain add --json = %d: %q", code, errOut)
	}
	payload := decodeFocusSet(t, raw)
	if !payload.Updated || payload.MaxPriority == nil || *payload.MaxPriority != 3 || payload.AboveCeiling != 1 ||
		len(payload.PulledIn) != 1 || payload.PulledIn[0].ID != "X" || payload.PulledIn[0].Rank != 2 ||
		len(payload.AwaitingConsent) != 0 || !reflect.DeepEqual(payload.Focuses, []string{"E"}) {
		t.Fatalf("update payload = %#v", payload)
	}
}

func TestFocusCeilingAddWithoutFlagJSONDefaults(t *testing.T) {
	opts := jsonOptions(admissionOptions(t))
	ceilingFake(t)
	code, raw, errOut := drainCmd(opts, "add", "E")
	if code != exitOK {
		t.Fatalf("drain add --json = %d: %q", code, errOut)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"max_priority": "null", "above_ceiling": "0", "pulled_in": "[]", "updated": "false", "unfinished": "3"} {
		if got := string(keys[key]); got != want {
			t.Fatalf("%s = %s, want %s (%s)", key, got, want, raw)
		}
	}
}

func TestFocusCeilingAllowAcceptsPulledInBead(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2")
	mustDrain(t, opts, "add", "A")
	out := mustDrain(t, opts, "allow", "X")
	if out != "cleared X for unattended work under E; the allowance ends with that drain\n" {
		t.Fatalf("stdout = %q", out)
	}
	j := admissionJournal(t, opts)
	last := j[len(j)-1]
	if last.Event != events.FocusBeadAllowed || last.Data["bead"] != "X" || last.Data[events.FocusAllowedEpicKey] != "E" {
		t.Fatalf("allowance = %#v", last)
	}
	t.Run("a bead no drain pulls in is still refused", func(t *testing.T) {
		before := len(admissionJournal(t, opts))
		code, _, errOut := drainCmd(opts, "allow", "y")
		if code != exitError || errOut != "y is not inside any active drain (E, A)\n" {
			t.Fatalf("code=%d stderr=%q", code, errOut)
		}
		if got := len(admissionJournal(t, opts)); got != before {
			t.Fatalf("journal grew on refusal: %d -> %d", before, got)
		}
	})
}

func TestFocusCeilingAllowRefusesBeadPulledInByTwoDrains(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "A", "--max-priority", "2")
	mustDrain(t, opts, "add", "B", "--max-priority", "2")
	before := len(admissionJournal(t, opts))
	code, out, errOut := drainCmd(opts, "allow", "a1", "y")
	if code != exitError || out != "" || !strings.Contains(errOut, "y is pulled in by more than one drain (A, B)") {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
	}
	if got := len(admissionJournal(t, opts)); got != before {
		t.Fatalf("journal grew on refusal: %d -> %d", before, got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#The text reports show each drain's ceiling
func TestFocusCeilingShowJSON(t *testing.T) {
	opts := admissionOptions(t)
	ceilingFake(t)
	mustDrain(t, opts, "add", "E", "--max-priority", "2")
	mustDrain(t, opts, "add", "A")
	code, raw, errOut := drainCmd(jsonOptions(opts), "list")
	if code != exitOK {
		t.Fatalf("show = %d: %q", code, errOut)
	}
	var drains []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &drains); err != nil || len(drains) != 2 {
		t.Fatalf("show JSON: %v (%s)", err, raw)
	}
	if got := string(drains[0]["max_priority"]); got != "2" {
		t.Fatalf("E max_priority = %s", got)
	}
	if got, ok := drains[1]["max_priority"]; !ok || string(got) != "null" {
		t.Fatalf("A max_priority = %s (present %v)", got, ok)
	}
}
