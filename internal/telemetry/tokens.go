package telemetry

import (
	"regexp"

	"go.opentelemetry.io/otel/attribute"
)

var tokensSafePattern = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,127}$")

// SafeToken returns (s, true) when s is a bounded lowercase token, else
// ("", false). It is the only way a detail token (step, mol, arm, parent,
// domain, bead, outcome) or a journaled epic, epic_root or blocked_by entry
// becomes an attribute, and the only way a non-allowlisted journal data key
// names one. Go's dollar anchor is end-of-text, so a trailing
// newline is rejected.
func SafeToken(s string) (string, bool) {
	if tokensSafePattern.MatchString(s) {
		return s, true
	}
	return "", false
}

// TokenAttr builds a string attribute from token when SafeToken accepts it;
// otherwise it returns the zero KeyValue and false.
func TokenAttr(key attribute.Key, token string) (attribute.KeyValue, bool) {
	if v, ok := SafeToken(token); ok {
		return key.String(v), true
	}
	return attribute.KeyValue{}, false
}

// ReleaseKind is the closed set of reasons a claim is released.
type ReleaseKind string

// The closed ReleaseKind values.
const (
	ReleaseDeadWorker      ReleaseKind = "dead_worker"
	ReleaseThrottleHandoff ReleaseKind = "throttle_handoff"
	ReleaseSpawnFailed     ReleaseKind = "spawn_failed"
)

// Valid reports whether k is one of the declared ReleaseKind constants.
func (k ReleaseKind) Valid() bool {
	switch k {
	case ReleaseDeadWorker, ReleaseThrottleHandoff, ReleaseSpawnFailed:
		return true
	}
	return false
}

// RunResult is the closed set of run outcomes.
type RunResult string

// The closed RunResult values.
const (
	RunFailed          RunResult = "failed"
	RunLost            RunResult = "lost"
	RunReleased        RunResult = "released"
	RunBlocked         RunResult = "blocked"
	RunExhausted       RunResult = "exhausted"
	RunSuperseded      RunResult = "superseded"
	RunLanded          RunResult = "landed"
	RunClosedWithoutPR RunResult = "closed_without_pr"
	RunAbandoned       RunResult = "abandoned"
)

// Valid reports whether r is one of the declared RunResult constants.
func (r RunResult) Valid() bool {
	switch r {
	case RunFailed, RunLost, RunReleased, RunBlocked, RunExhausted, RunSuperseded,
		RunLanded, RunClosedWithoutPR, RunAbandoned:
		return true
	}
	return false
}

// WorkflowOutcome is the closed set of workflow outcomes.
type WorkflowOutcome string

// The closed WorkflowOutcome values.
const (
	WorkflowCompleted  WorkflowOutcome = "completed"
	WorkflowSuperseded WorkflowOutcome = "superseded"
	WorkflowBlocked    WorkflowOutcome = "blocked"
	WorkflowExhausted  WorkflowOutcome = "exhausted"
	WorkflowAbandoned  WorkflowOutcome = "abandoned"
)

// Valid reports whether o is one of the declared WorkflowOutcome constants.
func (o WorkflowOutcome) Valid() bool {
	switch o {
	case WorkflowCompleted, WorkflowSuperseded, WorkflowBlocked,
		WorkflowExhausted, WorkflowAbandoned:
		return true
	}
	return false
}
