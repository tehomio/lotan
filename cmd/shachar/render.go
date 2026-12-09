package main

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/term"
)

const (
	renderUnnamedExhaustion  = "(no reason given)"
	renderNoNamedBlocker     = "blocked (no blocking bead named)"
	renderNoHumanGateBlocker = "(none named)"
)

// renderScrubTerminalText is a seam for the placement control in the renderer
// tests. The scrub must see the joined document once: terminal escape state can
// survive the LF inserted by strings.Join and be completed by the next line.
var renderScrubTerminalText = term.ScrubTerminalText

func renderReport(report scheduler.TickReport, verbose bool) string {
	lines := []string{
		fmt.Sprintf("home tab: %s    slaves tab: %s", report.HomeTab, report.SlavesTab),
		panesLine(report),
	}
	if len(report.Focuses) == 0 && len(report.Pauses) == 0 && report.WorkableUnevaluated != "" {
		lines = append(lines, "workable not evaluated ("+report.WorkableUnevaluated+")")
	}
	lines = append(lines, pauseLines(report)...)
	lines = append(lines, drainLines(report)...)
	lines = append(lines, exhaustionLines(report)...)
	lines = append(lines, blockedLines(report)...)
	lines = append(lines, humanGatedLines(report)...)
	lines = append(lines, stalledLines(report)...)
	lines = append(lines, stuckHandoffLines(report)...)
	lines = append(lines, actionLines(report)...)
	lines = append(lines, questionLines(report)...)
	lines = append(lines, runLines(report, verbose)...)
	lines = append(lines, pullRequestLines(report)...)
	lines = append(lines, rejectionLines(report, verbose)...)
	lines = append(lines, errorLines(report)...)
	return renderScrubTerminalText(strings.Join(lines, "\n"))
}

func exhaustionLines(report scheduler.TickReport) []string {
	if len(report.Exhausted) == 0 {
		return nil
	}
	lines := []string{"EXHAUSTED — these runs gave up and will not retry on their own:"}
	for _, item := range report.Exhausted {
		line := fmt.Sprintf("  [%s] %s", renderString(item, "run"), renderOr(renderString(item, "reason"), renderUnnamedExhaustion))
		if node := renderString(item, "node"); node != "" {
			line += fmt.Sprintf("  (at %s)", node)
		}
		line += fmt.Sprintf("  (reported by %s)", renderOr(renderString(item, "source"), "unknown"))
		lines = append(lines, line)
	}
	return lines
}

func blockedLines(report scheduler.TickReport) []string {
	if len(report.Blocked) == 0 {
		return nil
	}
	lines := []string{"BLOCKED — investigate the blocker before anything else:"}
	for _, item := range report.Blocked {
		line := fmt.Sprintf("  [%s] %s", renderString(item, "run"), renderBlockedByPhrase(item["blocked_by"]))
		if reason := renderString(item, "reason"); reason != "" {
			line += ": " + reason
		}
		line += fmt.Sprintf("  (reported by %s)", renderOr(renderString(item, "source"), "unknown"))
		lines = append(lines, line)
	}
	return lines
}

// humanGatedLines is the NEEDS A PERSON block: one line per parked run whose park only a person can
// clear, naming its bead, its blockers and the action needed. No human-gated park prints nothing. The
// values arrive scrubbed by the scheduler, and renderReport scrubs the joined document again.
func humanGatedLines(report scheduler.TickReport) []string {
	if len(report.HumanGated) == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("NEEDS A PERSON — %d parked run(s):", len(report.HumanGated))}
	for _, park := range report.HumanGated {
		lines = append(lines, fmt.Sprintf("  %s (bead %s) blocked by %s: %s", park.RunID, park.BeadID,
			renderOr(strings.Join(park.Blockers, ", "), renderNoHumanGateBlocker), park.Action))
	}
	return lines
}

func stalledLines(report scheduler.TickReport) []string {
	if len(report.Stalled) == 0 {
		return nil
	}
	lines := []string{"STALLED — nothing is happening in these panes; go and look:"}
	for _, item := range report.Stalled {
		lines = append(lines, fmt.Sprintf("  [%s] pane %s: %s", renderString(item, "run"),
			renderOr(renderString(item, "pane"), "-"), renderString(item, "reason")))
	}
	return lines
}

func stuckHandoffLines(report scheduler.TickReport) []string {
	if len(report.StuckHandoffs) == 0 {
		return nil
	}
	lines := []string{"HANDOFF STUCK — a forced handoff will not close these panes; a person must act:"}
	for _, item := range report.StuckHandoffs {
		lines = append(lines, fmt.Sprintf(
			"  [%s] pane %s in tab %q: %s — %s",
			renderString(item, "run"), renderOr(renderString(item, "pane"), "-"),
			renderString(item, "tab"), renderString(item, "reason"), stuckHandoffRemedyFor(renderString(item, "kind"))))
	}
	return lines
}

// stuckHandoffRemedyFor is the operator advice for one stuck handoff, chosen by its stable kind;
// the tick report and the status line share it.
// Only a not-worker-pane may be told to close the pane. `shachar release` would close (and
// signal the wrapper of) a home pane that sits in a worker tab, so no kind suggests it; the
// home pane and any unknown kind get the by-hand advice, which never names closing the pane.
func stuckHandoffRemedyFor(kind string) string {
	if kind == scheduler.StuckKindNotWorkerPane {
		return "its agent may still be running; once it has exited, close the pane and the next tick finishes the handoff"
	}
	return "the scheduler will not close this pane (never the supervisor's home pane); a person must end the run's agent and resolve the run by hand"
}

func actionLines(report scheduler.TickReport) []string {
	if len(report.Actions) == 0 {
		return []string{"actions: none (nothing changed this tick)"}
	}
	lines := []string{"actions:"}
	for _, action := range report.Actions {
		lines = append(lines, fmt.Sprintf("  %s %s %s", renderPad(action.Kind, 16), renderPad(renderOr(action.RunID, "-"), 16), action.Detail))
	}
	return lines
}

func questionLines(report scheduler.TickReport) []string {
	if len(report.Questions) == 0 {
		return nil
	}
	lines := []string{"NEEDS INPUT:"}
	for _, question := range report.Questions {
		line := fmt.Sprintf("  [%s] %s: %s", question["run"], question["question_id"], question["question"])
		if options := question["options"]; options != "" {
			line += fmt.Sprintf("  (options: %s)", options)
		}
		lines = append(lines, line)
	}
	return lines
}

func runLines(report scheduler.TickReport, verbose bool) []string {
	var lines []string
	for _, run := range report.Runs {
		if !verbose && renderString(run, "stage") == "archived" {
			continue
		}
		if len(lines) == 0 {
			lines = append(lines, "runs:")
		}
		lines = append(lines, fmt.Sprintf("  %s %s pane=%s pr=%s  %s",
			renderPad(renderString(run, "run"), 18), renderPad(renderString(run, "stage"), 14),
			renderPad(renderOr(renderString(run, "pane"), "-"), 12), renderOr(renderString(run, "pr"), "-"), renderString(run, "title")))
	}
	return lines
}

func pullRequestLines(report scheduler.TickReport) []string {
	if len(report.OpenPullRequests) == 0 {
		return nil
	}
	lines := []string{"open pull requests (merged by their own pane, not here):"}
	for _, pr := range report.OpenPullRequests {
		line := fmt.Sprintf("  [%s] PR#%v ci=%v", renderString(pr, "run"), pr["number"], pr["ci"])
		if waiting, _ := pr["waiting_on_a_human"].(bool); waiting {
			line += "  ⇦ waiting on a human"
		}
		lines = append(lines, line)
	}
	return lines
}

func rejectionLines(report scheduler.TickReport, verbose bool) []string {
	if len(report.Rejections) == 0 {
		return nil
	}
	lines := []string{fmt.Sprintf("not picked up: %d bead(s)", len(report.Rejections))}
	if verbose {
		for _, item := range report.Rejections {
			lines = append(lines, fmt.Sprintf("  %s: %s", item["bead"], item["reason"]))
		}
		return lines
	}
	for _, item := range summariseRejections(report) {
		lines = append(lines, fmt.Sprintf("  %d × %s", item.Count, item.Reason))
	}
	return lines
}

func errorLines(report scheduler.TickReport) []string {
	if len(report.Errors) == 0 {
		return nil
	}
	lines := []string{"errors:"}
	for _, message := range report.Errors {
		lines = append(lines, "  "+message)
	}
	return lines
}

// pauseLines names each operator pause in effect, then one
// trailer: what is still running while admission is closed, and how to
// reopen it. No pause prints nothing.
func pauseLines(report scheduler.TickReport) []string {
	if len(report.Pauses) == 0 {
		return nil
	}
	var lines []string
	for _, pause := range report.Pauses {
		setBy, setAt := renderString(pause, "set_by"), renderString(pause, "set_at")
		lines = append(lines, fmt.Sprintf("PAUSED — no new work is admitted (set by %s at %s)", setBy, setAt))
		if note := renderString(pause, "note"); note != "" {
			lines = append(lines, fmt.Sprintf("  note: %s", note))
		}
	}
	if report.Active > 0 {
		lines = append(lines, fmt.Sprintf("  %d run(s) in flight keep draining and lost runs are still revived; ", report.Active)+
			config.Program+" pause --clear resumes admission")
	} else {
		lines = append(lines, "  drained — no run holds a pane; "+config.Program+" pause --clear resumes admission")
	}
	return lines
}

// drainLines renders the tick report's drain entries as one `drains:` block:
// a line per entry, the one sentence saying only drained work is admitted,
// then each entry's note and the no-auto beads awaiting a release.
func drainLines(report scheduler.TickReport) []string {
	if len(report.Focuses) == 0 {
		return nil
	}
	lines := []string{"drains:"}
	for _, drain := range report.Focuses {
		// A tick that never ran selection never counted the drain's
		// workable beads: "ready" is then a placeholder 0, and printing it
		// as "0 workable now" reads as a drain waiting on its own blockers
		// when the fleet is full or misconfigured (tevel-iw6l22).
		workable := fmt.Sprintf("%v workable now", drain["ready"])
		if report.WorkableUnevaluated != "" {
			workable = "workable not evaluated (" + report.WorkableUnevaluated + ")"
		}
		line := fmt.Sprintf("  %s %s: %v unfinished, %s, %v active",
			drainKind(drain), renderString(drain, "epic"), drain["unfinished"], workable, drain["active"])
		suffix, pulledIn := drainCeilingLines(drain)
		line += suffix
		if title := renderString(drain, "title"); title != "" {
			line += fmt.Sprintf("  (%s)", title)
		}
		lines = append(lines, line)
		lines = append(lines, pulledIn...)
	}
	lines = append(lines, "  only drained work is admitted; "+config.Program+" drain remove <id> ends one")
	for _, drain := range report.Focuses {
		if note := renderString(drain, "note"); note != "" {
			lines = append(lines, "  note: "+note)
		}
		awaiting := renderMaps(drain["awaiting_consent"])
		if len(awaiting) > 0 {
			lines = append(lines, fmt.Sprintf("  AWAITING YOUR WORD — %d bead(s) are labelled no-auto; release each one you want worked:", len(awaiting)))
			for _, item := range awaiting {
				lines = append(lines, fmt.Sprintf("    %s drain allow %s    # %s", config.Program, renderString(item, "bead"), renderString(item, "title")))
			}
		}
	}
	return lines
}

// drainKind is "bead" for a one-bead drain entry and "epic" otherwise; an
// entry that carries no kind is an epic drain.
func drainKind(drain map[string]any) string {
	if renderString(drain, "kind") == "bead" {
		return "bead"
	}
	return "epic"
}

// drainCeilingLines renders what a ceiling drain (non-null max_priority)
// adds to its tick drain line: the suffix stating its ceiling and what it
// leaves above it, and one line per blocker pulled in from outside the epic.
// A ceiling-less drain adds nothing.
func drainCeilingLines(drain map[string]any) (string, []string) {
	if drain["max_priority"] == nil {
		return "", nil
	}
	suffix := fmt.Sprintf(", ceiling P%s, %v above it left untouched",
		renderLevel(drain["max_priority"]), drain["above_ceiling"])
	var lines []string
	for _, item := range renderMaps(drain["pulled_in"]) {
		lines = append(lines, fmt.Sprintf("    pulled in from outside: %s (P%s, ranks P%s) %s",
			renderString(item, "id"), renderLevel(item["priority"]), renderLevel(item["rank"]), renderString(item, "title")))
	}
	return suffix, lines
}

func panesLine(report scheduler.TickReport) string {
	return fmt.Sprintf("panes: %d/%d used, %d free", report.Active, report.MaxPanes, report.FreeSlots)
}

type renderRejectionSummary struct {
	Reason string
	Count  int
}

func summariseRejections(report scheduler.TickReport) []renderRejectionSummary {
	counts := make(map[string]int)
	for _, item := range report.Rejections {
		counts[item["reason"]]++
	}
	out := make([]renderRejectionSummary, 0, len(counts))
	for reason, count := range counts {
		out = append(out, renderRejectionSummary{Reason: reason, Count: count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

func renderPad(value string, width int) string {
	if missing := width - utf8.RuneCountInString(value); missing > 0 {
		return value + strings.Repeat(" ", missing)
	}
	return value
}

func renderOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// renderLevel renders a priority level from a report value: the int a live
// tick stores, or the float64 a JSON-decoded report carries. A missing level
// (a bead with no priority) renders as "?".
func renderLevel(value any) string {
	if value == nil {
		return "?"
	}
	return fmt.Sprintf("%v", value)
}

func renderString(item map[string]any, key string) string {
	value, _ := item[key].(string)
	return value
}

// renderMaps normalises a report list of objects. It accepts the
// []map[string]string the scheduler stores on a live tick (fillFocusReport's
// awaiting_consent), the []map[string]any a hand-built report carries, and the
// []any of maps a JSON-decoded report carries; anything else renders as none.
func renderMaps(value any) []map[string]any {
	switch items := value.(type) {
	case []map[string]any:
		return items
	case []map[string]string:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			out = append(out, renderAnyMap(item))
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			switch mapped := item.(type) {
			case map[string]any:
				out = append(out, mapped)
			case map[string]string:
				out = append(out, renderAnyMap(mapped))
			}
		}
		return out
	}
	return nil
}

func renderAnyMap(item map[string]string) map[string]any {
	out := make(map[string]any, len(item))
	for key, value := range item {
		out[key] = value
	}
	return out
}

func renderBlockedByPhrase(value any) string {
	var blockers []string
	switch values := value.(type) {
	case []string:
		blockers = values
	case []any:
		for _, value := range values {
			if blocker, ok := value.(string); ok {
				blockers = append(blockers, blocker)
			}
		}
	}
	if len(blockers) == 0 {
		return renderNoNamedBlocker
	}
	return "blocked by " + strings.Join(blockers, ", ")
}
