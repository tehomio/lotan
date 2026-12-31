package supervisorrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Hub bridge reconnect pacing.
const (
	DefaultHubBackoffMin = time.Second
	DefaultHubBackoffMax = 30 * time.Second
	// hubHealthyAfter is how long a stream must stay up before the backoff
	// and the logged failure reason start over.
	hubHealthyAfter = 30 * time.Second
	// hubKeepaliveTime is how long a SupervisorConnect stream may stay quiet
	// before gRPC sends an HTTP/2 keepalive ping, so a dead node is detected
	// in seconds instead of waiting for the OS TCP timeout.
	hubKeepaliveTime = 30 * time.Second
	// hubKeepaliveTimeout is how long to wait for a keepalive ping reply
	// before tearing down the transport as unavailable.
	hubKeepaliveTimeout = 10 * time.Second
)

func hubKeepaliveParams() keepalive.ClientParameters {
	return keepalive.ClientParameters{
		Time:                hubKeepaliveTime,
		Timeout:             hubKeepaliveTimeout,
		PermitWithoutStream: false,
	}
}

// ErrHubUnsupported marks a Hub that does not implement SupervisorConnect.
var ErrHubUnsupported = errors.New("hub does not implement SupervisorConnect")

// HubBridgeConfig wires a HubBridge.
type HubBridgeConfig struct {
	// Address is the Hub's host:port.
	Address string
	// Token returns the Hub bearer token, sent as "authorization: Bearer"
	// metadata on every call and asked again on each one, so a rotated token
	// is picked up; "" sends no credentials. It is never logged.
	Token        func() string
	SupervisorID string
	// Host names this machine in the hello; default os.Hostname.
	Host string
	// Feed supplies the events and runtime state to push.
	Feed *Feed
	// Dispatcher receives the Hub's commands.
	Dispatcher *Dispatcher
	Logf       func(format string, args ...any)
	// OnFleetTarget receives the hub's fleet version target for this
	// supervisor's host; nil ignores it. It runs on the stream's receive
	// goroutine and must not block.
	OnFleetTarget func(*hubpb.FleetTarget)

	BackoffMin, BackoffMax time.Duration
	// Clock supplies the current time and timers; default SystemClock.
	Clock Clock
	// HubLostRolloutDelay is how long the hub connection must stay lost while
	// a known release run is rolling_out or soaking before raising a local
	// escalation with the revert command; default DefaultHubLostRolloutDelay.
	HubLostRolloutDelay time.Duration
}

// HubBridge is the runner's outbound SupervisorConnect client. It dials the
// Hub (never the other way round, so it works behind NAT), pushes runtime
// state and events, and answers the operator commands the Hub relays. A Hub
// that is down, rejects the credentials, or predates SupervisorConnect never
// affects the runner: the bridge logs the reason once and keeps retrying with
// backoff.
type HubBridge struct {
	cfg              HubBridgeConfig
	logf             func(string, ...any)
	clock            Clock
	lostRolloutDelay time.Duration

	mu                sync.Mutex
	stream            *hubStream
	releaseRuns       map[string]ReleaseRunSnapshot
	disconnectedSince time.Time
	escalatedOutage   bool
	outageCount       int
	outageRank        int
}

// NewHubBridge returns an unstarted HubBridge.
func NewHubBridge(cfg HubBridgeConfig) (*HubBridge, error) {
	if cfg.Address == "" || cfg.SupervisorID == "" || cfg.Feed == nil || cfg.Dispatcher == nil {
		return nil, errors.New("supervisorrun: hub bridge needs an address, a supervisor id, a feed and a dispatcher")
	}
	if cfg.Host == "" {
		cfg.Host, _ = os.Hostname()
	}
	if cfg.BackoffMin <= 0 {
		cfg.BackoffMin = DefaultHubBackoffMin
	}
	if cfg.BackoffMax < cfg.BackoffMin {
		cfg.BackoffMax = max(DefaultHubBackoffMax, cfg.BackoffMin)
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	clk := cfg.Clock
	if clk == nil {
		clk = SystemClock{}
	}
	delay := cfg.HubLostRolloutDelay
	if delay <= 0 {
		delay = DefaultHubLostRolloutDelay
	}
	b := &HubBridge{cfg: cfg, logf: logf, clock: clk, lostRolloutDelay: delay}
	b.loadCachedReleaseRuns()
	return b, nil
}

// hubStream serializes sends: a gRPC stream allows one concurrent sender.
type hubStream struct {
	mu sync.Mutex
	s  grpc.BidiStreamingClient[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]
}

func (h *hubStream) send(m *hubpb.SupervisorConnectRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.s.Send(m)
}

// bearerCreds sends the bearer token as per-call metadata over the plaintext
// transport the Hub client uses everywhere (the Hub is loopback or
// operator-chosen).
type bearerCreds struct{ token func() string }

func (b bearerCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	if b.token == nil {
		return nil, nil
	}
	if t := b.token(); t != "" {
		return map[string]string{"authorization": "Bearer " + t}, nil
	}
	return nil, nil
}

func (bearerCreds) RequireTransportSecurity() bool { return false }

// Heartbeat is the RunnerConfig.HubHeartbeat sink: it sends one heartbeat on
// the open stream. While the Hub is unreachable it does nothing and reports no
// error; the bridge reports connection trouble itself.
func (b *HubBridge) Heartbeat() HeartbeatFunc {
	return func(context.Context, time.Time) error {
		b.mu.Lock()
		s := b.stream
		b.mu.Unlock()
		if s == nil {
			return nil
		}
		err := s.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Heartbeat{Heartbeat: &hubpb.Heartbeat{}}})
		if errors.Is(err, io.EOF) {
			// gRPC reports a stream the Hub already ended (refused the
			// credentials, no SupervisorConnect, went away) as a bare io.EOF
			// on Send; the real status surfaces from the session's Recv, and
			// the session unpublishes the stream. The stream is published
			// before the Hub has confirmed anything, so this is the
			// disconnected case, not a heartbeat failure (lotan-r1ny).
			return nil
		}
		return err
	}
}

// Run keeps a SupervisorConnect stream open until ctx ends, then returns nil.
// It returns an error only for an unusable address.
func (b *HubBridge) Run(ctx context.Context) error {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bearerCreds{token: b.cfg.Token}),
		grpc.WithKeepaliveParams(hubKeepaliveParams()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff:           backoff.Config{BaseDelay: b.cfg.BackoffMin, Multiplier: 1.6, Jitter: 0.2, MaxDelay: b.cfg.BackoffMax},
			MinConnectTimeout: 5 * time.Second,
		}),
	}
	if config.IsLoopbackAddress(b.cfg.Address) {
		// A corporate HTTPS_PROXY must never carry loopback hub traffic.
		opts = append(opts, grpc.WithNoProxy())
	}
	cc, err := grpc.NewClient(b.cfg.Address, opts...)
	if err != nil {
		return fmt.Errorf("supervisorrun: hub address %s is unusable: %w", b.cfg.Address, err)
	}
	defer func() { _ = cc.Close() }()
	client := hubpb.NewHubServiceClient(cc)

	wait := b.cfg.BackoffMin
	lastNote := ""
	for ctx.Err() == nil {
		wasHealthy, err := b.session(ctx, client)
		if ctx.Err() != nil {
			return nil
		}
		if wasHealthy {
			wait, lastNote = b.cfg.BackoffMin, ""
		}
		note := b.describe(err)
		if note != lastNote {
			b.logf("%s", note)
			lastNote = note
		}
		if status.Code(err) == codes.Unavailable {
			b.onDisconnected(ctx)
		} else if !errors.Is(err, errFeedLagged) {
			// The hub answered (e.g. refused credentials, superseded stream,
			// or unimplemented), so it is reachable from this host.
			b.clearOutage("hub answered")
		}
		if errors.Is(err, ErrHubUnsupported) {
			wait = b.cfg.BackoffMax // an upgraded Hub is picked up, without hammering an old one
		}
		b.sleepBackoff(ctx, wait/2+rand.N(wait/2+1)) //nolint:gosec // backoff jitter, not security
		wait = min(2*wait, b.cfg.BackoffMax)
	}
	return nil
}

func (b *HubBridge) sleepBackoff(ctx context.Context, d time.Duration) {
	backoffTimer := b.clock.NewTimer(d)
	defer backoffTimer.Stop()
	var outageTimer Timer
	var outageC <-chan time.Time
	if rem, ok := b.nextLostRolloutWait(); ok && rem < d {
		outageTimer = b.clock.NewTimer(rem)
		defer outageTimer.Stop()
		outageC = outageTimer.C()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-backoffTimer.C():
			return
		case <-outageC:
			b.checkLostRollout(ctx)
			outageC = nil
		}
	}
}

// describe words a session failure for the log without ever including the
// token.
func (b *HubBridge) describe(err error) string {
	addr := b.cfg.Address
	switch {
	case errors.Is(err, ErrHubUnsupported):
		return fmt.Sprintf("hub at %s does not support managed supervisors (SupervisorConnect); the runner continues locally and keeps retrying", addr)
	}
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied:
		return fmt.Sprintf("hub at %s refused the supervisor's credentials; check [server] token_file", addr)
	case codes.Aborted:
		return fmt.Sprintf("hub at %s replaced this supervisor's stream (%s); reconnecting", addr, status.Convert(err).Message())
	case codes.Unavailable:
		return fmt.Sprintf("hub at %s is unreachable (%s); the runner continues locally and keeps retrying", addr, status.Convert(err).Message())
	}
	return fmt.Sprintf("hub stream to %s ended: %v; reconnecting", addr, err)
}

var errFeedLagged = errors.New("the bridge fell behind the event feed")

// session runs one SupervisorConnect stream until it fails. It reports
// whether the hub answered and stayed healthy for hubHealthyAfter.
func (b *HubBridge) session(ctx context.Context, client hubpb.HubServiceClient) (bool, error) {
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	raw, err := client.SupervisorConnect(sctx)
	if err != nil {
		return false, b.classify(err)
	}
	stream := &hubStream{s: raw}
	hello := &hubpb.SupervisorHello{SupervisorId: b.cfg.SupervisorID, Host: b.cfg.Host}
	if err := stream.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: hello}}); err != nil {
		return false, b.classify(b.recvErrAfterSend(raw, err))
	}
	sub, _, state, active := b.cfg.Feed.SubscribeWithHistory()
	defer sub.Cancel()
	if state != nil {
		if err := stream.send(stateMsg(*state, active)); err != nil {
			return false, b.classify(b.recvErrAfterSend(raw, err))
		}
	}
	b.mu.Lock()
	b.stream = stream
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		if b.stream == stream {
			b.stream = nil
		}
		b.mu.Unlock()
	}()

	// Do not arm the healthy timer until the hub actually answers with
	// response headers or a message (for older hubs that do not flush headers
	// on Hello); a stream that opens over TCP but never gets a reply must
	// never count as healthy, and must still drive lost-rollout escalation.
	acked := make(chan struct{})
	var ackOnce sync.Once
	markAcked := func() { ackOnce.Do(func() { close(acked) }) }
	go func() {
		if md, err := raw.Header(); err == nil && md != nil {
			markAcked()
		}
	}()
	silentTimer := b.clock.NewTimer(hubHealthyAfter)
	silentC := silentTimer.C()
	var outageTimer Timer
	var outageC <-chan time.Time
	var healthy Timer
	var healthyC <-chan time.Time
	defer func() {
		silentTimer.Stop()
		if outageTimer != nil {
			outageTimer.Stop()
		}
		if healthy != nil {
			healthy.Stop()
		}
	}()
	wasHealthy := false

	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := raw.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			markAcked()
			if ft := msg.GetFleetTarget(); ft != nil && b.cfg.OnFleetTarget != nil {
				b.cfg.OnFleetTarget(ft)
			}
			if cmd := msg.GetCommand(); cmd != nil {
				if err := stream.send(b.answer(sctx, cmd)); err != nil {
					// This goroutine owns Recv, so it reads the real status.
					recvErr <- b.recvErrAfterSend(raw, err)
					return
				}
			}
		}
	}()
	for {
		select {
		case <-acked:
			acked = nil
			silentTimer.Stop()
			silentC = nil
			if outageTimer != nil {
				outageTimer.Stop()
				outageTimer = nil
			}
			outageC = nil
			healthy = b.clock.NewTimer(hubHealthyAfter)
			healthyC = healthy.C()
		case <-silentC:
			silentC = nil
			b.markDisconnected()
			if rem, ok := b.nextLostRolloutWait(); ok {
				if rem == 0 {
					b.checkLostRollout(ctx)
				} else {
					outageTimer = b.clock.NewTimer(rem)
					outageC = outageTimer.C()
				}
			}
		case <-outageC:
			outageC = nil
			b.checkLostRollout(ctx)
		case <-healthyC:
			healthyC = nil
			wasHealthy = true
			b.onConnected()
		case ev, ok := <-sub.C:
			if !ok {
				return wasHealthy, errFeedLagged
			}
			if m := eventMsg(ev); m != nil {
				if err := stream.send(m); err != nil {
					return wasHealthy, b.classify(streamErrAfterSend(ctx, err, recvErr))
				}
			}
		case err := <-recvErr:
			return wasHealthy, b.classify(err)
		case <-ctx.Done():
			return wasHealthy, nil
		}
	}
}

// recvErrAfterSend returns the stream's real failure after a failed Send,
// which only reports io.EOF. It must run only where nothing else is calling
// Recv; messages the hub sent before ending the stream are dropped.
func (b *HubBridge) recvErrAfterSend(raw grpc.BidiStreamingClient[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse], sendErr error) error {
	if !errors.Is(sendErr, io.EOF) {
		return sendErr
	}
	for {
		if _, err := raw.Recv(); err != nil {
			return err
		}
	}
}

// streamErrAfterSend returns the stream's real failure after a failed Send
// once the receive goroutine owns Recv: a bare io.EOF must never be read as
// the hub answering, so it waits for the status that goroutine reports.
func streamErrAfterSend(ctx context.Context, sendErr error, recvErr <-chan error) error {
	if !errors.Is(sendErr, io.EOF) {
		return sendErr
	}
	select {
	case err := <-recvErr:
		return err
	case <-ctx.Done():
		return sendErr
	}
}

func (b *HubBridge) classify(err error) error {
	if status.Code(err) == codes.Unimplemented {
		return fmt.Errorf("%w: %s", ErrHubUnsupported, status.Convert(err).Message())
	}
	return err
}

// answer runs one Hub command and builds its reply.
func (b *HubBridge) answer(ctx context.Context, cmd *hubpb.SupervisorCommand) *hubpb.SupervisorConnectRequest {
	var err error
	d := b.cfg.Dispatcher
	switch k := cmd.GetKind().(type) {
	case *hubpb.SupervisorCommand_Message:
		err = d.Message(ctx, k.Message.GetText())
	case *hubpb.SupervisorCommand_Approval:
		var decision string
		switch k.Approval.GetVerdict() {
		case hubpb.SupervisorApprovalVerdict_SUPERVISOR_APPROVAL_VERDICT_APPROVED:
			decision = "approve"
		case hubpb.SupervisorApprovalVerdict_SUPERVISOR_APPROVAL_VERDICT_REJECTED:
			decision = "reject"
		}
		err = d.Approval(ctx, k.Approval.GetApprovalId(), decision, k.Approval.GetNote())
	case *hubpb.SupervisorCommand_Control:
		err = d.Control(ctx, controlAction(k.Control.GetAction()))
	case *hubpb.SupervisorCommand_Escalation:
		err = d.ResolveEscalation(ctx, k.Escalation.GetEscalationId(), k.Escalation.GetReason(), k.Escalation.GetCauseGone())
	case *hubpb.SupervisorCommand_EscalationAnswer:
		err = d.AnswerEscalation(ctx, k.EscalationAnswer.GetEscalationId(), k.EscalationAnswer.GetText(), k.EscalationAnswer.GetActor(), k.EscalationAnswer.GetRole())
	case *hubpb.SupervisorCommand_EscalationPark:
		var parkOpts ParkOptions
		parkOpts.OperatorAck = k.EscalationPark.GetOperatorAck()
		if raw := strings.TrimSpace(k.EscalationPark.GetExpiresAt()); raw != "" {
			ts, parseErr := time.Parse(time.RFC3339, raw)
			if parseErr != nil {
				err = fmt.Errorf("%w: invalid park expires_at: %w", ErrInvalidCommand, parseErr)
				break
			}
			parkOpts.ExpiresAt = ts
		}
		err = d.ParkEscalationWithOptions(ctx, k.EscalationPark.GetEscalationId(), k.EscalationPark.GetReason(), k.EscalationPark.GetResumeCondition(), parkOpts)
	case *hubpb.SupervisorCommand_EscalationUnpark:
		err = d.UnparkEscalation(ctx, k.EscalationUnpark.GetEscalationId())
	case *hubpb.SupervisorCommand_Wake:
		we := wakeException(k.Wake, b.clock.Now())
		b.observeReleaseWake(we)
		if we.Flow == supervisorflows.ReleaseRunFlowName && we.Kind == wakeKindReleaseState {
			break
		}
		err = d.Wake(ctx, we)
	default:
		err = fmt.Errorf("%w: unknown command", ErrInvalidCommand)
	}
	reply := &hubpb.SupervisorReply{RequestId: cmd.GetRequestId(), Result: &hubpb.SupervisorReply_Ack{Ack: &hubpb.SupervisorAck{}}}
	if err != nil {
		code := hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE
		switch {
		case errors.Is(err, ErrInvalidCommand), errors.Is(err, ErrInvalidEscalation):
			code = hubpb.ErrorCode_ERROR_CODE_INVALID
		case errors.Is(err, ErrUnknownApproval), errors.Is(err, ErrUnknownEscalation):
			code = hubpb.ErrorCode_ERROR_CODE_NOT_FOUND
		case errors.Is(err, ErrEscalationRefused):
			code = hubpb.ErrorCode_ERROR_CODE_REFUSED
		}
		reply.Result = &hubpb.SupervisorReply_Error{Error: &hubpb.ReplyError{Code: code, Message: err.Error()}}
	}
	return &hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Reply{Reply: reply}}
}

// wakeException is the normalized exception of a server flow's wake. The wake's
// details_json carries the flow's whole bounded exception (severity, facts,
// dedup key); the typed fields override it, and an unreadable document leaves
// just those fields. Every string is untrusted flow data and is scrubbed and
// bounded by Normalize. Keys of details_json that are not WakeException's own
// envelope fields (a flow may send flat context such as status or decidedBy)
// are kept as Facts; an explicit "facts" entry wins over a flat key.
func wakeException(w *hubpb.SupervisorWake, now time.Time) supervisorflows.WakeException {
	var e supervisorflows.WakeException
	if raw := w.GetDetailsJson(); raw != "" {
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			e = supervisorflows.WakeException{}
		} else {
			e.Facts = flatWakeFacts([]byte(raw), e.Facts)
		}
	}
	e.Kind, e.Repo, e.Target, e.Summary = w.GetKind(), w.GetHubRepoId(), w.GetTarget(), w.GetSummary()
	return e.Normalize(w.GetFlow(), now)
}

// wakeEnvelopeKeys are the details_json keys that WakeException decodes itself.
var wakeEnvelopeKeys = map[string]bool{
	"schema": true, "flow": true, "kind": true, "severity": true, "repo": true, "target": true,
	"summary": true, "facts": true, "dedup_key": true, "created_at": true,
}

// flatWakeFacts returns explicit merged with every non-envelope key of the
// details_json object raw; explicit entries win. It returns explicit when raw
// has no such key.
func flatWakeFacts(raw []byte, explicit map[string]any) map[string]any {
	var flat map[string]any
	if json.Unmarshal(raw, &flat) != nil {
		return explicit
	}
	var facts map[string]any
	for k, v := range flat {
		if !wakeEnvelopeKeys[k] {
			if facts == nil {
				facts = map[string]any{}
			}
			facts[k] = v
		}
	}
	if facts == nil {
		return explicit
	}
	maps.Copy(facts, explicit)
	return facts
}

func controlAction(a hubpb.SupervisorControlAction) string {
	switch a {
	case hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_TRIM:
		return "trim"
	case hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_RECYCLE:
		return "recycle"
	case hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_WAKE:
		return "wake"
	}
	// Any other named action (the Hub's "self_release" is
	// SUPERVISOR_CONTROL_ACTION_SELF_RELEASE) goes to the dispatcher as its
	// lower-case suffix, which rejects names it does not know.
	if n, ok := strings.CutPrefix(a.String(), "SUPERVISOR_CONTROL_ACTION_"); ok && n != "UNSPECIFIED" {
		return strings.ToLower(n)
	}
	return ""
}

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func contextProto(c ContextMeter) *hubpb.SupervisorContextMeter {
	return &hubpb.SupervisorContextMeter{
		EstimatedTokens:  int32(min(c.EstimatedTokens, 1<<31-1)),  //nolint:gosec // clamped
		TrimHighTokens:   int32(min(c.TrimHighTokens, 1<<31-1)),   //nolint:gosec // clamped
		TrimTargetTokens: int32(min(c.TrimTargetTokens, 1<<31-1)), //nolint:gosec // clamped
		TrimCount:        int32(min(c.TrimCount, 1<<31-1)),        //nolint:gosec // clamped
		LastTrimAt:       ts(c.LastTrimAt),
	}
}

func approvalProto(a ApprovalRecord) *hubpb.SupervisorApproval {
	return &hubpb.SupervisorApproval{Id: a.ID, Kind: a.Kind, Repo: a.Repo, Summary: a.Summary, Details: a.Details, CreatedAt: ts(a.CreatedAt)}
}

func escalationProto(e EscalationRecord) *hubpb.SupervisorEscalation {
	out := &hubpb.SupervisorEscalation{
		Id: e.ID, DedupKey: e.DedupKey, Flow: e.Flow, Kind: e.Kind, Repo: e.Repo, Target: e.Target,
		Summary: e.Summary, Diagnosis: e.Diagnosis, Recommendation: e.Recommendation,
		SuggestedAction: e.SuggestedAction, ClientId: e.ClientID, RunId: e.RunID, BeadId: e.BeadID,
		CreatedAt: ts(e.CreatedAt), UpdatedAt: ts(e.UpdatedAt),
		Disposition: e.EffectiveDisposition(), ParkedReason: e.ParkedReason,
		ResumeCondition: e.ResumeCondition, ParkedAt: ts(e.ParkedAt),
		ParkedUntil: ts(e.ParkedUntil), ParkedAckBy: e.ParkedAckBy,
		Severity: string(e.Severity), Impact: e.Impact, AtRisk: e.AtRisk, Subject: e.Subject, Cause: e.Cause,
		WhatChanged: e.WhatChanged, Answer: e.Answer, AnsweredAt: ts(e.AnsweredAt),
		AnsweredBy: e.AnsweredBy, AnswerRole: e.AnswerRole, AnswerInformationOnly: e.AnswerInformationOnly,
		ClosedAt: ts(e.ClosedAt), CloseReason: e.CloseReason, MergedKeys: e.MergedKeys,
	}
	// The triage fields are documented empty once the escalation left triage,
	// whatever the record still carries from it.
	if e.IsTriaging() {
		out.TriageDeliveredAt = ts(e.TriageDeliveredAt)
		out.TriageDeadlineAt = ts(e.TriageDeadlineAt)
		out.TriageExtended = e.TriageExtended
	}
	return out
}

func snapshotProto(s StatusSnapshot) *hubpb.SupervisorStatusSnapshot {
	out := &hubpb.SupervisorStatusSnapshot{GeneratedAt: ts(s.GeneratedAt), SummaryText: s.SummaryText}
	for _, raw := range s.Instances {
		var d hubpb.DrainView
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &d); err == nil {
			out.Instances = append(out.Instances, &d)
		}
	}
	return out
}

// RuntimeStateProto converts st, which never holds credentials, to its wire
// form; activeTurn is whether a turn is running now.
func RuntimeStateProto(st RuntimeState, activeTurn bool) *hubpb.SupervisorRuntimeState {
	out := &hubpb.SupervisorRuntimeState{
		SupervisorId:      st.SupervisorID,
		UpdatedAt:         ts(st.UpdatedAt),
		SessionGeneration: int32(min(st.SessionGeneration, 1<<31-1)), //nolint:gosec // clamped
		PluginFingerprint: st.PluginFingerprint,
		RecyclePending:    st.RecyclePending,
		RecycleReason:     st.RecycleReason,
		ActiveTurn:        activeTurn,
		Context:           contextProto(st.Context),
		ActiveSkills:      st.ActiveSkills,
		ResetCounters:     map[string]int32{},
		Degraded:          st.Degraded,
		DegradedReason:    st.DegradedReason,
	}
	for _, p := range st.ActivePlugins {
		out.ActivePlugins = append(out.ActivePlugins, &hubpb.SupervisorPlugin{Name: p.Name, Version: p.Version, Enabled: p.Enabled})
	}
	for _, a := range st.InFlightSubagents {
		out.InFlightSubagents = append(out.InFlightSubagents, &hubpb.SupervisorSubagent{
			Id: a.ID, Kind: a.Kind, Repo: a.Repo, Target: a.Target, Persona: a.Persona, StartedAt: ts(a.StartedAt), Status: a.Status,
		})
	}
	for _, a := range st.PendingApprovals {
		out.PendingApprovals = append(out.PendingApprovals, approvalProto(a))
	}
	for _, e := range st.Escalations {
		out.Escalations = append(out.Escalations, escalationProto(e))
	}
	for _, e := range st.RecentlyClosed {
		out.RecentlyClosed = append(out.RecentlyClosed, escalationProto(e))
	}
	for k, v := range st.ResetCounters {
		out.ResetCounters[k] = int32(min(v, 1<<31-1)) //nolint:gosec // clamped
	}
	if st.LastStatusSnapshot != nil {
		out.LastStatusSnapshot = snapshotProto(*st.LastStatusSnapshot)
	}
	return out
}

func stateMsg(st RuntimeState, active bool) *hubpb.SupervisorConnectRequest {
	return &hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_State{State: RuntimeStateProto(st, active)}}
}

var eventKinds = map[FeedKind]hubpb.SupervisorEventKind{
	FeedChatDelta:        hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_CHAT_DELTA,
	FeedMessageEnd:       hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_MESSAGE_END,
	FeedOperatorMessage:  hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_OPERATOR_MESSAGE,
	FeedWake:             hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_WAKE,
	FeedToolStart:        hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_TOOL_START,
	FeedToolEnd:          hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_TOOL_END,
	FeedApprovalCreated:  hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_APPROVAL_CREATED,
	FeedApprovalResolved: hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_APPROVAL_RESOLVED,
	FeedContextMeter:     hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_CONTEXT_METER,
	FeedStatusSnapshot:   hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_STATUS_SNAPSHOT,
	FeedRecycleState:     hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_RECYCLE_STATE,
}

// eventMsg maps a feed event to its wire message: a state push for FeedState,
// a SupervisorEvent for the rest.
func eventMsg(ev FeedEvent) *hubpb.SupervisorConnectRequest {
	if ev.Kind == FeedState {
		if ev.State == nil {
			return nil
		}
		return stateMsg(*ev.State, ev.ActiveTurn)
	}
	kind, ok := eventKinds[ev.Kind]
	if !ok {
		return nil
	}
	out := &hubpb.SupervisorEvent{
		Kind: kind, At: ts(ev.At), Text: ev.Text, WakeReason: ev.WakeReason, ToolName: ev.ToolName,
		RecyclePending: ev.RecyclePending, RecycleReason: ev.RecycleReason,
	}
	if ev.Approval != nil {
		out.Approval = approvalProto(*ev.Approval)
	}
	if ev.Context != nil {
		out.Context = contextProto(*ev.Context)
	}
	if ev.StatusSnapshot != nil {
		out.StatusSnapshot = snapshotProto(*ev.StatusSnapshot)
	}
	return &hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Event{Event: out}}
}
