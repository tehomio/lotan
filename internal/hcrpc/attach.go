package hcrpc

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
)

// Frame kinds on a terminal channel (see the package doc).
const (
	kindData   = 0
	kindCredit = 1
	kindClose  = 2
	kindResize = 3
)

const (
	frameHeader = 9
	// maxFrame bounds a frame payload this client accepts.
	maxFrame = 16 << 20
	// outputBuffer is the number of output chunks buffered per attachment.
	outputBuffer = 64
)

// Exit is how an attached terminal's stream ended.
type Exit struct {
	// Reason is hc's reason ("exited", "killed", ...), or "detached" when the
	// client closed the stream, or "connection lost".
	Reason string
	// Code is the program's exit code; 0 when none was reported.
	Code int32
}

// Attachment is one raw terminal stream.
type Attachment struct {
	conn    net.Conn
	channel uint32
	out     chan []byte
	done    chan struct{}

	writeMu sync.Mutex

	// detaching is set by Close before it signals hc, so the stream end it
	// provokes (hc's reply or the connection dropping) reports "detached".
	detaching atomic.Bool
	exitOnce  sync.Once
	exit      Exit
}

// Attach opens a framed connection and attaches to terminal at cols x rows.
// Output arrives on Output; Done closes when the stream ends, after which Exit
// reports why.
func (c *Client) Attach(ctx context.Context, terminal string, cols, rows uint16) (*Attachment, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	a, err := c.attach(conn, terminal, cols, rows)
	if !stop() {
		err = errors.Join(err, ctx.Err())
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return a, nil
}

func (c *Client) attach(conn net.Conn, terminal string, cols, rows uint16) (*Attachment, error) {
	r := bufio.NewReader(conn)
	id, b, err := c.marshal("hello", map[string]any{"framed": true, "generation": 1})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if _, err := readReply(r, id); err != nil {
		return nil, err
	}
	id, b, err = c.marshal("terminal.attach", map[string]any{"terminal": terminal, "cols": cols, "rows": rows})
	if err != nil {
		return nil, err
	}
	if err := writeFrame(conn, 0, kindData, b); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	a := &Attachment{conn: conn, out: make(chan []byte, outputBuffer), done: make(chan struct{})}
	// Read frames until the reply; stream bytes that precede it are kept.
	var early [][]byte
	for {
		ch, kind, payload, err := readFrame(r)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		if ch != 0 {
			if kind == kindData {
				early = append(early, payload)
			}
			continue
		}
		var resp response
		if json.Unmarshal(payload, &resp) != nil || resp.ID == nil || *resp.ID != id {
			continue
		}
		if err := resp.err(); err != nil {
			return nil, err
		}
		var res struct {
			Channel uint32 `json:"channel"`
		}
		if err := json.Unmarshal(resp.Result, &res); err != nil {
			return nil, fmt.Errorf("hc: unreadable attach reply: %w", err)
		}
		a.channel = res.Channel
		break
	}
	go a.readLoop(r, early)
	return a, nil
}

func writeFrame(w io.Writer, channel uint32, kind byte, payload []byte) error {
	buf := make([]byte, frameHeader+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], channel)
	buf[4] = kind
	binary.LittleEndian.PutUint32(buf[5:9], uint32(len(payload))) //nolint:gosec // callers bound payloads far below 4 GiB
	copy(buf[frameHeader:], payload)
	_, err := w.Write(buf)
	return err
}

func readFrame(r io.Reader) (channel uint32, kind byte, payload []byte, err error) {
	var h [frameHeader]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[5:9])
	if n > maxFrame {
		return 0, 0, nil, fmt.Errorf("frame of %d bytes is too large", n)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return binary.LittleEndian.Uint32(h[0:4]), h[4], payload, nil
}

func (a *Attachment) readLoop(r *bufio.Reader, early [][]byte) {
	defer close(a.out)
	defer a.finish(Exit{Reason: "connection lost"})
	for _, p := range early {
		if !a.deliver(p) {
			return
		}
	}
	for {
		ch, kind, payload, err := readFrame(r)
		if err != nil {
			return
		}
		if ch != a.channel {
			continue
		}
		switch kind {
		case kindData:
			if !a.deliver(payload) {
				return
			}
		case kindClose:
			var body struct {
				ExitCode *int32 `json:"exit_code"`
				Reason   string `json:"reason"`
			}
			_ = json.Unmarshal(payload, &body)
			e := Exit{Reason: body.Reason}
			if e.Reason == "" {
				e.Reason = "closed"
			}
			if body.ExitCode != nil {
				e.Code = *body.ExitCode
			}
			a.finish(e)
			return
		}
	}
}

// deliver hands p to the reader and returns its size to hc as credit.
func (a *Attachment) deliver(p []byte) bool {
	if len(p) == 0 {
		return true
	}
	select {
	case a.out <- p:
	case <-a.done:
		return false
	}
	var credit [4]byte
	binary.LittleEndian.PutUint32(credit[:], uint32(len(p))) //nolint:gosec // frames are bounded by maxFrame
	_ = a.send(kindCredit, credit[:])
	return true
}

func (a *Attachment) finish(e Exit) {
	a.exitOnce.Do(func() {
		if a.detaching.Load() {
			e = Exit{Reason: "detached"}
		}
		a.exit = e
		close(a.done)
		_ = a.conn.Close()
	})
}

func (a *Attachment) send(kind byte, payload []byte) error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	return writeFrame(a.conn, a.channel, kind, payload)
}

// Output yields the terminal's output chunks; it closes when the stream ends.
func (a *Attachment) Output() <-chan []byte { return a.out }

// Done closes when the stream has ended.
func (a *Attachment) Done() <-chan struct{} { return a.done }

// Exit reports how the stream ended; valid once Done is closed.
func (a *Attachment) Exit() Exit {
	<-a.done
	return a.exit
}

// Write sends input bytes to the terminal.
func (a *Attachment) Write(p []byte) (int, error) {
	for off := 0; off < len(p); {
		n := min(len(p)-off, 32*1024)
		if err := a.send(kindData, p[off:off+n]); err != nil {
			return off, err
		}
		off += n
	}
	return len(p), nil
}

// Resize sets the terminal's size.
func (a *Attachment) Resize(cols, rows uint16) error {
	var b [4]byte
	binary.LittleEndian.PutUint16(b[0:2], cols)
	binary.LittleEndian.PutUint16(b[2:4], rows)
	return a.send(kindResize, b[:])
}

// Close detaches (the terminal keeps running) and ends the stream.
func (a *Attachment) Close() error {
	a.detaching.Store(true)
	_ = a.send(kindClose, nil)
	a.finish(Exit{Reason: "detached"})
	return nil
}
