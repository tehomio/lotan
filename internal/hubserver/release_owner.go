package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// Release-owner audit actions, wake identity, and error codes.
const (
	actionReleaseOwnerTake   = "release_owner.take"
	actionReleaseOwnerReturn = "release_owner.return"

	WakeFlowReleaseOwner        = "release-owner"
	WakeKindReleaseOwnerChanged = "release-owner-changed"
	WakeKindReleasePlanFrozen   = "release-plan-frozen"

	codeReleaseOwnedByOther = "release-owned-by-other"
	codeOwnerChanged        = "owner-changed"

	maxReleaseOwnerNoteBytes = 1024
	maxParentLookupDepth     = 16
)

type releaseOwnerView struct {
	Schema       string   `json:"schema"`
	HubRepoID    string   `json:"hubRepoId"`
	OwnerRole    string   `json:"ownerRole"`
	OwnerName    string   `json:"ownerName"`
	OwnerTokenID string   `json:"ownerTokenId,omitempty"`
	PRs          []int    `json:"prs"`
	Epics        []string `json:"epics"`
	Note         string   `json:"note,omitempty"`
	TakenAt      string   `json:"takenAt,omitempty"`
	LastActiveAt string   `json:"lastActiveAt,omitempty"`
	Generation   int64    `json:"generation"`
}

type releaseOwnerPutRequest struct {
	PRs                []int    `json:"prs"`
	Epics              []string `json:"epics"`
	Note               string   `json:"note"`
	ExpectedGeneration *int64   `json:"expectedGeneration"`
}

func defaultReleaseOwnerView(hubRepoID string) releaseOwnerView {
	return releaseOwnerView{
		Schema:    hubstore.ReleaseOwnerSchema,
		HubRepoID: hubRepoID,
		OwnerRole: RoleSupervisor,
		OwnerName: RoleSupervisor,
		PRs:       []int{},
		Epics:     []string{},
	}
}

func newReleaseOwnerView(hubRepoID string, rec hubstore.ReleaseOwner) releaseOwnerView {
	prs := rec.PRs
	if prs == nil {
		prs = []int{}
	}
	epics := rec.Epics
	if epics == nil {
		epics = []string{}
	}
	v := releaseOwnerView{
		Schema:       hubstore.ReleaseOwnerSchema,
		HubRepoID:    hubRepoID,
		OwnerRole:    rec.OwnerRole,
		OwnerName:    rec.OwnerName,
		OwnerTokenID: rec.OwnerTokenID,
		PRs:          prs,
		Epics:        epics,
		Note:         rec.Note,
		Generation:   rec.Generation,
	}
	if !rec.TakenAt.IsZero() {
		v.TakenAt = formatTime(rec.TakenAt)
	}
	if !rec.LastActiveAt.IsZero() {
		v.LastActiveAt = formatTime(rec.LastActiveAt)
	}
	return v
}

// handleReleaseOwnerGet serves GET /api/v1/repos/{repoId}/release-owner.
func (s *Server) handleReleaseOwnerGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	if !allowsRepo(r, repo.RepoName) {
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID))
		return
	}
	rec, err := st.GetReleaseOwner(r.Context(), repo.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeJSON(w, http.StatusOK, defaultReleaseOwnerView(repo.HubRepoID))
	case err != nil:
		s.log.Error("release owner read failed", "repo", repo.HubRepoID, "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "release owner record is unreadable")
	default:
		writeJSON(w, http.StatusOK, newReleaseOwnerView(repo.HubRepoID, rec))
	}
}

// handleReleaseOwnerPut serves PUT /api/v1/repos/{repoId}/release-owner: the
// calling admin takes over (or updates) release ownership for the repository.
func (s *Server) handleReleaseOwnerPut(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleaseOwnerTake)
	if !ok {
		return
	}
	var body releaseOwnerPutRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	for _, n := range body.PRs {
		if n <= 0 {
			writeError(w, http.StatusBadRequest, "bad-request", "prs must contain positive pull request numbers")
			return
		}
	}
	epics := make([]string, 0, len(body.Epics))
	for _, e := range body.Epics {
		e = strings.TrimSpace(e)
		if e == "" || !beads.ValidID(e) {
			writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("epics entry %q is not a valid bead id", e))
			return
		}
		epics = append(epics, e)
	}
	note := redact.Secrets(strings.TrimSpace(body.Note))
	if len(note) > maxReleaseOwnerNoteBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxReleaseOwnerNoteBytes))
		return
	}
	if body.ExpectedGeneration != nil && *body.ExpectedGeneration < 0 {
		writeError(w, http.StatusBadRequest, "bad-request", "expectedGeneration must be non-negative")
		return
	}
	p, _ := PrincipalFrom(r.Context())
	ownerName := p.Name
	if ownerName == "" {
		ownerName = p.Role
	}
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionReleaseOwnerTake,
		Target: repo.HubRepoID,
		Detail: map[string]any{
			"ownerName": ownerName, "prs": body.PRs, "epics": epics, "note": note,
		},
	}
	rec, err := st.SetReleaseOwner(r.Context(), hubstore.ReleaseOwnerUpdate{
		HubRepoID:          repo.HubRepoID,
		OwnerRole:          p.Role,
		OwnerName:          ownerName,
		OwnerTokenID:       p.TokenID,
		OwnerSubject:       p.Subject,
		PRs:                body.PRs,
		Epics:              epics,
		Note:               note,
		ExpectedGeneration: body.ExpectedGeneration,
		Now:                s.auth.now(),
	})
	switch {
	case errors.Is(err, hubstore.ErrReleaseOwnerConflict):
		s.deny(w, r, ev, http.StatusConflict, codeOwnerChanged, "release owner changed concurrently; re-read and retry")
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	ev.Detail = map[string]any{
		"ownerName": rec.OwnerName, "prs": rec.PRs, "epics": rec.Epics, "note": rec.Note, "generation": rec.Generation,
	}
	view := newReleaseOwnerView(repo.HubRepoID, rec)
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.wakeReleaseOwnerChanged(r.Context(), repo, view, "taken")
	s.deployAuthChanged(r, repo.HubRepoID) // effective follows admin release ownership
	s.succeed(w, r, ev, http.StatusOK, view)
}

// handleReleaseOwnerDelete serves DELETE /api/v1/repos/{repoId}/release-owner:
// returns release ownership to the supervisor.
func (s *Server) handleReleaseOwnerDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionReleaseOwnerReturn)
	if !ok {
		return
	}
	ev := AuditEvent{
		Repo:   repo.HubRepoID,
		Action: actionReleaseOwnerReturn,
		Target: repo.HubRepoID,
	}
	if err := st.DeleteReleaseOwner(r.Context(), repo.HubRepoID); err != nil {
		s.failInternal(w, r, ev, err)
		return
	}
	view := defaultReleaseOwnerView(repo.HubRepoID)
	s.publish(ChangeReleaseTrain, repo.HubRepoID)
	s.wakeReleaseOwnerChanged(r.Context(), repo, view, "returned")
	s.deployAuthChanged(r, repo.HubRepoID) // effective follows admin release ownership
	s.succeed(w, r, ev, http.StatusOK, view)
}

func (s *Server) wakeReleaseOwnerChanged(ctx context.Context, repo hubstore.Repo, view releaseOwnerView, change string) {
	details, _ := json.Marshal(map[string]any{
		"severity":   string(supervisorflows.WakeActionable),
		"change":     change,
		"ownerRole":  view.OwnerRole,
		"ownerName":  view.OwnerName,
		"prs":        view.PRs,
		"epics":      view.Epics,
		"note":       view.Note,
		"generation": view.Generation,
	})
	summary := fmt.Sprintf("release ownership for %s returned to supervisor", repo.HubRepoID)
	if view.OwnerRole == RoleAdmin {
		summary = fmt.Sprintf("release ownership for %s taken by %s", repo.HubRepoID, view.OwnerName)
	}
	wake := &hubpb.SupervisorWake{
		Flow:        WakeFlowReleaseOwner,
		Kind:        WakeKindReleaseOwnerChanged,
		HubRepoId:   repo.HubRepoID,
		Target:      repo.HubRepoID,
		Summary:     summary,
		DetailsJson: string(details),
	}
	wctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
	defer cancel()
	if _, err := s.SendSupervisorWakeForRepo(wctx, repo.RepoName, wake); err != nil && !errors.Is(err, ErrSupervisorOffline) {
		s.log.Debug("release owner wake not delivered", "repo", repo.HubRepoID, "err", err)
	}
}

func (s *Server) wakeReleasePlanFrozen(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan, owner hubstore.ReleaseOwner, frozenBy, reason string) {
	details, _ := json.Marshal(map[string]any{
		"severity":   string(supervisorflows.WakeActionable),
		"planId":     plan.PlanID,
		"ownerRole":  owner.OwnerRole,
		"ownerName":  owner.OwnerName,
		"frozenBy":   frozenBy,
		"reason":     reason,
		"generation": owner.Generation,
	})
	summary := fmt.Sprintf("release plan %s for %s frozen by %s while owned by %s", plan.PlanID, repo.HubRepoID, frozenBy, owner.OwnerName)
	wake := &hubpb.SupervisorWake{
		Flow:        WakeFlowReleaseOwner,
		Kind:        WakeKindReleasePlanFrozen,
		HubRepoId:   repo.HubRepoID,
		Target:      plan.PlanID,
		Summary:     summary,
		DetailsJson: string(details),
	}
	wctx, cancel := context.WithTimeout(ctx, dispatchSendTimeout)
	defer cancel()
	if _, err := s.SendSupervisorWakeForRepo(wctx, repo.RepoName, wake); err != nil && !errors.Is(err, ErrSupervisorOffline) {
		s.log.Debug("release plan frozen wake not delivered", "repo", repo.HubRepoID, "plan", plan.PlanID, "err", err)
	}
}

const waitingReleaseOwnerPrefix = "waiting: release owned by "

func waitingReleaseOwnerReason(ownerName string) string {
	return waitingReleaseOwnerPrefix + ownerName
}

func releaseAdminOwner(ctx context.Context, st hubstore.Store, hubRepoID string) (*hubstore.ReleaseOwner, error) {
	owner, err := st.GetReleaseOwner(ctx, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if owner.OwnerRole != RoleAdmin {
		return nil, nil
	}
	return &owner, nil
}

// ownerCheckResult describes how an action relates to the repository's current
// release owner.
type ownerCheckResult struct {
	warnings  []string
	conflict  bool
	ownerName string
	isOwner   bool
}

// isReleaseOwner reports whether the request's principal is the recorded admin
// owner. A supervisor runtime acting on an admin token (X-Lotan-Actor:
// supervisor/...) is treated as a non-owner so it receives a conflict warning.
// An admin signed in through OIDC is the owner only under the recorded subject:
// the username behind its actor name can be reused by another person.
func isReleaseOwner(ctx context.Context, owner hubstore.ReleaseOwner) bool {
	p, ok := PrincipalFrom(ctx)
	if !ok || p.Role != RoleAdmin {
		return false
	}
	if strings.HasPrefix(DeclaredActorFrom(ctx), "supervisor/") {
		return false
	}
	if owner.OwnerSubject != "" || p.Subject != "" {
		return p.Subject == owner.OwnerSubject && p.TokenID == owner.OwnerTokenID
	}
	if owner.OwnerTokenID != "" || p.TokenID != "" {
		return p.TokenID == owner.OwnerTokenID && p.Name == owner.OwnerName
	}
	return p.Name == owner.OwnerName
}

// checkReleaseOwner enforces release ownership for a guarded action. When it
// returns ok=false, it has already audited and written the refusal or 503.
func (s *Server) checkReleaseOwner(
	w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo, ev *AuditEvent,
	applies func(owner hubstore.ReleaseOwner) (bool, error),
) (ownerCheckResult, bool) {
	owner, err := st.GetReleaseOwner(r.Context(), repo.HubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return ownerCheckResult{}, true
	}
	if err != nil {
		if !isAdmin(r) {
			s.log.Warn("release owner record unreadable", "repo", repo.HubRepoID, "err", err)
			s.fail(w, r, *ev, http.StatusServiceUnavailable, "unavailable", "release owner record is unreadable")
			return ownerCheckResult{}, false
		}
		s.log.Warn("release owner record unreadable; admin action proceeding with warning", "repo", repo.HubRepoID, "err", err)
		return ownerCheckResult{warnings: []string{"release-owner-unreadable"}}, true
	}
	if owner.OwnerRole != RoleAdmin {
		return ownerCheckResult{}, true
	}
	if isReleaseOwner(r.Context(), owner) {
		return ownerCheckResult{isOwner: true}, true
	}
	matched, err := applies(owner)
	if err != nil {
		if !isAdmin(r) {
			s.log.Warn("release owner scope check failed", "repo", repo.HubRepoID, "err", err)
			s.fail(w, r, *ev, http.StatusServiceUnavailable, "unavailable", "release owner scope could not be checked")
			return ownerCheckResult{}, false
		}
		s.log.Warn("release owner scope check failed; admin action proceeding with warning", "repo", repo.HubRepoID, "err", err)
		return ownerCheckResult{warnings: []string{"release-owner-scope-unchecked"}}, true
	}
	if !matched {
		return ownerCheckResult{}, true
	}
	if !isAdmin(r) {
		msg := fmt.Sprintf("release for %s is owned by %s", repo.HubRepoID, owner.OwnerName)
		if owner.Note != "" {
			msg += " (" + owner.Note + ")"
		}
		m, ok := ev.Detail.(map[string]any)
		if !ok || m == nil {
			m = map[string]any{}
			ev.Detail = m
		}
		m["ownerName"] = owner.OwnerName
		s.deny(w, r, withAuditRefusal(*ev, msg), http.StatusConflict, codeReleaseOwnedByOther, msg)
		return ownerCheckResult{}, false
	}
	res := ownerCheckResult{
		warnings:  []string{"release-owned-by:" + owner.OwnerName},
		conflict:  true,
		ownerName: owner.OwnerName,
	}
	applyOwnerConflictDetail(ev, res)
	return res, true
}

func applyOwnerConflictDetail(ev *AuditEvent, res ownerCheckResult) {
	if !res.conflict {
		return
	}
	m, ok := ev.Detail.(map[string]any)
	if !ok || m == nil {
		m = map[string]any{}
		ev.Detail = m
	}
	m["ownerConflict"] = true
	m["ownerName"] = res.ownerName
}

func (s *Server) touchOwnerIfNeeded(ctx context.Context, st hubstore.Store, hubRepoID string, res ownerCheckResult) {
	if !res.isOwner {
		return
	}
	if err := st.TouchReleaseOwner(ctx, hubRepoID, s.auth.now()); err != nil {
		s.log.Debug("touch release owner failed", "repo", hubRepoID, "err", err)
	}
}

func ownerCoversPR(owner hubstore.ReleaseOwner, pr supervisorforge.PRSummary) bool {
	return slices.Contains(owner.PRs, pr.Number) || releasetrain.IsReleasePleasePR(pr.HeadRef, pr.Labels)
}

func ownerCoversFixesBead(owner hubstore.ReleaseOwner, bw BeadWriter, fixesBead string) (bool, error) {
	if fixesBead == "" || len(owner.Epics) == 0 {
		return false, nil
	}
	if slices.Contains(owner.Epics, fixesBead) {
		return true, nil
	}
	cur := fixesBead
	visited := map[string]bool{cur: true}
	for range maxParentLookupDepth {
		rec, err := bw.Show(cur)
		if err != nil {
			return false, fmt.Errorf("release owner check: look up bead %s: %w", cur, err)
		}
		parent := beadParentID(rec)
		if parent == "" {
			return false, nil
		}
		if slices.Contains(owner.Epics, parent) {
			return true, nil
		}
		if visited[parent] {
			return false, nil
		}
		visited[parent] = true
		cur = parent
	}
	return false, nil
}

func beadParentID(rec beads.Record) string {
	if p := strings.TrimSpace(rec.Parent); p != "" {
		return p
	}
	for _, dep := range rec.Dependencies {
		if dep.DependencyType == "parent-child" && strings.TrimSpace(dep.ID) != "" {
			return strings.TrimSpace(dep.ID)
		}
		if dep.Type == "parent-child" && strings.TrimSpace(dep.DependsOnID) != "" {
			return strings.TrimSpace(dep.DependsOnID)
		}
	}
	return ""
}
