package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
)

const (
	supervisorAttachVerb = "attach"
	// attachDrainWait bounds how long a finished input stream waits for the
	// supervisor to acknowledge the commands it sent.
	attachDrainWait   = 3 * time.Second
	attachDialTimeout = 3 * time.Second
	attachMeterWidth  = 20
)

// supervisorAttachInput is the operator's keyboard; nil means os.Stdin. A
// package var so tests can script the session.
var supervisorAttachInput io.Reader

// runSupervisorAttach implements `supervisor attach [--id ID]`: when a
// `lotan supervisor run` attach socket is listening it opens the terminal UI
// on that socket (context meter, skills and plugins, in-flight subagents,
// pending approvals and live chat/wake stream); otherwise it falls back to
// focusing a live interactive multiplexer supervisor pane (`supervisor start`).
func runSupervisorAttach(argv []string, opts options, stdout, stderr io.Writer) int {
	var id string
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorAttachVerb)
	fset.StringVar(&id, "id", "", "supervisor id to attach to (default: the host name)")
	if code, ok := parseNoPositional(fset, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	fail := func(format string, args ...any) int {
		_, _ = fmt.Fprintf(stderr, "%s: supervisor attach: %s\n", config.Program, fmt.Sprintf(format, args...))
		return exitError
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fail("%v", err)
	}
	socketID := id
	if socketID == "" {
		socketID = defaultSupervisorID()
	}
	conn, err := dialSupervisor(config.SupervisorAttachSocketPath(home, socketID), home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || isRefused(err) {
			if handled, code := tryAttachSupervisorPane(opts, id, stdout, stderr); handled {
				return code
			}
			return fail("no running supervisor %q (is `%s supervisor run --id %s` or `%s supervisor start` running?): %v",
				socketID, config.Program, socketID, config.Program, err)
		}
		return fail("%v", err)
	}
	defer func() { _ = conn.Close() }()

	in := supervisorAttachInput
	if in == nil {
		in = os.Stdin
	}
	ctx, stop := supervisorSignalContext()
	defer stop()

	s := &attachSession{
		id:    socketID,
		conn:  conn,
		enc:   json.NewEncoder(conn),
		out:   stdout,
		color: stdoutIsColor(stdout),
		acks:  map[string]bool{},
	}
	readDone := make(chan error, 1)
	go func() { readDone <- s.readLoop() }()
	inputDone := make(chan struct{})
	go func() { s.inputLoop(in); close(inputDone) }()

	select {
	case <-ctx.Done():
		return exitOK
	case err := <-readDone:
		if ctx.Err() != nil {
			return exitOK
		}
		if err == nil || errors.Is(err, io.EOF) {
			err = errors.New("the supervisor closed the connection")
		}
		return fail("disconnected: %v", err)
	case <-inputDone:
		s.drain(ctx, attachDrainWait)
		return exitOK
	}
}

func isRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED)
}

// dialSupervisor connects to the attach socket at path, first checking that it
// lives in the private supervisor directory (0700, ours, reached without a
// symlink) so a planted socket cannot capture the operator's messages.
func dialSupervisor(path, home string) (net.Conn, error) {
	if filepath.Dir(path) != config.SupervisorDir(home) {
		return nil, fmt.Errorf("socket %s is outside the supervisor directory", path)
	}
	dir, err := fspath.OpenPrivateDir(filepath.Dir(path), false)
	if err != nil {
		return nil, err
	}
	_ = dir.Close()
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSocket == 0 {
		return nil, fmt.Errorf("%s is not a socket", path)
	}
	return net.DialTimeout("unix", path, attachDialTimeout)
}

// stdoutIsColor reports whether the stream is a terminal that takes ANSI
// styling and the operator has not opted out through NO_COLOR.
func stdoutIsColor(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && isTerminal(f)
}

// attachSession is one attached TUI: the connection, the view of the
// supervisor it maintains from the frames, and the commands in flight.
type attachSession struct {
	id    string
	conn  net.Conn
	color bool

	wmu sync.Mutex // serializes frames to the supervisor
	enc *json.Encoder

	mu        sync.Mutex // guards the view and the pending acks
	out       io.Writer
	state     *supervisorrun.RuntimeState
	active    bool
	streaming bool // an assistant message is being written mid-line
	lastBar   string
	nextReq   int
	acks      map[string]bool // request ids sent and not yet answered
	acked     *sync.Cond
}

func (s *attachSession) condLocked() *sync.Cond {
	if s.acked == nil {
		s.acked = sync.NewCond(&s.mu)
	}
	return s.acked
}

// readLoop applies the server's frames to the view until the connection ends.
func (s *attachSession) readLoop() error {
	dec := json.NewDecoder(bufio.NewReader(s.conn))
	for {
		var f supervisorrun.ServerFrame
		if err := dec.Decode(&f); err != nil {
			return err
		}
		s.apply(f)
	}
}

// inputLoop turns each line the operator types into a command until in ends.
func (s *attachSession) inputLoop(in io.Reader) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		if s.command(sc.Text()) {
			return
		}
	}
}

// drain waits, up to limit or until ctx ends, for every command sent to be
// answered.
func (s *attachSession) drain(ctx context.Context, limit time.Duration) {
	giveUp := func() {
		s.mu.Lock()
		s.acks = map[string]bool{}
		s.condLocked().Broadcast()
		s.mu.Unlock()
	}
	defer time.AfterFunc(limit, giveUp).Stop()
	defer context.AfterFunc(ctx, giveUp)()
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.acks) > 0 {
		s.condLocked().Wait()
	}
}

const attachHelp = `commands: <text> sends a message to the supervisor
  /approve [id] [note]   approve a pending request (id may be omitted only for a bare /approve with one pending)
  /reject [id] [note]    reject a pending request
  /trim                  trim the harness context now
  /recycle               recycle the session once subagents and approvals drain
  /wake                  wake the supervisor
  /self-release          run the self-release flow now
  /status                redraw the status header
  /help                  this text
  /quit                  detach (the supervisor keeps running)`

// command handles one line of operator input and reports whether to detach.
func (s *attachSession) command(line string) (quit bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return false
	}
	if !strings.HasPrefix(line, "/") {
		s.send(supervisorrun.ClientFrame{Type: "message", Text: line})
		return false
	}
	verb, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch verb {
	case "/quit", "/exit", "/detach":
		return true
	case "/help", "/?":
		s.note(attachHelp)
	case "/status":
		s.mu.Lock()
		s.header()
		s.mu.Unlock()
	case "/trim", "/recycle", "/wake":
		s.send(supervisorrun.ClientFrame{Type: "control", Action: strings.TrimPrefix(verb, "/")})
	case "/self-release":
		s.send(supervisorrun.ClientFrame{Type: "control", Action: "self_release"})
	case "/approve", "/reject":
		decision := strings.TrimPrefix(verb, "/")
		approvalID, note := s.pickApproval(rest)
		if approvalID == "" {
			s.note("! " + verb + " needs an approval id; none is uniquely pending")
			return false
		}
		s.send(supervisorrun.ClientFrame{Type: "approval", ID: approvalID, Decision: decision, Note: note})
	default:
		s.note("! unknown command " + verb + "; /help lists the commands")
	}
	return false
}

// pickApproval splits rest into an approval id and a note. Only a bare
// command (no argument) with exactly one approval pending means that one;
// otherwise the first word is the id, sent as typed so the supervisor refuses
// an id that matches nothing rather than deciding an unrelated approval.
func (s *attachSession) pickApproval(rest string) (approvalID, note string) {
	if rest == "" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.state != nil && len(s.state.PendingApprovals) == 1 {
			return s.state.PendingApprovals[0].ID, ""
		}
		return "", ""
	}
	first, tail, _ := strings.Cut(rest, " ")
	return first, strings.TrimSpace(tail)
}

func (s *attachSession) send(f supervisorrun.ClientFrame) {
	s.mu.Lock()
	s.nextReq++
	f.RequestID = "c" + strconv.Itoa(s.nextReq)
	s.acks[f.RequestID] = true
	s.mu.Unlock()
	s.wmu.Lock()
	err := s.enc.Encode(f)
	s.wmu.Unlock()
	if err != nil {
		s.mu.Lock()
		delete(s.acks, f.RequestID)
		s.condLocked().Broadcast()
		s.mu.Unlock()
		s.note("! send failed: " + err.Error())
	}
}

// note prints a local line, finishing any half-written assistant message.
func (s *attachSession) note(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lineLocked(text)
}

// ---- rendering (callers hold s.mu) ----

func (s *attachSession) style(code, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// clean makes text from the supervisor safe to print: it is LLM output and
// may carry terminal control sequences.
func clean(text string) string { return term.ScrubTerminalText(text) }

func (s *attachSession) breakLineLocked() {
	if s.streaming {
		_, _ = io.WriteString(s.out, "\n")
		s.streaming = false
	}
}

func (s *attachSession) lineLocked(text string) {
	s.breakLineLocked()
	_, _ = io.WriteString(s.out, text+"\n")
}

// apply updates the view from one server frame.
func (s *attachSession) apply(f supervisorrun.ServerFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch f.Type {
	case "snapshot":
		s.state, s.active = f.State, f.ActiveTurn
		s.header()
		for _, ev := range f.Transcript {
			s.event(ev, true)
		}
		s.lastBar = s.bar()
	case "event":
		if f.Event != nil {
			s.event(*f.Event, false)
		}
	case "ack":
		delete(s.acks, f.RequestID)
		s.condLocked().Broadcast()
	case "error":
		delete(s.acks, f.RequestID)
		s.condLocked().Broadcast()
		s.lineLocked(s.style("31", "! "+clean(f.Error)))
	}
}

// header prints the full status block.
func (s *attachSession) header() {
	st := s.state
	s.breakLineLocked()
	w := s.out
	_, _ = fmt.Fprintln(w, s.style("1", "supervisor "+clean(s.id)))
	if st == nil {
		_, _ = fmt.Fprintln(w, "  (no runtime state yet)")
		return
	}
	turn := "idle"
	if s.active {
		turn = "working"
	}
	_, _ = fmt.Fprintf(w, "  session %d · %s · fingerprint %s\n", st.SessionGeneration, turn, short(clean(st.PluginFingerprint), 12))
	_, _ = fmt.Fprintf(w, "  context %s\n", meter(st.Context))
	_, _ = fmt.Fprintf(w, "  skills  %s\n", orNone(clean(strings.Join(st.ActiveSkills, ", "))))
	var plugins []string
	for _, p := range st.ActivePlugins {
		label := p.Name + "@" + p.Version
		if !p.Enabled {
			label += " (off)"
		}
		plugins = append(plugins, label)
	}
	_, _ = fmt.Fprintf(w, "  plugins %s\n", orNone(clean(strings.Join(plugins, ", "))))
	if len(st.InFlightSubagents) == 0 {
		_, _ = fmt.Fprintln(w, "  subagents none")
	}
	for _, a := range st.InFlightSubagents {
		_, _ = fmt.Fprintf(w, "  subagent %s %s %s (%s) %s\n", clean(a.ID), clean(a.Kind), clean(a.Target), clean(a.Persona), clean(a.Status))
	}
	for _, a := range st.PendingApprovals {
		_, _ = fmt.Fprintln(w, s.approvalLine(a))
	}
	if st.RecyclePending {
		_, _ = fmt.Fprintf(w, "  recycle pending: %s\n", clean(st.RecycleReason))
	}
	if snap := st.LastStatusSnapshot; snap != nil && snap.SummaryText != "" {
		_, _ = fmt.Fprintf(w, "  status (%s): %s\n", snap.GeneratedAt.Format(time.RFC3339), clean(term.FirstLine(snap.SummaryText)))
	}
	_, _ = fmt.Fprintln(w, "  type a message, or /help for commands")
}

func (s *attachSession) approvalLine(a supervisorrun.ApprovalRecord) string {
	text := fmt.Sprintf("  approval %s [%s] %s: %s  -> /approve %s | /reject %s",
		clean(a.ID), clean(a.Kind), clean(a.Repo), clean(term.FirstLine(a.Summary)), clean(a.ID), clean(a.ID))
	return s.style("33;1", text)
}

// bar is the one-line status shown whenever it changes.
func (s *attachSession) bar() string {
	st := s.state
	if st == nil {
		return ""
	}
	turn := "idle"
	if s.active {
		turn = "working"
	}
	b := fmt.Sprintf("[%s | ctx %d/%d | subagents %d | approvals %d", turn,
		st.Context.EstimatedTokens, st.Context.TrimHighTokens, len(st.InFlightSubagents), len(st.PendingApprovals))
	if st.RecyclePending {
		b += " | recycle pending"
	}
	return b + "]"
}

func meter(c supervisorrun.ContextMeter) string {
	fill := 0
	if c.TrimHighTokens > 0 {
		fill = min(attachMeterWidth, c.EstimatedTokens*attachMeterWidth/c.TrimHighTokens)
	}
	return fmt.Sprintf("[%s%s] %d / %d tokens, %d trims", strings.Repeat("#", fill), strings.Repeat("-", attachMeterWidth-fill),
		c.EstimatedTokens, c.TrimHighTokens, c.TrimCount)
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func short(s string, n int) string {
	if s == "" {
		return "-"
	}
	if len(s) > n {
		return s[:n]
	}
	return s
}

// event renders one live feed event; replay marks transcript history, which
// does not redraw the status bar.
func (s *attachSession) event(ev supervisorrun.FeedEvent, replay bool) {
	switch ev.Kind {
	case supervisorrun.FeedChatDelta:
		if !s.streaming {
			_, _ = io.WriteString(s.out, s.style("36", "supervisor> "))
			s.streaming = true
		}
		_, _ = io.WriteString(s.out, clean(ev.Text))
	case supervisorrun.FeedMessageEnd:
		if s.streaming {
			s.breakLineLocked()
		} else if ev.Text != "" {
			s.lineLocked(s.style("36", "supervisor> ") + clean(ev.Text))
		}
	case supervisorrun.FeedOperatorMessage:
		s.lineLocked(s.style("32", "operator> ") + clean(ev.Text))
	case supervisorrun.FeedWake:
		s.lineLocked(s.style("35", "~ wake "+clean(ev.WakeReason)))
	case supervisorrun.FeedToolStart:
		s.lineLocked(s.style("2", "  tool "+clean(ev.ToolName)))
	case supervisorrun.FeedToolEnd:
		text := "  tool " + clean(ev.ToolName) + " done"
		if ev.Text != "" {
			text += ": " + clean(term.FirstLine(ev.Text))
		}
		s.lineLocked(s.style("2", text))
	case supervisorrun.FeedApprovalCreated:
		if ev.Approval != nil {
			s.lineLocked(s.approvalLine(*ev.Approval))
		}
	case supervisorrun.FeedApprovalResolved:
		if ev.Approval != nil {
			s.lineLocked(s.style("32", "  approval "+clean(ev.Approval.ID)+" resolved"))
		}
	case supervisorrun.FeedRecycleState:
		if ev.RecyclePending {
			s.lineLocked("  recycle pending: " + clean(ev.RecycleReason))
		} else {
			s.lineLocked("  recycle done")
		}
	case supervisorrun.FeedStatusSnapshot:
		if ev.StatusSnapshot != nil {
			s.lineLocked("  status: " + clean(term.FirstLine(ev.StatusSnapshot.SummaryText)))
		}
	case supervisorrun.FeedContextMeter:
		if ev.Context != nil && s.state != nil && !replay {
			s.state.Context = *ev.Context
		}
	case supervisorrun.FeedState:
		if ev.State != nil && !replay {
			s.state, s.active = ev.State, ev.ActiveTurn
			if bar := s.bar(); bar != s.lastBar {
				s.lastBar = bar
				s.lineLocked(s.style("2", bar))
			}
		}
	}
}
