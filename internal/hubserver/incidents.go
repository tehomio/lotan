package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
)

// The incident and watcher HTTP API (incident-response-watcher design §7):
// repo-scoped reads of the incident ledger, the patrol checks and the
// connected watcher runners; operator actions that resolve or suppress an
// incident or run a check now; and the admin-only manual Tier 1 remediation.
// Reads come from the hub store; every action goes through the incident
// engine (IncidentBackend, hubsupervisor.WatcherCoordinator behind
// hubsupervisor.IncidentEngine) so a card is withdrawn, a notification sent
// and an SSE ChangeIncidents event published (NotifyStore) exactly as for an
// incident the engine itself resolves. Role and scope tiers are in tiers.go
// (viewerRoutes, operatorRoutes, stepUpRoutes) and auth.go (humanOnlyRoute,
// supervisorRoute, scopedAdminAdmitted).

// hub_action_audit actions of the incident routes. The engine's own refusals
// and dispatches of a Tier 1 attempt are recorded as incident.remediate.
const (
	actionIncidentRead      = "incident.read"
	actionIncidentResolve   = "incident.resolve"
	actionIncidentSuppress  = "incident.suppress"
	actionIncidentRunCheck  = "incident.run_check"
	actionIncidentRemediate = "incident.remediate.request"
)

// Incident list and detail bounds.
const (
	defaultIncidentLimit = 100
	maxIncidentLimit     = 500
	maxIncidentEvents    = 200
	maxIncidentActions   = 100
	maxCheckHistory      = 200
)

// Errors an IncidentBackend returns for the refusals the routes map to
// statuses; any other error is answered 502 with its scrubbed text.
var (
	// ErrIncidentCheckInFlight: the check's previous job has not finished (409).
	ErrIncidentCheckInFlight = errors.New("hubserver: the check already has a job in flight")
	// ErrIncidentNoRunner: no connected runner matches the check or playbook (503).
	ErrIncidentNoRunner = errors.New("hubserver: no connected watcher runner matches the job")
	// ErrIncidentParams: the remediation parameters failed the playbook's
	// allowlist (400).
	ErrIncidentParams = errors.New("hubserver: remediation parameters were refused")
	// ErrIncidentNotRemediable: the incident has no enabled Tier 1 playbook
	// or is no longer active (409).
	ErrIncidentNotRemediable = errors.New("hubserver: the incident cannot be remediated")
	// ErrIncidentRemediationHeld: a pending or running attempt, an open
	// circuit, the cooldown or the attempt window holds the remediation (409).
	ErrIncidentRemediationHeld = errors.New("hubserver: the remediation is held")
	// ErrIncidentUnavailable: the engine is not running or the watcher is
	// disabled (`[watcher] enabled = false`), so it dispatches nothing (503).
	ErrIncidentUnavailable = errors.New("hubserver: the incident engine is unavailable")
	// ErrIncidentResolved: the incident is resolved and cannot be suppressed (409).
	ErrIncidentResolved = errors.New("hubserver: the incident is already resolved")
)

// IncidentRunner is one connected watcher runner (or watch-capable worker).
type IncidentRunner struct {
	ClientID      string
	Mode          string
	RepoName      string
	Host          string
	Plugins       []string
	Tags          []string
	MaxConcurrent int32
	ActiveJobs    int
	HoldReason    string
	ConnectedAt   time.Time
}

// IncidentBackend is the incident engine behind the incident actions
// (hubsupervisor.IncidentEngine over the WatcherCoordinator). Options.Incidents
// nil answers the action routes 503 and lists no runners.
type IncidentBackend interface {
	// CheckRepo returns the hub repository of the configured check name.
	CheckRepo(ctx context.Context, name string) (hubRepoID string, ok bool)
	// RunCheck dispatches check name now; ErrIncidentCheckInFlight and
	// ErrIncidentNoRunner are its expected refusals.
	RunCheck(ctx context.Context, name string) error
	// ResolveIncident resolves an incident for actor; resolving a resolved
	// incident is a no-op.
	ResolveIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error)
	// SuppressIncident suppresses an incident for actor.
	SuppressIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error)
	// Remediate runs the incident's Tier 1 playbook on an admin's request
	// (no approval card, every other gate still applies); its refusals are
	// ErrIncidentParams, ErrIncidentNotRemediable, ErrIncidentRemediationHeld
	// and ErrIncidentNoRunner.
	Remediate(ctx context.Context, incidentID, actor string, params map[string]any) error
	// Runners lists the attached runners.
	Runners() []IncidentRunner
}

func (s *Server) incidentBackendOr503(w http.ResponseWriter) IncidentBackend {
	if s.opts.Incidents == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no incident engine is configured on this hub")
		return nil
	}
	return s.opts.Incidents
}

// ---- views ----

type incidentView struct {
	IncidentID          string          `json:"incidentId"`
	HubRepoID           string          `json:"hubRepoId"`
	Fingerprint         string          `json:"fingerprint"`
	ParentIncidentID    string          `json:"parentIncidentId,omitempty"`
	Source              string          `json:"source"`
	SourceKind          string          `json:"sourceKind"`
	Service             string          `json:"service"`
	CheckName           string          `json:"checkName"`
	Severity            string          `json:"severity"`
	Status              string          `json:"status"`
	Title               string          `json:"title"`
	Summary             string          `json:"summary"`
	Diagnosis           string          `json:"diagnosis,omitempty"`
	RunbookRef          string          `json:"runbookRef,omitempty"`
	BeadID              string          `json:"beadId,omitempty"`
	PostmortemBeadID    string          `json:"postmortemBeadId,omitempty"`
	ApprovalID          string          `json:"approvalId,omitempty"`
	OccurrenceCount     int             `json:"occurrenceCount"`
	ResolvedCount       int             `json:"resolvedCount"`
	RemediationAttempts int             `json:"remediationAttempts"`
	CircuitOpenUntil    string          `json:"circuitOpenUntil,omitempty"`
	SuppressedBy        string          `json:"suppressedBy,omitempty"`
	FirstSeenAt         string          `json:"firstSeenAt"`
	LastSeenAt          string          `json:"lastSeenAt"`
	ResolvedAt          string          `json:"resolvedAt,omitempty"`
	UpdatedAt           string          `json:"updatedAt"`
	Evidence            json.RawMessage `json:"evidence,omitempty"`
}

// newIncidentView is the list view of in; withEvidence adds its evidence
// (recent changes, diagnosis data), left out of lists to keep them small.
func newIncidentView(in hubstore.Incident, withEvidence bool) incidentView {
	v := incidentView{
		IncidentID: in.IncidentID, HubRepoID: in.HubRepoID, Fingerprint: in.Fingerprint, ParentIncidentID: in.ParentIncidentID,
		Source: in.Source, SourceKind: in.SourceKind, Service: in.Service, CheckName: in.CheckName, Severity: in.Severity,
		Status: in.Status, Title: in.Title, Summary: in.Summary, Diagnosis: in.Diagnosis, RunbookRef: in.RunbookRef,
		BeadID: in.BeadID, PostmortemBeadID: in.PostmortemBeadID, ApprovalID: in.ApprovalID,
		OccurrenceCount: in.OccurrenceCount, ResolvedCount: in.ResolvedCount, RemediationAttempts: in.RemediationAttempts,
		SuppressedBy: in.SuppressedBy, FirstSeenAt: formatTime(in.FirstSeenAt), LastSeenAt: formatTime(in.LastSeenAt),
		UpdatedAt: formatTime(in.UpdatedAt),
	}
	if in.CircuitOpenUntil != nil {
		v.CircuitOpenUntil = formatTime(*in.CircuitOpenUntil)
	}
	if in.ResolvedAt != nil {
		v.ResolvedAt = formatTime(*in.ResolvedAt)
	}
	if withEvidence {
		v.Evidence = rawJSON(in.EvidenceJSON)
	}
	return v
}

type incidentEventView struct {
	EventID    string          `json:"eventId"`
	Kind       string          `json:"kind"`
	Actor      string          `json:"actor"`
	Summary    string          `json:"summary"`
	Detail     json.RawMessage `json:"detail"`
	OccurredAt string          `json:"occurredAt"`
}

type incidentActionView struct {
	ActionID       string          `json:"actionId"`
	Playbook       string          `json:"playbook"`
	Plugin         string          `json:"plugin"`
	TargetRef      string          `json:"targetRef"`
	Tier           int             `json:"tier"`
	Status         string          `json:"status"`
	ApprovalID     string          `json:"approvalId,omitempty"`
	JobID          string          `json:"jobId,omitempty"`
	RunnerClientID string          `json:"runnerClientId,omitempty"`
	PreCheckOK     *bool           `json:"preCheckOk,omitempty"`
	PostVerifyOK   *bool           `json:"postVerifyOk,omitempty"`
	Actor          string          `json:"actor"`
	Error          string          `json:"error,omitempty"`
	Params         json.RawMessage `json:"params"`
	Result         json.RawMessage `json:"result"`
	StartedAt      string          `json:"startedAt"`
	DeadlineAt     string          `json:"deadlineAt,omitempty"`
	CompletedAt    string          `json:"completedAt,omitempty"`
}

func newIncidentActionView(a hubstore.IncidentAction) incidentActionView {
	v := incidentActionView{
		ActionID: a.ActionID, Playbook: a.Playbook, Plugin: a.Plugin, TargetRef: a.TargetRef, Tier: a.Tier, Status: a.Status,
		ApprovalID: a.ApprovalID, JobID: a.JobID, RunnerClientID: a.RunnerClientID, PreCheckOK: a.PreCheckOK,
		PostVerifyOK: a.PostVerifyOK, Actor: a.Actor, Error: a.ErrorMessage, Params: rawJSON(a.ParamsJSON),
		Result: rawJSON(a.ResultJSON), StartedAt: formatTime(a.StartedAt),
	}
	if a.DeadlineAt != nil {
		v.DeadlineAt = formatTime(*a.DeadlineAt)
	}
	if a.CompletedAt != nil {
		v.CompletedAt = formatTime(*a.CompletedAt)
	}
	return v
}

type incidentCheckView struct {
	CheckRunID          string          `json:"checkRunId"`
	CheckName           string          `json:"checkName"`
	Plugin              string          `json:"plugin"`
	RunnerClientID      string          `json:"runnerClientId,omitempty"`
	Status              string          `json:"status"`
	Severity            string          `json:"severity,omitempty"`
	ConsecutiveFailures int             `json:"consecutiveFailures"`
	SuppressedBy        string          `json:"suppressedBy,omitempty"`
	IncidentID          string          `json:"incidentId,omitempty"`
	DurationMS          int64           `json:"durationMs"`
	Summary             string          `json:"summary"`
	Evidence            json.RawMessage `json:"evidence"`
	CheckedAt           string          `json:"checkedAt"`
}

func newIncidentCheckView(c hubstore.IncidentCheck) incidentCheckView {
	return incidentCheckView{
		CheckRunID: c.CheckRunID, CheckName: c.CheckName, Plugin: c.Plugin, RunnerClientID: c.RunnerClientID, Status: c.Status,
		Severity: c.Severity, ConsecutiveFailures: c.ConsecutiveFailures, SuppressedBy: c.SuppressedBy, IncidentID: c.IncidentID,
		DurationMS: c.DurationMS, Summary: c.Summary, Evidence: rawJSON(c.EvidenceJSON), CheckedAt: formatTime(c.CheckedAt),
	}
}

type watcherRunnerView struct {
	ClientID      string   `json:"clientId"`
	Mode          string   `json:"mode"`
	RepoName      string   `json:"repoName"`
	Host          string   `json:"host"`
	Plugins       []string `json:"plugins"`
	Tags          []string `json:"tags"`
	MaxConcurrent int32    `json:"maxConcurrent"`
	ActiveJobs    int      `json:"activeJobs"`
	HoldReason    string   `json:"holdReason,omitempty"`
	ConnectedAt   string   `json:"connectedAt"`
}

// ---- reads ----

var incidentStatuses = []string{"open", "triaging", "awaiting_approval", "remediating", "resolved", "suppressed", "escalated"}

// handleIncidentList serves GET /api/v1/repos/{repoId}/incidents
// ?status=&active=&service=&sourceKind=&parent=&roots=&limit=: the
// repository's incidents, most recently seen first.
func (s *Server) handleIncidentList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionIncidentRead)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := hubstore.IncidentFilter{
		HubRepoID: repo.HubRepoID, Service: q.Get("service"), SourceKind: q.Get("sourceKind"), ParentIncidentID: q.Get("parent"),
	}
	if status := q.Get("status"); status != "" {
		if !slices.Contains(incidentStatuses, status) {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown incident status %q", security.SafeIdentifier(status, 64)))
			return
		}
		f.Statuses = []string{status}
	}
	for _, flag := range []struct {
		key string
		dst *bool
	}{{"active", &f.ActiveOnly}, {"roots", &f.RootsOnly}} {
		v, ok := queryBool(q.Get(flag.key))
		if !ok {
			writeError(w, http.StatusBadRequest, "bad-request", flag.key+" must be a boolean (0, 1, false, true)")
			return
		}
		*flag.dst = v
	}
	var limitOK bool
	if f.Limit, limitOK = boundedLimit(r, defaultIncidentLimit, maxIncidentLimit); !limitOK {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be an integer in 1..%d", maxIncidentLimit))
		return
	}
	list, err := st.ListIncidents(r.Context(), f)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		HubRepoID string         `json:"hubRepoId"`
		Incidents []incidentView `json:"incidents"`
	}{repo.HubRepoID, make([]incidentView, 0, len(list))}
	for _, in := range list {
		out.Incidents = append(out.Incidents, newIncidentView(in, false))
	}
	writeJSON(w, http.StatusOK, out)
}

// queryBool reads an optional boolean query value; ok is false for a value
// that is not one.
func queryBool(v string) (val, ok bool) {
	switch strings.ToLower(v) {
	case "", "0", "false":
		return false, true
	case "1", "true":
		return true, true
	}
	return false, false
}

// boundedLimit reads ?limit= (1..maxLimit), defaulting to def.
func boundedLimit(r *http.Request, def, maxLimit int) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxLimit {
		return 0, false
	}
	return n, true
}

// incidentOf loads the {incidentId} incident and requires it to belong to
// repo: another repository's incident answers exactly like an unknown id.
// On failure it has written the response (audited with ev when it names an
// action).
func (s *Server) incidentOf(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, ev *AuditEvent) (hubstore.Incident, bool) {
	id := r.PathValue("incidentId")
	inc, err := st.GetIncident(r.Context(), id)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && inc.HubRepoID != repo.HubRepoID):
		msg := "no such incident: " + security.SafeIdentifier(id, 128)
		if ev != nil {
			s.fail(w, r, *ev, http.StatusNotFound, "incident-not-found", msg)
		} else {
			writeError(w, http.StatusNotFound, "incident-not-found", msg)
		}
		return hubstore.Incident{}, false
	case err != nil:
		if ev != nil {
			s.failInternal(w, r, *ev, err)
		} else {
			s.writeInternal(w, err)
		}
		return hubstore.Incident{}, false
	}
	if ev != nil {
		// The id now names a stored incident of this repository, so the
		// store's own id (not caller text) is the audit target.
		ev.Target = inc.IncidentID
	}
	return inc, true
}

// handleIncidentGet serves GET /api/v1/repos/{repoId}/incidents/{incidentId}:
// the incident with its evidence, its event and action timeline and its
// children (the blast radius it is the root of).
func (s *Server) handleIncidentGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionIncidentRead)
	if !ok {
		return
	}
	inc, ok := s.incidentOf(w, r, st, repo, nil)
	if !ok {
		return
	}
	events, err := st.ListIncidentEvents(r.Context(), inc.IncidentID, maxIncidentEvents)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	actions, err := st.ListIncidentActions(r.Context(), hubstore.IncidentActionFilter{HubRepoID: repo.HubRepoID, IncidentID: inc.IncidentID, Limit: maxIncidentActions})
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	children, err := st.ListChildIncidents(r.Context(), inc.IncidentID)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		Incident incidentView         `json:"incident"`
		Events   []incidentEventView  `json:"events"`
		Actions  []incidentActionView `json:"actions"`
		Children []incidentView       `json:"children"`
	}{
		Incident: newIncidentView(inc, true),
		Events:   make([]incidentEventView, 0, len(events)), Actions: make([]incidentActionView, 0, len(actions)),
		Children: make([]incidentView, 0, len(children)),
	}
	for _, e := range events {
		out.Events = append(out.Events, incidentEventView{
			EventID: e.EventID, Kind: e.Kind, Actor: e.Actor, Summary: e.Summary, Detail: rawJSON(e.DetailJSON), OccurredAt: formatTime(e.OccurredAt),
		})
	}
	for _, a := range actions {
		out.Actions = append(out.Actions, newIncidentActionView(a))
	}
	for _, c := range children {
		out.Children = append(out.Children, newIncidentView(c, false))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWatcherChecks serves GET /api/v1/repos/{repoId}/watcher/checks
// [?check=name&limit=]: the newest run of each patrol check of the
// repository (the health strip), or one check's recent runs, newest first.
func (s *Server) handleWatcherChecks(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionIncidentRead)
	if !ok {
		return
	}
	var (
		runs []hubstore.IncidentCheck
		err  error
	)
	if name := r.URL.Query().Get("check"); name != "" {
		limit, ok := boundedLimit(r, 50, maxCheckHistory)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be an integer in 1..%d", maxCheckHistory))
			return
		}
		runs, err = st.ListIncidentChecks(r.Context(), repo.HubRepoID, name, limit)
	} else {
		runs, err = st.LatestIncidentChecks(r.Context(), repo.HubRepoID)
	}
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := struct {
		HubRepoID string              `json:"hubRepoId"`
		Checks    []incidentCheckView `json:"checks"`
	}{repo.HubRepoID, make([]incidentCheckView, 0, len(runs))}
	for _, c := range runs {
		out.Checks = append(out.Checks, newIncidentCheckView(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleWatcherRunners serves GET /api/v1/watcher/runners: the connected
// watcher runners (and watch-capable workers) whose repository the caller's
// token covers.
func (s *Server) handleWatcherRunners(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Runners []watcherRunnerView `json:"runners"`
	}{Runners: []watcherRunnerView{}}
	if s.opts.Incidents != nil {
		for _, rn := range s.opts.Incidents.Runners() {
			if !allowsRepo(r, rn.RepoName) {
				continue
			}
			out.Runners = append(out.Runners, watcherRunnerView{
				ClientID: rn.ClientID, Mode: rn.Mode, RepoName: rn.RepoName, Host: rn.Host, Plugins: nonNil(rn.Plugins), Tags: nonNil(rn.Tags),
				MaxConcurrent: rn.MaxConcurrent, ActiveJobs: rn.ActiveJobs, HoldReason: rn.HoldReason, ConnectedAt: formatTime(rn.ConnectedAt),
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// ---- actions ----

type incidentNoteRequest struct {
	Note string `json:"note"`
}

// handleIncidentResolve serves POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve.
func (s *Server) handleIncidentResolve(w http.ResponseWriter, r *http.Request) {
	s.incidentTransition(w, r, actionIncidentResolve, func(b IncidentBackend, id, actor, note string) (hubstore.Incident, error) {
		return b.ResolveIncident(r.Context(), id, actor, note)
	})
}

// handleIncidentSuppress serves POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress.
func (s *Server) handleIncidentSuppress(w http.ResponseWriter, r *http.Request) {
	s.incidentTransition(w, r, actionIncidentSuppress, func(b IncidentBackend, id, actor, note string) (hubstore.Incident, error) {
		return b.SuppressIncident(r.Context(), id, actor, note)
	})
}

// incidentTransition is the audited resolve/suppress route body: {"note"?}.
func (s *Server) incidentTransition(w http.ResponseWriter, r *http.Request, action string, apply func(b IncidentBackend, id, actor, note string) (hubstore.Incident, error)) {
	st, repo, ok := s.actionRepo(w, r, action)
	if !ok {
		return
	}
	var body incidentNoteRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.Note) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	}
	backend := s.incidentBackendOr503(w)
	if backend == nil {
		return
	}
	id := r.PathValue("incidentId")
	// Scrub once: the backend (suppressed_by, event summaries, the response)
	// and the audit trail only ever see the scrubbed single-line note.
	note := security.ScrubLine(body.Note, maxActionReasonBytes)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: action, Target: security.SafeIdentifier(id, 128), Detail: map[string]any{"note": note}}
	if _, ok := s.incidentOf(w, r, st, repo, &ev); !ok {
		return
	}
	inc, err := apply(backend, id, actor(r), note)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "incident-not-found", "no such incident: "+security.SafeIdentifier(id, 128))
		return
	case errors.Is(err, ErrIncidentResolved):
		s.fail(w, r, ev, http.StatusConflict, "incident-resolved", "the incident is already resolved")
		return
	case errors.Is(err, ErrIncidentUnavailable):
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "the incident engine is unavailable")
		return
	case err != nil:
		s.failBackend(w, r, ev, err)
		return
	}
	ev.Detail = map[string]any{"note": note, "status": inc.Status, "severity": inc.Severity}
	s.succeed(w, r, ev, http.StatusOK, newIncidentView(inc, false))
}

// failBackend audits and answers an unexpected incident engine failure: the
// scrubbed cause goes to the audit trail and the response, never the raw
// error, which may carry store or runner text.
func (s *Server) failBackend(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	safe := security.ScrubLine(err.Error(), 256)
	s.log.Warn("incident action failed", "action", ev.Action, "target", ev.Target, "err", safe)
	s.fail(w, r, ev, http.StatusBadGateway, "incident-error", "the incident action failed: "+safe)
}

type watcherRunCheckRequest struct {
	Check string `json:"check"`
}

// handleWatcherRunCheck serves POST /api/v1/repos/{repoId}/watcher/run-check
// {"check": name}: it dispatches the repository's check now, whatever its
// schedule, and answers 202; the result arrives as a check run and, when the
// check fails, an incident (SSE `incidents`).
func (s *Server) handleWatcherRunCheck(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionIncidentRunCheck)
	if !ok {
		return
	}
	var body watcherRunCheckRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Check)
	if name == "" || len(name) > 128 {
		writeError(w, http.StatusBadRequest, "bad-request", "check must name a configured check (at most 128 bytes)")
		return
	}
	backend := s.incidentBackendOr503(w)
	if backend == nil {
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionIncidentRunCheck, Target: security.SafeIdentifier(name, 128)}
	// A check of another repository answers exactly like an unknown one.
	if owner, known := backend.CheckRepo(r.Context(), name); !known || owner != repo.HubRepoID {
		s.fail(w, r, ev, http.StatusNotFound, "check-not-found", "no such check in this repository: "+security.SafeIdentifier(name, 128))
		return
	}
	switch err := backend.RunCheck(r.Context(), name); {
	case errors.Is(err, ErrIncidentCheckInFlight):
		s.fail(w, r, ev, http.StatusConflict, "check-in-flight", "the check already has a job in flight")
		return
	case errors.Is(err, ErrIncidentNoRunner):
		s.fail(w, r, ev, http.StatusServiceUnavailable, "no-runner", "no connected watcher runner matches the check")
		return
	case errors.Is(err, ErrIncidentUnavailable):
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "the watcher is unavailable")
		return
	case err != nil:
		s.failBackend(w, r, ev, err)
		return
	}
	s.succeed(w, r, ev, http.StatusAccepted, struct {
		HubRepoID string `json:"hubRepoId"`
		Check     string `json:"check"`
		Status    string `json:"status"`
	}{repo.HubRepoID, name, "dispatched"})
}

type incidentRemediateRequest struct {
	Params map[string]any `json:"params"`
	// Note is the admin's reason; it is recorded (scrubbed) in the audit row
	// only, the backend receives the actor and parameters.
	Note string `json:"note"`
}

// handleIncidentRemediate serves POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate
// {"params"?: {...}}: an admin's explicit run of the incident's Tier 1
// playbook. It is human-only and needs a recent sign-in (stepUpRoutes); the
// admin's call is the approval, so no card opens, while the playbook's
// parameter allowlist, circuit breaker, cooldown and attempt window still
// gate it. It answers 202 with the incident; the result arrives over SSE.
func (s *Server) handleIncidentRemediate(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionIncidentRemediate)
	if !ok {
		return
	}
	var body incidentRemediateRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.Note) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	}
	backend := s.incidentBackendOr503(w)
	if backend == nil {
		return
	}
	id := r.PathValue("incidentId")
	// Only the parameter names are audited: a value may be a secret-shaped
	// identifier.
	keys := make([]string, 0, len(body.Params))
	for k := range body.Params {
		keys = append(keys, security.SafeIdentifier(k, 64))
	}
	slices.Sort(keys)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionIncidentRemediate, Target: security.SafeIdentifier(id, 128), Detail: map[string]any{"params": keys, "note": security.ScrubLine(body.Note, maxActionReasonBytes)}}
	if _, ok := s.incidentOf(w, r, st, repo, &ev); !ok {
		return
	}
	switch err := backend.Remediate(r.Context(), id, actor(r), body.Params); {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "incident-not-found", "no such incident: "+security.SafeIdentifier(id, 128))
		return
	case errors.Is(err, ErrIncidentParams):
		s.fail(w, r, ev, http.StatusBadRequest, "invalid-params", "the parameters were refused: "+security.ScrubLine(err.Error(), 256))
		return
	case errors.Is(err, ErrIncidentNotRemediable):
		s.fail(w, r, ev, http.StatusConflict, "not-remediable", security.ScrubLine(err.Error(), 256))
		return
	case errors.Is(err, ErrIncidentRemediationHeld):
		s.fail(w, r, ev, http.StatusConflict, "remediation-held", security.ScrubLine(err.Error(), 256))
		return
	case errors.Is(err, ErrIncidentNoRunner):
		s.fail(w, r, ev, http.StatusServiceUnavailable, "no-runner", "no connected watcher runner matches the playbook")
		return
	case errors.Is(err, ErrIncidentUnavailable):
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "the watcher is unavailable")
		return
	case err != nil:
		s.failBackend(w, r, ev, err)
		return
	}
	inc, err := st.GetIncident(r.Context(), id)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	s.succeed(w, r, ev, http.StatusAccepted, newIncidentView(inc, false))
}
