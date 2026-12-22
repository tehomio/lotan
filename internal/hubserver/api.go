package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
)

// maxSupervisorTextBytes bounds a supervisor message's text and an approval's
// note.
const maxSupervisorTextBytes = 16 * 1024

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

func (s *Server) handleClients(w http.ResponseWriter, _ *http.Request) {
	writeProto(w, http.StatusOK, s.reg.List())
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
	writeProto(w, http.StatusOK, s.reg.HeartbeatSupervisor(&body))
}

func (s *Server) handleSupervisors(w http.ResponseWriter, _ *http.Request) {
	writeProto(w, http.StatusOK, s.reg.Supervisors())
}

func (s *Server) handleSupervisorDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.reg.RemoveSupervisor(r.PathValue("supervisorId")); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
	updates, cancel, err := s.reg.SubscribeSupervisor(id)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer cancel()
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
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err = fmt.Fprint(w, ": keepalive\n\n"); err == nil {
				err = rc.Flush()
			}
		case u := <-updates:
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
	reply, err := s.svc.SupervisorCall(ctx, r.PathValue("supervisorId"), cmd)
	switch {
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

// handleSupervisorEscalationPark relays parking an open escalation out of the
// active queue; the id comes from the path and the JSON body
// ({reason, resumeCondition}) is optional.
func (s *Server) handleSupervisorEscalationPark(w http.ResponseWriter, r *http.Request) {
	id, ok := escalationIDParam(w, r)
	if !ok {
		return
	}
	var body hubpb.SupervisorEscalationPark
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
	body.EscalationId = id
	s.relaySupervisor(w, r, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationPark{
		EscalationPark: &body,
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
// snapshot (hub, clients, one state per client with a state), then clients,
// state, terminals, drains and leases events as they happen, the full snapshot again after a
// resync, and a keepalive comment every KeepAlive.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	events, cancel := s.reg.Subscribe()
	defer cancel()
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
	writeState := func(clientID string) error {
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
		list := s.reg.List()
		if err := write("clients", list); err != nil {
			return err
		}
		if err := write("supervisors", s.reg.Supervisors()); err != nil {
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
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err = fmt.Fprint(w, ": keepalive\n\n"); err == nil {
				err = rc.Flush()
			}
		case ev := <-events:
			switch ev.Kind {
			case ChangeClients:
				err = write("clients", s.reg.List())
			case ChangeSupervisors:
				err = write("supervisors", s.reg.Supervisors())
			case ChangeState:
				err = writeState(ev.ClientID)
			case ChangeTerminals:
				_, err = fmt.Fprintf(w, "event: terminals\ndata: {\"clientId\":%s}\n\n", strconv.Quote(ev.ClientID))
				if err == nil {
					err = rc.Flush()
				}
			case ChangeDrains, ChangeLeases, ChangeReleaseTrain, ChangeApprovals:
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
	s.relayAck(w, r, &hubpb.Request{Kind: &hubpb.Request_AnswerQuestion{AnswerQuestion: &body}},
		func(rp *hubpb.Reply) bool { return rp.GetAnswerQuestion() != nil })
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

func (s *Server) handleClearExhausted(w http.ResponseWriter, r *http.Request) {
	var body hubpb.ClearExhausted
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
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_ClearExhausted{ClearExhausted: &body}})
	if reply == nil {
		return
	}
	if res := reply.GetClearExhausted(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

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
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_DrainAdd{DrainAdd: &body}})
	if reply == nil {
		return
	}
	if res := reply.GetDrainAdd(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
}

func (s *Server) handleKillPane(w http.ResponseWriter, r *http.Request) {
	var body hubpb.KillPane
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
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_KillPane{KillPane: &body}})
	if reply == nil {
		return
	}
	if res := reply.GetKillPane(); res != nil {
		writeProto(w, http.StatusOK, res)
		return
	}
	writeErr(w, errUnexpectedReply)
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

func (s *Server) handleTerminalStart(w http.ResponseWriter, r *http.Request) {
	var body hubpb.TerminalStart
	if !decodeBody(w, r, &body) {
		return
	}
	if body.GetMachine() == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "machine is required")
		return
	}
	reply := s.relay(w, r, &hubpb.Request{Kind: &hubpb.Request_TerminalStart{TerminalStart: &body}})
	if reply == nil {
		return
	}
	if res := reply.GetTerminalStart(); res != nil {
		writeProto(w, http.StatusCreated, res)
		return
	}
	writeErr(w, errUnexpectedReply)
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
