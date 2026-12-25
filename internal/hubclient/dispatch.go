package hubclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/webview"
)

// requestTimeout bounds one request's work; the hub waits about as long.
const requestTimeout = 8 * time.Second

// maxChunk is the largest TerminalData payload sent to the hub.
const maxChunk = 32 * 1024

// dispatch answers one hub Request with a Reply of the same id. A handler
// panic becomes INTERNAL.
func (s *session) dispatch(ctx context.Context, req *hubpb.Request) {
	reply := func() (reply *hubpb.Reply) {
		defer func() {
			if p := recover(); p != nil {
				reply = errorReply(refuse(hubpb.ErrorCode_ERROR_CODE_INTERNAL, "request handler panicked: %v", p))
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		return s.handle(ctx, req)
	}()
	reply.RequestId = req.GetRequestId()
	_ = s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_Reply{Reply: reply}})
}

var (
	errNoActions = refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "this loop serves no repository actions")
	errNoHC      = refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "no hc core is configured")
)

func (s *session) handle(ctx context.Context, req *hubpb.Request) *hubpb.Reply {
	o := s.c.o
	result := func(err error, ok *hubpb.Reply) *hubpb.Reply {
		if err != nil {
			return errorReply(err)
		}
		return ok
	}
	switch k := req.GetKind().(type) {
	case *hubpb.Request_BacklogSearch:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.BacklogSearch(k.BacklogSearch.GetQuery(), int(k.BacklogSearch.GetLimit()), k.BacklogSearch.GetEpicsOnly())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_BacklogSearch{BacklogSearch: res}})
	case *hubpb.Request_AnswerQuestion:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		a := k.AnswerQuestion
		err := o.Actions.Answer(a.GetRun(), a.GetQuestionId(), a.GetText(), a.GetActor(), a.GetRole())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestionResult{}}})
	case *hubpb.Request_RequestResearch:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		err := o.Actions.RequestResearch(k.RequestResearch.GetBead())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_RequestResearch{RequestResearch: &hubpb.RequestResearchResult{}}})
	case *hubpb.Request_ClearExhausted:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		err := o.Actions.ClearExhausted(k.ClearExhausted.GetRunId(), k.ClearExhausted.GetReason())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_ClearExhausted{ClearExhausted: &hubpb.ClearExhaustedResult{Cleared: true}}})
	case *hubpb.Request_DrainAdd:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		err := o.Actions.DrainAdd(k.DrainAdd.GetBeadId(), k.DrainAdd.GetReason())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_DrainAdd{DrainAdd: &hubpb.DrainAddResult{Admitted: true}}})
	case *hubpb.Request_KillPane:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		kp := k.KillPane
		err := o.Actions.KillPane(ctx, o.HC, kp.GetRunId(), kp.GetPaneId(), kp.GetReason())
		if err == nil {
			s.c.warn(fmt.Sprintf("hub killed the pane of run %s (reason %q)", kp.GetRunId(), kp.GetReason()))
		}
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_KillPane{KillPane: &hubpb.KillPaneResult{Killed: true}}})
	case *hubpb.Request_PaneDigest:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.PaneDigest(ctx, k.PaneDigest.GetRunIds())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_PaneDigest{PaneDigest: res}})
	case *hubpb.Request_PaneTail:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.PaneTail(ctx, k.PaneTail.GetRunId(), int(k.PaneTail.GetLines()))
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_PaneTail{PaneTail: res}})
	case *hubpb.Request_RunEvents:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.RunEvents(k.RunEvents.GetRunId(), int(k.RunEvents.GetLimit()))
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_RunEvents{RunEvents: res}})
	case *hubpb.Request_ResetBranch:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.ResetBranch(ctx, k.ResetBranch.GetBranch(), k.ResetBranch.GetBaseRef(), k.ResetBranch.GetReason())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_ResetBranch{ResetBranch: res}})
	case *hubpb.Request_BenchList:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.BenchList(ctx, int(k.BenchList.GetLimit()))
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_BenchList{BenchList: res}})
	case *hubpb.Request_BenchRun:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.BenchRun(ctx, k.BenchRun.GetId(), k.BenchRun.GetKind())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_BenchRun{BenchRun: res}})
	case *hubpb.Request_BenchCompare:
		if o.Actions == nil {
			return errorReply(errNoActions)
		}
		res, err := o.Actions.BenchCompare(ctx, k.BenchCompare.GetBaseId(), k.BenchCompare.GetHeadId(), k.BenchCompare.GetAllowVersionMismatch())
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_BenchCompare{BenchCompare: res}})
	case *hubpb.Request_TerminalList:
		list, err := s.terminalList(ctx)
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_TerminalList{TerminalList: list}})
	case *hubpb.Request_TerminalStart:
		t, err := s.terminalStart(ctx, k.TerminalStart)
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_TerminalStart{TerminalStart: t}})
	case *hubpb.Request_TerminalKill:
		err := s.terminalVerb(ctx, k.TerminalKill.GetMachine(), k.TerminalKill.GetTerminal(), (*hcrpc.Client).Kill)
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_TerminalKill{TerminalKill: &hubpb.TerminalKillResult{}}})
	case *hubpb.Request_TerminalRemove:
		err := s.terminalVerb(ctx, k.TerminalRemove.GetMachine(), k.TerminalRemove.GetTerminal(), (*hcrpc.Client).Remove)
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_TerminalRemove{TerminalRemove: &hubpb.TerminalRemoveResult{}}})
	case *hubpb.Request_TerminalAttach:
		err := s.terminalAttach(ctx, k.TerminalAttach)
		return result(err, &hubpb.Reply{Result: &hubpb.Reply_TerminalAttach{TerminalAttach: &hubpb.TerminalAttachResult{}}})
	}
	return errorReply(refuse(hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, "unsupported request"))
}

// hcErr maps an hcrpc error to a hub refusal.
func hcErr(err error) error {
	var he *hcrpc.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, hcrpc.ErrUnavailable):
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "%v", err)
	case errors.Is(err, hcrpc.ErrNotFound):
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "%v", err)
	case errors.As(err, &he) && he.Kind == "invalid_params":
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "%v", err)
	case errors.As(err, &he):
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "%v", err)
	case errors.Is(err, context.DeadlineExceeded):
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "hc did not answer in time")
	}
	return err
}

// hcAddress is the hc address of terminal on machine; LocalMachine is this
// core.
func hcAddress(machine, terminal string) (string, error) {
	if machine == "" || terminal == "" {
		return "", refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "machine and terminal are required")
	}
	if machine == webview.LocalMachine {
		return terminal, nil
	}
	return machine + "/" + terminal, nil
}

func (s *session) terminalList(ctx context.Context) (*hubpb.TerminalList, error) {
	hc := s.c.o.HC
	if hc == nil {
		return nil, errNoHC
	}
	list, err := hc.List(ctx)
	if err != nil {
		return nil, hcErr(err)
	}
	out := &hubpb.TerminalList{
		Machines:  []*hubpb.Machine{{Id: webview.LocalMachine, Name: s.c.o.Identity.GetHost(), Local: true, Reachable: true}},
		Terminals: make([]*hubpb.Terminal, 0, len(list.Terminals)),
	}
	for _, m := range list.Machines {
		out.Machines = append(out.Machines, &hubpb.Machine{Id: m.Name, Name: m.Name, Reachable: m.State == "connected"})
	}
	for _, t := range list.Terminals {
		out.Terminals = append(out.Terminals, terminal(t))
	}
	return out, nil
}

// terminal maps an hc terminal to the hub's.
func terminal(t hcrpc.Terminal) *hubpb.Terminal {
	machine, id := hcrpc.SplitAddress(t.Address)
	if machine == "" {
		machine = webview.LocalMachine
	}
	name := t.Title
	if t.Name != nil {
		name = *t.Name
	}
	return &hubpb.Terminal{
		Machine: machine, Id: id, Name: name, Labels: t.Labels,
		Fleet: t.Fleet(), Bead: t.Bead(), State: t.State, Cwd: t.Cwd,
	}
}

func (s *session) terminalStart(ctx context.Context, req *hubpb.TerminalStart) (*hubpb.Terminal, error) {
	hc := s.c.o.HC
	if hc == nil {
		return nil, errNoHC
	}
	if req.GetMachine() == "" {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "machine is required")
	}
	p := hcrpc.RunParams{Cwd: req.GetCwd(), Name: req.GetName()}
	if req.GetMachine() != webview.LocalMachine {
		p.On = req.GetMachine()
	}
	t, err := hc.Run(ctx, p)
	if err != nil {
		return nil, hcErr(err)
	}
	return terminal(t), nil
}

func (s *session) terminalVerb(ctx context.Context, machine, term string, verb func(*hcrpc.Client, context.Context, string) error) error {
	hc := s.c.o.HC
	if hc == nil {
		return errNoHC
	}
	addr, err := hcAddress(machine, term)
	if err != nil {
		return err
	}
	return hcErr(verb(hc, ctx, addr))
}

// terminalAttach attaches the hc terminal and relays it on req's stream id:
// output goes to the hub as TerminalData, and when hc ends the stream (other
// than by the hub's own close) a TerminalClosed follows.
func (s *session) terminalAttach(ctx context.Context, req *hubpb.TerminalAttach) error {
	hc := s.c.o.HC
	if hc == nil {
		return errNoHC
	}
	if req.GetStreamId() == "" || req.GetCols() == 0 || req.GetRows() == 0 {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "stream id, cols and rows are required")
	}
	addr, err := hcAddress(req.GetMachine(), req.GetTerminal())
	if err != nil {
		return err
	}
	a, err := hc.Attach(ctx, addr, dim(req.GetCols()), dim(req.GetRows()))
	if err != nil {
		return hcErr(err)
	}
	id := req.GetStreamId()
	s.mu.Lock()
	if old := s.attaches[id]; old != nil {
		_ = old.Close()
	}
	s.attaches[id] = a
	s.mu.Unlock()
	go s.pumpAttach(id, a)
	return nil
}

func (s *session) pumpAttach(id string, a *hcrpc.Attachment) {
	for chunk := range a.Output() {
		for len(chunk) > 0 {
			n := min(len(chunk), maxChunk)
			if s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalData{
				TerminalData: &hubpb.TerminalData{StreamId: id, Data: chunk[:n]},
			}}) != nil {
				_ = a.Close()
				return
			}
			chunk = chunk[n:]
		}
	}
	s.mu.Lock()
	if s.attaches[id] == a {
		delete(s.attaches, id)
	}
	s.mu.Unlock()
	if e := a.Exit(); e.Reason != "detached" {
		_ = s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalClosed{
			TerminalClosed: &hubpb.TerminalClosed{StreamId: id, Reason: e.Reason, ExitCode: e.Code},
		}})
	}
}

// relevantEvents are the hc event types that change the terminal list.
var relevantEvents = map[string]bool{
	"created": true, "lost": true, "restarted": true, "finished": true, "removed": true, "labels": true, "missed": true,
}

// watchTerminals announces TerminalsChanged once when the stream starts and
// then, coalesced to at most once a second, whenever hc's terminal set
// changes. A lost subscription is retried.
func (s *session) watchTerminals(ctx context.Context) {
	hc := s.c.o.HC
	if hc == nil {
		return
	}
	changed := func() bool {
		return s.send(&hubpb.ConnectRequest{Body: &hubpb.ConnectRequest_TerminalsChanged{TerminalsChanged: &hubpb.TerminalsChanged{}}}) == nil
	}
	if !changed() {
		return
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		events, err := hc.Subscribe(ctx)
		if err != nil {
			sleep(ctx, 30*time.Second)
			continue
		}
		pending := false
	stream:
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					break stream
				}
				pending = pending || relevantEvents[ev.Type]
			case <-tick.C:
				if pending {
					if !changed() {
						return
					}
					pending = false
				}
			}
		}
		// The subscription dropped (hc restarted?): what changed meanwhile is
		// unknown, so announce once and resubscribe.
		sleep(ctx, 5*time.Second)
		if ctx.Err() == nil && !changed() {
			return
		}
	}
}
