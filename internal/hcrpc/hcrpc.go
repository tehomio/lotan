// Package hcrpc is a small JSON-RPC 2.0 client for the local herdr-core (hc)
// daemon's unix socket: the calls the hub relay needs (terminal.list,
// terminal.run, terminal.kill, terminal.rm), an events.subscribe stream and
// a raw terminal.attach stream. It uses only the standard library.
//
// # Wire shape (recorded against hc 0.1.23, protocol generation 1)
//
// Plain mode is one JSON-RPC message per line. A connection that sends
// `hello` with framed:true switches, after hello's reply line, to frames of a
// 9-byte little-endian header — channel uint32, kind uint8, length uint32 —
// and the payload. Channel 0 carries JSON-RPC messages (kind 0); a
// terminal.attach reply names the channel its terminal stream uses. On that
// channel kind 0 is DATA (raw bytes either way), kind 1 CREDIT (uint32 bytes
// the reader consumed, sent back as flow control), kind 2 CLOSE (from hc a
// JSON {exit_code, reason, ...} body when the terminal ended; from the client
// an empty body to detach) and kind 3 RESIZE (uint16 cols, uint16 rows). Other
// kinds are ignored.
//
// events.subscribe is used in plain mode, where the connection afterwards
// carries only `event` notifications.
//
// Each Call dials its own connection, so a Client is safe for concurrent
// use. A missing or refusing socket is ErrUnavailable; an hc error is *Error,
// and errors.Is(err, ErrNotFound) holds for its not_found and machine_unknown
// kinds.
package hcrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Environment variables the socket path is derived from.
const (
	EnvSocket     = "HC_TERMINAL_SOCKET"
	EnvSession    = "HC_SESSION"
	envRuntimeDir = "XDG_RUNTIME_DIR"
)

// Label keys the scheduler writes on worker terminals: the lotan.* names, or
// the legacy shachar.* ones on a fleet whose home terminal still carries
// shachar.fleet. Readers accept both (Terminal.Fleet, Terminal.Bead).
const (
	LotanLabelFleet = "lotan.fleet"
	LotanLabelBead  = "lotan.bead"
	LabelFleet      = "shachar.fleet"
	LabelBead       = "shachar.bead"
)

// Sentinel errors.
var (
	// ErrUnavailable: the hc socket is missing or refuses connections.
	ErrUnavailable = errors.New("hc core unavailable")
	// ErrNotFound: hc reports no such terminal or machine.
	ErrNotFound = errors.New("not found")
)

// Error is a JSON-RPC error hc returned.
type Error struct {
	Code    int
	Kind    string
	Message string
}

func (e *Error) Error() string {
	if e.Kind != "" {
		return fmt.Sprintf("hc: %s (%s)", e.Message, e.Kind)
	}
	return "hc: " + e.Message
}

// Is maps hc's not_found and machine_unknown kinds to ErrNotFound.
func (e *Error) Is(target error) bool {
	return target == ErrNotFound && (e.Kind == "not_found" || e.Kind == "machine_unknown")
}

// SocketPath resolves the hc socket from env: HC_TERMINAL_SOCKET when set,
// else $XDG_RUNTIME_DIR/herdr-core/<HC_SESSION or default>.sock, else
// /run/user/<uid>/herdr-core/<session>.sock. A nil env reads the process
// environment.
func SocketPath(env func(string) string) string {
	if env == nil {
		env = os.Getenv
	}
	if s := env(EnvSocket); s != "" {
		return s
	}
	session := env(EnvSession)
	if session == "" {
		session = "default"
	}
	dir := env(envRuntimeDir)
	if dir == "" {
		dir = filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	}
	return filepath.Join(dir, "herdr-core", session+".sock")
}

// Client talks to one hc socket.
type Client struct {
	path string
	ids  atomic.Int64
}

// New returns a Client for the socket at path. It dials nothing.
func New(path string) *Client { return &Client{path: path} }

// Path is the socket path.
func (c *Client) Path() string { return c.path }

// dial connects to the socket; any failure is ErrUnavailable.
func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return conn, nil
}

type request struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type response struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Kind string `json:"kind"`
		} `json:"data"`
	} `json:"error"`
}

func (r *response) err() error {
	if r.Error == nil {
		return nil
	}
	return &Error{Code: r.Error.Code, Kind: r.Error.Data.Kind, Message: r.Error.Message}
}

func (c *Client) marshal(method string, params any) (int64, []byte, error) {
	id := c.ids.Add(1)
	if params == nil {
		params = struct{}{}
	}
	b, err := json.Marshal(request{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	return id, b, err
}

// readReply reads lines until the response with id, skipping notifications.
func readReply(r *bufio.Reader, id int64) (*response, error) {
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		var resp response
		if err := json.Unmarshal(line, &resp); err != nil {
			return nil, fmt.Errorf("hc: unreadable reply: %w", err)
		}
		if resp.ID != nil && *resp.ID == id {
			return &resp, resp.err()
		}
	}
}

// Call sends one request on a fresh plain connection and decodes the result
// into out (nil discards it).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	id, b, err := c.marshal(method, params)
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	resp, err := readReply(bufio.NewReader(conn), id)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(resp.Result, out)
}

// Terminal is the part of an hc terminal object the relay reads.
type Terminal struct {
	// Address is "t7" on this core, "machine/t7" on an added machine.
	Address  string            `json:"address"`
	Name     *string           `json:"name"`
	Labels   map[string]string `json:"labels"`
	State    string            `json:"state"`
	Cwd      string            `json:"cwd"`
	Title    string            `json:"title"`
	ExitCode *int32            `json:"exit_code"`
}

// Fleet is the terminal's lotan.fleet label, else its legacy shachar.fleet.
func (t Terminal) Fleet() string { return labelOf(t.Labels, LotanLabelFleet, LabelFleet) }

// Bead is the terminal's lotan.bead label, else its legacy shachar.bead.
func (t Terminal) Bead() string { return labelOf(t.Labels, LotanLabelBead, LabelBead) }

func labelOf(labels map[string]string, canonical, legacy string) string {
	if v, ok := labels[canonical]; ok {
		return v
	}
	return labels[legacy]
}

// Machine is one machine this core added.
type Machine struct {
	Name  string `json:"name"`
	ID    string `json:"id"`
	Host  string `json:"host"`
	State string `json:"state"`
}

// ListResult is terminal.list's reply.
type ListResult struct {
	Terminals []Terminal `json:"terminals"`
	Machines  []Machine  `json:"machines"`
}

// List returns every terminal, finished ones included, and the added
// machines.
func (c *Client) List(ctx context.Context) (ListResult, error) {
	var out ListResult
	err := c.Call(ctx, "terminal.list", map[string]any{"all": true}, &out)
	return out, err
}

// RunParams starts a shell terminal.
type RunParams struct {
	// On names an added machine; empty is this core.
	On     string
	Cwd    string
	Name   string
	Labels map[string]string
}

// Run starts that machine's shell in a new detached terminal.
func (c *Client) Run(ctx context.Context, p RunParams) (Terminal, error) {
	params := map[string]any{"no_parent": true, "no_notify": true}
	if p.On != "" {
		params["on"] = p.On
	}
	if p.Cwd != "" {
		params["cwd"] = p.Cwd
	}
	if p.Name != "" {
		params["name"] = p.Name
	}
	if len(p.Labels) > 0 {
		params["labels"] = p.Labels
	}
	var out Terminal
	err := c.Call(ctx, "terminal.run", params, &out)
	return out, err
}

// Kill ends a terminal's program.
func (c *Client) Kill(ctx context.Context, terminal string) error {
	return c.Call(ctx, "terminal.kill", map[string]any{"terminal": terminal}, nil)
}

// Remove removes a finished terminal.
func (c *Client) Remove(ctx context.Context, terminal string) error {
	return c.Call(ctx, "terminal.rm", map[string]any{"terminal": terminal}, nil)
}

// Event is one events.subscribe notification.
type Event struct {
	Type     string `json:"type"`
	Terminal string `json:"terminal"`
	Seq      uint64 `json:"seq"`
}

// Subscribe opens an events.subscribe stream for every terminal. The channel
// yields each event notification (a `missed` resync arrives as Type "missed")
// and is closed when ctx ends or the connection drops.
func (c *Client) Subscribe(ctx context.Context) (<-chan Event, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	id, b, err := c.marshal("events.subscribe", nil)
	if err == nil {
		_, err = conn.Write(append(b, '\n'))
	}
	r := bufio.NewReader(conn)
	if err == nil {
		_, err = readReply(r, id)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	out := make(chan Event, 64)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	go func() {
		defer close(out)
		defer stop()
		defer func() { _ = conn.Close() }()
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg response
			if json.Unmarshal(line, &msg) != nil {
				continue
			}
			var ev Event
			switch msg.Method {
			case "event":
				if json.Unmarshal(msg.Params, &ev) != nil {
					continue
				}
			case "missed":
				ev.Type = "missed"
			default:
				continue
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// SplitAddress splits an hc address into machine ("" for this core) and the
// terminal on it.
func SplitAddress(address string) (machine, terminal string) {
	if m, t, ok := strings.Cut(address, "/"); ok {
		return m, t
	}
	return "", address
}
