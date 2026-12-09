// Package adherence is the one definition of how closely a Build run followed
// its workflow, read out of journal records alone.
//
// It serves two requirements with one set of rules: "Orchestration adherence
// score is recorded on the run summary" (Score) and "Off-workflow detection
// reads the whole run" (Signs). Both read the same predicates —
// IsBuildPosition and DeclaresMolecule — so the park rule and the score cannot
// disagree about what a position report or a molecule declaration is.
//
// Everything here is pure: no clock, no I/O and no package-level mutable
// state. The same records always yield the same result, and the input is never
// modified. The package imports only internal/events, so internal/model may
// import it.
package adherence

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/tehomio/lotan/internal/events"
)

// Position prefixes: a fleet-lane Build run reports build.<step-id>, a
// direct-lane one build-direct.<step-id>.
const (
	fleetPrefix  = "build."
	directPrefix = "build-direct."
)

// The two review gates: the fleet lane's review-gate step and the direct
// lane's hygiene step.
const (
	fleetReviewGate  = fleetPrefix + "review-gate"
	directReviewGate = directPrefix + "hygiene"
)

// workerUsageEvent is telemetry.WorkerUsageEvent, spelled here so this
// package does not import telemetry; the tests pin the two equal by building
// their fixtures from telemetry's name.
const workerUsageEvent = "worker.usage"

// Final verbs Components.FinalVerb can carry.
const (
	FinalVerbCompleted = "completed"
	FinalVerbExhausted = "exhausted"
	FinalVerbBlocked   = "blocked"
	FinalVerbNone      = "none"
)

// Components is the orchestration adherence score of one Build run
// ("Orchestration adherence score is recorded on the run summary").
type Components struct {
	// Poured: a molecule declared in the scheduler's journal names the run,
	// or the run reported a build-direct.* position (the direct lane wisps
	// its molecule and never declares it).
	Poured bool
	// PersonasSpawned is the sum of subagent_calls over the run's
	// worker.usage records.
	PersonasSpawned int64
	// PositionReports counts the run's worker.phase records whose phase
	// IsBuildPosition accepts.
	PositionReports int64
	// ReviewGateRan: the run reported build.review-gate or
	// build-direct.hygiene.
	ReviewGateRan bool
	// FinalVerb is the last of worker.completed (completed), run.exhausted
	// (exhausted) and a worker-written run.blocked (blocked); none when the
	// run wrote none of them.
	FinalVerb string
}

// Map returns the score as run.summary data under exactly the keys poured,
// personas_spawned, position_reports, review_gate_ran and final_verb.
func (c Components) Map() map[string]any {
	return map[string]any{
		"poured":           c.Poured,
		"personas_spawned": c.PersonasSpawned,
		"position_reports": c.PositionReports,
		"review_gate_ran":  c.ReviewGateRan,
		"final_verb":       c.FinalVerb,
	}
}

// IsBuildPosition reports whether phase is a Build position report: true
// exactly when it starts with "build." (fleet lane) or "build-direct."
// (direct lane).
func IsBuildPosition(phase string) bool {
	return strings.HasPrefix(phase, fleetPrefix) || strings.HasPrefix(phase, directPrefix)
}

// DeclaresMolecule reports whether rec declares a molecule poured by runID:
// true exactly for a molecule.poured record whose string poured_by equals a
// non-empty runID and whose string root is non-empty. Declarations live in the
// scheduler run's journal, keyed by poured_by, never in the pouring run's.
func DeclaresMolecule(rec events.Event, runID string) bool {
	if rec.Event != events.MoleculePoured || runID == "" {
		return false
	}
	pouredBy, _ := rec.Data["poured_by"].(string)
	root, _ := rec.Data["root"].(string)
	return pouredBy == runID && root != ""
}

// Signs reports the two off-workflow signs of runID ("Off-workflow detection
// reads the whole run"): positionReported is true when any worker.phase
// record in runRecords is a Build position, moleculeDeclared when any record
// in schedulerRecords (the scheduler run's journal) declares a molecule
// poured by runID.
func Signs(runRecords, schedulerRecords []events.Event, runID string) (positionReported, moleculeDeclared bool) {
	for _, rec := range runRecords {
		if _, ok := buildPhase(rec); ok {
			positionReported = true
			break
		}
	}
	return positionReported, declared(schedulerRecords, runID)
}

// Score computes the adherence score of runID from its own journal
// (runRecords) and the scheduler run's journal (schedulerRecords).
func Score(runRecords, schedulerRecords []events.Event, runID string) Components {
	c := Components{
		Poured:    declared(schedulerRecords, runID),
		FinalVerb: FinalVerbNone,
	}
	for _, rec := range runRecords {
		if p, ok := buildPhase(rec); ok {
			c.PositionReports++
			if strings.HasPrefix(p, directPrefix) {
				c.Poured = true
			}
			if p == fleetReviewGate || p == directReviewGate {
				c.ReviewGateRan = true
			}
			continue
		}
		switch rec.Event {
		case workerUsageEvent:
			c.PersonasSpawned += subagentCalls(rec.Data["subagent_calls"])
		case events.WorkerCompleted:
			c.FinalVerb = FinalVerbCompleted
		case events.RunExhausted:
			c.FinalVerb = FinalVerbExhausted
		case events.RunBlocked:
			if rec.Actor == events.ActorWorker {
				c.FinalVerb = FinalVerbBlocked
			}
		}
	}
	return c
}

// buildPhase returns the phase of a worker.phase record that is a Build
// position.
func buildPhase(rec events.Event) (string, bool) {
	if rec.Event != events.WorkerPhase {
		return "", false
	}
	p, _ := rec.Data["phase"].(string)
	return p, IsBuildPosition(p)
}

// RetiresMolecule reports a valid retired root.
func RetiresMolecule(rec events.Event) (string, bool) {
	root, _ := rec.Data[events.RetiredRootKey].(string)
	return root, rec.Event == events.MoleculeRetired && root != ""
}

func declared(schedulerRecords []events.Event, runID string) bool {
	retired := map[string]bool{}
	for _, rec := range schedulerRecords {
		if root, ok := RetiresMolecule(rec); ok {
			retired[root] = true
		}
	}
	for _, rec := range schedulerRecords {
		root, _ := rec.Data[events.RetiredRootKey].(string)
		if DeclaresMolecule(rec, runID) && !retired[root] {
			return true
		}
	}
	return false
}

// subagentCalls reads a subagent_calls value the way telemetry's usage parse
// does: a non-negative integer (or a finite integral float within int64
// range); anything else counts as 0.
func subagentCalls(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return nonNegative(n)
		}
		if f, err := x.Float64(); err == nil {
			return integralFloat(f)
		}
	case float64:
		return integralFloat(x)
	case float32:
		return integralFloat(float64(x))
	case int:
		return nonNegative(int64(x))
	case int8:
		return nonNegative(int64(x))
	case int16:
		return nonNegative(int64(x))
	case int32:
		return nonNegative(int64(x))
	case int64:
		return nonNegative(x)
	case uint8:
		return int64(x)
	case uint16:
		return int64(x)
	case uint32:
		return int64(x)
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x)
		}
	}
	return 0
}

func nonNegative(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

func integralFloat(f float64) int64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || f < 0 || f >= 9223372036854775808.0 {
		return 0
	}
	return int64(f)
}
