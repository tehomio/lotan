package cli

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/scheduler"
)

func TestRenderReportEmptyReportKeepsItsThreeLines(t *testing.T) {
	got := renderReport(scheduler.TickReport{}, false)
	want := "home tab:     slaves tab: \n" +
		"panes: 0/0 used, 0 free\n" +
		"actions: none (nothing changed this tick)"
	if got != want {
		t.Fatalf("renderReport(empty) = %q, want %q", got, want)
	}
}

func TestRenderReportExplainsThrottleHoldWithoutDrains(t *testing.T) {
	const hold = "throttle cap 5 of 6: anthropic 80%"
	text := renderReport(scheduler.TickReport{Active: 5, MaxPanes: 6, FreeSlots: 1, WorkableUnevaluated: hold}, false)
	if !strings.Contains(text, hold) {
		t.Fatalf("tick text does not explain why the free pane is unavailable: %s", text)
	}
}

func TestRenderReportPadsColumnsByCodePoint(t *testing.T) {
	report := scheduler.TickReport{Actions: []scheduler.Action{{Kind: "é", RunID: "r", Detail: "done"}}}
	line := strings.Split(renderReport(report, false), "\n")[3]
	want := "  é                r                done"
	if line != want {
		t.Fatalf("action line = %q, want %q", line, want)
	}
}

func TestRenderReportOrdersTiedRejectionsByReason(t *testing.T) {
	report := scheduler.TickReport{Rejections: []map[string]string{
		{"bead": "b1", "reason": "zebra"},
		{"bead": "b2", "reason": "alpha"},
	}}
	got := renderReport(report, false)
	if !strings.Contains(got, "not picked up: 2 bead(s)\n  1 × alpha\n  1 × zebra") {
		t.Fatalf("tied rejection summary was not reason-ascending:\n%s", got)
	}
}

func TestRenderReportQuotesUntrustedTitlesWithGoQ(t *testing.T) {
	report := scheduler.TickReport{StuckHandoffs: []map[string]any{{
		"run": "r1", "pane": "7", "tab": "tab\tstop", "kind": scheduler.StuckKindNotWorkerPane, "reason": "stuck",
	}}}
	got := renderReport(report, false)
	if !strings.Contains(got, `"tab\tstop"`) {
		t.Fatalf("stuck handoff tab did not use Go %%q quoting: %q", got)
	}
}

func TestRenderReportVerboseChangesOnlyArchivedRunsAndRejectionDetail(t *testing.T) {
	report := scheduler.TickReport{
		Runs: []map[string]any{
			{"run": "live", "stage": "build", "pane": "1", "pr": "", "title": "live"},
			{"run": "old", "stage": "archived", "pane": "", "pr": "4", "title": "old"},
		},
		Rejections: []map[string]string{{"bead": "b1", "reason": "busy"}},
	}
	quiet := renderReport(report, false)
	verbose := renderReport(report, true)
	if strings.Contains(quiet, "old") || !strings.Contains(verbose, "old") {
		t.Fatalf("archived run verbose branch wrong\nquiet:\n%s\nverbose:\n%s", quiet, verbose)
	}
	if !strings.Contains(quiet, "  1 × busy") || strings.Contains(quiet, "  b1: busy") || !strings.Contains(verbose, "  b1: busy") {
		t.Fatalf("rejection verbose branch wrong\nquiet:\n%s\nverbose:\n%s", quiet, verbose)
	}
}

func TestRenderReportScrubsTheJoinedDocument(t *testing.T) {
	report := scheduler.TickReport{
		HomeTab: "home\x1b", SlavesTab: "\x07slaves",
		Actions: []scheduler.Action{{Kind: "spawn", Detail: "ok\u009b"}},
	}
	got := renderReport(report, false)
	for _, control := range []string{"\x1b", "\x07", "\u009b"} {
		if strings.Contains(got, control) {
			t.Fatalf("joined report retained terminal control %q: %q", control, got)
		}
	}
}

func TestRenderReportHomePaneStuckHandoffDoesNotAdviseClosing(t *testing.T) {
	report := scheduler.TickReport{StuckHandoffs: []map[string]any{{"run": "r1", "bead": "r1", "pane": "terminal_1",
		"tab": "Home", "kind": scheduler.StuckKindHomePane, "reason": "it is the supervisor's home pane"}}}
	out := renderReport(report, false)
	if !strings.Contains(out, "[r1] pane terminal_1 in tab \"Home\": it is the supervisor's home pane") {
		t.Errorf("missing stuck line in:\n%s", out)
	}
	for _, bad := range []string{"close the pane", "lotan release"} {
		if strings.Contains(out, bad) {
			t.Errorf("home-pane remedy contains %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "by hand") {
		t.Errorf("home-pane remedy lacks by-hand advice:\n%s", out)
	}
}

// A stuck entry whose kind is missing, empty, or one this binary does not know gets the by-hand
// advice, which never tells anyone to close the pane: only a not-worker-pane may be closed.
func TestRenderReportStuckHandoffWithoutAKnownKindFallsBackToByHandAdvice(t *testing.T) {
	for name, kind := range map[string]any{"missing": nil, "empty": "", "unknown": "some-future-kind", "non-string": 7} {
		t.Run(name, func(t *testing.T) {
			item := map[string]any{"run": "r1", "bead": "r1", "pane": "terminal_3", "tab": "Agentic slaves",
				"reason": "some reason"}
			if kind != nil {
				item["kind"] = kind
			}
			out := renderReport(scheduler.TickReport{StuckHandoffs: []map[string]any{item}}, false)
			if !strings.Contains(out, `[r1] pane terminal_3 in tab "Agentic slaves": some reason`) {
				t.Errorf("missing stuck line in:\n%s", out)
			}
			if !strings.Contains(out, "by hand") {
				t.Errorf("remedy lacks by-hand advice:\n%s", out)
			}
			for _, bad := range []string{"close the pane", "lotan release"} {
				if strings.Contains(out, bad) {
					t.Errorf("remedy contains %q:\n%s", bad, out)
				}
			}
		})
	}
}

func TestRenderReportListsStuckHandoffs(t *testing.T) {
	report := scheduler.TickReport{
		Stalled: []map[string]any{{"run": "s1", "pane": "terminal_1", "reason": "idle"}},
		StuckHandoffs: []map[string]any{{"run": "r1", "bead": "r1", "pane": "terminal_7",
			"tab": "Agentic slaves", "kind": scheduler.StuckKindNotWorkerPane, "reason": "it is not a worker pane in this fleet (a worker candidate in one of its worker tabs)"}},
	}
	report.Add("spawn", "r2", "d")
	out := renderReport(report, false)
	hdr := "HANDOFF STUCK — a forced handoff will not close these panes; a person must act:"
	for _, want := range []string{hdr, `[r1] pane terminal_7 in tab "Agentic slaves": it is not a worker pane`, "close the pane"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	st, hs, ac := strings.Index(out, "STALLED"), strings.Index(out, hdr), strings.Index(out, "actions:")
	if st < 0 || ac < 0 || (st >= hs || hs >= ac) {
		t.Errorf("order wrong: stalled=%d stuck=%d actions=%d in:\n%s", st, hs, ac, out)
	}
	if strings.Contains(renderReport(scheduler.TickReport{}, false), "HANDOFF STUCK") {
		t.Error("empty report renders a HANDOFF STUCK block")
	}
}

// TestRenderPausedLines pins the PAUSED lines: they follow the panes line
// directly, carry the note, and end in exactly one trailer chosen by whether
// any run still holds a pane. The pause names no fleet or domain: there is one.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#The tick report carries the fleet's pauses
func TestRenderPausedLines(t *testing.T) {
	t.Run("a pause with runs in flight", func(t *testing.T) {
		report := scheduler.TickReport{Active: 2, Pauses: []map[string]any{{
			"scope": "global", "domain": "", "set_by": "aaron", "set_at": "2026-10-28T05:00:00Z", "note": "",
		}}}
		lines := strings.Split(renderReport(report, false), "\n")
		want := []string{
			"PAUSED — no new work is admitted (set by aaron at 2026-10-28T05:00:00Z)",
			"  2 run(s) in flight keep draining and lost runs are still revived; lotan pause --clear resumes admission",
		}
		if len(lines) < 4 || lines[2] != want[0] || lines[3] != want[1] {
			t.Fatalf("lines after the panes line = %q, want %q", lines[2:], want)
		}
	})
	t.Run("a pause with a note and nothing in flight never names a domain", func(t *testing.T) {
		report := scheduler.TickReport{Pauses: []map[string]any{{
			"scope": "domain", "domain": "infra", "set_by": "aaron", "set_at": "2026-10-28T05:00:00Z", "note": "vault upgrade",
		}}}
		lines := strings.Split(renderReport(report, false), "\n")
		want := []string{
			"PAUSED — no new work is admitted (set by aaron at 2026-10-28T05:00:00Z)",
			"  note: vault upgrade",
			"  drained — no run holds a pane; lotan pause --clear resumes admission",
		}
		if len(lines) < 5 || lines[2] != want[0] || lines[3] != want[1] || lines[4] != want[2] {
			t.Fatalf("lines after the panes line = %q, want %q", lines[2:], want)
		}
	})
	t.Run("no pause renders no PAUSED line", func(t *testing.T) {
		if got := renderReport(scheduler.TickReport{Active: 1}, false); strings.Contains(got, "PAUSED") {
			t.Fatalf("an unpaused report rendered a PAUSED line:\n%s", got)
		}
	})
}

// TestRenderReportListsHumanGatedParks pins the NEEDS A PERSON block: a header
// counting the parked runs, then one line per run naming its bead, its blockers
// (or "(none named)") and the action a person must take, placed with the BLOCKED
// and EXHAUSTED blocks.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Tick report lists human-gated parks
func TestRenderReportListsHumanGatedParks(t *testing.T) {
	report := scheduler.TickReport{
		Blocked: []map[string]any{{"run": "b1", "blocked_by": []string{"x"}, "source": "worker"}},
		HumanGated: []scheduler.HumanGatedPark{
			{RunID: "r1", BeadID: "tevel-1", Blockers: []string{"tevel-9", "tevel-8"}, Kind: "needs-spec",
				Action: "start Research on the needs-spec amendment", ParkedAt: "2026-11-03T00:00:00Z"},
			{RunID: "r2", BeadID: "tevel-2", Kind: "exhausted", Action: "clear the exhaustion"},
		},
	}
	report.Add("spawn", "r3", "d")
	out := renderReport(report, false)
	want := "NEEDS A PERSON — 2 parked run(s):\n" +
		"  r1 (bead tevel-1) blocked by tevel-9, tevel-8: start Research on the needs-spec amendment\n" +
		"  r2 (bead tevel-2) blocked by (none named): clear the exhaustion"
	if !strings.Contains(out, want) {
		t.Fatalf("missing human-gated block %q in:\n%s", want, out)
	}
	bl, hg, ac := strings.Index(out, "BLOCKED"), strings.Index(out, "NEEDS A PERSON"), strings.Index(out, "actions:")
	if bl < 0 || ac < 0 || (bl >= hg || hg >= ac) {
		t.Errorf("order wrong: blocked=%d needs-a-person=%d actions=%d in:\n%s", bl, hg, ac, out)
	}
}

func TestRenderReportEmptyHumanGatedRendersNoBlock(t *testing.T) {
	base := scheduler.TickReport{Blocked: []map[string]any{{"run": "b1", "source": "worker"}}}
	withEmpty := base
	withEmpty.HumanGated = []scheduler.HumanGatedPark{}
	got, want := renderReport(withEmpty, false), renderReport(base, false)
	if got != want || strings.Contains(got, "NEEDS A PERSON") {
		t.Fatalf("empty HumanGated changed the report:\ngot:\n%s\nwant:\n%s", got, want)
	}
}
