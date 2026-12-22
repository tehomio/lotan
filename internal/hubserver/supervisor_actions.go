package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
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
	actionPRMerge          = "pr.merge"
	actionPRCloseout       = "pr.closeout"
	actionPRUpdateBranch   = "pr.update_branch"
	actionBranchReset      = "branch.reset"
	actionReleaseTrainOpen = "release_train.open"
	actionReleaseTrainHold = "release_train.hold"
	actionDeploy           = "deploy.exec"
	actionApprovalDecide   = "approval.decide"
)

// Approval kinds the action routes create or act on.
const (
	approvalKindDeploy         = "deploy"
	approvalKindReleaseTrain   = "release-train"
	approvalKindRenovateMerge  = supervisorflows.RenovateMergeApprovalKind
	approvalKindReleasePRMerge = supervisorflows.ReleasePRMergeApprovalKind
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
	Close(beadID, reason string) error
}

var _ BeadWriter = (*doltbeads.Client)(nil)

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
}

// OpenPRSummaryLister is an optional PullRequests capability: it lists open
// pull requests from the forge's list endpoint alone, leaving Mergeable,
// MergeStateStatus and ChecksState empty. Callers that only need list-level
// fields (Title, Labels, refs) can use it to avoid per-PR detail requests;
// *hubforge.PullRequestsAdapter implements it.
type OpenPRSummaryLister interface {
	ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error)
}

// defaultReleaseTrainPRTimeout bounds the forge lookup of GET /release-train.
const defaultReleaseTrainPRTimeout = 10 * time.Second

// CloseoutTrigger starts the deterministic archive, rebase and merge/release
// pass for one pull request (the server-hosted closeout flow).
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
	ev.Outcome, ev.Reason = AuditDenied, cmp.Or(ev.Reason, msg)
	s.auditBestEffort(r, ev)
	writeError(w, status, code, msg)
}

// fail audits ev as failed and writes the error.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, ev AuditEvent, status int, code, msg string) {
	ev.Outcome, ev.Reason = AuditFailed, cmp.Or(ev.Reason, msg)
	s.auditBestEffort(r, ev)
	writeError(w, status, code, msg)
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
	HubRepoID        string   `json:"hubRepoId"`
	Mode             string   `json:"mode"`
	LastMajorTag     string   `json:"lastMajorTag"`
	DeployHold       bool     `json:"deployHold"`
	ReleaseHold      bool     `json:"releaseHold"`
	HoldReason       string   `json:"holdReason"`
	PromptApprovalID string   `json:"promptApprovalId"`
	UpdatedBy        string   `json:"updatedBy"`
	UpdatedAt        string   `json:"updatedAt"`
	ForgeConfigured  bool     `json:"forgeConfigured"`
	HeldPRs          []prView `json:"heldPrs,omitempty"`
	DependencyPRs    []prView `json:"dependencyPrs,omitempty"`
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
	// TargetHost pins the bead to the worker host of that name (host:<h>).
	TargetHost string `json:"targetHost"`
	// TargetTags require workers carrying each tag (worker-tag:<t>).
	TargetTags []string `json:"targetTags"`
	// Drain admits the new bead as the repository's last shared drain and
	// wakes the dispatcher.
	Drain     bool   `json:"drain"`
	DrainNote string `json:"drainNote"`
}

type beadCreateResponse struct {
	Bead  beadView   `json:"bead"`
	Drain *drainView `json:"drain"`
}

// nextDrainRank is one past the highest rank in existing.
func nextDrainRank(existing []hubstore.Drain) int {
	rank := 0
	for _, e := range existing {
		rank = max(rank, e.Rank+1)
	}
	return rank
}

// handleBeadCreate serves POST /api/v1/repos/{repoId}/beads: one Dolt
// transaction creates the bead with its labels, host:/worker-tag: targeting
// and parent/blocker edges; with drain it is then admitted as a shared drain
// and the dispatcher is woken.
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
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	action := actionBeadCreate
	if body.Drain {
		action = actionBeadCreateDrain
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: action, Detail: map[string]any{
		"title": body.Title, "targetHost": body.TargetHost, "targetTags": body.TargetTags, "drain": body.Drain,
	}}
	rec, err := bw.Create(doltbeads.CreateBeadRequest{
		Title: body.Title, Description: body.Description, IssueType: body.IssueType, Priority: body.Priority,
		Labels: labels, Parent: strings.TrimSpace(body.Parent), Blockers: body.BlockedBy,
	})
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, "create bead: "+err.Error())
		return
	}
	ev.Target = rec.ID
	out := beadCreateResponse{Bead: newBeadView(rec)}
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
			HubRepoID: repo.HubRepoID, BeadID: rec.ID, Kind: kind, Rank: nextDrainRank(existing),
			Note: strings.TrimSpace(body.DrainNote), SetBy: actor(r), SetAt: s.auth.now(),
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
	s.succeed(w, r, ev, http.StatusCreated, out)
}

type depEdit struct {
	// DependsOn is the bead the edited bead depends on.
	DependsOn string `json:"dependsOn"`
	// Type is "blocks" (DependsOn blocks it) or "parent-child" (DependsOn is
	// its parent).
	Type string `json:"type"`
}

// updateStep is one tracker edit of a bead update, named for the audit row.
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
	case len(body.AddLabels)+len(body.RemoveLabels)+len(body.Deps) == 0 && body.Note == "" && body.Block == nil && body.Release == nil:
		writeError(w, http.StatusBadRequest, "bad-request", "nothing to update")
		return
	case body.Block != nil && body.Release != nil:
		writeError(w, http.StatusBadRequest, "bad-request", "block and release are exclusive")
		return
	case len(body.Note) > maxNoteBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxNoteBytes))
		return
	}
	for _, l := range append(slices.Clone(body.AddLabels), body.RemoveLabels...) {
		if strings.TrimSpace(l) == "" || strings.ContainsAny(l, "\n\r\x00") {
			writeError(w, http.StatusBadRequest, "bad-request", "labels must be non-blank single-line strings")
			return
		}
	}
	bw := s.beadWriterOr503(w, repo)
	if bw == nil {
		return
	}
	var applied []string
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionBeadUpdate, Target: id}
	var steps []updateStep
	for _, d := range body.Deps {
		steps = append(steps, updateStep{"dep " + d.Type + " " + d.DependsOn, func() error { return bw.AddDep(id, d.DependsOn, d.Type) }})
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
		Number: pr.Number, HeadSHA: headSHA, Method: method, Title: pr.Title, HeadRef: pr.HeadRef, PRLabels: pr.Labels,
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

// gateRefusal writes the 409 for a release-train refusal of a merge.
func (s *Server) gateRefusal(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	var blocked *hubcloseout.MergeBlockedError
	reason := "blocked"
	if errors.As(err, &blocked) {
		reason = blocked.Reason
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
	s.deny(w, r, ev, http.StatusConflict, "release-train-blocked", err.Error())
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
	if !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	req, err := s.mergeRequest(repo, pr, rt, body.HeadSHA, method, strings.TrimSpace(body.BeadID), body.Override)
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, err.Error())
		return
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		s.gateRefusal(w, r, ev, err)
		return
	}
	if body.Override {
		if ready, code, reason := releasetrain.CheckMergeReadiness(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus); !ready {
			ev.Detail = map[string]any{"headSha": body.HeadSHA, "override": true, "readinessCode": code}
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
	if err := prs.MergePR(r.Context(), repo, req); err != nil {
		if errors.Is(err, hubcloseout.ErrMergeBlocked) {
			s.gateRefusal(w, r, ev, err)
			return
		}
		s.fail(w, r, ev, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.succeed(w, r, ev, http.StatusOK, map[string]any{
		"merged": true, "number": pr.Number, "headSha": body.HeadSHA, "method": method, "classification": class, "override": body.Override,
	})
}

type prCloseoutRequest struct {
	// HeadSHA, when set, must still be the pull request's head.
	HeadSHA string `json:"headSha"`
}

// handlePRCloseout serves POST /api/v1/repos/{repoId}/prs/{number}/closeout:
// it starts the deterministic archive, merge-base and push pass without
// merging the PR, including held PRs in patch-only mode.
func (s *Server) handlePRCloseout(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.actionRepo(w, r, actionPRCloseout)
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
	if body.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	if err := s.opts.Closeout.TriggerCloseout(r.Context(), repo, pr); err != nil {
		s.fail(w, r, ev, http.StatusBadGateway, "closeout-error", err.Error())
		return
	}
	ev.Detail = map[string]any{"headSha": pr.HeadSHA}
	s.succeed(w, r, ev, http.StatusAccepted, map[string]any{"accepted": true, "number": pr.Number, "headSha": pr.HeadSHA})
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
	if body.HeadSHA != "" && !strings.EqualFold(pr.HeadSHA, body.HeadSHA) {
		s.deny(w, r, ev, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the reviewed %s", pr.Number, pr.HeadSHA, body.HeadSHA))
		return
	}
	ev.Detail = map[string]any{"headSha": pr.HeadSHA, "baseRef": pr.BaseRef, "baseSha": pr.BaseSHA}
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
	s.succeed(w, r, ev, http.StatusAccepted, map[string]any{"updated": true, "number": pr.Number, "headSha": pr.HeadSHA})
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
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := s.newReleaseTrainView(rt)
	if s.opts.PullRequests != nil {
		syncStates, err := syncStatesByPR(r.Context(), st, repo.HubRepoID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", err.Error())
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

// openWindow moves rt to accepting-capabilities and approves its pending
// release-train cards (the capability-window prompt).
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
	rt.Mode, rt.PromptApprovalID, rt.UpdatedBy, rt.UpdatedAt = hubstore.ModeAcceptingCapabilities, "", by, now
	if !rt.DeployHold && !rt.ReleaseHold {
		rt.HoldReason = ""
	}
	if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
		return rt, err
	}
	s.publish(ChangeReleaseTrain, rt.HubRepoID)
	if len(pending) > 0 {
		s.publish(ChangeApprovals, rt.HubRepoID)
	}
	return rt, nil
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
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	ev.Detail = map[string]any{"from": rt.Mode}
	rt, err = s.openWindow(r.Context(), st, rt, actor(r), body.Note)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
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
	rt, err := releaseTrain(r.Context(), st, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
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
	rt.UpdatedBy, rt.UpdatedAt = actor(r), s.auth.now()
	if err := st.UpsertReleaseTrain(r.Context(), rt); err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.succeed(w, r, ev, http.StatusOK, s.newReleaseTrainView(rt))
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
}

func newDeployResponse(res hubdeploy.Result, approvalID string) deployResponse {
	return deployResponse{
		Adapter: res.Adapter, ExitCode: res.ExitCode, TimedOut: res.TimedOut, Stdout: res.Stdout, Stderr: res.Stderr,
		Truncated: res.Truncated, DurationMs: res.Duration.Milliseconds(), Dangerous: res.BlastRadius.Dangerous,
		BlastPaths: res.BlastRadius.Matches, BlastReason: res.BlastRadius.Callout, ApprovalID: approvalID,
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
// high-blast-radius change) and its card is not approved; a deploy refused
// for want of any card opens a pending one for a human to decide.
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
	if body.Adapter == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "adapter is required")
		return
	}
	if s.opts.Deployer == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no deploy executor is configured on this hub")
		return
	}
	target := cmp.Or(body.BeadID, body.Adapter)
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDeploy, Target: target}
	detail := map[string]any{"adapter": body.Adapter, "bead": body.BeadID}
	ev.Detail = detail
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
	case found && !deployApprovalMatches(approval, repo.HubRepoID, target, body.Adapter):
		s.deny(w, r, ev, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s is not a deploy approval of adapter %s for %s in %s", approval.ApprovalID, body.Adapter, target, repo.HubRepoID))
		return
	}
	state := hubdeploy.ApprovalNone
	if found {
		state = hubdeploy.ApprovalState(approval.Status)
		detail["approvalId"], detail["approval"] = approval.ApprovalID, approval.Status
	}
	res, err := s.opts.Deployer.Execute(r.Context(), hubdeploy.Request{
		Adapter: body.Adapter, HubRepoID: repo.HubRepoID, Bead: body.BeadID, ChangedFiles: body.ChangedFiles,
		DeployHold: rt.DeployHold, Approval: state,
	})
	var failed *hubdeploy.FailedError
	switch {
	case errors.Is(err, hubdeploy.ErrDeployHold):
		msg := "deploy_hold is set for " + repo.HubRepoID
		if rt.HoldReason != "" {
			msg += ": " + rt.HoldReason
		}
		s.deny(w, r, ev, http.StatusConflict, "deploy-hold", msg)
		return
	case errors.Is(err, hubdeploy.ErrUnknownAdapter):
		s.deny(w, r, ev, http.StatusNotFound, "unknown-adapter", err.Error())
		return
	case errors.Is(err, hubdeploy.ErrApprovalRequired):
		s.deployNeedsApproval(w, r, st, repo, ev, body, target, approval, found, res, err)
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
	if body.BeadID != "" {
		if bw, berr := s.beadWriter(repo); berr == nil {
			if nerr := bw.Note(body.BeadID, fmt.Sprintf("lotan-server deployed adapter %s (%s)", body.Adapter, res.Duration.Round(time.Second))); nerr != nil {
				s.log.Warn("deploy bead note failed", "bead", body.BeadID, "err", nerr)
			}
		}
	}
	s.succeed(w, r, ev, http.StatusOK, newDeployResponse(res, approval.ApprovalID))
}

// deployNeedsApproval answers a deploy refused for want of approval: 409,
// opening a pending card when the target has none yet.
func (s *Server) deployNeedsApproval(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, ev AuditEvent,
	body deployRequest, target string, approval hubstore.Approval, found bool, res hubdeploy.Result, cause error,
) {
	if !found {
		details, _ := json.Marshal(map[string]any{
			"adapter": body.Adapter, "bead": body.BeadID, "changedFiles": body.ChangedFiles,
			"dangerous": res.BlastRadius.Dangerous, "callout": res.BlastRadius.Callout,
		})
		created, err := st.PutApproval(r.Context(), hubstore.Approval{
			HubRepoID: repo.HubRepoID, Kind: approvalKindDeploy, TargetRef: target,
			Summary: fmt.Sprintf("Deploy %s for %s", body.Adapter, target), DetailsJSON: string(details), CreatedAt: s.auth.now(),
		})
		if err != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", "deploy needs approval and no approval card could be opened: "+err.Error())
			return
		}
		approval = created
		s.publish(ChangeApprovals, repo.HubRepoID)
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

// ---- approvals ----

var approvalStatuses = []string{hubstore.ApprovalPending, hubstore.ApprovalApproved, hubstore.ApprovalRejected, hubstore.ApprovalWithdrawn}

// handleApprovalList serves GET /api/v1/approvals?hub_repo_id=&status=&kind=.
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
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := struct {
		Approvals []approvalView `json:"approvals"`
	}{Approvals: make([]approvalView, 0, len(list))}
	for _, a := range list {
		out.Approvals = append(out.Approvals, newApprovalView(a))
	}
	writeJSON(w, http.StatusOK, out)
}

type approvalDecideRequest struct {
	// Decision is approve or reject.
	Decision string `json:"decision"`
	Note     string `json:"note"`
}

// handleApprovalDecide serves POST /api/v1/approvals/{approvalId}/decide
// (human only). The first decision wins (409 afterwards). Approving a
// release-train card opens the capability window. The decision wakes the
// connected supervisors and the server flow waiting on it.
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
	id := r.PathValue("approvalId")
	ev := AuditEvent{Action: actionApprovalDecide, Target: id, Reason: body.Note, Detail: map[string]any{"decision": status}}
	a, err := st.GetApproval(r.Context(), id)
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "approval-not-found", "no such approval: "+id)
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	ev.Repo = a.HubRepoID
	if a.Kind == approvalKindRenovateMerge && status == hubstore.ApprovalApproved {
		s.decideRenovateMergeApproval(w, r, st, a, body.Note, ev)
		return
	}
	if a.Kind == approvalKindReleasePRMerge && status == hubstore.ApprovalApproved {
		s.decideReleasePRMergeApproval(w, r, st, a, body.Note, ev)
		return
	}
	err = st.ResolveApproval(r.Context(), hubstore.ApprovalDecision{ApprovalID: id, Status: status, DecidedBy: actor(r), Note: body.Note, Now: s.auth.now()})
	switch {
	case errors.Is(err, hubstore.ErrApprovalNotPending):
		s.deny(w, r, ev, http.StatusConflict, "already-decided", fmt.Sprintf("approval %s is already %s", id, a.Status))
		return
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if a.Kind == approvalKindReleaseTrain && status == hubstore.ApprovalApproved {
		rt, err := releaseTrain(r.Context(), st, a.HubRepoID)
		if err == nil {
			_, err = s.openWindow(r.Context(), st, rt, actor(r), body.Note)
		}
		if err != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", "approved, but the capability window did not open: "+err.Error())
			return
		}
	}
	if decided, err := st.GetApproval(r.Context(), id); err == nil {
		a = decided
	}
	s.publish(ChangeApprovals, a.HubRepoID)
	s.approvalDecided(r.Context(), a)
	s.succeed(w, r, ev, http.StatusOK, newApprovalView(a))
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
	wantTarget := "#" + strconv.Itoa(details.PRNumber)
	if !strings.EqualFold(details.Repo, a.HubRepoID) || a.TargetRef != wantTarget {
		s.deny(w, r, decideEv, http.StatusConflict, "approval-mismatch",
			fmt.Sprintf("approval %s payload (%s %s) does not match card (%s %s)", a.ApprovalID, details.Repo, wantTarget, a.HubRepoID, a.TargetRef))
		return
	}
	method := supervisorforge.MergeMethod(details.MergeMethod)
	mergeEv := AuditEvent{
		Repo:   a.HubRepoID,
		Action: actionPRMerge,
		Target: wantTarget,
		Reason: note,
		Detail: map[string]any{
			"approvalId": a.ApprovalID,
			"headSha":    details.HeadSHA,
			"method":     method,
			"gate":       details.Gate,
		},
	}
	repo, err := st.GetRepo(r.Context(), a.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		s.fail(w, r, mergeEv, http.StatusNotFound, "repo-not-found", "no such repository: "+a.HubRepoID)
		return
	case err != nil:
		s.fail(w, r, mergeEv, http.StatusInternalServerError, "internal", err.Error())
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
	if !strings.EqualFold(pr.HeadSHA, details.HeadSHA) {
		s.deny(w, r, mergeEv, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the approved %s", pr.Number, pr.HeadSHA, details.HeadSHA))
		return
	}
	if ready, code, reason := releasetrain.CheckMergeReadiness(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus); !ready {
		mergeEv.Detail = map[string]any{
			"approvalId":    a.ApprovalID,
			"headSha":       details.HeadSHA,
			"method":        method,
			"gate":          details.Gate,
			"readinessCode": code,
		}
		s.deny(w, r, mergeEv, http.StatusConflict, code, reason)
		return
	}
	req := hubcloseout.MergeRequest{
		Number:        pr.Number,
		HeadSHA:       details.HeadSHA,
		Method:        method,
		Title:         pr.Title,
		HeadRef:       pr.HeadRef,
		PRLabels:      pr.Labels,
		Mode:          releasetrain.Mode(rt.Mode),
		ReleaseHold:   rt.ReleaseHold,
		HumanOverride: true,
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		s.gateRefusal(w, r, mergeEv, err)
		return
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
		s.fail(w, r, decideEv, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if decided, gerr := st.GetApproval(r.Context(), a.ApprovalID); gerr == nil {
		a = decided
	}
	decideEv.Outcome = AuditOK
	s.auditBestEffort(r, decideEv)
	s.publish(ChangeApprovals, a.HubRepoID)

	class := releasetrain.ClassifyPR(releasetrain.PRInput{
		Title: req.Title, HeadRef: req.HeadRef, Labels: req.PRLabels,
	}).String()
	mergeEv.Detail = map[string]any{
		"approvalId":     a.ApprovalID,
		"headSha":        details.HeadSHA,
		"method":         method,
		"gate":           details.Gate,
		"classification": class,
		"mode":           rt.Mode,
	}
	if err := s.opts.PullRequests.MergePR(r.Context(), repo, req); err != nil {
		s.approvalDecided(r.Context(), a)
		if errors.Is(err, hubcloseout.ErrMergeBlocked) {
			s.gateRefusal(w, r, mergeEv, err)
			return
		}
		s.fail(w, r, mergeEv, http.StatusBadGateway, "forge-error", err.Error())
		return
	}
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.approvalDecided(r.Context(), a)
	s.succeed(w, r, mergeEv, http.StatusOK, newApprovalView(a))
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
	p, _ := PrincipalFrom(r.Context())
	allowed := map[string]bool{} // hubRepoID -> verdict, so each repo is resolved once
	out := struct {
		ReleasePRs []releasePRView `json:"releasePrs"`
	}{ReleasePRs: make([]releasePRView, 0, len(list))}
	for _, row := range list {
		ok, seen := allowed[row.HubRepoID]
		if !seen {
			ok = p.AllowsRepo("")
			if !ok {
				repo, gerr := st.GetRepo(r.Context(), row.HubRepoID)
				ok = gerr == nil && p.AllowsRepo(repo.RepoName)
			}
			allowed[row.HubRepoID] = ok
		}
		if ok {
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
	if rt.ReleaseHold {
		s.deny(w, r, mergeEv, http.StatusConflict, "release-train-blocked", "a release hold is active")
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
	if !strings.EqualFold(pr.HeadSHA, details.HeadSHA) {
		s.deny(w, r, mergeEv, http.StatusConflict, "head-moved", fmt.Sprintf("#%d head is %s, not the approved %s", pr.Number, pr.HeadSHA, details.HeadSHA))
		return
	}
	allowNoChecks := s.opts.ReleaseAllowNoChecks != nil && s.opts.ReleaseAllowNoChecks(repo)
	if ready, code, reason := releasetrain.CheckMergeReadinessWithOptions(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus, allowNoChecks); !ready {
		mergeEv.Detail = mergeDetail(map[string]any{"readinessCode": code})
		s.deny(w, r, mergeEv, http.StatusConflict, code, reason)
		return
	}
	req := hubcloseout.MergeRequest{
		Number:        pr.Number,
		HeadSHA:       details.HeadSHA,
		Method:        method,
		Title:         pr.Title,
		HeadRef:       pr.HeadRef,
		PRLabels:      pr.Labels,
		Mode:          releasetrain.Mode(rt.Mode),
		ReleaseHold:   rt.ReleaseHold,
		HumanOverride: true,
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
	decideEv.Outcome = AuditOK
	s.auditBestEffort(dr, decideEv)
	s.publish(ChangeApprovals, a.HubRepoID)

	mergeEv.Detail = mergeDetail(map[string]any{"classification": class, "mode": rt.Mode})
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
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.publish(ChangeReleasePRs, repo.HubRepoID)
	s.approvalDecided(mctx, a)
	s.succeed(w, mr, mergeEv, http.StatusOK, newApprovalView(a))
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

// releaseInFlight returns a tracked release PR of the repository, other than
// except, that is still merging or verifying_release, or nil. An untracked PR
// has no row and so is not represented here.
func releaseInFlight(ctx context.Context, st hubstore.Store, hubRepoID string, except int) (*hubstore.ReleasePR, error) {
	rows, err := st.ListReleasePRs(ctx, hubstore.ReleasePRFilter{
		HubRepoID: hubRepoID,
		States:    []string{hubstore.ReleasePRMerging, hubstore.ReleasePRVerifyingRelease},
	})
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(rows, func(p hubstore.ReleasePR) bool { return p.PRNumber != except }); i >= 0 {
		return &rows[i], nil
	}
	return nil, nil
}

func releaseInFlightMsg(hubRepoID string, p *hubstore.ReleasePR) string {
	return fmt.Sprintf("release PR #%d of %s is still %s", p.PRNumber, hubRepoID, p.State)
}

// approvalDecided wakes whatever waits on a decided approval: the configured
// server flow hook and the connected supervisors.
func (s *Server) approvalDecided(ctx context.Context, a hubstore.Approval) {
	if s.opts.ApprovalDecided != nil {
		s.opts.ApprovalDecided(ctx, a)
	}
	details, _ := json.Marshal(map[string]string{"status": a.Status, "targetRef": a.TargetRef, "decidedBy": a.DecidedBy})
	wake := &hubpb.SupervisorWake{
		Flow: a.Kind, Kind: "approval-decided", HubRepoId: a.HubRepoID, Target: a.ApprovalID,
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
	rows, err := st.ListAudit(r.Context(), f)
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
			ActorTokenID: e.ActorTokenID, HubRepoID: e.HubRepoID, Action: e.Action, Target: e.Target,
			Outcome: e.Outcome, Reason: e.Reason, Detail: rawJSON(e.DetailJSON),
		})
	}
	writeJSON(w, http.StatusOK, out)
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
