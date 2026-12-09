package main

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/testutil"
)

func TestRenderReportGoldenPerSubtest(t *testing.T) {
	t.Run("every section in renderer order", func(t *testing.T) {
		renderAssertGolden(t, "every-section-in-renderer-order", renderEverySectionReport())
	})
	t.Run("fully empty report", func(t *testing.T) {
		renderAssertGolden(t, "fully-empty-report", scheduler.TickReport{})
	})
	t.Run("code-point column padding", func(t *testing.T) {
		renderAssertGolden(t, "code-point-column-padding", scheduler.TickReport{Actions: []scheduler.Action{{Kind: "é", RunID: "r", Detail: "done"}}})
	})
	t.Run("Go %q quoting", func(t *testing.T) {
		renderAssertGolden(t, "go-q-quoting", scheduler.TickReport{StuckHandoffs: []map[string]any{{"run": "r", "pane": "7", "tab": "tab\tstop", "kind": scheduler.StuckKindNotWorkerPane, "reason": "stuck"}}})
	})
	t.Run("rejection summary tie-break", func(t *testing.T) {
		renderAssertGolden(t, "rejection-summary-tie-break", scheduler.TickReport{Rejections: []map[string]string{{"bead": "z", "reason": "zebra"}, {"bead": "a", "reason": "alpha"}}})
	})
	t.Run("whole-document terminal scrub", func(t *testing.T) {
		renderAssertGolden(t, "whole-document-terminal-scrub", scheduler.TickReport{HomeTab: "home\x1b", SlavesTab: "\x07slaves", Actions: []scheduler.Action{{Kind: "spawn", Detail: "ok\u009b"}}})
	})
	t.Run("terminal escape completed across the document join", func(t *testing.T) {
		// ESC ends the first independently-built line. A terminal executes the
		// joined LF without leaving escape state, then dispatches the `p` that
		// begins "panes" as ESC p. The sequence therefore exists only after the
		// line slice is joined; neither field contains the completed sequence.
		report := scheduler.TickReport{SlavesTab: "scope\x1b"}
		renderAssertGolden(t, "terminal-escape-completed-across-the-document-join", report)

		originalScrub := renderScrubTerminalText
		calls := 0
		var scrubInput string
		renderScrubTerminalText = func(text string) string {
			calls++
			scrubInput = text
			return originalScrub(text)
		}
		defer func() { renderScrubTerminalText = originalScrub }()

		want := "home tab:     slaves tab: scope\n" +
			"panes: 0/0 used, 0 free\n" +
			"actions: none (nothing changed this tick)"
		if got := renderReport(report, false); got != want {
			t.Fatalf("cross-join scrub = %q, want the pinned bytes %q", got, want)
		}
		if calls != 1 || !strings.Contains(scrubInput, "scope\x1b\npanes") {
			t.Fatalf("scrub saw %d calls and input %q; want one final-document call containing the cross-join escape", calls, scrubInput)
		}
	})
	t.Run("non-ASCII report literals and literal bead count", func(t *testing.T) {
		renderAssertGolden(t, "non-ascii-report-literals-and-literal-bead-count", scheduler.TickReport{
			OpenPullRequests: []map[string]any{{"run": "r", "number": 3, "ci": "pending", "waiting_on_a_human": true}},
			Rejections:       []map[string]string{{"bead": "one", "reason": "busy"}},
		})
	})
	t.Run("verbose changes exactly archived runs and rejection detail", func(t *testing.T) {
		renderAssertGolden(t, "verbose-changes-exactly-archived-runs-and-rejection-detail", scheduler.TickReport{
			Runs: []map[string]any{
				{"run": "live", "stage": "build", "pane": "1", "pr": "", "title": "live"},
				{"run": "old", "stage": "archived", "pane": "", "pr": "4", "title": "old"},
			},
			Rejections: []map[string]string{{"bead": "b", "reason": "busy"}},
		})
	})
}

// renderAssertGolden pins the rendered report, quiet and verbose, one golden
// file per subtest and verbosity.
func renderAssertGolden(t *testing.T, slug string, report scheduler.TickReport) {
	t.Helper()
	for _, verbose := range []bool{false, true} {
		mode := "quiet"
		if verbose {
			mode = "verbose"
		}
		testutil.Golden(t, "testdata/golden/TestRenderReportGoldenPerSubtest/"+slug+"-"+mode+".golden", []byte(renderReport(report, verbose)))
	}
}

func renderEverySectionReport() scheduler.TickReport {
	return scheduler.TickReport{
		HomeTab:   "Agentic",
		SlavesTab: "Agentic-slaves",
		MaxPanes:  4,
		Active:    2,
		FreeSlots: 2,
		Actions:   []scheduler.Action{{Kind: "spawned", RunID: "run-1", Detail: "pane 3"}},
		Questions: []map[string]string{{"run": "run-q", "question_id": "q1", "question": "Proceed?", "options": "yes, no"}},
		Blocked:   []map[string]any{{"run": "run-b", "blocked_by": []string{"bead-2"}, "reason": "waiting", "source": "agent"}},
		Exhausted: []map[string]any{{"run": "run-e", "reason": "", "node": "verify", "source": "worker"}},
		Stalled:   []map[string]any{{"run": "run-s", "pane": "8", "reason": "screen unchanged"}},
		Runs: []map[string]any{
			{"run": "run-1", "stage": "build", "pane": "3", "pr": "", "title": "Port renderer"},
			{"run": "run-old", "stage": "archived", "pane": "", "pr": "5", "title": "Old run"},
		},
		Focuses: []map[string]any{{
			"epic": "epic-1", "unfinished": 3, "ready": 1, "active": 0, "title": "Finish", "note": "carefully",
			"awaiting_consent": []map[string]any{{"bead": "b", "title": "Sensitive"}},
		}},
		Rejections: []map[string]string{
			{"bead": "b1", "reason": "busy"}, {"bead": "b2", "reason": "busy"}, {"bead": "b3", "reason": "other"},
		},
		OpenPullRequests: []map[string]any{{"run": "run-pr", "number": 42, "ci": "pending", "waiting_on_a_human": true}},
		Errors:           []string{"tracker unavailable"},
	}
}
