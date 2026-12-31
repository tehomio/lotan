package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// Release run routes (supervisor-release-control design §10): reads of the
// persisted runs and their steps, the control document a plan's run is
// attached with, the supervisor's combined-change review verdicts and soak
// judgements, and a person's resume, cancel and step confirmation. Every
// write but the reads obeys the release owner. The hub release controller
// (internal/hubsupervisor) owns the run state; these routes validate the
// request and hand it to Options.ReleaseRuns.

// ReleaseRunSchema is the schema id of a release run view.
const ReleaseRunSchema = "lotan.release.run/v1"

const (
	actionReleaseRunAttach          = "release_run.attach"
	actionReleaseRunReview          = "release_run.review"
	actionReleaseRunSoak            = "release_run.soak"
	actionReleaseRunResume          = "release_run.resume"
	actionReleaseRunRerunFailedJobs = "release_run.rerun_failed_jobs"
	actionReleaseRunCancel          = "release_run.cancel"
	actionReleaseRunConfirm         = "release_run.confirm"
	// actionReleaseRunUnfreeze undoes the freeze of a cancelled or
	// released run.
	actionReleaseRunUnfreeze = "release_run.unfreeze"
	// actionReleasePlanUnfreeze is an admin's way out of a plan's freeze.
	actionReleasePlanUnfreeze = "release_plan.unfreeze"

	codeReleaseRunSupervisorDenied = "release-run-supervisor-denied"

	maxReleaseRunFindingBytes = 8 * 1024
	maxReleaseRunSoakMinutes  = releasecontrol.MaxSoakMinutes * 2
	defaultReleaseRunLimit    = 20
	maxReleaseRunLimit        = 200
)

// Soak actions a supervisor or person may take on a running soak (design
// §8): extend it or fail it, each with a reason. Nobody may shorten or pass
// it; only the controller's own measurement writes healthy.
const (
	ReleaseSoakExtend = "extend"
	ReleaseSoakFail   = "fail"
)

// ReleaseRunActor is who asked for a release run action.
type ReleaseRunActor struct {
	Role string
	Name string
	// Human is set for a RoleAdmin principal.
	Human bool
}

// ReleaseRunReview is a combined-change review verdict for one planned pull
// request, pinned to the head it reviewed (design §4.3).
type ReleaseRunReview struct {
	PR      int
	HeadSHA string
	// Verdict is releasetrain.ReviewPass or releasetrain.ReviewFail.
	Verdict  string
	Findings string
	By       ReleaseRunActor
}

// ReleaseRunSoakAction is a soak extend or fail request.
type ReleaseRunSoakAction struct {
	// Action is ReleaseSoakExtend or ReleaseSoakFail.
	Action string
	// Minutes is the extension of an extend; zero for a fail.
	Minutes int
	Reason  string
	By      ReleaseRunActor
}

// ReleaseRunController is the hub release controller as the release run
// routes see it. Each method decides and records one request against the
// stored run; a refusal is a *ReleaseRunRefusal (409) or a
// *releasecontrol.RunTransitionError (409), anything else a 500. A nil
// Options.ReleaseRuns answers the write routes 503.
type ReleaseRunController interface {
	// Attach stores control, a lotan.release.control/v1 document, as the
	// contents of plan's release run: the first document creates the run
	// (created), the same document again changes nothing, and a changed
	// one replaces the contents of a run no person has approved yet. A
	// refusal may be a *ReleaseRunRefusal with Status 400 (an invalid
	// document) or 404 (an unknown plan).
	Attach(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan, control []byte, by ReleaseRunActor) (ReleaseRunAttachment, error)
	// Review records a combined-change review verdict; a failing verdict
	// files its fix bead.
	Review(ctx context.Context, run hubstore.ReleaseRun, review ReleaseRunReview) error
	// Soak extends or fails the run's soak (releasesoak.ApplyExtend and
	// ApplyFail); an extension past twice the planned length is refused.
	Soak(ctx context.Context, run hubstore.ReleaseRun, action ReleaseRunSoakAction) error
	// Resume continues a run that needs a human or is retrying: at its stored
	// step, or, for an admin with retry, into retrying to start the next
	// attempt.
	Resume(ctx context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, note string, retry bool) error
	// RerunFailedJobs reruns the failed jobs of a completed failed workflow run
	// belonging to the current attempt, at most once per attempt.
	RerunFailedJobs(ctx context.Context, run hubstore.ReleaseRun, workflowRunID int64, reason string, by ReleaseRunActor) error
	// Cancel ends the run.
	Cancel(ctx context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, reason string) error
	// Unfreeze undoes the freeze of a cancelled or released run: the plans
	// its failed soaks froze return to their earlier states and the hold
	// the hub set for it is lifted. A live run is refused.
	Unfreeze(ctx context.Context, run hubstore.ReleaseRun, by ReleaseRunActor, reason string) error
	// UnfreezePlan is an admin moving a frozen plan out of its freeze, live
	// run or not: to the state the run that froze it recorded, to plan
	// approval when it has a migration collision, or else to needs_human.
	UnfreezePlan(ctx context.Context, plan hubstore.ReleasePlan, by ReleaseRunActor, reason string) error
	// ConfirmStep records that a person ran the step the run paused on (an
	// operator target without a configured workflow).
	ConfirmStep(ctx context.Context, run hubstore.ReleaseRun, step hubstore.ReleaseStep, by ReleaseRunActor, note string) error
	// StepReported is told, best effort, that a step changed outside the
	// controller (an operator job's claim or result).
	StepReported(ctx context.Context, runID, stepID string)
}

// ReleaseRunAttachment is what attaching a control document did.
type ReleaseRunAttachment struct {
	Run hubstore.ReleaseRun
	// Created is set when the document created the plan's run.
	Created bool
	// Unchanged is set when the run already carried the same document.
	Unchanged bool
}

// ReleaseRunRequests is optionally implemented by the ReleaseRunController
// to list what a run is waiting for (a review, a diagnosis, a
// confirmation) in the run view, so a new supervisor session can continue.
type ReleaseRunRequests interface {
	OpenRequests(ctx context.Context, run hubstore.ReleaseRun) ([]ReleaseRunRequest, error)
}

// Kinds of an open request of a run.
const (
	// ReleaseRequestConfirm: a person runs the waiting operator step and
	// confirms it (listed by the hub itself).
	ReleaseRequestConfirm = "confirm"
	// ReleaseRequestReview: the supervisor posts a combined-change review of
	// PR at HeadSHA.
	ReleaseRequestReview = "review"
	// ReleaseRequestDiagnosis: the supervisor diagnoses the failed step and
	// files fix beads for the run.
	ReleaseRequestDiagnosis = "diagnosis"
	// ReleaseRequestDecision: a person resumes, retries or cancels a run that
	// needs a human.
	ReleaseRequestDecision = "decision"
)

// ReleaseRunRequest is one open request of a run.
type ReleaseRunRequest struct {
	Kind    string `json:"kind"`
	StepID  string `json:"stepId,omitempty"`
	PR      int    `json:"pr,omitempty"`
	HeadSHA string `json:"headSha,omitempty"`
	Summary string `json:"summary,omitempty"`
	Since   string `json:"since,omitempty"`
}

// ReleaseRunRefusal is a controller refusal answered with Code and Status
// (409 when zero).
type ReleaseRunRefusal struct {
	Status  int
	Code    string
	Message string
}

func (e *ReleaseRunRefusal) Error() string { return e.Message }

// ReleasePlanSource resolves what the approved release plan of a
// repository's active release run authorizes (the release controller
// implements it). A nil authorization means release control is off there
// or no plan is approved, and merges are gated as before.
type ReleasePlanSource interface {
	PlanAuthorization(ctx context.Context, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error)
}

// ReleasePlanApprovalChecker is optionally implemented by the
// ReleasePlanSource: before a release-plan-approve card is approved for a
// repository with release control, it refuses a plan whose contents cannot
// be approved (a *releasecontrol.Error such as an undeclared coupling,
// answered 409 naming the item).
type ReleasePlanApprovalChecker interface {
	CheckPlanApproval(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan) error
}

// releaseControlEnabled reports whether repo's releases run under release
// control.
func (s *Server) releaseControlEnabled(repo hubstore.Repo) bool {
	return s.opts.ReleaseControlEnabled != nil && s.opts.ReleaseControlEnabled(repo)
}

// releasePlanAuthorization is repo's approved plan authorization, nil when
// release control is off for it or no plan source is configured.
func (s *Server) releasePlanAuthorization(ctx context.Context, repo hubstore.Repo) (*releasetrain.PlanAuthorization, error) {
	if s.opts.ReleasePlans == nil || !s.releaseControlEnabled(repo) {
		return nil, nil
	}
	a, err := s.opts.ReleasePlans.PlanAuthorization(ctx, repo)
	if err != nil {
		return nil, fmt.Errorf("reading the release plan authorization: %w", err)
	}
	return a, nil
}

// releaseHold is rt's release hold with its run-scoped exception: the
// hold_run_id the hub named and whether the hub wrote the row last
// (releasetrain.NewHold).
func (s *Server) releaseHold(ctx context.Context, st hubstore.Store, rt hubstore.ReleaseTrain) (releasetrain.Hold, error) {
	if !rt.ReleaseHold {
		return releasetrain.Hold{}, nil
	}
	runID, err := st.GetReleaseTrainHoldRunID(ctx, rt.HubRepoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return releasetrain.Hold{}, fmt.Errorf("reading hold_run_id: %w", err)
	}
	return releasetrain.NewHold(true, runID, rt.UpdatedBy, ActorHubServer, ActorHubSupervisor), nil
}

// applyReleaseControl adds the run-scoped hold and the approved plan's
// authorization to req, the shared checks of hubcloseout.CheckMerge.
func (s *Server) applyReleaseControl(ctx context.Context, st hubstore.Store, repo hubstore.Repo, rt hubstore.ReleaseTrain, checksState string, req *hubcloseout.MergeRequest) error {
	hold, err := s.releaseHold(ctx, st, rt)
	if err != nil {
		return err
	}
	req.HoldRunID, req.HoldSetByHub = hold.RunID, hold.SetByHub
	plan, err := s.releasePlanAuthorization(ctx, repo)
	if err != nil {
		return err
	}
	req.Plan, req.ChecksState = plan, checksState
	return nil
}

type releaseStepView struct {
	StepID      string          `json:"stepId"`
	Attempt     int             `json:"attempt"`
	Seq         int             `json:"seq"`
	Kind        string          `json:"kind"`
	TargetRepo  string          `json:"targetRepo,omitempty"`
	Status      string          `json:"status"`
	ExternalRef string          `json:"externalRef,omitempty"`
	Detail      json.RawMessage `json:"detail"`
	CreatedAt   string          `json:"createdAt"`
	UpdatedAt   string          `json:"updatedAt"`
}

type releaseRunView struct {
	Schema        string              `json:"schema"`
	RunID         string              `json:"runId"`
	PlanID        string              `json:"planId"`
	HubRepoID     string              `json:"hubRepoId"`
	Attempt       int                 `json:"attempt"`
	State         string              `json:"state"`
	ControlDigest string              `json:"controlDigest"`
	CreatedAt     string              `json:"createdAt"`
	UpdatedAt     string              `json:"updatedAt"`
	Control       json.RawMessage     `json:"control,omitempty"`
	Soak          json.RawMessage     `json:"soak,omitempty"`
	Baseline      json.RawMessage     `json:"baseline,omitempty"`
	Steps         []releaseStepView   `json:"steps,omitempty"`
	OpenRequests  []ReleaseRunRequest `json:"openRequests,omitempty"`
	Fleet         []FleetStatus       `json:"fleet,omitempty"`
}

func newReleaseRunView(run hubstore.ReleaseRun) releaseRunView {
	return releaseRunView{
		Schema: ReleaseRunSchema, RunID: run.RunID, PlanID: run.PlanID, HubRepoID: run.HubRepoID,
		Attempt: run.Attempt, State: run.State, ControlDigest: run.ControlDigest,
		CreatedAt: formatTime(run.CreatedAt), UpdatedAt: formatTime(run.UpdatedAt),
	}
}

func newReleaseStepView(st hubstore.ReleaseStep) releaseStepView {
	return releaseStepView{
		StepID: st.StepID, Attempt: st.Attempt, Seq: st.Seq, Kind: st.Kind, TargetRepo: st.TargetRepo,
		Status: st.Status, ExternalRef: st.ExternalRef, Detail: redactStepDetail(st.DetailJSON),
		CreatedAt: formatTime(st.CreatedAt), UpdatedAt: formatTime(st.UpdatedAt),
	}
}

// redactStepDetail drops the nonce hash from a step's detail: it is a
// credential check value and the view has no use for it.
func redactStepDetail(raw string) json.RawMessage {
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(rawJSON(raw), &obj); err != nil {
		return json.RawMessage("{}")
	}
	delete(obj, ReleaseStepNonceHashKey)
	b, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// handleReleaseRunList serves GET /api/v1/repos/{repoId}/release-runs
// (?state=<s>[,<s>...], ?limit=): the repository's runs, newest first, and
// whether its releases run under release control ("controlEnabled"; the
// local self-release refusal reads it).
func (s *Server) handleReleaseRunList(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.readRepo(w, r)
	if !ok {
		return
	}
	st := s.opts.Store
	f := hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, Limit: defaultReleaseRunLimit}
	if v := r.URL.Query().Get("state"); v != "" {
		for _, state := range strings.Split(v, ",") {
			if state = strings.TrimSpace(state); state != "" {
				f.States = append(f.States, state)
			}
		}
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > maxReleaseRunLimit {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be 1..%d", maxReleaseRunLimit))
			return
		}
		f.Limit = n
	}
	runs, err := st.ListReleaseRuns(r.Context(), f)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := make([]releaseRunView, 0, len(runs))
	for _, run := range runs {
		out = append(out, newReleaseRunView(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"schema": ReleaseRunSchema, "hubRepoId": repo.HubRepoID, "controlEnabled": s.releaseControlEnabled(repo), "runs": out,
	})
}

// releaseRun resolves {runId} within repo; on failure it has written a 404
// or 500.
func (s *Server) releaseRun(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo) (hubstore.ReleaseRun, bool) {
	runID := r.PathValue("runId")
	run, err := st.GetReleaseRun(r.Context(), runID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && run.HubRepoID != repo.HubRepoID):
		writeError(w, http.StatusNotFound, "release-run-not-found", "no such release run: "+runID)
		return hubstore.ReleaseRun{}, false
	case err != nil:
		s.writeInternal(w, err)
		return hubstore.ReleaseRun{}, false
	}
	return run, true
}

// handleReleaseRunGet serves GET /api/v1/repos/{repoId}/release-runs/{runId}:
// the run with its current attempt's steps, its plan contents, soak and
// baseline, its open requests, and, once it updates the fleet, every host
// group's target with its lagging hosts.
func (s *Server) handleReleaseRunGet(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.readRepo(w, r)
	if !ok {
		return
	}
	st := s.opts.Store
	run, ok := s.releaseRun(w, r, st, repo)
	if !ok {
		return
	}
	steps, err := st.ListReleaseSteps(r.Context(), run.RunID, run.Attempt)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	v := newReleaseRunView(run)
	v.Control, v.Soak, v.Baseline = rawJSON(run.ControlJSON), rawJSON(run.SoakJSON), rawJSON(run.BaselineJSON)
	v.Steps = make([]releaseStepView, 0, len(steps))
	for _, step := range steps {
		if step.Kind == string(releasecontrol.StepApprovalGrant) {
			continue
		}
		v.Steps = append(v.Steps, newReleaseStepView(step))
		if step.Status == hubstore.ReleaseStepWaiting {
			v.OpenRequests = append(v.OpenRequests, ReleaseRunRequest{
				Kind: ReleaseRequestConfirm, StepID: step.StepID, Summary: "step " + step.Kind + " waits for a person", Since: formatTime(step.UpdatedAt),
			})
		}
	}
	if rr, ok := s.opts.ReleaseRuns.(ReleaseRunRequests); ok {
		more, err := rr.OpenRequests(r.Context(), run)
		if err != nil {
			s.log.Warn("release run open requests unreadable", "run", run.RunID, "err", err)
		}
		v.OpenRequests = append(v.OpenRequests, more...)
	}
	if run.State == hubstore.ReleaseRunUpdatingFleet || run.State == hubstore.ReleaseRunReleased {
		for _, g := range s.svc.FleetGroups() {
			v.Fleet = append(v.Fleet, s.svc.FleetStatus(g))
		}
	}
	writeJSON(w, http.StatusOK, v)
}

// releaseRunWrite is the shared preamble of a release run write: the
// repository with release control enabled, the run, a configured
// controller and the release owner check. reason, when non-empty, is attached
// (bounded) to the audit event before any refusal path so denied audit rows
// preserve the caller's reason alongside detail.refusal. On failure it has
// written the response.
func (s *Server) releaseRunWrite(w http.ResponseWriter, r *http.Request, action, reason string) (hubstore.ReleaseRun, *AuditEvent, ownerCheckResult, bool) {
	st, repo, ok := s.actionRepo(w, r, action)
	if !ok {
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	}
	runID := r.PathValue("runId")
	ev := &AuditEvent{Repo: repo.HubRepoID, Action: action, Target: auditableRunID(runID), Reason: bound(reason, maxReleaseReasonBytes)}
	if !s.releaseControlEnabled(repo) {
		msg := "release control is not enabled for " + repo.HubRepoID
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusConflict, "release-control-disabled", msg)
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	}
	if s.opts.ReleaseRuns == nil {
		s.fail(w, r, *ev, http.StatusServiceUnavailable, "unavailable", "no release controller is configured on this hub")
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	}
	run, err := st.GetReleaseRun(r.Context(), runID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && run.HubRepoID != repo.HubRepoID):
		// An unknown run, or another repository's, is audited like any
		// other refused write.
		msg := "no such release run: " + ev.Target
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusNotFound, "release-run-not-found", msg)
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	case err != nil:
		s.failInternal(w, r, *ev, err)
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, ev, func(hubstore.ReleaseOwner) (bool, error) { return true, nil })
	if !ok {
		return hubstore.ReleaseRun{}, nil, ownerCheckResult{}, false
	}
	return run, ev, own, true
}

// sanitizeReleaseReason removes invalid UTF-8, control characters, and Unicode
// format characters (such as bidi overrides and zero-width characters),
// replacing ASCII line/tab whitespace with a space so words do not run
// together, trims surrounding whitespace, and redacts secrets.
func sanitizeReleaseReason(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		default:
			return r
		}
	}, strings.ToValidUTF8(raw, ""))
	return strings.TrimSpace(redact.Secrets(strings.TrimSpace(cleaned)))
}

// maxAuditedRunID bounds the run id a refused write audits.
const maxAuditedRunID = 128

// auditableRunID is the URL's run id as an audit row records it: valid
// UTF-8, control characters (a NUL fails a Postgres insert, a newline
// forges a log line) replaced and at most maxAuditedRunID bytes. The raw id
// still names the run looked up, so a scrubbed id never matches another run.
func auditableRunID(id string) string {
	id = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(id, "?"))
	return bound(id, maxAuditedRunID)
}

func runActor(r *http.Request) ReleaseRunActor {
	p, _ := PrincipalFrom(r.Context())
	return ReleaseRunActor{Role: p.Role, Name: actor(r), Human: p.Role == RoleAdmin}
}

// withAuditRefusal returns a copy of ev whose Detail map includes the refusal
// message under "refusal", so a caller's Reason and the missing condition are
// both preserved on denied audit rows.
func withAuditRefusal(ev AuditEvent, msg string) AuditEvent {
	if msg == "" {
		return ev
	}
	var m map[string]any
	if existing, ok := ev.Detail.(map[string]any); ok && existing != nil {
		m = maps.Clone(existing)
	} else {
		m = map[string]any{}
	}
	m["refusal"] = msg
	ev.Detail = m
	return ev
}

// controllerRefusal writes a controller error: the refusal's status (409
// by default) for a refusal, 500 without the error's text otherwise.
func (s *Server) controllerRefusal(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	var refusal *ReleaseRunRefusal
	var transition *releasecontrol.RunTransitionError
	switch {
	case errors.As(err, &refusal):
		s.deny(w, r, withAuditRefusal(ev, refusal.Message), cmp.Or(refusal.Status, http.StatusConflict), refusal.Code, refusal.Message)
	case errors.As(err, &transition):
		s.deny(w, r, withAuditRefusal(ev, transition.Error()), http.StatusConflict, transition.Code, transition.Error())
	default:
		s.failInternal(w, r, ev, err)
	}
}

// releaseRunDone audits and answers a successful release run write with the
// run as it is now.
func (s *Server) releaseRunDone(w http.ResponseWriter, r *http.Request, ev *AuditEvent, own ownerCheckResult, run hubstore.ReleaseRun) {
	if fresh, err := s.opts.Store.GetReleaseRun(r.Context(), run.RunID); err == nil {
		run = fresh
	}
	applyOwnerConflictDetail(ev, own)
	s.touchOwnerIfNeeded(r.Context(), s.opts.Store, run.HubRepoID, own)
	s.publish(ChangeReleaseRuns, run.HubRepoID)
	out := map[string]any{"run": newReleaseRunView(run)}
	if len(own.warnings) > 0 {
		out["warnings"] = own.warnings
	}
	s.succeed(w, r, *ev, http.StatusOK, out)
}

type releaseRunReviewRequest struct {
	PR       int    `json:"pr"`
	HeadSHA  string `json:"headSha"`
	Verdict  string `json:"verdict"`
	Findings string `json:"findings"`
}

// handleReleaseRunReview serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/reviews: a combined-change
// review verdict (pass or fail) for a planned pull request at the exact
// head it reviewed. Supervisor tokens may post it.
func (s *Server) handleReleaseRunReview(w http.ResponseWriter, r *http.Request) {
	var body releaseRunReviewRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	verdict := strings.ToLower(strings.TrimSpace(body.Verdict))
	head, okSHA := normalizeFullCommitSHA(body.HeadSHA)
	findings := redact.Secrets(strings.TrimSpace(body.Findings))
	switch {
	case body.PR <= 0:
		writeError(w, http.StatusBadRequest, "bad-request", "pr must be a positive pull request number")
		return
	case !okSHA:
		writeError(w, http.StatusBadRequest, "bad-request", "headSha must be a full 40-character commit SHA")
		return
	case verdict != releasetrain.ReviewPass && verdict != releasetrain.ReviewFail:
		writeError(w, http.StatusBadRequest, "bad-request", "verdict must be pass or fail")
		return
	case verdict == releasetrain.ReviewFail && findings == "":
		writeError(w, http.StatusBadRequest, "bad-request", "a failing verdict needs findings")
		return
	case len(findings) > maxReleaseRunFindingBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("findings over %d bytes", maxReleaseRunFindingBytes))
		return
	}
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunReview, "")
	if !ok {
		return
	}
	ev.Detail = map[string]any{"pr": body.PR, "headSha": head, "verdict": verdict}
	err := s.opts.ReleaseRuns.Review(r.Context(), run, ReleaseRunReview{
		PR: body.PR, HeadSHA: head, Verdict: verdict, Findings: findings, By: runActor(r),
	})
	if err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

type releaseRunSoakRequest struct {
	Action  string `json:"action"`
	Minutes int    `json:"minutes"`
	Reason  string `json:"reason"`
}

// handleReleaseRunSoak serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/soak: extend (by minutes) or
// fail a running soak, with a reason. Supervisor tokens may post it; there
// is no action that shortens or passes a soak.
func (s *Server) handleReleaseRunSoak(w http.ResponseWriter, r *http.Request) {
	var body releaseRunSoakRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	action := strings.ToLower(strings.TrimSpace(body.Action))
	reason := redact.Secrets(strings.TrimSpace(body.Reason))
	switch {
	case action != ReleaseSoakExtend && action != ReleaseSoakFail:
		writeError(w, http.StatusBadRequest, "bad-request", "action must be extend or fail")
		return
	case reason == "":
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	case len(reason) > maxReleaseReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxReleaseReasonBytes))
		return
	case action == ReleaseSoakExtend && (body.Minutes <= 0 || body.Minutes > maxReleaseRunSoakMinutes):
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("an extension needs minutes in 1..%d", maxReleaseRunSoakMinutes))
		return
	case action == ReleaseSoakFail && body.Minutes != 0:
		writeError(w, http.StatusBadRequest, "bad-request", "fail takes no minutes")
		return
	}
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunSoak, reason)
	if !ok {
		return
	}
	ev.Detail = map[string]any{"action": action, "minutes": body.Minutes}
	if run.State != hubstore.ReleaseRunSoaking {
		s.deny(w, r, *ev, http.StatusConflict, "release-run-not-soaking", fmt.Sprintf("release run %s is %s, not soaking", run.RunID, run.State))
		return
	}
	err := s.opts.ReleaseRuns.Soak(r.Context(), run, ReleaseRunSoakAction{Action: action, Minutes: body.Minutes, Reason: reason, By: runActor(r)})
	if err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

type releaseRunNoteRequest struct {
	Note   string `json:"note"`
	Reason string `json:"reason"`
	// Retry, on resume only, starts the next attempt instead of continuing
	// at the stored step.
	Retry bool `json:"retry"`
}

func decodeReleaseRunNote(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body releaseRunNoteRequest
	if !decodeJSON(w, r, &body) {
		return "", false
	}
	note := sanitizeReleaseReason(body.Note + " " + body.Reason)
	if len(note) > maxReleaseReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxReleaseReasonBytes))
		return "", false
	}
	return note, true
}

// handleReleaseRunResume serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/resume: an admin continues a
// stopped run at its stored step (or with "retry": true starts the next
// attempt), with an optional note; a repo-scoped supervisor may resume with
// "retry": false and a required reason from retrying or needs_human when the
// failed main_ci or qualification gate is green at the exact failed commit.
func (s *Server) handleReleaseRunResume(w http.ResponseWriter, r *http.Request) {
	p, has := PrincipalFrom(r.Context())
	if !has || (p.Role != RoleAdmin && p.Role != RoleSupervisor) {
		writeError(w, http.StatusForbidden, "forbidden", errForbiddenSupervisor.Error())
		return
	}
	var body releaseRunNoteRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	note := sanitizeReleaseReason(body.Note + " " + body.Reason)
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunResume, note)
	if !ok {
		return
	}
	ev.Detail = map[string]any{"retry": body.Retry}
	if len(note) > maxReleaseReasonBytes {
		msg := fmt.Sprintf("note over %d bytes", maxReleaseReasonBytes)
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusBadRequest, "bad-request", msg)
		return
	}
	if !isAdmin(r) {
		if body.Retry {
			msg := "supervisor may not resume with retry=true"
			s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusForbidden, codeReleaseRunSupervisorDenied, msg)
			return
		}
		if note == "" {
			msg := "reason is required"
			s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusBadRequest, "bad-request", msg)
			return
		}
		if run.State != hubstore.ReleaseRunRetrying && run.State != hubstore.ReleaseRunNeedsHuman {
			msg := fmt.Sprintf("release run %s is in state %s (supervisor may resume only from retrying or needs_human)", run.RunID, run.State)
			s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusForbidden, codeReleaseRunSupervisorDenied, msg)
			return
		}
	}
	if err := s.opts.ReleaseRuns.Resume(r.Context(), run, runActor(r), note, body.Retry); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

type releaseRunRerunFailedJobsRequest struct {
	WorkflowRunID int64  `json:"workflowRunId"`
	Reason        string `json:"reason"`
}

// handleReleaseRunRerunFailedJobs serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs: rerun the
// failed jobs of a completed failed workflow run belonging to this attempt,
// at most once per attempt, with a required reason. Admits an admin or a
// repo-scoped supervisor.
func (s *Server) handleReleaseRunRerunFailedJobs(w http.ResponseWriter, r *http.Request) {
	p, has := PrincipalFrom(r.Context())
	if !has || (p.Role != RoleAdmin && p.Role != RoleSupervisor) {
		writeError(w, http.StatusForbidden, "forbidden", errForbiddenSupervisor.Error())
		return
	}
	var body releaseRunRerunFailedJobsRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	reason := sanitizeReleaseReason(body.Reason)
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunRerunFailedJobs, reason)
	if !ok {
		return
	}
	ev.Detail = map[string]any{"workflowRunId": body.WorkflowRunID}
	switch {
	case body.WorkflowRunID <= 0:
		msg := "workflowRunId must be a positive integer"
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusBadRequest, "bad-request", msg)
		return
	case reason == "":
		msg := "reason is required"
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusBadRequest, "bad-request", msg)
		return
	case len(reason) > maxReleaseReasonBytes:
		msg := fmt.Sprintf("reason over %d bytes", maxReleaseReasonBytes)
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusBadRequest, "bad-request", msg)
		return
	}
	if err := s.opts.ReleaseRuns.RerunFailedJobs(r.Context(), run, body.WorkflowRunID, reason, runActor(r)); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

// handleReleaseRunCancel serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/cancel (human only).
func (s *Server) handleReleaseRunCancel(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	reason, ok := decodeReleaseRunNote(w, r)
	if !ok {
		return
	}
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunCancel, reason)
	if !ok {
		return
	}
	if run.State == hubstore.ReleaseRunReleased || run.State == hubstore.ReleaseRunCancelled {
		s.deny(w, r, *ev, http.StatusConflict, releasecontrol.CodeInvalidRunState, fmt.Sprintf("release run %s is already %s", run.RunID, run.State))
		return
	}
	if err := s.opts.ReleaseRuns.Cancel(r.Context(), run, runActor(r), reason); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

// handleReleaseRunUnfreeze serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/unfreeze (human only): undo the
// freeze a cancelled or released run left behind.
func (s *Server) handleReleaseRunUnfreeze(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	reason, ok := decodeReleaseRunNote(w, r)
	if !ok {
		return
	}
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunUnfreeze, reason)
	if !ok {
		return
	}
	if run.State != hubstore.ReleaseRunReleased && run.State != hubstore.ReleaseRunCancelled {
		s.deny(w, r, *ev, http.StatusConflict, releasecontrol.CodeInvalidRunState,
			fmt.Sprintf("release run %s is %s; its freeze stays for its retry until it is cancelled or released", run.RunID, run.State))
		return
	}
	if err := s.opts.ReleaseRuns.Unfreeze(r.Context(), run, runActor(r), reason); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.publish(ChangeReleasePipeline, run.HubRepoID)
	s.publish(ChangeReleaseTrain, run.HubRepoID)
	s.releaseRunDone(w, r, ev, own, run)
}

// handleReleasePlanUnfreeze serves POST
// /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze (human, admin only,
// a recent sign-in): an admin's way out of any freeze of a plan, including
// a live run's own plan or one a supervisor froze. Release control only.
func (s *Server) handleReleasePlanUnfreeze(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	reason, ok := decodeReleaseRunNote(w, r)
	if !ok {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleasePlanUnfreeze)
	if !ok {
		return
	}
	planID := r.PathValue("planId")
	ev := &AuditEvent{Repo: repo.HubRepoID, Action: actionReleasePlanUnfreeze, Target: auditableRunID(planID), Reason: reason}
	if !s.releaseControlEnabled(repo) {
		s.deny(w, r, *ev, http.StatusConflict, "release-control-disabled", "release control is not enabled for "+repo.HubRepoID)
		return
	}
	if s.opts.ReleaseRuns == nil {
		s.fail(w, r, *ev, http.StatusServiceUnavailable, "unavailable", "no release controller is configured on this hub")
		return
	}
	plan, err := st.GetReleasePlan(r.Context(), planID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && plan.HubRepoID != repo.HubRepoID):
		s.deny(w, r, *ev, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+ev.Target)
		return
	case err != nil:
		s.failInternal(w, r, *ev, err)
		return
	}
	ev.Detail = map[string]any{"from": plan.State}
	if plan.State != hubstore.ReleasePlanFrozen {
		s.deny(w, r, *ev, http.StatusConflict, "invalid-plan-state", fmt.Sprintf("release plan %s is %s, not frozen", plan.PlanID, plan.State))
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, ev, func(hubstore.ReleaseOwner) (bool, error) { return true, nil })
	if !ok {
		return
	}
	if err := s.opts.ReleaseRuns.UnfreezePlan(r.Context(), plan, runActor(r), reason); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	if fresh, err := st.GetReleasePlan(r.Context(), planID); err == nil {
		plan = fresh
	}
	ev.Detail.(map[string]any)["to"] = plan.State
	applyOwnerConflictDetail(ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.publish(ChangeReleasePipeline, repo.HubRepoID)
	out := newReleasePlanView(plan)
	out.Warnings = own.warnings
	s.succeed(w, r, *ev, http.StatusOK, out)
}

// handleReleaseRunConfirm serves POST
// /api/v1/repos/{repoId}/release-runs/{runId}/steps/{stepId}/confirm (human
// only): a person ran the step the run paused on, because its operator
// target has no configured workflow (design §6).
func (s *Server) handleReleaseRunConfirm(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	note, ok := decodeReleaseRunNote(w, r)
	if !ok {
		return
	}
	run, ev, own, ok := s.releaseRunWrite(w, r, actionReleaseRunConfirm, note)
	if !ok {
		return
	}
	stepID := r.PathValue("stepId")
	ev.Target = run.RunID + "/" + stepID
	step, err := s.opts.Store.GetReleaseStep(r.Context(), stepID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && step.RunID != run.RunID):
		s.deny(w, r, *ev, http.StatusNotFound, "release-step-not-found", "no such release step: "+stepID)
		return
	case err != nil:
		s.failInternal(w, r, *ev, err)
		return
	}
	if step.Status != hubstore.ReleaseStepWaiting || step.Attempt != run.Attempt {
		s.deny(w, r, *ev, http.StatusConflict, "release-step-not-waiting", fmt.Sprintf("release step %s is %s, not waiting for a person", stepID, step.Status))
		return
	}
	if err := s.opts.ReleaseRuns.ConfirmStep(r.Context(), run, step, runActor(r), note); err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	s.releaseRunDone(w, r, ev, own, run)
}

// releaseRunStatesActive are the run states of a run still in progress.
var releaseRunStatesActive = []string{
	hubstore.ReleaseRunPreparing, hubstore.ReleaseRunMerging, hubstore.ReleaseRunQualifying,
	hubstore.ReleaseRunAwaitingPromotion, hubstore.ReleaseRunReleasing, hubstore.ReleaseRunRollingOut,
	hubstore.ReleaseRunSoaking, hubstore.ReleaseRunUpdatingFleet, hubstore.ReleaseRunRollingBack,
	hubstore.ReleaseRunFixing, hubstore.ReleaseRunRetrying, hubstore.ReleaseRunNeedsHuman,
}

// ActiveReleaseRun returns repo's newest release run still in progress, for
// a handover to a new supervisor session; ok is false when there is none.
func ActiveReleaseRun(ctx context.Context, st hubstore.Store, hubRepoID string) (hubstore.ReleaseRun, bool, error) {
	runs, err := st.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: hubRepoID, States: slices.Clone(releaseRunStatesActive), Limit: 1})
	if err != nil || len(runs) == 0 {
		return hubstore.ReleaseRun{}, false, err
	}
	return runs[0], true, nil
}
