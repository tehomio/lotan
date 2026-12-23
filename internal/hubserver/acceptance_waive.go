package hubserver

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// The epic acceptance gate on the hub (design §4): POST /prs/{number}/merge
// refuses an epic/<id> integration PR whose epic acceptance has neither
// passed nor been waived at the PR's exact head, and a human admin may waive
// the gate for one head through POST /epics/{epicId}/acceptance/waive.

// actionEpicAcceptanceWaive is the audit action of an acceptance waiver.
const actionEpicAcceptanceWaive = "epic.acceptance.waive"

// codeAcceptanceBlocked is the error code of a merge the epic acceptance gate
// refuses (409).
const codeAcceptanceBlocked = "acceptance-blocked"

// epicBranchPrefix is the head ref prefix of an epic integration PR.
const epicBranchPrefix = "epic/"

// AcceptanceResolverFunc resolves a hub repository's lifecycle [acceptance]
// policy for the epic merge gate.
type AcceptanceResolverFunc func(repo hubstore.Repo) (lifecycleconfig.Acceptance, error)

// acceptancePolicy is repo's [acceptance] policy: the configured resolver's,
// else the built-in defaults (mode "required", two remediation rounds).
func (s *Server) acceptancePolicy(repo hubstore.Repo) (lifecycleconfig.Acceptance, error) {
	if s.opts.AcceptanceResolver != nil {
		return s.opts.AcceptanceResolver(repo)
	}
	return lifecycleconfig.Acceptance{
		Mode:                 lifecycleconfig.Point[string]{Value: lifecycleconfig.AcceptanceModeRequired, Source: lifecycleconfig.Core},
		MaxRemediationRounds: lifecycleconfig.Point[int]{Value: lifecycleconfig.DefaultAcceptanceMaxRemediationRounds, Source: lifecycleconfig.Core},
	}, nil
}

// acceptanceGateError is why the epic acceptance inputs of a merge could not
// be read; the merge fails closed with Status and Code.
type acceptanceGateError struct {
	Status int
	Code   string
	Err    error
}

func (e *acceptanceGateError) Error() string { return e.Err.Error() }

// epicAcceptance fills req's acceptance gate for an epic/<id> integration PR
// whose epic carries an OpenSpec change under [acceptance] mode "required".
// Anything it cannot read (tracker, epic, policy, acceptance_json) fails
// closed with an *acceptanceGateError; any other PR is left ungated.
func (s *Server) epicAcceptance(repo hubstore.Repo, pr supervisorforge.PRSummary, req *hubcloseout.MergeRequest) *acceptanceGateError {
	epicID, ok := strings.CutPrefix(pr.HeadRef, epicBranchPrefix)
	if !ok {
		return nil
	}
	if epicID == "" {
		return &acceptanceGateError{http.StatusConflict, codeAcceptanceBlocked, errors.New("epic integration branch names no epic")}
	}
	bw, err := s.beadWriter(repo)
	if err != nil {
		return &acceptanceGateError{http.StatusServiceUnavailable, "unavailable", fmt.Errorf("epic acceptance gate: %w", err)}
	}
	rec, err := bw.Show(epicID)
	if err != nil {
		status, code := trackerStatus(err)
		return &acceptanceGateError{status, code, fmt.Errorf("epic acceptance gate: read epic %s: %w", epicID, err)}
	}
	if _, has := closeout.OpenSpecChangeOf(rec); !has {
		return nil
	}
	policy, err := s.acceptancePolicy(repo)
	if err != nil {
		return &acceptanceGateError{http.StatusServiceUnavailable, "unavailable", fmt.Errorf("epic acceptance gate: resolve [acceptance]: %w", err)}
	}
	if policy.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
		return nil
	}
	st, err := acceptance.ReadState(rec)
	if err != nil {
		return &acceptanceGateError{http.StatusConflict, codeAcceptanceBlocked, fmt.Errorf("epic acceptance gate: epic %s: %w", epicID, err)}
	}
	req.AcceptanceRequired, req.Acceptance = true, st
	return nil
}

// acceptanceRefusal writes the 409 for an epic acceptance refusal of a merge.
func (s *Server) acceptanceRefusal(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	reason := "acceptance_blocked"
	var blocked *acceptance.BlockedError
	if errors.As(err, &blocked) {
		reason = blocked.Reason
		detail := map[string]any{"reason": blocked.Reason, "headSha": blocked.HeadSHA}
		// Keep what the handler already recorded, such as ownerConflict.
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
	s.deny(w, r, ev, http.StatusConflict, codeAcceptanceBlocked, err.Error())
}

type acceptanceWaiveRequest struct {
	// HeadSHA is the 40-hex epic branch head the waiver is pinned to.
	HeadSHA string `json:"headSha"`
	// Reason is why the gate is waived; required.
	Reason string `json:"reason"`
}

// handleEpicAcceptanceWaive serves
// POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive: a human admin
// waives the epic's acceptance gate for exactly one head, recorded in the
// epic's metadata acceptance_json (sibling keys kept) and hub_action_audit.
// A supervisor or worker token is refused 403 before it gets here
// (humanOnlyRoute); requireHuman is the handler's own guard.
func (s *Server) handleEpicAcceptanceWaive(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	_, repo, ok := s.actionRepo(w, r, actionEpicAcceptanceWaive)
	if !ok {
		return
	}
	var body acceptanceWaiveRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.HeadSHA, body.Reason = strings.TrimSpace(body.HeadSHA), strings.TrimSpace(body.Reason)
	switch {
	case !acceptance.IsValidSHA(body.HeadSHA):
		writeError(w, http.StatusBadRequest, "bad-request", "headSha must be a 40-hex commit SHA")
		return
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
	epicID := r.PathValue("epicId")
	ev := AuditEvent{
		Repo: repo.HubRepoID, Action: actionEpicAcceptanceWaive, Target: epicID, Reason: body.Reason,
		Detail: map[string]any{"headSha": strings.ToLower(body.HeadSHA)},
	}
	rec, err := bw.Show(epicID)
	if err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("read epic %s: %v", epicID, err))
		return
	}
	if rec.IssueType != "epic" {
		s.deny(w, r, ev, http.StatusConflict, "not-an-epic", fmt.Sprintf("%s is a %q, not an epic", epicID, rec.IssueType))
		return
	}
	prev, err := acceptance.ReadState(rec)
	if err != nil {
		s.fail(w, r, ev, http.StatusConflict, "acceptance-corrupt", err.Error())
		return
	}
	next, err := acceptance.ApplyWaiver(prev, body.HeadSHA, actor(r), acceptance.RoleAdmin, body.Reason, s.auth.now())
	if err != nil {
		s.fail(w, r, ev, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	meta, err := acceptance.MergeMetadata(rec.Metadata, next)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if err := bw.SetMetadata(epicID, meta); err != nil {
		status, code := trackerStatus(err)
		s.fail(w, r, ev, status, code, fmt.Sprintf("write %s acceptance: %v", epicID, err))
		return
	}
	s.succeed(w, r, ev, http.StatusOK, next)
}
