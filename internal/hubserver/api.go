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

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/security"
)

// maxSupervisorTextBytes bounds a supervisor message's text and an approval's
// note.
const maxSupervisorTextBytes = 16 * 1024

// maxEscalationAnswerBytes bounds an escalation answer's text; it matches the
// supervisor runner's bound so an answer is refused here, never truncated
// there.
const maxEscalationAnswerBytes = 1024

func (s *Server) hubInfo() *hubpb.HubInfo {
	return &hubpb.HubInfo{
		ServerVersion: s.opts.ServerVersion,
		MinVersion:    s.opts.MinVersion,
		StaleAfter:    s.opts.StaleAfter.String(),
	}
}

func (s *Server) handleHub(w http.ResponseWriter, _ *http.Request) {
	writeProto(w, http.StatusOK, s.hubInfo())
}

// handleClients serves GET /api/v1/clients, filtered to the clients whose
// repository the caller's token allows (all of them for an admin or a
// wildcard-scoped supervisor).
func (s *Server) handleClients(w http.ResponseWriter, r *http.Request) {
	list := s.reg.List()
	list.Clients = slices.DeleteFunc(list.Clients, func(c *hubpb.ClientInfo) bool { return !allowsRepo(r, c.GetRepoName()) })
	writeProto(w, http.StatusOK, list)
}

// allowsRepo reports whether r's principal may see repository name
// ("owner/repo"); a request without a principal fails closed.
func allowsRepo(r *http.Request, name string) bool {
	p, ok := PrincipalFrom(r.Context())
	return ok && p.AllowsRepo(name)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	st, err := s.reg.State(r.PathValue("clientId"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeProto(w, http.StatusOK, st)
}

func (s *Server) handleForget(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	if err := s.reg.Forget(r.PathValue("clientId")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSupervisorHeartbeat(w http.ResponseWriter, r *http.Request) {
	var body hubpb.SupervisorHeartbeat
	if !decodeBody(w, r, &body) {
		return
	}
	switch {
	case body.GetSupervisorId() == "":
		writeError(w, http.StatusBadRequest, "bad-request", "supervisorId is required")
		return
	case len(body.GetStatusText()) > maxSupervisorStatusBytes:
		writeError(w, http.StatusBadRequest, "bad-request", "statusText must be at most 256 bytes")
		return
	}
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		writeError(w, http.StatusForbidden, "forbidden", "no authenticated principal")
		return
	}
	// A repository-scoped caller may create a new supervisor, but an existing
	// one, or an id with an open stream, only when it covers the supervisor's
	// credential scope and the stream's principal; the checks and the write
	// are one step.
	info, ok := s.svc.heartbeatSupervisorAs(&body, p)
	if !ok {
		s.denySupervisor(w, r, body.GetSupervisorId())
		return
	}
	writeProto(w, http.StatusOK, info)
}

// denySupervisor writes and audits the 403 of a repository-scoped caller on a
// supervisor whose credential scope it does not cover.
func (s *Server) denySupervisor(w http.ResponseWriter, r *http.Request, id string) {
	msg := supervisorRefusal(id)
	s.auditDenied(r, "", msg)
	writeError(w, http.StatusForbidden, "forbidden", msg)
}

// supervisorKeep is the SupervisorsWhere filter of r's principal: nil (all)
// for an all-repo principal, the covered supervisors otherwise, and none for a
// request without a principal.
func supervisorKeep(r *http.Request) func(scope []string) bool {
	p, ok := PrincipalFrom(r.Context())
	if !ok {
		return func([]string) bool { return false }
	}
	return scopeAdmit(p)
}

// handleSupervisors serves GET /api/v1/supervisors, limited to the
// supervisors whose credential scope the caller's token covers.
func (s *Server) handleSupervisors(w http.ResponseWriter, r *http.Request) {
	writeProto(w, http.StatusOK, s.reg.SupervisorsWhere(supervisorKeep(r)))
}

func (s *Server) handleSupervisorDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("supervisorId")
	p, _ := PrincipalFrom(r.Context())
	err := s.svc.removeSupervisorAs(id, p, supervisorKeep(r))
	switch {
	case errors.Is(err, errSupervisorNotCovered):
		s.denySupervisor(w, r, id)
	case err != nil:
		writeErr(w, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleSupervisorRuntime returns a managed supervisor's runtime state: 404
// for an unknown supervisor or one that has pushed none, 409 supervisor-offline
// when it has no open SupervisorConnect stream.
func (s *Server) handleSupervisorRuntime(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("supervisorId")
	st, err := s.reg.SupervisorRuntime(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !s.svc.supervisorConnected(id) {
		writeErr(w, ErrSupervisorOffline)
		return
	}
	writeProto(w, http.StatusOK, st)
}

// handleSupervisorEvents streams one supervisor's live view as server-sent
// events: a snapshot (its runtime state, when it has pushed one) first, then
// event (a SupervisorEvent) as they happen, a snapshot again whenever the
// runtime pushes a new state or this stream fell behind, and a keepalive
// comment every KeepAlive. It stays open while the supervisor is offline, and
// ends when the supervisor is forgotten.
func (s *Server) handleSupervisorEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("supervisorId")
	p, _ := PrincipalFrom(r.Context())
	// The stream ends when the OIDC session that opened it is revoked or
	// expires (session_watch.go).
	ctx, stop := s.sessionBound(r.Context(), p)
	defer stop()
	// covered re-checks a scoped caller before every write: the supervisor's
	// credential scope may widen while the stream is open (a Resync follows).
	covered := func() bool { return p.AllowsRepo("") || s.supervisorCovered(p, id) }
	updates, cancel, err := s.reg.SubscribeSupervisor(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer cancel()
	if !covered() {
		s.denySupervisor(w, r, id)
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	write := func(event string, m proto.Message) error {
		b, err := sseJSON.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	// snapshot sends the current state; done reports the supervisor is gone.
	snapshot := func() (done bool, err error) {
		st, err := s.reg.SupervisorRuntime(id)
		switch {
		case errors.Is(err, ErrSupervisorNotFound):
			return true, nil
		case err != nil:
			return false, nil // no state yet: nothing to send
		}
		// The scope may have narrowed while the state was read: end the
		// stream rather than write a snapshot the token no longer covers.
		if !covered() {
			return true, nil
		}
		return false, write("snapshot", st)
	}
	if done, err := snapshot(); done || err != nil {
		return
	}
	ticker := time.NewTicker(s.opts.KeepAlive)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !covered() {
				return
			}
			if _, err = fmt.Fprint(w, ": keepalive\n\n"); err == nil {
				err = rc.Flush()
			}
		case u := <-updates:
			if !covered() {
				return
			}
			switch {
			case u.Event != nil:
				err = write("event", u.Event)
			case u.State != nil:
				err = write("snapshot", u.State)
			case u.Resync:
				var done bool
				if done, err = snapshot(); done {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// relaySupervisor relays cmd to the supervisor named in the path, bounded by
// RelayTimeout, and answers 204 on its ack.
func (s *Server) relaySupervisor(w http.ResponseWriter, r *http.Request, cmd *hubpb.SupervisorCommand) {
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.RelayTimeout)
	defer cancel()
	id := r.PathValue("supervisorId")
	var reply *hubpb.SupervisorReply
	var err error
	if p, _ := PrincipalFrom(r.Context()); p.AllowsRepo("") {
		reply, err = s.svc.SupervisorCall(ctx, id, cmd)
	} else {
		// The open stream's principal is checked with the stream lookup, so a
		// stream attached after the gate's check cannot be reached.
		reply, err = s.svc.supervisorCallIf(ctx, id, cmd, func(sp Principal) bool { return scopeCovered(p, sp.Repos) })
	}
	switch {
	case errors.Is(err, errSupervisorNotCovered):
		s.denySupervisor(w, r, id)
	case err != nil:
		writeErr(w, err)
	case reply.GetAck() == nil:
		writeErr(w, errUnexpectedReply)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleSupervisorMessage(w http.ResponseWriter, r *http.Request) {
	var body hubpb.SupervisorMessage
	if !decodeBody(w, r, &body) {
		return
	}
	switch {
	case strings.TrimSpace(body.GetText()) == "":
		writeError(w, http.StatusBadRequest, "bad-request", "text is required")
		return
	case len(body.GetText()) > maxSupervisorTextBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "text over 16 KiB")
		return
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Message{Message: &body}})
}

// handleSupervisorApproval relays an operator decision; the approval id comes
// from the path.
func (s *Server) handleSupervisorApproval(w http.ResponseWriter, r *http.Request) {
	var body hubpb.SupervisorApprovalDecision
	if !decodeBody(w, r, &body) {
		return
	}
	body.ApprovalId = r.PathValue("approvalId")
	switch {
	case body.GetVerdict() == hubpb.SupervisorApprovalVerdict_SUPERVISOR_APPROVAL_VERDICT_UNSPECIFIED:
		writeError(w, http.StatusBadRequest, "bad-request", "verdict must be SUPERVISOR_APPROVAL_VERDICT_APPROVED or SUPERVISOR_APPROVAL_VERDICT_REJECTED")
		return
	case len(body.GetNote()) > maxSupervisorTextBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "note over 16 KiB")
		return
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Approval{Approval: &body}})
}

// maxEscalationIDBytes bounds the escalation id in escalation routes.
const maxEscalationIDBytes = 128

func escalationIDParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("escalationId")
	switch {
	case strings.TrimSpace(id) == "":
		writeError(w, http.StatusBadRequest, "bad-request", "escalation id is required")
		return "", false
	case len(id) > maxEscalationIDBytes:
		writeError(w, http.StatusBadRequest, "bad-request", "escalation id over 128 bytes")
		return "", false
	}
	return id, true
}

// handleSupervisorEscalationResolve relays the closing of an open escalation;
// the id comes from the path and the request has no body.
func (s *Server) handleSupervisorEscalationResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := escalationIDParam(w, r)
	if !ok {
		return
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Escalation{
		Escalation: &hubpb.SupervisorEscalationResolve{EscalationId: id},
	}})
}

// handleSupervisorEscalationAnswer relays an operator's answer to an open
// escalation (the supervisor marks it answered and remembers the answer for
// its subject); the id comes from the path and the JSON body ({text}) needs a
// non-blank text of at most 1 KiB (maxEscalationAnswerBytes). The relayed
// actor and role are the caller's; any sent in the body are overwritten.
func (s *Server) handleSupervisorEscalationAnswer(w http.ResponseWriter, r *http.Request) {
	id, ok := escalationIDParam(w, r)
	if !ok {
		return
	}
	var body hubpb.SupervisorEscalationAnswer
	if !decodeBody(w, r, &body) {
		return
	}
	switch {
	case strings.TrimSpace(body.GetText()) == "":
		writeError(w, http.StatusBadRequest, "bad-request", "text is required")
		return
	case len(body.GetText()) > maxEscalationAnswerBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "text over 1 KiB")
		return
	}
	body.EscalationId = id
	// Who answered is the authenticated caller, never the body: the runtime
	// marks a non-admin answer as non-authorizing. An admin's answer steers
	// the supervisor like a message, so from an OIDC session it needs a
	// recent sign-in (the admin token is never asked).
	p, _ := PrincipalFrom(r.Context())
	if p.Role == RoleAdmin && !s.recentSignIn(p) {
		s.refuseStepUp(w, r)
		return
	}
	body.Actor, body.Role = p.Name, p.Role
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationAnswer{
		EscalationAnswer: &body,
	}})
}

// handleSupervisorEscalationPark relays parking an open escalation out of the
// active queue; the id comes from the path and the JSON body
// ({reason, resumeCondition, expiresAt, acknowledge}) is optional.
func (s *Server) handleSupervisorEscalationPark(w http.ResponseWriter, r *http.Request) {
	id, ok := escalationIDParam(w, r)
	if !ok {
		return
	}
	var body hubpb.SupervisorEscalationParkRequest
	if !decodeOptionalBody(w, r, &body) {
		return
	}
	switch {
	case len(body.GetReason()) > maxSupervisorTextBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "reason over 16 KiB")
		return
	case len(body.GetResumeCondition()) > maxSupervisorTextBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "resumeCondition over 16 KiB")
		return
	}
	var expiresAt string
	if raw := strings.TrimSpace(body.GetExpiresAt()); raw != "" {
		ts, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad-request", "expiresAt must be an RFC 3339 timestamp")
			return
		}
		if !ts.After(s.auth.now()) {
			writeError(w, http.StatusBadRequest, "bad-request", "expiresAt must be in the future")
			return
		}
		expiresAt = ts.UTC().Format(time.RFC3339)
	}
	var operatorAck string
	if body.GetAcknowledge() {
		if p, ok := PrincipalFrom(r.Context()); ok && p.human() && strings.TrimSpace(p.Name) != "" {
			operatorAck = p.Name
		}
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationPark{
		EscalationPark: &hubpb.SupervisorEscalationPark{
			EscalationId:    id,
			Reason:          body.GetReason(),
			ResumeCondition: body.GetResumeCondition(),
			ExpiresAt:       expiresAt,
			OperatorAck:     operatorAck,
		},
	}})
}

// handleSupervisorEscalationUnpark relays returning a parked escalation to
// needs_decision; the id comes from the path and the request has no body.
func (s *Server) handleSupervisorEscalationUnpark(w http.ResponseWriter, r *http.Request) {
	id, ok := escalationIDParam(w, r)
	if !ok {
		return
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationUnpark{
		EscalationUnpark: &hubpb.SupervisorEscalationUnpark{EscalationId: id},
	}})
}

// controlActions maps the short action names the control route accepts.
var controlActions = map[string]hubpb.SupervisorControlAction{
	"trim":         hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_TRIM,
	"recycle":      hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_RECYCLE,
	"wake":         hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_WAKE,
	"self_release": hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_SELF_RELEASE,
}

// handleSupervisorControl relays a control action. The body is
// {"action":"trim"|"recycle"|"wake"|"self_release"}; the protojson enum names
// (SUPERVISOR_CONTROL_ACTION_TRIM, ...) are accepted too.
func (s *Server) handleSupervisorControl(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad-request", "body must be {\"action\":\"trim\"|\"recycle\"|\"wake\"|\"self_release\"}")
		return
	}
	name := strings.ToLower(strings.TrimSpace(body.Action))
	action, ok := controlActions[name]
	if !ok {
		v, found := hubpb.SupervisorControlAction_value[strings.ToUpper(name)]
		action, ok = hubpb.SupervisorControlAction(v), found && v != 0
	}
	if !ok {
		writeError(w, http.StatusBadRequest, "bad-request", "action must be trim, recycle, wake or self_release")
		return
	}
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Control{
		Control: &hubpb.SupervisorControl{Action: action},
	}})
}

// sseJSON is single-line protojson for SSE data fields.
var sseJSON = protojson.MarshalOptions{EmitUnpopulated: true}

// handleEvents streams registry changes as server-sent events: first a
// snapshot (hub, clients, supervisors, one state per client with a state),
// then clients, supervisors, state, terminals, drains and leases (and the
// other repository-scoped, deploy-auth included) events as they happen, the full snapshot again
// after a resync, and a keepalive comment every KeepAlive. The stream of an
// OIDC session ends once that session is revoked or expires. A token that does
// not cover every repository sees only the clients, supervisors and
// repository events it covers; rows without a repository are hidden from it.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	events, cancel := s.reg.Subscribe()
	defer cancel()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	p, _ := PrincipalFrom(r.Context())
	// The stream ends when the OIDC session that opened it is revoked or
	// expires (session_watch.go).
	ctx, stop := s.sessionBound(r.Context(), p)
	defer stop()
	scoped := !p.AllowsRepo("")
	clients := func() *hubpb.ClientList {
		list := s.reg.List()
		if scoped {
			list.Clients = slices.DeleteFunc(list.Clients, func(c *hubpb.ClientInfo) bool { return !p.AllowsRepo(c.GetRepoName()) })
		}
		return list
	}
	supervisors := func() *hubpb.SupervisorList { return s.reg.SupervisorsWhere(supervisorKeep(r)) }
	clientAllowed := func(clientID string) bool {
		if !scoped {
			return true
		}
		name, err := s.reg.RepoName(clientID)
		return err == nil && p.AllowsRepo(name)
	}
	// Positive repository verdicts hold for the stream's life; a negative one
	// is asked again, so a repository registered later is not hidden for good.
	allowedRepos := map[string]bool{}
	repoAllowed := func(hubRepoID string) bool {
		if !scoped || allowedRepos[hubRepoID] {
			return true
		}
		ok, err := principalAllowsHubRepo(r, s.opts.Store, hubRepoID)
		if err != nil || !ok {
			return false
		}
		allowedRepos[hubRepoID] = true
		return true
	}

	write := func(event string, m proto.Message) error {
		b, err := sseJSON.Marshal(m)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return err
		}
		return rc.Flush()
	}
	writeState := func(clientID string) error {
		if !clientAllowed(clientID) {
			return nil
		}
		st, err := s.reg.State(clientID)
		if err != nil {
			return nil // no state yet (or forgotten): nothing to send
		}
		return write("state", &hubpb.StateEvent{ClientId: clientID, State: st})
	}
	snapshot := func() error {
		if err := write("hub", s.hubInfo()); err != nil {
			return err
		}
		list := clients()
		if err := write("clients", list); err != nil {
			return err
		}
		if err := write("supervisors", supervisors()); err != nil {
			return err
		}
		for _, c := range list.GetClients() {
			if err := writeState(c.GetClientId()); err != nil {
				return err
			}
		}
		return nil
	}
	if snapshot() != nil {
		return
	}
	ticker := time.NewTicker(s.opts.KeepAlive)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err = fmt.Fprint(w, ": keepalive\n\n"); err == nil {
				err = rc.Flush()
			}
		case ev := <-events:
			switch ev.Kind {
			case ChangeClients:
				err = write("clients", clients())
			case ChangeSupervisors:
				err = write("supervisors", supervisors())
			case ChangeState:
				err = writeState(ev.ClientID)
			case ChangeTerminals:
				if !clientAllowed(ev.ClientID) {
					break
				}
				_, err = fmt.Fprintf(w, "event: terminals\ndata: {\"clientId\":%s}\n\n", strconv.Quote(ev.ClientID))
				if err == nil {
					err = rc.Flush()
				}
			case ChangeDrains, ChangeLeases, ChangeReleaseTrain, ChangeApprovals, ChangeDefects, ChangeReleasePRs, ChangeReleasePipeline, ChangeReleaseRuns, ChangeDevOps, ChangeSecurity, ChangeDeployAuth, ChangeIncidents:
				if !repoAllowed(ev.HubRepoID) {
					break
				}
				_, err = fmt.Fprintf(w, "event: %s\ndata: {\"hubRepoId\":%s}\n\n", ev.Kind, strconv.Quote(ev.HubRepoID))
				if err == nil {
					err = rc.Flush()
				}
			case ChangeResync:
				err = snapshot()
			}
		}
		if err != nil {
			return
		}
	}
}

const (
	defaultBacklogLimit = 50
	maxBacklogLimit     = 200
)

func (s *Server) handleBacklog(w http.ResponseWriter, r *http.Request) {
	limit := defaultBacklogLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxBacklogLimit {
			writeError(w, http.StatusBadRequest, "bad-request", "limit must be an integer in 1..200")
			return
		}
		limit = n
	}
	epicsOnly := false
	switch strings.ToLower(r.URL.Query().Get("epics_only")) {
	case "", "0", "false":
	case "1", "true":
		epicsOnly = true
	default:
		writeError(w, http.StatusBadRequest, "bad-request", "epics_only must be a boolean (0, 1, false, true)")
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_BacklogSearch{
		BacklogSearch: &hubpb.BacklogSearch{Query: r.URL.Query().Get("q"), Limit: int32(limit), EpicsOnly: epicsOnly}, // bounded to 1..200 above
	}})
	if reply == nil {
		return
	}
	if res := reply.GetBacklogSearch(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

// minAnswerRoleClientVersion is the first client release that enforces
// non-admin answer roles on admin-only questions and deploy-bead runs.
const minAnswerRoleClientVersion = "0.27.2"

// clientSupportsAnswerRole reports whether a client registered with version
// enforces non-admin answer roles. Empty versions fail closed; otherwise the
// check matches Register's hubversion.Admits rules (pre-release nightlies
// below 0.27.2 are refused, unparseable versions such as "dev" are admitted).
func clientSupportsAnswerRole(version string) bool {
	return strings.TrimSpace(version) != "" && hubversion.Admits(minAnswerRoleClientVersion, version)
}

// auditAnswerBestEffort records a denied or failed question.answer audit row
// decoupled from request cancellation so a closed browser tab cannot drop it.
func (s *Server) auditAnswerBestEffort(r *http.Request, ev AuditEvent) {
	if s.opts.Store == nil {
		return
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), signInAuditTimeout)
	defer cancel()
	if err := s.audit(actx, ev); err != nil {
		s.log.Warn("action audit failed", "action", ev.Action, "outcome", ev.Outcome, "err", err)
	}
}

func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	var body hubpb.AnswerQuestion
	if !decodeBody(w, r, &body) {
		return
	}
	switch {
	case body.GetRun() == "" || body.GetQuestionId() == "" || body.GetText() == "":
		writeError(w, http.StatusBadRequest, "bad-request", "run, questionId and text are required")
		return
	case len(body.GetText()) > maxAnswerBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "too-large", "answer text over 16 KiB")
		return
	}
	body.Text = redact.Secrets(body.GetText())
	// Who answered is the authenticated caller, never the body: the client
	// refuses a non-admin answer on an admin-only question or deploy run and
	// never counts it as a deploy approval. An admin's answer can approve a
	// deploy, so from an OIDC session it needs a recent sign-in (the admin
	// token is never asked).
	p, _ := PrincipalFrom(r.Context())
	if p.Role == RoleAdmin && !s.recentSignIn(p) {
		s.refuseStepUp(w, r)
		return
	}
	clientID := r.PathValue("clientId")
	hubRepoID, _, _, _ := s.reg.Dispatched(clientID)
	target := security.SafeIdentifier(body.GetRun(), 128) + "/" + security.SafeIdentifier(body.GetQuestionId(), 128)
	detail := map[string]any{
		"clientId":   clientID,
		"run":        body.GetRun(),
		"questionId": body.GetQuestionId(),
		"role":       p.Role,
	}
	ev := AuditEvent{Repo: hubRepoID, Action: actionQuestionAnswer, Target: target, Detail: detail}

	if p.Role != RoleAdmin {
		if ver, err := s.reg.ClientVersion(clientID); err == nil && !clientSupportsAnswerRole(ver) {
			detail["clientVersion"] = ver
			msg := fmt.Sprintf("client version %q is older than %s and cannot enforce non-admin answer roles; upgrade the client or have an admin answer directly", ver, minAnswerRoleClientVersion)
			ev.Outcome, ev.Reason = AuditDenied, msg
			s.auditAnswerBestEffort(r, ev)
			writeError(w, http.StatusConflict, "refused", msg)
			return
		}
	}

	body.Actor, body.Role = p.Name, p.Role
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(r.Context()), s.opts.RelayTimeout)
	defer rcancel()
	reply, err := s.svc.Call(rctx, clientID, &hubpb.Request{Kind: &hubpb.Request_AnswerQuestion{AnswerQuestion: &body}})
	if err != nil {
		status, code, msg := errorFor(err)
		if status < http.StatusInternalServerError {
			ev.Outcome = AuditDenied
		} else {
			ev.Outcome = AuditFailed
		}
		ev.Reason = msg
		s.auditAnswerBestEffort(r, ev)
		writeError(w, status, code, msg)
		return
	}
	if reply.GetAnswerQuestion() == nil {
		ev.Outcome, ev.Reason = AuditFailed, errUnexpectedReply.Error()
		s.auditAnswerBestEffort(r, ev)
		writeErr(w, errUnexpectedReply)
		return
	}
	if s.opts.Store != nil {
		ev.Outcome = AuditOK
		actx, acancel := context.WithTimeout(context.WithoutCancel(r.Context()), signInAuditTimeout)
		err := s.audit(actx, ev)
		acancel()
		if err != nil {
			markAudited(r.Context())
			s.log.Error("action applied but its audit row was not written", "action", ev.Action, "target", ev.Target, "err", err)
			writeError(w, http.StatusInternalServerError, "audit-failed", "the action was applied but its audit row could not be written: "+err.Error())
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleResearch(w http.ResponseWriter, r *http.Request) {
	var body hubpb.RequestResearch
	if !decodeBody(w, r, &body) {
		return
	}
	// An empty or malformed bead is the client's to refuse (NOT_FOUND).
	s.relayAck(w, r, &hubpb.Request{Kind: &hubpb.Request_RequestResearch{RequestResearch: &body}},
		func(rp *hubpb.Reply) bool { return rp.GetRequestResearch() != nil })
}

// badActionReason writes the 400 for a reason over maxActionReasonBytes and
// reports whether it did.
func badActionReason(w http.ResponseWriter, reason string) bool {
	if len(reason) <= maxActionReasonBytes {
		return false
	}
	writeError(w, http.StatusBadRequest, "bad-request", "reason over 256 bytes")
	return true
}

// clientAction resolves the client of a governed relay route: the hub store
// must hold the audit trail (503 otherwise), the client must be known (404)
// and its repository allowed by the principal (403, audited). It sets ev.Repo
// to the client's hub repository ("" for a standalone client) and returns the
// store and that repository, having written the response when it fails.
func (s *Server) clientAction(w http.ResponseWriter, r *http.Request, ev *AuditEvent) (hubstore.Store, string, bool) {
	st := s.tokenStore(w)
	if st == nil {
		return nil, "", false
	}
	clientID := r.PathValue("clientId")
	repoName, err := s.reg.RepoName(clientID)
	if err != nil {
		writeError(w, http.StatusNotFound, "client-not-found", ErrClientNotFound.Error())
		return nil, "", false
	}
	hubRepoID, _, _, _ := s.reg.Dispatched(clientID)
	ev.Repo = hubRepoID
	if !allowsRepo(r, repoName) {
		s.deny(w, r, *ev, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for the repository of client %q", clientID))
		return nil, "", false
	}
	return st, hubRepoID, true
}

// relayAudited relays req to {clientId} bounded by RelayTimeout; a failure is
// audited as failed and written, returning nil.
func (s *Server) relayAudited(w http.ResponseWriter, r *http.Request, ev AuditEvent, req *hubpb.Request) *hubpb.Reply {
	ctx, cancel := context.WithTimeout(r.Context(), s.opts.RelayTimeout)
	defer cancel()
	reply, err := s.svc.Call(ctx, r.PathValue("clientId"), req)
	if err != nil {
		status, code, msg := errorFor(err)
		s.fail(w, r, ev, status, code, msg)
		return nil
	}
	return reply
}

// handleClearExhausted serves POST /api/v1/clients/{clientId}/clear-exhausted
// (ClearExhaustedHTTPRequest): a governed relay of ClearExhausted, capped per
// run by the rolling 24h clear_exhausted budget it shares with the server
// UnblockFlow, and audited (run.clear_exhausted).
func (s *Server) handleClearExhausted(w http.ResponseWriter, r *http.Request) {
	var body hubpb.ClearExhaustedHTTPRequest
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetRunId() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "runId is required")
		return
	}
	if badActionReason(w, body.GetReason()) {
		return
	}
	clientID, reason := r.PathValue("clientId"), redact.Secrets(body.GetReason())
	ev := AuditEvent{Action: actionClearExhausted, Target: body.GetRunId(), Reason: reason,
		Detail: map[string]any{"clientId": clientID, "override": body.GetOverride()}}
	st, hubRepoID, ok := s.clientAction(w, r, &ev)
	if !ok {
		return
	}
	scope, repoID := BudgetScope(hubRepoID, clientID)
	if !s.enforceBudget(w, r, st, ev, scope, hubstore.BudgetActionClearExhausted, body.GetRunId(), body.GetOverride()) {
		return
	}
	reply := s.relayAudited(w, r, ev, &hubpb.Request{Kind: &hubpb.Request_ClearExhausted{ClearExhausted: &hubpb.ClearExhausted{
		RunId: body.GetRunId(), Reason: reason,
	}}})
	if reply == nil {
		return
	}
	res := reply.GetClearExhausted()
	if res == nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", errUnexpectedReply.Error())
		return
	}
	s.recordBudget(r, st, hubstore.BudgetEntry{ScopeKey: scope, HubRepoID: repoID, Action: hubstore.BudgetActionClearExhausted, TargetKey: body.GetRunId()})
	s.succeed(w, r, ev, http.StatusOK, protoJSON(res))
}

// handleDrainAdd serves POST /api/v1/clients/{clientId}/drain-add: relays
// DrainAdd to a standalone client (which enforces its own guardrails) and
// audits the outcome (drain.add).
func (s *Server) handleDrainAdd(w http.ResponseWriter, r *http.Request) {
	var body hubpb.DrainAdd
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetBeadId() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "beadId is required")
		return
	}
	if badActionReason(w, body.GetReason()) {
		return
	}
	body.Reason = redact.Secrets(body.GetReason())
	ev := AuditEvent{Action: actionDrainAdd, Target: body.GetBeadId(), Reason: body.GetReason(),
		Detail: map[string]any{"clientId": r.PathValue("clientId")}}
	if _, _, ok := s.clientAction(w, r, &ev); !ok {
		return
	}
	reply := s.relayAudited(w, r, ev, &hubpb.Request{Kind: &hubpb.Request_DrainAdd{DrainAdd: &body}})
	if reply == nil {
		return
	}
	res := reply.GetDrainAdd()
	if res == nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", errUnexpectedReply.Error())
		return
	}
	s.succeed(w, r, ev, http.StatusOK, protoJSON(res))
}

// handleKillPane serves POST /api/v1/clients/{clientId}/kill-pane
// (KillPaneHTTPRequest): a governed relay of KillPane, capped per run by the
// rolling 24h kill_pane budget it shares with the server UnblockFlow, and
// audited (pane.kill).
func (s *Server) handleKillPane(w http.ResponseWriter, r *http.Request) {
	var body hubpb.KillPaneHTTPRequest
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetRunId() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "runId is required")
		return
	}
	if badActionReason(w, body.GetReason()) {
		return
	}
	clientID, reason := r.PathValue("clientId"), redact.Secrets(body.GetReason())
	ev := AuditEvent{Action: actionKillPane, Target: body.GetRunId(), Reason: reason,
		Detail: map[string]any{"clientId": clientID, "paneId": body.GetPaneId(), "override": body.GetOverride()}}
	st, hubRepoID, ok := s.clientAction(w, r, &ev)
	if !ok {
		return
	}
	scope, repoID := BudgetScope(hubRepoID, clientID)
	if !s.enforceBudget(w, r, st, ev, scope, hubstore.BudgetActionKillPane, body.GetRunId(), body.GetOverride()) {
		return
	}
	reply := s.relayAudited(w, r, ev, &hubpb.Request{Kind: &hubpb.Request_KillPane{KillPane: &hubpb.KillPane{
		RunId: body.GetRunId(), PaneId: body.GetPaneId(), Reason: reason,
	}}})
	if reply == nil {
		return
	}
	res := reply.GetKillPane()
	if res == nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", errUnexpectedReply.Error())
		return
	}
	s.recordBudget(r, st, hubstore.BudgetEntry{ScopeKey: scope, HubRepoID: repoID, Action: hubstore.BudgetActionKillPane, TargetKey: body.GetRunId()})
	s.succeed(w, r, ev, http.StatusOK, protoJSON(res))
}

// Bounds of the pane-tail and run-events relays.
const (
	maxPaneTailLines = 500
	maxRunEvents     = 200
)

// boundedQueryInt parses the optional query parameter name as an integer in
// 1..maxN (absent is 0, the client's default); on a bad value it writes 400.
func boundedQueryInt(w http.ResponseWriter, r *http.Request, name string, maxN int) (int32, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxN {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("%s must be an integer in 1..%d", name, maxN))
		return 0, false
	}
	return int32(n), true //nolint:gosec // bounded above
}

// handlePaneTail serves GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail
// ?lines=N (1..500; the client defaults to 120): the relayed, terminal- and
// secret-scrubbed tail of the run's pane, capped at 32 KiB by the client and
// secret-scrubbed again here. An older client answers 501.
func (s *Server) handlePaneTail(w http.ResponseWriter, r *http.Request) {
	lines, ok := boundedQueryInt(w, r, "lines", maxPaneTailLines)
	if !ok {
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_PaneTail{PaneTail: &hubpb.PaneTailRequest{
		RunId: r.PathValue("runId"), Lines: lines,
	}}})
	if reply == nil {
		return
	}
	res := reply.GetPaneTail()
	if res == nil {
		writeErr(w, errUnexpectedReply)
		return
	}
	res.Text = redact.Secrets(res.GetText())
	writeProto(w, http.StatusOK, res)
}

// handleRunEvents serves GET /api/v1/clients/{clientId}/runs/{runId}/events
// ?limit=N (1..200; the client defaults to 50): the relayed, secret-scrubbed
// tail of the run's journal, capped at 64 KiB by the client. An older client
// answers 501.
func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	limit, ok := boundedQueryInt(w, r, "limit", maxRunEvents)
	if !ok {
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_RunEvents{RunEvents: &hubpb.RunEventsRequest{
		RunId: r.PathValue("runId"), Limit: limit,
	}}})
	if reply == nil {
		return
	}
	res := reply.GetRunEvents()
	if res == nil {
		writeErr(w, errUnexpectedReply)
		return
	}
	for _, e := range res.GetEvents() {
		e.Actor, e.Event, e.DataJson = redact.Secrets(e.GetActor()), redact.Secrets(e.GetEvent()), string(scrubbedJSON(json.RawMessage(e.GetDataJson())))
		if e.GetDataJson() == "null" {
			e.DataJson = ""
		}
	}
	writeProto(w, http.StatusOK, res)
}

// handlePaneDigests relays a PaneDigestRequest for the optional repeated
// run_id query parameters and returns the client's PaneDigestResponse.
func (s *Server) handlePaneDigests(w http.ResponseWriter, r *http.Request) {
	req := &hubpb.PaneDigestRequest{ClientId: r.PathValue("clientId"), RunIds: r.URL.Query()["run_id"]}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_PaneDigest{PaneDigest: req}})
	if reply == nil {
		return
	}
	if res := reply.GetPaneDigest(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

func (s *Server) handleTerminalList(w http.ResponseWriter, r *http.Request) {
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_TerminalList{TerminalList: &hubpb.TerminalListRequest{}}})
	if reply == nil {
		return
	}
	if res := reply.GetTerminalList(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

// handleTerminalStart serves POST /api/v1/clients/{clientId}/terminals,
// audited as terminal.start.
func (s *Server) handleTerminalStart(w http.ResponseWriter, r *http.Request) {
	var body hubpb.TerminalStart
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetMachine() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "machine is required")
		return
	}
	ev := AuditEvent{Action: actionTermStart, Target: r.PathValue("clientId"), Outcome: AuditFailed, Detail: map[string]any{"machine": body.GetMachine()}}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_TerminalStart{TerminalStart: &body}})
	if reply == nil {
		s.auditTerminal(r, ev)
		return
	}
	if res := reply.GetTerminalStart(); res != nil {
		ev.Outcome = AuditOK
		s.auditTerminal(r, ev)
		writeProto(w, http.StatusCreated, res)
		return
	}
	s.auditTerminal(r, ev)
	writeErr(w, errUnexpectedReply)
}

// auditTerminal records a terminal start or attach, naming who made it. The
// terminal is already started or refused, so the write is best effort; a hub
// without a store keeps no audit trail.
func (s *Server) auditTerminal(r *http.Request, ev AuditEvent) {
	if s.opts.Store != nil {
		s.auditBestEffort(r, ev)
	}
}

func (s *Server) handleTerminalKill(w http.ResponseWriter, r *http.Request) {
	var body hubpb.TerminalKill
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetMachine() == "" || body.GetTerminal() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "machine and terminal are required")
		return
	}
	s.relayAck(w, r, &hubpb.Request{Kind: &hubpb.Request_TerminalKill{TerminalKill: &body}},
		func(rp *hubpb.Reply) bool { return rp.GetTerminalKill() != nil })
}

func (s *Server) handleTerminalRemove(w http.ResponseWriter, r *http.Request) {
	var body hubpb.TerminalRemove
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetMachine() == "" || body.GetTerminal() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "machine and terminal are required")
		return
	}
	s.relayAck(w, r, &hubpb.Request{Kind: &hubpb.Request_TerminalRemove{TerminalRemove: &body}},
		func(rp *hubpb.Reply) bool { return rp.GetTerminalRemove() != nil })
}

// relayAck relays req and answers 204 when the reply has the expected kind.
func (s *Server) relayAck(w http.ResponseWriter, r *http.Request, req *hubpb.Request, ok func(*hubpb.Reply) bool) {
	reply := s.relay(w, r, req)
	if reply == nil {
		return
	}
	if !ok(reply) {
		writeErr(w, errUnexpectedReply)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
