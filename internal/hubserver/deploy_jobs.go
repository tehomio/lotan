package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/huboidc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// CI-brokered deploy jobs (supervisor-vault-and-ops-autonomy design §2.2): a
// github_workflow deploy adapter dispatches a workflow with the job id and a
// one-time nonce; the job claims itself and later reports its result with a
// GitHub Actions OIDC token. Both routes are in the oidc auth tier with the
// release step routes. The job record lives in hub_flow_state
// (flow_name = DeployJobFlowName, state_key = job id); the executor writes it
// through RecordDeployJob before the workflow starts.

// DeployJobFlowName is the hub_flow_state flow of deploy job records.
const DeployJobFlowName = "deploy-job"

// Deploy job statuses.
const (
	DeployJobDispatched = "dispatched"
	DeployJobRunning    = "running"
	DeployJobSucceeded  = "succeeded"
	DeployJobFailed     = "failed"
	// DeployJobExpired is a dispatched job whose claim deadline passed.
	DeployJobExpired = "expired"
	// DeployJobVoided is a job whose workflow dispatch failed; its nonce
	// can no longer be claimed.
	DeployJobVoided = "voided"
)

// Audit actions of the deploy job routes.
const (
	actionDeployCIClaim  = "deploy.ci_claim"
	actionDeployCIResult = "deploy.ci_result"
)

// Wake identity of a failed CI deploy job (flow "deploy").
const WakeKindDeployJobFailed = "deploy-job-failed"

// errDeployOIDC is the 401 reason on the deploy job routes.
var errDeployOIDC = errors.New("deploy job routes accept only a valid GitHub Actions OIDC token for the hub")

// deployJobMu serializes the read-check-write of deploy job records (record,
// void, claim, result, expiry), so a claim moves a job from dispatched to
// running exactly once.
var deployJobMu sync.Mutex

// DeployJobRecord is the stored state of one CI-brokered deploy job.
type DeployJobRecord struct {
	JobID     string `json:"jobId"`
	Adapter   string `json:"adapter"`
	HubRepoID string `json:"hubRepoId"`
	Bead      string `json:"bead,omitempty"`
	DeploySHA string `json:"deploySha,omitempty"`
	Status    string `json:"status"`
	// NonceHash is huboidc.NonceHash of the one-time nonce; a claim clears
	// it. The job view never shows it.
	NonceHash string `json:"nonceHash,omitempty"`
	// WorkflowRepo's WorkflowFile on WorkflowRef is the only run that may
	// claim the job.
	WorkflowRepo  string        `json:"workflowRepo"`
	WorkflowFile  string        `json:"workflowFile"`
	WorkflowRef   string        `json:"workflowRef"`
	Target        string        `json:"target"`
	LockKey       string        `json:"lockKey,omitempty"`
	LockTTL       time.Duration `json:"lockTtl,omitempty"`
	DispatchedAt  time.Time     `json:"dispatchedAt"`
	ClaimDeadline time.Time     `json:"claimDeadline"`
	// Claim records the run that claimed the job.
	Claim *ReleaseStepClaim `json:"claim,omitempty"`
	// Result is the job's reported outcome.
	Result *DeployJobResult `json:"result,omitempty"`
	// UpdatedAt is the last status change.
	UpdatedAt time.Time `json:"updatedAt"`
}

// DeployJobResult is a job's reported outcome: a bounded non-secret summary
// and, for Terraform, plan counts and addresses (never values).
type DeployJobResult struct {
	Status     string           `json:"status"`
	Summary    string           `json:"summary,omitempty"`
	Plan       *ReleaseStepPlan `json:"plan,omitempty"`
	ReportedAt time.Time        `json:"reportedAt"`
}

// deployJobStore is the hub_flow_state and hub_locks surface of deploy jobs.
type deployJobStore interface {
	GetFlowState(ctx context.Context, flowName, stateKey string) (hubstore.FlowState, error)
	PutFlowState(ctx context.Context, fs hubstore.FlowState) error
	ListFlowStates(ctx context.Context, flowName string) ([]hubstore.FlowState, error)
	ReleaseLock(ctx context.Context, lockKey, ownerKind, ownerID string) error
}

// RecordDeployJob stores job as dispatched (hubdeploy.Executor.RecordJob):
// only the nonce hash is kept.
func RecordDeployJob(ctx context.Context, st deployJobStore, job hubdeploy.DeployJob) error {
	if strings.TrimSpace(job.ID) == "" || job.NonceHash == "" {
		return errors.New("hubserver: a deploy job needs an id and a nonce hash")
	}
	deployJobMu.Lock()
	defer deployJobMu.Unlock()
	if _, err := st.GetFlowState(ctx, DeployJobFlowName, job.ID); err == nil {
		return fmt.Errorf("hubserver: deploy job %s already exists", job.ID)
	} else if !errors.Is(err, hubstore.ErrNotFound) {
		return err
	}
	now := job.DispatchedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	deadline := job.ClaimDeadline
	if deadline.IsZero() {
		deadline = now.Add(hubdeploy.DefaultClaimWindow)
	}
	return putDeployJob(ctx, st, DeployJobRecord{
		JobID: job.ID, Adapter: job.Adapter, HubRepoID: job.HubRepoID, Bead: job.Bead, DeploySHA: job.DeploySHA,
		Status: DeployJobDispatched, NonceHash: job.NonceHash, WorkflowRepo: job.Repo, WorkflowFile: job.Workflow,
		WorkflowRef: job.Ref, Target: job.Target, LockKey: job.LockKey, LockTTL: job.LockTTL,
		DispatchedAt: now, ClaimDeadline: deadline, UpdatedAt: now,
	})
}

// VoidDeployJob makes a dispatched job's nonce unclaimable after its
// workflow dispatch failed (hubdeploy.Executor.VoidJob). Voiding a job that
// is already claimed is an error: its lock must stay with the run.
func VoidDeployJob(ctx context.Context, st deployJobStore, jobID string) error {
	deployJobMu.Lock()
	defer deployJobMu.Unlock()
	job, err := readDeployJob(ctx, st, jobID)
	if err != nil {
		return err
	}
	switch job.Status {
	case DeployJobVoided, DeployJobExpired:
		return nil
	case DeployJobDispatched:
	default:
		return fmt.Errorf("hubserver: deploy job %s is %s and cannot be voided", jobID, job.Status)
	}
	job.Status, job.NonceHash, job.UpdatedAt = DeployJobVoided, "", time.Now().UTC()
	return putDeployJob(ctx, st, job)
}

// ExpireDeployJobs marks every dispatched job whose claim deadline passed by
// now expired, voiding its nonce and releasing its lock, and returns how many
// it expired. A periodic sweep runs it; a claim past the deadline expires its
// job too.
func ExpireDeployJobs(ctx context.Context, st deployJobStore, now time.Time) (int, error) {
	deployJobMu.Lock()
	defer deployJobMu.Unlock()
	rows, err := st.ListFlowStates(ctx, DeployJobFlowName)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, fs := range rows {
		var job DeployJobRecord
		if json.Unmarshal([]byte(fs.StateJSON), &job) != nil || job.Status != DeployJobDispatched || !now.After(job.ClaimDeadline) {
			continue
		}
		if err := expireDeployJobLocked(ctx, st, job, now); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// expireDeployJobLocked marks a dispatched job expired and releases its
// lock; deployJobMu is held.
func expireDeployJobLocked(ctx context.Context, st deployJobStore, job DeployJobRecord, now time.Time) error {
	job.Status, job.NonceHash, job.UpdatedAt = DeployJobExpired, "", now
	if err := putDeployJob(ctx, st, job); err != nil {
		return err
	}
	return releaseDeployJobLock(ctx, st, job)
}

func releaseDeployJobLock(ctx context.Context, st deployJobStore, job DeployJobRecord) error {
	if job.LockKey == "" {
		return nil
	}
	return st.ReleaseLock(context.WithoutCancel(ctx), job.LockKey, hubstore.LockOwnerDeploy, job.JobID)
}

func readDeployJob(ctx context.Context, st deployJobStore, jobID string) (DeployJobRecord, error) {
	fs, err := st.GetFlowState(ctx, DeployJobFlowName, jobID)
	if err != nil {
		return DeployJobRecord{}, err
	}
	var job DeployJobRecord
	if err := json.Unmarshal([]byte(fs.StateJSON), &job); err != nil {
		return DeployJobRecord{}, fmt.Errorf("deploy job %s: %w", jobID, err)
	}
	return job, nil
}

func putDeployJob(ctx context.Context, st deployJobStore, job DeployJobRecord) error {
	b, err := json.Marshal(job)
	if err != nil {
		return err
	}
	return st.PutFlowState(ctx, hubstore.FlowState{FlowName: DeployJobFlowName, StateKey: job.JobID, StateJSON: string(b), UpdatedAt: job.UpdatedAt})
}

// workflowRun is the identity a run that may claim job carries: the
// adapter's workflow_ref is a branch name, the token's ref its full
// refs/heads/ form.
func (job DeployJobRecord) workflowRun() huboidc.WorkflowRun {
	ref := cmp.Or(strings.TrimSpace(job.WorkflowRef), hubdeploy.DefaultWorkflowRef)
	return huboidc.WorkflowRun{Repository: job.WorkflowRepo, Workflow: job.WorkflowFile, Ref: "refs/heads/" + ref, Event: huboidc.EventWorkflowDispatch}
}

// mismatch reports why claims are not a workflow_dispatch run of job's
// workflow on its ref, or "" when they are.
func (job DeployJobRecord) mismatch(c OIDCClaims) string {
	if strings.TrimSpace(job.WorkflowRepo) == "" || strings.TrimSpace(job.WorkflowFile) == "" {
		return "the deploy job names no workflow"
	}
	return job.workflowRun().Mismatch(c)
}

// deployJobView is the read-only job state (never the nonce hash).
type deployJobView struct {
	JobID         string            `json:"jobId"`
	Adapter       string            `json:"adapter"`
	HubRepoID     string            `json:"hubRepoId"`
	Bead          string            `json:"bead,omitempty"`
	DeploySHA     string            `json:"deploySha,omitempty"`
	Status        string            `json:"status"`
	WorkflowRepo  string            `json:"workflowRepo"`
	WorkflowFile  string            `json:"workflowFile"`
	WorkflowRef   string            `json:"workflowRef"`
	Target        string            `json:"target"`
	LockKey       string            `json:"lockKey,omitempty"`
	DispatchedAt  string            `json:"dispatchedAt"`
	ClaimDeadline string            `json:"claimDeadline"`
	UpdatedAt     string            `json:"updatedAt"`
	Claim         *ReleaseStepClaim `json:"claim,omitempty"`
	Result        *DeployJobResult  `json:"result,omitempty"`
}

func newDeployJobView(job DeployJobRecord) deployJobView {
	return deployJobView{
		JobID: job.JobID, Adapter: job.Adapter, HubRepoID: job.HubRepoID, Bead: job.Bead, DeploySHA: job.DeploySHA,
		Status: job.Status, WorkflowRepo: job.WorkflowRepo, WorkflowFile: job.WorkflowFile, WorkflowRef: job.WorkflowRef,
		Target: job.Target, LockKey: job.LockKey, DispatchedAt: formatTime(job.DispatchedAt),
		ClaimDeadline: formatTime(job.ClaimDeadline), UpdatedAt: formatTime(job.UpdatedAt), Claim: job.Claim, Result: job.Result,
	}
}

// deployJobRoute reports whether r targets POST
// /api/v1/deploy-jobs/{jobId}/claim or /result: the oidc auth tier.
func deployJobRoute(r *http.Request) (action string, ok bool) {
	if r.Method != http.MethodPost {
		return "", false
	}
	seg, canonical := apiSegments(r)
	if !canonical || len(seg) != 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "deploy-jobs" {
		return "", false
	}
	switch seg[4] {
	case "claim":
		return actionDeployCIClaim, true
	case "result":
		return actionDeployCIResult, true
	}
	return "", false
}

// deployJobCtx is the job a deploy job route acts on.
type deployJobCtx struct {
	st     hubstore.Store
	job    DeployJobRecord
	claims OIDCClaims
	ev     AuditEvent
}

// loadDeployJob resolves the job of a deploy job route and checks that the
// caller's OIDC token is a workflow_dispatch run of the job's workflow on its
// ref. On failure it has audited and written the refusal. deployJobMu is
// held by the caller.
func (s *Server) loadDeployJob(w http.ResponseWriter, r *http.Request, action string) (deployJobCtx, bool) {
	jobID := r.PathValue("jobId")
	c := deployJobCtx{ev: AuditEvent{Action: action, Target: jobID}}
	claims, ok := oidcClaimsFrom(r.Context())
	if !ok {
		s.deny(w, r, c.ev, http.StatusUnauthorized, "unauthenticated", errDeployOIDC.Error())
		return c, false
	}
	c.claims = claims
	c.ev.Detail = map[string]any{"repository": claims.Repository, "workflowRef": claims.WorkflowRef, "runId": claims.RunID, "eventName": claims.EventName}
	if s.opts.Store == nil {
		s.fail(w, r, c.ev, http.StatusServiceUnavailable, "unavailable", "no hub store is configured")
		return c, false
	}
	c.st = s.opts.Store
	job, err := readDeployJob(r.Context(), c.st, jobID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.deny(w, r, c.ev, http.StatusNotFound, "deploy-job-not-found", "no such deploy job: "+jobID)
		return c, false
	case err != nil:
		s.failInternal(w, r, c.ev, err)
		return c, false
	}
	c.job = job
	c.ev.Repo = job.HubRepoID
	if why := job.mismatch(claims); why != "" {
		// The audit row keeps which claim mismatched; the caller learns only
		// that its token does not match the job.
		ev := c.ev
		ev.Reason = why
		s.deny(w, r, ev, http.StatusForbidden, "deploy-workflow-mismatch", "the OIDC token does not match this deploy job's workflow")
		return c, false
	}
	return c, true
}

type deployJobClaimResponse struct {
	JobID        string `json:"jobId"`
	HubRepoID    string `json:"hubRepoId"`
	Adapter      string `json:"adapter"`
	Target       string `json:"target"`
	DeploySHA    string `json:"deploySha"`
	WorkflowRepo string `json:"workflowRepo"`
	WorkflowFile string `json:"workflowFile"`
	RunID        string `json:"runId"`
}

// handleDeployJobClaim serves POST /api/v1/deploy-jobs/{jobId}/claim (oidc
// tier, design §2.2 step 3): the dispatched workflow run claims its job with
// the job's one-time nonce. The token must be a workflow_dispatch run of the
// job's workflow on its ref. The job moves from dispatched to running once:
// any second claim, or a claim after the claim deadline (which expires the
// job and releases its lock), is 409; a nonce that does not match is 401.
// Only after this 200 does the workflow log into Vault with its own narrow
// role. Every refusal is audited as denied.
func (s *Server) handleDeployJobClaim(w http.ResponseWriter, r *http.Request) {
	var body releaseStepClaimRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	deployJobMu.Lock()
	defer deployJobMu.Unlock()
	c, ok := s.loadDeployJob(w, r, actionDeployCIClaim)
	if !ok {
		return
	}
	now := s.auth.now().UTC()
	switch {
	case c.job.Status != DeployJobDispatched:
		s.deny(w, r, c.ev, http.StatusConflict, "deploy-job-claimed",
			fmt.Sprintf("deploy job %s is %s, not dispatched", c.job.JobID, c.job.Status))
		return
	case now.After(c.job.ClaimDeadline):
		if err := expireDeployJobLocked(r.Context(), c.st, c.job, now); err != nil {
			s.failInternal(w, r, c.ev, err)
			return
		}
		s.deny(w, r, c.ev, http.StatusConflict, "deploy-job-expired",
			fmt.Sprintf("deploy job %s was not claimed before %s", c.job.JobID, formatTime(c.job.ClaimDeadline)))
		return
	case !huboidc.VerifyNonce(body.Nonce, c.job.NonceHash):
		s.deny(w, r, c.ev, http.StatusUnauthorized, "unauthenticated", "the deploy job nonce does not match")
		return
	case strings.TrimSpace(c.claims.RunID) == "":
		s.deny(w, r, c.ev, http.StatusForbidden, "deploy-workflow-mismatch", "the token carries no run_id")
		return
	}
	job := c.job
	job.Status, job.NonceHash, job.UpdatedAt = DeployJobRunning, "", now
	job.Claim = &ReleaseStepClaim{
		RunID: c.claims.RunID, RunAttempt: c.claims.RunAttempt, Repository: c.claims.Repository,
		WorkflowRef: c.claims.WorkflowRef, Actor: c.claims.Actor, ClaimedAt: now,
	}
	if err := putDeployJob(r.Context(), c.st, job); err != nil {
		s.failInternal(w, r, c.ev, err)
		return
	}
	s.succeed(w, r, c.ev, http.StatusOK, deployJobClaimResponse{
		JobID: job.JobID, HubRepoID: job.HubRepoID, Adapter: job.Adapter, Target: job.Target, DeploySHA: job.DeploySHA,
		WorkflowRepo: job.WorkflowRepo, WorkflowFile: job.WorkflowFile, RunID: c.claims.RunID,
	})
}

type deployJobResultRequest struct {
	// Status is succeeded or failed.
	Status  string           `json:"status"`
	Summary string           `json:"summary"`
	Plan    *ReleaseStepPlan `json:"plan"`
}

// handleDeployJobResult serves POST /api/v1/deploy-jobs/{jobId}/result (oidc
// tier, design §2.2 step 4): the run that claimed the job reports its
// outcome (succeeded or failed) with a bounded non-secret summary and
// optional Terraform plan counts and addresses. The token's run_id must be
// the claiming run's. The job's lock is released, and a failed job wakes the
// supervisor.
func (s *Server) handleDeployJobResult(w http.ResponseWriter, r *http.Request) {
	var body deployJobResultRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	status := strings.ToLower(strings.TrimSpace(body.Status))
	summary := redact.Secrets(strings.TrimSpace(body.Summary))
	switch {
	case status != DeployJobSucceeded && status != DeployJobFailed:
		writeError(w, http.StatusBadRequest, "bad-request", "status must be succeeded or failed")
		return
	case len(summary) > maxStepSummaryBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("summary over %d bytes", maxStepSummaryBytes))
		return
	}
	if p := body.Plan; p != nil {
		if p.Add < 0 || p.Change < 0 || p.Destroy < 0 || len(p.Addresses) > maxPlanAddresses ||
			slices.ContainsFunc(p.Addresses, func(a string) bool { return a == "" || len(a) > maxPlanAddressBytes }) {
			writeError(w, http.StatusBadRequest, "bad-request",
				fmt.Sprintf("plan counts must be non-negative with at most %d non-empty addresses of at most %d bytes", maxPlanAddresses, maxPlanAddressBytes))
			return
		}
	}
	// The record's read-check-write runs under deployJobMu; the best-effort
	// supervisor wake and the response run after it is released.
	c, job, ok := func() (deployJobCtx, DeployJobRecord, bool) {
		deployJobMu.Lock()
		defer deployJobMu.Unlock()
		return s.recordDeployJobResult(w, r, status, summary, body.Plan)
	}()
	if !ok {
		return
	}
	if status == DeployJobFailed {
		s.wakeDeployJobFailed(r.Context(), job)
	}
	s.succeed(w, r, c.ev, http.StatusOK, map[string]any{"jobId": job.JobID, "status": job.Status})
}

// recordDeployJobResult checks and stores a CI deploy job's result and
// releases its lock. On refusal or failure it has audited and written the
// response. deployJobMu is held.
func (s *Server) recordDeployJobResult(w http.ResponseWriter, r *http.Request, status, summary string, plan *ReleaseStepPlan) (deployJobCtx, DeployJobRecord, bool) {
	c, ok := s.loadDeployJob(w, r, actionDeployCIResult)
	if !ok {
		return c, DeployJobRecord{}, false
	}
	if c.job.Status != DeployJobRunning {
		s.deny(w, r, c.ev, http.StatusConflict, "deploy-job-not-running",
			fmt.Sprintf("deploy job %s is %s, not running", c.job.JobID, c.job.Status))
		return c, DeployJobRecord{}, false
	}
	if c.job.Claim == nil || c.claims.RunID == "" || c.claims.RunID != c.job.Claim.RunID {
		s.deny(w, r, c.ev, http.StatusForbidden, "deploy-job-run-mismatch",
			fmt.Sprintf("workflow run %q did not claim deploy job %s", c.claims.RunID, c.job.JobID))
		return c, DeployJobRecord{}, false
	}
	now := s.auth.now().UTC()
	job := c.job
	job.Status, job.UpdatedAt = status, now
	job.Result = &DeployJobResult{Status: status, Summary: summary, Plan: plan, ReportedAt: now}
	if err := putDeployJob(r.Context(), c.st, job); err != nil {
		s.failInternal(w, r, c.ev, err)
		return c, DeployJobRecord{}, false
	}
	if err := releaseDeployJobLock(r.Context(), c.st, job); err != nil {
		s.log.Warn("deploy job lock was not released; it expires with its TTL", "job", job.JobID, "lock", job.LockKey, "err", err)
	}
	if m, ok := c.ev.Detail.(map[string]any); ok {
		m["status"] = status
		if plan != nil {
			m["plan"] = map[string]int{"add": plan.Add, "change": plan.Change, "destroy": plan.Destroy}
		}
	}
	return c, job, true
}

// wakeDeployJobFailed tells the supervisors of the job's repository that a
// CI deploy job failed, best effort.
func (s *Server) wakeDeployJobFailed(ctx context.Context, job DeployJobRecord) {
	summary := fmt.Sprintf("CI deploy job %s (%s -> %s) failed", job.JobID, job.Adapter, job.Target)
	details, _ := json.Marshal(map[string]any{
		"severity": string(supervisorflows.WakeActionable), "job_id": job.JobID, "adapter": job.Adapter,
		"target": job.Target, "bead": job.Bead, "deploy_sha": job.DeploySHA, "summary": job.Result.Summary,
	})
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatchSendTimeout)
	defer cancel()
	if _, err := s.svc.SendSupervisorWake(wctx, &hubpb.SupervisorWake{
		Flow: supervisorflows.DeployFlowName, Kind: WakeKindDeployJobFailed, HubRepoId: job.HubRepoID,
		Target: job.JobID, Summary: summary, DetailsJson: string(details),
	}); err != nil {
		s.log.Debug("deploy job failure wake not delivered", "job", job.JobID, "err", err)
	}
}

// handleDeployJobGet serves GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}:
// the read-only state of one CI deploy job of the repository (admin and
// repository-scoped supervisor). A job of another repository answers like
// an unknown one.
func (s *Server) handleDeployJobGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("jobId")
	job, err := readDeployJob(r.Context(), st, jobID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && job.HubRepoID != repo.HubRepoID):
		writeError(w, http.StatusNotFound, "deploy-job-not-found", "no such deploy job: "+jobID)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", "reading the deploy job failed")
		return
	}
	writeJSON(w, http.StatusOK, newDeployJobView(job))
}

// deployDispatchedResponse is the 202 answer of a github_workflow deploy.
type deployDispatchedResponse struct {
	JobID        string   `json:"jobId"`
	Status       string   `json:"status"`
	Adapter      string   `json:"adapter"`
	WorkflowRepo string   `json:"workflowRepo"`
	WorkflowFile string   `json:"workflowFile"`
	WorkflowRef  string   `json:"workflowRef"`
	Target       string   `json:"target"`
	LockKey      string   `json:"lockKey,omitempty"`
	ApprovalID   string   `json:"approvalId,omitempty"`
	Dangerous    bool     `json:"dangerous"`
	Warnings     []string `json:"warnings,omitempty"`
}

func newDeployDispatchedResponse(res hubdeploy.Result, approvalID string, warnings []string) deployDispatchedResponse {
	j := res.Job
	return deployDispatchedResponse{
		JobID: j.ID, Status: DeployJobDispatched, Adapter: res.Adapter, WorkflowRepo: j.Repo, WorkflowFile: j.Workflow,
		WorkflowRef: j.Ref, Target: j.Target, LockKey: j.LockKey, ApprovalID: approvalID,
		Dangerous: res.BlastRadius.Dangerous, Warnings: warnings,
	}
}
