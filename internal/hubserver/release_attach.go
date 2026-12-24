package hubserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
)

// releaseRunAttachRequest is the body of the attach route: the plan's
// lotan.release.control/v1 document, decoded strictly by the controller.
type releaseRunAttachRequest struct {
	Control json.RawMessage `json:"control"`
}

// decodeJSONAudited is decodeJSON for a route that audits every outcome:
// an unreadable, oversized or unknown-field body is denied with ev.
func (s *Server) decodeJSONAudited(w http.ResponseWriter, r *http.Request, ev AuditEvent, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.deny(w, r, ev, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return false
		}
		s.deny(w, r, ev, http.StatusBadRequest, "bad-request", "unreadable request body")
		return false
	}
	if len(bytes.TrimSpace(b)) == 0 {
		s.deny(w, r, ev, http.StatusBadRequest, "bad-request", "a JSON body is required")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		s.deny(w, r, ev, http.StatusBadRequest, "bad-request", "invalid JSON body: "+err.Error())
		return false
	}
	if err := dec.Decode(&json.RawMessage{}); !errors.Is(err, io.EOF) {
		s.deny(w, r, ev, http.StatusBadRequest, "bad-request", "invalid JSON body: trailing content")
		return false
	}
	return true
}

// handleReleaseRunAttach serves POST
// /api/v1/repos/{repoId}/release-plans/{planId}/control: the plan's
// lotan.release.control/v1 document ({"control": {...}}) becomes the
// contents of its release run (design §2, §10). Supervisor tokens may post
// it within their repositories; it obeys the release owner. The first
// document creates the run, the same one again changes nothing, and a
// changed one replaces the contents of a run no person has approved yet;
// approved contents are refused (409 release-contents-approved). Every
// outcome is audited as release_run.attach.
func (s *Server) handleReleaseRunAttach(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.actionRepo(w, r, actionReleaseRunAttach)
	if !ok {
		return
	}
	planID := r.PathValue("planId")
	ev := &AuditEvent{Repo: repo.HubRepoID, Action: actionReleaseRunAttach, Target: planID}
	var body releaseRunAttachRequest
	if !s.decodeJSONAudited(w, r, *ev, &body) {
		return
	}
	if raw := strings.TrimSpace(string(body.Control)); raw == "" || raw == "null" {
		s.deny(w, r, *ev, http.StatusBadRequest, "bad-request", "control (a lotan.release.control/v1 document) is required")
		return
	}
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
		s.deny(w, r, *ev, http.StatusNotFound, "release-plan-not-found", "no such release plan: "+planID)
		return
	case err != nil:
		s.failInternal(w, r, *ev, err)
		return
	}
	own, ok := s.checkReleaseOwner(w, r, st, repo, ev, func(hubstore.ReleaseOwner) (bool, error) { return true, nil })
	if !ok {
		return
	}
	got, err := s.opts.ReleaseRuns.Attach(r.Context(), repo, plan, body.Control, runActor(r))
	if err != nil {
		s.controllerRefusal(w, r, *ev, err)
		return
	}
	run := got.Run
	if fresh, err := st.GetReleaseRun(r.Context(), run.RunID); err == nil {
		run = fresh
	}
	ev.Detail = map[string]any{"runId": run.RunID, "created": got.Created, "unchanged": got.Unchanged}
	applyOwnerConflictDetail(ev, own)
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	if !got.Unchanged {
		s.publish(ChangeReleaseRuns, repo.HubRepoID)
	}
	v := newReleaseRunView(run)
	v.Control = rawJSON(run.ControlJSON)
	out := map[string]any{"run": v, "created": got.Created, "unchanged": got.Unchanged}
	if len(own.warnings) > 0 {
		out["warnings"] = own.warnings
	}
	s.succeed(w, r, *ev, http.StatusOK, out)
}
