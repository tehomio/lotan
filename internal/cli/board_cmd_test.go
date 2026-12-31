package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/testutil"
)

func stringPtr(value string) *string { return &value }

func boardFixture() model.Board {
	runs := map[string]model.RunState{}
	runs["late"] = model.RunState{RunID: "late", BeadID: "late", Lifecycle: model.LifecycleQueued, Title: "later"}
	runs["blocked"] = model.RunState{RunID: "blocked", BeadID: "bead-b", Lifecycle: model.LifecycleRunning, PaneID: stringPtr("7"), Domain: "<ops>", Branch: "topic", Blocked: true, BlockedBy: []string{"tevel-a", "tevel-z"}, BlockedReason: "waiting", BlockedSource: "worker", BlockedAt: "2026-01-02T03:04:05Z", Title: "blocked title"}
	runs["exhausted"] = model.RunState{RunID: "exhausted", BeadID: "bead-e", Lifecycle: model.LifecycleClaimed, PaneID: stringPtr("8"), Exhausted: true, ExhaustedNode: "verify", ExhaustedSource: "worker", ExhaustedAt: "2026-01-02T03:04:06Z", Title: "exhausted title"}
	runs["stalled"] = model.RunState{RunID: "stalled", BeadID: "bead-s", Lifecycle: model.LifecycleRunning, PaneID: stringPtr("9"), Stalled: true, StalledReason: "silent", StalledAt: "2026-01-02T03:04:07Z", Title: "stalled title"}
	runs["asked"] = model.RunState{RunID: "asked", BeadID: "asked", Lifecycle: model.LifecycleQueued, Questions: []model.Question{{ID: "q-run", Text: "run question", Actor: "worker", Options: []string{"yes", "no"}, AskedAt: "2026-01-02T03:04:08Z"}}}
	return model.Board{Runs: runs, SchedulerHealth: model.SchedulerHealth{FailingSince: "2026-01-02T03:04:00Z", Error: "<bad&>"}, Focuses: []model.Focus{{Epic: "tevel-epic", SetBy: "operator", SetAt: "now", Note: "focus note", Allowed: []string{"tevel-ok"}}}, SchedulerQuestions: []model.Question{{ID: "q-scheduler", Text: "scheduler question", Actor: "scheduler", AskedAt: "2026-01-02T03:04:09Z"}}}
}

func TestRenderBoardExactHumanTextAndSections(t *testing.T) {
	got := renderBoard(boardFixture())
	want := "SCHEDULER FAILING — a tick threw and no run of clean ticks has closed the episode since; reconciles are being missed:\n" +
		"  failing since 2026-01-02T03:04:00Z — first error: <bad&>\n" +
		"drains:\n" +
		"  epic tevel-epic: set by operator at now\n" +
		"    note: focus note\n" +
		"    released with lotan drain allow: tevel-ok\n" +
		"  only drained work is admitted; lotan drain remove <id> ends one\n" +
		"runs:\n" +
		"  blocked            blocked        pane=7            owner=<ops>      branch=topic  blocked title\n" +
		"  exhausted          exhausted      pane=8            owner=-          branch=-  exhausted title\n" +
		"  stalled            stalled        pane=9            owner=-          branch=-  stalled title\n" +
		"  asked              needs-input    pane=-            owner=-          branch=-  \n" +
		"  late               queued         pane=-            owner=-          branch=-  later\n" +
		"exhausted:\n" +
		"  exhausted          (no reason given) (at verify)\n" +
		"blocked:\n" +
		"  blocked            blocked by tevel-a, tevel-z: waiting\n" +
		"stalled:\n" +
		"  stalled            pane=9: silent\n" +
		"pending questions:\n" +
		"  [asked] q-run: run question\n" +
		"  [_scheduler] q-scheduler: scheduler question"
	if got != want {
		t.Fatalf("renderBoard() = %q\nwant %q", got, want)
	}
}

func TestRenderBoardScrubsJournalBackedTerminalControlsOnceJoined(t *testing.T) {
	board := boardFixture()
	run := board.Runs["blocked"]
	run.Title = "safe title\x1b]2;forged title\a"
	board.Runs["blocked"] = run
	asked := board.Runs["asked"]
	asked.Questions[0].Text = "safe question\x1b[2Jforged"
	board.Runs["asked"] = asked

	got := renderBoard(board)
	for _, control := range []string{"\x1b", "\a"} {
		if strings.Contains(got, control) {
			t.Fatalf("human status retained terminal control %q: %q", control, got)
		}
	}
	for _, text := range []string{"safe title", "safe question", "forged"} {
		if !strings.Contains(got, text) {
			t.Fatalf("human status lost visible text %q: %q", text, got)
		}
	}
}

// TestRenderBoardScrubsTheNoRunsBoardToo covers the board renderBoard used to
// leave by an EARLY RETURN, before the scrub.
//
// "No runs on record" is not "nothing to render": the health banner still
// interpolates SchedulerHealth.Error, which carries `bd`'s own output, and the
// drains block still prints Epic, SetBy and Note — three operator-supplied
// strings that reached this terminal from a journal. A board with no runs is
// the FIRST board a fresh state directory produces, so this was the most
// reachable path, not the rarest.
//
// The fix is structural, so the assertion is too: renderBoard has one exit and
// it is the scrub. This test fails if a second one is ever added.
func TestRenderBoardScrubsTheNoRunsBoardToo(t *testing.T) {
	board := model.Board{
		SchedulerHealth: model.SchedulerHealth{
			FailingSince: "2026-01-02T03:04:00Z",
			// OSC 2 (retitle the terminal), terminated by BEL — the shape a
			// `bd` failure's stderr can carry into health.Error verbatim.
			Error: "bd failed\x1b]2;forged title\a and then",
		},
		Focuses: []model.Focus{{
			Epic:  "tevel-epic\x1b[2Jforged-epic", // CSI: clear the screen.
			SetBy: "operator\x1bcforged-actor",    // ESC c: full reset.
			SetAt: "now",
			Note:  "note\u009b31mforged-note", // 8-bit CSI, as a codepoint.
		}}}

	got := renderBoard(board)
	if !strings.Contains(got, "no runs on record") {
		t.Fatalf("this fixture must take the no-runs path: %q", got)
	}
	for _, control := range []string{"\x1b", "\a", "\u009b"} {
		if strings.Contains(got, control) {
			t.Fatalf("no-runs board leaked terminal control %q: %q", control, got)
		}
	}
	for _, text := range []string{"bd failed", "tevel-epic", "operator", "note"} {
		if !strings.Contains(got, text) {
			t.Fatalf("no-runs board lost visible text %q: %q", text, got)
		}
	}
}

// TestQuestionsSubcommandScrubsQuestionText pins that `questions` scrubs
// Question.Text, the same string `status` scrubs.
//
// The defect was two commands rendering ONE untrusted string to ONE terminal
// under two rules: `status` scrubbed it and `questions` did not. The JSON
// payload is deliberately NOT scrubbed, here or on the `status` side — it is
// data for a program, and escaping is the encoder's job — so the row below
// asserts the raw bytes survive there.
func TestQuestionsSubcommandScrubsQuestionText(t *testing.T) {
	const forged = "ask me\x1b]2;forged title\a and\x1b[2Jthis"
	repo, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	st := store.New(config.Config{StateDir: state}, func() time.Time { return time.Unix(0, 0).UTC() })
	if _, err := st.Record("tevel-a1", events.InputRequested,
		map[string]any{"question_id": "q-1", "question": forged}, events.ActorWorker); err != nil {
		t.Fatalf("seed question: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := runQuestionsSubcommand(nil, options{repo: repo, stateDir: state}, &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
		t.Fatalf("questions code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	for _, control := range []string{"\x1b", "\a"} {
		if strings.Contains(stdout.String(), control) {
			t.Fatalf("questions leaked terminal control %q: %q", control, stdout.String())
		}
	}
	for _, text := range []string{"ask me", "forged title", "q-1"} {
		if !strings.Contains(stdout.String(), text) {
			t.Fatalf("questions lost visible text %q: %q", text, stdout.String())
		}
	}

	stdout.Reset()
	if code := runQuestionsSubcommand(nil, options{repo: repo, stateDir: state, json: true}, &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
		t.Fatalf("questions --json code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "\\u001b]2;forged title") {
		t.Fatalf("the JSON payload must carry the raw text, encoded: %q", stdout.String())
	}
}

func TestBoardReadCommandsGoldenOnPopulatedJournals(t *testing.T) {
	// The disk line and object are measured; pin them so the goldens do not
	// depend on the host's filesystems.
	swapStatusDiskProbe(t, statusDiskSnapshot())
	for _, command := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
	}{
		{"status", runStatusSubcommand}, {"questions", runQuestionsSubcommand},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(command.name+"/json="+strconv.FormatBool(asJSON), func(t *testing.T) {
				repo, state := populatedBoardJournals(t)
				got := runBoardRead(t, command.run, repo, state, asJSON)
				got = bytes.ReplaceAll(bytes.ReplaceAll(got, []byte(repo), []byte("<REPO>")), []byte(state), []byte("<STATE>"))
				testutil.Golden(t, "testdata/golden/TestBoardReadCommandsGoldenOnPopulatedJournals/"+command.name+"-json-"+strconv.FormatBool(asJSON)+".golden", got)
			})
		}
	}
}

func TestReadOnlyHandlersPreservePopulatedStateAndRepoTrees(t *testing.T) {
	isolateEnvironment(t)
	for _, command := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
	}{
		{"status", runStatusSubcommand}, {"questions", runQuestionsSubcommand},
	} {
		t.Run(command.name, func(t *testing.T) {
			repo, state := populatedBoardJournals(t)
			before := snapshotTrees(t, repo, state)
			_ = runBoardRead(t, command.run, repo, state, false)
			if after := snapshotTrees(t, repo, state); !reflect.DeepEqual(after, before) {
				t.Fatalf("read-only handler changed repository or state tree:\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}

func populatedBoardJournals(t *testing.T) (string, string) {
	t.Helper()
	repo := writeTempRepo(t, minimalSchedulerTOML)
	state := filepath.Join(t.TempDir(), "state")
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	now := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	s := store.New(cfg, func() time.Time { now = now.Add(time.Second); return now })
	record := func(run, event, actor string, data map[string]any) {
		t.Helper()
		if _, err := s.Record(run, event, data, actor); err != nil {
			t.Fatalf("record %s/%s: %v", run, event, err)
		}
	}
	record(config.SchedulerRunID, events.SchedulerTickFailed, events.ActorScheduler, map[string]any{"domain": "rust", "error": "<bad&>"})
	record(config.SchedulerRunID, events.FocusSet, events.ActorHuman, map[string]any{"epic": "tevel-epic", "set_by": "operator", "note": "focus note"})
	record(config.SchedulerRunID, events.FocusBeadAllowed, events.ActorHuman, map[string]any{"bead": "tevel-ok"})
	record(config.SchedulerRunID, events.InputRequested, events.ActorScheduler, map[string]any{"question_id": "q-scheduler", "question": "scheduler question"})
	for _, item := range []struct {
		run, event, actor string
		data              map[string]any
	}{
		{"late", events.RunClaimed, events.ActorScheduler, map[string]any{"bead": "late", "title": "later"}},
		{"blocked", events.RunClaimed, events.ActorScheduler, map[string]any{"bead": "bead-b", "title": "blocked title", "domain": "<ops>"}},
		{"blocked", events.RunWorktreeReady, events.ActorScheduler, map[string]any{"branch": "topic", "path": "/work/blocked"}},
		{"blocked", events.RunSpawned, events.ActorScheduler, map[string]any{"pane_id": "7"}},
		{"blocked", events.RunBlocked, events.ActorWorker, map[string]any{"blocked_by": []any{"tevel-a", "tevel-z"}, "reason": "waiting"}},
		{"exhausted", events.RunClaimed, events.ActorScheduler, map[string]any{"bead": "bead-e", "title": "exhausted title"}},
		{"exhausted", events.RunSpawned, events.ActorScheduler, map[string]any{"pane_id": "8"}},
		{"exhausted", events.RunExhausted, events.ActorWorker, map[string]any{"node": "verify"}},
		{"stalled", events.RunClaimed, events.ActorScheduler, map[string]any{"bead": "bead-s", "title": "stalled title"}},
		{"stalled", events.RunSpawned, events.ActorScheduler, map[string]any{"pane_id": "9"}},
		{"stalled", events.RunStalled, events.ActorScheduler, map[string]any{"reason": "silent"}},
		{"stuck", events.RunClaimed, events.ActorScheduler, map[string]any{"bead": "bead-h", "title": "stuck title"}},
		{"stuck", events.RunSpawned, events.ActorScheduler, map[string]any{"pane_id": "10"}},
		{"stuck", events.RunHandoffStuck, events.ActorScheduler, map[string]any{"kind": "home-pane", "reason": "it is the supervisor's home pane", "pane_id": "10", "tab": "home"}},
		{"asked", events.InputRequested, events.ActorWorker, map[string]any{"question_id": "q-run", "question": "run question", "options": []any{"yes", "no"}}},
	} {
		record(item.run, item.event, item.actor, item.data)
	}
	return repo, state
}

// boardRow is one argv and the answer a read-only subcommand must give it.
type boardRow struct {
	argv   []string
	code   int
	stderr string // substring; "" means stderr must be empty
	help   bool
}

// TestBoardReadOnlyArgvGrid pins the pflag-backed argv behaviour of the
// no-option read-only subcommands.
func TestBoardReadOnlyArgvGrid(t *testing.T) {
	rows := []boardRow{
		{[]string{"--"}, exitUsage, "unrecognized arguments: --", false},
		{[]string{"--", "extra"}, exitUsage, "unrecognized arguments: -- extra", false},
		{[]string{"extra"}, exitUsage, "unrecognized arguments: extra", false},
		{[]string{"--nope"}, exitUsage, "lotan: unrecognized arguments: --nope", false},
		{[]string{"-h"}, exitOK, "", true},
		{[]string{"--help", "extra"}, exitOK, "", true},
		{[]string{"-hh"}, exitOK, "", true},
		// pflag refuses the unknown option before it reaches the -h.
		{[]string{"--nope", "-h"}, exitUsage, "unrecognized arguments: --nope", false},
	}
	for _, command := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
	}{
		{"status", runStatusSubcommand}, {"questions", runQuestionsSubcommand},
	} {
		for _, row := range rows {
			t.Run(command.name+" "+strings.Join(row.argv, " "), func(t *testing.T) {
				checkBoardRow(t, command.run, row)
			})
		}
	}
}

// checkBoardRow runs one boardRow against one read-only subcommand.
func checkBoardRow(t *testing.T, run func([]string, options, io.Writer, io.Writer) int, row boardRow) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	opts := options{repo: t.TempDir(), stateDir: filepath.Join(t.TempDir(), "state")}
	code := run(row.argv, opts, &stdout, &stderr)
	if code != row.code {
		t.Fatalf("code=%d want %d stdout=%q stderr=%q", code, row.code, stdout.String(), stderr.String())
	}
	if row.help {
		if stdout.Len() == 0 || stderr.Len() != 0 {
			t.Fatalf("help stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		return
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), row.stderr) || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

// boardOrderIDs is the insertion scramble TestBoardAndStatusOrderGolden builds
// its board in: 17 ids (more than a Go map keeps in order by luck) whose
// ascending order differs from this order, and which is neither sorted nor
// reverse-sorted.
var boardOrderIDs = []string{
	"tevel-m4", "tevel-c9", "tevel-x1", "tevel-a7", "tevel-q2", "tevel-f5", "tevel-z3",
	"tevel-b8", "tevel-n6", "tevel-h1", "tevel-u9", "tevel-d2", "tevel-k7", "tevel-s4",
	"tevel-e3", "tevel-w5", "tevel-j8",
}

// boardOrderBoard builds the golden board: every third run (by insertion index
// 0, 3, 6, ...) is queued and so not active; the rest are running with a pane.
// tevel-q2 carries one pending question and tevel-c9 is blocked.
func boardOrderBoard() model.Board {
	runs := make(map[string]model.RunState, len(boardOrderIDs))
	for i, id := range boardOrderIDs {
		run := model.RunState{RunID: id, BeadID: id, Title: "title " + id}
		if i%3 == 0 {
			run.Lifecycle = model.LifecycleQueued
		} else {
			run.Lifecycle = model.LifecycleRunning
			run.PaneID = stringPtr("pane-" + id)
		}
		switch id {
		case "tevel-q2":
			run.Questions = []model.Question{{ID: "q-order", Text: "which way?", Actor: "worker", AskedAt: "2026-01-02T03:04:05Z"}}
		case "tevel-c9":
			run.Blocked = true
			run.BlockedReason = "waiting"
		}
		runs[id] = run
	}
	return model.Board{Runs: runs}
}

// TestBoardAndStatusOrderGolden pins the order `lotan board` and `shachar
// status --json` report runs in: ascending run id however the Board's map was
// filled. 17 scrambled ids, so a plain map range cannot match by luck.
func TestBoardAndStatusOrderGolden(t *testing.T) {
	board := boardOrderBoard()
	var stdout, stderr bytes.Buffer
	emitTo(&stdout, &stderr, newStatusPayload(board, nil, 0), "", true)
	if stderr.Len() != 0 {
		t.Fatalf("status diagnostic: %s", stderr.String())
	}
	rendered := renderBoard(board)

	testutil.Golden(t, "testdata/golden/TestBoardAndStatusOrderGolden/board.golden", []byte(rendered))
	testutil.Golden(t, "testdata/golden/TestBoardAndStatusOrderGolden/status-json.golden", stdout.Bytes())

	sorted := slices.Sorted(slices.Values(boardOrderIDs))
	if slices.Equal(sorted, boardOrderIDs) || len(boardOrderIDs) != 17 {
		t.Fatalf("fixture bug: want 17 ids inserted out of order, got %v", boardOrderIDs)
	}

	// (1) the status payload's run ids are ascending.
	var decoded struct {
		Runs []struct {
			Run string `json:"run"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("status JSON: %v", err)
	}
	gotStatus := make([]string, 0, len(decoded.Runs))
	for _, r := range decoded.Runs {
		gotStatus = append(gotStatus, r.Run)
	}
	if !slices.Equal(gotStatus, sorted) {
		t.Fatalf("status run ids = %v, want ascending %v", gotStatus, sorted)
	}

	// (2) the board's "runs:" section lists the active runs ascending, then the
	// inactive runs ascending.
	var active, inactive []string
	for i, id := range boardOrderIDs {
		if i%3 == 0 {
			inactive = append(inactive, id)
		} else {
			active = append(active, id)
		}
	}
	want := append(slices.Sorted(slices.Values(active)), slices.Sorted(slices.Values(inactive))...)
	var got []string
	inRuns := false
	for _, line := range strings.Split(rendered, "\n") {
		if line == "runs:" {
			inRuns = true
			continue
		}
		if !inRuns {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			break
		}
		got = append(got, strings.Fields(line)[0])
	}
	if !slices.Equal(got, want) {
		t.Fatalf("board runs: section = %v, want active ascending then inactive ascending %v", got, want)
	}

	// (3) rebuilding the map (fresh Go map seeds) never changes the output.
	for i := range 32 {
		again := boardOrderBoard()
		if r := renderBoard(again); r != rendered {
			t.Fatalf("rebuild %d: renderBoard differs:\n%s\nvs\n%s", i, r, rendered)
		}
		var out, errOut bytes.Buffer
		emitTo(&out, &errOut, newStatusPayload(again, nil, 0), "", true)
		if !bytes.Equal(out.Bytes(), stdout.Bytes()) {
			t.Fatalf("rebuild %d: status JSON differs", i)
		}
	}
}

func TestBoardDrainLinesPerEntry(t *testing.T) {
	one := []model.Focus{{Epic: "A", SetBy: "u", SetAt: "t", Note: "n", Allowed: []string{"x", "y"}}}
	const only = "  only drained work is admitted; lotan drain remove <id> ends one"
	want := []string{
		"drains:",
		"  epic A: set by u at t",
		"    note: n",
		"    released with lotan drain allow: x, y",
		only,
	}
	if got := boardDrainLines(one, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("one drain = %#v", got)
	}
	two := append(one, model.Focus{Epic: "B", Bead: true})
	wantTwo := []string{
		"drains:",
		"  epic A: set by u at t",
		"    note: n",
		"    released with lotan drain allow: x, y",
		"  bead B: set by unknown at unknown",
		only,
	}
	if got := boardDrainLines(two, nil); !reflect.DeepEqual(got, wantTwo) {
		t.Fatalf("two drains = %#v", got)
	}
	if boardDrainLines(nil, nil) != nil {
		t.Fatal("no drains must render nothing")
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`status` shows every pause
func TestBoardPausedLines(t *testing.T) {
	holding := func(run, domain string) model.RunState {
		return model.RunState{RunID: run, BeadID: run, Lifecycle: model.LifecycleRunning, PaneID: stringPtr("pane-" + run), Domain: domain}
	}
	busy := model.Board{
		Runs:   map[string]model.RunState{"a": holding("a", "rust"), "b": holding("b", "rust")},
		Pauses: []model.Pause{{SetBy: "op", SetAt: "t", Note: "why"}},
	}
	want := []string{
		"PAUSED — every fleet: no new work is admitted; 2 run(s) in flight",
		"  set by op at t",
		"  note: why",
	}
	if got := boardPauseLines(busy); !reflect.DeepEqual(got, want) {
		t.Fatalf("global pause with two slot holders = %#v", got)
	}
	drained := model.Board{Pauses: []model.Pause{{}}}
	if got := boardPauseLines(drained); !reflect.DeepEqual(got, []string{
		"PAUSED, DRAINED — every fleet: no new work is admitted; no run holds a pane",
		"  set by unknown at unknown",
	}) {
		t.Fatalf("global pause with no slot holder = %#v", got)
	}
	fleet := model.Board{
		Runs:   map[string]model.RunState{"a": holding("a", "rust")},
		Pauses: []model.Pause{{Domain: "infra", SetBy: "op", SetAt: "t"}},
	}
	if got := boardPauseLines(fleet); !reflect.DeepEqual(got, []string{
		"PAUSED, DRAINED — fleet infra: no new work is admitted; no run holds a pane",
		"  set by op at t",
	}) {
		t.Fatalf("domain pause with no owned slot holder = %#v", got)
	}
	if got := boardPauseLines(model.Board{}); got != nil {
		t.Fatalf("no pause must render no PAUSED line: %#v", got)
	}
	if rendered := renderBoard(boardFixture()); strings.Contains(rendered, "PAUSED") {
		t.Fatalf("unpaused board renders a PAUSED line:\n%s", rendered)
	}
	if lines := boardLines(busy); lines[0] != want[0] {
		t.Fatalf("PAUSED block must lead an otherwise healthy board: %#v", lines)
	}

	var out, errOut bytes.Buffer
	emitTo(&out, &errOut, newStatusPayload(fleet, nil, 0), "", true)
	var doc struct {
		Pauses []pausePayload `json:"pauses"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}
	if wantPauses := []pausePayload{{Scope: "domain", Domain: "infra", SetBy: "op", SetAt: "t", Active: 0}}; !reflect.DeepEqual(doc.Pauses, wantPauses) {
		t.Fatalf("status JSON pauses = %#v", doc.Pauses)
	}
	out.Reset()
	emitTo(&out, &errOut, newStatusPayload(model.Board{}, nil, 0), "", true)
	if !strings.Contains(out.String(), `"pauses": []`) {
		t.Fatalf("status JSON without a pause must carry an empty pauses list:\n%s", out.String())
	}
}
