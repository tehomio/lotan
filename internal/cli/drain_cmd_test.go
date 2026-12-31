package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/events"
)

// drainOptions returns options whose configuration carries [selection] mode =
// mode; an empty mode leaves it unset, which is the legacy mode.
func drainOptions(t *testing.T, mode string) options {
	t.Helper()
	opts := admissionOptions(t)
	if mode != "" {
		opts.config = filepath.Join(t.TempDir(), "mode.toml")
		if err := os.WriteFile(opts.config, []byte("[selection]\nmode = \""+mode+"\"\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}
	return opts
}

// drainRun drives run with the global flags opts carries, then the command.
func drainRun(opts options, argv ...string) (int, string, string) {
	global := []string{"--repo", opts.repo, "--state-dir", opts.stateDir}
	if opts.config != "" {
		global = append(global, "--config", opts.config)
	}
	if opts.json {
		global = append(global, "--json")
	}
	var stdout, stderr bytes.Buffer
	code := run(append(global, argv...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// drainFake seeds epics A, B and C (C under P), a bead inA under A and inB
// under B, a loose bead solo (P2) and a closed bead gone, and points the
// admission tracker at it.
func drainFake(t *testing.T) *beads.Fake {
	t.Helper()
	fake := beads.NewFake()
	for _, e := range []string{"A", "B", "P"} {
		fake.Records[e] = beads.Bead(e, "Epic "+e, beads.WithField("issue_type", "epic"))
	}
	fake.Records["C"] = beads.Bead("C", "Epic C", beads.WithField("issue_type", "epic"), beads.WithField("parent", "P"))
	fake.Records["inA"] = beads.Bead("inA", "In A", beads.WithField("parent", "A"))
	fake.Records["inB"] = beads.Bead("inB", "In B", beads.WithField("parent", "B"))
	fake.Records["solo"] = beads.Bead("solo", "Loose bead", beads.WithPriority(2))
	fake.Records["gone"] = beads.Bead("gone", "Finished bead")
	fake.Statuses["gone"] = beads.StatusClosed
	fake.ChildrenByParent["A"] = []beads.Record{fake.Records["inA"]}
	fake.ChildrenByParent["B"] = []beads.Record{fake.Records["inB"]}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	return fake
}

// drainEntries is the folded drain list as the journal now reads it.
func drainEntries(t *testing.T, opts options) []drains.Entry {
	t.Helper()
	entries, err := drains.List(focusLockStoreFor(t, opts))
	if err != nil {
		t.Fatalf("drains.List: %v", err)
	}
	return entries
}

func drainEntryIDs(entries []drains.Entry) []string {
	ids := []string{}
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return ids
}

func drainJournalEvents(t *testing.T, opts options, name string) []events.Event {
	t.Helper()
	var out []events.Event
	for _, e := range admissionJournal(t, opts) {
		if e.Event == name {
			out = append(out, e)
		}
	}
	return out
}

// mustDrain runs a drain command that has to succeed.
func mustDrain(t *testing.T, opts options, argv ...string) string {
	t.Helper()
	code, out, errOut := drainRun(opts, append([]string{"drain"}, argv...)...)
	if code != exitOK {
		t.Fatalf("drain %v = %d: %q", argv, code, errOut)
	}
	return out
}

// expectDrainRefusal runs a drain command that has to exit with code and
// change nothing in the journal.
func expectDrainRefusal(t *testing.T, opts options, code int, argv ...string) {
	t.Helper()
	before := admissionJournal(t, opts)
	got, out, _ := drainRun(opts, append([]string{"drain"}, argv...)...)
	if got != code || out != "" {
		t.Fatalf("drain %v = %d stdout=%q, want %d with no stdout", argv, got, out, code)
	}
	if after := admissionJournal(t, opts); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed on refusal of drain %v", argv)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain` manages the drain list
func TestDrainAddEpicThenList(t *testing.T) {
	for _, mode := range []string{"", "drains"} {
		t.Run("mode="+mode, func(t *testing.T) {
			opts := drainOptions(t, mode)
			drainFake(t)
			mustDrain(t, opts, "add", "A", "--max-priority", "2", "--note", "first")
			mustDrain(t, opts, "add", "B")
			sets := drainJournalEvents(t, opts, events.FocusSet)
			if len(sets) != 2 || sets[0].Data["epic"] != "A" || fmt.Sprint(sets[0].Data[events.FocusSetMaxPriorityKey]) != "2" || sets[1].Data["epic"] != "B" {
				t.Fatalf("focus.set events = %+v", sets)
			}
			entries := drainEntries(t, opts)
			if len(entries) != 2 || entries[0].Kind != drains.KindEpic || entries[0].MaxPriority == nil || *entries[0].MaxPriority != 2 || entries[0].Note != "first" || entries[1].MaxPriority != nil {
				t.Fatalf("entries = %+v", entries)
			}
			text := mustDrain(t, opts, "list")
			if lines := strings.Split(strings.TrimSpace(text), "\n"); len(lines) != 2 || lines[0] != "A [epic] ceiling P2 first" || lines[1] != "B [epic] ceiling none" {
				t.Fatalf("list text = %q", text)
			}
			opts.json = true
			var listed []map[string]any
			if err := json.Unmarshal([]byte(mustDrain(t, opts, "list")), &listed); err != nil {
				t.Fatalf("list --json: %v", err)
			}
			if len(listed) != 2 || listed[0]["id"] != "A" || listed[0]["kind"] != "epic" || listed[0]["max_priority"] != float64(2) || listed[0]["note"] != "first" || listed[0]["set_at"] == "" || listed[1]["max_priority"] != nil {
				t.Fatalf("list json = %+v", listed)
			}
		})
	}
}

func TestDrainListEmpty(t *testing.T) {
	opts := drainOptions(t, "drains")
	drainFake(t)
	if out := mustDrain(t, opts, "list"); strings.Count(out, "\n") != 1 {
		t.Fatalf("empty list text = %q", out)
	}
	opts.json = true
	if out := mustDrain(t, opts, "list"); strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty list json = %q", out)
	}
}

func TestDrainAddOneBeadInDrainsMode(t *testing.T) {
	opts := drainOptions(t, "drains")
	drainFake(t)
	out := mustDrain(t, opts, "add", "solo", "--note", "why")
	if !strings.Contains(out, "solo") {
		t.Fatalf("add output = %q", out)
	}
	sets := drainJournalEvents(t, opts, events.FocusSet)
	if len(sets) != 1 || sets[0].Data["epic"] != "solo" || sets[0].Data[events.FocusSetDrainKindKey] != events.FocusSetDrainKindBead {
		t.Fatalf("focus.set events = %+v", sets)
	}
	entries := drainEntries(t, opts)
	if len(entries) != 1 || entries[0].ID != "solo" || entries[0].Kind != drains.KindBead || entries[0].MaxPriority != nil || entries[0].Note != "why" {
		t.Fatalf("entries = %+v", entries)
	}
	if text := mustDrain(t, opts, "list"); !strings.HasPrefix(text, "solo [bead] ceiling none") {
		t.Fatalf("list text = %q", text)
	}
}

func TestDrainAddOneBeadRefusals(t *testing.T) {
	t.Run("under an active drain", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "A")
		expectDrainRefusal(t, opts, exitError, "add", "inA")
		if got := drainEntryIDs(drainEntries(t, opts)); !reflect.DeepEqual(got, []string{"A"}) {
			t.Fatalf("entries = %v", got)
		}
	})
	t.Run("with a ceiling", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		expectDrainRefusal(t, opts, exitUsage, "add", "solo", "--max-priority", "1")
	})
	t.Run("closed", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		expectDrainRefusal(t, opts, exitError, "add", "gone")
	})
	t.Run("already a drain", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "solo")
		expectDrainRefusal(t, opts, exitError, "add", "solo")
	})
	t.Run("tracker failure", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.ShowErrors = map[string]error{"solo": os.ErrNotExist}
		expectDrainRefusal(t, opts, exitError, "add", "solo")
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain` manages the drain list
func TestDrainRemoveEachKind(t *testing.T) {
	opts := drainOptions(t, "drains")
	drainFake(t)
	mustDrain(t, opts, "add", "A")
	mustDrain(t, opts, "add", "solo")
	mustDrain(t, opts, "remove", "A", "--note", "done here")
	if got := drainEntryIDs(drainEntries(t, opts)); !reflect.DeepEqual(got, []string{"solo"}) {
		t.Fatalf("entries after removing the epic = %v", got)
	}
	cleared := drainJournalEvents(t, opts, events.FocusCleared)
	if len(cleared) != 1 || cleared[0].Data["epic"] != "A" || cleared[0].Data["reason"] != "done here" {
		t.Fatalf("focus.cleared events = %+v", cleared)
	}
	expectDrainRefusal(t, opts, exitError, "remove", "A")
	expectDrainRefusal(t, opts, exitUsage, "remove")
	mustDrain(t, opts, "remove", "solo")
	if got := drainEntries(t, opts); len(got) != 0 {
		t.Fatalf("entries after removing the bead = %+v", got)
	}
	expectDrainRefusal(t, opts, exitError, "remove", "solo")
}

func TestDrainUsageErrors(t *testing.T) {
	opts := drainOptions(t, "drains")
	drainFake(t)
	for _, argv := range [][]string{
		{},
		{"bogus"},
		{"add"},
		{"add", "A", "B"},
		{"add", "A", "--max-priority", "9"},
		{"add", "A", "--nope"},
		{"list", "extra"},
		{"status", "A", "B"},
	} {
		expectDrainRefusal(t, opts, exitUsage, argv...)
	}
	if code, out, _ := drainRun(opts, "drain", "--help"); code != exitOK || out == "" {
		t.Fatalf("drain --help = %d stdout=%q", code, out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`lotan focus` is removed
func TestFocusIsRemovedInEveryMode(t *testing.T) {
	for _, tc := range []struct {
		mode string
		argv []string
		code int
		want bool
	}{
		{"drains", []string{"focus"}, exitUsage, false},
		{"drains", []string{"focus", "A"}, exitUsage, false},
		{"drains", []string{"focus", "--nope"}, exitUsage, false},
		// An unset mode resolves to drains.
		{"", []string{"focus"}, exitUsage, false},
		{"", []string{"focus", "A"}, exitUsage, false},
	} {
		t.Run(tc.mode+"/"+strings.Join(tc.argv, " "), func(t *testing.T) {
			opts := drainOptions(t, tc.mode)
			drainFake(t)
			code, _, errOut := drainRun(opts, tc.argv...)
			if code != tc.code {
				t.Fatalf("exit = %d, want %d: %q", code, tc.code, errOut)
			}
			if got := strings.Contains(errOut, "focus is deprecated"); got != tc.want {
				t.Fatalf("notice printed = %v, want %v: %q", got, tc.want, errOut)
			}
			if want := "lotan: focus was removed; use lotan drain (add|remove|list|status|allow)\n"; errOut != want {
				t.Fatalf("stderr = %q, want %q", errOut, want)
			}
		})
	}
}

func TestFocusAliasSuppressesTheNoticeOnAConfigLoadError(t *testing.T) {
	opts := options{repo: t.TempDir(), config: filepath.Join(t.TempDir(), "missing.toml")}
	var stderr bytes.Buffer
	handler := focusAlias(opts, &stderr, func([]string) int { return exitError })
	if code := handler(nil); code != exitError || stderr.Len() != 0 {
		t.Fatalf("alias = %d stderr=%q", code, stderr.String())
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain allow` releases a `no-auto` bead inside an epic drain
func TestDrainAllow(t *testing.T) {
	allowed := func(t *testing.T, opts options) [][2]string {
		t.Helper()
		var out [][2]string
		for _, e := range drainJournalEvents(t, opts, events.FocusBeadAllowed) {
			out = append(out, [2]string{e.Data["bead"].(string), e.Data[events.FocusAllowedEpicKey].(string)})
		}
		return out
	}
	for _, mode := range []string{"", "drains"} {
		t.Run("mode="+mode, func(t *testing.T) {
			opts := drainOptions(t, mode)
			drainFake(t)
			mustDrain(t, opts, "add", "A")
			mustDrain(t, opts, "allow", "inA", "--note", "reviewed")
			events1 := drainJournalEvents(t, opts, events.FocusBeadAllowed)
			if got := allowed(t, opts); !reflect.DeepEqual(got, [][2]string{{"inA", "A"}}) || events1[0].Data["note"] != "reviewed" || events1[0].Data["set_by"] == "" {
				t.Fatalf("focus.bead_allowed events = %+v", events1)
			}
			if entries := drainEntries(t, opts); len(entries) != 1 || !reflect.DeepEqual(entries[0].Allowed, []string{"inA"}) {
				t.Fatalf("folded allowances = %+v", entries)
			}
		})
	}
	t.Run("two beads under two drains", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "A")
		mustDrain(t, opts, "add", "B")
		mustDrain(t, opts, "allow", "inB", "inA")
		if got := allowed(t, opts); !reflect.DeepEqual(got, [][2]string{{"inB", "B"}, {"inA", "A"}}) {
			t.Fatalf("focus.bead_allowed events = %v", got)
		}
	})
	t.Run("refusals write no event", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		expectDrainRefusal(t, opts, exitError, "allow", "inA")
		mustDrain(t, opts, "add", "A")
		expectDrainRefusal(t, opts, exitError, "allow", "inB")
		expectDrainRefusal(t, opts, exitError, "allow", "inA", "inB")
		expectDrainRefusal(t, opts, exitUsage, "allow")
		expectDrainRefusal(t, opts, exitUsage, "allow", "inA", "--max-priority", "1")
		expectDrainRefusal(t, opts, exitUsage, "allow", "inA", "--clear")
		if got := allowed(t, opts); len(got) != 0 {
			t.Fatalf("allowances journaled: %v", got)
		}
	})
	t.Run("a tracker failure writes no event", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		mustDrain(t, opts, "add", "A")
		fake.UnfinishedErr = os.ErrDeadlineExceeded
		expectDrainRefusal(t, opts, exitError, "allow", "inA")
	})
}

// ifAbsentSkip runs `drain add --if-absent argv...`, which has to exit 0 and
// write nothing to the journal, and returns its streams.
func ifAbsentSkip(t *testing.T, opts options, argv ...string) (string, string) {
	t.Helper()
	before := admissionJournal(t, opts)
	code, out, errOut := drainRun(opts, append([]string{"drain", "add", "--if-absent"}, argv...)...)
	if code != exitOK {
		t.Fatalf("drain add --if-absent %v = %d: %q", argv, code, errOut)
	}
	if after := admissionJournal(t, opts); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed on a skip of drain add --if-absent %v", argv)
	}
	return out, errOut
}

func skipPayload(t *testing.T, out string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("json output %q: %v", out, err)
	}
	return payload
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain add --if-absent` enrolls safely and idempotently
func TestDrainAddIfAbsentEpic(t *testing.T) {
	t.Run("adds, with the output of a plain add", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		out := mustDrain(t, opts, "add", "--if-absent", "A", "--max-priority", "2", "--note", "n")
		if !strings.HasPrefix(out, "added drain A: Epic A\n") {
			t.Fatalf("text = %q", out)
		}
		entries := drainEntries(t, opts)
		if len(entries) != 1 || entries[0].ID != "A" || entries[0].MaxPriority == nil || *entries[0].MaxPriority != 2 || entries[0].Note != "n" {
			t.Fatalf("entries = %+v", entries)
		}
		opts.json = true
		payload := skipPayload(t, mustDrain(t, opts, "add", "--if-absent", "B"))
		if payload["epic"] != "B" || payload["unfinished"] != float64(1) {
			t.Fatalf("payload = %+v", payload)
		}
		if _, ok := payload["skipped"]; ok {
			t.Fatalf("an add must not carry skipped: %+v", payload)
		}
	})
	t.Run("already drained keeps the existing ceiling", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "A", "--max-priority", "1", "--note", "first")
		out, errOut := ifAbsentSkip(t, opts, "A", "--max-priority", "3")
		if want := "skipped drain A: already an active drain (existing ceiling and allowances preserved)\n"; out != want || errOut != "" {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
		if e := drainEntries(t, opts); len(e) != 1 || e[0].MaxPriority == nil || *e[0].MaxPriority != 1 || e[0].Note != "first" {
			t.Fatalf("entries = %+v", e)
		}
		opts.json = true
		out, _ = ifAbsentSkip(t, opts, "A")
		payload := skipPayload(t, out)
		if payload["skipped"] != true || payload["skip_reason"] != "already-drained" || payload["epic"] != "A" || payload["max_priority"] != float64(1) {
			t.Fatalf("payload = %+v", payload)
		}
	})
	t.Run("beneath an active parent drain", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.ChildrenByParent["P"] = []beads.Record{fake.Records["C"]}
		mustDrain(t, opts, "add", "P")
		out, errOut := ifAbsentSkip(t, opts, "C")
		if want := "skipped drain C: already covered by active parent drain P\n"; out != want || errOut != "" {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
		opts.json = true
		out, _ = ifAbsentSkip(t, opts, "C")
		if payload := skipPayload(t, out); payload["skipped"] != true || payload["skip_reason"] != "beneath-active-drain" {
			t.Fatalf("payload = %+v", payload)
		}
	})
	t.Run("containing an active drain warns on stderr", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.Records["inC"] = beads.Bead("inC", "In C", beads.WithField("parent", "C"))
		fake.ChildrenByParent["C"] = []beads.Record{fake.Records["inC"]}
		fake.ChildrenByParent["P"] = []beads.Record{fake.Records["C"]}
		mustDrain(t, opts, "add", "C")
		out, errOut := ifAbsentSkip(t, opts, "P")
		if want := "warning: skipped drain P: contains active drain C — run `lotan drain add P` manually once C finishes\n"; out != "" || errOut != want {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
		opts.json = true
		out, errOut = ifAbsentSkip(t, opts, "P")
		if payload := skipPayload(t, out); payload["skipped"] != true || payload["skip_reason"] != "contains-active-drain" || !strings.HasPrefix(errOut, "warning: skipped drain P") {
			t.Fatalf("payload = %+v stderr = %q", payload, errOut)
		}
	})
	t.Run("no unfinished children warns on stderr", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		out, errOut := ifAbsentSkip(t, opts, "P")
		if want := "warning: skipped drain P: no unfinished child beads\n"; out != "" || errOut != want {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
		opts.json = true
		out, _ = ifAbsentSkip(t, opts, "P")
		if payload := skipPayload(t, out); payload["skipped"] != true || payload["skip_reason"] != "no-unfinished-children" {
			t.Fatalf("payload = %+v", payload)
		}
	})
	t.Run("errors still exit 2", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		fake.Records["done"] = beads.Bead("done", "Done epic", beads.WithField("issue_type", "epic"))
		fake.Statuses["done"] = beads.StatusClosed
		expectDrainRefusal(t, opts, exitError, "add", "--if-absent", "done")
		// A tracker failure inside drains.EnsureEpic (the unfinished listing).
		fake.UnfinishedErr = os.ErrDeadlineExceeded
		expectDrainRefusal(t, opts, exitError, "add", "--if-absent", "A")
	})
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain add --if-absent` enrolls safely and idempotently
func TestDrainAddIfAbsentOneBead(t *testing.T) {
	t.Run("adds", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		if out := mustDrain(t, opts, "add", "--if-absent", "solo"); !strings.HasPrefix(out, "added one-bead drain solo (P2)") {
			t.Fatalf("text = %q", out)
		}
	})
	t.Run("already drained is a skip", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "solo")
		out, errOut := ifAbsentSkip(t, opts, "solo")
		if want := "skipped drain solo: already an active drain\n"; out != want || errOut != "" {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
		opts.json = true
		out, _ = ifAbsentSkip(t, opts, "solo")
		if payload := skipPayload(t, out); payload["skipped"] != true || payload["skip_reason"] != "already-drained" {
			t.Fatalf("payload = %+v", payload)
		}
	})
	t.Run("under an active drain is a skip", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		drainFake(t)
		mustDrain(t, opts, "add", "A")
		out, errOut := ifAbsentSkip(t, opts, "inA")
		if want := "skipped drain inA: already covered by active drain A\n"; out != want || errOut != "" {
			t.Fatalf("stdout = %q stderr = %q", out, errOut)
		}
	})
	t.Run("keeps every other refusal", func(t *testing.T) {
		opts := drainOptions(t, "drains")
		fake := drainFake(t)
		// An error from inside drains.Add that is neither skip sentinel: the
		// parent walk fails on a tracker error.
		fake.Records["orphan"] = beads.Bead("orphan", "Orphan", beads.WithField("parent", "X"))
		fake.ShowErrors = map[string]error{"X": os.ErrNotExist}
		expectDrainRefusal(t, opts, exitError, "add", "--if-absent", "orphan")
	})
}
