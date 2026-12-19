// THE GO FOLD OF THE SCRIPTED CORPUS, PINNED RUN BY RUN: every run in
// corpus.Steps(), replayed through model.Replay and projected over the
// reflectively-derived full field list (views included), is pinned as a golden
// under testdata/golden/, rendered one path-keyed line per node by
// testutil.RenderPaths. The goldens record shachar's CURRENT output, so a
// change to the fold shows up as a diff on the line naming the field that moved;
// regenerate deliberately with LOTAN_UPDATE_GOLDEN=1.
//
// WHY THIS IS NOT a section of replay_test.go:
//
//   - replay_test.go pins ONE hand-built journal's fold over a HAND-WRITTEN
//     projection of 63 fields. A field added by a later PR and left out of that
//     list goes unchecked rather than red; the goldens here are derived by
//     reflection, so it does not.
//
// What is here and nowhere else: every run of a multi-run corpus, the derived
// views enumerated by reflection, and the corpus's own guards (it writes every
// vocabulary name; its awkward values still reach the end state the goldens
// read). The corpus is replayed in memory, with each step stamped at its own
// offset from corpus.Base, so the failing_since tie the corpus builds is real.
package model

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/testutil"
	"github.com/tehomio/lotan/internal/testutil/corpus"
)

// runStateViewArgSets are the arguments the single-argument RunState views are
// driven with, one map per pass.
//
// SEVERAL PASSES rather than one, because `owned_by` is the view whose answer
// depends on its argument in the interesting way (it strips and lower-cases both
// sides, so "RUST", " rust " and "" must all be asked) and a single pass would
// pin one answer and call it covered. Keyed by the view's snake_case name as
// testutil.GoSnake derives it, which is what the projection knows the view by.
var runStateViewArgSets = []map[string]string{
	{"blocker_was_commented": "tevel-blocker", "owned_by": "RUST", "needs_briefing": "src-2", "needs_prompt_briefing": "p-2",
		"compacted_for": "rust", "prompts_seen_for": "rust"},
	{"blocker_was_commented": "", "owned_by": " agentic ", "needs_briefing": "src-1", "needs_prompt_briefing": "p-1",
		"compacted_for": "", "prompts_seen_for": ""},
	{"blocker_was_commented": "nobody", "owned_by": "", "needs_briefing": "", "needs_prompt_briefing": "",
		"compacted_for": "nobody", "prompts_seen_for": "nobody"},
}

// --- the corpus, replayed and pinned ----------------------------------------

// TestEveryCorpusRunReplaysToItsGolden pins, for every run in the corpus,
// model.Replay's projection over the reflectively-derived full field list, views
// included, once per argument set in runStateViewArgSets.
//
// The `_scheduler` run is in the sweep and matters most: the board excludes it
// from Runs, so its own RunState — the focus, the tallies, the episodes, the
// molecules — is pinned nowhere else.
func TestEveryCorpusRunReplaysToItsGolden(t *testing.T) {
	if len(corpus.RunIDs()) < 16 {
		t.Fatalf("the corpus has %d runs, want at least 16", len(corpus.RunIDs()))
	}
	for _, runID := range corpus.RunIDs() {
		t.Run(runID, func(t *testing.T) {
			state := replayCorpusSteps(t, runID)
			var rendered strings.Builder
			for i, args := range runStateViewArgSets {
				root := "pass[" + strconv.Itoa(i) + "]"
				rendered.WriteString("# " + root + " args:" + renderViewArgs(args) + "\n")
				// Legacy corpus predates the additive Bead field; retain the exact
				// legacy golden while the new field has dedicated fold tests.
				projection := testutil.RenderPaths(root, testutil.ProjectWithViews(state, args))
				for _, line := range strings.SplitAfter(projection, "\n") {
					if strings.Contains(line, ".focuses[") && strings.HasSuffix(line, ".bead bool false\n") {
						continue
					}
					if strings.Contains(line, ".molecule_declarations[") && strings.HasSuffix(line, ".generation int 0\n") {
						continue
					}
					if line == root+".terminal_gate str \"\"\n" || line == root+".external_ref str \"\"\n" {
						continue
					}
					switch line {
					case root + ".review_feedback_cursor str \"\"\n", root + ".review_loop_rounds int 0\n", root + ".review_question_id str \"\"\n", root + ".budget_warned bool false\n":
						continue
					}
					// Corpus journals predate epic closeouts; keep their goldens
					// literal and fail if one ever folds a closeout.
					if line == root+".epic_closeouts seq len=0\n" {
						continue
					}
					// Corpus journals predate main_sync.*; keep their goldens literal
					// and fail if one ever folds a MainSync state.
					if line == root+".main_sync nil\n" {
						continue
					}
					// Corpus journals predate research.end; keep their goldens literal
					// and fail if one ever folds a ResearchEnd signal.
					if line == root+".research_end nil\n" {
						continue
					}
					if line == root+".generation int 0\n" || line == root+".retired bool false\n" || line == root+".retired_root str \"\"\n" || line == root+".retired_molecules seq len=0\n" {
						continue
					}
					// Pi journals predate native provenance; preserve their literal
					// goldens but fail if any of these fields become non-empty.
					switch line {
					case root + ".worker_harness str \"\"\n", root + ".worker_executable str \"\"\n", root + ".worker_version str \"\"\n":
						continue
					}
					rendered.WriteString(line)
				}
			}
			testutil.Golden(t, "testdata/golden/TestEveryCorpusRunReplaysToItsGolden/"+runID+".golden",
				[]byte(rendered.String()))
		})
	}
}

// renderViewArgs spells one argument set as ` name="value"` pairs in key order,
// for the comment line heading each pass in a golden.
func renderViewArgs(args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out strings.Builder
	for _, k := range keys {
		out.WriteString(" " + k + "=" + strconv.Quote(args[k]))
	}
	return out.String()
}

// --- one-line folds ---------------------------------------------------------

// --- fixture guards ---------------------------------------------------------

// --- shared plumbing ------------------------------------------------------

// replayCorpusSteps folds one run's corpus steps WITHOUT writing them to disk,
// which is what lets the fixture guards above run cheaply.
//
// It builds Events the way journal's reader does — one decoder per line in
// UseNumber mode — so a number's literal text is still available to the fold,
// exactly as it is for the on-disk path.
func replayCorpusSteps(t *testing.T, runID string) RunState {
	t.Helper()
	records := []events.Event{}
	seq := 0
	for _, step := range corpus.Steps() {
		if step.Run != runID {
			continue
		}
		seq++
		records = append(records, corpusEvent(t, step, seq))
	}
	if len(records) == 0 {
		t.Fatalf("the corpus writes nothing to %s", runID)
	}
	return Replay(runID, records)
}

// corpusEvent renders one corpus step as a journal line and reads it back
// through the journal's own decoder, so the step's payload reaches the fold in
// exactly the shapes an on-disk journal would deliver it in.
//
// Each event is stamped at its step's own offset from corpus.Base, so the
// failing_since TIE the corpus builds (two episodes at one instant, via
// corpus.Steps's `atSame`) reaches the fold intact.
func corpusEvent(t *testing.T, step corpus.Step, seq int) events.Event {
	t.Helper()
	data := step.Data
	if data == nil {
		data = map[string]any{}
	}
	return decodeJournalLine(t, marshal(t, map[string]any{
		"actor": step.Actor, "data": data, "event": step.Event,
		"run": step.Run, "seq": seq,
		"ts": corpusInstant(t, step.Offset),
	}))
}

// decodeJournalLine reads one journal line the way journal's own reader does —
// one decoder per line, in UseNumber mode — so a number's literal text is still
// available to the fold's coercions.
func decodeJournalLine(t *testing.T, line string) events.Event {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(line))
	decoder.UseNumber()
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil {
		t.Fatalf("not a journal line: %v\n%s", err, line)
	}
	record, ok := events.EventFromJSONMap(raw)
	if !ok {
		t.Fatalf("the line was rejected by the event reader: %s", line)
	}
	return record
}

func marshal(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("cannot encode %#v: %v", value, err)
	}
	return string(encoded)
}

// corpusInstant is corpus.Base plus the step's offset in seconds, spelled the way
// the journal spells an instant (`+00:00`, not `Z`).
func corpusInstant(t *testing.T, offset int) string {
	t.Helper()
	base, err := time.Parse(time.RFC3339, corpus.Base)
	if err != nil {
		t.Fatalf("the corpus base instant does not parse: %v", err)
	}
	return base.Add(time.Duration(offset) * time.Second).Format("2006-01-02T15:04:05-07:00")
}
