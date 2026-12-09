package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/testutil"
)

// writeSummary writes a summary for run into a fresh directory and returns the
// path and the RAW BYTES.
//
// Bytes, not a parsed payload, because most of what this file has to prove is
// invisible after a round trip: an escape decodes to the same string as the bare
// character it escapes, `[]` and `null` both parse to something a `for` loop
// tolerates in Go, and indentation and key order are gone entirely. A test that
// compared PARSED JSON could never fail on an escaping difference; the tests
// below read the text.
func writeSummary(t *testing.T, run model.RunState) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path, err := WriteSummary(dir, run)
	if err != nil {
		t.Fatalf("WriteSummary: %v", err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	return path, body
}

// parseSummary reads a summary back as a parsed payload, for the assertions that
// genuinely are about values rather than about text.
func parseSummary(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal summary %q: %v", body, err)
	}
	return payload
}

func stringPtr(s string) *string { return &s }
func int64Ptr(n int64) *int64    { return &n }

// mergedRun is a run that ended with a merged pull request: run and bead
// "tevel-a1", title "Add rate limiting", branch "sched/a1", PR 531 merged with
// CI success.
func mergedRun() model.RunState {
	run := model.NewRunState("tevel-a1")
	run.Title = "Add rate limiting"
	run.Branch = "sched/a1"
	pr := model.NewPullRequest(531)
	pr.State = model.PrMerged
	pr.CI = model.CiSuccess
	run.PR = &pr
	return run
}

// TestWriteSummaryWiresEveryKeyToItsOwnField is the fourteen-key wiring row, and
// it exists because every OTHER value assertion in this file runs on a fixture
// with zero values in most of its fields.
//
// mergedRun sets four fields, so the "merged" golden of
// TestWriteSummaryPinsTheBytes carries `url`, `head_sha`, `review_decision` and
// `is_draft` at ""/false — which proves those KEY NAMES exist and nothing about
// where their values came from. A mutant hardcoding any of them to a zero value
// passes that golden. This row is the one that carries the value claim.
//
// So: a DISTINCT, NON-ZERO value in all fourteen top-level keys, all seven
// pull-request keys and all seven question keys, compared as a whole parsed
// payload. Distinctness is the discriminating property — a `worktree` reading
// `run.Branch` is only visible while the two differ — and it is checked below
// rather than trusted, because a later edit that made two values equal would
// retire this row without failing it.
//
// UNCONDITIONAL ON PURPOSE: the wiring claim is carried by this row alone, and
// it needs nothing outside the package to run.
func TestWriteSummaryWiresEveryKeyToItsOwnField(t *testing.T) {
	run := model.NewRunState("tevel-w1-run")
	run.BeadID = "tevel-w1-bead"
	run.Title = "w1 title"
	run.Lifecycle = model.LifecycleRunning
	run.Worktree = "/w/w1-worktree"
	run.Branch = "sched/w1-branch"
	run.Domain = "w1-domain"
	// Phase and Failure are not payload keys; they are here to make `stage` a
	// third distinct answer. Stage() prefers Failure over Phase over Lifecycle,
	// so "failed" tells all three apart — a `stage` wired to run.Phase or to
	// string(run.Lifecycle) would read "w1-phase" or "running" instead.
	run.Phase = "w1-phase"
	run.Failure = "w1-failure"
	run.ExitCode = int64Ptr(3)
	run.LostReason = "w1 lost reason"
	run.ArchivePath = "/a/w1-archive"
	run.LastEventTS = "2026-08-12T01:02:03Z"

	pr := model.NewPullRequest(991)
	pr.URL = "https://example.invalid/pr/991"
	pr.State = model.PrOpen
	pr.CI = model.CiFailure
	pr.HeadSHA = "cafebabe"
	pr.ReviewDecision = "APPROVED"
	pr.IsDraft = true
	run.PR = &pr

	run.Questions = []model.Question{{
		ID:         "q-w1-id",
		Text:       "q-w1-text",
		Actor:      "q-w1-actor",
		Options:    []string{"q-w1-option-a", "q-w1-option-b"},
		AskedAt:    "2026-08-12T01:00:00Z",
		Answer:     stringPtr("q-w1-answer"),
		AnsweredAt: "2026-08-12T01:01:00Z",
	}}

	want := map[string]any{
		"run_id":        "tevel-w1-run",
		"bead_id":       "tevel-w1-bead",
		"title":         "w1 title",
		"stage":         "failed",
		"lifecycle":     "running",
		"branch":        "sched/w1-branch",
		"domain":        "w1-domain",
		"worktree":      "/w/w1-worktree",
		"exit_code":     float64(3),
		"lost_reason":   "w1 lost reason",
		"archive_path":  "/a/w1-archive",
		"last_event_ts": "2026-08-12T01:02:03Z",
		"pull_request": map[string]any{
			"number":          float64(991),
			"url":             "https://example.invalid/pr/991",
			"state":           "open",
			"ci":              "failure",
			"head_sha":        "cafebabe",
			"review_decision": "APPROVED",
			"is_draft":        true,
		},
		"questions": []any{map[string]any{
			"id":          "q-w1-id",
			"text":        "q-w1-text",
			"actor":       "q-w1-actor",
			"options":     []any{"q-w1-option-a", "q-w1-option-b"},
			"asked_at":    "2026-08-12T01:00:00Z",
			"answer":      "q-w1-answer",
			"answered_at": "2026-08-12T01:01:00Z",
		}},
	}
	requireDistinctStrings(t, want)

	_, body := writeSummary(t, run)
	if got := parseSummary(t, body); !reflect.DeepEqual(got, want) {
		t.Errorf("summary payload = %#v,\nwant %#v\n--- file ---\n%s", got, want, body)
	}
}

// requireDistinctStrings fails the test unless every string leaf reachable in
// payload is non-empty and unique.
//
// It is the fixture-integrity guard for
// TestWriteSummaryWiresEveryKeyToItsOwnField, in the same spirit as this file's
// other "fixture is not measuring anything" fatals: that row's claim rests
// entirely on no two fields holding the same text, and nothing else would notice
// if they did. The two numbers (3 and 991) and the one bool (true) are
// distinct and non-zero by inspection; only the strings are numerous enough to
// collide by accident.
func requireDistinctStrings(t *testing.T, payload map[string]any) {
	t.Helper()
	seen := make(map[string]string)
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, inner := range typed {
				walk(path+"."+key, inner)
			}
		case []any:
			for i, inner := range typed {
				walk(fmt.Sprintf("%s[%d]", path, i), inner)
			}
		case string:
			if typed == "" {
				t.Errorf("%s is the empty string: a zero-valued expectation proves the key's "+
					"NAME and nothing about where its value came from", path)
				return
			}
			if other, duplicate := seen[typed]; duplicate {
				t.Errorf("%s and %s both hold %q: this row only catches a mis-wired field "+
					"while every value is distinct", other, path, typed)
				return
			}
			seen[typed] = path
		}
	}
	for key, value := range payload {
		walk(key, value)
	}
}

// TestWriteSummaryDoesNotCreateTheRunDirectory records the difference from
// journal.Append, which DOES create its parent. A WriteSummary that helpfully
// created the directory would leave a summary with no journal beside it, in a
// run directory the caller got wrong.
//
// It is also this file's PRIVILEGE-FREE error path: uid 0 hits ENOENT exactly
// as uid 1000 does.
func TestWriteSummaryDoesNotCreateTheRunDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")

	path, err := WriteSummary(missing, mergedRun())
	if err == nil {
		t.Fatalf("WriteSummary returned %q and no error, want an error — "+
			"it must not create the directory", path)
	}
	if !errors.Is(err, syscall.ENOENT) {
		t.Errorf("WriteSummary error = %v, want one matching syscall.ENOENT", err)
	}
	if _, statErr := os.Stat(missing); statErr == nil {
		t.Errorf("WriteSummary created %q; it must not", missing)
	}
}

// asciiCases covers every branch of the payload across five runs: a PR and no
// PR, a nil / zero / nonzero exit code, zero and two questions (one answered,
// one not), options present and absent, five different stages — including the one
// that is a run's own Phase text rather than a constant word — the three
// characters Go escapes by default, and a run whose every string field is
// padded, mixed-case and full of C0 controls.
func asciiCases() map[string]model.RunState {
	merged := mergedRun()

	needsInput := model.NewRunState("tevel-b2")
	needsInput.Title = "a <b> & c"
	needsInput.Lifecycle = model.LifecycleRunning
	needsInput.Worktree = "/w/tevel-b2"
	needsInput.Branch = "sched/b2"
	needsInput.Domain = "rust"
	needsInput.Phase = "build"
	needsInput.Lost = true
	needsInput.LostReason = "pane <gone> & unrecoverable"
	needsInput.ExitCode = int64Ptr(1)
	needsInput.ArchivePath = "/a/tevel-b2-20260728T123000Z"
	needsInput.LastEventTS = "2026-07-28T12:03:00Z"
	needsInput.Questions = []model.Question{
		{
			ID:      "q1",
			Text:    "Which lane?",
			Actor:   "worker",
			Options: []string{"direct", "fleet"},
			AskedAt: "2026-07-28T12:00:00Z",
		},
		{
			ID:         "q2",
			Text:       "ok?",
			Actor:      "scheduler",
			AskedAt:    "2026-07-28T12:01:00Z",
			Answer:     stringPtr(""),
			AnsweredAt: "2026-07-28T12:02:00Z",
		},
	}

	// Every field at its zero value except the run id and lifecycle; NewRunState
	// would set more, so this case is built as a literal.
	bare := model.RunState{RunID: "tevel-c3", Lifecycle: model.LifecycleQueued}

	// draft's URL and HeadSHA are PADDED, and the padding is the point: it is the
	// only PR in this table whose two text fields are, so it is what asks
	// whether write_summary strips them (it does not — those two were the
	// last pull-request strings a per-key strip could have survived here).
	draft := model.NewRunState("tevel-d4")
	draft.Title = "Draft"
	draft.Lifecycle = model.LifecycleReleased
	draft.ExitCode = int64Ptr(0)
	draftPR := model.NewPullRequest(7)
	draftPR.URL = "  https://example.invalid/pr/7  "
	draftPR.State = model.PrClosed
	draftPR.CI = model.CiFailure
	draftPR.HeadSHA = "  DeadBeef  "
	draftPR.ReviewDecision = "CHANGES_REQUESTED"
	draftPR.IsDraft = true
	draft.PR = &draftPR

	// verbatim is the no-normalization case, and it is here because the
	// package's whitespace answers differ from function to function: some sites
	// treat U+001C-U+001F as space and some, like Go's unicode.IsSpace, do not.
	// WriteSummary's answer is to normalize NOTHING, no trim and no
	// lower — while RunState.attributed and RunState.owned_by, on
	// the very same struct, DO strip and lower. So the fields go in padded,
	// mixed-case and full of controls, and the golden records what comes out.
	//
	// It doubles as the C0 escape table: across all of U+0000-U+001F,
	// Go emits \b, \f, \n, \r, \t as two-character escapes and
	// everything else as lowercase \u00XX. U+007F is not here:
	// TestWriteSummaryEscapesTerminalControls owns it, with the rest of the
	// set term.EscapeJSONControls rewrites.
	//
	// ALL THIRTY-TWO ARE ACTUALLY PRESENT, and that is load-bearing rather than
	// thorough: summary.go cites THIS case as proving the table, so a subset
	// would make that citation false — the comment would claim a guard the fixture does not
	// deliver. It previously drove only eleven (0x00, 0x08-0x0d, 0x1c-0x1f),
	// leaving 0x01-0x07 and 0x0e-0x1b unpinned, so a future change in that
	// gap would have been invisible to the test the comment points at.
	// Title carries 0x00-0x08, 0x0b-0x0c and 0x0e-0x1f; \t (0x09) is in Title
	// too; LostReason carries \n (0x0a) and \r (0x0d), which need to sit in a
	// field whose padding is also under test. Written as \x escapes, never as raw
	// bytes: a raw C0 byte is invisible to every reader and to every agent, and
	// an edit made from the rendered view deletes it silently (tevel-m9zu6.16).
	//
	// LostReason carries the padding AND the interior controls; it used to carry
	// only the controls, which left a strip on that one key surviving this table.
	// Phase is padded because it is the one field Stage() returns VERBATIM on a
	// run with no PR — `stage` is otherwise a constant word here, so nothing else
	// in this table would show a strip on it.
	verbatim := model.NewRunState("  tevel-F6  ")
	verbatim.Title = "  Mixed Case \t kept \x0b\x0c\x1c\x1d\x1e\x1f\x08\x00" +
		"\x01\x02\x03\x04\x05\x06\x07\x0e\x0f\x10\x11\x12\x13\x14" +
		"\x15\x16\x17\x18\x19\x1a\x1b raw  "
	verbatim.Domain = "  Rust  "
	verbatim.Phase = "  Build \x1c Phase  "
	verbatim.LostReason = "  line\nbreak\rand\ttab  "
	verbatim.Worktree = "  /w/spaced  "
	verbatim.LastEventTS = "  2026-07-28T12:03:00Z  "

	return map[string]model.RunState{
		"merged":      merged,
		"needs_input": needsInput,
		"bare":        bare,
		"draft":       draft,
		"verbatim":    verbatim,
	}
}

// TestWriteSummaryPinsTheBytes pins the exact bytes WriteSummary writes for each
// asciiCases run: indent=2, sorted keys, escaping off, one trailing newline.
//
// Bytes, not parsed values. A parsed comparison cannot fail on an escaping
// difference (`<` decodes to `<`), on indentation, on key order, or on the
// trailing newline — which is the whole of what this test is for. The goldens
// pin Go's current output; regenerate with SHACHAR_UPDATE_GOLDEN=1.
func TestWriteSummaryPinsTheBytes(t *testing.T) {
	for name, run := range asciiCases() {
		t.Run(name, func(t *testing.T) {
			_, got := writeSummary(t, run)
			testutil.Golden(t, filepath.Join("testdata", "golden", "TestWriteSummaryPinsTheBytes", name+".golden"), got)
		})
	}
}

// TestWriteSummaryEscapesTerminalControls is the unit-level pin: DEL, C1 and
// bidi controls reach summary.json as lowercase \uXXXX and parse back to the
// original string.
func TestWriteSummaryEscapesTerminalControls(t *testing.T) {
	title := "a\x7fb\u009bc\u202ed\u2066e"
	run := model.NewRunState("tevel-g8")
	run.Title = title

	_, got := writeSummary(t, run)
	want := `"title": "a\u007fb\u009bc\u202ed\u2066e"`
	if !bytes.Contains(got, []byte(want)) {
		t.Errorf("missing %s in:\n%q", want, got)
	}
	for _, raw := range []string{"\x7f", "\u009b", "\u202e", "\u2066"} {
		if bytes.Contains(got, []byte(raw)) {
			t.Errorf("raw %q survived in:\n%q", raw, got)
		}
	}
	if gotTitle := parseSummary(t, got)["title"]; gotTitle != title {
		t.Errorf("title round-trip = %q, want %q", gotTitle, title)
	}
}

func TestAllSummariesRetainsValidGenerationsAroundDamagedArchives(t *testing.T) {
	root := t.TempDir()
	names := []string{"run-20260101T000000Z", "run-20260102T000000Z", "run-20260103T000000Z", "run-20260104T000000Z", "run-20260105T000000Z"}
	for _, name := range names {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := WriteSummaryWith(filepath.Join(root, names[0]), model.RunState{RunID: "run"}, map[string]any{SummaryKeyRetired: true, SummaryKeyRetiredRoot: "old", SummaryKeyGeneration: 1, SummaryKeyNextGeneration: 2, "run_id": "wrong"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, names[1], SummaryFilename), []byte("{"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, names[0], SummaryFilename), filepath.Join(root, names[2], SummaryFilename)); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteSummaryWith(filepath.Join(root, names[4]), model.RunState{RunID: "run"}, map[string]any{SummaryKeyGeneration: 2}); err != nil {
		t.Fatal(err)
	}
	listed, err := ListArchives(root, "run")
	if err != nil || !reflect.DeepEqual(listed, names) {
		t.Fatalf("archives %v: %v", listed, err)
	}
	got, err := AllSummaries(root, "run")
	if err != nil || len(got) != 2 {
		t.Fatalf("summaries %v: %v", got, err)
	}
	if len(got[0]) != 18 || got[0]["run_id"] != "run" || got[0][SummaryKeyRetired] != true || got[0][SummaryKeyRetiredRoot] != "old" || got[0][SummaryKeyGeneration] != json.Number("1") || got[0][SummaryKeyNextGeneration] != json.Number("2") || got[1][SummaryKeyGeneration] != json.Number("2") {
		t.Fatalf("summaries: %#v", got)
	}
}

func TestListArchivesMissingAndUnreadableRoot(t *testing.T) {
	root := t.TempDir()
	names, err := ListArchives(filepath.Join(root, "missing"), "run")
	if err != nil || names != nil {
		t.Fatalf("missing root: %v, %v", names, err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListArchives(file, "run"); err == nil {
		t.Fatal("expected non-directory error")
	}
	if _, err := AllSummaries(file, "run"); err == nil {
		t.Fatal("expected non-directory error")
	}
}
