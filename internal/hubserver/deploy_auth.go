package hubserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Repo-level blanket deploy authorization (hub_deploy_auth). GET is open to
// an admin, a repository-scoped supervisor and a repository-scoped worker
// (requireAuth's narrow read-only exception); PUT and DELETE are human-only
// (humanOnlyRoute + requireHuman). Every grant or revocation is audited,
// published as the SSE event "deploy-auth" (NotifyStore) and pushed to the
// repository's connected workers as a ConnectResponse DeployAuthState.

// Audit action names of the deploy authorization routes.
const (
	actionDeployAuthGrant  = "deploy_auth.grant"
	actionDeployAuthRevoke = "deploy_auth.revoke"
)

// maxDeployAuthNoteBytes bounds the note of a grant or a revocation.
const maxDeployAuthNoteBytes = 256

// Deploy authorization statuses (HubDeployAuthStatus.status).
const (
	deployAuthNone    = "none"
	deployAuthActive  = "active"
	deployAuthExpired = "expired"
	deployAuthRevoked = "revoked"
)

// evalDeployAuth evaluates hubRepoID's stored grant against now and the
// repository's live release-train deploy_hold and release_hold. A repository without a grant
// is status none; a store failure is returned.
func evalDeployAuth(ctx context.Context, st hubstore.Store, hubRepoID string, now time.Time) (*hubpb.HubDeployAuthStatus, *hubstore.DeployAuth, error) {
	rt, err := releaseTrain(ctx, st, hubRepoID)
	if err != nil {
		return nil, nil, err
	}
	out := &hubpb.HubDeployAuthStatus{HubRepoId: hubRepoID, Status: deployAuthNone, DeployHold: rt.DeployHold, EvaluatedAt: now.UTC().Format(time.RFC3339)}
	if rt.DeployHold {
		out.HoldReason = rt.HoldReason
	}
	d, err := st.GetDeployAuth(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return out, nil, nil
	case err != nil:
		return nil, nil, err
	case d.GrantID == "":
		return out, nil, nil
	}
	out.Grant = &hubpb.HubDeployAuthGrant{
		GrantId: d.GrantID, GrantedBy: d.GrantedBy, GrantedAt: formatTime(d.GrantedAt), NoExpiry: d.NoExpiry, Note: d.Note,
	}
	if d.ExpiresAt != nil && !d.NoExpiry {
		out.Grant.ExpiresAt = formatTime(*d.ExpiresAt)
	}
	switch {
	case d.RevokedAt != nil:
		out.Status = deployAuthRevoked
		out.RevokedBy, out.RevokedAt, out.RevokeNote = d.RevokedBy, formatTime(*d.RevokedAt), d.RevokeNote
	case d.ActiveAt(now):
		out.Status, out.Active = deployAuthActive, true
	default:
		out.Status = deployAuthExpired
	}
	// A release hold (a person's, or a release run's freeze) stops an
	// unattended deploy like deploy_hold does; a person's approval still
	// deploys under it.
	out.Effective = out.Active && !out.DeployHold && !rt.ReleaseHold && !adminOwnsRelease(ctx, st, hubRepoID)
	return out, &d, nil
}

// adminOwnsRelease reports whether an admin holds hubRepoID's release
// ownership, under which no hosted deploy runs whatever the grant. A record
// that cannot be read counts as held (fail closed).
func adminOwnsRelease(ctx context.Context, st hubstore.Store, hubRepoID string) bool {
	own, err := st.GetReleaseOwner(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return false
	case err != nil:
		return true
	}
	return own.OwnerRole == RoleAdmin
}

// deployAuthState flattens an evaluated status into the gRPC push message.
func deployAuthState(st *hubpb.HubDeployAuthStatus) *hubpb.DeployAuthState {
	g := st.GetGrant()
	return &hubpb.DeployAuthState{
		HubRepoId: st.GetHubRepoId(), GrantId: g.GetGrantId(), GrantedBy: g.GetGrantedBy(), GrantedAt: g.GetGrantedAt(),
		ExpiresAt: g.GetExpiresAt(), NoExpiry: g.GetNoExpiry(), Note: g.GetNote(),
		RevokedBy: st.GetRevokedBy(), RevokedAt: st.GetRevokedAt(), RevokeNote: st.GetRevokeNote(),
		DeployHold: st.GetDeployHold(), HoldReason: st.GetHoldReason(), Active: st.GetActive(), Effective: st.GetEffective(),
		Status: st.GetStatus(), EvaluatedAt: st.GetEvaluatedAt(),
	}
}

// deployAuthStateFunc is the Service's DeployAuthState evaluator over st; nil
// when the hub has no store.
func deployAuthStateFunc(st hubstore.Store, now func() time.Time) func(context.Context, string) (*hubpb.DeployAuthState, error) {
	if st == nil {
		return nil
	}
	if now == nil {
		now = time.Now
	}
	return func(ctx context.Context, hubRepoID string) (*hubpb.DeployAuthState, error) {
		status, _, err := evalDeployAuth(ctx, st, hubRepoID, now())
		if err != nil {
			return nil, err
		}
		return deployAuthState(status), nil
	}
}

// deployAuthChanged pushes hubRepoID's new DeployAuthState to its connected
// workers. The push outlives the request's cancellation only up to the
// per-connection send bound.
func (s *Server) deployAuthChanged(r *http.Request, hubRepoID string) {
	s.svc.BroadcastDeployAuth(context.WithoutCancel(r.Context()), hubRepoID)
}

// repoDeployAuth evaluates repo's status for an embedding list response,
// logging (and omitting) a failure.
func (s *Server) repoDeployAuth(ctx context.Context, st hubstore.Store, hubRepoID string) *hubpb.HubDeployAuthStatus {
	status, _, err := evalDeployAuth(ctx, st, hubRepoID, s.auth.now())
	if err != nil {
		s.log.Warn("deploy auth status unavailable", "hub_repo", hubRepoID, "err", err)
		return nil
	}
	return status
}

// handleDeployAuthGet serves GET /api/v1/repos/{repoId}/deploy-auth: the
// repository's grant evaluated live against deploy_hold.
func (s *Server) handleDeployAuthGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	switch allowed, err := principalAllowsHubRepo(r, st, repo.HubRepoID); {
	case err != nil:
		s.writeInternal(w, err)
		return
	case !allowed:
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID))
		return
	}
	status, _, err := evalDeployAuth(r.Context(), st, repo.HubRepoID, s.auth.now())
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	writeProto(w, http.StatusOK, status)
}

// deployAuthExpiry validates a grant request's lifetime: exactly one of a
// positive duration, a future expires_at, or no_expiry. It returns the
// expiry (nil for no_expiry) or the 400 message.
func deployAuthExpiry(body *hubpb.HubDeployAuthGrantRequest, now time.Time) (*time.Time, string) {
	dur, exp := strings.TrimSpace(body.GetDuration()), strings.TrimSpace(body.GetExpiresAt())
	set := 0
	for _, b := range []bool{dur != "", exp != "", body.GetNoExpiry()} {
		if b {
			set++
		}
	}
	switch {
	case set == 0:
		return nil, "set exactly one of duration, expires_at or no_expiry"
	case set > 1:
		return nil, "duration, expires_at and no_expiry are mutually exclusive"
	case body.GetNoExpiry():
		return nil, ""
	case dur != "":
		d, err := time.ParseDuration(dur)
		if err != nil || d <= 0 {
			return nil, fmt.Sprintf("duration %q must be a positive Go duration such as 24h", dur)
		}
		t := now.Add(d).UTC()
		return &t, ""
	}
	t, err := time.Parse(time.RFC3339, exp)
	if err != nil {
		return nil, fmt.Sprintf("expires_at %q must be RFC 3339", exp)
	}
	if !t.After(now) {
		return nil, fmt.Sprintf("expires_at %q is not in the future", exp)
	}
	t = t.UTC()
	return &t, ""
}

// handleDeployAuthPut serves PUT /api/v1/repos/{repoId}/deploy-auth (human
// only): grant, or replace, the repository's blanket deploy authorization.
func (s *Server) handleDeployAuthPut(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDeployAuthGrant)
	if !ok {
		return
	}
	var body hubpb.HubDeployAuthGrantRequest
	if !decodeBody(w, r, &body) {
		return
	}
	now := s.auth.now()
	expires, msg := deployAuthExpiry(&body, now)
	switch {
	case msg != "":
		writeError(w, http.StatusBadRequest, "bad-request", msg)
		return
	case len(body.GetNote()) > maxDeployAuthNoteBytes:
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxDeployAuthNoteBytes))
		return
	}
	note := redact.Secrets(strings.TrimSpace(body.GetNote()))
	detail := map[string]any{"noExpiry": body.GetNoExpiry(), "note": note}
	if expires != nil {
		detail["expiresAt"] = formatTime(*expires)
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDeployAuthGrant, Target: repo.HubRepoID, Detail: detail}
	if prev, err := st.GetDeployAuth(r.Context(), repo.HubRepoID); err == nil && prev.ActiveAt(now) {
		detail["replacedGrantId"] = prev.GrantID
	}
	grant, err := st.PutDeployAuth(r.Context(), hubstore.DeployAuth{
		HubRepoID: repo.HubRepoID, GrantedBy: actor(r), GrantedAt: now, ExpiresAt: expires, NoExpiry: body.GetNoExpiry(), Note: note,
	})
	if err != nil {
		s.failInternal(w, r, ev, err) // never echo database error text
		return
	}
	detail["grantId"] = grant.GrantID
	s.deployAuthChanged(r, repo.HubRepoID)
	s.succeedDeployAuth(w, r, st, ev, repo.HubRepoID)
}

// handleDeployAuthDelete serves DELETE /api/v1/repos/{repoId}/deploy-auth
// (human only): revoke the active grant. Revoking when none is active is an
// idempotent 200.
func (s *Server) handleDeployAuthDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDeployAuthRevoke)
	if !ok {
		return
	}
	var body hubpb.HubDeployAuthRevokeRequest
	if !decodeOptionalBody(w, r, &body) {
		return
	}
	if len(body.GetNote()) > maxDeployAuthNoteBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("note over %d bytes", maxDeployAuthNoteBytes))
		return
	}
	note := redact.Secrets(strings.TrimSpace(body.GetNote()))
	detail := map[string]any{"note": note}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDeployAuthRevoke, Target: repo.HubRepoID, Detail: detail}
	d, revoked, err := st.RevokeDeployAuth(r.Context(), repo.HubRepoID, actor(r), note, s.auth.now())
	if err != nil {
		s.failInternal(w, r, ev, err) // never echo database error text
		return
	}
	detail["revoked"] = revoked
	if d.GrantID != "" {
		detail["grantId"] = d.GrantID
	}
	if revoked {
		s.deployAuthChanged(r, repo.HubRepoID)
	}
	s.succeedDeployAuth(w, r, st, ev, repo.HubRepoID)
}

// succeedDeployAuth audits ev as ok and answers the repository's fresh
// status. The change already happened, so an audit write that fails is a 500.
func (s *Server) succeedDeployAuth(w http.ResponseWriter, r *http.Request, st hubstore.Store, ev AuditEvent, hubRepoID string) {
	ev.Outcome = AuditOK
	if err := s.audit(r.Context(), ev); err != nil {
		s.log.Error("deploy auth changed but its audit row was not written", "action", ev.Action, "target", ev.Target, "err", err)
		writeError(w, http.StatusInternalServerError, "audit-failed", "the action was applied but its audit row could not be written")
		return
	}
	status, _, err := evalDeployAuth(r.Context(), st, hubRepoID, s.auth.now())
	if err != nil {
		s.writeInternal(w, err)
		return
	}
	writeProto(w, http.StatusOK, status)
}

// liveBlanketGrant reads hubRepoID's blanket grant live and returns it when it
// is active now. An explicitly rejected approval is never overridden, so
// rejected (the deploy's card was rejected) yields no grant.
func (s *Server) liveBlanketGrant(ctx context.Context, st hubstore.Store, hubRepoID string, rejected bool) (*hubstore.DeployAuth, error) {
	if rejected {
		return nil, nil
	}
	d, err := st.GetDeployAuth(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case !d.ActiveAt(s.auth.now()):
		return nil, nil
	}
	return &d, nil
}

// blanketGuardrail names why a blanket grant may not stand in for a person's
// approval of body's deploy at commit in repo, or "" when the grant may
// apply (BlanketDeployRefusal, with the server's label guardrail). Every
// tracker or bead read failure refuses the grant (fail closed); err is set
// only when the approval store cannot be listed.
func (s *Server) blanketGuardrail(ctx context.Context, st hubstore.Store, repo hubstore.Repo, body deployRequest, commit string) (why string, err error) {
	var show func(string) (beads.Record, error)
	if strings.TrimSpace(body.BeadID) != "" {
		bw, err := s.beadWriter(repo)
		if err != nil {
			s.log.Warn("blanket deploy guardrail check: tracker unavailable", "bead", body.BeadID, "err", err)
			return "the bead's labels cannot be read", nil
		}
		show = func(id string) (beads.Record, error) {
			rec, err := bw.Show(id)
			if err != nil {
				s.log.Warn("blanket deploy guardrail check: bead unreadable", "bead", id, "err", err)
			}
			return rec, err
		}
	}
	return BlanketDeployRefusal(ctx, st, repo.HubRepoID, body.BeadID, body.Adapter, commit, show,
		func(rec beads.Record) string { return s.beadLabelGuardrail(repo, rec) })
}

// BlanketDeployRefusal names why a blanket grant may not stand in for a
// person's approval of the deploy of bead with adapter at commit in
// hubRepoID, or "" when the grant may apply. The deploy route
// (POST /api/v1/repos/{repoId}/deploy) and the server-hosted DeployRunner
// and DeployFlow share it, so no path deploys under a grant what another
// refuses. The grant binds to a real deploy bead: bead must be an open,
// unblocked, deploy-labelled bead that clears labelGuard (needs-spec,
// needs-human, a server or repository never_unattended token), and no other
// non-withdrawn deploy card of the same adapter (or none recorded) and
// commit may be rejected or be for a guarded bead, so a deploy refused for
// one bead cannot be retried under another. A person-approved card of
// another bead does not count: a person already chose that deploy. An empty
// adapter matches every card. show reads a bead; a nil show or any read
// failure refuses the grant (fail closed). err is set only when the
// approval store cannot be listed.
func BlanketDeployRefusal(ctx context.Context, st approvalLister, hubRepoID, bead, adapter, commit string,
	show func(id string) (beads.Record, error), labelGuard func(beads.Record) string,
) (why string, err error) {
	if strings.TrimSpace(bead) == "" {
		return "names no bead, so its labels cannot be checked", nil
	}
	if show == nil {
		return "the bead's labels cannot be read", nil
	}
	rec, err := show(bead)
	if err != nil {
		return "the bead's labels cannot be read", nil
	}
	if why := labelGuard(rec); why != "" {
		return why, nil
	}
	if !selection.IsDeployBead(selection.ParseBead(rec)) {
		return "is not a deploy bead", nil
	}
	if _, open := beads.WorkableStatuses[strings.ToLower(strings.TrimSpace(rec.Status))]; !open {
		return "is " + cmp.Or(strings.TrimSpace(rec.Status), "of unknown status"), nil
	}
	if blockers := beads.BlockersOf(rec); len(blockers) > 0 {
		return "has open blockers " + strings.Join(blockers, ", "), nil
	}
	if strings.TrimSpace(commit) == "" {
		return "names no commit", nil
	}
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: hubRepoID, Kind: approvalKindDeploy})
	if err != nil {
		return "", err
	}
	guarded := map[string]bool{}
	for _, a := range cards {
		switch {
		case a.TargetRef == bead || a.Status == hubstore.ApprovalWithdrawn:
			continue
		case a.Status == hubstore.ApprovalApproved && a.DecidedBy != ActorHubSupervisor:
			continue // a person chose to deploy this adapter at this commit
		case !commitSHAsMatch(commit, approvalCommit(a)):
			continue
		}
		if recorded := approvalAdapter(a); adapter != "" && recorded != "" && recorded != adapter {
			continue
		}
		if a.Status == hubstore.ApprovalRejected {
			return fmt.Sprintf("is held back: deploy card %s for this adapter and commit was rejected by a person", a.ApprovalID), nil
		}
		if adapter != "" && a.TargetRef == adapter {
			continue // an ad-hoc card names no bead: only its rejection counts
		}
		g, seen := guarded[a.TargetRef]
		if !seen {
			other, rerr := show(a.TargetRef)
			g = rerr != nil || labelGuard(other) != ""
			guarded[a.TargetRef] = g
		}
		if g {
			return fmt.Sprintf("is held back: deploy card %s for this adapter and commit is for a guarded bead", a.ApprovalID), nil
		}
	}
	return "", nil
}

// deployBeadNeverUnattended reports whether the deploy bead carries one of
// repo's never_unattended tokens, so the executor holds it to a per-run
// approved record a blanket grant never waives. With tokens configured, an
// unreadable bead counts as carrying one (fail closed); no bead or no
// tokens is false.
func (s *Server) deployBeadNeverUnattended(repo hubstore.Repo, bead string) bool {
	bead = strings.TrimSpace(bead)
	tokens := s.neverUnattendedTokens(repo)
	if bead == "" || !slices.ContainsFunc(tokens, func(t string) bool { return strings.TrimSpace(t) != "" }) {
		return false
	}
	bw, err := s.beadWriter(repo)
	if err != nil {
		s.log.Warn("deploy never_unattended check: tracker unavailable", "bead", bead, "err", err)
		return true
	}
	rec, err := bw.Show(bead)
	if err != nil {
		s.log.Warn("deploy never_unattended check: bead unreadable", "bead", bead, "err", err)
		return true
	}
	return supervisorflows.NeverUnattendedLabelToken(rec.Labels, tokens) != ""
}

// beadLabelGuardrail names why rec's labels keep it from unattended work in
// repo (needs-spec, needs-human, a server or repository never_unattended
// token), or "".
func (s *Server) beadLabelGuardrail(repo hubstore.Repo, rec beads.Record) string {
	return s.guardrailViolation(repo, rec.Labels)
}

// attestBlanketDeploy records, best effort, the blanket grant that
// authorized a deploy of body.BeadID in the bead's supervisor_deploy_approval
// metadata (decided_by "blanket" with the grant's provenance).
func (s *Server) attestBlanketDeploy(ctx context.Context, repo hubstore.Repo, body deployRequest, approval hubstore.Approval, grant hubstore.DeployAuth, res hubdeploy.Result) {
	bw, err := s.beadWriter(repo)
	if err != nil {
		s.log.Warn("blanket deploy attestation skipped", "bead", body.BeadID, "err", err)
		return
	}
	a := supervisorflows.DeployAttestation{
		Schema: supervisorflows.DeployAttestationSchema, ApprovalID: approval.ApprovalID, Verdict: string(supervisorflows.DeployApproved),
		DecidedBy: supervisorflows.DeployDecidedByBlanket, ApprovedAt: s.auth.now().UTC(), Note: grant.Note,
		GrantID: grant.GrantID, GrantedBy: grant.GrantedBy, GrantedAt: grant.GrantedAt.UTC(),
		Scope: supervisorflows.DeployApprovalScope{
			Repo: repo.HubRepoID, Bead: body.BeadID, Files: body.ChangedFiles, Commit: body.DeploySHA,
			Dangerous: res.BlastRadius.Dangerous, BlastMatches: append([]string{}, res.BlastRadius.Matches...),
		},
	}
	if grant.ExpiresAt != nil && !grant.NoExpiry {
		a.ExpiresAt = grant.ExpiresAt.UTC()
	}
	rec, err := bw.Show(body.BeadID)
	if err == nil {
		var meta []byte
		if meta, err = beads.MergeMetadataJSON(rec.Metadata, supervisorflows.DeployAttestationMetadataKey, a); err == nil {
			err = bw.SetMetadata(body.BeadID, meta)
		}
	}
	if err != nil {
		s.log.Warn("blanket deploy attestation failed", "bead", body.BeadID, "grant", grant.GrantID, "err", err)
	}
}
