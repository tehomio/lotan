package hcrpc

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// FakeHC is an in-process hc core on a unix socket for tests: it keeps a
// terminal table, answers terminal.list/run/kill/rm, streams events to
// subscribers and serves framed attaches whose terminals echo their input.
type FakeHC struct {
	Path string

	ln net.Listener

	mu        sync.Mutex
	next      int
	terminals map[string]*Terminal
	machines  []Machine
	subs      []chan Event
	attached  map[string]*fakeAttach
	resizes   []string
	calls     []string
}

type fakeAttach struct {
	conn    net.Conn
	channel uint32
	writeMu *sync.Mutex
}

// NewFakeHC listens on a socket in dir.
func NewFakeHC(dir string) (*FakeHC, error) {
	path := filepath.Join(dir, "hc.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	f := &FakeHC{Path: path, ln: ln, terminals: map[string]*Terminal{}, attached: map[string]*fakeAttach{}}
	go f.serve()
	return f, nil
}

// Close stops listening and removes the socket.
func (f *FakeHC) Close() {
	_ = f.ln.Close()
	_ = os.Remove(f.Path)
}

// AddMachine lists an added machine.
func (f *FakeHC) AddMachine(m Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines = append(f.machines, m)
}

// AddTerminal adds a live terminal (Address set by the caller) and notifies
// subscribers with a created event.
func (f *FakeHC) AddTerminal(t Terminal) {
	f.mu.Lock()
	if t.State == "" {
		t.State = "live"
	}
	f.terminals[t.Address] = &t
	f.mu.Unlock()
	f.publish(Event{Type: "created", Terminal: t.Address})
}

// Exit ends a terminal with code: its attach streams get CLOSE and
// subscribers a finished event.
func (f *FakeHC) Exit(address string, code int32) {
	f.mu.Lock()
	if t := f.terminals[address]; t != nil {
		t.State = "finished"
		t.ExitCode = &code
	}
	a := f.attached[address]
	delete(f.attached, address)
	f.mu.Unlock()
	if a != nil {
		body, _ := json.Marshal(map[string]any{"exit_code": code, "reason": "exited"})
		a.writeMu.Lock()
		_ = writeFrame(a.conn, a.channel, kindClose, body)
		a.writeMu.Unlock()
		_ = a.conn.Close()
	}
	f.publish(Event{Type: "finished", Terminal: address})
}

// Output writes p as terminal output to address's attach stream.
func (f *FakeHC) Output(address string, p []byte) {
	f.mu.Lock()
	a := f.attached[address]
	f.mu.Unlock()
	if a != nil {
		a.writeMu.Lock()
		_ = writeFrame(a.conn, a.channel, kindData, p)
		a.writeMu.Unlock()
	}
}

// Attached reports whether address has an open attach stream.
func (f *FakeHC) Attached(address string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attached[address] != nil
}

// Terminal returns a copy of the terminal at address.
func (f *FakeHC) Terminal(address string) (Terminal, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.terminals[address]
	if t == nil {
		return Terminal{}, false
	}
	return *t, true
}

// Resizes lists "address cols x rows" per RESIZE frame received.
func (f *FakeHC) Resizes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resizes...)
}

// Calls lists the methods called, in order.
func (f *FakeHC) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *FakeHC) publish(ev Event) {
	f.mu.Lock()
	subs := append([]chan Event(nil), f.subs...)
	f.mu.Unlock()
	for _, s := range subs {
		select {
		case s <- ev:
		default:
		}
	}
}

func (f *FakeHC) serve() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

type fakeReq struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func fakeErr(kind, msg string) map[string]any {
	return map[string]any{"code": -32000, "message": msg, "data": map[string]any{"kind": kind}}
}

func (f *FakeHC) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var req fakeReq
		if json.Unmarshal(line, &req) != nil {
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, req.Method)
		f.mu.Unlock()
		switch req.Method {
		case "hello":
			f.reply(conn, req.ID, map[string]any{"framed": true, "generation": 1}, nil)
			f.framed(conn, r)
			return
		case "events.subscribe":
			f.subscribe(conn, req.ID)
			return
		default:
			res, e := f.call(req)
			f.reply(conn, req.ID, res, e)
		}
	}
}

func (f *FakeHC) reply(conn net.Conn, id int64, result any, e map[string]any) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	b, _ := json.Marshal(msg)
	_, _ = conn.Write(append(b, '\n'))
}

func (f *FakeHC) call(req fakeReq) (any, map[string]any) {
	var p struct {
		Terminal string            `json:"terminal"`
		On       string            `json:"on"`
		Cwd      string            `json:"cwd"`
		Name     string            `json:"name"`
		Labels   map[string]string `json:"labels"`
	}
	_ = json.Unmarshal(req.Params, &p)
	f.mu.Lock()
	switch req.Method {
	case "terminal.list":
		out := ListResult{Terminals: []Terminal{}, Machines: append([]Machine{}, f.machines...)}
		keys := make([]string, 0, len(f.terminals))
		for k := range f.terminals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out.Terminals = append(out.Terminals, *f.terminals[k])
		}
		f.mu.Unlock()
		return out, nil
	case "terminal.run":
		if p.On != "" && !f.hasMachine(p.On) {
			f.mu.Unlock()
			return nil, fakeErr("machine_unknown", "no machine "+p.On)
		}
		f.next++
		addr := fmt.Sprintf("t%d", f.next)
		if p.On != "" {
			addr = p.On + "/" + addr
		}
		t := Terminal{Address: addr, Labels: p.Labels, State: "live", Cwd: p.Cwd}
		if p.Name != "" {
			name := p.Name
			t.Name = &name
		}
		f.terminals[addr] = &t
		f.mu.Unlock()
		f.publish(Event{Type: "created", Terminal: addr})
		return t, nil
	case "terminal.kill":
		t := f.terminals[p.Terminal]
		f.mu.Unlock()
		if t == nil {
			return nil, fakeErr("not_found", "no terminal "+p.Terminal)
		}
		f.Exit(p.Terminal, 129)
		return *t, nil
	case "terminal.rm":
		t := f.terminals[p.Terminal]
		switch {
		case t == nil:
			f.mu.Unlock()
			return nil, fakeErr("not_found", "no terminal "+p.Terminal)
		case t.State == "live":
			f.mu.Unlock()
			return nil, fakeErr("live", "it is still running")
		}
		delete(f.terminals, p.Terminal)
		f.mu.Unlock()
		f.publish(Event{Type: "removed", Terminal: p.Terminal})
		return map[string]any{"removed": p.Terminal}, nil
	}
	f.mu.Unlock()
	return nil, map[string]any{"code": -32601, "message": "method not found"}
}

func (f *FakeHC) hasMachine(name string) bool {
	for _, m := range f.machines {
		if m.Name == name {
			return true
		}
	}
	return false
}

func (f *FakeHC) subscribe(conn net.Conn, id int64) {
	ch := make(chan Event, 64)
	f.mu.Lock()
	f.subs = append(f.subs, ch)
	f.mu.Unlock()
	f.reply(conn, id, map[string]any{"seq": 0, "terminals": []Terminal{}}, nil)
	defer func() {
		f.mu.Lock()
		for i, s := range f.subs {
			if s == ch {
				f.subs = append(f.subs[:i], f.subs[i+1:]...)
				break
			}
		}
		f.mu.Unlock()
	}()
	for ev := range ch {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "event", "params": ev})
		if _, err := conn.Write(append(b, '\n')); err != nil {
			return
		}
	}
}

// framed serves a framed connection: one terminal.attach per connection,
// echoing DATA back as output.
func (f *FakeHC) framed(conn net.Conn, r *bufio.Reader) {
	var mu sync.Mutex
	var address string
	const channel = 1
	defer func() {
		f.mu.Lock()
		if a := f.attached[address]; a != nil && a.conn == conn {
			delete(f.attached, address)
		}
		f.mu.Unlock()
	}()
	for {
		ch, kind, payload, err := readFrame(r)
		if err != nil {
			return
		}
		if ch == 0 {
			var req fakeReq
			if json.Unmarshal(payload, &req) != nil || req.Method != "terminal.attach" {
				continue
			}
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(req.Params, &p)
			f.mu.Lock()
			t := f.terminals[p.Terminal]
			var e map[string]any
			switch {
			case t == nil:
				e = fakeErr("not_found", "no terminal "+p.Terminal)
			case t.State != "live":
				e = fakeErr("finished", "it has finished")
			default:
				address = p.Terminal
				f.attached[address] = &fakeAttach{conn: conn, channel: channel, writeMu: &mu}
			}
			f.mu.Unlock()
			msg := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if e != nil {
				msg["error"] = e
			} else {
				msg["result"] = map[string]any{"channel": channel, "terminal": t}
			}
			b, _ := json.Marshal(msg)
			mu.Lock()
			_ = writeFrame(conn, 0, kindData, b)
			mu.Unlock()
			continue
		}
		switch kind {
		case kindData:
			mu.Lock()
			_ = writeFrame(conn, channel, kindData, payload)
			mu.Unlock()
		case kindResize:
			if len(payload) == 4 {
				f.mu.Lock()
				f.resizes = append(f.resizes, fmt.Sprintf("%s %dx%d", address,
					binary.LittleEndian.Uint16(payload[0:2]), binary.LittleEndian.Uint16(payload[2:4])))
				f.mu.Unlock()
			}
		case kindClose:
			return
		}
	}
}
