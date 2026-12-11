package compact

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
)

// humanAlertID is the charset a run id or bead id must match to be typed into the home pane.
var humanAlertID = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

// AlertOutcome is what one human-gate alert attempt did.
type AlertOutcome struct {
	Sent   bool     // the line was typed
	Runs   []string // run ids alerted, report order (raw, as journaled); nil when not sent
	Epics  []string // epic ids whose closeout was alerted, report order; nil when not sent
	Errors []string
}

// Describe renders AlertOutcome as one line for the conductor's notify seam
// (same %q rule as Outcome.Describe).
func (o AlertOutcome) Describe() string {
	if !o.Sent {
		return fmt.Sprintf("home pane NOT alerted: %q", strings.Join(o.Errors, "; "))
	}
	if len(o.Epics) > 0 {
		return fmt.Sprintf("home pane alerted — %d parked run(s) and %d epic closeout(s) need a person: %q",
			len(o.Runs), len(o.Epics), strings.Join(append(append([]string{}, o.Runs...), o.Epics...), ", "))
	}
	return fmt.Sprintf("home pane alerted — %d parked run(s) need a person: %q",
		len(o.Runs), strings.Join(o.Runs, ", "))
}

// humanAlertSafe returns id when it is safe to type into a pane, else a fixed pointer to the CLI.
func humanAlertSafe(id string) string {
	if humanAlertID.MatchString(id) {
		return id
	}
	return "see " + config.Program + " status"
}

// humanGatePhrase is the fixed, tracker-free phrase for a park kind.
func humanGatePhrase(kind string) string {
	switch kind {
	case scheduler.GateKindNeedsSpec:
		return "needs Research"
	case scheduler.GateKindExcludedLabel:
		return "blocker is parked by a label"
	case scheduler.GateKindOutsideFocus:
		return "blocker is outside the focus"
	case scheduler.GateKindExhausted:
		return "exhausted"
	case scheduler.GateKindUnnamedBlock:
		return "blocked, no blocker named"
	case scheduler.GateKindStrand:
		return "worker died repeatedly"
	default:
		return "needs a person"
	}
}

// ComposeHumanAlert renders every park as one whitespace-collapsed line. It
// reads ONLY RunID, BeadID and Kind — never Action or Blockers, which carry
// tracker text — and ids outside [A-Za-z0-9._:-] are replaced by a fixed
// pointer to the CLI. No parks yields "".
func ComposeHumanAlert(parks []scheduler.HumanGatedPark) string {
	if len(parks) == 0 {
		return ""
	}
	entries := make([]string, len(parks))
	for i, p := range parks {
		entries[i] = fmt.Sprintf("%s (bead %s): %s", humanAlertSafe(p.RunID), humanAlertSafe(p.BeadID), humanGatePhrase(p.Kind))
	}
	line := fmt.Sprintf("%s: %d parked run(s) need a person - %s - see %s status",
		config.Program, len(parks), strings.Join(entries, "; "), config.Program)
	return strings.Join(strings.Fields(line), " ")
}

// closeoutPhrase is the fixed, workflow-free phrase for a closeout stage.
func closeoutPhrase(stage model.CloseoutStage) string {
	if stage == model.CloseoutReleaseFailed {
		return "epic release failed"
	}
	return "epic release PR awaiting approval"
}

// ComposeCloseoutAlert renders every closeout alert as one whitespace-collapsed
// line. It reads ONLY Epic and Stage — never Phrase, UpdatedAt or anything
// that could carry tracker or workflow text — and an epic id outside
// [A-Za-z0-9._:-] is replaced by a fixed pointer to the CLI. No alerts yields "".
func ComposeCloseoutAlert(alerts []scheduler.EpicCloseoutAlert) string {
	if len(alerts) == 0 {
		return ""
	}
	entries := make([]string, len(alerts))
	for i, a := range alerts {
		entries[i] = fmt.Sprintf("%s: %s", humanAlertSafe(a.Epic), closeoutPhrase(a.Stage))
	}
	line := fmt.Sprintf("%s: %d epic closeout(s) need a person - %s - see %s status",
		config.Program, len(alerts), strings.Join(entries, "; "), config.Program)
	return strings.Join(strings.Fields(line), " ")
}

func humanAlertJournalFailure(paneID, event, runID string, err error) string {
	return fmt.Sprintf("alerted %q but could not journal %q for %q: %q", paneID, event, runID, err)
}

// AlertHumanGated types one batched line into the home pane naming every
// park in report.HumanGated that needs a person and every closeout in
// report.CloseoutAlerts (a failed release, or a release PR awaiting a human's
// merge); with both, the two fixed-wording sentences share the one line.
// epic.closeout_alerted is journaled on the scheduler journal per closeout
// after a successful write, and the fold then drops the closeout from the
// next report until a new episode starts.
//
// It is enabled-only: [compact].enabled is the assertion that an agent reads
// the home pane, so a disabled compactor (or one with no home pane, or a
// report with nothing pending) does nothing — no DumpScreen, no WriteChars,
// no journal. It uses the same settle test as the reset and defers (Sent
// false, nothing typed or journaled) while the pane is moving, since text
// typed mid-turn would arrive as a prompt; an unreadable pane, or settling
// disabled by a zero duration, proceeds. The alert fires once per park
// episode: run.human_alerted is journaled per run only after a successful
// write, and the fold then drops the park from the next report. A failed
// write journals nothing, so the next tick retries. It adds no config key
// and reuses settle_poll_seconds / settle_timeout_seconds. It never touches
// the reset's cooldown, nonce, closed-bead or prompts state.
func (c *Compactor) AlertHumanGated(report *scheduler.TickReport) *AlertOutcome {
	if !c.config.Compact.Enabled || c.homePaneID == "" || report == nil ||
		(len(report.HumanGated) == 0 && len(report.CloseoutAlerts) == 0) {
		return nil
	}
	paneID := c.homePaneID
	alert := &AlertOutcome{}
	probe := Outcome{}
	before := c.sampleUntilStable(paneID, &probe, "before the human alert")
	alert.Errors = append(alert.Errors, probe.Errors...)
	if before.Readable && !before.Stable {
		alert.Errors = append(alert.Errors, fmt.Sprintf(
			"%s is still repainting, so its agent is mid-turn — an alert typed now would "+
				"arrive as a prompt; deferring the alert to a later tick", paneID))
		return alert
	}
	var lines []string
	for _, line := range []string{ComposeHumanAlert(report.HumanGated), ComposeCloseoutAlert(report.CloseoutAlerts)} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	line := strings.Join(lines, " ")
	if err := c.mux.WriteChars(paneID, line); err != nil {
		alert.Errors = append(alert.Errors, fmt.Sprintf("could not type the human alert into %s: %v", paneID, err))
		return alert
	}
	alert.Sent = true
	for _, park := range report.HumanGated {
		alert.Runs = append(alert.Runs, park.RunID)
		if _, err := c.store.Record(park.RunID, events.RunHumanAlerted, map[string]any{
			"run_id": park.RunID, "parked_at": park.ParkedAt, "channel": "home_pane",
		}, events.ActorScheduler); err != nil {
			c.notify(humanAlertJournalFailure(paneID, events.RunHumanAlerted, park.RunID, err))
		}
	}
	for _, closeout := range report.CloseoutAlerts {
		alert.Epics = append(alert.Epics, closeout.Epic)
		if _, err := c.store.Record(config.SchedulerRunID, events.EpicCloseoutAlerted, map[string]any{
			"epic": closeout.Epic, "updated_at": closeout.UpdatedAt, "channel": "home_pane",
		}, events.ActorScheduler); err != nil {
			c.notify(humanAlertJournalFailure(paneID, events.EpicCloseoutAlerted, closeout.Epic, err))
		}
	}
	return alert
}
