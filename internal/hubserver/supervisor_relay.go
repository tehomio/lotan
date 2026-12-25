package hubserver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ErrSupervisorOffline: the supervisor has no open SupervisorConnect stream.
var ErrSupervisorOffline = errors.New("supervisor offline")

// supConn is one open SupervisorConnect stream of a managed supervisor.
type supConn struct {
	id, host string
	// principal is who the stream authenticated as; it scopes the wakes the
	// stream receives (SendSupervisorWake).
	principal Principal
	out       chan *hubpb.SupervisorConnectResponse
	gone      chan struct{}
	goneOnce  sync.Once

	mu      sync.Mutex
	pending map[string]chan *hubpb.SupervisorReply
}

func newSupConn(id, host string, p Principal) *supConn {
	return &supConn{
		id:        id,
		host:      host,
		principal: p,
		out:       make(chan *hubpb.SupervisorConnectResponse, sendBuffer),
		gone:      make(chan struct{}),
		pending:   map[string]chan *hubpb.SupervisorReply{},
	}
}

func (c *supConn) shutdown() { c.goneOnce.Do(func() { close(c.gone) }) }

func (c *supConn) deliverReply(r *hubpb.SupervisorReply) {
	c.mu.Lock()
	ch := c.pending[r.GetRequestId()]
	delete(c.pending, r.GetRequestId())
	c.mu.Unlock()
	if ch != nil {
		ch <- r // buffered 1, one delivery per id
	}
}

// call sends cmd with a fresh request id and waits for its reply.
func (c *supConn) call(ctx context.Context, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	id := randomHex(8)
	cmd.RequestId = id
	ch := make(chan *hubpb.SupervisorReply, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	msg := &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: cmd}}
	select {
	case c.out <- msg:
	case <-c.gone:
		return nil, fmt.Errorf("%w: SupervisorConnect stream ended", ErrSupervisorOffline)
	case <-ctx.Done():
		return nil, ctxErr(ctx)
	}
	select {
	case r := <-ch:
		if e := r.GetError(); e != nil {
			return nil, &ReplyErr{Code: e.GetCode(), Message: e.GetMessage()}
		}
		return r, nil
	case <-c.gone:
		return nil, fmt.Errorf("%w: SupervisorConnect stream ended", ErrSupervisorOffline)
	case <-ctx.Done():
		return nil, ctxErr(ctx)
	}
}

// SupervisorConnect serves one managed supervisor runtime's long-lived stream.
// The first message must be a Hello naming the supervisor; it registers the
// supervisor as a managed runtime. Afterwards heartbeats, runtime states,
// events and replies flow in, and commands flow out. A Hello that carries a
// client id and session id must name the client's current session, and the
// stream ends ABORTED when that session is superseded. A newer stream for the
// same supervisor replaces this one (ABORTED).
func (s *Service) SupervisorConnect(stream grpc.BidiStreamingServer[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "first SupervisorConnect message must be hello")
	}
	if hello.GetSupervisorId() == "" {
		return status.Error(codes.InvalidArgument, "supervisor_id is required")
	}
	var superseded <-chan struct{} // nil blocks forever: no client session bound
	if hello.GetClientId() != "" || hello.GetSessionId() != "" {
		// A scoped token is checked before the session lookup, so it cannot
		// probe client ids outside its scope (NotFound vs Aborted).
		if err := authorizeClient(stream.Context(), s.reg, hello.GetClientId()); err != nil {
			return err
		}
		done, err := s.reg.Session(hello.GetClientId(), hello.GetSessionId())
		switch {
		case errors.Is(err, ErrSupersededSession):
			return status.Error(codes.Aborted, err.Error())
		case err != nil:
			return status.Error(codes.NotFound, err.Error())
		}
		superseded = done
	}
	p, _ := PrincipalFrom(stream.Context())
	c := newSupConn(hello.GetSupervisorId(), hello.GetHost(), p)
	if err := s.attachSupervisor(c); err != nil {
		s.log.Info("supervisor refused", "supervisor", c.id, "actor", p.Name, "err", err)
		return status.Error(codes.PermissionDenied, supervisorRefusal(c.id))
	}
	defer s.detachSupervisor(c)
	s.log.Info("supervisor connected", "supervisor", c.id, "host", c.host)
	if t := s.fleetTargetFor(c.host); t != nil {
		// The supervisor restarts itself last, after its host's loops reach
		// the target (design §7); it needs the target to know when.
		c.out <- fleetSupervisorMsg(t)
	}
	if s.opts.OnSupervisorConnect != nil {
		go s.opts.OnSupervisorConnect(stream.Context())
	}

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			s.handleSupervisor(c, msg)
		}
	}()
	for {
		select {
		case msg := <-c.out:
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-superseded:
			return status.Error(codes.Aborted, ErrSupersededSession.Error())
		case <-c.gone:
			return status.Error(codes.Aborted, "replaced by a newer SupervisorConnect stream")
		case err := <-recvErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func (s *Service) handleSupervisor(c *supConn, msg *hubpb.SupervisorConnectRequest) {
	var err error
	switch body := msg.GetBody().(type) {
	case *hubpb.SupervisorConnectRequest_Heartbeat:
		err = s.reg.TouchSupervisor(c.id)
		if errors.Is(err, ErrSupervisorNotFound) { // forgotten through the API while connected
			s.reconnectIfCurrent(c)
			err = nil
		}
	case *hubpb.SupervisorConnectRequest_State:
		err = s.reg.SetSupervisorRuntime(c.id, body.State)
		if errors.Is(err, ErrSupervisorNotFound) {
			s.reconnectIfCurrent(c)
			err = s.reg.SetSupervisorRuntime(c.id, body.State)
		}
	case *hubpb.SupervisorConnectRequest_Event:
		err = s.reg.PublishSupervisorEvent(c.id, body.Event)
	case *hubpb.SupervisorConnectRequest_Reply:
		c.deliverReply(body.Reply)
	}
	if err != nil {
		s.log.Debug("supervisor message dropped", "supervisor", c.id, "err", err)
	}
}

// attachSupervisor registers c's supervisor as managed and makes c its
// stream, ending any previous one. The registry update happens under s.mu so
// a concurrent detach of the previous stream cannot interleave with it. A
// principal that does not cover the existing record's credential scope is
// refused with errSupervisorNotCovered before the swap, so the live stream
// is kept; so is one that does not cover the live stream's principal, even
// after the record was forgotten under it.
func (s *Service) attachSupervisor(c *supConn) error {
	s.mu.Lock()
	if old := s.sups[c.id]; old != nil && !scopeCovered(c.principal, old.principal.Repos) {
		s.mu.Unlock()
		return errSupervisorNotCovered
	}
	if _, ok := s.reg.ConnectSupervisorAs(c.id, c.host, c.principal.Role, c.principal.Repos, scopeAdmit(c.principal)); !ok {
		s.mu.Unlock()
		return errSupervisorNotCovered
	}
	old := s.sups[c.id]
	s.sups[c.id] = c
	s.mu.Unlock()
	if old != nil {
		old.shutdown()
	}
	return nil
}

// reconnectIfCurrent re-registers a supervisor forgotten through the API while
// its stream stayed open, but only while c is still the supervisor's stream; a
// replaced or detached stream must not resurrect the record. When another
// principal recreated the record meanwhile and c's principal does not cover
// it, c is dropped and ended.
func (s *Service) reconnectIfCurrent(c *supConn) {
	s.mu.Lock()
	if s.sups[c.id] != c {
		s.mu.Unlock()
		return
	}
	if _, ok := s.reg.ConnectSupervisorAs(c.id, c.host, c.principal.Role, c.principal.Repos, scopeAdmit(c.principal)); ok {
		s.mu.Unlock()
		return
	}
	delete(s.sups, c.id)
	s.mu.Unlock()
	c.shutdown()
}

// heartbeatSupervisorAs is Registry.HeartbeatSupervisorAs on behalf of p. A
// repository-scoped p is also refused (ok false) while an open stream whose
// principal p does not cover is attached to the id, so a heartbeat cannot
// recreate a record forgotten under a live stream with p's narrower scope.
// The stream check and the registry write share s.mu with attach and detach.
func (s *Service) heartbeatSupervisorAs(hb *hubpb.SupervisorHeartbeat, p Principal) (*hubpb.SupervisorInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.sups[hb.GetSupervisorId()]; c != nil && !scopeCovered(p, c.principal.Repos) {
		return nil, false
	}
	return s.reg.HeartbeatSupervisorAs(hb, p.Repos, scopeAdmit(p))
}

// removeSupervisorAs is Registry.RemoveSupervisorIf with admit, refused with
// errSupervisorNotCovered when admit is set and p does not cover the
// principal of the supervisor's open stream; the stream check and the removal
// share s.mu.
func (s *Service) removeSupervisorAs(id string, p Principal, admit func(scope []string) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.sups[id]; c != nil && admit != nil && !scopeCovered(p, c.principal.Repos) {
		return errSupervisorNotCovered
	}
	return s.reg.RemoveSupervisorIf(id, admit)
}

// detachSupervisor drops c and, only if c is still the current stream, marks
// the supervisor unmanaged. The check and the registry update share s.mu so a
// newer stream's attach cannot have its managed flag cleared.
func (s *Service) detachSupervisor(c *supConn) {
	s.mu.Lock()
	if s.sups[c.id] == c {
		delete(s.sups, c.id)
		s.reg.DisconnectSupervisor(c.id)
	}
	s.mu.Unlock()
	c.shutdown()
	s.log.Info("supervisor disconnected", "supervisor", c.id)
}

// SupervisorCall sends cmd to a managed supervisor and waits for its reply. It
// assigns a fresh request id. An unknown supervisor is ErrSupervisorNotFound;
// one without an open stream is ErrSupervisorOffline; a ReplyError result is
// returned as *ReplyErr; a ctx deadline is ErrClientTimeout. The caller bounds
// ctx.
func (s *Service) SupervisorCall(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	return s.supervisorCallIf(ctx, supervisorID, cmd, nil)
}

// supervisorCallIf is SupervisorCall that sends only when allow (when set)
// accepts the principal of the supervisor's open stream, checked under s.mu
// with the stream lookup; otherwise it is errSupervisorNotCovered and nothing
// is sent.
func (s *Service) supervisorCallIf(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand, allow func(Principal) bool) (*hubpb.SupervisorReply, error) {
	if _, err := s.reg.SupervisorRuntime(supervisorID); err != nil && !errors.Is(err, ErrSupervisorNoState) {
		return nil, err
	}
	s.mu.Lock()
	c := s.sups[supervisorID]
	if c != nil && allow != nil && !allow(c.principal) {
		s.mu.Unlock()
		return nil, errSupervisorNotCovered
	}
	s.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("%w: supervisor has no open SupervisorConnect stream", ErrSupervisorOffline)
	}
	return c.call(ctx, cmd)
}

// supervisorConnected reports whether the supervisor has an open
// SupervisorConnect stream.
func (s *Service) supervisorConnected(supervisorID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sups[supervisorID] != nil
}

// SendSupervisorWake pushes wake as a SupervisorCommand{Wake} to every
// connected supervisor allowed to see its repository, without blocking on a
// reply: a wake is a notification. Each push's SupervisorAck is awaited in
// the background and counted as the wake's outcome (see sendWake).
// A repository wake (HubRepoId set) reaches a repository-scoped supervisor
// only when its principal allows that repository (resolved through
// ServiceOptions.RepoName; unresolvable means wildcard-scoped supervisors
// only); a hub-wide wake reaches every supervisor. It returns how many
// streams took the wake, and ErrSupervisorOffline when none did, so a caller
// can buffer it for a reconnect. ctx bounds the wait for room on a stream.
func (s *Service) SendSupervisorWake(ctx context.Context, wake *hubpb.SupervisorWake) (int, error) {
	if wake == nil {
		return 0, errors.New("hubserver: nil supervisor wake")
	}
	repoName, resolved := "", false
	if id := wake.GetHubRepoId(); id != "" && s.opts.RepoName != nil {
		if name, err := s.opts.RepoName(ctx, id); err == nil {
			repoName, resolved = name, true
		}
	}
	return s.sendWake(ctx, wake, func(p Principal) bool {
		switch {
		case wake.GetHubRepoId() == "":
			return true
		case p.AllowsRepo(""): // wildcard scope
			return true
		}
		return resolved && p.AllowsRepo(repoName)
	})
}

// SendSupervisorWakeForRepo pushes wake to the connected supervisors whose
// principal allows repoName ("owner/repo") — for a hub-managed and a
// standalone client alike. An empty repoName falls back to the name of
// wake.HubRepoId (ServiceOptions.RepoName); a repository that stays unknown
// reaches wildcard-scoped supervisors only, so a wake never crosses into a
// repository a token does not cover. The return values are SendSupervisorWake's.
func (s *Service) SendSupervisorWakeForRepo(ctx context.Context, repoName string, wake *hubpb.SupervisorWake) (int, error) {
	if wake == nil {
		return 0, errors.New("hubserver: nil supervisor wake")
	}
	if repoName == "" && wake.GetHubRepoId() != "" && s.opts.RepoName != nil {
		if name, err := s.opts.RepoName(ctx, wake.GetHubRepoId()); err == nil {
			repoName = name
		}
	}
	return s.sendWake(ctx, wake, func(p Principal) bool { return p.AllowsRepo(repoName) })
}

// sendWake pushes wake to every connected supervisor whose principal allowed
// admits (see SendSupervisorWake). Each push waits for the runtime's
// SupervisorAck in its own goroutine (up to ServiceOptions.WakeAckTimeout),
// so the caller never blocks on it; the outcome is counted on the
// supervisor's record (Registry.RecordSupervisorWake) and handed to
// ServiceOptions.OnWakeOutcome. A wake that could not be pushed counts as
// dropped.
func (s *Service) sendWake(ctx context.Context, wake *hubpb.SupervisorWake, allowed func(Principal) bool) (int, error) {
	s.mu.Lock()
	targets := make([]*supConn, 0, len(s.sups))
	for _, c := range s.sups {
		if allowed(c.principal) {
			targets = append(targets, c)
		}
	}
	s.mu.Unlock()
	sent := 0
	for i, c := range targets {
		id := randomHex(8)
		cmd := &hubpb.SupervisorCommand{RequestId: id, Kind: &hubpb.SupervisorCommand_Wake{Wake: proto.Clone(wake).(*hubpb.SupervisorWake)}}
		msg := &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: cmd}}
		ack := c.expect(id)
		select {
		case c.out <- msg:
			sent++
			go s.awaitWakeAck(c, id, ack, cmd.GetWake())
		case <-c.gone:
			c.forget(id)
			s.recordWake(c.id, wake, WakeOutcome{Status: WakeDropped, Reason: "the SupervisorConnect stream ended"})
		case <-ctx.Done():
			c.forget(id)
			for _, rest := range targets[i:] {
				s.recordWake(rest.id, wake, WakeOutcome{Status: WakeDropped, Reason: "no room on the SupervisorConnect stream"})
			}
			if sent == 0 {
				return 0, ctxErr(ctx)
			}
			return sent, nil
		}
	}
	if sent == 0 {
		return 0, fmt.Errorf("%w: no connected supervisor may receive this wake", ErrSupervisorOffline)
	}
	return sent, nil
}

// Wake outcome statuses (WakeOutcome.Status). A runtime answers a wake with
// SupervisorAck.outcome "ok" (or empty, from a runtime that predates it),
// "skipped" or "degraded"; the hub counts a wake it could not push, one
// answered with an error and one left unanswered past WakeAckTimeout as
// dropped.
const (
	WakeDelivered = "ok"
	WakeSkipped   = "skipped"
	WakeDegraded  = "degraded"
	WakeDropped   = "dropped"
)

// DefaultWakeAckTimeout is how long the hub waits for a supervisor's
// SupervisorAck to a pushed wake before counting it dropped.
const DefaultWakeAckTimeout = 10 * time.Second

// maxWakeReasonBytes bounds the reason kept from a supervisor's ack.
const maxWakeReasonBytes = 256

// WakeOutcome is how one supervisor answered one server wake.
type WakeOutcome struct {
	// Status is WakeDelivered, WakeSkipped, WakeDegraded or WakeDropped.
	Status string
	// Reason is the runtime's bounded, secret-scrubbed reason, or why the
	// hub counted the wake dropped.
	Reason string
}

// expect registers a reply channel for request id.
func (c *supConn) expect(id string) chan *hubpb.SupervisorReply {
	ch := make(chan *hubpb.SupervisorReply, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	return ch
}

// forget drops request id's reply channel.
func (c *supConn) forget(id string) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// awaitWakeAck waits for c's reply to wake request id and records it.
func (s *Service) awaitWakeAck(c *supConn, id string, ack <-chan *hubpb.SupervisorReply, wake *hubpb.SupervisorWake) {
	defer c.forget(id)
	timeout := s.opts.WakeAckTimeout
	if timeout <= 0 {
		timeout = DefaultWakeAckTimeout
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	var out WakeOutcome
	select {
	case r := <-ack:
		out = wakeOutcome(r)
	case <-c.gone:
		out = WakeOutcome{Status: WakeDropped, Reason: "the SupervisorConnect stream ended before the wake was acknowledged"}
	case <-t.C:
		out = WakeOutcome{Status: WakeDropped, Reason: fmt.Sprintf("no acknowledgement within %s", timeout)}
	}
	s.recordWake(c.id, wake, out)
}

// wakeOutcome classifies a supervisor's reply to a wake.
func wakeOutcome(r *hubpb.SupervisorReply) WakeOutcome {
	if e := r.GetError(); e != nil {
		return WakeOutcome{Status: WakeDropped, Reason: boundWakeReason(e.GetCode().String() + ": " + e.GetMessage())}
	}
	reason := boundWakeReason(r.GetAck().GetReason())
	switch strings.ToLower(strings.TrimSpace(r.GetAck().GetOutcome())) {
	case "", WakeDelivered:
		return WakeOutcome{Status: WakeDelivered, Reason: reason}
	case WakeSkipped:
		return WakeOutcome{Status: WakeSkipped, Reason: reason}
	default:
		// "degraded", or an outcome this hub does not know: not delivered
		// cleanly, so it counts against the supervisor's wake health.
		return WakeOutcome{Status: WakeDegraded, Reason: reason}
	}
}

// boundWakeReason scrubs secrets from reason and bounds it.
func boundWakeReason(reason string) string {
	reason = redact.Secrets(strings.TrimSpace(reason))
	if len(reason) > maxWakeReasonBytes {
		reason = strings.ToValidUTF8(reason[:maxWakeReasonBytes], "")
	}
	return reason
}

// recordWake counts out on the supervisor's record and hands it to
// ServiceOptions.OnWakeOutcome.
func (s *Service) recordWake(supervisorID string, wake *hubpb.SupervisorWake, out WakeOutcome) {
	if err := s.reg.RecordSupervisorWake(supervisorID, out); err != nil {
		s.log.Debug("wake outcome not counted", "supervisor", supervisorID, "err", err)
	}
	if s.opts.OnWakeOutcome != nil {
		s.opts.OnWakeOutcome(supervisorID, wake, out)
	}
}

// Worker-question wake identity (flow "question", kind "worker-question").
const (
	WakeFlowQuestion       = "question"
	WakeKindWorkerQuestion = "worker-question"
	maxWakeSummaryText     = 200
)

// workerQuestionWake is the actionable SupervisorWake for a new worker
// question; its text fields are secret-scrubbed.
func workerQuestionWake(nq NewQuestion) *hubpb.SupervisorWake {
	q := nq.Question
	text := redact.Secrets(q.GetQuestion())
	options := make([]string, 0, len(q.GetOptions()))
	for _, o := range q.GetOptions() {
		options = append(options, redact.Secrets(o))
	}
	details, _ := json.Marshal(map[string]any{
		"severity": string(supervisorflows.WakeActionable), "client_id": nq.ClientID, "repo_key": nq.RepoKey, "repo_name": nq.RepoName,
		"run": q.GetRun(), "bead": nq.Bead, "question_id": q.GetQuestionId(), "question": text,
		"asked_by": q.GetAskedBy(), "options": options, "asked_at": q.GetAskedAt(),
	})
	summary := text
	if r := []rune(summary); len(r) > maxWakeSummaryText {
		summary = string(r[:maxWakeSummaryText]) + "…"
	}
	return &hubpb.SupervisorWake{
		Flow: WakeFlowQuestion, Kind: WakeKindWorkerQuestion, HubRepoId: nq.HubRepoID, Target: q.GetQuestionId(),
		Summary:     fmt.Sprintf("worker question from run %s in %s: %s", q.GetRun(), cmp.Or(nq.RepoName, nq.RepoKey), summary),
		DetailsJson: string(details),
	}
}

// pushQuestions pushes one worker-question wake per new question to the
// supervisors allowed to see the asking client's repository. It runs off the
// client's receive loop; an undelivered wake is left to the supervisors'
// question polling.
func (s *Service) pushQuestions(added []NewQuestion) {
	for _, nq := range added {
		ctx, cancel := context.WithTimeout(context.Background(), dispatchSendTimeout)
		if _, err := s.SendSupervisorWakeForRepo(ctx, nq.RepoName, workerQuestionWake(nq)); err != nil {
			s.log.Debug("worker question wake not delivered", "client", nq.ClientID, "question", nq.Question.GetQuestionId(), "err", err)
		}
		cancel()
	}
}
