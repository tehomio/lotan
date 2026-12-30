// Package supervisorrun is the managed supervisor runtime's operational state,
// plugin fingerprinting and harness driver: the runtime-state.json store that
// survives a Pi session recycle, the recycle deferral gate, the PluginRegistry
// that reports the skill/plugin fingerprint a recycle is keyed on, and the
// HarnessDriver boundary with its `pi --mode rpc` implementation (PiRPCDriver).
//
// # Runner
//
// Runner (runner.go, loops.go) is the orchestrator. It runs the Hub and local
// heartbeats, the opt-in Vault renew, the /tmp cleanup and the status snapshot
// in Go, and wakes the LLM only for a new anomaly or human input: anomaly wakes
// coalesce into one prompt sent when no turn is active, and a persisting
// anomaly wakes once. Recycles (idle, plugin fingerprint, operator) are
// recorded as pending and run only when CanRecycle allows. A crashed harness
// restarts with 1s to 30s exponential backoff and is re-hydrated from the
// state file. The Hub bridge, attach socket and live plugin registry plug in
// through RunnerConfig (heartbeat sinks, Send, OnEvent/OnWake, PluginRegistry).
//
// # Hub bridge and attach socket
//
// Feed (attach_server.go) fans the runner's driver events, wakes and state
// changes out; wire Feed.OnDriverEvent and Feed.OnWake into RunnerConfig and run
// Feed.Watch against the Store. Dispatcher turns operator commands into runner
// Inputs. HubBridge (hub_bridge.go) dials lotan-server outbound, opens the
// SupervisorConnect stream with bearer-token metadata, pushes state and events
// and answers the Hub's commands; a Hub that is down, refuses the token or
// predates the RPC only costs a logged note and a backoff retry. AttachServer
// serves the same feed and commands to `lotan supervisor attach` as NDJSON over a
// 0600 Unix socket in the 0700 supervisor directory, refusing any peer whose UID
// (SO_PEERCRED on Linux, LOCAL_PEERCRED on macOS) is not the runner's.
//
// # Prompt panes
//
// With RunnerConfig.Prompts.Launcher set, the runner opens one interactive
// prompt pane per pending question and approval card (prompt_panes.go), at
// startup, every PromptReconcileInterval, right after an approval input or
// flow result, and at once on a Hub-pushed worker-question wake. The full prompt goes into a private 0600 file under
// PromptFileDir, and the pane's argv is one short line naming it. A pane is
// closed and its file removed once its item resolves; RuntimeState.PromptPanes
// lets a restart adopt panes instead of duplicating them, and each item gets
// at most MaxPromptSpawns launches. Shutdown leaves the panes open. A new
// question first wakes the LLM for triage (question_triage.go); its pane opens
// only once the LLM escalates it, the triage times out, or the LLM is
// unavailable. Without a launcher (a headless host) question triage still
// runs, and a question it hands to the operator becomes a needs_decision
// escalation instead of a pane, resolved once the question is answered.
//
// # Triage
//
// A judgeable server wake (JudgeableWakeKinds) opens its escalation as
// "triaging", hidden from the operator, while the LLM verifies it (triage.go).
// It fails open to needs_decision when its deadline passes (the queue
// backstop until the wake is delivered, then the delivery-anchored SLA, once
// extendable with ExtendTriage), when the wake cannot be delivered, or when
// the harness is down.
//
// # Severity and answer memory
//
// Every escalation carries a severity derived from its facts
// (supervisorflows.Classify), a subject and a cause. A sev1 wake opens its
// escalation at once, never triaging; one subject is open once. An operator's
// answer (answers.go) keeps its subject quiet until the state gets worse;
// closed escalations stay a day in RecentlyClosed for the digest.
//
// # Files
//
// runtime-state.json lives in the private supervisor directory
// (config.SupervisorDir, 0700) as a 0600 file replaced atomically under an
// flock on runtime-state.lock, using the same fspath helpers and write
// pattern as internal/supervisor's registry. A file that fails to parse or
// carries an unknown schema version is treated as empty and rewritten by the
// next update; it never crashes the runner. Tokens are never stored here.
package supervisorrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	runtimeSchemaVersion = 1
	runtimeLockName      = "runtime-state.lock"
	lockTimeout          = 30 * time.Second
	maxStateBytes        = 1 << 20
	// maxResolvedApprovals bounds RuntimeState.ResolvedApprovals so the state
	// file stays far below maxStateBytes.
	maxResolvedApprovals = 256
	loadRetries          = 5
	// maxEscalations bounds RuntimeState.Escalations. Sev1 records are never
	// evicted, so only sev1 records can take the list past it.
	maxEscalations = 32
	// maxRecentlyClosed and recentlyClosedTTL bound RuntimeState.RecentlyClosed.
	maxRecentlyClosed = 32
	recentlyClosedTTL = 24 * time.Hour
	// maxAnswers and answerTTL bound RuntimeState.Answers.
	maxAnswers = 128
	answerTTL  = 30 * 24 * time.Hour
	// maxReleaseRuns bounds RuntimeState.ReleaseRuns.
	maxReleaseRuns = 32
	// maxPendingWakes bounds RuntimeState.PendingWakes.
	maxPendingWakes = 32
	// maxDigestEntries bounds RuntimeState.DigestQueue.
	maxDigestEntries = 64
)

// RuntimeState is the supervisor's externalized operational state
// (design supervisor-runtime §3).
type RuntimeState struct {
	SchemaVersion      int              `json:"schema_version"`
	SupervisorID       string           `json:"supervisor_id"`
	UpdatedAt          time.Time        `json:"updated_at"`
	SessionGeneration  int              `json:"session_generation"`
	PluginFingerprint  string           `json:"plugin_fingerprint"`
	RecyclePending     bool             `json:"recycle_pending"`
	RecycleReason      string           `json:"recycle_reason"`
	Context            ContextMeter     `json:"context"`
	ActiveSkills       []string         `json:"active_skills"`
	ActivePlugins      []ActivePlugin   `json:"active_plugins"`
	InFlightSubagents  []SubagentRecord `json:"in_flight_subagents"`
	PendingApprovals   []ApprovalRecord `json:"pending_approvals"`
	ResetCounters      map[string]int   `json:"reset_counters"`
	LastStatusSnapshot *StatusSnapshot  `json:"last_status_snapshot"`
	// Flows records each deterministic flow's run metrics, by flow name.
	Flows map[string]FlowStatus `json:"flows,omitempty"`
	// ResolvedApprovals holds the decided approvals by ID, so a decision
	// survives a restart. It keeps at most maxResolvedApprovals entries; the
	// oldest ResolvedAt are evicted first. Older binaries ignore the field.
	ResolvedApprovals map[string]ApprovalDecisionRecord `json:"resolved_approvals,omitempty"`
	// PromptPanes tracks the interactive prompt pane of each pending question
	// and approval, by prompt key. Shutdown leaves the panes open; the next
	// run adopts them from here. Older files load with nil.
	PromptPanes map[string]PromptPaneRecord `json:"prompt_panes,omitempty"`
	// Escalations are the open conditions the supervisor handed to the
	// operator, oldest first, at most maxEscalations. Resolving one deletes
	// it. Older binaries ignore the field and drop it on their next write.
	Escalations []EscalationRecord `json:"escalations,omitempty"`
	// RecentlyClosed are the escalations closed in the last 24 hours, newest
	// first, at most maxRecentlyClosed, with ClosedAt and CloseReason set.
	// They feed the digest; nothing reopens from here.
	RecentlyClosed []EscalationRecord `json:"recently_closed,omitempty"`
	// Answers is the operator's answer memory, by escalation subject. A later
	// wake or record on a remembered subject stays quiet unless its state got
	// worse than the answered snapshot. It outlives a dismissal and is
	// forgotten only by a cause_gone close or after answerTTL; at most
	// maxAnswers entries, the oldest answers evicted first.
	Answers map[string]AnswerMemory `json:"answers,omitempty"`
	// ReleaseRuns caches the last-known non-terminal hub release run per key
	// (repo, or run id when repo is empty) from the hub stream so the
	// supervisor can detect a hub outage during rollout or soak without
	// querying the hub. Older binaries ignore the field.
	ReleaseRuns map[string]ReleaseRunSnapshot `json:"release_runs,omitempty"`
	// Degraded is true when the supervisor is connected and running but unable
	// to work wakes (for example stuck in a session recycle loop).
	Degraded bool `json:"degraded,omitempty"`
	// DegradedReason explains why Degraded is set; empty when healthy.
	DegradedReason string `json:"degraded_reason,omitempty"`
	// PendingWakes holds undelivered wakes so they survive session recycles and
	// runner restarts; removed only after flushWakes succeeds.
	PendingWakes []PendingWake `json:"pending_wakes,omitempty"`
	// DigestQueue holds non-urgent sev2/sev3 maintenance items waiting for the
	// next scheduled daily ops digest summary instead of opening individual
	// needs_decision escalations. Older binaries ignore the field.
	DigestQueue []DigestEntry `json:"digest_queue,omitempty"`
	// DigestDropped counts queued digest items evicted because DigestQueue
	// exceeded maxDigestEntries before a flush could run; surfaced on the next
	// flush and then reset. Older binaries ignore the field.
	DigestDropped int `json:"digest_dropped,omitempty"`
	// LastDigestAt is the UTC timestamp of the most recent emitted daily ops
	// digest summary. Older binaries ignore the field.
	LastDigestAt time.Time `json:"last_digest_at,omitempty"`
}

// DigestEntry is one non-urgent sev2/sev3 maintenance alert queued for the
// next daily ops digest summary.
type DigestEntry struct {
	ID            string                   `json:"id"`
	DedupKey      string                   `json:"dedup_key,omitempty"`
	Subject       string                   `json:"subject,omitempty"`
	Cause         string                   `json:"cause,omitempty"`
	Flow          string                   `json:"flow,omitempty"`
	Kind          string                   `json:"kind"`
	Repo          string                   `json:"repo,omitempty"`
	Target        string                   `json:"target,omitempty"`
	Summary       string                   `json:"summary"`
	Severity      supervisorflows.Severity `json:"severity,omitempty"`
	AlertSeverity string                   `json:"alert_severity,omitempty"`
	BeadID        string                   `json:"bead_id,omitempty"`
	Count         int                      `json:"count,omitempty"`
	FirstSeenAt   time.Time                `json:"first_seen_at"`
	LastSeenAt    time.Time                `json:"last_seen_at"`
}

// PendingWake is an undelivered wake persisted in runtime-state.json so it
// survives session recycles and runner restarts.
type PendingWake struct {
	Source           string    `json:"source"`
	Summary          string    `json:"summary"`
	Detail           string    `json:"detail,omitempty"`
	Flow             string    `json:"flow,omitempty"`
	Kind             string    `json:"kind,omitempty"`
	DedupKey         string    `json:"dedup_key,omitempty"`
	TriageEscalation string    `json:"triage_escalation,omitempty"`
	CreatedAt        time.Time `json:"created_at,omitempty"`
}

// ReleaseRunSnapshot caches the last-known state of a hub-controlled release
// run observed on the SupervisorConnect stream.
type ReleaseRunSnapshot struct {
	RunID              string    `json:"run_id"`
	Repo               string    `json:"repo,omitempty"`
	State              string    `json:"state"`
	Attempt            int       `json:"attempt,omitempty"`
	RolloutRepo        string    `json:"rollout_repo,omitempty"`
	RolloutPR          int       `json:"rollout_pr,omitempty"`
	RolloutMergeSHA    string    `json:"rollout_merge_sha,omitempty"`
	RolloutMergeMethod string    `json:"rollout_merge_method,omitempty"`
	ExpiresAt          time.Time `json:"expires_at,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// AnswerMemory is what the runtime remembers of an operator's answer to an
// escalation subject (design decision 6).
type AnswerMemory struct {
	// EscalationID is the escalation that was answered.
	EscalationID string `json:"escalation_id,omitempty"`
	// Text is the answer, scrubbed and bounded; untrusted.
	Text       string    `json:"text"`
	AnsweredAt time.Time `json:"answered_at"`
	// Actor and Role name who answered, as the Hub authenticated them,
	// scrubbed and bounded; both empty for a local (trusted) answer. An empty
	// role, as in legacy state, reads as admin.
	Actor string `json:"actor,omitempty"`
	Role  string `json:"role,omitempty"`
	// Snapshot is the subject's state when it was answered; only a state
	// worse than this one breaks the silence.
	Snapshot supervisorflows.Snapshot `json:"snapshot"`
	// Cause is the answered escalation's cause; a cleared cause forgets the
	// memory even when no escalation is open.
	Cause string `json:"cause,omitempty"`
	// ChoreBead is the chore bead the answer turned into; metadata only.
	ChoreBead string    `json:"chore_bead,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Escalation dispositions. An empty Disposition on disk is treated as
// EscalationDispositionNeedsDecision for backward compatibility.
const (
	EscalationDispositionNeedsDecision = "needs_decision"
	EscalationDispositionParked        = "parked"
	// EscalationDispositionTriaging is a judgeable server wake the supervisor
	// LLM is still verifying: it is hidden from the operator's needs_decision
	// queue until the LLM escalates it or its triage deadline passes.
	EscalationDispositionTriaging = "triaging"
	// EscalationDispositionAnswered is an escalation the operator answered:
	// quiet (in the digest) until its subject's state gets worse.
	EscalationDispositionAnswered = "answered"
)

// EscalationRecord is one open escalation: a condition the supervisor could not
// resolve and needs the operator to decide. Every string is control-scrubbed
// and bounded; only ID is safe to place outside the untrusted envelope.
type EscalationRecord struct {
	ID       string `json:"id"`
	DedupKey string `json:"dedup_key"`
	// Flow is the flow that raised it; empty when the supervisor did.
	Flow           string `json:"flow,omitempty"`
	Kind           string `json:"kind"`
	Repo           string `json:"repo,omitempty"`
	Target         string `json:"target,omitempty"`
	Summary        string `json:"summary"`
	Diagnosis      string `json:"diagnosis,omitempty"`
	Recommendation string `json:"recommendation,omitempty"`
	// SuggestedAction is "", clear-exhausted, reply or close-bead.
	SuggestedAction string `json:"suggested_action,omitempty"`
	ClientID        string `json:"client_id,omitempty"`
	RunID           string `json:"run_id,omitempty"`
	BeadID          string `json:"bead_id,omitempty"`
	// Tracked marks a record whose flow re-emits its key every tick, so the
	// runner closes it once a successful run stops emitting it.
	Tracked   bool      `json:"tracked,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Disposition is "needs_decision" (default/empty), "parked" or
	// "triaging".
	Disposition     string    `json:"disposition,omitempty"`
	ParkedReason    string    `json:"parked_reason,omitempty"`
	ResumeCondition string    `json:"resume_condition,omitempty"`
	ParkedAt        time.Time `json:"parked_at,omitempty"`
	// ParkedUntil is an optional explicit expiry for a parked escalation
	// (required, or ParkedAckBy, when parking a sev1 escalation).
	ParkedUntil time.Time `json:"parked_until,omitempty"`
	// ParkedAckBy records the operator acknowledgement authorizing parking a
	// sev1 escalation.
	ParkedAckBy string `json:"parked_ack_by,omitempty"`
	// TriageDeliveredAt is when the triage wake reached the LLM; zero while
	// it is queued. TriageDeadlineAt is when a triaging record fails open to
	// needs_decision: the queue-starvation backstop until delivery, then the
	// delivery-anchored SLA. TriageExtended records the one extension.
	TriageDeliveredAt time.Time `json:"triage_delivered_at,omitempty"`
	TriageDeadlineAt  time.Time `json:"triage_deadline_at,omitempty"`
	TriageExtended    bool      `json:"triage_extended,omitempty"`

	// Severity is sev1 (needs a person now), sev2 or sev3 (FYI), derived by
	// supervisorflows.Classify from the facts below; a legacy record without
	// one is re-derived on load.
	Severity supervisorflows.Severity `json:"severity,omitempty"`
	// Impact says what is at risk; AtRisk lists the classes at risk.
	Impact string   `json:"impact,omitempty"`
	AtRisk []string `json:"at_risk,omitempty"`
	// Blocking, StorageFault, AlertSeverity, AlertState and ConditionRank are
	// the classification facts kept so an update or a later wake can re-derive
	// the severity and compare states (supervisorflows.Worse).
	Blocking      bool   `json:"blocking,omitempty"`
	StorageFault  bool   `json:"storage_fault,omitempty"`
	AlertSeverity string `json:"alert_severity,omitempty"`
	AlertState    string `json:"alert_state,omitempty"`
	ConditionRank int    `json:"condition_rank,omitempty"`
	// MergedKeys are the dedup keys of later wakes on the same subject that
	// merged into this record; a level prune keeps it while any is emitted.
	MergedKeys []string `json:"merged_keys,omitempty"`
	// Subject names what the escalation is about; one subject is open once.
	Subject string `json:"subject,omitempty"`
	// Cause is the condition whose disappearance closes it; "" when none.
	Cause string `json:"cause,omitempty"`
	// WhatChanged says how the state got worse since the operator's answer.
	WhatChanged string `json:"what_changed,omitempty"`
	// Answer and AnsweredAt are the operator's answer, when answered.
	Answer     string    `json:"answer,omitempty"`
	AnsweredAt time.Time `json:"answered_at,omitempty"`
	// AnsweredBy and AnswerRole name who answered, as the Hub authenticated
	// them; both empty for a local answer. AnswerInformationOnly is set when
	// the role is neither empty nor admin: such an answer authorizes no
	// privileged action. A legacy record with no role reads as admin.
	AnsweredBy            string `json:"answered_by,omitempty"`
	AnswerRole            string `json:"answer_role,omitempty"`
	AnswerInformationOnly bool   `json:"answer_information_only,omitempty"`
	// ClosedAt and CloseReason are set on RecentlyClosed records only.
	ClosedAt    time.Time `json:"closed_at,omitempty"`
	CloseReason string    `json:"close_reason,omitempty"`
}

// EffectiveDisposition returns the escalation's normalized disposition,
// treating an empty or unknown disposition as needs_decision.
func (e EscalationRecord) EffectiveDisposition() string {
	switch e.Disposition {
	case EscalationDispositionParked, EscalationDispositionTriaging, EscalationDispositionAnswered:
		return e.Disposition
	}
	return EscalationDispositionNeedsDecision
}

// IsTriaging reports whether the supervisor LLM is still verifying the
// escalation before it may reach the operator.
func (e EscalationRecord) IsTriaging() bool {
	return e.EffectiveDisposition() == EscalationDispositionTriaging
}

// IsAnswered reports whether the operator answered the escalation.
func (e EscalationRecord) IsAnswered() bool {
	return e.EffectiveDisposition() == EscalationDispositionAnswered
}

// IsSev1 reports whether the escalation is sev1; an unknown severity counts
// as sev1 (fail safe: never hide one).
func (e EscalationRecord) IsSev1() bool {
	return e.Severity == supervisorflows.Sev1 || e.Severity.Rank() == 0
}

// NeedsDecision reports whether the escalation awaits an operator decision:
// neither parked, triaging nor answered.
func (e EscalationRecord) NeedsDecision() bool {
	return e.EffectiveDisposition() == EscalationDispositionNeedsDecision
}

// IsParked reports whether the escalation has been parked out of the active
// needs_decision queue.
func (e EscalationRecord) IsParked() bool {
	return e.EffectiveDisposition() == EscalationDispositionParked
}

// ActiveEscalations returns the open escalations awaiting an operator
// decision (neither parked, triaging nor answered), preserving their order.
func (s RuntimeState) ActiveEscalations() []EscalationRecord {
	out := make([]EscalationRecord, 0, len(s.Escalations))
	for _, e := range s.Escalations {
		if e.NeedsDecision() {
			out = append(out, e)
		}
	}
	return out
}

// evictionRank orders escalations for cap eviction, lowest first: sev3, then
// answered, then parked, then the rest (sev2). A sev1 is -1: never evicted.
func evictionRank(e EscalationRecord) int {
	switch {
	case e.IsSev1():
		return -1
	case e.Severity == supervisorflows.Sev3:
		return 0
	case e.IsAnswered():
		return 1
	case e.IsParked():
		return 2
	}
	return 3
}

// pruneEscalationCap evicts escalations until at most maxEscalations remain,
// in evictionRank order (oldest first within a rank) and never a sev1, while
// preserving the oldest-first CreatedAt order of kept records.
func pruneEscalationCap(s *RuntimeState) {
	if len(s.Escalations) <= maxEscalations {
		return
	}
	order := make([]int, 0, len(s.Escalations))
	for i, e := range s.Escalations {
		if evictionRank(e) >= 0 {
			order = append(order, i)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := s.Escalations[order[i]], s.Escalations[order[j]]
		if ra, rb := evictionRank(a), evictionRank(b); ra != rb {
			return ra < rb
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	evict := make([]bool, len(s.Escalations))
	for _, idx := range order[:min(len(order), len(s.Escalations)-maxEscalations)] {
		evict[idx] = true
	}
	kept := make([]EscalationRecord, 0, maxEscalations)
	for i, e := range s.Escalations {
		if !evict[i] {
			kept = append(kept, e)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		return kept[i].CreatedAt.Before(kept[j].CreatedAt)
	})
	s.Escalations = kept
}

// pruneEscalationMemory drops the recently closed records older than
// recentlyClosedTTL and the answers past their expiry at now, then bounds
// both: the newest maxRecentlyClosed closed records and the newest maxAnswers
// answers are kept.
func pruneEscalationMemory(s *RuntimeState, now time.Time) {
	s.RecentlyClosed = slices.DeleteFunc(s.RecentlyClosed, func(e EscalationRecord) bool {
		return !e.ClosedAt.IsZero() && now.Sub(e.ClosedAt) > recentlyClosedTTL
	})
	sort.SliceStable(s.RecentlyClosed, func(i, j int) bool {
		return s.RecentlyClosed[i].ClosedAt.After(s.RecentlyClosed[j].ClosedAt)
	})
	if len(s.RecentlyClosed) > maxRecentlyClosed {
		s.RecentlyClosed = s.RecentlyClosed[:maxRecentlyClosed]
	}
	if len(s.RecentlyClosed) == 0 {
		s.RecentlyClosed = nil
	}
	maps.DeleteFunc(s.Answers, func(_ string, a AnswerMemory) bool {
		return !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt)
	})
	if len(s.Answers) > maxAnswers {
		keys := slices.Collect(maps.Keys(s.Answers))
		sort.Slice(keys, func(i, j int) bool {
			a, b := s.Answers[keys[i]], s.Answers[keys[j]]
			if !a.AnsweredAt.Equal(b.AnsweredAt) {
				return a.AnsweredAt.Before(b.AnsweredAt)
			}
			return keys[i] < keys[j]
		})
		for _, k := range keys[:len(keys)-maxAnswers] {
			delete(s.Answers, k)
		}
	}
	if len(s.Answers) == 0 {
		s.Answers = nil
	}
}

// ApprovalDecisionRecord is one approval a decision was made on.
type ApprovalDecisionRecord struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Repo    string `json:"repo"`
	Summary string `json:"summary"`
	Details string `json:"details,omitempty"`
	// Decision is "approved" or "rejected".
	Decision string `json:"decision"`
	Note     string `json:"note,omitempty"`
	// DecidedBy is "operator", "ask" or "auto".
	DecidedBy  string    `json:"decided_by"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
	ResolvedAt time.Time `json:"resolved_at"`
}

// pruneResolvedApprovals evicts the entries with the oldest ResolvedAt (ties
// broken by ID) until at most maxResolvedApprovals remain.
func pruneResolvedApprovals(m map[string]ApprovalDecisionRecord) {
	if len(m) <= maxResolvedApprovals {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := m[keys[i]], m[keys[j]]
		if !a.ResolvedAt.Equal(b.ResolvedAt) {
			return a.ResolvedAt.Before(b.ResolvedAt)
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys[:len(keys)-maxResolvedApprovals] {
		delete(m, k)
	}
}

// FlowStatus is one deterministic flow's metrics: a quiet tick raises Runs
// only, never Wakes.
type FlowStatus struct {
	LastRunAt   time.Time `json:"last_run_at"`
	LastTrigger string    `json:"last_trigger"`
	Runs        int       `json:"runs"`
	// Wakes counts exceptions handed to the LLM.
	Wakes int `json:"wakes"`
	// LastError is the scrubbed, bounded error of the latest run, or "".
	LastError string `json:"last_error,omitempty"`
}

// ContextMeter is the harness context-window telemetry.
type ContextMeter struct {
	EstimatedTokens  int       `json:"estimated_tokens"`
	TrimHighTokens   int       `json:"trim_high_tokens"`
	TrimTargetTokens int       `json:"trim_target_tokens"`
	BaselineTokens   int       `json:"baseline_tokens,omitempty"`
	TrimCount        int       `json:"trim_count"`
	LastTrimAt       time.Time `json:"last_trim_at"`
}

// ActivePlugin records one plugin the running session was built with.
type ActivePlugin struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
}

// SubagentRecord is one in-flight subagent the supervisor is waiting on.
type SubagentRecord struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Repo      string    `json:"repo"`
	Target    string    `json:"target"`
	Persona   string    `json:"persona"`
	StartedAt time.Time `json:"started_at"`
	Status    string    `json:"status"`
}

// ApprovalRecord is one approval awaiting a human decision.
type ApprovalRecord struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Repo      string    `json:"repo"`
	Summary   string    `json:"summary"`
	Details   string    `json:"details"`
	CreatedAt time.Time `json:"created_at"`
}

// StatusSnapshot is the latest periodic status report.
type StatusSnapshot struct {
	GeneratedAt time.Time         `json:"generated_at"`
	SummaryText string            `json:"summary_text"`
	Instances   []json.RawMessage `json:"instances"`
}

// CanRecycle reports whether the session may be recycled now: no turn is
// active, no subagent is in flight and no approval is pending. Anything else
// must defer the recycle (set RecyclePending) until the blockers drain.
func (s RuntimeState) CanRecycle(activeTurn bool) bool {
	return !activeTurn && len(s.InFlightSubagents) == 0 && len(s.PendingApprovals) == 0
}

// RequestRecycle marks a recycle pending for reason.
func (s *RuntimeState) RequestRecycle(reason string) {
	s.RecyclePending = true
	s.RecycleReason = reason
}

// ClearRecycle clears any pending recycle.
func (s *RuntimeState) ClearRecycle() {
	s.RecyclePending = false
	s.RecycleReason = ""
}

// Store reads and updates runtime-state.json under home.
type Store struct {
	home string
}

// NewStore returns the runtime state store rooted at home.
func NewStore(home string) *Store {
	return &Store{home: home}
}

// Load returns the stored state. A missing, unparseable or wrong-version file
// is the empty state. An unsafe path (symlink, foreign owner, bad mode) is an
// error and nothing is read.
func (st *Store) Load() (RuntimeState, error) {
	path := config.SupervisorRuntimeStatePath(st.home)
	s, err := readState(path)
	// Readers do not take the lock. An update renaming a new file over the
	// old one between our open and fstat leaves the opened inode with no
	// links, which reads as unsafe; the next attempt opens the new file.
	for range loadRetries {
		if !errors.Is(err, fspath.ErrUnsafePrivatePath) {
			break
		}
		time.Sleep(time.Millisecond)
		s, err = readState(path)
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return emptyState(), nil
		}
		if errors.Is(err, errCorrupt) {
			return emptyState(), nil
		}
		return RuntimeState{}, err
	}
	return s, nil
}

// Update applies change to the state under the runtime lock and writes it back
// atomically with a fresh updated_at. A corrupt file is replaced by empty state.
func (st *Store) Update(change func(*RuntimeState)) (RuntimeState, error) {
	dirPath := config.SupervisorDir(st.home)
	lock, err := openLocked(dirPath, runtimeLockName)
	if err != nil {
		return RuntimeState{}, err
	}
	defer lock.release()

	s, err := st.Load()
	if err != nil {
		return RuntimeState{}, err
	}
	change(&s)
	pruneResolvedApprovals(s.ResolvedApprovals)
	pruneReleaseRuns(s.ReleaseRuns)
	pruneEscalationCap(&s)
	s.SchemaVersion = runtimeSchemaVersion
	s.UpdatedAt = time.Now().UTC()
	if err := writeState(lock.dir, "runtime-state.json", s); err != nil {
		return RuntimeState{}, err
	}
	return s, nil
}

var errCorrupt = errors.New("supervisorrun: corrupt runtime state")

func emptyState() RuntimeState {
	return RuntimeState{
		SchemaVersion: runtimeSchemaVersion,
		ResetCounters: map[string]int{},
	}
}

func readState(path string) (RuntimeState, error) {
	raw, err := readPrivate(path)
	if err != nil {
		return RuntimeState{}, err
	}
	var s RuntimeState
	if err := json.Unmarshal(raw, &s); err != nil || s.SchemaVersion != runtimeSchemaVersion {
		return RuntimeState{}, fmt.Errorf("%w: %s", errCorrupt, path)
	}
	if s.ResetCounters == nil {
		s.ResetCounters = map[string]int{}
	}
	for i := range s.Escalations {
		if s.Escalations[i].Severity == "" || s.Escalations[i].Subject == "" {
			deriveLegacy(&s.Escalations[i])
		}
	}
	return s, nil
}

type stateLock struct {
	dir  *os.File
	lock *os.File
}

func (l *stateLock) release() {
	_ = unix.Flock(int(l.lock.Fd()), unix.LOCK_UN)
	_ = l.lock.Close()
	_ = l.dir.Close()
}

// openLocked opens the private directory dirPath (creating it) and takes an
// exclusive flock on lockName inside it, waiting up to lockTimeout.
func openLocked(dirPath, lockName string) (*stateLock, error) {
	dir, err := fspath.OpenPrivateDir(dirPath, true)
	if err != nil {
		return nil, err
	}
	lock, err := fspath.CreatePrivateRegular(filepath.Join(dirPath, lockName))
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	deadline := time.Now().Add(lockTimeout)
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &stateLock{dir: dir, lock: lock}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = lock.Close()
			_ = dir.Close()
			return nil, fmt.Errorf("supervisorrun: lock %s: %w", lockName, err)
		}
		if time.Now().After(deadline) {
			_ = lock.Close()
			_ = dir.Close()
			return nil, fmt.Errorf("supervisorrun: lock %s: timed out after %s", lockName, lockTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readPrivate reads the private regular file at path; a missing file wraps
// fs.ErrNotExist.
func readPrivate(path string) ([]byte, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes))
	if err != nil {
		return nil, fmt.Errorf("supervisorrun: read %s: %w", path, err)
	}
	return raw, nil
}

// writeState atomically replaces name in dir with s as indented JSON, 0600.
func writeState(dir *os.File, name string, s RuntimeState) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("supervisorrun: encode %s: %w", name, err)
	}
	raw = append(raw, '\n')
	o := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), name, raw, o); err != nil {
		return fmt.Errorf("supervisorrun: write %s: %w", name, err)
	}
	return nil
}
