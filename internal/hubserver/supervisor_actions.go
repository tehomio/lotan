package hubserver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/worktrees"
)

// The server-backed supervisor action APIs (design §4). Every mutating route
// is reached only by an admin or a supervisor whose token scope allows the
// repository (requireAuth/supervisorAdmitted, re-checked here by
// allowRepo), enforces the release-train gate, holds and approvals, and
// records its outcome (ok, denied or failed) in hub_action_audit. A route
// whose backend is not configured answers 503.

// DefaultMaxBranchResets is the ResetBranch relays a supervisor may make per
// repository branch before an admin must override (the unblock flow's
// default max_branch_resets).
const DefaultMaxBranchResets = 1

// Bounds on action request fields.
const (
	maxTitleBytes      = 512
	maxNoteBytes       = 16 * 1024
	maxCloseReasonByte = 1024
	maxListLimit       = 1000
	defaultAuditLimit  = 100
)

// Audit action names.
const (
	actionBeadCreate       = "bead.create"
	actionBeadCreateDrain  = "bead.create_drain"
	actionBeadUpdate       = "bead.update"
	actionBeadClose        = "bead.close"
	actionBeadUnblock      = "bead.unblock"
	actionPRMerge          = "pr.merge"
	actionPRCloseout       = "pr.closeout"
	actionPRUpdateBranch   = "pr.update_branch"
	actionPRReady          = "pr.ready"
	actionBranchReset      = "branch.reset"
	actionReleaseTrainOpen = "release_train.open"
	actionReleaseTrainHold = "release_train.hold"
	actionDeploy           = "deploy.exec"
	actionApprovalDecide   = "approval.decide"
	actionDrainAdd         = "drain.add"
	actionClearExhausted   = "run.clear_exhausted"
	actionKillPane         = "pane.kill"
	actionLeaseAbort       = "lease.abort"
	actionQuestionAnswer   = "question.answer"
)

// Approval kinds the action routes create or act on.
const (
	approvalKindDeploy           = "deploy"
	approvalKindReleaseTrain     = "release-train"
	approvalKindRenovateMerge    = supervisorflows.RenovateMergeApprovalKind
	approvalKindSecurityRotate   = supervisorflows.SecurityRotateApprovalKind
	approvalKindSecurityCVEMerge = security.SecurityCVEMergeApprovalKind
	approvalKindReleasePRMerge   = supervisorflows.ReleasePRMergeApprovalKind
	approvalKindPRReady          = "pr-ready"
	// approvalKindIncidentRemediate is the card of a Tier 1 incident
	// remediation (hubsupervisor.IncidentRemediateKind, which hubserver
	// cannot import): approving it is admin-only with a recent sign-in, an
	// operator may reject it.
	approvalKindIncidentRemediate = "incident-remediate"
)

// BeadWriter is the tracker write surface the bead routes use;
// *doltbeads.Client implements it.
type BeadWriter interface {
	Show(beadID string) (beads.Record, error)
	Create(req doltbeads.CreateBeadRequest) (beads.Record, error)
	AddDep(issueID, dependsOnID, depType string) error
	AddLabel(beadID, label string) error
	RemoveLabel(beadID, label string) error
	Note(beadID, text string) error
	Block(beadID, reason string) error
	Release(beadID, reason string) error
	// Reopen returns a bead to open from open, in_progress or blocked with
	// reason noted; a closed bead is left untouched and is an error.
	Reopen(beadID, reason string) error
	Close(beadID, reason string) error
	// SetMetadata replaces beadID's metadata with a JSON object (the epic
	// acceptance waiver and the bead update route).
	SetMetadata(beadID string, metadata json.RawMessage) error
}

var _ BeadWriter = (*doltbeads.Client)(nil)

// BeadReader is the optional tracker read surface of the bead list and show
// routes and of the fix-bead dedup check; *doltbeads.Client implements it. It
// is type-asserted on the BeadWriter (or the Trackers client), so a
// BeadWriter without it keeps working and those routes answer 503.
type BeadReader interface {
	List(filter doltbeads.ListFilter) ([]beads.Record, error)
	Comments(beadID string) ([]doltbeads.Comment, error)
}

var _ BeadReader = (*doltbeads.Client)(nil)

// BeadWriterFunc opens a hub repository's tracker for writes.
type BeadWriterFunc func(repo hubstore.Repo) (BeadWriter, error)

// PullRequests is a repository's forge as the PR routes see it.
type PullRequests interface {
	// ListOpenPRs lists the repository's open pull requests.
	ListOpenPRs(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
	// MergePR merges one pull request, refusing (hubcloseout.ErrMergeBlocked)
	// what the release-train gate in req holds.
	MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error
	// UpdateBranch merges the base branch into pull request number's branch
	// while its head still is expectedHeadSHA.
	UpdateBranch(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error
	// MarkPRReady marks pull request number ready for review while its head
	// still is expectedHeadSHA.
	MarkPRReady(ctx context.Context, repo hubstore.Repo, number int, expectedHeadSHA string) error
}

// OpenPRSummaryLister is an optional PullRequests capability: it lists open
// pull requests from the forge's list endpoint alone, leaving Mergeable,
// MergeStateStatus and ChecksState empty. Callers that only need list-level
// fields (Title, Labels, refs) can use it to avoid per-PR detail requests;
// *hubforge.PullRequestsAdapter implements it.
type OpenPRSummaryLister interface {
	ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
}

// PRFileLister is an optional PullRequests capability: it lists the
// repo-relative paths changed by pull request number so handlePRMerge can
// classify major Renovate updates against changed paths. When absent,
// handlePRMerge fails closed on non-admin major Renovate merges.
// *hubforge.PullRequestsAdapter implements it.
type PRFileLister interface {
	PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error)
}

// MergeBlockerExplainer is an optional PullRequests capability: it names, one
// line each, what the forge reports as unmet for merging pr (ruleset rules,
// missing approvals, required checks), read with the hub's own credential.
// *hubforge.PullRequestsAdapter implements it.
type MergeBlockerExplainer interface {
	MergeBlockers(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) ([]string, error)
}

// mergeBlockerTimeout bounds the forge reads behind a pr-blocked refusal.
const mergeBlockerTimeout = 10 * time.Second

// readinessRefusal completes a CheckMergeReadiness refusal of pr: it adds the
// forge's raw mergeable and mergeable_state to detail and, for pr-blocked,
// what the forge reports as unmet (MergeBlockerExplainer) to both detail
// ("blockers") and the returned reason, so the refusal says what is missing
// instead of only "blocked".
func (s *Server) readinessRefusal(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary, code, reason string, detail map[string]any) string {
	detail["mergeable"] = strings.ToLower(pr.Mergeable)
	detail["mergeableState"] = strings.ToLower(pr.MergeStateStatus)
	if code != "pr-blocked" {
		return reason
	}
	ex, ok := s.opts.PullRequests.(MergeBlockerExplainer)
	if !ok {
		return reason
	}
	ctx, cancel := context.WithTimeout(ctx, mergeBlockerTimeout)
	defer cancel()
	blockers, err := ex.MergeBlockers(ctx, repo, pr)
	if err != nil {
		detail["blockersError"] = err.Error()
	}
	switch {
	case len(blockers) > 0:
		detail["blockers"] = blockers
		return reason + "; GitHub reports: " + strings.Join(blockers, "; ")
	case err != nil:
		return reason + "; the hub could not read what GitHub requires: " + err.Error()
	default:
		detail["blockers"] = []string{}
		return reason + "; every ruleset rule, required review and required check the hub's GitHub credential can read on the base branch is met, " +
			"so GitHub blocks this merge for the hub alone (it evaluates mergeable_state per viewer): " +
			"merge it as a person, or see docs/scheduler-web.md \"Merge refusals\""
	}
}

// defaultReleaseTrainPRTimeout bounds the forge lookup of GET /release-train.
const defaultReleaseTrainPRTimeout = 10 * time.Second

// CloseoutTrigger starts the deterministic archive, conflict-only merge, and
// push pass for one pull request (the server-hosted closeout flow).
type CloseoutTrigger interface {
	TriggerCloseout(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) error
}

// Deployer runs one trusted deploy adapter; *hubdeploy.Executor implements
// it.
type Deployer interface {
	Execute(ctx context.Context, req hubdeploy.Request) (hubdeploy.Result, error)
}

var _ Deployer = (*hubdeploy.Executor)(nil)

// MirrorPullRequests is the production PullRequests: gh runs from the
// repository's bare mirror with the server's forge credentials.
type MirrorPullRequests struct {
	Mirrors *hubcloseout.Mirrors
	// Forge returns the server-held forge client of a repository.
	Forge func(repo hubstore.Repo) (supervisorforge.Client, error)
}

var _ PullRequests = MirrorPullRequests{}

// ListOpenPRs implements PullRequests.
func (m MirrorPullRequests) ListOpenPRs(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	forge, err := m.Forge(repo)
	if err != nil {
		return nil, err
	}
	var prs []supervisorforge.PRSummary
	err = m.Mirrors.With(repo, func(path string, _ process.Runner) error {
		var lerr error
		prs, lerr = forge.ListOpenPRs(ctx, path, nil, nil)
		return lerr
	})
	return prs, err
}

// MergePR implements PullRequests through hubcloseout.Mirrors.MergePR, which
// applies the release-train gate before gh runs.
func (m MirrorPullRequests) MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error {
	forge, err := m.Forge(repo)
	if err != nil {
		return err
	}
	return m.Mirrors.MergePR(ctx, repo, forge, req)
}

// UpdateBranch implements PullRequests; bare-mirror gh mode does not support
// the GitHub REST update-branch endpoint.
func (MirrorPullRequests) UpdateBranch(context.Context, hubstore.Repo, int, string) error {
	return errors.New("update-branch requires the server REST forge client (not supported by mirror pull requests)")
}

// MarkPRReady implements PullRequests; bare-mirror gh mode does not support
// the server GraphQL mark-ready mutation.
func (MirrorPullRequests) MarkPRReady(context.Context, hubstore.Repo, int, string) error {
	return errors.New("mark-ready requires the server REST forge client (not supported by mirror pull requests)")
}

// ---- shared helpers ----

// decodeJSON reads a JSON body of at most 1 MiB into v, refusing unknown
// fields; an empty body leaves v zero. On failure it writes the response.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return false
		}
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return false
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return true
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid JSON body: "+err.Error())
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid JSON body: trailing data after JSON value")
		return false
	}
	return true
}

// actor names the request's principal for set_by / updated_by / decided_by.
func actor(r *http.Request) string {
	p, _ := PrincipalFrom(r.Context())
	return cmp.Or(p.Name, p.Role, "anonymous")
}

func isAdmin(r *http.Request) bool {
	p, ok := PrincipalFrom(r.Context())
	return ok && p.Role == RoleAdmin
}

// auditBestEffort records ev and logs a failure; for refusals and failures,
// whose response is already decided.
func (s *Server) auditBestEffort(r *http.Request, ev AuditEvent) {
	if err := s.audit(r.Context(), ev); err != nil {
		s.log.Warn("action audit failed", "action", ev.Action, "outcome", ev.Outcome, "err", err)
	}
}

// deny audits ev as denied and writes the refusal.
func (s *Server) deny(w http.ResponseWriter, r *http.Request, ev AuditEvent, status int, code, msg string) {
	ensurePRReadyRefusalCode(&ev, code)
	ev.Outcome, ev.Reason = AuditDenied, cmp.Or(ev.Reason, msg)
	s.auditBestEffort(r, ev)
	writeError(w, status, code, msg)
}

// fail audits ev as failed and writes the error.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, ev AuditEvent, status int, code, msg string) {
	ensurePRReadyRefusalCode(&ev, code)
	ev.Outcome, ev.Reason = AuditFailed, cmp.Or(ev.Reason, msg)
	s.auditBestEffort(r, ev)
	writeError(w, status, code, msg)
}

func ensurePRReadyRefusalCode(ev *AuditEvent, code string) {
	if ev.Action != actionPRReady || code == "" {
		return
	}
	m, ok := ev.Detail.(map[string]any)
	if !ok || m == nil {
		m = map[string]any{}
		ev.Detail = m
	}
	if _, exists := m["refusalCode"]; !exists {
		m["refusalCode"] = code
	}
}

// succeed audits ev as ok and writes body. The action already happened, so
// an audit write that fails is reported as a 500 rather than swallowed.
func (s *Server) succeed(w http.ResponseWriter, r *http.Request, ev AuditEvent, status int, body any) {
	ev.Outcome = AuditOK
	if err := s.audit(r.Context(), ev); err != nil {
		s.log.Error("action applied but its audit row was not written", "action", ev.Action, "target", ev.Target, "err", err)
		writeError(w, http.StatusInternalServerError, "audit-failed", "the action was applied but its audit row could not be written: "+err.Error())
		return
	}
	writeJSON(w, status, body)
}

// actionRepo resolves {repoId} and checks the principal's repository scope
// (fail closed; supervisorAdmitted checked it already, this is the handler's
// own guard). On failure it has written the response.
func (s *Server) actionRepo(w http.ResponseWriter, r *http.Request, action string) (hubstore.Store, hubstore.Repo, bool) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return nil, hubstore.Repo{}, false
	}
	p, has := PrincipalFrom(r.Context())
	if !has || !p.AllowsRepo(repo.RepoName) {
		msg := fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID)
		s.deny(w, r, AuditEvent{Repo: repo.HubRepoID, Action: action}, http.StatusForbidden, "forbidden", msg)
		return nil, hubstore.Repo{}, false
	}
	return st, repo, true
}

// beadWriter opens repo's tracker for writes, or returns an error naming why
// it cannot.
func (s *Server) beadWriter(repo hubstore.Repo) (BeadWriter, error) {
	if s.opts.BeadWriters != nil {
		return s.opts.BeadWriters(repo)
	}
	if s.opts.Trackers != nil {
		tr, err := s.opts.Trackers(repo)
		if err != nil {
			return nil, err
		}
		if bw, ok := tr.(BeadWriter); ok {
			return bw, nil
		}
	}
	return nil, errors.New("no tracker write access is configured on this hub")
}

// beadWriterOr503 opens repo's tracker for writes or writes a 503.
func (s *Server) beadWriterOr503(w http.ResponseWriter, repo hubstore.Repo) BeadWriter {
	bw, err := s.beadWriter(repo)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
		return nil
	}
	return bw
}

// trackerStatus maps a tracker write error to an HTTP status and code.
func trackerStatus(err error) (int, string) {
	if errors.Is(err, beads.ErrNotFound) {
		return http.StatusNotFound, "bead-not-found"
	}
	return http.StatusBadGateway, "tracker-error"
}

// releaseTrain returns repo's release-train row; a repo without one is in
// the default patch-only mode.
func releaseTrain(ctx context.Context, st hubstore.Store, hubRepoID string) (hubstore.ReleaseTrain, error) {
	rt, err := st.GetReleaseTrain(ctx, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.ReleaseTrain{HubRepoID: hubRepoID, Mode: hubstore.ModePatchOnly}, nil
	}
	return rt, err
}

func (s *Server) depMatcher() releasetrain.DepMatcher {
	if s.opts.Dependencies != nil {
		return *s.opts.Dependencies
	}
	return releasetrain.DefaultDepMatcher()
}

func syncStatesByPR(ctx context.Context, st hubstore.Store, hubRepoID string) (map[int]hubstore.PRSyncState, error) {
	rows, err := st.ListPRSyncStates(ctx, hubRepoID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make(map[int]hubstore.PRSyncState, len(rows))
	for _, r := range rows {
		out[r.PRNumber] = r
	}
	return out, nil
}

func (s *Server) publish(kind ChangeKind, hubRepoID string) { s.reg.PublishHubChange(kind, hubRepoID) }

// ---- governance: budgets, guardrails, fix-bead dedup ----

// BudgetWindow is the rolling window of the supervisor action budgets.
const BudgetWindow = 24 * time.Hour

// Budgets are the rolling 24h caps on governed supervisor actions
// (hub_supervisor_budgets), counted per target within a scope: a hub
// repository, or "client:<id>" for a standalone client. A zero cap refuses
// the action outright; only an admin's override passes a spent cap.
type Budgets struct {
	MaxFixBeadsPer24h       int
	MaxClearExhaustedPer24h int
	MaxKillPanePer24h       int
	MaxLeaseAbortPer24h     int
}

// DefaultBudgets are the built-in caps: three fix beads per fixed bead (or
// per repository), one clear-exhausted and one kill-pane per run, and one
// lease abort per bead.
func DefaultBudgets() Budgets {
	return Budgets{MaxFixBeadsPer24h: 3, MaxClearExhaustedPer24h: 1, MaxKillPanePer24h: 1, MaxLeaseAbortPer24h: 1}
}

// Limit is the cap of a hubstore.BudgetAction*; an unknown action is 0.
func (b Budgets) Limit(action string) int {
	switch action {
	case hubstore.BudgetActionFixBead:
		return b.MaxFixBeadsPer24h
	case hubstore.BudgetActionClearExhausted:
		return b.MaxClearExhaustedPer24h
	case hubstore.BudgetActionKillPane:
		return b.MaxKillPanePer24h
	case hubstore.BudgetActionLeaseAbort:
		return b.MaxLeaseAbortPer24h
	}
	return 0
}

// BudgetScope is the hub_supervisor_budgets scope of an action on a client:
// the hub repository it is dispatched for (hubRepoID, which the row also
// references), or "client:<clientID>" with no repository for a standalone
// client.
func BudgetScope(hubRepoID, clientID string) (scopeKey, repoID string) {
	if hubRepoID != "" {
		return hubRepoID, hubRepoID
	}
	return "client:" + clientID, ""
}

func (s *Server) budgets() Budgets {
	if s.opts.Budgets != nil {
		return *s.opts.Budgets
	}
	return DefaultBudgets()
}

// enforceBudget refuses an override from a non-admin (403) and, without an
// override, an action whose rolling 24h budget for target is spent (409
// budget-exceeded); both are audited as denied. It reports whether the action
// may proceed, having written the response when it may not.
func (s *Server) enforceBudget(w http.ResponseWriter, r *http.Request, st hubstore.Store, ev AuditEvent, scope, action, target string, override bool) bool {
	if override && !isAdmin(r) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may override the supervisor action budget")
		return false
	}
	if override {
		return true
	}
	limit := s.budgets().Limit(action)
	used, err := st.CountSupervisorBudgetSince(r.Context(), scope, action, target, s.auth.now().Add(-BudgetWindow))
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", "read the supervisor budget: "+err.Error())
		return false
	}
	if used < limit {
		return true
	}
	msg := fmt.Sprintf("the %s budget for %s is spent (%d of %d in the last 24h); an admin may override", action, target, used, limit)
	detail := map[string]any{"budgetAction": action, "budgetTarget": target, "used": used, "limit": limit}
	if prev, ok := ev.Detail.(map[string]any); ok {
		for k, v := range prev {
			if _, exists := detail[k]; !exists {
				detail[k] = v
			}
		}
	}
	ev.Detail, ev.Outcome, ev.Reason = detail, AuditDenied, msg
	s.auditBestEffort(r, ev)
	writeJSON(w, http.StatusConflict, budgetExceededResponse{
		Error: "budget-exceeded", Message: msg, Action: action, Target: target, Used: used, Limit: limit,
		WindowHours: int(BudgetWindow / time.Hour),
	})
	return false
}

type budgetExceededResponse struct {
	Error       string `json:"error"`
	Message     string `json:"message"`
	Action      string `json:"action"`
	Target      string `json:"target"`
	Used        int    `json:"used"`
	Limit       int    `json:"limit"`
	WindowHours int    `json:"windowHours"`
}

// recordBudget spends one unit of a budget for the request's principal. The
// action already happened, so a failed write is logged, not reported.
func (s *Server) recordBudget(r *http.Request, st hubstore.Store, e hubstore.BudgetEntry) {
	p, _ := PrincipalFrom(r.Context())
	e.ActorRole, e.ActorName, e.CreatedAt = p.Role, actor(r), s.auth.now()
	if _, err := st.RecordSupervisorBudget(r.Context(), e); err != nil {
		s.log.Warn("supervisor budget entry not recorded", "action", e.Action, "target", e.TargetKey, "err", err)
	}
}

// guardrailViolation names why a bead carrying labels may not be drained for
// unattended work in repo (needs-spec, needs-human, or a never_unattended
// token from neverUnattendedTokens, matched through selection.LabelTokens),
// or "".
func (s *Server) guardrailViolation(repo hubstore.Repo, labels []string) string {
	return supervisorflows.UnattendedLabelGuardrail(labels, s.neverUnattendedTokens(repo))
}

// neverUnattendedTokens returns every never_unattended token that applies to
// repo: the server's [guardrails], the repository's guardrails
// (GuardrailsForRepo) and Options.NeverUnattended. Drain admission, dispatch
// and the blanket deploy guardrail read this one set.
func (s *Server) neverUnattendedTokens(repo hubstore.Repo) []string {
	never := slices.Clone(s.opts.Guardrails.NeverUnattended)
	if s.opts.GuardrailsForRepo != nil {
		never = append(never, s.opts.GuardrailsForRepo(repo).NeverUnattended...)
	}
	if s.opts.NeverUnattended != nil {
		never = append(never, s.opts.NeverUnattended(repo)...)
	}
	return never
}

// beadReader returns repo's optional tracker read surface, or nil.
func (s *Server) beadReader(repo hubstore.Repo) BeadReader {
	if bw, err := s.beadWriter(repo); err == nil {
		if br, ok := bw.(BeadReader); ok {
			return br
		}
	}
	if s.opts.Trackers != nil {
		if tr, err := s.opts.Trackers(repo); err == nil {
			if br, ok := tr.(BeadReader); ok {
				return br
			}
		}
	}
	return nil
}

// ---- views ----

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

type beadView struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Status    string   `json:"status"`
	IssueType string   `json:"issueType"`
	Priority  *int     `json:"priority"`
	Labels    []string `json:"labels"`
	Parent    string   `json:"parent,omitempty"`
}

func newBeadView(rec beads.Record) beadView {
	return beadView{
		ID: rec.ID, Title: rec.Title, Status: rec.Status, IssueType: rec.IssueType,
		Priority: rec.Priority, Labels: orEmpty(rec.Labels), Parent: rec.Parent,
	}
}

type drainView struct {
	HubRepoID   string `json:"hubRepoId"`
	BeadID      string `json:"beadId"`
	Kind        string `json:"kind"`
	Rank        int    `json:"rank"`
	MaxPriority *int   `json:"maxPriority,omitempty"`
	Note        string `json:"note"`
	SetBy       string `json:"setBy"`
	SetAt       string `json:"setAt"`
}

type releaseTrainView struct {
	HubRepoID                 string   `json:"hubRepoId"`
	Mode                      string   `json:"mode"`
	LastMajorTag              string   `json:"lastMajorTag"`
	DeployHold                bool     `json:"deployHold"`
	ReleaseHold               bool     `json:"releaseHold"`
	HoldReason                string   `json:"holdReason"`
	RenovateRolloutHold       *bool    `json:"renovateRolloutHold,omitempty"`
	RenovateRolloutHoldReason string   `json:"renovateRolloutHoldReason,omitempty"`
	PromptApprovalID          string   `json:"promptApprovalId"`
	UpdatedBy                 string   `json:"updatedBy"`
	UpdatedAt                 string   `json:"updatedAt"`
	ForgeConfigured           bool     `json:"forgeConfigured"`
	HeldPRs                   []prView `json:"heldPrs,omitempty"`
	DependencyPRs             []prView `json:"dependencyPrs,omitempty"`
	// PRsError reports why open pull requests could not be listed.
	PRsError string `json:"prsError,omitempty"`
}

func (s *Server) newReleaseTrainView(rt hubstore.ReleaseTrain) releaseTrainView {
	return releaseTrainView{
		HubRepoID: rt.HubRepoID, Mode: rt.Mode, LastMajorTag: rt.LastMajorTag, DeployHold: rt.DeployHold,
		ReleaseHold: rt.ReleaseHold, HoldReason: rt.HoldReason, PromptApprovalID: rt.PromptApprovalID,
		UpdatedBy: rt.UpdatedBy, UpdatedAt: formatTime(rt.UpdatedAt),
		ForgeConfigured: s.opts.PullRequests != nil,
	}
}

type prView struct {
	Number           int      `json:"number"`
	Title            string   `json:"title"`
	HeadRef          string   `json:"headRef"`
	BaseRef          string   `json:"baseRef"`
	HeadSHA          string   `json:"headSha"`
	BaseSHA          string   `json:"baseSha,omitempty"`
	Author           string   `json:"author"`
	Labels           []string `json:"labels"`
	Draft            bool     `json:"draft"`
	URL              string   `json:"url"`
	Mergeable        string   `json:"mergeable"`
	MergeStateStatus string   `json:"mergeStateStatus"`
	ChecksState      string   `json:"checksState"`
	// Classification is the release-train class: patch-safe, capability,
	// release-patch, release-minor, release-major or unknown.
	Classification string `json:"classification"`
	// MergeAllowed is whether the release train lets it merge now;
	// BlockedReason is the gate's stable code when it does not.
	MergeAllowed   bool   `json:"mergeAllowed"`
	BlockedReason  string `json:"blockedReason,omitempty"`
	ReadyToMerge   bool   `json:"readyToMerge"`
	NotReadyReason string `json:"notReadyReason,omitempty"`
	IsDependency   bool   `json:"isDependency"`
	DepBumpKind    string `json:"depBumpKind,omitempty"`
	SyncStatus     string `json:"syncStatus,omitempty"`
	SyncError      string `json:"syncError,omitempty"`
	LastSyncedAt   string `json:"lastSyncedAt,omitempty"`
}

func newPRView(pr supervisorforge.PRSummary, rt hubstore.ReleaseTrain, deps releasetrain.DepMatcher, syncState *hubstore.PRSyncState) prView {
	class := releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels})
	ok, reason := releasetrain.AllowsMerge(releasetrain.Mode(rt.Mode), rt.ReleaseHold, class)
	ready, _, notReadyReason := releasetrain.CheckMergeReadiness(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus)
	isDep := deps.Matches(pr.Author, pr.Labels)
	var bumpKind string
	if isDep {
		bumpKind = string(releasetrain.ClassifyDependencyBump(pr.Title, pr.Body, pr.Labels))
	}
	v := prView{
		Number: pr.Number, Title: pr.Title, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
		Author: pr.Author, Labels: orEmpty(pr.Labels), Draft: pr.Draft, URL: pr.URL,
		Mergeable: pr.Mergeable, MergeStateStatus: pr.MergeStateStatus, ChecksState: pr.ChecksState,
		Classification: class.String(), MergeAllowed: ok, BlockedReason: reason,
		ReadyToMerge: ready, NotReadyReason: notReadyReason,
		IsDependency: isDep, DepBumpKind: bumpKind,
	}
	if syncState != nil {
		v.SyncStatus = syncState.Status
		v.SyncError = syncState.ErrorMessage
		if syncState.LastSyncedAt != nil {
			v.LastSyncedAt = formatTime(*syncState.LastSyncedAt)
		}
	}
	return v
}

type approvalView struct {
	ApprovalID   string          `json:"approvalId"`
	HubRepoID    string          `json:"hubRepoId"`
	Kind         string          `json:"kind"`
	TargetRef    string          `json:"targetRef"`
	Summary      string          `json:"summary"`
	Details      json.RawMessage `json:"details"`
	Status       string          `json:"status"`
	DecidedBy    string          `json:"decidedBy"`
	DecisionNote string          `json:"decisionNote"`
	CreatedAt    string          `json:"createdAt"`
	ResolvedAt   string          `json:"resolvedAt,omitempty"`
	Warnings     []string        `json:"warnings,omitempty"`
	Queued       bool            `json:"queued,omitempty"`
	QueuedReason string          `json:"queuedReason,omitempty"`
}

func rawJSON(s string) json.RawMessage {
	if s == "" || !json.Valid([]byte(s)) {
		return json.RawMessage("{}")
	}
	return json.RawMessage(s)
}

func newApprovalView(a hubstore.Approval) approvalView {
	v := approvalView{
		ApprovalID: a.ApprovalID, HubRepoID: a.HubRepoID, Kind: a.Kind, TargetRef: a.TargetRef, Summary: a.Summary,
		Details: rawJSON(a.DetailsJSON), Status: a.Status, DecidedBy: a.DecidedBy, DecisionNote: a.DecisionNote,
		CreatedAt: formatTime(a.CreatedAt),
	}
	if a.ResolvedAt != nil {
		v.ResolvedAt = formatTime(*a.ResolvedAt)
	}
	return v
}

type auditView struct {
	AuditID      string          `json:"auditId"`
	At           string          `json:"at"`
	ActorRole    string          `json:"actorRole"`
	ActorName    string          `json:"actorName"`
	ActorTokenID string          `json:"actorTokenId"`
	ActorSubject string          `json:"actorSubject,omitempty"`
	HubRepoID    string          `json:"hubRepoId"`
	Action       string          `json:"action"`
	Target       string          `json:"target"`
	Outcome      string          `json:"outcome"`
	Reason       string          `json:"reason"`
	Detail       json.RawMessage `json:"detail"`
}

// ---- beads ----

// hostPattern and tagPattern bound the host:<h> and worker-tag:<t> label
// values a create request may target.
var (
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	tagPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

type beadCreateRequest struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	IssueType   string   `json:"issueType"`
	Priority    *int     `json:"priority"`
	Labels      []string `json:"labels"`
	// Parent is an existing bead the new one is a child of.
	Parent string `json:"parent"`
	// BlockedBy are existing beads that block the new one.
	BlockedBy []string `json:"blockedBy"`
	// CausedBy are existing beads or epics that caused the new one: a
	// non-blocking caused-by edge.
	CausedBy []string `json:"causedBy"`
	// Metadata, when set, is a JSON object stored on the new bead (for
	// example metadata.defect_origin).
	Metadata json.RawMessage `json:"metadata"`
	// TargetHost pins the bead to the worker host of that name (host:<h>).
	TargetHost string `json:"targetHost"`
	// TargetTags require workers carrying each tag (worker-tag:<t>).
	TargetTags []string `json:"targetTags"`
	// Drain admits the new bead as the repository's last shared drain and
	// wakes the dispatcher.
	Drain     bool   `json:"drain"`
	DrainNote string `json:"drainNote"`
	// DedupKey stamps the label dedup:<key>; an unfinished bead already
	// carrying it (or a live fix-bead budget entry naming it) refuses the
	// create 409 duplicate-fix-bead.
	DedupKey string `json:"dedupKey"`
	// FixesBead names the bead this one fixes; with DedupKey it spends the
	// fix_bead budget of that bead (or of the repository).
	FixesBead string `json:"fixesBead"`
	// Override lets an admin pass a spent fix_bead budget.
	Override bool `json:"override"`
}

type beadCreateResponse struct {
	Bead     beadView   `json:"bead"`
	Drain    *drainView `json:"drain"`
	Warnings []string   `json:"warnings,omitempty"`
}

// dedupLabelPrefix marks a fix bead's dedup key.
const dedupLabelPrefix = "dedup:"

// enforceRenovateFixGateLabels keeps hand-filed renovate-fix beads
// non-merging: it refuses any case/space variant of gate:merged-pr and adds
// gate:ready-pr automatically whenever no canonical gate:<token> label is
// supplied.
func enforceRenovateFixGateLabels(labels []string) ([]string, error) {
	var hasRenovateFix, hasGate, hasMergedPR bool
	for _, l := range labels {
		norm := strings.ToLower(strings.TrimSpace(l))
		if norm == supervisorflows.RenovateFixLabel {
			hasRenovateFix = true
			continue
		}
		if token, ok := strings.CutPrefix(norm, "gate:"); ok && strings.TrimSpace(token) == "merged-pr" {
			hasMergedPR = true
		}
		if _, ok := lifecycleconfig.GateLabel(l); ok {
			hasGate = true
		}
	}
	if !hasRenovateFix {
		return labels, nil
	}
	if hasMergedPR {
		return nil, errors.New("renovate-fix beads cannot carry gate:merged-pr; they end at green checks (gate:ready-pr)")
	}
	if !hasGate {
		labels = append(labels, defects.LabelGateReadyPR)
	}
	return labels, nil
}

// maxDedupKeyBytes bounds a dedupKey.
const maxDedupKeyBytes = 200

// duplicateFixBead returns the unfinished bead already filed under
// dedupKey in repo: one carrying the dedup:<key> label, else the linked bead
// of a live fix_bead budget entry that is not closed.
func (s *Server) duplicateFixBead(r *http.Request, st hubstore.Store, repo hubstore.Repo, bw BeadWriter, dedupKey string) (string, error) {
	if br := s.beadReader(repo); br != nil {
		open, err := br.List(doltbeads.ListFilter{Label: dedupLabelPrefix + dedupKey, Limit: 1})
		if err != nil {
			return "", err
		}
		if len(open) > 0 {
			return open[0].ID, nil
		}
	}
	e, err := st.FindActiveBudgetByDedup(r.Context(), repo.HubRepoID, dedupKey, s.auth.now().Add(-BudgetWindow))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case e.LinkedBeadID == "":
		return "", nil
	}
	rec, err := bw.Show(e.LinkedBeadID)
	switch {
	case errors.Is(err, beads.ErrNotFound):
		return "", nil
	case err != nil:
		return "", err
	case strings.EqualFold(rec.Status, "closed"):
		return "", nil
	}
	return e.LinkedBeadID, nil
}

// handleBeadCreate serves POST /api/v1/repos/{repoId}/beads: one Dolt
// transaction creates the bead with its labels, host:/worker-tag: targeting
// and parent/blocker edges; with drain it is then admitted as a shared drain
// and the dispatcher is woken. A drained bead carrying needs-spec,
// needs-human or a never_unattended label is refused 409 guardrail-blocked;
// a dedupKey already filed is refused 409 duplicate-fix-bead; a fix bead
// (dedupKey or fixesBead) spends the rolling 24h fix_bead budget.
func (s *Server) handleBeadCreate(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionBeadCreate)
	if !ok {
		return
	}
	var body beadCreateRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Title = strings.TrimSpace(body.Title)
	body.TargetHost = strings.TrimSpace(body.TargetHost)
	body.DedupKey = strings.TrimSpace(body.DedupKey)
	body.FixesBead = strings.TrimSpace(body.FixesBead)
	switch {
	case body.Title == "":
		writeError(w, http.StatusBadRequest, "bad-request", "title is required")
		return
	case len(body.Title) > maxTitleBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("title over %d bytes", maxTitleBytes))
		return
	case body.Priority != nil && (*body.Priority < 0 || *body.Priority > maxMaxPriority):
		writeError(w, http.StatusBadRequest, "bad-request", "priority must be 0..4")
		return
	case body.TargetHost != "" && !hostPattern.MatchString(body.TargetHost):
		writeError(w, http.StatusBadRequest, "bad-request", "targetHost is not a valid host name")
		return
	case len(body.DrainNote) > maxActionReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("drainNote over %d bytes", maxActionReasonBytes))
		return
	case len(body.DedupKey) > maxDedupKeyBytes || strings.ContainsAny(body.DedupKey, "\n\r\x00 \t"):
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("dedupKey must be a single token of at most %d bytes", maxDedupKeyBytes))
		return
	case body.FixesBead != "" && !beads.ValidID(body.FixesBead):
		writeError(w, http.StatusBadRequest, "bad-request", "fixesBead is not a valid bead id")
		return
	}
	if err := checkBeadLinks(body.CausedBy, body.Metadata); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	if err := checkNewBeadMetadata(body.Metadata); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	labels := slices.Clone(body.Labels)
	for _, l := range labels {
		if strings.TrimSpace(l) == "" || strings.ContainsAny(l, "\n\r\x00") {
			writeError(w, http.StatusBadRequest, "bad-request", "labels must be non-blank single-line strings")
			return
		}
	}
	if body.TargetHost != "" {
		labels = append(labels, hubdispatch.LabelHost+body.TargetHost)
	}
	for _, tag := range body.TargetTags {
		if !tagPattern.MatchString(tag) {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("target tag %q is not valid", tag))
			return
		}
		labels = append(labels, hubdispatch.LabelWorkerTag+tag)
	}
	if body.DedupKey != "" && !slices.Contains(labels, dedupLabelPrefix+body.DedupKey) {
		labels = append(labels, dedupLabelPrefix+body.DedupKey)
	}
	var errRenovateGate error
	labels, errRenovateGate = enforceRenovateFixGateLabels(labels)
	if errRenovateGate != nil {
		writeError(w, http.StatusBadRequest, "bad-request", errRenovateGate.Error())
		return
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	action := actionBeadCreate
	if body.Drain {
		action = actionBeadCreateDrain
	}
	title, description := redact.Secrets(body.Title), redact.Secrets(body.Description)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: action, Detail: map[string]any{
		"title": title, "targetHost": body.TargetHost, "targetTags": body.TargetTags, "drain": body.Drain,
		"dedupKey": body.DedupKey, "fixesBead": body.FixesBead, "override": body.Override,
	}}
	var own ownerCheckResult
	if body.FixesBead != "" {
		var ok bool
		own, ok = s.checkReleaseOwner(w, r, st, repo, &ev, func(owner hubstore.ReleaseOwner) (bool, error) {
			return ownerCoversFixesBead(owner, bw, body.FixesBead)
		})
		if !ok {
			return
		}
	}
	if body.Drain {
		if why := s.guardrailViolation(repo, labels); why != "" {
			s.deny(w, r, ev, http.StatusConflict, "guardrail-blocked", "an auto-drained bead "+why)
			return
		}
	}
	fixBead := body.DedupKey != "" || body.FixesBead != ""
	budgetTarget := cmp.Or(body.FixesBead, "repo")
	if body.DedupKey != "" {
		existing, err := s.duplicateFixBead(r, st, repo, bw, body.DedupKey)
		if err != nil {
			s.fail(w, r, ev, http.StatusBadGateway, "tracker-error", "dedup check: "+err.Error())
			return
		}
		if existing != "" {
			msg := fmt.Sprintf("open bead %s already carries dedup key %q", existing, body.DedupKey)
			ev.Target, ev.Outcome, ev.Reason = existing, AuditDenied, msg
			s.auditBestEffort(r, ev)
			writeJSON(w, http.StatusConflict, struct {
				Error          string `json:"error"`
				Message        string `json:"message"`
				ExistingBeadID string `json:"existingBeadId"`
			}{"duplicate-fix-bead", msg, existing})
			return
		}
	}
	if fixBead && !s.enforceBudget(w, r, st, ev, repo.HubRepoID, hubstore.BudgetActionFixBead, budgetTarget, body.Override) {
		return
	}
	if body.Override && !fixBead && !isAdmin(r) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may override the supervisor action budget")
		return
	}
	rec, err := bw.Create(doltbeads.CreateBeadRequest{
		Title: title, Description: description, IssueType: body.IssueType, Priority: body.Priority,
		Labels: labels, Parent: strings.TrimSpace(body.Parent), Blockers: body.BlockedBy,
		CausedBy: body.CausedBy, Metadata: body.Metadata,
	})
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, "create bead: "+err.Error())
		return
	}
	ev.Target = rec.ID
	if fixBead {
		s.recordBudget(r, st, hubstore.BudgetEntry{
			ScopeKey: repo.HubRepoID, HubRepoID: repo.HubRepoID, Action: hubstore.BudgetActionFixBead, TargetKey: budgetTarget,
			DedupKey: body.DedupKey, LinkedBeadID: rec.ID, FixesBeadID: body.FixesBead,
		})
	}
	out := beadCreateResponse{Bead: newBeadView(rec), Warnings: own.warnings}
	if body.Drain {
		existing, err := st.ListDrains(r.Context(), repo.HubRepoID)
		if err != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", fmt.Sprintf("bead %s was created but not drained: %v", rec.ID, err))
			return
		}
		kind := string(drains.KindBead)
		if strings.EqualFold(rec.IssueType, "epic") {
			kind = string(drains.KindEpic)
		}
		d := hubstore.Drain{
			HubRepoID: repo.HubRepoID, BeadID: rec.ID, Kind: kind, Rank: hubstore.NextDrainRank(existing),
			Note: redact.Secrets(strings.TrimSpace(body.DrainNote)), SetBy: actor(r), SetAt: s.auth.now(),
		}
		if err := st.PutDrain(r.Context(), d); err != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", fmt.Sprintf("bead %s was created but not drained: %v", rec.ID, err))
			return
		}
		s.wakeDispatch()
		out.Drain = &drainView{
			HubRepoID: d.HubRepoID, BeadID: d.BeadID, Kind: d.Kind, Rank: d.Rank, Note: d.Note, SetBy: d.SetBy,
			SetAt: formatTime(d.SetAt),
		}
	}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.succeed(w, r, ev, http.StatusCreated, out)
}

// maxBeadMetadataBytes bounds a bead's metadata document.
const maxBeadMetadataBytes = 16 * 1024

// checkBeadLinks validates the caused-by targets and metadata of a bead
// request: each target must be a bead id and the metadata one JSON object.
func checkBeadLinks(causedBy []string, metadata json.RawMessage) error {
	for _, id := range causedBy {
		if !beads.ValidID(id) {
			return fmt.Errorf("causedBy %q is not a bead id", id)
		}
	}
	if len(bytes.TrimSpace(metadata)) == 0 {
		return nil
	}
	var obj map[string]json.RawMessage
	switch {
	case len(metadata) > maxBeadMetadataBytes:
		return fmt.Errorf("metadata over %d bytes", maxBeadMetadataBytes)
	case json.Unmarshal(metadata, &obj) != nil || obj == nil:
		return errors.New("metadata must be a JSON object")
	}
	return nil
}

// openspecChangeKey is the epic metadata key that puts an epic under the
// acceptance gate.
const openspecChangeKey = "openspec_change"

// checkNewBeadMetadata refuses gate records in a new bead's metadata: only the
// acceptance gate and the deploy approval write them.
func checkNewBeadMetadata(metadata json.RawMessage) error {
	if len(bytes.TrimSpace(metadata)) == 0 {
		return nil
	}
	_, err := protectBeadMetadata(nil, metadata)
	return err
}

// protectBeadMetadata returns the document to store when requested replaces
// existing. A gate record (the acceptance verdict, the deploy approval) and an
// epic's OpenSpec change can be neither set, altered nor dropped this way,
// or a supervisor token could pass or switch off a gate that needs a human:
// an omitted key keeps its stored value and a differing one is an error. An
// OpenSpec change may be added where there is none, which only adds the gate.
func protectBeadMetadata(existing, requested json.RawMessage) (json.RawMessage, error) {
	have, want := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &have); err != nil {
			return nil, errors.New("the bead's stored metadata is not a JSON object")
		}
	}
	if err := json.Unmarshal(requested, &want); err != nil || want == nil {
		return nil, errors.New("metadata must be a JSON object")
	}
	for _, key := range []string{acceptance.MetadataKey, supervisorflows.DeployAttestationMetadataKey, openspecChangeKey} {
		stored, isStored := have[key]
		value, isRequested := want[key]
		switch {
		case !isRequested && isStored:
			want[key] = stored
		case isRequested && !isStored && key != openspecChangeKey,
			isRequested && isStored && !equalJSON(stored, value):
			return nil, fmt.Errorf("metadata key %q is owned by a gate and cannot be changed here", key)
		}
	}
	return json.Marshal(want)
}

// equalJSON reports whether a and b are the same JSON value.
func equalJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// readRepo resolves {repoId} for a read route and checks the principal's
// repository scope (fail closed, unaudited: nothing is acted on).
func (s *Server) readRepo(w http.ResponseWriter, r *http.Request) (hubstore.Repo, bool) {
	_, repo, ok := s.repoOr404(w, r)
	if !ok {
		return hubstore.Repo{}, false
	}
	if !allowsRepo(r, repo.RepoName) {
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID))
		return hubstore.Repo{}, false
	}
	return repo, true
}

// beadReaderOr503 returns repo's BeadReader or writes a 503.
func (s *Server) beadReaderOr503(w http.ResponseWriter, repo hubstore.Repo) BeadReader {
	br := s.beadReader(repo)
	if br == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no tracker read access is configured on this hub")
	}
	return br
}

// Bounds of GET /api/v1/repos/{repoId}/beads?limit=.
const (
	maxBeadListLimit = 500
)

type beadListResponse struct {
	HubRepoID string     `json:"hubRepoId"`
	Beads     []beadView `json:"beads"`
}

// scrubbedBeadView is newBeadView with the title secret-scrubbed.
func scrubbedBeadView(rec beads.Record) beadView {
	v := newBeadView(rec)
	v.Title = redact.Secrets(v.Title)
	return v
}

// handleBeadList serves GET /api/v1/repos/{repoId}/beads?status=&label=&type=
// &parent=&q=&limit=: the repository's non-ephemeral beads (unfinished by
// default; status is a comma list or "all"), at most limit (1..500, default
// 100), with secret-scrubbed titles.
func (s *Server) handleBeadList(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.readRepo(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := doltbeads.ListFilter{Label: q.Get("label"), IssueType: q.Get("type"), Parent: q.Get("parent"), Query: q.Get("q")}
	for _, v := range q["status"] {
		for _, st := range strings.Split(v, ",") {
			if st = strings.TrimSpace(st); st != "" {
				f.Statuses = append(f.Statuses, st)
			}
		}
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxBeadListLimit {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be 1..%d", maxBeadListLimit))
			return
		}
		f.Limit = n
	}
	br := s.beadReaderOr503(w, repo)
	if br == nil {
		return
	}
	recs, err := br.List(f)
	if err != nil {
		writeError(w, http.StatusBadGateway, "tracker-error", err.Error())
		return
	}
	out := beadListResponse{HubRepoID: repo.HubRepoID, Beads: make([]beadView, 0, len(recs))}
	for _, rec := range recs {
		out.Beads = append(out.Beads, scrubbedBeadView(rec))
	}
	writeJSON(w, http.StatusOK, out)
}

type beadDepView struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Status string `json:"status,omitempty"`
}

type beadCommentView struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	CreatedAt string `json:"createdAt"`
}

type beadShowResponse struct {
	beadView
	Description  string            `json:"description"`
	Notes        string            `json:"notes"`
	ExternalRef  string            `json:"externalRef,omitempty"`
	CreatedAt    string            `json:"createdAt,omitempty"`
	ClosedAt     string            `json:"closedAt,omitempty"`
	Dependencies []beadDepView     `json:"dependencies"`
	Metadata     json.RawMessage   `json:"metadata"`
	Comments     []beadCommentView `json:"comments"`
}

// scrubbedJSON is raw with every string value secret-scrubbed, so valid JSON
// stays valid; invalid JSON is scrubbed as text and carried as a JSON string.
// Absent metadata is null.
func scrubbedJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	if out, ok := redact.JSON(raw); ok {
		return out
	}
	b, _ := json.Marshal(redact.Secrets(string(raw)))
	return b
}

// handleBeadShow serves GET /api/v1/repos/{repoId}/beads/{beadId}: the
// record with its dependencies, metadata and comments in (created_at, id)
// order, every free-text field secret-scrubbed.
func (s *Server) handleBeadShow(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.readRepo(w, r)
	if !ok {
		return
	}
	br := s.beadReaderOr503(w, repo)
	if br == nil {
		return
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	id := r.PathValue("beadId")
	rec, err := bw.Show(id)
	if err != nil {
		trackerFailure(w, id, err)
		return
	}
	comments, err := br.Comments(rec.ID)
	if err != nil {
		trackerFailure(w, id, err)
		return
	}
	out := beadShowResponse{
		beadView: scrubbedBeadView(rec), Description: redact.Secrets(rec.Description), Notes: redact.Secrets(rec.Notes),
		ExternalRef: rec.ExternalRef, CreatedAt: rec.CreatedAt, ClosedAt: rec.ClosedAt,
		Dependencies: make([]beadDepView, 0, len(rec.Dependencies)), Metadata: scrubbedJSON(rec.Metadata),
		Comments: make([]beadCommentView, 0, len(comments)),
	}
	for _, d := range rec.Dependencies {
		out.Dependencies = append(out.Dependencies, beadDepView{
			ID: cmp.Or(d.ID, d.DependsOnID), Type: cmp.Or(d.DependencyType, d.Type), Status: d.Status,
		})
	}
	for _, c := range comments {
		out.Comments = append(out.Comments, beadCommentView{
			ID: c.ID, Author: redact.Secrets(c.Author), Text: redact.Secrets(c.Text), CreatedAt: c.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type depEdit struct {
	// DependsOn is the bead the edited bead depends on.
	DependsOn string `json:"dependsOn"`
	// Type is "blocks" (DependsOn blocks it), "parent-child" (DependsOn is
	// its parent) or "caused-by" (DependsOn caused it; never blocks).
	Type string `json:"type"`
}

// updateStep is one tracker edit of a bead update, named for the audit row.
// guardrailLabelRemoval returns the first of remove that is a guardrail
// label (needs-spec, needs-human, or a server or repository
// never_unattended token, in any form the label guardrail matches), a
// deploy label (any form selection.IsDeployBead matches) or a
// security-secret-leak label (carriesLeakLabel) with why, when the
// caller is not a person (RoleAdmin), or "". A guardrail label holds a bead
// back from unattended work and from a blanket deploy grant, so only the
// governed unblock route (with its approval) or a person removes it. The
// deploy and security-secret-leak labels gate that unblock route: removing
// one would let a supervisor unblock the bead ungated and then add it back.
func (s *Server) guardrailLabelRemoval(r *http.Request, repo hubstore.Repo, remove []string) (label, why string) {
	if p, ok := PrincipalFrom(r.Context()); ok && p.Role == RoleAdmin {
		return "", ""
	}
	for _, l := range remove {
		if why := s.beadLabelGuardrail(repo, beads.Record{Labels: []string{l}}); why != "" {
			return l, why
		}
		if selection.IsDeployBead(selection.ParseBead(beads.Record{Labels: []string{l}})) {
			return l, "marks a deploy bead, which the unblock route gates on a person's approval"
		}
		if carriesLeakLabel([]string{l}) {
			return l, "marks a leaked credential, which the unblock route gates on a person's approval"
		}
	}
	return "", ""
}

// carriesLeakLabel reports whether labels mark a bead that contains a leaked
// credential (security-secret-leak, matched as the guardrail labels are).
func carriesLeakLabel(labels []string) bool {
	return supervisorflows.NeverUnattendedLabelToken(labels, []string{supervisorflows.SecuritySecretLeakLabel}) != ""
}

type updateStep struct {
	name string
	fn   func() error
}

type beadUpdateRequest struct {
	AddLabels    []string `json:"addLabels"`
	RemoveLabels []string `json:"removeLabels"`
	Note         string   `json:"note"`
	// Block, when set, blocks the bead with this reason.
	Block *string `json:"block"`
	// Release, when set, returns the bead to open with this reason.
	Release *string   `json:"release"`
	Deps    []depEdit `json:"deps"`
	// CausedBy adds a non-blocking caused-by edge to each bead or epic.
	CausedBy []string `json:"causedBy"`
	// Metadata, when set, replaces the bead's metadata with a JSON object,
	// except for the keys protectBeadMetadata keeps.
	Metadata json.RawMessage `json:"metadata"`
}

// handleBeadUpdate serves PATCH /api/v1/repos/{repoId}/beads/{beadId}. The
// edits apply in order (deps, labels, note, block/release); the first failure
// stops the rest and is reported with what was already applied.
func (s *Server) handleBeadUpdate(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionBeadUpdate)
	if !ok {
		return
	}
	var body beadUpdateRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	id := r.PathValue("beadId")
	switch {
	case len(body.AddLabels)+len(body.RemoveLabels)+len(body.Deps)+len(body.CausedBy) == 0 && len(bytes.TrimSpace(body.Metadata)) == 0 &&
		body.Note == "" && body.Block == nil && body.Release == nil:
		writeError(w, http.StatusBadRequest, "bad-request", "nothing to update")
		return
	case body.Block != nil && body.Release != nil:
		writeError(w, http.StatusBadRequest, "bad-request", "block and release are exclusive")
		return
	case len(body.Note) > maxNoteBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxNoteBytes))
		return
	}
	if err := checkBeadLinks(body.CausedBy, body.Metadata); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	for _, l := range append(slices.Clone(body.AddLabels), body.RemoveLabels...) {
		if strings.TrimSpace(l) == "" || strings.ContainsAny(l, "\n\r\x00") {
			writeError(w, http.StatusBadRequest, "bad-request", "labels must be non-blank single-line strings")
			return
		}
	}
	if label, why := s.guardrailLabelRemoval(r, repo, body.RemoveLabels); label != "" {
		ev := AuditEvent{Repo: repo.HubRepoID, Action: actionBeadUpdate, Target: r.PathValue("beadId"),
			Detail: map[string]any{"removeLabels": body.RemoveLabels, "guardrailLabel": label}}
		s.deny(w, r, ev, http.StatusConflict, "guardrail-label", fmt.Sprintf(
			"removing label %q (it %s) is not a plain bead update: a parked bead is unparked through "+
				"POST /api/v1/repos/{repoId}/beads/{beadId}/unblock with its approval, and any other guardrail label is a person's to remove", label, why))
		return
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	body.Note = redact.Secrets(body.Note)
	for _, p := range []*string{body.Block, body.Release} {
		if p != nil {
			*p = redact.Secrets(*p)
		}
	}
	var applied []string
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionBeadUpdate, Target: id}
	var steps []updateStep
	for _, d := range body.Deps {
		steps = append(steps, updateStep{"dep " + d.Type + " " + d.DependsOn, func() error { return bw.AddDep(id, d.DependsOn, d.Type) }})
	}
	for _, c := range body.CausedBy {
		steps = append(steps, updateStep{"dep caused-by " + c, func() error { return bw.AddDep(id, c, "caused-by") }})
	}
	if len(bytes.TrimSpace(body.Metadata)) > 0 {
		rec, err := bw.Show(id)
		if err != nil {
			status, code := trackerStatus(err)
			s.fail(w, r, ev, status, code, fmt.Sprintf("read %s: %v", id, err))
			return
		}
		metadata, err := protectBeadMetadata(rec.Metadata, body.Metadata)
		if err != nil {
			s.deny(w, r, ev, http.StatusConflict, "metadata-protected", err.Error())
			return
		}
		steps = append(steps, updateStep{"metadata", func() error { return bw.SetMetadata(id, metadata) }})
	}
	for _, l := range body.AddLabels {
		steps = append(steps, updateStep{"+label " + l, func() error { return bw.AddLabel(id, l) }})
	}
	for _, l := range body.RemoveLabels {
		steps = append(steps, updateStep{"-label " + l, func() error { return bw.RemoveLabel(id, l) }})
	}
	if body.Note != "" {
		steps = append(steps, updateStep{"note", func() error { return bw.Note(id, body.Note) }})
	}
	if body.Block != nil {
		steps = append(steps, updateStep{"block", func() error { return bw.Block(id, *body.Block) }})
	}
	if body.Release != nil {
		steps = append(steps, updateStep{"release", func() error { return bw.Release(id, *body.Release) }})
	}
	for _, st := range steps {
		if err := st.fn(); err != nil {
			ev.Detail = map[string]any{"applied": applied, "failed": st.name}
			status, code := trackerStatus(err)
			s.fail(w, r, ev, status, code, fmt.Sprintf("%s %s: %v", id, st.name, err))
			return
		}
		applied = append(applied, st.name)
	}
	ev.Detail = map[string]any{"applied": applied}
	rec, err := bw.Show(id)
	if err != nil {
		rec = beads.Record{ID: id}
	}
	s.succeed(w, r, ev, http.StatusOK, newBeadView(rec))
}

type beadCloseRequest struct {
	Reason string `json:"reason"`
}

// handleBeadClose serves POST /api/v1/repos/{repoId}/beads/{beadId}/close.
func (s *Server) handleBeadClose(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionBeadClose)
	if !ok {
		return
	}
	var body beadCloseRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	switch {
	case body.Reason == "":
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	case len(body.Reason) > maxCloseReasonByte:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxCloseReasonByte))
		return
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	id := r.PathValue("beadId")
	body.Reason = redact.Secrets(body.Reason)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionBeadClose, Target: id, Reason: body.Reason}
	if err := bw.Close(id, body.Reason); err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("close %s: %v", id, err))
		return
	}
	rec, err := bw.Show(id)
	if err != nil {
		rec = beads.Record{ID: id, Status: "closed"}
	}
	s.succeed(w, r, ev, http.StatusOK, newBeadView(rec))
}

// Held labels a parked bead carries until bead unblock clears them.
const (
	labelNeedsHuman             = "needs-human"
	labelClaimReplicationHalted = "claim-replication-halted"
)

var heldLabels = []string{labelNeedsHuman, labelClaimReplicationHalted}

type beadUnblockRequest struct {
	Reason string `json:"reason"`
	// ApprovalID names the approved card a gated (deploy, never_unattended
	// or, for a supervisor, security-secret-leak) bead needs; it must target
	// the bead in this repo.
	ApprovalID string `json:"approvalId"`
}

type beadUnblockResponse struct {
	beadView
	RemovedLabels       []string `json:"removedLabels"`
	AbortedLease        string   `json:"abortedLease,omitempty"`
	PreviousStatus      string   `json:"previousStatus"`
	EscalationsResolved int      `json:"escalationsResolved"`
}

// unblockGate names why rec needs an approved decision before an unblock:
// the deploy label, or a label carrying one of the repo's never_unattended
// tokens. "" means ungated.
func (s *Server) unblockGate(repo hubstore.Repo, rec beads.Record) string {
	if selection.IsDeployBead(selection.ParseBead(rec)) {
		return "deploy"
	}
	if tok := s.neverUnattendedToken(repo, rec); tok != "" {
		return "never_unattended:" + tok
	}
	return ""
}

// neverUnattendedToken returns the first of repo's never_unattended tokens
// (Options.NeverUnattended) that one of rec's labels carries, or "".
func (s *Server) neverUnattendedToken(repo hubstore.Repo, rec beads.Record) string {
	if s.opts.NeverUnattended == nil {
		return ""
	}
	for _, tok := range s.opts.NeverUnattended(repo) {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if tok == "" {
			continue
		}
		for _, l := range rec.Labels {
			if _, ok := selection.LabelTokens(l)[tok]; ok {
				return tok
			}
		}
	}
	return ""
}

// unblockApproval checks a gated bead's approved decision: an approved
// approval of repo whose TargetRef is the bead (approvalID, when set, must be
// that card), approved by a person: a card the deploy flow settled under a
// blanket grant (blanketSettledCard) never admits an unblock. It returns the 409 code and message of a refusal, or "" with
// the approval id that admits the unblock.
//
// allowed, when set, reports whether the caller may see a card of another
// repository: a card it may not see is answered exactly like an unknown id,
// so the refusal names neither its repository nor its target.
func unblockApproval(ctx context.Context, st hubstore.Store, repo hubstore.Repo, beadID, approvalID string, allowed func(hubRepoID string) (bool, error)) (id, code, msg string, err error) {
	if approvalID != "" {
		notFound := "no such approval: " + approvalID
		a, gerr := st.GetApproval(ctx, approvalID)
		switch {
		case errors.Is(gerr, hubstore.ErrApprovalNotFound):
			return "", "approval-mismatch", notFound, nil
		case gerr != nil:
			return "", "", "", gerr
		}
		if a.HubRepoID != repo.HubRepoID && allowed != nil {
			ok, aerr := allowed(a.HubRepoID)
			switch {
			case aerr != nil:
				return "", "", "", aerr
			case !ok:
				return "", "approval-mismatch", notFound, nil
			}
		}
		switch {
		case a.HubRepoID != repo.HubRepoID || a.TargetRef != beadID:
			return "", "approval-mismatch", fmt.Sprintf("approval %s targets %s in %s, not %s in %s", a.ApprovalID, a.TargetRef, a.HubRepoID, beadID, repo.HubRepoID), nil
		case a.Status != hubstore.ApprovalApproved:
			return "", "approval-required", fmt.Sprintf("approval %s for %s is %s, not approved", a.ApprovalID, beadID, a.Status), nil
		case blanketSettledCard(a):
			return "", "approval-required", fmt.Sprintf("approval %s for %s was settled under the blanket deploy grant, not by a person", a.ApprovalID, beadID), nil
		}
		return a.ApprovalID, "", "", nil
	}
	list, lerr := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repo.HubRepoID, Status: hubstore.ApprovalApproved})
	if lerr != nil {
		return "", "", "", lerr
	}
	for _, a := range list {
		if a.TargetRef == beadID && !blanketSettledCard(a) {
			return a.ApprovalID, "", "", nil
		}
	}
	return "", "approval-required", fmt.Sprintf("%s is gated and has no approved approval targeting it in %s", beadID, repo.HubRepoID), nil
}

// handleBeadUnblock serves POST /api/v1/repos/{repoId}/beads/{beadId}/unblock:
// the governed unpark of a bead that is blocked or carries needs-human /
// claim-replication-halted. It is refused 409 for a closed or unparked bead,
// one with open blocks dependencies, or a gated (deploy / never_unattended /
// security-secret-leak unless the caller is RoleAdmin) bead without an
// approved decision targeting it. Otherwise it removes the
// held labels, reopens the bead with the reason noted (while any old lease
// still excludes it), aborts that live lease, wakes the dispatcher and
// resolves the open supervisor escalations about the bead.
func (s *Server) handleBeadUnblock(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionBeadUnblock)
	if !ok {
		return
	}
	var body beadUnblockRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Reason, body.ApprovalID = strings.TrimSpace(body.Reason), strings.TrimSpace(body.ApprovalID)
	switch {
	case body.Reason == "":
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	case len(body.Reason) > maxCloseReasonByte:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxCloseReasonByte))
		return
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	id := r.PathValue("beadId")
	detail := map[string]any{}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionBeadUnblock, Target: id, Reason: body.Reason, Detail: detail}
	rec, err := bw.Show(id)
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("read %s: %v", id, err))
		return
	}
	detail["previousStatus"] = rec.Status
	var held []string
	for _, l := range heldLabels {
		if slices.Contains(rec.Labels, l) {
			held = append(held, l)
		}
	}
	switch {
	case strings.EqualFold(rec.Status, beads.StatusClosed):
		s.deny(w, r, ev, http.StatusConflict, "bead-closed", id+" is closed")
		return
	case !strings.EqualFold(rec.Status, beads.StatusBlocked) && len(held) == 0:
		s.deny(w, r, ev, http.StatusConflict, "not-parked",
			fmt.Sprintf("%s is %s without %s; nothing to unblock", id, rec.Status, strings.Join(heldLabels, " or ")))
		return
	}
	if blockers := beads.BlockersOf(rec); len(blockers) > 0 {
		detail["openBlockers"] = blockers
		s.deny(w, r, ev, http.StatusConflict, "open-blockers",
			fmt.Sprintf("%s still has open blocking dependencies: %s", id, strings.Join(blockers, ", ")))
		return
	}
	gate := s.unblockGate(repo, rec)
	if p, ok := PrincipalFrom(r.Context()); gate == "" && carriesLeakLabel(rec.Labels) && (!ok || p.Role != RoleAdmin) {
		// An unblock drops needs-human and resolves the leak's sev1 card,
		// which only a person decides.
		gate = supervisorflows.SecuritySecretLeakLabel
	}
	if gate != "" {
		detail["gate"] = gate
		var allowed func(string) (bool, error)
		if p, _ := PrincipalFrom(r.Context()); !p.AllowsRepo("") {
			allowed = func(hubRepoID string) (bool, error) { return principalAllowsHubRepo(r, st, hubRepoID) }
		}
		approval, code, msg, err := unblockApproval(r.Context(), st, repo, id, body.ApprovalID, allowed)
		switch {
		case err != nil:
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
			return
		case code != "":
			s.deny(w, r, ev, http.StatusConflict, code, msg)
			return
		}
		detail["approvalId"] = approval
	}
	lease, err := st.ActiveLease(r.Context(), repo.HubRepoID, id)
	switch {
	case errors.Is(err, hubstore.ErrLeaseNotFound):
		lease = hubstore.Lease{}
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	case s.opts.Dispatcher == nil:
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable",
			fmt.Sprintf("%s holds live lease %s and this hub does not dispatch leases", id, lease.LeaseID))
		return
	}

	// Labels first, then the reopen while any old lease still excludes the
	// bead from dispatch, then the abort that frees it.
	applied := []string{}
	removed := []string{}
	failStep := func(step string, err error) {
		detail["applied"], detail["failed"] = applied, step
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("%s %s: %v", id, step, err))
	}
	for _, l := range held {
		if err := bw.RemoveLabel(id, l); err != nil {
			failStep("-label "+l, err)
			return
		}
		applied = append(applied, "-label "+l)
		removed = append(removed, l)
	}
	if err := bw.Reopen(id, body.Reason); err != nil {
		failStep("reopen", err)
		return
	}
	applied = append(applied, "reopen")
	aborted := ""
	if lease.LeaseID != "" {
		err := s.opts.Dispatcher.AbortLease(r.Context(), lease.LeaseID, "bead unblock: "+body.Reason)
		switch {
		case err == nil:
			aborted = lease.LeaseID
			applied = append(applied, "abort lease "+lease.LeaseID)
		case errors.Is(err, hubdispatch.ErrLeaseNotLive), errors.Is(err, hubstore.ErrLeaseNotFound):
		default:
			failStep("abort lease "+lease.LeaseID, err)
			return
		}
	}
	if aborted == "" {
		s.wakeDispatch()
	}
	resolved := s.resolveBeadEscalations(r.Context(), repo, id)
	detail["applied"], detail["removedLabels"], detail["abortedLease"], detail["escalationsResolved"] = applied, removed, aborted, resolved
	after, err := bw.Show(id)
	if err != nil {
		after = beads.Record{ID: id, Status: beads.StatusOpen, Labels: slices.DeleteFunc(slices.Clone(rec.Labels), func(l string) bool { return slices.Contains(removed, l) })}
	}
	s.succeed(w, r, ev, http.StatusOK, beadUnblockResponse{
		beadView: newBeadView(after), RemovedLabels: removed, AbortedLease: aborted,
		PreviousStatus: rec.Status, EscalationsResolved: resolved,
	})
}

// resolveBeadEscalations best-effort resolves every open supervisor
// escalation about beadID whose repository is empty or names repo (by id or
// name), each relay bounded by RelayTimeout. It returns how many resolved.
func (s *Server) resolveBeadEscalations(ctx context.Context, repo hubstore.Repo, beadID string) int {
	n := 0
	for _, sup := range s.OpenEscalations() {
		for _, e := range sup.Escalations {
			if e.GetBeadId() != beadID || !escalationNamesRepo(e.GetRepo(), repo) {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, s.opts.RelayTimeout)
			_, err := s.SupervisorCall(cctx, sup.SupervisorID, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Escalation{
				Escalation: &hubpb.SupervisorEscalationResolve{EscalationId: e.GetId()},
			}})
			cancel()
			if err != nil {
				s.log.Debug("bead unblock: escalation not resolved", "supervisor", sup.SupervisorID, "escalation", e.GetId(), "err", err)
				continue
			}
			n++
		}
	}
	return n
}

func escalationNamesRepo(ref string, repo hubstore.Repo) bool {
	ref = strings.TrimSpace(ref)
	return ref == "" || ref == repo.HubRepoID || (repo.RepoName != "" && strings.EqualFold(ref, repo.RepoName))
}

// ---- pull requests ----

func (s *Server) prsOr503(w http.ResponseWriter) PullRequests {
	if s.opts.PullRequests == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no forge access is configured on this hub")
		return nil
	}
	return s.opts.PullRequests
}

type prListResponse struct {
	HubRepoID   string   `json:"hubRepoId"`
	Mode        string   `json:"mode"`
	ReleaseHold bool     `json:"releaseHold"`
	PRs         []prView `json:"prs"`
}

// handlePRList serves GET /api/v1/repos/{repoId}/prs[?kind=held|dependencies]:
// the open pull requests with their release-train classification, readiness,
// dependency metadata, and branch-sync state.
func (s *Server) handlePRList(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	switch kind {
	case "", "held", "dependencies":
	default:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown kind %q: must be held or dependencies", kind))
		return
	}
	prs := s.prsOr503(w)
	if prs == nil {
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	syncStates, err := syncStatesByPR(r.Context(), st, repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	open, err := prs.ListOpenPRs(r.Context(), repo)
	if err != nil {
		writeError(w, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	deps := s.depMatcher()
	out := prListResponse{HubRepoID: repo.HubRepoID, Mode: rt.Mode, ReleaseHold: rt.ReleaseHold, PRs: []prView{}}
	for _, pr := range open {
		var syncPtr *hubstore.PRSyncState
		if row, ok := syncStates[pr.Number]; ok {
			syncPtr = &row
		}
		v := newPRView(pr, rt, deps, syncPtr)
		switch kind {
		case "held":
			if v.IsDependency || v.MergeAllowed {
				continue
			}
		case "dependencies":
			if !v.IsDependency {
				continue
			}
		}
		out.PRs = append(out.PRs, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// openPR finds open pull request {number} of repo, or writes the response.
func (s *Server) openPR(w http.ResponseWriter, r *http.Request, prs PullRequests, repo hubstore.Repo, ev AuditEvent) (supervisorforge.PRSummary, bool) {
	n, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || n <= 0 {
		writeError(w, http.StatusBadRequest, "bad-request", "pull request number must be a positive integer")
		return supervisorforge.PRSummary{}, false
	}
	open, err := prs.ListOpenPRs(r.Context(), repo)
	if err != nil {
		s.fail(w, r, ev, http.StatusBadGateway, "forge-error", err.Error())
		return supervisorforge.PRSummary{}, false
	}
	i := slices.IndexFunc(open, func(p supervisorforge.PRSummary) bool { return p.Number == n })
	if i < 0 {
		s.fail(w, r, ev, http.StatusNotFound, "pr-not-found", fmt.Sprintf("#%d is not an open pull request of %s", n, repo.HubRepoID))
		return supervisorforge.PRSummary{}, false
	}
	return open[i], true
}

type prMergeRequest struct {
	// HeadSHA is the head the caller reviewed; the merge happens only while
	// it is still the pull request's head. Required.
	HeadSHA string `json:"headSha"`
	// Method is squash (default), merge or rebase.
	Method string `json:"method"`
	// BeadID, when set, adds that bead's type and labels to the
	// release-train classification.
	BeadID string `json:"beadId"`
	// Override lets a human admin directly merge one held pull request while
	// leaving the repository's release-train mode unchanged.
	Override bool `json:"override"`
}

// mergeRequest builds the gated MergeRequest for pr, reading the bead's
// classification inputs when beadID is set.
func (s *Server) mergeRequest(repo hubstore.Repo, pr supervisorforge.PRSummary, rt hubstore.ReleaseTrain, headSHA string, method supervisorforge.MergeMethod, beadID string, override bool) (hubcloseout.MergeRequest, error) {
	req := hubcloseout.MergeRequest{
		Number: pr.Number, HeadSHA: headSHA, Method: method, Title: pr.Title, HeadRef: pr.HeadRef,
		BaseRef: pr.BaseRef, BaseSHA: pr.BaseSHA, PRLabels: pr.Labels,
		Mode: releasetrain.Mode(rt.Mode), ReleaseHold: rt.ReleaseHold, HumanOverride: override,
	}
	if beadID == "" {
		return req, nil
	}
	bw, err := s.beadWriter(repo)
	if err != nil {
		return req, err
	}
	rec, err := bw.Show(beadID)
	if err != nil {
		return req, fmt.Errorf("read bead %s: %w", beadID, err)
	}
	req.BeadType, req.BeadLabels = rec.IssueType, rec.Labels
	return req, nil
}

// gateRefusal writes the 409 for a release-train or release-pipeline refusal
// of a merge. Plan and readiness gate reasons emit their specific 409 codes;
// existing release-train reasons continue to emit "release-train-blocked".
func (s *Server) gateRefusal(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	var blocked *hubcloseout.MergeBlockedError
	reason := "blocked"
	code := "release-train-blocked"
	if errors.As(err, &blocked) {
		reason = blocked.Reason
		switch blocked.Reason {
		case releasetrain.ReasonReleasePlanBlocked,
			releasetrain.ReasonMigrationVersionCollision,
			releasetrain.ReasonRCQualificationRequired,
			releasetrain.ReasonReleasePromoteApprovalRequired,
			releasetrain.ReasonPlanNotApproved,
			releasetrain.ReasonPlanDigestChanged,
			releasetrain.ReasonPlanChecksNotGreen,
			releasetrain.ReasonCombinedReviewRequired,
			releasetrain.ReasonCombinedReviewFailed:
			code = blocked.Reason
		}
		detail := map[string]any{"reason": blocked.Reason, "classification": blocked.Class.String()}
		if prev, ok := ev.Detail.(map[string]any); ok {
			for k, v := range prev {
				if _, exists := detail[k]; !exists {
					detail[k] = v
				}
			}
		}
		ev.Detail = detail
	}
	ev.Reason = reason
	s.deny(w, r, ev, http.StatusConflict, code, err.Error())
}

// handlePRMerge serves POST /api/v1/repos/{repoId}/prs/{number}/merge: a
// server-side merge pinned to the reviewed head, refused 409 while the
// release train holds the change (release_hold, major release, or a
// capability/unknown change in patch-only). An admin may pass override:true to
// land one held PR without changing the repository's mode, provided CI is
// green, the branch is clean and mergeable, and no release_hold is active.
func (s *Server) handlePRMerge(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionPRMerge)
	if !ok {
		return
	}
	var body prMergeRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	method := supervisorforge.MergeMethod(cmp.Or(body.Method, string(supervisorforge.MergeSquash)))
	switch {
	case strings.TrimSpace(body.HeadSHA) == "":
		writeError(w, http.StatusBadRequest, "bad-request", "headSha is required")
		return
	case method != supervisorforge.MergeSquash && method != supervisorforge.MergeMerge && method != supervisorforge.MergeRebase:
		writeError(w, http.StatusBadRequest, "bad-request", "method must be squash, merge or rebase")
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionPRMerge, Target: "#" + r.PathValue("number")}
	if body.Override && !isAdmin(r) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may override the release-train gate")
		return
	}
	prs := s.prsOr503(w)
	if prs == nil {
		return
	}
	pr, ok := s.openPR(w, r, prs, repo, ev)
	if !ok {
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(owner hubstore.ReleaseOwner) (bool, error) {
		return ownerCoversPR(owner, pr), nil
	})
	if !ok {
		return
	}
	if !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	req, err := s.mergeRequest(repo, pr, rt, body.HeadSHA, method, strings.TrimSpace(body.BeadID), body.Override)
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, err.Error())
		return
	}
	if !body.Override && hasNormalizedLabel(req.BeadLabels, supervisorflows.RenovateFixLabel) {
		s.deny(w, r, ev, http.StatusConflict, "renovate-fix-no-merge",
			"renovate-fix beads end with green checks and never merge; the Renovate flow merges under its own rules")
		return
	}
	if isRenovatePR(pr, s.depMatcher()) {
		if !isAdmin(r) {
			if major, _ := supervisorflows.ClassifyMajorRenovatePR(pr); major {
				var files []string
				if fl, ok := s.opts.PullRequests.(PRFileLister); ok {
					var ferr error
					files, ferr = fl.PRFiles(r.Context(), repo, pr.Number)
					if ferr != nil {
						s.deny(w, r, ev, http.StatusConflict, "major-approval-required",
							fmt.Sprintf("#%d is a major Renovate update whose changed files could not be read (%v) and requires a human renovate-merge approval", pr.Number, ferr))
						return
					}
				}
				if statefulOrLive, liveReason := supervisorflows.ClassifyStatefulOrLiveMajor(pr, files, s.repoDeploysOnMerge(repo)); statefulOrLive {
					s.deny(w, r, ev, http.StatusConflict, "major-approval-required",
						fmt.Sprintf("#%d is a major update of a stateful or live target (%s) and requires a human renovate-merge approval", pr.Number, liveReason))
					return
				}
			}
		}
		held, reason, herr := s.checkRenovateRolloutHold(r.Context(), st, repo, rt)
		if herr != nil {
			s.failInternal(w, r, ev, herr)
			return
		}
		if held {
			s.deny(w, r, ev, http.StatusConflict, "rollout-in-progress", reason)
			return
		}
	}
	// The epic acceptance gate applies to this direct merge only: the
	// closeout route must still archive and sync an epic PR before its
	// acceptance runs.
	if gerr := s.epicAcceptance(repo, pr, &req); gerr != nil {
		if gerr.Code == codeAcceptanceBlocked {
			s.deny(w, r, ev, gerr.Status, gerr.Code, gerr.Error())
			return
		}
		s.fail(w, r, ev, gerr.Status, gerr.Code, gerr.Error())
		return
	}
	if err := s.applyReleasePipelineGates(r.Context(), st, repo, &req); err != nil {
		s.failInternal(w, r, ev, err) // never echo database error text
		return
	}
	// The shared hold and plan checks: the run-scoped hold exception and
	// the approved release plan's merge authority.
	if err := s.applyReleaseControl(r.Context(), st, repo, rt, pr.ChecksState, &req); err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		if errors.Is(err, acceptance.ErrAcceptanceBlocked) {
			s.acceptanceRefusal(w, r, ev, err)
			return
		}
		s.gateRefusal(w, r, ev, err)
		return
	}
	// Under release control a host's asset pull request merges only once
	// every live worker of the repository runs its version (design §7).
	if version, ok := assetPRVersion(pr.HeadRef); ok && s.releaseControlEnabled(repo) {
		if atVersion, behind := s.svc.RepoWorkersAt(repo.RepoName, version); !atVersion {
			ev.Detail = map[string]any{"headSha": body.HeadSHA, "assetVersion": version, "behindHosts": behind}
			s.deny(w, r, ev, http.StatusConflict, "asset-workers-behind",
				fmt.Sprintf("#%d updates assets to %s, but live workers on %s still run an older version", pr.Number, version, strings.Join(behind, ", ")))
			return
		}
	}
	if body.Override {
		if ready, code, reason := releasetrain.CheckMergeReadiness(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus); !ready {
			detail := map[string]any{"headSha": body.HeadSHA, "override": true, "readinessCode": code}
			reason = s.readinessRefusal(r.Context(), repo, pr, code, reason, detail)
			ev.Detail = detail
			applyOwnerConflictDetail(&ev, own)
			s.deny(w, r, ev, http.StatusConflict, code, reason)
			return
		}
	}
	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: req.Title, HeadRef: req.HeadRef, Labels: req.PRLabels,
		BeadType: req.BeadType, BeadLabels: req.BeadLabels,
	}).String()
	detail := map[string]any{"headSha": body.HeadSHA, "method": method, "classification": class, "mode": rt.Mode}
	if body.Override {
		detail["override"] = true
	}
	ev.Detail = detail
	applyOwnerConflictDetail(&ev, own)
	if err := prs.MergePR(r.Context(), repo, req); err != nil {
		if errors.Is(err, acceptance.ErrAcceptanceBlocked) {
			s.acceptanceRefusal(w, r, ev, err)
			return
		}
		if errors.Is(err, hubcloseout.ErrMergeBlocked) {
			s.gateRefusal(w, r, ev, err)
			return
		}
		s.fail(w, r, ev, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	resp := map[string]any{
		"merged": true, "number": pr.Number, "headSha": body.HeadSHA, "method": method, "classification": class, "override": body.Override,
	}
	if len(own.warnings) > 0 {
		resp["warnings"] = own.warnings
	}
	s.succeed(w, r, ev, http.StatusOK, resp)
}

type prCloseoutRequest struct {
	// HeadSHA, when set, must still be the pull request's head.
	HeadSHA string `json:"headSha"`
}

// handlePRCloseout serves POST /api/v1/repos/{repoId}/prs/{number}/closeout:
// it starts the deterministic archive, conflict-only base merge, and push pass
// without merging the PR, including held PRs in patch-only mode.
func (s *Server) handlePRCloseout(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionPRCloseout)
	if !ok {
		return
	}
	var body prCloseoutRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if s.opts.Closeout == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no server closeout flow is configured on this hub")
		return
	}
	prs := s.prsOr503(w)
	if prs == nil {
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionPRCloseout, Target: "#" + r.PathValue("number")}
	pr, ok := s.openPR(w, r, prs, repo, ev)
	if !ok {
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(owner hubstore.ReleaseOwner) (bool, error) {
		return ownerCoversPR(owner, pr), nil
	})
	if !ok {
		return
	}
	if body.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	if err := s.opts.Closeout.TriggerCloseout(r.Context(), repo, pr); err != nil {
		s.fail(w, r, ev, http.StatusBadGateway, "closeout-error", err.Error())
		return
	}
	ev.Detail = map[string]any{"headSha": pr.HeadSHA}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	resp := map[string]any{"accepted": true, "number": pr.Number, "headSha": pr.HeadSHA}
	if len(own.warnings) > 0 {
		resp["warnings"] = own.warnings
	}
	s.succeed(w, r, ev, http.StatusAccepted, resp)
}

type prUpdateBranchRequest struct {
	// HeadSHA, when set, must still be the pull request's head.
	HeadSHA string `json:"headSha"`
}

// handlePRUpdateBranch serves POST /api/v1/repos/{repoId}/prs/{number}/update-branch:
// it triggers a GitHub merge-commit branch update pinned to the PR's current
// head SHA, persists the outcome in hub_pr_sync_state, audits it, and
// publishes a release-train SSE event.
func (s *Server) handlePRUpdateBranch(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionPRUpdateBranch)
	if !ok {
		return
	}
	var body prUpdateBranchRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	prs := s.prsOr503(w)
	if prs == nil {
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionPRUpdateBranch, Target: "#" + r.PathValue("number")}
	pr, ok := s.openPR(w, r, prs, repo, ev)
	if !ok {
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(owner hubstore.ReleaseOwner) (bool, error) {
		return ownerCoversPR(owner, pr), nil
	})
	if !ok {
		return
	}
	if body.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	ev.Detail = map[string]any{"headSha": pr.HeadSHA, "baseRef": pr.BaseRef, "baseSha": pr.BaseSHA}
	applyOwnerConflictDetail(&ev, own)
	err := prs.UpdateBranch(r.Context(), repo, pr.Number, pr.HeadSHA)
	now := s.auth.now()
	var rl *supervisorforge.RateLimitError
	switch {
	case errors.Is(err, supervisorforge.ErrUpdateBranchConflict):
		var conflictNotified string
		var lastSyncedAt *time.Time
		if prev, prevErr := st.GetPRSyncState(r.Context(), repo.HubRepoID, pr.Number); prevErr == nil {
			lastSyncedAt = prev.LastSyncedAt
			if prev.HeadSHA == pr.HeadSHA && prev.BaseSHA == pr.BaseSHA {
				conflictNotified = prev.ConflictNotified
			}
		}
		if uerr := st.UpsertPRSyncState(r.Context(), hubstore.PRSyncState{
			HubRepoID: repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
			Status: hubstore.PRSyncConflict, ErrorMessage: err.Error(), ConflictNotified: conflictNotified,
			LastAttemptAt: now, LastSyncedAt: lastSyncedAt,
		}); uerr != nil {
			s.log.Warn("persist pr conflict sync state failed", "repo", repo.HubRepoID, "pr", pr.Number, "err", uerr)
		}
		s.publish(ChangeReleaseTrain, repo.HubRepoID)
		s.fail(w, r, ev, http.StatusConflict, "merge-conflict", err.Error())
		return
	case errors.Is(err, supervisorforge.ErrUpdateBranchHeadMismatch):
		s.deny(w, r, ev, http.StatusConflict, "head-moved", err.Error())
		return
	case errors.As(err, &rl):
		if rl.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(rl.RetryAfter.Seconds()))))
		}
		s.fail(w, r, ev, http.StatusTooManyRequests, "rate-limited", err.Error())
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	syncedAt := now
	if uerr := st.UpsertPRSyncState(r.Context(), hubstore.PRSyncState{
		HubRepoID: repo.HubRepoID, PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
		Status: hubstore.PRSyncSynced, LastAttemptAt: now, LastSyncedAt: &syncedAt,
	}); uerr != nil {
		s.log.Warn("persist pr synced state failed", "repo", repo.HubRepoID, "pr", pr.Number, "err", uerr)
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	resp := map[string]any{"updated": true, "number": pr.Number, "headSha": pr.HeadSHA}
	if len(own.warnings) > 0 {
		resp["warnings"] = own.warnings
	}
	s.succeed(w, r, ev, http.StatusAccepted, resp)
}

type prReadyRequest struct {
	// HeadSHA is the head commit the caller reviewed; required.
	HeadSHA string `json:"headSha"`
	// Reason is the audited explanation for marking the PR ready; required,
	// trimmed, at most maxActionReasonBytes.
	Reason string `json:"reason"`
	// BeadID optionally names the PR's bead (validated against the branch when implied).
	BeadID string `json:"beadId,omitempty"`
	// ApprovalID optionally names the human-approved pr-ready approval card.
	ApprovalID string `json:"approvalId,omitempty"`
}

type prReadyApprovalDetails struct {
	PRNumber int    `json:"prNumber"`
	HeadSHA  string `json:"headSha"`
	BeadID   string `json:"beadId,omitempty"`
	Reason   string `json:"reason"`
}

// handlePRReady serves POST /api/v1/repos/{repoId}/prs/{number}/ready: it
// marks a draft pull request ready for review while its head still matches
// headSha, enforcing release ownership, release-PR and needs-human guards,
// fail-closed bead resolution, and a human-approved hub_approvals card when
// gate:draft-pr is present.
func (s *Server) handlePRReady(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionPRReady)
	if !ok {
		return
	}
	var body prReadyRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.HeadSHA = strings.TrimSpace(body.HeadSHA)
	body.Reason = strings.TrimSpace(body.Reason)
	body.BeadID = strings.TrimSpace(body.BeadID)
	body.ApprovalID = strings.TrimSpace(body.ApprovalID)
	if body.HeadSHA == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "headSha is required")
		return
	}
	if body.Reason == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	}
	if len(body.Reason) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	prs := s.prsOr503(w)
	if prs == nil {
		return
	}
	detail := map[string]any{"headSha": body.HeadSHA}
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionPRReady,
		Target: "#" + r.PathValue("number"),
		Reason: body.Reason,
		Detail: detail,
	}
	deny := func(status int, code, msg string) {
		detail["refusalCode"] = code
		s.deny(w, r, ev, status, code, msg)
	}
	fail := func(status int, code, msg string) {
		detail["refusalCode"] = code
		s.fail(w, r, ev, status, code, msg)
	}
	pr, ok := s.openPR(w, r, prs, repo, ev)
	if !ok {
		return
	}
	ev.Target = fmt.Sprintf("#%d", pr.Number)
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(owner hubstore.ReleaseOwner) (bool, error) {
		return ownerCoversPR(owner, pr), nil
	})
	if !ok {
		return
	}
	if !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		detail["actualHeadSha"] = pr.HeadSHA
		deny(http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	headRef := strings.TrimSpace(pr.HeadRef)
	if releasetrain.IsReleasePleasePR(headRef, pr.Labels) || strings.HasPrefix(headRef, "release-bump/") {
		detail["headRef"] = headRef
		deny(http.StatusConflict, "release-pr-refused", fmt.Sprintf("#%d is a release PR (%s) and may not be marked ready via pr.ready", pr.Number, headRef))
		return
	}
	if tok := supervisorflows.NeverUnattendedLabelToken(pr.Labels, []string{"needs-human"}); tok != "" {
		deny(http.StatusConflict, "pr-needs-human", fmt.Sprintf("#%d carries %s and requires a person", pr.Number, tok))
		return
	}
	res, ok := s.resolvePRReadyBead(w, r, repo, pr, body.BeadID, ev, detail)
	if !ok {
		return
	}
	if res.hasBead {
		detail["beadId"] = res.bead.ID
	}
	for _, cand := range res.candidates {
		if tok := supervisorflows.NeverUnattendedLabelToken(cand.Labels, []string{"needs-human"}); tok != "" {
			deny(http.StatusConflict, "pr-needs-human", fmt.Sprintf("bead %s for #%d carries %s and requires a person", cand.ID, pr.Number, tok))
			return
		}
	}
	gated := hasGateDraftPR(pr.Labels)
	for _, cand := range res.candidates {
		if hasGateDraftPR(cand.Labels) {
			gated = true
			break
		}
	}
	var approvalID string
	if gated || body.ApprovalID != "" {
		var approved bool
		approvalID, approved = s.checkPRReadyApproval(w, r, st, repo, pr, res.bead, res.hasBead, body, gated, ev, detail)
		if !approved {
			return
		}
		if approvalID != "" {
			detail["approvalId"] = approvalID
		}
	}
	err := prs.MarkPRReady(r.Context(), repo, pr.Number, pr.HeadSHA)
	var rl *supervisorforge.RateLimitError
	switch {
	case errors.Is(err, supervisorforge.ErrMarkReadyHeadMismatch):
		deny(http.StatusConflict, "head-moved", err.Error())
		return
	case errors.As(err, &rl):
		if rl.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(rl.RetryAfter.Seconds()))))
		}
		fail(http.StatusTooManyRequests, "rate-limited", err.Error())
		return
	case err != nil:
		fail(http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	alreadyReady := !pr.Draft
	detail["alreadyReady"] = alreadyReady
	resp := map[string]any{
		"ready":        true,
		"number":       pr.Number,
		"headSha":      pr.HeadSHA,
		"alreadyReady": alreadyReady,
	}
	if res.hasBead {
		resp["beadId"] = res.bead.ID
	}
	if approvalID != "" {
		resp["approvalId"] = approvalID
	}
	if len(own.warnings) > 0 {
		resp["warnings"] = own.warnings
	}
	s.succeed(w, r, ev, http.StatusOK, resp)
}

// stripGenerationSuffix strips a trailing "-g<N>" build generation suffix
// produced by worktrees.GenerationSlug (N >= 2, decimal digits with no leading
// zeros) from a sched/ branch slug. It returns the stripped slug and true when
// a valid generation suffix was present.
func stripGenerationSuffix(slug string) (string, bool) {
	i := strings.LastIndex(slug, "-g")
	if i <= 0 || i+2 >= len(slug) {
		return "", false
	}
	num := slug[i+2:]
	if num[0] == '0' {
		return "", false
	}
	for _, b := range []byte(num) {
		if b < '0' || b > '9' {
			return "", false
		}
	}
	n, err := strconv.Atoi(num)
	if err != nil || n < 2 {
		return "", false
	}
	return slug[:i], true
}

func beadMatchesSchedSlug(id, slug string) bool {
	return worktrees.Slugify(id) == slug || strings.EqualFold(id, slug)
}

// hasGateDraftPR reports whether labels contain the exact trimmed
// case-insensitive "gate:draft-pr" label.
func hasGateDraftPR(labels []string) bool {
	for _, l := range labels {
		if strings.EqualFold(strings.TrimSpace(l), "gate:draft-pr") {
			return true
		}
	}
	return false
}

type prReadyBeadResolution struct {
	bead       beads.Record
	candidates []beads.Record
	hasBead    bool
}

// resolvePRReadyBead resolves the bead governing pr fail-closed, returning the
// selected bead alongside every candidate bead the branch maps to so guard
// labels (needs-human, gate:draft-pr) apply across all matching candidates. On
// any refusal or tracker error it audits and writes the HTTP response and
// returns ok=false.
func (s *Server) resolvePRReadyBead(
	w http.ResponseWriter, r *http.Request, repo hubstore.Repo, pr supervisorforge.PRSummary,
	explicitBeadID string, ev AuditEvent, detail map[string]any,
) (prReadyBeadResolution, bool) {
	deny := func(code, msg string) (prReadyBeadResolution, bool) {
		detail["refusalCode"] = code
		s.deny(w, r, ev, http.StatusConflict, code, msg)
		return prReadyBeadResolution{}, false
	}
	fail := func(status int, code, msg string) (prReadyBeadResolution, bool) {
		detail["refusalCode"] = code
		s.fail(w, r, ev, status, code, msg)
		return prReadyBeadResolution{}, false
	}
	showBead := func(id string) (beads.Record, bool) {
		bw, err := s.beadWriter(repo)
		if err != nil {
			fail(http.StatusServiceUnavailable, "unavailable", err.Error())
			return beads.Record{}, false
		}
		rec, err := bw.Show(id)
		if err != nil {
			status, code := trackerStatus(err)
			fail(status, code, fmt.Sprintf("read bead %s: %v", id, err))
			return beads.Record{}, false
		}
		return rec, true
	}

	headRef := strings.TrimSpace(pr.HeadRef)
	if epicID, ok := strings.CutPrefix(headRef, epicBranchPrefix); ok {
		if epicID == "" {
			return deny("bead-required", fmt.Sprintf("#%d branch %q names no epic bead", pr.Number, headRef))
		}
		if explicitBeadID != "" && explicitBeadID != epicID {
			return deny("bead-mismatch", fmt.Sprintf("beadId %q does not match epic branch %q", explicitBeadID, headRef))
		}
		rec, ok := showBead(epicID)
		if !ok {
			return prReadyBeadResolution{}, false
		}
		return prReadyBeadResolution{bead: rec, candidates: []beads.Record{rec}, hasBead: true}, true
	}
	if rawSlug, ok := strings.CutPrefix(headRef, "sched/"); ok {
		if rawSlug == "" {
			return deny("bead-required", fmt.Sprintf("#%d branch %q names no bead slug", pr.Number, headRef))
		}
		slugs := []string{rawSlug}
		if baseSlug, ok := stripGenerationSuffix(rawSlug); ok {
			slugs = append(slugs, baseSlug)
		}
		if explicitBeadID != "" && !slices.ContainsFunc(slugs, func(slug string) bool {
			return beadMatchesSchedSlug(explicitBeadID, slug)
		}) {
			return deny("bead-mismatch", fmt.Sprintf("beadId %q does not match branch %q", explicitBeadID, headRef))
		}
		var matches []beads.Record
		if br := s.beadReader(repo); br != nil {
			for _, slug := range slugs {
				found, err := listBeadsForSchedSlug(br, slug)
				if err != nil {
					if errors.Is(err, errBeadLookupTruncated) {
						return deny("bead-lookup-truncated", fmt.Sprintf("bead lookup for branch %q reached tracker list limit (%d); cannot verify gate labels", headRef, doltbeads.ListMaxLimit))
					}
					status, code := trackerStatus(err)
					return fail(status, code, fmt.Sprintf("list beads for %q: %v", slug, err))
				}
				for _, rec := range found {
					if !slices.ContainsFunc(matches, func(m beads.Record) bool { return m.ID == rec.ID }) {
						matches = append(matches, rec)
					}
				}
			}
			if explicitBeadID != "" {
				if idx := slices.IndexFunc(matches, func(rec beads.Record) bool { return rec.ID == explicitBeadID }); idx >= 0 {
					return prReadyBeadResolution{bead: matches[idx], candidates: matches, hasBead: true}, true
				}
				rec, ok := showBead(explicitBeadID)
				if !ok {
					return prReadyBeadResolution{}, false
				}
				return prReadyBeadResolution{bead: rec, candidates: append(matches, rec), hasBead: true}, true
			}
		} else {
			// No BeadReader configured: probe each candidate slug, <repoShort>-<slug>, and any explicit beadId.
			bw, err := s.beadWriter(repo)
			if err != nil {
				return fail(http.StatusServiceUnavailable, "unavailable", err.Error())
			}
			var probeIDs []string
			addProbe := func(id string) {
				if id != "" && !slices.Contains(probeIDs, id) {
					probeIDs = append(probeIDs, id)
				}
			}
			repoShort := repoShortName(repo)
			for _, slug := range slugs {
				addProbe(slug)
				if repoShort != "" {
					addProbe(repoShort + "-" + slug)
				}
			}
			addProbe(explicitBeadID)
			for _, id := range probeIDs {
				rec, serr := bw.Show(id)
				if serr == nil {
					if !slices.ContainsFunc(matches, func(m beads.Record) bool { return m.ID == rec.ID }) {
						matches = append(matches, rec)
					}
					continue
				}
				if !errors.Is(serr, beads.ErrNotFound) {
					status, code := trackerStatus(serr)
					return fail(status, code, fmt.Sprintf("read bead %s: %v", id, serr))
				}
			}
			if explicitBeadID != "" {
				idx := slices.IndexFunc(matches, func(rec beads.Record) bool { return rec.ID == explicitBeadID })
				if idx < 0 {
					return fail(http.StatusNotFound, "bead-not-found", fmt.Sprintf("read bead %s: %v", explicitBeadID, beads.ErrNotFound))
				}
				return prReadyBeadResolution{bead: matches[idx], candidates: matches, hasBead: true}, true
			}
		}
		switch len(matches) {
		case 0:
			return deny("bead-required", fmt.Sprintf("no bead matches branch %q; pass beadId explicitly", headRef))
		case 1:
			return prReadyBeadResolution{bead: matches[0], candidates: matches, hasBead: true}, true
		default:
			ids := make([]string, len(matches))
			for i, m := range matches {
				ids[i] = m.ID
			}
			return deny("bead-ambiguous", fmt.Sprintf("branch %q matches multiple beads (%s); pass beadId explicitly", headRef, strings.Join(ids, ", ")))
		}
	}
	if explicitBeadID != "" {
		rec, ok := showBead(explicitBeadID)
		if !ok {
			return prReadyBeadResolution{}, false
		}
		return prReadyBeadResolution{bead: rec, candidates: []beads.Record{rec}, hasBead: true}, true
	}
	return prReadyBeadResolution{}, true
}

var errBeadLookupTruncated = errors.New("bead lookup truncated at tracker list limit")

// schedSlugQueryTerm picks a case-insensitive query substring guaranteed to
// appear in every bead ID whose worktrees.Slugify equals slug (or matches slug
// case-insensitively). Slugify lowercases and collapses non-alphanumeric runs
// to '-', so every alphanumeric segment of slug appears verbatim in any
// matching ID; choosing the longest segment (breaking ties toward later
// segments, where bead hashes live) minimizes unrelated title matches.
func schedSlugQueryTerm(slug string) string {
	best := ""
	for i := 0; i < len(slug); {
		if !isASCIIAlnum(slug[i]) {
			i++
			continue
		}
		j := i + 1
		for j < len(slug) && isASCIIAlnum(slug[j]) {
			j++
		}
		if j-i >= len(best) {
			best = slug[i:j]
		}
		i = j
	}
	if best == "" {
		return strings.ToLower(slug)
	}
	return strings.ToLower(best)
}

func isASCIIAlnum(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func listBeadsForSchedSlug(br BeadReader, slug string) ([]beads.Record, error) {
	recs, err := br.List(doltbeads.ListFilter{
		Statuses: []string{"all"},
		Query:    schedSlugQueryTerm(slug),
		Limit:    doltbeads.ListMaxLimit,
	})
	if err != nil {
		return nil, err
	}
	if len(recs) >= doltbeads.ListMaxLimit {
		return nil, errBeadLookupTruncated
	}
	var matches []beads.Record
	for _, rec := range recs {
		if beadMatchesSchedSlug(rec.ID, slug) {
			matches = append(matches, rec)
		}
	}
	return matches, nil
}

func repoShortName(repo hubstore.Repo) string {
	name := strings.TrimSpace(cmp.Or(repo.RepoName, repo.HubRepoID))
	if i := strings.LastIndex(name, "/"); i >= 0 && i+1 < len(name) {
		return name[i+1:]
	}
	return name
}

func prReadyApprovalID(hubRepoID string, number int, headSHA string) string {
	sum := sha256.Sum256([]byte(hubRepoID + "\x00" + strconv.Itoa(number) + "\x00" + strings.ToLower(strings.TrimSpace(headSHA))))
	return "pr-ready-" + hex.EncodeToString(sum[:])[:16]
}

// checkPRReadyApproval enforces the gate:draft-pr human approval requirement
// (and validates any explicit approvalId). When no card exists for a gated PR
// at its current head, it opens a pending card and answers 409 approval-required.
func (s *Server) checkPRReadyApproval(
	w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo,
	pr supervisorforge.PRSummary, bead beads.Record, hasBead bool,
	body prReadyRequest, gated bool, ev AuditEvent, detail map[string]any,
) (string, bool) {
	targetRef := fmt.Sprintf("#%d", pr.Number)
	denyMismatch := func(msg string) (string, bool) {
		detail["refusalCode"] = "approval-mismatch"
		s.deny(w, r, ev, http.StatusConflict, "approval-mismatch", msg)
		return "", false
	}
	denyRequired := func(card hubstore.Approval, msg string) (string, bool) {
		detail["refusalCode"] = "approval-required"
		detail["approvalId"] = card.ApprovalID
		detail["approval"] = card.Status
		ev.Outcome, ev.Reason = AuditDenied, cmp.Or(ev.Reason, msg)
		s.auditBestEffort(r, ev)
		writeJSON(w, http.StatusConflict, struct {
			Error      string `json:"error"`
			Message    string `json:"message"`
			ApprovalID string `json:"approvalId"`
			Approval   string `json:"approval"`
		}{"approval-required", msg, card.ApprovalID, card.Status})
		return "", false
	}

	var card hubstore.Approval
	if body.ApprovalID != "" {
		got, err := st.GetApproval(r.Context(), body.ApprovalID)
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotFound):
			return denyMismatch("no such approval: " + body.ApprovalID)
		case err != nil:
			detail["refusalCode"] = "internal"
			s.failInternal(w, r, ev, err)
			return "", false
		}
		if got.HubRepoID != repo.HubRepoID {
			return denyMismatch("no such approval: " + body.ApprovalID)
		}
		if got.Kind != approvalKindPRReady || got.TargetRef != targetRef {
			return denyMismatch(fmt.Sprintf("approval %s does not cover %s %s", got.ApprovalID, approvalKindPRReady, targetRef))
		}
		var det prReadyApprovalDetails
		if err := json.Unmarshal([]byte(got.DetailsJSON), &det); err != nil ||
			det.PRNumber != pr.Number || det.HeadSHA == "" || !strings.EqualFold(det.HeadSHA, pr.HeadSHA) {
			return denyMismatch(fmt.Sprintf("approval %s is not pinned to #%d at %s", got.ApprovalID, pr.Number, pr.HeadSHA))
		}
		if hasBead && det.BeadID != "" && det.BeadID != bead.ID {
			return denyMismatch(fmt.Sprintf("approval %s is for bead %s, not %s", got.ApprovalID, det.BeadID, bead.ID))
		}
		card = got
	} else {
		cardID := prReadyApprovalID(repo.HubRepoID, pr.Number, pr.HeadSHA)
		got, err := st.GetApproval(r.Context(), cardID)
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotFound):
			det := prReadyApprovalDetails{
				PRNumber: pr.Number,
				HeadSHA:  pr.HeadSHA,
				Reason:   body.Reason,
			}
			if hasBead {
				det.BeadID = bead.ID
			}
			rawDet, _ := json.Marshal(det)
			shortSHA := pr.HeadSHA
			if len(shortSHA) > 12 {
				shortSHA = shortSHA[:12]
			}
			created, perr := st.PutApproval(r.Context(), hubstore.Approval{
				ApprovalID:  cardID,
				HubRepoID:   repo.HubRepoID,
				Kind:        approvalKindPRReady,
				TargetRef:   targetRef,
				Summary:     fmt.Sprintf("Mark PR #%d ready for review at %s", pr.Number, shortSHA),
				DetailsJSON: string(rawDet),
				CreatedAt:   s.auth.now(),
			})
			switch {
			case errors.Is(perr, hubstore.ErrApprovalExists):
				got, err = st.GetApproval(r.Context(), cardID)
				if err != nil {
					detail["refusalCode"] = "internal"
					s.failInternal(w, r, ev, err)
					return "", false
				}
				card = got
			case perr != nil:
				detail["refusalCode"] = "internal"
				s.failInternal(w, r, ev, perr)
				return "", false
			default:
				s.publish(ChangeApprovals, repo.HubRepoID)
				card = created
			}
		case err != nil:
			detail["refusalCode"] = "internal"
			s.failInternal(w, r, ev, err)
			return "", false
		default:
			card = got
		}
	}

	if card.Status == hubstore.ApprovalApproved && !blanketSettledCard(card) && card.DecidedBy != "" {
		return card.ApprovalID, true
	}
	if !gated {
		return denyRequired(card, fmt.Sprintf("approval %s is %s, not approved by a person", card.ApprovalID, card.Status))
	}
	return denyRequired(card, fmt.Sprintf("#%d carries gate:draft-pr and requires a human decision on approval %s (status: %s)", pr.Number, card.ApprovalID, card.Status))
}

// ---- release train ----

// handleReleaseTrain serves GET /api/v1/repos/{repoId}/release-train: the
// mode, holds and, when the forge is configured, the held non-dependency PRs
// and pending dependency-update PRs hydrated from one ListOpenPRs and one
// ListPRSyncStates query.
func (s *Server) handleReleaseTrain(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	out := s.newReleaseTrainView(rt)
	renovateHeld, renovateHoldReason, err := s.checkRenovateRolloutHold(r.Context(), st, repo, rt)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	if rt.ReleaseHold && !renovateHeld {
		renovateHeld = true
		renovateHoldReason = "release hold is active"
		if reason := strings.TrimSpace(rt.HoldReason); reason != "" {
			renovateHoldReason += " (" + reason + ")"
		}
	}
	out.RenovateRolloutHold = &renovateHeld
	out.RenovateRolloutHoldReason = renovateHoldReason
	if s.opts.PullRequests != nil {
		syncStates, err := syncStatesByPR(r.Context(), st, repo.HubRepoID)
		if err != nil {
			s.writeInternal(w, err)
			return
		}
		timeout := s.opts.ReleaseTrainPRTimeout
		if timeout <= 0 {
			timeout = defaultReleaseTrainPRTimeout
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		open, err := s.opts.PullRequests.ListOpenPRs(ctx, repo)
		if err != nil {
			out.PRsError = err.Error()
		}
		deps := s.depMatcher()
		for _, pr := range open {
			var syncPtr *hubstore.PRSyncState
			if row, ok := syncStates[pr.Number]; ok {
				syncPtr = &row
			}
			v := newPRView(pr, rt, deps, syncPtr)
			if v.IsDependency {
				out.DependencyPRs = append(out.DependencyPRs, v)
			} else if !v.MergeAllowed {
				out.HeldPRs = append(out.HeldPRs, v)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

const maxReleaseTrainCASAttempts = 5

func laterThan(now, prev time.Time) time.Time {
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if !prev.IsZero() && !now.After(prev) {
		return prev.UTC().Add(time.Microsecond)
	}
	return now
}

// openWindow moves rt to accepting-capabilities and approves its pending
// release-train cards (the capability-window prompt). While either hold is
// set, updated_by stays the hold's author so a run's hold never reads as a
// person's.
func (s *Server) openWindow(ctx context.Context, st hubstore.Store, rt hubstore.ReleaseTrain, by, note string) (hubstore.ReleaseTrain, error) {
	now := s.auth.now()
	pending, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: rt.HubRepoID, Status: hubstore.ApprovalPending, Kind: approvalKindReleaseTrain})
	if err != nil {
		return rt, err
	}
	for _, a := range pending {
		err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: a.ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: by, Note: note, Now: now})
		if err != nil && !errors.Is(err, hubstore.ErrApprovalNotPending) {
			return rt, err
		}
	}
	hubRepoID := rt.HubRepoID
	for attempt := 0; attempt < maxReleaseTrainCASAttempts; attempt++ {
		if attempt > 0 {
			rt, err = releaseTrain(ctx, st, hubRepoID)
			if err != nil {
				return rt, err
			}
		}
		expectedUpdatedAt := rt.UpdatedAt
		rt.Mode, rt.PromptApprovalID, rt.UpdatedAt = hubstore.ModeAcceptingCapabilities, "", laterThan(s.auth.now(), expectedUpdatedAt)
		if !rt.DeployHold && !rt.ReleaseHold {
			rt.UpdatedBy, rt.HoldReason = by, ""
		}
		err = st.UpsertReleaseTrainIfUpdatedAt(ctx, rt, expectedUpdatedAt)
		if errors.Is(err, hubstore.ErrReleaseTrainConflict) {
			continue
		}
		if err != nil {
			return rt, err
		}
		s.publish(ChangeReleaseTrain, rt.HubRepoID)
		if len(pending) > 0 {
			s.publish(ChangeApprovals, rt.HubRepoID)
		}
		return rt, nil
	}
	return rt, hubstore.ErrReleaseTrainConflict
}

type releaseTrainOpenRequest struct {
	Note string `json:"note"`
}

// handleReleaseTrainOpen serves POST /api/v1/repos/{repoId}/release-train/open
// (human only): patch-only becomes accepting-capabilities and the pending
// capability-window prompt is approved.
func (s *Server) handleReleaseTrainOpen(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleaseTrainOpen)
	if !ok {
		return
	}
	var body releaseTrainOpenRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	if len(body.Note) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseTrainOpen, Target: repo.HubRepoID, Reason: body.Note}
	unlock := s.lockReleaseState(repo.HubRepoID)
	defer unlock()
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	ev.Detail = map[string]any{"from": rt.Mode}
	rt, err = s.openWindow(r.Context(), st, rt, actor(r), body.Note)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	s.succeed(w, r, ev, http.StatusOK, s.newReleaseTrainView(rt))
}

type releaseTrainHoldsRequest struct {
	DeployHold  *bool `json:"deployHold"`
	ReleaseHold *bool `json:"releaseHold"`
	// PatchOnly true enters patch-only manually; opening the window again
	// is release-train/open.
	PatchOnly *bool  `json:"patchOnly"`
	Reason    string `json:"reason"`
}

// handleReleaseTrainHolds serves POST
// /api/v1/repos/{repoId}/release-train/holds (human only): set or clear
// deploy_hold and release_hold, or enter patch-only, with a reason.
func (s *Server) handleReleaseTrainHolds(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleaseTrainHold)
	if !ok {
		return
	}
	var body releaseTrainHoldsRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	switch {
	case body.DeployHold == nil && body.ReleaseHold == nil && body.PatchOnly == nil:
		writeError(w, http.StatusBadRequest, "bad-request", "set deployHold, releaseHold or patchOnly")
		return
	case body.PatchOnly != nil && !*body.PatchOnly:
		writeError(w, http.StatusBadRequest, "bad-request", "patchOnly can only be entered here; open the capability window with release-train/open")
		return
	case len(body.Reason) > maxActionReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseTrainHold, Target: repo.HubRepoID, Reason: body.Reason,
		Detail: map[string]any{"deployHold": body.DeployHold, "releaseHold": body.ReleaseHold, "patchOnly": body.PatchOnly}}
	unlock := s.lockReleaseState(repo.HubRepoID)
	defer unlock()
	var (
		rt          hubstore.ReleaseTrain
		prevHold    bool
		prevReason  string
		prevRelease bool
		saved       bool
	)
	for attempt := 0; attempt < maxReleaseTrainCASAttempts; attempt++ {
		var err error
		rt, err = releaseTrain(r.Context(), st, repo.HubRepoID)
		if err != nil {
			s.failInternal(w, r, ev, err)
			return
		}
		expectedUpdatedAt := rt.UpdatedAt
		prevHold, prevReason, prevRelease = rt.DeployHold, rt.HoldReason, rt.ReleaseHold
		if body.DeployHold != nil {
			rt.DeployHold = *body.DeployHold
		}
		if body.ReleaseHold != nil {
			rt.ReleaseHold = *body.ReleaseHold
		}
		if body.PatchOnly != nil {
			rt.Mode = hubstore.ModePatchOnly
		}
		switch {
		case body.Reason != "":
			rt.HoldReason = body.Reason
		case !rt.DeployHold && !rt.ReleaseHold && rt.Mode != hubstore.ModePatchOnly:
			rt.HoldReason = ""
		}
		// A release hold a person sets or changes has no run-scoped exception
		// (design §9): the call clears hold_run_id and makes the person the
		// row's author, in one write so a failure leaves no exception behind.
		// A call that does not change release_hold (e.g. deploy_hold or
		// patchOnly:true) while a release run holds the train leaves the run's
		// hold its own (hold_run_id and updated_by kept; the person is
		// audited), so the run's rollback is not stopped as if a person held it
		// (lotan-cxpa7.25 N4). The row's hold_reason stays the run's too; the
		// person's reason is kept in their audit event.
		// With release control off the route is as before it: every call makes
		// the hold the person's.
		holdRunID, err := st.GetReleaseTrainHoldRunID(r.Context(), repo.HubRepoID)
		if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
			s.failInternal(w, r, ev, err)
			return
		}
		runsHold := s.releaseControlEnabled(repo) && prevRelease && holdRunID != "" && body.ReleaseHold == nil
		if runsHold {
			rt.HoldReason = prevReason
		} else {
			holdRunID, rt.UpdatedBy = "", actor(r)
		}
		rt.UpdatedAt = laterThan(s.auth.now(), expectedUpdatedAt)
		err = st.UpsertReleaseTrainRunHoldIfUpdatedAt(r.Context(), rt, holdRunID, expectedUpdatedAt)
		if errors.Is(err, hubstore.ErrReleaseTrainConflict) {
			continue
		}
		if err != nil {
			s.failInternal(w, r, ev, err)
			return
		}
		saved = true
		break
	}
	if !saved {
		s.failInternal(w, r, ev, hubstore.ErrReleaseTrainConflict)
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	if rt.DeployHold != prevHold || (rt.DeployHold && rt.HoldReason != prevReason) || rt.ReleaseHold != prevRelease {
		s.DeployHoldChanged(context.WithoutCancel(r.Context()), repo.HubRepoID)
	}
	s.succeed(w, r, ev, http.StatusOK, s.newReleaseTrainView(rt))
}

// DeployHoldChanged tells the dashboard (SSE deploy-auth) and hubRepoID's
// connected workers (DeployAuthState) that the deploy_hold or release_hold a
// blanket deploy authorization is evaluated against changed.
func (s *Server) DeployHoldChanged(ctx context.Context, hubRepoID string) {
	s.publish(ChangeDeployAuth, hubRepoID)
	s.svc.BroadcastDeployAuth(ctx, hubRepoID)
}

// ---- deploy ----

type deployRequest struct {
	// Adapter names a trusted [deploy.adapters.<name>] of the server config.
	Adapter string `json:"adapter"`
	// BeadID is the deploy bead; with Adapter it identifies the deploy's
	// approval card (target_ref is the bead, else the adapter).
	BeadID string `json:"beadId"`
	// ChangedFiles are the repo-relative paths the deploy ships, for the
	// blast-radius check.
	ChangedFiles []string `json:"changedFiles"`
	// ApprovalID names the approval card explicitly; otherwise the newest
	// deploy card of the target is used.
	ApprovalID string `json:"approvalId"`
	// DeploySHA is the commit the deploy ships and PreviousSHA the one it
	// replaces; the adapter's verify_command, soak window and
	// rollback_command act on them. An unset PreviousSHA falls back to the
	// last healthy soak's commit.
	DeploySHA   string `json:"deploySha"`
	PreviousSHA string `json:"previousSha"`
	// PreflightVault adds per-request Vault pre-flight checks on top of any
	// adapter- and repo-level declarative checks.
	PreflightVault []hubdeploy.VaultPreflightSpec `json:"preflightVault,omitempty"`
}

type deployResponse struct {
	Adapter     string   `json:"adapter"`
	ExitCode    int      `json:"exitCode"`
	TimedOut    bool     `json:"timedOut"`
	Stdout      string   `json:"stdout"`
	Stderr      string   `json:"stderr"`
	Truncated   bool     `json:"truncated"`
	DurationMs  int64    `json:"durationMs"`
	Dangerous   bool     `json:"dangerous"`
	BlastPaths  []string `json:"blastMatches"`
	ApprovalID  string   `json:"approvalId,omitempty"`
	BlastReason string   `json:"blastCallout,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// PostDeploy is the adapter's post-deploy verification and soak, set when
	// the adapter declares a verify_command or a soak_window.
	PostDeploy *postDeployView `json:"postDeploy,omitempty"`
	// Preflight carries the non-secret Vault pre-flight results when pre-flight
	// ran for this deploy.
	Preflight []hubdeploy.VaultPreflightResult `json:"preflight,omitempty"`
}

func newDeployResponse(res hubdeploy.Result, approvalID string) deployResponse {
	return deployResponse{
		Adapter: res.Adapter, ExitCode: res.ExitCode, TimedOut: res.TimedOut, Stdout: res.Stdout, Stderr: res.Stderr,
		Truncated: res.Truncated, DurationMs: res.Duration.Milliseconds(), Dangerous: res.BlastRadius.Dangerous,
		BlastPaths: res.BlastRadius.Matches, BlastReason: res.BlastRadius.Callout, ApprovalID: approvalID,
		Preflight: res.Preflight,
	}
}

// deployApproval finds the approval card governing a deploy: the named one,
// else the newest non-withdrawn deploy card of target and adapter. ok=false
// means none exists.
func deployApproval(ctx context.Context, st hubstore.Store, hubRepoID, target, adapter, approvalID string) (hubstore.Approval, bool, error) {
	if approvalID != "" {
		a, err := st.GetApproval(ctx, approvalID)
		if err != nil {
			return hubstore.Approval{}, false, err
		}
		return a, true, nil
	}
	list, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: hubRepoID, Kind: approvalKindDeploy})
	if err != nil {
		return hubstore.Approval{}, false, err
	}
	for i := len(list) - 1; i >= 0; i-- {
		a := list[i]
		if a.TargetRef != target || a.Status == hubstore.ApprovalWithdrawn {
			continue
		}
		if recorded := approvalAdapter(a); recorded != "" && recorded != adapter {
			continue
		}
		return a, true, nil
	}
	return hubstore.Approval{}, false, nil
}

// deployRejected reports whether an operator explicitly rejected the deploy:
// the cited card (state) is rejected, or, when the supervisor named an
// approvalID, the newest non-withdrawn deploy card of target and adapter is.
// Citing an older card never sidesteps a newer rejection.
func deployRejected(ctx context.Context, st hubstore.Store, hubRepoID, target, adapter string, state hubdeploy.ApprovalState, approvalID string) (bool, error) {
	if state == hubdeploy.ApprovalRejected {
		return true, nil
	}
	if approvalID == "" {
		return false, nil
	}
	newest, found, err := deployApproval(ctx, st, hubRepoID, target, adapter, "")
	if err != nil {
		return false, err
	}
	return found && newest.Status == hubstore.ApprovalRejected, nil
}

// approvalAdapter is the deploy adapter recorded on a deploy approval card,
// or "" when none is recorded.
func approvalAdapter(a hubstore.Approval) string {
	var d struct {
		Adapter string `json:"adapter"`
	}
	if a.DetailsJSON == "" || json.Unmarshal([]byte(a.DetailsJSON), &d) != nil {
		return ""
	}
	return d.Adapter
}

// approvalCommit is the commit SHA recorded on a deploy approval card, or ""
// when none is recorded.
func approvalCommit(a hubstore.Approval) string {
	var d struct {
		Commit string `json:"commit"`
	}
	if a.DetailsJSON == "" || json.Unmarshal([]byte(a.DetailsJSON), &d) != nil {
		return ""
	}
	return strings.TrimSpace(d.Commit)
}

// commitSHAsMatch reports whether two commit SHAs match by case-insensitive
// prefix (so a short SHA matches its full SHA in either direction).
func commitSHAsMatch(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if len(a) > len(b) {
		a, b = b, a
	}
	return a != "" && strings.HasPrefix(b, a)
}

func isCommitNotOnDefaultBranch(err error) bool {
	return errors.Is(err, hubcloseout.ErrCommitNotOnDefaultBranch) || errors.Is(err, hubdeploy.ErrCommitNotOnDefaultBranch)
}

// checkCallerPreviousSHA validates a caller-supplied previousSha rollback
// target for hex commit syntax and default-branch ancestry, refusing and
// auditing denied for every identity. Server-derived targets bypass this.
func (s *Server) checkCallerPreviousSHA(w http.ResponseWriter, r *http.Request, repo hubstore.Repo, ev AuditEvent, sha string) bool {
	if !hubcloseout.IsValidCommitSHA(sha) {
		s.deny(w, r, ev, http.StatusBadRequest, "bad-request", "previousSha must be a 7-40 hex commit SHA")
		return false
	}
	if s.opts.DeployCommitCheck == nil {
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "no deploy commit verifier is configured on this hub")
		return false
	}
	if err := s.opts.DeployCommitCheck(r.Context(), repo, sha); err != nil {
		if isCommitNotOnDefaultBranch(err) {
			s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", err.Error())
			return false
		}
		s.fail(w, r, ev, http.StatusBadGateway, "git-error", err.Error())
		return false
	}
	return true
}

// deployApprovalMatches reports whether approval a governs a deploy of
// adapter for target in hubRepoID.
func deployApprovalMatches(a hubstore.Approval, hubRepoID, target, adapter string) bool {
	if a.HubRepoID != hubRepoID || a.Kind != approvalKindDeploy || a.TargetRef != target {
		return false
	}
	recorded := approvalAdapter(a)
	return recorded == "" || recorded == adapter
}

// handleDeploy serves POST /api/v1/repos/{repoId}/deploy: run one trusted
// server-config deploy adapter. It is refused 409 while deploy_hold is set,
// or while the deploy needs approval (adapter require_approval or a
// high-blast-radius change) and neither its card is approved nor a live
// blanket deploy authorization covers it; a deploy refused for want of any
// card opens a pending one for a human to decide. deploy_hold and the blanket
// grant are both re-read live immediately before the executor runs, and an
// explicitly rejected card is never overridden by a blanket grant.
func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionDeploy)
	if !ok {
		return
	}
	var body deployRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Adapter, body.BeadID = strings.TrimSpace(body.Adapter), strings.TrimSpace(body.BeadID)
	body.DeploySHA, body.PreviousSHA = strings.TrimSpace(body.DeploySHA), strings.TrimSpace(body.PreviousSHA)
	if body.Adapter == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "adapter is required")
		return
	}
	if body.DeploySHA != "" && !hubcloseout.IsValidCommitSHA(body.DeploySHA) {
		writeError(w, http.StatusBadRequest, "bad-request", "deploySha must be a 7-40 hex commit SHA")
		return
	}
	for i, spec := range body.PreflightVault {
		if err := spec.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("preflightVault[%d]: %v", i, err))
			return
		}
	}
	if s.opts.Deployer == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no deploy executor is configured on this hub")
		return
	}
	if s.opts.DeployCommitCheck == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no deploy commit verifier is configured on this hub")
		return
	}
	target := cmp.Or(body.BeadID, body.Adapter)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDeploy, Target: target}
	detail := map[string]any{"adapter": body.Adapter, "bead": body.BeadID}
	if body.PreviousSHA != "" {
		detail["previousSha"] = body.PreviousSHA
	}
	ev.Detail = detail
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	approval, found, err := deployApproval(r.Context(), st, repo.HubRepoID, target, body.Adapter, strings.TrimSpace(body.ApprovalID))
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotFound):
		s.deny(w, r, ev, http.StatusNotFound, "approval-not-found", "no such approval: "+body.ApprovalID)
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if p, _ := PrincipalFrom(r.Context()); found && approval.HubRepoID != repo.HubRepoID && !p.AllowsRepo("") {
		// A card the caller may not see answers like an unknown id.
		visible, aerr := principalAllowsHubRepo(r, st, approval.HubRepoID)
		switch {
		case aerr != nil:
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", aerr.Error())
			return
		case !visible:
			s.deny(w, r, ev, http.StatusNotFound, "approval-not-found", "no such approval: "+body.ApprovalID)
			return
		}
	}
	switch {
	case found && !deployApprovalMatches(approval, repo.HubRepoID, target, body.Adapter):
		s.deny(w, r, ev, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s is not a deploy approval of adapter %s for %s in %s", approval.ApprovalID, body.Adapter, target, repo.HubRepoID))
		return
	}
	cardCommit := ""
	if found {
		cardCommit = approvalCommit(approval)
	}
	if body.DeploySHA != "" && cardCommit != "" && !commitSHAsMatch(body.DeploySHA, cardCommit) {
		s.deny(w, r, ev, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s is for commit %s, not %s", approval.ApprovalID, cardCommit, body.DeploySHA))
		return
	}
	commit := cmp.Or(body.DeploySHA, cardCommit)
	if commit != "" {
		detail["commit"] = commit
	}
	// held is the first read's hold: the commit check is skipped under it,
	// so the deploy stays refused with deploy-hold even if the hold is
	// lifted before the last read (fail closed: an unverified commit never
	// runs).
	held := rt
	if !held.DeployHold {
		if commit == "" {
			s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", "deploy requires a commit SHA on the default branch")
			return
		}
		if !hubcloseout.IsValidCommitSHA(commit) {
			s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", fmt.Sprintf("invalid commit SHA %q", commit))
			return
		}
		if err := s.opts.DeployCommitCheck(r.Context(), repo, commit); err != nil {
			if isCommitNotOnDefaultBranch(err) {
				s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", err.Error())
				return
			}
			s.fail(w, r, ev, http.StatusBadGateway, "git-error", err.Error())
			return
		}
	}
	if body.PreviousSHA != "" && !s.checkCallerPreviousSHA(w, r, repo, ev, body.PreviousSHA) {
		return
	}
	state := hubdeploy.ApprovalNone
	blanketSettled := false
	if found {
		if blanketSettledCard(approval) {
			// A settled card a person cannot decide defers to the fresh
			// card a refusal opened after it, so retries citing it reuse
			// that one card and a person's decision of it governs.
			successor, ok, err := deploySuccessor(r.Context(), st, repo.HubRepoID, target, body.Adapter, commit, approval)
			if err != nil {
				s.failInternal(w, r, ev, err)
				return
			}
			if ok {
				approval = successor
			}
		}
		state = hubdeploy.ApprovalState(approval.Status)
		detail["approvalId"], detail["approval"] = approval.ApprovalID, approval.Status
		if blanketSettledCard(approval) {
			// A card the deploy flow settled under a blanket grant is no
			// person's approval: it stands only while the grant is live and
			// the bead clears the label guardrail, both re-checked below.
			state = hubdeploy.ApprovalNone
			detail["blanketSettled"] = true
			blanketSettled = true
		}
	}
	rejected, err := deployRejected(r.Context(), st, repo.HubRepoID, target, body.Adapter, state, strings.TrimSpace(body.ApprovalID))
	if err != nil {
		s.failInternal(w, r, ev, err) // never echo database error text
		return
	}
	// A person's approval needs no blanket grant, so its deploy skips the
	// grant's tracker reads. Otherwise, when a grant is live now, vet it
	// first: those reads may wait on a slow tracker, so the hold and the
	// grant that decide the deploy are read again after them, below.
	blanketChecked, blanketWhy := false, ""
	if state != hubdeploy.ApprovalApproved {
		pre, err := s.liveBlanketGrant(r.Context(), st, repo.HubRepoID, rejected)
		if err != nil {
			s.failInternal(w, r, ev, err)
			return
		}
		if pre != nil {
			// A blanket grant never stands in for a person on a guarded
			// bead, nor for one another bead's guarded or rejected card
			// holds back.
			blanketWhy, err = s.blanketGuardrail(r.Context(), st, repo, body, commit)
			if err != nil {
				s.failInternal(w, r, ev, err) // never echo database error text
				return
			}
			blanketChecked = true
		}
	}
	// Release ownership was read before the commit check, which may wait on
	// git: an admin taking ownership meanwhile must still stop this deploy.
	// An unreadable record refuses a non-admin caller (fail closed).
	own, ok = s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}
	// Live reads last, right before the executor: a hold set or a grant
	// revoked since the card settled, or during the reads above, must stop
	// this deploy.
	rt, err = releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	if held.DeployHold && !rt.DeployHold {
		rt = held
	}
	var blanket *hubstore.DeployAuth
	if state != hubdeploy.ApprovalApproved {
		if blanket, err = s.liveBlanketGrant(r.Context(), st, repo.HubRepoID, rejected); err != nil {
			s.failInternal(w, r, ev, err)
			return
		}
	}
	switch {
	case blanket == nil:
	case !blanketChecked:
		// The grant became live after the guardrail reads were skipped:
		// it is not vetted, so it does not apply (fail closed).
		detail["blanketRefused"] = "the grant became active while the deploy was being checked"
		blanket = nil
	case blanketWhy != "":
		detail["blanketRefused"] = blanketWhy
		blanket = nil
	case rt.ReleaseHold:
		// A frozen release train (a person's release_hold, or a release
		// run's freeze after a failed soak) stops unattended deploys too:
		// the grant never deploys around it.
		detail["blanketRefused"] = "release_hold is set"
		blanket = nil
	}
	var repoPreflight []hubdeploy.VaultPreflightSpec
	if s.opts.RepoPreflightVault != nil {
		repoPreflight = s.opts.RepoPreflightVault(repo)
	}
	req := hubdeploy.Request{
		Adapter: body.Adapter, HubRepoID: repo.HubRepoID, Bead: body.BeadID, ChangedFiles: body.ChangedFiles,
		DeployHold: rt.DeployHold, Approval: state, DeploySHA: commit, PreviousDeploySHA: body.PreviousSHA,
		PreflightVault: hubdeploy.MergePreflightSpecs(repoPreflight, body.PreflightVault),
	}
	if blanket != nil {
		req.BlanketAuth, req.BlanketGrantID = true, blanket.GrantID
		if state != hubdeploy.ApprovalApproved && !rt.DeployHold {
			detail["decidedBy"], detail["grantId"] = supervisorflows.DeployDecidedByBlanket, blanket.GrantID
		}
	}
	// When Vault pre-flight runs, re-read live release ownership, deploy_hold,
	// release_hold, and blanket grant right after pre-flight and before token
	// mint / adapter exec. Recheck may only take authority away.
	req.RecheckAuth = func(rctx context.Context) (bool, bool, error) {
		clearBlanket := func() {
			blanket = nil
			delete(detail, "decidedBy")
			delete(detail, "grantId")
		}
		if !isAdmin(r) {
			owner, oerr := st.GetReleaseOwner(rctx, repo.HubRepoID)
			switch {
			case errors.Is(oerr, hubstore.ErrNotFound):
			case oerr != nil:
				clearBlanket()
				return false, false, fmt.Errorf("%w: %w", errDeployRecheckOwnerUnreadable, oerr)
			case owner.OwnerRole == RoleAdmin && !isReleaseOwner(r.Context(), owner):
				clearBlanket()
				return false, false, &deployRecheckOwnerConflictError{owner: owner}
			}
		}
		freshRT, rerr := releaseTrain(rctx, st, repo.HubRepoID)
		if rerr != nil {
			clearBlanket()
			return false, false, fmt.Errorf("%w: %w", errDeployRecheckInternal, rerr)
		}
		if held.DeployHold && !freshRT.DeployHold {
			freshRT = held
		}
		rt = freshRT
		if rt.DeployHold {
			clearBlanket()
			return true, false, nil
		}
		if blanket == nil {
			return false, false, nil
		}
		freshBlanket, berr := s.liveBlanketGrant(rctx, st, repo.HubRepoID, rejected)
		if berr != nil {
			clearBlanket()
			return false, false, fmt.Errorf("%w: %w", errDeployRecheckInternal, berr)
		}
		switch {
		case freshBlanket == nil:
			clearBlanket()
			return false, false, nil
		case rt.ReleaseHold:
			detail["blanketRefused"] = "release_hold is set"
			clearBlanket()
			return false, false, nil
		}
		blanket = freshBlanket
		detail["grantId"] = blanket.GrantID
		return false, true, nil
	}
	res, err := s.opts.Deployer.Execute(r.Context(), req)
	if detail["decidedBy"] == supervisorflows.DeployDecidedByBlanket && blanket != nil && body.BeadID != "" && (err == nil || errors.As(err, new(*hubdeploy.FailedError))) {
		s.attestBlanketDeploy(r.Context(), repo, body, approval, *blanket, res)
	}
	var (
		failed        *hubdeploy.FailedError
		pfErr         *hubdeploy.VaultPreflightError
		ownerConflict *deployRecheckOwnerConflictError
	)
	switch {
	case errors.Is(err, errDeployRecheckInternal):
		s.failInternal(w, r, ev, err)
		return
	case errors.Is(err, errDeployRecheckOwnerUnreadable):
		s.log.Warn("release owner record unreadable", "repo", repo.HubRepoID, "err", err)
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "release owner record is unreadable")
		return
	case errors.As(err, &ownerConflict):
		msg := fmt.Sprintf("release for %s is owned by %s", repo.HubRepoID, ownerConflict.owner.OwnerName)
		if ownerConflict.owner.Note != "" {
			msg += " (" + ownerConflict.owner.Note + ")"
		}
		detail["ownerName"] = ownerConflict.owner.OwnerName
		s.deny(w, r, ev, http.StatusConflict, codeReleaseOwnedByOther, msg)
		return
	case errors.Is(err, hubdeploy.ErrDeployHold):
		msg := "deploy_hold is set for " + repo.HubRepoID
		if rt.HoldReason != "" {
			msg += ": " + rt.HoldReason
		}
		s.deny(w, r, ev, http.StatusConflict, "deploy-hold", msg)
		return
	case isCommitNotOnDefaultBranch(err):
		s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", err.Error())
		return
	case errors.Is(err, hubdeploy.ErrUnknownAdapter):
		s.deny(w, r, ev, http.StatusNotFound, "unknown-adapter", err.Error())
		return
	case errors.Is(err, hubdeploy.ErrApprovalRequired):
		s.deployNeedsApproval(w, r, st, repo, ev, body, commit, target, approval, found && !blanketSettled, res, err)
		return
	case errors.Is(err, hubdeploy.ErrVaultPreflightFailed):
		var results []hubdeploy.VaultPreflightResult
		if errors.As(err, &pfErr) {
			results = pfErr.Results
		}
		if len(results) > 0 {
			detail["preflight"] = results
		}
		ev.Outcome, ev.Reason = AuditDenied, err.Error()
		s.auditBestEffort(r, ev)
		writeJSON(w, http.StatusConflict, struct {
			Error     string                           `json:"error"`
			Message   string                           `json:"message"`
			Preflight []hubdeploy.VaultPreflightResult `json:"preflight,omitempty"`
		}{"vault-preflight-failed", err.Error(), results})
		return
	case errors.As(err, &failed):
		detail["exitCode"], detail["timedOut"] = failed.Result.ExitCode, failed.Result.TimedOut
		ev.Outcome, ev.Reason = AuditFailed, err.Error()
		s.auditBestEffort(r, ev)
		writeJSON(w, http.StatusBadGateway, struct {
			Error   string         `json:"error"`
			Message string         `json:"message"`
			Result  deployResponse `json:"result"`
		}{"deploy-failed", err.Error(), newDeployResponse(failed.Result, approval.ApprovalID)})
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusBadGateway, "deploy-error", err.Error())
		return
	}
	detail["exitCode"], detail["dangerous"] = res.ExitCode, res.BlastRadius.Dangerous
	out := newDeployResponse(res, approval.ApprovalID)
	out.Warnings = own.warnings
	applyOwnerConflictDetail(&ev, own)
	if pd := s.postDeploy(); pd != nil {
		post, perr := pd.Run(r.Context(), PostDeployRequest{
			Adapter: body.Adapter, HubRepoID: repo.HubRepoID, Bead: body.BeadID,
			DeploySHA: commit, PreviousSHA: body.PreviousSHA,
		})
		out.PostDeploy = newPostDeployView(post)
		if post.Configured {
			detail["soakId"], detail["soakStatus"] = post.Soak.SoakID, post.Soak.Status
			s.publish(ChangeDefects, repo.HubRepoID)
		}
		if post.VerifyFailed && s.opts.Defects != nil {
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(r.Context()), regressionTimeout)
			if derr := s.opts.Defects.DeployRegression(dctx, repo.HubRepoID, post.Soak, post.Reason); derr != nil {
				s.log.Warn("defects flow was not told of the failed deploy", "soak", post.Soak.SoakID, "err", derr)
			}
			dcancel()
		}
		switch {
		case perr != nil:
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", "post-deploy: "+perr.Error())
			return
		case post.VerifyFailed:
			code, msg := "deploy-rolled-back", "the deploy was rolled back after its smoke check failed; holds are set"
			if post.RollbackFailed {
				code, msg = "rollback-failed", "the smoke check failed and the rollback did not leave a verified runtime; holds are set"
			}
			ev.Outcome, ev.Reason = AuditFailed, post.Reason
			s.auditBestEffort(r, ev)
			writeJSON(w, http.StatusBadGateway, struct {
				Error   string `json:"error"`
				Message string `json:"message"`
				deployResponse
			}{code, msg, out})
			return
		}
	}
	if body.BeadID != "" {
		if bw, berr := s.beadWriter(repo); berr == nil {
			msg := fmt.Sprintf("lotan-server deployed adapter %s (%s)", body.Adapter, res.Duration.Round(time.Second))
			if detail["decidedBy"] == supervisorflows.DeployDecidedByBlanket && blanket != nil {
				msg += fmt.Sprintf(" under blanket deploy authorization (grant %s)", blanket.GrantID)
			}
			if nerr := bw.Note(body.BeadID, msg); nerr != nil {
				s.log.Warn("deploy bead note failed", "bead", body.BeadID, "err", nerr)
			}
		}
	}
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.succeed(w, r, ev, http.StatusOK, out)
}

// errDeployRecheckInternal wraps a store read error from post-preflight auth
// recheck so handleDeploy answers HTTP 500 via failInternal without echoing
// database error text.
var errDeployRecheckInternal = errors.New("deploy auth recheck internal error")

// errDeployRecheckOwnerUnreadable wraps a release-owner read error for a
// non-admin caller during post-preflight auth recheck (HTTP 503).
var errDeployRecheckOwnerUnreadable = errors.New("release owner record is unreadable")

// deployRecheckOwnerConflictError records that an admin took release ownership
// during Vault pre-flight while a non-admin caller was deploying (HTTP 409).
type deployRecheckOwnerConflictError struct {
	owner hubstore.ReleaseOwner
}

func (e *deployRecheckOwnerConflictError) Error() string {
	msg := fmt.Sprintf("release is owned by %s", e.owner.OwnerName)
	if e.owner.Note != "" {
		msg += " (" + e.owner.Note + ")"
	}
	return msg
}

// blanketSettledCard reports whether a is a deploy card the deploy flow
// approved under a blanket grant rather than a person's decision.
func blanketSettledCard(a hubstore.Approval) bool {
	return a.Status == hubstore.ApprovalApproved && a.DecidedBy == ActorHubSupervisor &&
		supervisorflows.IsBlanketApprovalNote(a.DecisionNote)
}

// approvalLister lists hub_approvals rows oldest first.
type approvalLister interface {
	ListApprovals(ctx context.Context, f hubstore.ApprovalFilter) ([]hubstore.Approval, error)
}

// DeploySuccessor finds the card that supersedes the blanket-settled deploy
// card settled for the server-hosted DeployRunner, as the deploy route does:
// the newest non-withdrawn deploy card of target, adapter and commit listed
// after settled that is not itself settled under a grant. ok=false means none
// exists, and settled still governs.
func DeploySuccessor(ctx context.Context, st approvalLister, hubRepoID, target, adapter, commit string, settled hubstore.Approval) (hubstore.Approval, bool, error) {
	successor, ok, err := deploySuccessor(ctx, st, hubRepoID, target, adapter, commit, settled)
	if err != nil || !ok || blanketSettledCard(successor) {
		return hubstore.Approval{}, false, err
	}
	return successor, true, nil
}

// deploySuccessor finds the card that supersedes a blanket-settled deploy
// card: the newest non-withdrawn deploy card of target, adapter and commit
// listed after settled. ok=false means none exists yet.
func deploySuccessor(ctx context.Context, st approvalLister, hubRepoID, target, adapter, commit string, settled hubstore.Approval) (hubstore.Approval, bool, error) {
	list, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: hubRepoID, Kind: approvalKindDeploy})
	if err != nil {
		return hubstore.Approval{}, false, err
	}
	after := slices.IndexFunc(list, func(a hubstore.Approval) bool { return a.ApprovalID == settled.ApprovalID })
	if after < 0 {
		return hubstore.Approval{}, false, nil
	}
	for i := len(list) - 1; i > after; i-- {
		a := list[i]
		if a.TargetRef != target || a.Status == hubstore.ApprovalWithdrawn || !commitSHAsMatch(commit, approvalCommit(a)) {
			continue
		}
		if recorded := approvalAdapter(a); recorded != "" && recorded != adapter {
			continue
		}
		return a, true, nil
	}
	return hubstore.Approval{}, false, nil
}

// deployNeedsApproval answers a deploy refused for want of approval: 409,
// opening a pending card when found is false (the target has no card yet, or
// its governing card was settled under a blanket grant and so cannot be
// decided by a person).
func (s *Server) deployNeedsApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, ev AuditEvent,
	body deployRequest, commit, target string, approval hubstore.Approval, found bool, res hubdeploy.Result, cause error,
) {
	if !found {
		opened, ok := s.openDeployCard(w, r, st, repo, ev, body, commit, target, approval, res)
		if !ok {
			return
		}
		approval = opened
	}
	ev.Outcome, ev.Reason = AuditDenied, cause.Error()
	if m, ok := ev.Detail.(map[string]any); ok {
		m["approvalId"], m["approval"] = approval.ApprovalID, approval.Status
	}
	s.auditBestEffort(r, ev)
	writeJSON(w, http.StatusConflict, struct {
		Error      string `json:"error"`
		Message    string `json:"message"`
		ApprovalID string `json:"approvalId"`
		Approval   string `json:"approval"`
	}{"approval-required", cause.Error(), approval.ApprovalID, approval.Status})
}

// openDeployCard returns the pending card a deploy refused for want of
// approval names. When the refused card was settled under a blanket grant,
// it reuses a fresh card a concurrent retry opened after it; otherwise it
// opens one. ok=false means it already answered 500.
func (s *Server) openDeployCard(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, ev AuditEvent,
	body deployRequest, commit, target string, settled hubstore.Approval, res hubdeploy.Result,
) (hubstore.Approval, bool) {
	// Serialize find-then-open so concurrent retries past the same settled
	// card open one fresh card; held only across the store list and put.
	s.deployCardMu.Lock()
	defer s.deployCardMu.Unlock()
	if blanketSettledCard(settled) {
		successor, ok, err := deploySuccessor(r.Context(), st, repo.HubRepoID, target, body.Adapter, commit, settled)
		if err != nil {
			s.failInternal(w, r, ev, err)
			return hubstore.Approval{}, false
		}
		if ok && !blanketSettledCard(successor) {
			return successor, true
		}
	}
	details, _ := json.Marshal(map[string]any{
		"adapter": body.Adapter, "bead": body.BeadID, "commit": commit, "changedFiles": body.ChangedFiles,
		"dangerous": res.BlastRadius.Dangerous, "callout": res.BlastRadius.Callout,
	})
	created, err := st.PutApproval(r.Context(), hubstore.Approval{
		HubRepoID: repo.HubRepoID, Kind: approvalKindDeploy, TargetRef: target,
		Summary: fmt.Sprintf("Deploy %s for %s", body.Adapter, target), DetailsJSON: string(details), CreatedAt: s.auth.now(),
	})
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", "deploy needs approval and no approval card could be opened: "+err.Error())
		return hubstore.Approval{}, false
	}
	s.publish(ChangeApprovals, repo.HubRepoID)
	return created, true
}

// ---- approvals ----

// principalAllowsHubRepo reports whether r's principal may act for the hub
// repository hubRepoID, resolved to its owner/repo name. A wildcard scope
// allows every id; otherwise an unknown repository is refused (fail closed,
// no existence oracle).
func principalAllowsHubRepo(r *http.Request, st hubstore.Store, hubRepoID string) (bool, error) {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		return false, nil
	}
	if p.AllowsRepo("") {
		return true, nil
	}
	if st == nil || hubRepoID == "" {
		// No store to resolve it, or a row without a repository: only an
		// all-repo token sees it.
		return false, nil
	}
	repo, err := st.GetRepo(r.Context(), hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return p.AllowsRepo(repo.RepoName), nil
}

// hubRepoScope returns a filter for list routes keyed by hub_repo_id: it
// reports whether r's principal may see rows of a hub repository, resolving
// each repository once. A lookup error hides the rows (fail closed).
func hubRepoScope(r *http.Request, st hubstore.Store) func(hubRepoID string) bool {
	verdicts := map[string]bool{}
	return func(hubRepoID string) bool {
		ok, seen := verdicts[hubRepoID]
		if !seen {
			var err error
			ok, err = principalAllowsHubRepo(r, st, hubRepoID)
			ok = ok && err == nil
			verdicts[hubRepoID] = ok
		}
		return ok
	}
}

var approvalStatuses = []string{hubstore.ApprovalPending, hubstore.ApprovalApproved, hubstore.ApprovalRejected, hubstore.ApprovalWithdrawn}

// handleApprovalList serves GET /api/v1/approvals?hub_repo_id=&status=&kind=,
// filtered to the cards whose repository the caller's token allows.
func (s *Server) handleApprovalList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	f := hubstore.ApprovalFilter{HubRepoID: q.Get("hub_repo_id"), Status: q.Get("status"), Kind: q.Get("kind")}
	if f.Status != "" && !slices.Contains(approvalStatuses, f.Status) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown approval status %q", f.Status))
		return
	}
	list, err := st.ListApprovals(r.Context(), f)
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	allowed := hubRepoScope(r, st)
	inFlight := releaseInFlightCache(r.Context(), st)
	out := struct {
		Approvals []approvalView `json:"approvals"`
	}{Approvals: make([]approvalView, 0, len(list))}
	for _, a := range list {
		if !allowed(a.HubRepoID) {
			continue
		}
		v := newApprovalView(a)
		applyApprovalQueued(&v, a, inFlight)
		out.Approvals = append(out.Approvals, v)
	}
	writeJSON(w, http.StatusOK, out)
}

type approvalDecideRequest struct {
	// Decision is approve or reject.
	Decision string `json:"decision"`
	Note     string `json:"note"`
}

// handleApprovalDecide serves POST /api/v1/approvals/{approvalId}/decide
// (human only; approving a dangerous card is admin-only and, for an OIDC
// session, needs a recent sign-in: dangerousApprovalAdmitted). The token's repository scope must cover the card's
// repository; otherwise, for every kind, it answers 404 approval-not-found
// like an unknown id (audited denied). Approving any card, including a
// security-cve-merge or security-rotate card, is admin-only and, for an OIDC
// session, needs a recent sign-in (dangerousApprovalAdmitted); rejecting is
// open to an operator. The first decision wins (409 afterwards). Approving a
// renovate-merge, security-cve-merge or security-rotate card runs its merge
// or rotation; rejecting a security-rotate card marks its rotation rejected.
// Approving a release-train card opens the capability window. The decision
// wakes the connected supervisors and the server flow waiting on it.
func (s *Server) handleApprovalDecide(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	var body approvalDecideRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	var status string
	switch strings.ToLower(strings.TrimSpace(body.Decision)) {
	case "approve", hubstore.ApprovalApproved:
		status = hubstore.ApprovalApproved
	case "reject", hubstore.ApprovalRejected:
		status = hubstore.ApprovalRejected
	default:
		writeError(w, http.StatusBadRequest, "bad-request", "decision must be approve or reject")
		return
	}
	if len(body.Note) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxActionReasonBytes))
		return
	}
	body.Note = security.ScrubLine(body.Note, maxActionReasonBytes)
	id := r.PathValue("approvalId")
	safeID := security.SafeIdentifier(id, 64) // echoed only where the id matched no record or none the caller may see
	ev := AuditEvent{Action: actionApprovalDecide, Target: id, Reason: body.Note, Detail: map[string]any{"decision": status}}
	a, err := st.GetApproval(r.Context(), id)
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotFound):
		ev.Target = safeID
		s.fail(w, r, ev, http.StatusNotFound, "approval-not-found", "no such approval: "+safeID)
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	ev.Repo = a.HubRepoID
	// One repository-scope check for every card kind, before any
	// kind-specific path can act on the card or its plan. A card the caller
	// may not see answers exactly like an unknown id (no existence oracle).
	switch allowed, aerr := principalAllowsHubRepo(r, st, a.HubRepoID); {
	case aerr != nil:
		s.failInternal(w, r, ev, aerr)
		return
	case !allowed:
		ev.Target = safeID
		s.deny(w, r, ev, http.StatusNotFound, "approval-not-found", "no such approval: "+safeID)
		return
	}
	if !s.dangerousApprovalAdmitted(w, r, a.Kind, status, ev) {
		return
	}
	if status == hubstore.ApprovalApproved {
		switch a.Kind {
		case approvalKindRenovateMerge:
			s.decideRenovateMergeApproval(w, r, st, a, body.Note, ev)
			return
		case approvalKindSecurityCVEMerge:
			s.decideSecurityCVEMergeApproval(w, r, st, a, body.Note, ev)
			return
		case approvalKindSecurityRotate:
			s.decideSecurityRotateApproval(w, r, st, a, body.Note, ev)
			return
		}
	}
	if a.Kind == approvalKindReleasePRMerge && status == hubstore.ApprovalApproved {
		s.decideReleasePRMergeApproval(w, r, st, a, body.Note, ev)
		return
	}
	if a.Kind == releaseplan.PlanApproveKind {
		s.decideReleasePlanApproval(w, r, st, a, status, body.Note, ev)
		return
	}
	if a.Kind == releaseplan.PromoteKind {
		if status == hubstore.ApprovalApproved {
			s.decideReleasePromoteApproval(w, r, st, a, body.Note, ev)
		} else {
			s.decideReleasePromoteReject(w, r, st, a, body.Note, ev)
		}
		return
	}
	var own ownerCheckResult
	if a.Kind == approvalKindDeploy && status == hubstore.ApprovalApproved {
		if !s.checkDeployApprovalCommit(w, r, st, a, ev) {
			return
		}
		var ok bool
		own, ok = s.checkReleaseOwner(w, r, st, hubstore.Repo{HubRepoID: a.HubRepoID}, &ev, func(hubstore.ReleaseOwner) (bool, error) {
			return true, nil
		})
		if !ok {
			return
		}
	}
	err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{ApprovalID: id, Status: status, DecidedBy: actor(r), Note: body.Note, Now: s.auth.now()})
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotPending):
		s.deny(w, r, ev, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", id, a.Status))
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	if a.Kind == approvalKindSecurityRotate && status == hubstore.ApprovalRejected {
		finCtx, finCancel := detachedRotationCtx(r, securityRotateFinalizeTimeout)
		defer finCancel()
		s.markSecurityRotationRejected(finCtx, st, a, actor(r))
	}
	if a.Kind == approvalKindReleaseTrain && status == hubstore.ApprovalApproved {
		unlock := s.lockReleaseState(a.HubRepoID)
		rt, err := releaseTrain(r.Context(), st, a.HubRepoID)
		if err == nil {
			_, err = s.openWindow(r.Context(), st, rt, actor(r), body.Note)
		}
		unlock()
		if err != nil {
			s.failInternal(w, r, ev, fmt.Errorf("approved, but the capability window did not open: %w", err))
			return
		}
	}
	if decided, err := st.GetApproval(r.Context(), id); err == nil {
		a = decided
	}
	applyOwnerConflictDetail(&ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, a.HubRepoID, own)
	s.publish(ChangeApprovals, a.HubRepoID)
	s.approvalDecided(r.Context(), a)
	out := newApprovalView(a)
	out.Warnings = own.warnings
	s.succeed(w, r, ev, http.StatusOK, out)
}

// checkDeployApprovalCommit enforces the default-branch commit guard before
// approving a deploy card. Any refusal leaves the card pending and writes the
// HTTP response + audit entry, returning false.
func (s *Server) checkDeployApprovalCommit(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, ev AuditEvent) bool {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, ev, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return false
	}
	if s.opts.DeployCommitCheck == nil {
		s.fail(w, r, ev, http.StatusServiceUnavailable, "unavailable", "no deploy commit verifier is configured on this hub")
		return false
	}
	commit := approvalCommit(a)
	if commit == "" {
		s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", "deploy approval card names no commit SHA")
		return false
	}
	if !hubcloseout.IsValidCommitSHA(commit) {
		s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", fmt.Sprintf("deploy approval card has invalid commit SHA %q", commit))
		return false
	}
	repo, err := st.GetRepo(r.Context(), a.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "repo-not-found", "no such repository: "+a.HubRepoID)
		return false
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	if err := s.opts.DeployCommitCheck(r.Context(), repo, commit); err != nil {
		if isCommitNotOnDefaultBranch(err) {
			s.deny(w, r, ev, http.StatusConflict, "commit-not-on-default-branch", err.Error())
			return false
		}
		s.fail(w, r, ev, http.StatusBadGateway, "git-error", err.Error())
		return false
	}
	return true
}

// prMergeApprovalSpec holds the pinned fields shared by renovate-merge and
// security-cve-merge approval cards.
type prMergeApprovalSpec struct {
	Repo        string
	PRNumber    int
	HeadSHA     string
	MergeMethod string
	Gate        string
	AdvisoryID  string
	// CheckReleaseOwner applies release ownership (checkReleaseOwner) to the
	// merge, as the release-pr-merge approval does.
	CheckReleaseOwner bool
	// CheckRolloutHold refuses the merge while a deploy hold, deploy soak, or
	// release rollout/soak is active for the repository (leaving the approval
	// card pending and retryable).
	CheckRolloutHold bool
}

func (s *Server) repoDeploysOnMerge(repo hubstore.Repo) bool {
	return s.opts.DeploysOnMerge != nil && s.opts.DeploysOnMerge(repo)
}

func isRenovatePR(pr supervisorforge.PRSummary, deps releasetrain.DepMatcher) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(pr.HeadRef)), "renovate/") {
		return true
	}
	return deps.Matches(pr.Author, pr.Labels)
}

func hubRepoMatchesRef(ref string, repo hubstore.Repo) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return false
	}
	return strings.EqualFold(ref, repo.HubRepoID) || (repo.RepoName != "" && strings.EqualFold(ref, repo.RepoName))
}

func hasNormalizedLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.ToLower(strings.TrimSpace(l)) == want {
			return true
		}
	}
	return false
}

// checkRenovateRolloutHold reports whether a Renovate merge in repo must be
// held because a deploy hold, active deploy soak, or active rolling_out/soaking
// release run (for repo or targeting repo as its rollout repository) is
// present. Unreadable state returns an error so callers fail closed.
func (s *Server) checkRenovateRolloutHold(ctx context.Context, st hubstore.Store, repo hubstore.Repo, rt hubstore.ReleaseTrain) (bool, string, error) {
	if rt.DeployHold {
		msg := "cannot merge Renovate PR while deploy_hold is active"
		if r := strings.TrimSpace(rt.HoldReason); r != "" {
			msg += " (" + r + ")"
		}
		return true, msg, nil
	}
	soak, active, err := st.ActiveDeploySoak(ctx, repo.HubRepoID)
	if err != nil {
		return false, "", fmt.Errorf("checking active deploy soak for %s: %w", repo.HubRepoID, err)
	}
	if active {
		return true, fmt.Sprintf("cannot merge Renovate PR while deploy soak %s is %s", soak.SoakID, soak.Status), nil
	}
	runs, err := st.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{
		States: hubstore.RenovateHoldReleaseRunStates(),
	})
	if err != nil {
		return false, "", fmt.Errorf("checking active release runs for %s: %w", repo.HubRepoID, err)
	}
	for _, run := range runs {
		if hubRepoMatchesRef(run.HubRepoID, repo) || (s.opts.RolloutRepoFor != nil && hubRepoMatchesRef(s.opts.RolloutRepoFor(run.HubRepoID), repo)) {
			return true, fmt.Sprintf("cannot merge Renovate PR while release run %s (%s) is %s", run.RunID, run.HubRepoID, run.State), nil
		}
		steps, err := st.ListReleaseSteps(ctx, run.RunID, run.Attempt)
		if err != nil {
			return false, "", fmt.Errorf("checking release steps for run %s: %w", run.RunID, err)
		}
		for _, step := range steps {
			if hubRepoMatchesRef(step.TargetRepo, repo) {
				return true, fmt.Sprintf("cannot merge Renovate PR while release run %s (%s) is %s in %s", run.RunID, run.HubRepoID, run.State, repo.HubRepoID), nil
			}
		}
	}
	return false, "", nil
}

// decideRenovateMergeApproval executes an operator approval of a renovate-merge
// card. All pre-checks run before ResolveApproval so any refusal leaves the
// card pending and retryable. Once resolved, the hub merges the PR pinned to
// the approved head SHA and merge method, auditing both approval.decide and
// pr.merge.
func (s *Server) decideRenovateMergeApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	if s.opts.PullRequests == nil {
		s.fail(w, r, decideEv, http.StatusServiceUnavailable, "unavailable", "no forge access is configured on this hub")
		return
	}
	details, err := supervisorflows.ParseRenovateApprovalDetails(a.DetailsJSON)
	if err != nil {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
		return
	}
	s.executePRMergeApproval(w, r, st, a, prMergeApprovalSpec{
		Repo:             details.Repo,
		PRNumber:         details.PRNumber,
		HeadSHA:          details.HeadSHA,
		MergeMethod:      details.MergeMethod,
		Gate:             details.Gate,
		CheckRolloutHold: true,
	}, note, decideEv)
}

// decideSecurityCVEMergeApproval executes an operator approval of a
// security-cve-merge card using the shared head-SHA-pinned PR merge helper.
func (s *Server) decideSecurityCVEMergeApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	if s.opts.PullRequests == nil {
		s.fail(w, r, decideEv, http.StatusServiceUnavailable, "unavailable", "no forge access is configured on this hub")
		return
	}
	details, err := security.ParseSecurityCVEMergeApprovalDetails(a.DetailsJSON)
	if err != nil {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
		return
	}
	s.executePRMergeApproval(w, r, st, a, prMergeApprovalSpec{
		Repo:        details.Repo,
		PRNumber:    details.PRNumber,
		HeadSHA:     details.HeadSHA,
		MergeMethod: details.MergeMethod,
		Gate:        details.Gate,
		AdvisoryID:  details.AdvisoryID,
		// A CVE fix merge is a release-affecting merge: it honours an admin
		// release owner like the release-pr-merge approval.
		CheckReleaseOwner: true,
	}, note, decideEv)
}

func (s *Server) executePRMergeApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, spec prMergeApprovalSpec, note string, decideEv AuditEvent) {
	wantTarget := "#" + strconv.Itoa(spec.PRNumber)
	if !strings.EqualFold(spec.Repo, a.HubRepoID) || a.TargetRef != wantTarget {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s payload (%s %s) does not match card (%s %s)", a.ApprovalID, spec.Repo, wantTarget, a.HubRepoID, a.TargetRef))
		return
	}
	method := supervisorforge.MergeMethod(spec.MergeMethod)
	mergeDetail := map[string]any{
		"approvalId": a.ApprovalID,
		"headSha":    spec.HeadSHA,
		"method":     method,
		"gate":       spec.Gate,
	}
	if spec.AdvisoryID != "" {
		mergeDetail["advisoryId"] = spec.AdvisoryID
	}
	mergeEv := AuditEvent{
		Repo:   a.HubRepoID,
		Action: actionPRMerge,
		Target: wantTarget,
		Reason: note,
		Detail: mergeDetail,
	}
	repo, err := st.GetRepo(r.Context(), a.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, mergeEv, http.StatusNotFound, "repo-not-found", "no such repository: "+a.HubRepoID)
		return
	case err != nil:
		s.failInternal(w, r, mergeEv, err)
		return
	}
	var own ownerCheckResult
	if spec.CheckReleaseOwner {
		var ok bool
		own, ok = s.checkReleaseOwner(w, r, st, repo, &decideEv, func(owner hubstore.ReleaseOwner) (bool, error) {
			return true, nil
		})
		if !ok {
			return
		}
		applyOwnerConflictDetail(&mergeEv, own)
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.failInternal(w, r, mergeEv, err)
		return
	}
	open, err := s.opts.PullRequests.ListOpenPRs(r.Context(), repo)
	if err != nil {
		s.fail(w, r, mergeEv, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	idx := slices.IndexFunc(open, func(p supervisorforge.PRSummary) bool { return p.Number == spec.PRNumber })
	if idx < 0 {
		s.fail(w, r, mergeEv, http.StatusNotFound, "pr-not-found", fmt.Sprintf("#%d is not an open pull request of %s", spec.PRNumber, repo.HubRepoID))
		return
	}
	pr := open[idx]
	if !strings.EqualFold(pr.HeadSHA, spec.HeadSHA) {
		s.deny(w, r, mergeEv, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the approved %s", pr.Number, pr.HeadSHA, spec.HeadSHA))
		return
	}
	if ready, code, reason := releasetrain.CheckMergeReadiness(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus); !ready {
		readinessDetail := map[string]any{
			"approvalId":    a.ApprovalID,
			"headSha":       spec.HeadSHA,
			"method":        method,
			"gate":          spec.Gate,
			"readinessCode": code,
		}
		if spec.AdvisoryID != "" {
			readinessDetail["advisoryId"] = spec.AdvisoryID
		}
		reason = s.readinessRefusal(r.Context(), repo, pr, code, reason, readinessDetail)
		mergeEv.Detail = readinessDetail
		applyOwnerConflictDetail(&mergeEv, own)
		s.deny(w, r, mergeEv, http.StatusConflict, code, reason)
		return
	}
	req := hubcloseout.MergeRequest{
		Number:        pr.Number,
		HeadSHA:       spec.HeadSHA,
		Method:        method,
		Title:         pr.Title,
		HeadRef:       pr.HeadRef,
		BaseRef:       pr.BaseRef,
		BaseSHA:       pr.BaseSHA,
		PRLabels:      pr.Labels,
		Mode:          releasetrain.Mode(rt.Mode),
		ReleaseHold:   rt.ReleaseHold,
		HumanOverride: true,
	}
	if err := s.applyReleaseControl(r.Context(), st, repo, rt, pr.ChecksState, &req); err != nil {
		s.failInternal(w, r, mergeEv, err)
		return
	}
	if err := s.applyReleasePipelineGates(r.Context(), st, repo, &req); err != nil {
		s.failInternal(w, r, mergeEv, err)
		return
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		s.gateRefusal(w, r, mergeEv, err)
		return
	}
	if spec.CheckRolloutHold {
		held, reason, herr := s.checkRenovateRolloutHold(r.Context(), st, repo, rt)
		if herr != nil {
			s.failInternal(w, r, mergeEv, herr)
			return
		}
		if held {
			s.deny(w, r, mergeEv, http.StatusConflict, "rollout-in-progress", reason)
			return
		}
	}

	err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
		ApprovalID: a.ApprovalID,
		Status:     hubstore.ApprovalApproved,
		DecidedBy:  actor(r),
		Note:       note,
		Now:        s.auth.now(),
	})
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotPending):
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
		return
	case err != nil:
		s.failInternal(w, r, decideEv, err)
		return
	}
	if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
		a = decided
	}
	applyOwnerConflictDetail(&decideEv, own)
	decideEv.Outcome = AuditOK
	s.auditBestEffort(r, decideEv)
	s.publish(ChangeApprovals, a.HubRepoID)

	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: req.Title, HeadRef: req.HeadRef, Labels: req.PRLabels,
	}).String()
	doneDetail := map[string]any{
		"approvalId":     a.ApprovalID,
		"headSha":        spec.HeadSHA,
		"method":         method,
		"gate":           spec.Gate,
		"classification": class,
		"mode":           rt.Mode,
	}
	if spec.AdvisoryID != "" {
		doneDetail["advisoryId"] = spec.AdvisoryID
	}
	mergeEv.Detail = doneDetail
	applyOwnerConflictDetail(&mergeEv, own)
	if err := s.opts.PullRequests.MergePR(r.Context(), repo, req); err != nil {
		s.approvalDecided(r.Context(), a)
		if errors.Is(err, hubcloseout.ErrMergeBlocked) {
			s.gateRefusal(w, r, mergeEv, err)
			return
		}
		s.fail(w, r, mergeEv, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	if spec.CheckReleaseOwner {
		s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.approvalDecided(r.Context(), a)
	out := newApprovalView(a)
	out.Warnings = own.warnings
	s.succeed(w, r, mergeEv, http.StatusOK, out)
}

// releasePRStates are the hub_release_prs lifecycle states GET /release-prs
// accepts in ?state=.
var releasePRStates = []string{
	hubstore.ReleasePRDiscovered, hubstore.ReleasePRSyncing, hubstore.ReleasePRNudged, hubstore.ReleasePRAwaitingCI,
	hubstore.ReleasePRAwaitingApproval, hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease,
	hubstore.ReleasePRReleased, hubstore.ReleasePRFailed, hubstore.ReleasePRHeld,
}

type releasePRView struct {
	HubRepoID        string `json:"hubRepoId"`
	PRNumber         int    `json:"prNumber"`
	HeadRef          string `json:"headRef"`
	BaseRef          string `json:"baseRef"`
	Component        string `json:"component"`
	Version          string `json:"version"`
	BumpKind         string `json:"bumpKind"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	HeadSHA          string `json:"headSha"`
	BaseSHA          string `json:"baseSha"`
	State            string `json:"state"`
	CIState          string `json:"ciState"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
	ApprovalID       string `json:"approvalId"`
	MergeSHA         string `json:"mergeSha"`
	MergedAt         string `json:"mergedAt,omitempty"`
	ReleaseRunURL    string `json:"releaseRunUrl"`
	ReleaseTag       string `json:"releaseTag"`
	LastError        string `json:"lastError"`
	FirstSeenAt      string `json:"firstSeenAt"`
	UpdatedAt        string `json:"updatedAt"`
}

func newReleasePRView(p hubstore.ReleasePR) releasePRView {
	v := releasePRView{
		HubRepoID: p.HubRepoID, PRNumber: p.PRNumber, HeadRef: p.HeadRef, BaseRef: p.BaseRef,
		Component: p.Component, Version: p.Version, BumpKind: p.BumpKind, Title: p.Title, URL: p.URL,
		HeadSHA: p.HeadSHA, BaseSHA: p.BaseSHA, State: p.State, CIState: p.CIState, Mergeable: p.Mergeable,
		MergeStateStatus: p.MergeStateStatus, ApprovalID: p.ApprovalID, MergeSHA: p.MergeSHA,
		ReleaseRunURL: p.ReleaseRunURL, ReleaseTag: p.ReleaseTag, LastError: p.LastError,
		FirstSeenAt: formatTime(p.FirstSeenAt), UpdatedAt: formatTime(p.UpdatedAt),
	}
	if p.MergedAt != nil {
		v.MergedAt = formatTime(*p.MergedAt)
	}
	return v
}

// handleReleasePRList serves GET /api/v1/release-prs: the tracked Release
// Please PRs, optionally narrowed by ?repo=<hubRepoId> and
// ?state=<comma-separated states> (repeatable). A repository-scoped supervisor token only
// sees the rows of the repositories it is authorized for.
func (s *Server) handleReleasePRList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	f := hubstore.ReleasePRFilter{HubRepoID: q.Get("repo")}
	for _, v := range q["state"] {
		for _, state := range strings.Split(v, ",") {
			state = strings.TrimSpace(state)
			if state == "" {
				continue
			}
			if !slices.Contains(releasePRStates, state) {
				writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown release PR state %q", state))
				return
			}
			f.States = append(f.States, state)
		}
	}
	list, err := st.ListReleasePRs(r.Context(), f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	allowed := hubRepoScope(r, st)
	out := struct {
		ReleasePRs []releasePRView `json:"releasePrs"`
	}{ReleasePRs: make([]releasePRView, 0, len(list))}
	for _, row := range list {
		if allowed(row.HubRepoID) {
			out.ReleasePRs = append(out.ReleasePRs, newReleasePRView(row))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// updateReleasePR read-modify-writes the tracked row of one Release Please
// PR; an untracked PR is a no-op. It reports whether a row was written.
func (s *Server) updateReleasePR(ctx context.Context, st hubstore.Store, hubRepoID string, number int, fn func(*hubstore.ReleasePR)) bool {
	row, err := st.GetReleasePR(ctx, hubRepoID, number)
	if err != nil {
		if !errors.Is(err, hubstore.ErrNotFound) {
			s.log.Error("release PR row not read", "repo", hubRepoID, "pr", number, "err", err)
		}
		return false
	}
	fn(&row)
	row.UpdatedAt = s.auth.now()
	if err := st.UpsertReleasePR(ctx, row); err != nil {
		s.log.Error("release PR row not written", "repo", hubRepoID, "pr", number, "err", err)
		return false
	}
	return true
}

// decideReleasePRMergeApproval executes an operator approval of a
// release-pr-merge card, mirroring decideRenovateMergeApproval: every
// pre-check runs before ResolveApproval so any refusal leaves the card pending
// and retryable. Once resolved, the hub merges the PR pinned to the approved
// head SHA and merge method and tracks the hub_release_prs row through
// merging to verifying_release (or failed), auditing approval.decide and
// pr.merge.
func (s *Server) decideReleasePRMergeApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	if s.opts.PullRequests == nil {
		s.fail(w, r, decideEv, http.StatusServiceUnavailable, "unavailable", "no forge access is configured on this hub")
		return
	}
	details, err := supervisorflows.ParseReleasePRApprovalDetails(a.DetailsJSON)
	if err != nil {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
		return
	}
	wantTarget := "#" + strconv.Itoa(details.PRNumber)
	if !strings.EqualFold(details.Repo, a.HubRepoID) || a.TargetRef != wantTarget {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s payload (%s %s) does not match card (%s %s)", a.ApprovalID, details.Repo, wantTarget, a.HubRepoID, a.TargetRef))
		return
	}
	method := supervisorforge.MergeMethod(details.MergeMethod)
	mergeDetail := func(extra map[string]any) map[string]any {
		d := map[string]any{"approvalId": a.ApprovalID, "headSha": details.HeadSHA, "method": method, "gate": details.Gate}
		for k, v := range extra {
			d[k] = v
		}
		return d
	}
	mergeEv := AuditEvent{Repo: a.HubRepoID, Action: actionPRMerge, Target: wantTarget, Reason: note, Detail: mergeDetail(nil)}
	repo, err := st.GetRepo(r.Context(), a.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, mergeEv, http.StatusNotFound, "repo-not-found", "no such repository: "+a.HubRepoID)
		return
	case err != nil:
		s.fail(w, r, mergeEv, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, &decideEv, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}
	applyOwnerConflictDetail(&mergeEv, own)
	// Fast-fail before the forge round trip; re-checked under releaseMergeMu
	// right before the approval is resolved.
	if blocker, err := releaseInFlight(r.Context(), st, repo.HubRepoID, details.PRNumber); err != nil {
		s.fail(w, r, mergeEv, http.StatusInternalServerError, "internal", err.Error())
		return
	} else if blocker != nil {
		s.deny(w, r, mergeEv, http.StatusConflict, "release-in-flight", releaseInFlightMsg(repo.HubRepoID, blocker))
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, mergeEv, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	open, err := s.opts.PullRequests.ListOpenPRs(r.Context(), repo)
	if err != nil {
		s.fail(w, r, mergeEv, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	idx := slices.IndexFunc(open, func(p supervisorforge.PRSummary) bool { return p.Number == details.PRNumber })
	if idx < 0 {
		s.fail(w, r, mergeEv, http.StatusNotFound, "pr-not-found", fmt.Sprintf("#%d is not an open pull request of %s", details.PRNumber, repo.HubRepoID))
		return
	}
	pr := open[idx]
	// A release hold refuses the card, except the hold the hub set for the
	// failed soak of the run that owns this release PR (releasetrain.CheckHold,
	// shared with CheckMerge and the release PR manager).
	holdReq := hubcloseout.MergeRequest{ReleaseHold: rt.ReleaseHold}
	if err := s.applyReleaseControl(r.Context(), st, repo, rt, pr.ChecksState, &holdReq); err != nil {
		s.fail(w, r, mergeEv, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	hold := releasetrain.Hold{Active: rt.ReleaseHold, RunID: holdReq.HoldRunID, SetByHub: holdReq.HoldSetByHub}
	if ok, _ := releasetrain.CheckHold(hold, holdReq.Plan.RunIDFor(holdReq.Plan.RoleOf(pr.Number, pr.HeadRef, pr.Labels))); !ok {
		s.deny(w, r, mergeEv, http.StatusConflict, "release-train-blocked", "a release hold is active")
		return
	}
	if !strings.EqualFold(pr.HeadSHA, details.HeadSHA) {
		s.deny(w, r, mergeEv, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the approved %s", pr.Number, pr.HeadSHA, details.HeadSHA))
		return
	}
	allowNoChecks := s.opts.ReleaseAllowNoChecks != nil && s.opts.ReleaseAllowNoChecks(repo)
	if ready, code, reason := releasetrain.CheckMergeReadinessWithOptions(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus, allowNoChecks); !ready {
		extra := map[string]any{"readinessCode": code}
		reason = s.readinessRefusal(r.Context(), repo, pr, code, reason, extra)
		mergeEv.Detail = mergeDetail(extra)
		applyOwnerConflictDetail(&mergeEv, own)
		s.deny(w, r, mergeEv, http.StatusConflict, code, reason)
		return
	}
	req := hubcloseout.MergeRequest{
		Number:        pr.Number,
		HeadSHA:       details.HeadSHA,
		Method:        method,
		Title:         pr.Title,
		HeadRef:       pr.HeadRef,
		BaseRef:       pr.BaseRef,
		BaseSHA:       pr.BaseSHA,
		PRLabels:      pr.Labels,
		Mode:          releasetrain.Mode(rt.Mode),
		ReleaseHold:   rt.ReleaseHold,
		HumanOverride: true,
		HoldRunID:     holdReq.HoldRunID,
		HoldSetByHub:  holdReq.HoldSetByHub,
		Plan:          holdReq.Plan,
		ChecksState:   holdReq.ChecksState,
	}
	if err := s.applyReleasePipelineGates(r.Context(), st, repo, &req); err != nil {
		s.failInternal(w, r, mergeEv, err)
		return
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		s.gateRefusal(w, r, mergeEv, err)
		return
	}

	// Claim the repository's single release slot: re-check in-flight, resolve
	// the approval and flip the row to merging under one lock, so two
	// concurrent approvals of different release PRs cannot both pass. The lock
	// is released before MergePR (no lock across network I/O); the merging row
	// is what the next approval's re-check sees. Post-claim writes use a
	// detached bounded context so a client disconnect cannot strand the row.
	// An untracked PR (no hub_release_prs row) has no row to flip, so it is
	// not visible to the re-check; the poller tracks release PRs, so this only
	// narrows the guarantee for PRs it has not yet seen.
	dctx, dcancel := detachedReleaseCtx(r)
	defer dcancel()
	dr := r.WithContext(dctx)
	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: req.Title, HeadRef: req.HeadRef, Labels: req.PRLabels,
	}).String()
	rowTracked, refusal := func() (bool, *releaseClaimRefusal) {
		s.releaseMergeMu.Lock()
		defer s.releaseMergeMu.Unlock()
		blocker, err := releaseInFlight(r.Context(), st, repo.HubRepoID, details.PRNumber)
		if err != nil {
			return false, &releaseClaimRefusal{ev: mergeEv, failed: true, status: http.StatusInternalServerError, code: "internal", msg: err.Error()}
		}
		if blocker != nil {
			return false, &releaseClaimRefusal{ev: mergeEv, status: http.StatusConflict, code: "release-in-flight", msg: releaseInFlightMsg(repo.HubRepoID, blocker)}
		}
		err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
			ApprovalID: a.ApprovalID,
			Status:     hubstore.ApprovalApproved,
			DecidedBy:  actor(r),
			Note:       note,
			Now:        s.auth.now(),
		})
		switch {
		case errors.Is(err, hubstore.ErrApprovalNotPending):
			return false, &releaseClaimRefusal{ev: decideEv, status: http.StatusConflict, code: "already-decided", msg: fmt.Sprintf("approval %s is already decided", a.ApprovalID)}
		case err != nil:
			return false, &releaseClaimRefusal{ev: decideEv, failed: true, status: http.StatusInternalServerError, code: "internal", msg: err.Error()}
		}
		return s.updateReleasePR(dctx, st, repo.HubRepoID, pr.Number, func(row *hubstore.ReleasePR) {
			row.State = hubstore.ReleasePRMerging
			row.ApprovalID = a.ApprovalID
			row.LastError = ""
		}), nil
	}()
	if refusal != nil {
		if refusal.failed {
			s.fail(w, r, refusal.ev, refusal.status, refusal.code, refusal.msg)
		} else {
			s.deny(w, r, refusal.ev, refusal.status, refusal.code, refusal.msg)
		}
		return
	}
	if rowTracked {
		s.publish(ChangeReleasePRs, repo.HubRepoID)
	}
	if decided, gerr := st.GetApproval(dctx, a.ApprovalID); gerr == nil {
		a = decided
	}
	applyOwnerConflictDetail(&decideEv, own)
	decideEv.Outcome = AuditOK
	s.auditBestEffort(dr, decideEv)
	s.publish(ChangeApprovals, a.HubRepoID)

	mergeEv.Detail = mergeDetail(map[string]any{"classification": class, "mode": rt.Mode})
	applyOwnerConflictDetail(&mergeEv, own)
	mergeErr := s.opts.PullRequests.MergePR(r.Context(), repo, req)
	// The forge call may outlive dctx's budget, so post-merge writes get a
	// fresh bounded context rather than stranding the row in merging.
	mctx, mcancel := detachedReleaseCtx(r)
	defer mcancel()
	mr := r.WithContext(mctx)
	if err := mergeErr; err != nil {
		if s.updateReleasePR(mctx, st, repo.HubRepoID, pr.Number, func(row *hubstore.ReleasePR) {
			row.State = hubstore.ReleasePRFailed
			row.LastError = err.Error()
		}) {
			s.publish(ChangeReleasePRs, repo.HubRepoID)
		}
		s.approvalDecided(mctx, a)
		if errors.Is(err, hubcloseout.ErrMergeBlocked) {
			s.gateRefusal(w, mr, mergeEv, err)
			return
		}
		s.fail(w, mr, mergeEv, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	now := s.auth.now()
	s.updateReleasePR(mctx, st, repo.HubRepoID, pr.Number, func(row *hubstore.ReleasePR) {
		row.State = hubstore.ReleasePRVerifyingRelease
		row.MergedAt = &now
		row.LastError = ""
	})
	s.touchOwnerIfNeeded(mctx, st, repo.HubRepoID, own)
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.publish(ChangeReleasePRs, repo.HubRepoID)
	s.approvalDecided(mctx, a)
	out := newApprovalView(a)
	out.Warnings = own.warnings
	s.succeed(w, mr, mergeEv, http.StatusOK, out)
}

// releaseClaimRefusal is a refusal found while claiming the release slot.
type releaseClaimRefusal struct {
	ev     AuditEvent
	failed bool // audited as failed rather than denied
	status int
	code   string
	msg    string
}

// releaseFinalizeTimeout bounds the post-claim bookkeeping of a release PR
// merge approval, which must outlive the HTTP request.
const releaseFinalizeTimeout = 30 * time.Second

// detachedReleaseCtx returns a context carrying r's values (principal) but
// not its cancellation, bounded by releaseFinalizeTimeout.
func detachedReleaseCtx(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), releaseFinalizeTimeout)
}

var releaseInFlightStates = []string{hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease}

// releaseInFlight returns a tracked release PR of the repository, other than
// except, that is still merging or verifying_release, or nil. An untracked PR
// has no row and so is not represented here.
func releaseInFlight(ctx context.Context, st hubstore.Store, hubRepoID string, except int) (*hubstore.ReleasePR, error) {
	rows, err := st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{
		HubRepoID: hubRepoID,
		States:    releaseInFlightStates,
	})
	if err != nil {
		return nil, err
	}
	return releaseInFlightFrom(rows, except), nil
}

func releaseInFlightFrom(rows []hubstore.ReleasePR, except int) *hubstore.ReleasePR {
	if i := slices.IndexFunc(rows, func(p hubstore.ReleasePR) bool { return p.PRNumber != except }); i >= 0 {
		return &rows[i]
	}
	return nil
}

// releaseInFlightCache memoizes in-flight release PRs per hub_repo_id for one
// list request. A store error is cached as empty (fail open: the queued hint
// is omitted rather than failing the whole approvals list; enforcement on
// decideReleasePRMergeApproval remains fail-closed).
func releaseInFlightCache(ctx context.Context, st hubstore.Store) func(hubRepoID string, except int) *hubstore.ReleasePR {
	byRepo := map[string][]hubstore.ReleasePR{}
	return func(hubRepoID string, except int) *hubstore.ReleasePR {
		rows, seen := byRepo[hubRepoID]
		if !seen {
			var err error
			rows, err = st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{
				HubRepoID: hubRepoID,
				States:    releaseInFlightStates,
			})
			if err != nil {
				rows = nil
			}
			byRepo[hubRepoID] = rows
		}
		return releaseInFlightFrom(rows, except)
	}
}

func applyApprovalQueued(v *approvalView, a hubstore.Approval, lookup func(hubRepoID string, except int) *hubstore.ReleasePR) {
	if a.Status != hubstore.ApprovalPending || a.Kind != approvalKindReleasePRMerge || a.HubRepoID == "" || lookup == nil {
		return
	}
	details, err := supervisorflows.ParseReleasePRApprovalDetails(a.DetailsJSON)
	if err != nil {
		return
	}
	if blocker := lookup(a.HubRepoID, details.PRNumber); blocker != nil {
		v.Queued = true
		v.QueuedReason = releaseQueuedReason(blocker)
	}
}

func releaseInFlightMsg(hubRepoID string, p *hubstore.ReleasePR) string {
	return fmt.Sprintf("release PR #%d of %s is still %s", p.PRNumber, hubRepoID, p.State)
}

func releaseQueuedReason(p *hubstore.ReleasePR) string {
	return fmt.Sprintf("queued behind release PR #%d (%s)", p.PRNumber, p.State)
}

// decideSecurityRotateApproval executes an operator approval of a
// security-rotate card server-side via SecurityRotator, auditing both
// approval.decide and security.rotate and publishing ChangeApprovals +
// ChangeSecurity SSE events.
func (s *Server) decideSecurityRotateApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, a hubstore.Approval, note string, decideEv AuditEvent) {
	if a.Status != hubstore.ApprovalPending {
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", a.ApprovalID, a.Status))
		return
	}
	if s.opts.SecurityRotator == nil {
		s.fail(w, r, decideEv, http.StatusServiceUnavailable, "unavailable", "no security rotation executor is configured on this hub")
		return
	}
	details, err := supervisorflows.ParseSecurityRotateApprovalDetails(a.DetailsJSON)
	if err != nil {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch", err.Error())
		return
	}
	if !strings.EqualFold(details.HubRepoID, a.HubRepoID) || a.TargetRef != details.Rule {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s payload (%s %s) does not match card (%s %s)", a.ApprovalID, details.HubRepoID, details.Rule, a.HubRepoID, a.TargetRef))
		return
	}
	repoRefs := []string{a.HubRepoID}
	switch repo, gerr := st.GetRepo(r.Context(), a.HubRepoID); {
	case gerr == nil && repo.RepoName != "":
		repoRefs = append(repoRefs, repo.RepoName)
	case gerr != nil && !errors.Is(gerr, hubstore.ErrNotFound):
		s.fail(w, r, decideEv, http.StatusInternalServerError, "internal", "failed to load repository for rotation scope check")
		return
	}
	if !s.opts.SecurityRotator.AllowsRepo(details.Rule, repoRefs...) {
		msg := fmt.Sprintf("rotation rule %q is not authorized for repository %q", details.Rule, a.HubRepoID)
		s.deny(w, r, decideEv, http.StatusForbidden, "forbidden", msg)
		return
	}

	now := s.auth.now().UTC()
	err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{
		ApprovalID: a.ApprovalID,
		Status:     hubstore.ApprovalApproved,
		DecidedBy:  actor(r),
		Note:       note,
		Now:        now,
	})
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotPending):
		s.deny(w, r, decideEv, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already decided", a.ApprovalID))
		return
	case err != nil:
		s.failInternal(w, r, decideEv, err)
		return
	}
	// Once the approval is committed, execution and post-write bookkeeping
	// run under detached bounded contexts so a client disconnect cannot skip
	// verification or strand the rotation row in pending_approval.
	dctx, dcancel := detachedRotationCtx(r, securityRotateFinalizeTimeout)
	defer dcancel()
	dr := r.WithContext(dctx)
	if decided, gerr := st.GetApproval(dctx, a.ApprovalID); gerr == nil {
		a = decided
	}
	decideEv.Outcome = AuditOK
	s.auditBestEffort(dr, decideEv)
	s.publish(ChangeApprovals, a.HubRepoID)

	lastRun, err := lastRotationRun(dctx, st, a.HubRepoID, details.Rule)
	if err != nil {
		s.approvalDecided(dctx, a)
		s.fail(w, dr, AuditEvent{Repo: a.HubRepoID, Action: actionSecurityRotate, Target: details.Rule},
			http.StatusInternalServerError, "internal", "failed to read rotation history")
		return
	}

	rotEv := AuditEvent{
		Repo:   a.HubRepoID,
		Action: actionSecurityRotate,
		Target: details.Rule,
		Reason: note,
		Detail: map[string]any{
			"approvalId": a.ApprovalID,
			"rule":       details.Rule,
			"rotationId": details.RotationID,
			"trigger":    details.Trigger,
			"findingId":  details.FindingID,
		},
	}

	execCtx, execCancel := detachedRotationCtx(r, securityRotateExecTimeout)
	defer execCancel()
	res, rerr := s.opts.SecurityRotator.Execute(execCtx, hubrotate.Request{
		Rule:      details.Rule,
		HubRepoID: a.HubRepoID,
		Trigger:   details.Trigger,
		FindingID: details.FindingID,
		LastRun:   lastRun,
		Approval:  hubrotate.ApprovalApproved,
	})
	finCtx, finCancel := detachedRotationCtx(r, securityRotateFinalizeTimeout)
	defer finCancel()
	fr := r.WithContext(finCtx)

	backend := string(res.Backend)
	if backend == "" {
		backend = details.Backend
	}
	if backend == "" {
		backend = security.RotationBackendAdapter
	}
	done := s.auth.now().UTC()
	rec := hubstore.SecurityRotation{
		RotationID:   details.RotationID,
		HubRepoID:    a.HubRepoID,
		RuleName:     details.Rule,
		TriggerKind:  details.Trigger,
		FindingID:    details.FindingID,
		ApprovalID:   a.ApprovalID,
		Backend:      backend,
		TargetRef:    details.TargetRef,
		Status:       rotationStatusFromResult(res, rerr),
		VerifyPassed: res.VerifyPassed,
		Actor:        actor(r),
		StartedAt:    now,
		CompletedAt:  &done,
	}
	if rerr != nil {
		rec.ErrorMessage = security.ScrubText(rerr.Error(), security.MaxFieldBytes)
	}
	if _, uerr := st.UpsertSecurityRotation(finCtx, rec); uerr != nil {
		s.log.Warn("persist approved security rotation failed", "repo", a.HubRepoID, "rotation_id", details.RotationID, "err", uerr)
	}
	s.publish(ChangeSecurity, a.HubRepoID)
	s.approvalDecided(finCtx, a)

	switch {
	case errors.Is(rerr, hubrotate.ErrRotationCooldown):
		s.deny(w, fr, rotEv, http.StatusConflict, "rotation-cooldown", security.ScrubLine(rerr.Error(), 256))
		return
	case errors.Is(rerr, hubrotate.ErrUnknownRule), errors.Is(rerr, hubrotate.ErrUnknownAdapter):
		s.deny(w, fr, rotEv, http.StatusNotFound, "unknown-rule", security.ScrubLine(rerr.Error(), 256))
		return
	case rerr != nil:
		s.fail(w, fr, rotEv, http.StatusBadGateway, "rotation-failed", security.ScrubLine(rerr.Error(), 256))
		return
	}
	s.succeed(w, fr, rotEv, http.StatusOK, newApprovalView(a))
}

func (s *Server) markSecurityRotationRejected(ctx context.Context, st hubstore.Store, a hubstore.Approval, decidedBy string) {
	details, err := supervisorflows.ParseSecurityRotateApprovalDetails(a.DetailsJSON)
	if err != nil {
		return
	}
	existing, err := st.GetSecurityRotation(ctx, a.HubRepoID, details.RotationID)
	if err != nil {
		return
	}
	now := s.auth.now().UTC()
	existing.Status = security.RotationRejected
	existing.Actor = decidedBy
	existing.CompletedAt = &now
	if _, err := st.UpsertSecurityRotation(ctx, existing); err != nil {
		s.log.Warn("mark security rotation rejected failed", "repo", a.HubRepoID, "rotation_id", details.RotationID, "err", err)
		return
	}
	s.publish(ChangeSecurity, a.HubRepoID)
}

// approvalDecided wakes whatever waits on a decided approval: the configured
// server flow hook and the connected supervisors.
func (s *Server) approvalDecided(ctx context.Context, a hubstore.Approval) {
	if s.opts.ApprovalDecided != nil {
		s.opts.ApprovalDecided(ctx, a)
	}
	// The operator has just acted: the wake is actionable, so a supervisor
	// never opens an escalation telling the operator what they decided.
	facts := map[string]string{
		"severity": string(supervisorflows.WakeActionable),
		"status":   a.Status, "targetRef": a.TargetRef, "decidedBy": a.DecidedBy,
	}
	var card struct {
		Bead string `json:"bead"`
	}
	if json.Unmarshal([]byte(a.DetailsJSON), &card) == nil && card.Bead != "" {
		facts["bead"] = card.Bead
	}
	if beadID := strings.TrimSpace(card.Bead); s.opts.Dispatcher != nil &&
		a.Kind == approvalKindDeploy && a.Status == hubstore.ApprovalApproved && beadID != "" {
		hubRepoID, approvalID := a.HubRepoID, a.ApprovalID
		s.elevWG.Go(func() {
			elevCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.opts.Dispatcher.ElevateDeployLease(elevCtx, hubRepoID, beadID); err != nil {
				s.log.Warn("deploy lease vault elevation failed", "approval", approvalID, "repo", hubRepoID, "bead", beadID, "err", err)
			}
		})
	}
	details, _ := json.Marshal(facts)
	wake := &hubpb.SupervisorWake{
		Flow: a.Kind, Kind: supervisorflows.WakeApprovalDecided, HubRepoId: a.HubRepoID, Target: a.ApprovalID,
		Summary: fmt.Sprintf("%s approval %s was %s", a.Kind, a.ApprovalID, a.Status), DetailsJson: string(details),
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dispatchSendTimeout)
	defer cancel()
	if _, err := s.svc.SendSupervisorWake(wctx, wake); err != nil {
		s.log.Debug("approval wake not delivered", "approval", a.ApprovalID, "err", err)
	}
}

// ---- audit ----

// handleAuditList serves GET /api/v1/audit?hub_repo_id=&action=&since=&limit=,
// newest first. since is RFC 3339; limit defaults to 100 (at most 1000).
func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	f := hubstore.AuditFilter{HubRepoID: q.Get("hub_repo_id"), Action: q.Get("action"), Limit: defaultAuditLimit}
	if v := q.Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", "since must be an RFC 3339 time")
			return
		}
		f.Since = t
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > maxListLimit {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be 1..%d", maxListLimit))
			return
		}
		f.Limit = n
	}
	rows, err := s.scopedAudit(r, st, f)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := struct {
		Entries []auditView `json:"entries"`
	}{Entries: make([]auditView, 0, len(rows))}
	for _, e := range rows {
		out.Entries = append(out.Entries, auditView{
			AuditID: e.AuditID, At: formatTime(e.At), ActorRole: e.ActorRole, ActorName: e.ActorName,
			ActorTokenID: e.ActorTokenID, ActorSubject: e.ActorSubject, HubRepoID: e.HubRepoID, Action: e.Action, Target: e.Target,
			Outcome: e.Outcome, Reason: e.Reason, Detail: rawJSON(e.DetailJSON),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// scopedAudit lists the audit rows f matches that r's principal may see. An
// all-repo token sees every row, including the global ones without a
// repository. A narrower token sees only the rows of its repositories: a
// named repository outside its scope is an empty list, and without one each
// allowed repository is queried and the pages merged newest first, so the
// limit still fills.
func (s *Server) scopedAudit(r *http.Request, st hubstore.Store, f hubstore.AuditFilter) ([]hubstore.AuditEntry, error) {
	p, ok := PrincipalFrom(r.Context())
	if ok && p.AllowsRepo("") {
		return st.ListAudit(r.Context(), f)
	}
	if f.HubRepoID != "" {
		allowed, err := principalAllowsHubRepo(r, st, f.HubRepoID)
		if err != nil || !allowed {
			return nil, err
		}
		return st.ListAudit(r.Context(), f)
	}
	repos, err := st.ListRepos(r.Context())
	if err != nil {
		return nil, err
	}
	var rows []hubstore.AuditEntry
	for _, repo := range repos {
		if !p.AllowsRepo(repo.RepoName) {
			continue
		}
		rf := f
		rf.HubRepoID = repo.HubRepoID
		page, err := st.ListAudit(r.Context(), rf)
		if err != nil {
			return nil, err
		}
		rows = append(rows, page...)
	}
	slices.SortFunc(rows, func(a, b hubstore.AuditEntry) int {
		return cmp.Or(b.At.Compare(a.At), cmp.Compare(b.AuditID, a.AuditID))
	})
	if f.Limit > 0 && len(rows) > f.Limit {
		rows = rows[:f.Limit]
	}
	return rows, nil
}

// ---- branch reset ----

type resetBranchRequest struct {
	Branch string `json:"branch"`
	// BaseRef is what the branch is reset to; empty means origin/<default
	// branch> of the client's hub repository (origin/main when unknown).
	BaseRef string `json:"baseRef"`
	Reason  string `json:"reason"`
	// Override lets an admin reset past the per-branch cap.
	Override bool `json:"override"`
}

// handleResetBranch serves POST /api/v1/clients/{clientId}/reset-branch: it
// relays ResetBranch to the client over its Connect stream. Resets are
// counted per repository branch in hub_reset_counters; past
// MaxBranchResets a supervisor is refused 409 and only an admin override
// proceeds. The budget is spent before the relay, so a reset that dies
// midway is not retried without bound.
func (s *Server) handleResetBranch(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	var body resetBranchRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Branch, body.BaseRef, body.Reason = strings.TrimSpace(body.Branch), strings.TrimSpace(body.BaseRef), strings.TrimSpace(body.Reason)
	switch {
	case body.Branch == "" || strings.HasPrefix(body.Branch, "-"):
		writeError(w, http.StatusBadRequest, "bad-request", "branch is required")
		return
	case strings.HasPrefix(body.BaseRef, "-"):
		writeError(w, http.StatusBadRequest, "bad-request", "invalid baseRef")
		return
	case body.Reason == "":
		writeError(w, http.StatusBadRequest, "bad-request", "reason is required")
		return
	case len(body.Reason) > maxActionReasonBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	body.Reason = redact.Secrets(body.Reason)
	clientID := r.PathValue("clientId")
	repoName, err := s.reg.RepoName(clientID)
	if err != nil {
		writeError(w, http.StatusNotFound, "client-not-found", ErrClientNotFound.Error())
		return
	}
	hubRepoID, _, _, _ := s.reg.Dispatched(clientID)
	ev := AuditEvent{Repo: hubRepoID, Action: actionBranchReset, Target: body.Branch, Reason: body.Reason}
	p, _ := PrincipalFrom(r.Context())
	if !p.AllowsRepo(repoName) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for the repository of client %q", clientID))
		return
	}
	if body.Override && !isAdmin(r) {
		s.deny(w, r, ev, http.StatusForbidden, "forbidden", "only an admin may override the branch reset cap")
		return
	}
	if body.BaseRef == "" {
		body.BaseRef = "origin/main"
		if hubRepoID != "" {
			if repo, err := st.GetRepo(r.Context(), hubRepoID); err == nil && repo.DefaultBranch != "" {
				body.BaseRef = "origin/" + repo.DefaultBranch
			}
		}
	}
	key := "reset:" + strings.ToLower(cmp.Or(hubRepoID, repoName, clientID)) + ":" + body.Branch
	detail := map[string]any{"clientId": clientID, "baseRef": body.BaseRef, "override": body.Override, "max": s.opts.MaxBranchResets}
	ev.Detail = detail
	used, err := st.GetCounter(r.Context(), key)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	detail["resets"] = used
	if used >= s.opts.MaxBranchResets && !body.Override {
		s.deny(w, r, ev, http.StatusConflict, "reset-cap-reached",
			fmt.Sprintf("branch %s was already reset %d time(s) (cap %d); an admin may override", body.Branch, used, s.opts.MaxBranchResets))
		return
	}
	n, err := st.IncrementCounter(r.Context(), key, s.auth.now())
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	detail["resets"] = n
	if n > s.opts.MaxBranchResets && !body.Override {
		s.deny(w, r, ev, http.StatusConflict, "reset-cap-reached",
			fmt.Sprintf("branch %s was already reset %d time(s) (cap %d); an admin may override", body.Branch, n-1, s.opts.MaxBranchResets))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.RelayTimeout)
	defer cancel()
	reply, err := s.svc.Call(ctx, clientID, &hubpb.Request{Kind: &hubpb.Request_ResetBranch{ResetBranch: &hubpb.ResetBranch{
		Branch: body.Branch, BaseRef: body.BaseRef, Reason: body.Reason,
	}}})
	if err != nil {
		status, code, msg := errorFor(err)
		s.fail(w, r, ev, status, code, msg)
		return
	}
	res := reply.GetResetBranch()
	if res == nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", errUnexpectedReply.Error())
		return
	}
	detail["headSha"] = res.GetHeadSha()
	s.succeed(w, r, ev, http.StatusOK, map[string]any{
		"reset": res.GetReset_(), "headSha": res.GetHeadSha(), "branch": body.Branch, "baseRef": body.BaseRef,
		"resets": n, "maxResets": s.opts.MaxBranchResets,
	})
}
