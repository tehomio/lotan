package hubserver

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/tehomio/lotan/internal/hubpb"
)

// Relay errors.
var (
	// ErrClientOffline: the client is stale or has no open Connect stream.
	ErrClientOffline = errors.New("client offline")
	// ErrClientTimeout: the client did not reply in time.
	ErrClientTimeout = errors.New("client did not reply in time")
)

// Terminal stream close reasons the hub itself produces.
const (
	ReasonClientDisconnected = "client disconnected"
	ReasonBrowserTooSlow     = "browser too slow"
	ReasonBrowserClosed      = "browser closed"
)

// maxTerminalChunk is the largest TerminalData payload sent to a client.
const maxTerminalChunk = 32 * 1024

// terminalBuffer is the number of output chunks buffered per terminal stream.
const terminalBuffer = 256

// ReplyErr is a client Reply carrying a ReplyError.
type ReplyErr struct {
	Code    hubpb.ErrorCode
	Message string
}

func (e *ReplyErr) Error() string { return e.Message }

// conn is one open Connect stream of a client.
type conn struct {
	clientID, sessionID string
	out                 chan *hubpb.ConnectResponse
	gone                chan struct{}
	goneOnce            sync.Once

	mu      sync.Mutex
	pending map[string]chan *hubpb.Reply
	streams map[string]*TerminalStream
}

func newConn(clientID, sessionID string) *conn {
	return &conn{
		clientID:  clientID,
		sessionID: sessionID,
		out:       make(chan *hubpb.ConnectResponse, sendBuffer),
		gone:      make(chan struct{}),
		pending:   map[string]chan *hubpb.Reply{},
		streams:   map[string]*TerminalStream{},
	}
}

// send queues msg for the client, waiting for buffer room until ctx ends or
// the stream goes away.
func (c *conn) send(ctx context.Context, msg *hubpb.ConnectResponse) error {
	select {
	case c.out <- msg:
		return nil
	case <-c.gone:
		return fmt.Errorf("%w: Connect stream ended", ErrClientOffline)
	case <-ctx.Done():
		return ctxErr(ctx)
	}
}

// trySend queues msg without waiting; it is dropped when the buffer is full.
func (c *conn) trySend(msg *hubpb.ConnectResponse) {
	select {
	case c.out <- msg:
	default:
	}
}

// shutdown ends the connection: pending calls see the stream gone and every
// open terminal stream ends with ReasonClientDisconnected.
func (c *conn) shutdown() {
	c.goneOnce.Do(func() { close(c.gone) })
	c.mu.Lock()
	streams := make([]*TerminalStream, 0, len(c.streams))
	for _, t := range c.streams {
		streams = append(streams, t)
	}
	c.mu.Unlock()
	for _, t := range streams {
		t.end(&hubpb.TerminalClosed{StreamId: t.id, Reason: ReasonClientDisconnected}, false)
	}
}

func (c *conn) deliverReply(r *hubpb.Reply) {
	c.mu.Lock()
	ch := c.pending[r.GetRequestId()]
	delete(c.pending, r.GetRequestId())
	c.mu.Unlock()
	if ch != nil {
		ch <- r // buffered 1, one delivery per id
	}
}

func (c *conn) stream(id string) *TerminalStream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streams[id]
}

func ctxErr(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrClientTimeout
	}
	return ctx.Err()
}

// Call sends req to the client and waits for its Reply. It assigns a fresh
// request id. A ReplyError result is returned as *ReplyErr; a ctx deadline is
// ErrClientTimeout. The caller bounds ctx.
func (s *Service) Call(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error) {
	c, err := s.live(clientID)
	if err != nil {
		return nil, err
	}
	return c.call(ctx, req)
}

func (c *conn) call(ctx context.Context, req *hubpb.Request) (*hubpb.Reply, error) {
	id := randomHex(8)
	req.RequestId = id
	ch := make(chan *hubpb.Reply, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(ctx, &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_Request{Request: req}}); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if e := r.GetError(); e != nil {
			return nil, &ReplyErr{Code: e.GetCode(), Message: e.GetMessage()}
		}
		return r, nil
	case <-c.gone:
		return nil, fmt.Errorf("%w: Connect stream ended", ErrClientOffline)
	case <-ctx.Done():
		return nil, ctxErr(ctx)
	}
}

// TerminalStream is one attached terminal relayed over a client's Connect
// stream.
type TerminalStream struct {
	id     string
	c      *conn
	recv   chan []byte
	closed chan *hubpb.TerminalClosed
	ended  chan struct{}

	mu   sync.Mutex
	done bool
}

// OpenTerminal asks the client to attach a terminal and returns its stream.
// The stream id is assigned here (into a) and registered before the request
// is sent, so output that follows the reply immediately is kept.
func (s *Service) OpenTerminal(ctx context.Context, clientID string, a *hubpb.TerminalAttach) (*TerminalStream, error) {
	c, err := s.live(clientID)
	if err != nil {
		return nil, err
	}
	a.StreamId = randomHex(8)
	t := &TerminalStream{
		id:     a.GetStreamId(),
		c:      c,
		recv:   make(chan []byte, terminalBuffer),
		closed: make(chan *hubpb.TerminalClosed, 1),
		ended:  make(chan struct{}),
	}
	c.mu.Lock()
	c.streams[t.id] = t
	c.mu.Unlock()
	reply, err := c.call(ctx, &hubpb.Request{Kind: &hubpb.Request_TerminalAttach{TerminalAttach: a}})
	if err == nil && reply.GetTerminalAttach() == nil {
		err = errUnexpectedReply
	}
	if err != nil {
		t.unregister()
		return nil, err
	}
	return t, nil
}

// ID is the hub-chosen stream id.
func (t *TerminalStream) ID() string { return t.id }

// Recv yields terminal output chunks.
func (t *TerminalStream) Recv() <-chan []byte { return t.recv }

// Closed yields the TerminalClosed that ended the stream, exactly once.
func (t *TerminalStream) Closed() <-chan *hubpb.TerminalClosed { return t.closed }

// Send forwards input bytes to the terminal in chunks of at most 32 KiB.
func (t *TerminalStream) Send(p []byte) error {
	for len(p) > 0 {
		n := min(len(p), maxTerminalChunk)
		chunk := append([]byte(nil), p[:n]...)
		p = p[n:]
		if err := t.sendMsg(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_TerminalData{
			TerminalData: &hubpb.TerminalData{StreamId: t.id, Data: chunk},
		}}); err != nil {
			return err
		}
	}
	return nil
}

// Resize forwards a new terminal size.
func (t *TerminalStream) Resize(cols, rows uint32) error {
	return t.sendMsg(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_TerminalResize{
		TerminalResize: &hubpb.TerminalResize{StreamId: t.id, Cols: cols, Rows: rows},
	}})
}

func (t *TerminalStream) sendMsg(msg *hubpb.ConnectResponse) error {
	select {
	case <-t.ended:
		return errStreamClosed
	default:
	}
	select {
	case t.c.out <- msg:
		return nil
	case <-t.c.gone:
		return fmt.Errorf("%w: Connect stream ended", ErrClientOffline)
	case <-t.ended:
		return errStreamClosed
	}
}

// Close ends the stream from the hub side and tells the client why.
func (t *TerminalStream) Close(reason string) {
	t.end(&hubpb.TerminalClosed{StreamId: t.id, Reason: reason}, true)
}

// push delivers client output; a full buffer ends the stream rather than
// blocking the Connect stream.
func (t *TerminalStream) push(data []byte) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	select {
	case t.recv <- data:
		t.mu.Unlock()
		return
	default:
	}
	t.mu.Unlock()
	t.Close(ReasonBrowserTooSlow)
}

func (t *TerminalStream) end(tc *hubpb.TerminalClosed, notifyClient bool) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	t.done = true
	t.mu.Unlock()
	close(t.ended)
	t.unregister()
	t.closed <- tc
	if notifyClient {
		t.c.trySend(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_TerminalClosed{TerminalClosed: tc}})
	}
}

func (t *TerminalStream) unregister() {
	t.c.mu.Lock()
	if t.c.streams[t.id] == t {
		delete(t.c.streams, t.id)
	}
	t.c.mu.Unlock()
}

// errUnexpectedReply: the client's reply kind does not match the request.
var errUnexpectedReply = errors.New("unexpected reply")

var errStreamClosed = errors.New("terminal stream closed")
