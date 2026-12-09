package scheduler

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
)

var mintHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

const (
	mintFocusTrace = "0123456789abcdef0123456789abcdef"
	mintPrevTrace  = "fedcba9876543210fedcba9876543210"
	mintPrevSpan   = "0011223344556677"
)

// mintScheduler is a scheduler ready to start() a bead with no worktree.
func mintScheduler(t *testing.T) *Scheduler {
	t.Helper()
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false
	return s
}

// mintTree registers root(epic) <- cap(epic) <- task, plus a standalone bead.
func mintTree(t *testing.T, s *Scheduler) {
	t.Helper()
	fb := mustFakeBeads(t, s)
	fb.Records = map[string]beads.Record{
		"tevel-root":  {ID: "tevel-root", Title: "root", IssueType: "epic"},
		"tevel-cap":   {ID: "tevel-cap", Title: "cap", IssueType: "epic", Parent: "tevel-root"},
		"tevel-task":  {ID: "tevel-task", Title: "task", IssueType: "task", Parent: "tevel-cap"},
		"tevel-loose": {ID: "tevel-loose", Title: "loose", IssueType: "task"},
		"tevel-badp":  {ID: "tevel-badp", Title: "badp", IssueType: "task", Parent: "Bad Id"},
		// A real, epic-typed record: only epicsFor's SafeToken check can reject it.
		"Bad Id": {ID: "Bad Id", Title: "bad", IssueType: "epic"},
	}
}

func mintStartBead(t *testing.T, s *Scheduler, id string) map[string]any {
	t.Helper()
	return mintStartBeadIn(t, s, id, "")
}

// mintStartBeadIn starts id as picked by the drain on focusEpic ("" for none).
func mintStartBeadIn(t *testing.T, s *Scheduler, id, focusEpic string) map[string]any {
	t.Helper()
	ok, err := s.start(selection.Candidate{BeadID: id, Title: "t", FocusEpic: focusEpic}, singleTabPlacer(s, "2"), "rust", &TickReport{})
	if err != nil || !ok {
		t.Fatalf("start %s = (%v, %v), want ok", id, ok, err)
	}
	claimed := findEvent(readJournal(t, s, id), events.RunClaimed)
	if claimed == nil {
		t.Fatalf("no run.claimed for %s", id)
	}
	return claimed.Data
}

func mintSetFocus(t *testing.T, s *Scheduler, data map[string]any) {
	t.Helper()
	if _, err := s.Store.Record(config.SchedulerRunID, events.FocusSet, data, events.ActorScheduler); err != nil {
		t.Fatalf("record focus.set: %v", err)
	}
}

func mintAbsent(t *testing.T, data map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, ok := data[k]; ok {
			t.Errorf("run.claimed has %q = %v, want it absent", k, v)
		}
	}
}

func TestClaimJournalsNearestAndRootEpic(t *testing.T) {
	t.Run("no focus", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		d := mintStartBead(t, s, "tevel-task")
		if d["epic"] != "tevel-cap" || d["epic_root"] != "tevel-root" {
			t.Errorf("epic/epic_root = %v/%v, want tevel-cap/tevel-root", d["epic"], d["epic_root"])
		}
		if tid, _ := d["trace_id"].(string); !mintHex32.MatchString(tid) {
			t.Errorf("trace_id = %v", d["trace_id"])
		}
	})
	t.Run("focus overrides the root", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-third", "set_by": "t", "note": "n", "trace_id": mintFocusTrace})
		d := mintStartBeadIn(t, s, "tevel-task", "tevel-third")
		if d["epic"] != "tevel-cap" || d["epic_root"] != "tevel-third" {
			t.Errorf("epic/epic_root = %v/%v, want tevel-cap/tevel-third", d["epic"], d["epic_root"])
		}
	})
	t.Run("no epic ancestor", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintAbsent(t, mintStartBead(t, s, "tevel-loose"), "epic", "epic_root")
	})
	t.Run("show failing", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mustFakeBeads(t, s).ReadError = errs.Beadsf("bd is down")
		d := mintStartBead(t, s, "tevel-task")
		if tid, _ := d["trace_id"].(string); !mintHex32.MatchString(tid) {
			t.Errorf("trace_id = %v, want 32 hex", d["trace_id"])
		}
		mintAbsent(t, d, "epic", "epic_root")
	})
	t.Run("unsafe parent id", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintAbsent(t, mintStartBead(t, s, "tevel-badp"), "epic", "epic_root")
	})
	t.Run("show failing under a focus yields no root either", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-third", "trace_id": mintFocusTrace})
		mustFakeBeads(t, s).ReadError = errs.Beadsf("bd is down")
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-third"), "epic", "epic_root")
	})
	t.Run("show failing mid-chain drops every epic key", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		s.Beads = &mintShowFailing{Client: s.Beads, failID: "tevel-root"}
		d := mintStartBead(t, s, "tevel-task")
		if tid, _ := d["trace_id"].(string); !mintHex32.MatchString(tid) {
			t.Errorf("trace_id = %v, want 32 hex", d["trace_id"])
		}
		mintAbsent(t, d, "epic", "epic_root")
	})
	t.Run("show failing mid-chain under a focus drops the focus root", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-third", "trace_id": mintFocusTrace})
		s.Beads = &mintShowFailing{Client: s.Beads, failID: "tevel-root"}
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-third"), "epic", "epic_root")
	})
	t.Run("unsafe bead id", func(t *testing.T) {
		s := mintScheduler(t)
		fb := mustFakeBeads(t, s)
		fb.Records = map[string]beads.Record{
			"tevel-cap": {ID: "tevel-cap", IssueType: "epic"},
			"Bad Id":    {ID: "Bad Id", IssueType: "task", Parent: "tevel-cap"},
		}
		if e, r := s.epicsFor("Bad Id", ""); e != "" || r != "" {
			t.Errorf("epicsFor(unsafe bead) = %q/%q, want empty", e, r)
		}
		if e, r := s.epicsFor("Bad Id", "tevel-third"); e != "" || r != "" {
			t.Errorf("epicsFor(unsafe bead, focus) = %q/%q, want empty", e, r)
		}
		if e, r := s.epicsFor("tevel-cap", ""); e != "" || r != "" {
			t.Errorf("epicsFor(parentless epic) = %q/%q, want empty (control)", e, r)
		}
	})
	t.Run("non-epic ancestors are skipped and issue_type is case-insensitive", func(t *testing.T) {
		s := mintScheduler(t)
		fb := mustFakeBeads(t, s)
		fb.Records = map[string]beads.Record{
			"tevel-leaf": {ID: "tevel-leaf", IssueType: "task", Parent: "tevel-feat"},
			"tevel-feat": {ID: "tevel-feat", IssueType: "feature", Parent: "tevel-mc"},
			"tevel-mc":   {ID: "tevel-mc", IssueType: "Epic", Parent: "tevel-root"},
			"tevel-root": {ID: "tevel-root", IssueType: " EPIC ", Parent: "tevel-top"},
			"tevel-top":  {ID: "tevel-top", IssueType: "feature"},
		}
		d := mintStartBead(t, s, "tevel-leaf")
		if d["epic"] != "tevel-mc" || d["epic_root"] != "tevel-root" {
			t.Errorf("epic/epic_root = %v/%v, want tevel-mc/tevel-root", d["epic"], d["epic_root"])
		}
	})
	t.Run("unsafe focus epic", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "Bad Id", "trace_id": mintFocusTrace})
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "Bad Id"), "epic", "epic_root")
	})
	t.Run("chain over the level bound keeps what was found", func(t *testing.T) {
		s := mintScheduler(t)
		fb := mustFakeBeads(t, s)
		fb.Records = map[string]beads.Record{}
		// leaf -> p1 (epic) -> p2 ... -> p20; only p1..p16 are walked.
		fb.Records["tevel-leaf"] = beads.Record{ID: "tevel-leaf", IssueType: "task", Parent: "tevel-p1"}
		for i := 1; i <= 20; i++ {
			id := "tevel-p" + itoa(i)
			rec := beads.Record{ID: id, IssueType: "epic"}
			if i < 20 {
				rec.Parent = "tevel-p" + itoa(i+1)
			}
			fb.Records[id] = rec
		}
		d := mintStartBead(t, s, "tevel-leaf")
		if d["epic"] != "tevel-p1" || d["epic_root"] != "tevel-p16" {
			t.Errorf("epic/epic_root = %v/%v, want tevel-p1/tevel-p16", d["epic"], d["epic_root"])
		}
	})
}

// mintShowFailing fails Show for exactly one bead id and delegates the rest.
type mintShowFailing struct {
	beads.Client
	failID string
}

func (m *mintShowFailing) Show(id string) (beads.Record, error) {
	if id == m.failID {
		return beads.Record{}, errs.Beadsf("show %s failed", id)
	}
	return m.Client.Show(id)
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

func TestClaimUnderFocusCarriesFocusKeys(t *testing.T) {
	t.Run("traced focus", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})
		d := mintStartBeadIn(t, s, "tevel-task", "tevel-cap")
		if d["focus_epic"] != "tevel-cap" || d["focus_trace_id"] != mintFocusTrace {
			t.Errorf("focus keys = %v/%v", d["focus_epic"], d["focus_trace_id"])
		}
	})
	t.Run("focus without trace id", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap"})
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-cap"), "focus_epic", "focus_trace_id")
	})
	t.Run("focus with invalid trace id", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": "nothex"})
		mintAbsent(t, mintStartBeadIn(t, s, "tevel-task", "tevel-cap"), "focus_epic", "focus_trace_id")
	})
	t.Run("no focus", func(t *testing.T) {
		s := mintScheduler(t)
		mintTree(t, s)
		mintAbsent(t, mintStartBead(t, s, "tevel-task"), "focus_epic", "focus_trace_id")
	})
	t.Run("re-set focus uses the latest trace id", func(t *testing.T) {
		const later = "aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb"
		s := mintScheduler(t)
		mintTree(t, s)
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})
		mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": later})
		d := mintStartBeadIn(t, s, "tevel-task", "tevel-cap")
		if d["focus_epic"] != "tevel-cap" || d["focus_trace_id"] != later {
			t.Errorf("focus keys = %v/%v, want tevel-cap/%s", d["focus_epic"], d["focus_trace_id"], later)
		}
	})
}

func TestReviveMintsALinkedTraceFromTheSameJournal(t *testing.T) {
	s := mintScheduler(t)
	mintTree(t, s)
	claim := mintStartBeadIn(t, s, "tevel-task", "tevel-cap")
	T, _ := claim["trace_id"].(string)
	if !mintHex32.MatchString(T) {
		t.Fatalf("claim trace_id = %q", T)
	}
	board := model.Board{Runs: map[string]model.RunState{"tevel-task": {
		RunID: "tevel-task", BeadID: "tevel-task", Title: "x",
		Lifecycle: model.LifecycleRunning, Lost: true, Worktree: "/existing/wt",
	}}}
	tab := multiplexer.TabID("2")
	report := &TickReport{}
	if err := s.revive(board, singleTabPlacer(s, tab), report); err != nil {
		t.Fatalf("revive: %v", err)
	}
	revived := findEvent(readJournal(t, s, "tevel-task"), events.RunRevived)
	if revived == nil {
		t.Fatalf("no run.revived; report = %+v", report)
	}
	d := revived.Data
	if tid, _ := d["trace_id"].(string); !mintHex32.MatchString(tid) || tid == T {
		t.Errorf("revived trace_id = %v, want 32-hex != %s", d["trace_id"], T)
	}
	tid, _ := telemetryTraceID(T)
	if d["prev_trace_id"] != T {
		t.Errorf("prev_trace_id = %v, want %s", d["prev_trace_id"], T)
	}
	if want := telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String(); d["prev_span_id"] != want {
		t.Errorf("prev_span_id = %v, want %s", d["prev_span_id"], want)
	}
	if d["epic"] != claim["epic"] || d["epic_root"] != claim["epic_root"] || d["epic"] != "tevel-cap" {
		t.Errorf("epic keys = %v/%v, want the claim's %v/%v", d["epic"], d["epic_root"], claim["epic"], claim["epic_root"])
	}
}

func TestSecondReviveCopiesEpicsFromTheLatestOpening(t *testing.T) {
	s := mintScheduler(t)
	mintTree(t, s)
	mintStartBeadIn(t, s, "tevel-task", "tevel-cap")
	board := model.Board{Runs: map[string]model.RunState{"tevel-task": {
		RunID: "tevel-task", BeadID: "tevel-task", Title: "x",
		Lifecycle: model.LifecycleRunning, Lost: true, Worktree: "/existing/wt",
	}}}
	tab := multiplexer.TabID("2")
	if err := s.revive(board, singleTabPlacer(s, tab), &TickReport{}); err != nil {
		t.Fatalf("first revive: %v", err)
	}
	first := findEvent(readJournal(t, s, "tevel-task"), events.RunRevived)
	if first == nil {
		t.Fatal("no first run.revived")
	}
	// A later opening record carries a different epic than the original claim.
	second := map[string]any{}
	for k, v := range first.Data {
		second[k] = v
	}
	second["trace_id"] = telemetry.NewTraceID().String()
	second["epic"], second["epic_root"] = "tevel-other", "tevel-otherroot"
	if _, err := s.Store.Record("tevel-task", events.RunRevived, second, events.ActorScheduler); err != nil {
		t.Fatalf("record second opening: %v", err)
	}
	if err := s.revive(board, singleTabPlacer(s, tab), &TickReport{}); err != nil {
		t.Fatalf("second revive: %v", err)
	}
	var last *events.Event
	records := readJournal(t, s, "tevel-task")
	for i := range records {
		if records[i].Event == events.RunRevived {
			last = &records[i]
		}
	}
	if last == nil || last.Seq == first.Seq {
		t.Fatalf("no new run.revived after the second revive")
	}
	if last.Data["epic"] != "tevel-other" || last.Data["epic_root"] != "tevel-otherroot" {
		t.Errorf("epic keys = %v/%v, want the latest opening's tevel-other/tevel-otherroot", last.Data["epic"], last.Data["epic_root"])
	}
}

func TestAdoptMintsATraceID(t *testing.T) {
	s := mintScheduler(t)
	mintTree(t, s)
	pane := multiplexer.PaneInfo{PaneID: "terminal_7", TabID: "2", Title: "tevel-task"}
	if err := s.adopt("tevel-task", pane, nil, "rust", &TickReport{}); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	records := readJournal(t, s, "tevel-task")
	claimed := findEvent(records, events.RunClaimed)
	if claimed == nil {
		t.Fatal("no run.claimed")
	}
	if tid, _ := claimed.Data["trace_id"].(string); !mintHex32.MatchString(tid) {
		t.Errorf("trace_id = %v, want 32 hex", claimed.Data["trace_id"])
	}
	if claimed.Data["epic"] != "tevel-cap" {
		t.Errorf("epic = %v, want tevel-cap", claimed.Data["epic"])
	}
	if adopted := findEvent(records, events.RunAdopted); adopted == nil {
		t.Fatal("no run.adopted")
	} else if _, ok := adopted.Data["trace_id"]; ok {
		t.Error("run.adopted must mint nothing")
	}
}

func mintWriteArchive(t *testing.T, s *Scheduler, runID string, extra map[string]any) {
	t.Helper()
	dir, err := archive.Plan(s.Config.ArchiveDir(), runID, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.WriteSummaryWith(dir, model.RunState{RunID: runID, BeadID: runID}, extra); err != nil {
		t.Fatalf("write summary: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, archive.SummaryFilename)); err != nil {
		t.Fatalf("summary not written: %v", err)
	}
}

func TestClaimLinksThePreviousArchivedSession(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		s := mintScheduler(t)
		mintWriteArchive(t, s, "tevel-task", map[string]any{summaryTraceIDKey: mintPrevTrace, summaryRootSpanIDKey: mintPrevSpan})
		d := mintStartBead(t, s, "tevel-task")
		if d["prev_trace_id"] != mintPrevTrace || d["prev_span_id"] != mintPrevSpan {
			t.Errorf("prev keys = %v/%v, want %s/%s", d["prev_trace_id"], d["prev_span_id"], mintPrevTrace, mintPrevSpan)
		}
	})
	t.Run("invalid hex", func(t *testing.T) {
		s := mintScheduler(t)
		mintWriteArchive(t, s, "tevel-task", map[string]any{summaryTraceIDKey: "zz", summaryRootSpanIDKey: "qq"})
		d := mintStartBead(t, s, "tevel-task")
		mintAbsent(t, d, "prev_trace_id", "prev_span_id")
		if tid, _ := d["trace_id"].(string); !mintHex32.MatchString(tid) {
			t.Errorf("trace_id = %v", d["trace_id"])
		}
	})
	t.Run("valid trace id with invalid span id", func(t *testing.T) {
		s := mintScheduler(t)
		mintWriteArchive(t, s, "tevel-task", map[string]any{summaryTraceIDKey: mintPrevTrace, summaryRootSpanIDKey: "qq"})
		mintAbsent(t, mintStartBead(t, s, "tevel-task"), "prev_trace_id", "prev_span_id")
	})
	t.Run("invalid trace id with valid span id", func(t *testing.T) {
		s := mintScheduler(t)
		mintWriteArchive(t, s, "tevel-task", map[string]any{summaryTraceIDKey: "zz", summaryRootSpanIDKey: mintPrevSpan})
		mintAbsent(t, mintStartBead(t, s, "tevel-task"), "prev_trace_id", "prev_span_id")
	})
	t.Run("all-zero ids are invalid", func(t *testing.T) {
		s := mintScheduler(t)
		mintWriteArchive(t, s, "tevel-task", map[string]any{
			summaryTraceIDKey: "00000000000000000000000000000000", summaryRootSpanIDKey: "0000000000000000"})
		mintAbsent(t, mintStartBead(t, s, "tevel-task"), "prev_trace_id", "prev_span_id")
	})
}

func telemetryTraceID(hex string) (trace.TraceID, error) { return trace.TraceIDFromHex(hex) }

func TestClaimAttributesTheRunToItsDrain(t *testing.T) {
	const traceB = "bbbbbbbbbbbbbbbbcccccccccccccccc"
	s := mintScheduler(t)
	mintTree(t, s)
	mintSetFocus(t, s, map[string]any{"epic": "tevel-cap", "trace_id": mintFocusTrace})
	mintSetFocus(t, s, map[string]any{"epic": "tevel-third", "trace_id": traceB, events.FocusSetModeKey: events.FocusSetModeAdd})

	d := mintStartBeadIn(t, s, "tevel-task", "tevel-third")

	if d["focus_epic"] != "tevel-third" || d["focus_trace_id"] != traceB || d["epic_root"] != "tevel-third" {
		t.Errorf("focus_epic/focus_trace_id/epic_root = %v/%v/%v, want tevel-third/%s/tevel-third",
			d["focus_epic"], d["focus_trace_id"], d["epic_root"], traceB)
	}
}
