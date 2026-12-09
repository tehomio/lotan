package conductor

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/health"
)

// RenderFailure is what a service that threw prints instead of a report.
//
// Keeps the loop's stdout invariant: exactly one document per service, a
// report or — on a failing one — this in its place.
//
// Both halves of the parenthetical describe the EPISODE, and they have to:
// Since is the episode's opening timestamp and survives a flap, so pairing it
// with Consecutive — the current *run* of failing ticks, which resets on every
// good one — would read as "1 in a row, since <hours ago>" for every failure
// of a flapping loop. Failures is the episode's count, so it climbs across a
// flap while Since stays put.
func RenderFailure(tickHealth health.TickHealth) string {
	since := ""
	if tickHealth.Since != "" {
		since = ", open since " + tickHealth.Since
	}
	return strings.Join([]string{
		fmt.Sprintf(
			"TICK FAILED — nothing was reconciled this tick (%d failed in this episode%s):",
			tickHealth.Failures, since,
		),
		"  " + tickHealth.LastError,
		"  the loop is still running; the next tick retries. " +
			"Full traceback on stderr, once per episode.",
	}, "\n")
}

// FailureDocument is the document a failed service fans out, the counterpart
// of [RenderFailure]: the --json document and the reports.jsonl stream's
// nested "report" both carry it. Its five keys are in struct
// declaration order, which IS the order a --json failure prints in.
//
// Carries both counters rather than choosing one, because a key names its
// scope where prose cannot: failures is the episode failing_since dates,
// consecutive is the current run of failing ticks.
type FailureDocument struct {
	TickFailed   bool   `json:"tick_failed"`
	Error        string `json:"error"`
	Failures     int    `json:"failures"`
	Consecutive  int    `json:"consecutive"`
	FailingSince string `json:"failing_since"`
}

// NewFailureDocument builds the --json failure document. FailingSince is the
// episode's Since verbatim, "" when the episode is undated.
func NewFailureDocument(tickHealth health.TickHealth) FailureDocument {
	return FailureDocument{
		TickFailed:   true,
		Error:        tickHealth.LastError,
		Failures:     tickHealth.Failures,
		Consecutive:  tickHealth.Consecutive,
		FailingSince: tickHealth.Since,
	}
}

// RotationOutcome is what one lockless rotation did, for a caller that must
// act on it.
//
// Code is the exit code (1 if the service failed). The HealthyOwners half is
// what stops a hand-run tick from closing a failure episode that its own
// rotation just opened: a service that THREW is swallowed by the service arm
// and journalled scheduler.tick_failed, so the caller cannot tell a failing
// service from a healthy one by the exit code alone. Closing an episode needs
// the evidence a tick RETURNED.
type RotationOutcome struct {
	// Code is 1 if the last service failed, else 0.
	Code int
	// HealthyOwners are the OWNERSHIP domains (the key an episode is
	// journalled under) whose service in this rotation returned. A service
	// that threw is absent, and so is every domain when the rotation served
	// nothing at all — no registration of the fleet's name.
	HealthyOwners []string
}
