package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
)

const workerAttachPollInterval = 100 * time.Millisecond

// conductorOnlyAttachFlags lists every conductor-only flag declared on
// conductAttachFlagSet. Combining --run with any of these exits 2.
var conductorOnlyAttachFlags = []string{
	"max-priority",
	"interval",
	"max-ticks",
	"no-revive",
	"verbose",
	"no-reload",
}

// Test seams for worker attach: nil workerAttachInput defaults to os.Stdin
// (read only when it is a terminal).
var (
	workerAttachInput         io.Reader
	workerAttachSignalContext = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	}
	workerAttachNewTicker = func(d time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(d)
		return t.C, t.Stop
	}
)

type workerAttachOpts struct {
	follow   bool
	steer    string
	steerSet bool
}

// dispatchWorkerAttach handles `lotan attach --run ...` and rejects invalid
// flag combinations before any conductor setup or side effects occur.
// Returns handled=false when none of the worker-attach flags were supplied,
// leaving bare `lotan attach` (conductor mode) untouched.
func dispatchWorkerAttach(fs *pflag.FlagSet, parsed conductAttachFlags, opts options, stdout, stderr io.Writer) (bool, int) {
	runSet := fs.Changed("run")
	followSet := fs.Changed("follow")
	steerSet := fs.Changed("steer")

	if !runSet {
		var missing []string
		if followSet {
			missing = append(missing, "--follow")
		}
		if steerSet {
			missing = append(missing, "--steer")
		}
		if len(missing) > 0 {
			return true, conductError(stderr, fmt.Errorf("%s requires --run <run-id>", strings.Join(missing, ", ")))
		}
		return false, exitOK
	}

	var conflicts []string
	for _, name := range conductorOnlyAttachFlags {
		if fs.Changed(name) {
			conflicts = append(conflicts, "--"+name)
		}
	}
	if len(conflicts) > 0 {
		return true, conductError(stderr, fmt.Errorf("--run cannot be combined with conductor-only flags: %s", strings.Join(conflicts, ", ")))
	}

	if err := validateRunID(parsed.run, externalRun); err != nil {
		return true, conductError(stderr, err)
	}
	if steerSet && strings.TrimSpace(parsed.steer) == "" {
		return true, conductError(stderr, errors.New("--steer text must not be empty"))
	}

	return true, runWorkerAttach(parsed.run, workerAttachOpts{
		follow:   parsed.follow,
		steer:    parsed.steer,
		steerSet: steerSet,
	}, opts, stdout, stderr)
}

func runWorkerAttach(runID string, wa workerAttachOpts, opts options, stdout, stderr io.Writer) int {
	cfg, err := buildConfig(opts)
	if err != nil {
		return conductError(stderr, err)
	}
	runDir := cfg.RunDir(runID)
	fi, err := os.Stat(runDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return conductError(stderr, fmt.Errorf("unknown run %q (no run directory at %s)", runID, runDir))
		}
		return conductError(stderr, err)
	}
	if !fi.IsDir() {
		return conductError(stderr, fmt.Errorf("unknown run %q (%s is not a directory)", runID, runDir))
	}

	if wa.steerSet {
		msg, err := worker.WriteSteerFile(runDir, "operator", wa.steer)
		if err != nil {
			return conductError(stderr, err)
		}
		var spawnToken string
		if run, loadErr := store.New(cfg, questionClock).LoadRun(runID); loadErr == nil {
			spawnToken = run.SpawnToken
		}
		if !hasLiveACPWorker(runDir, spawnToken) {
			_, _ = fmt.Fprintf(stderr, "%s: %s: no live ACP worker; steer will apply on next ACP spawn\n", config.Program, runID)
		}
		doc := map[string]any{
			"run":      runID,
			"steer_id": msg.ID,
			"kind":     msg.Kind,
		}
		emitTo(stdout, stderr, doc, fmt.Sprintf("%s: queued steer %s", runID, msg.ID), opts.json)
		return exitOK
	}

	st := store.New(cfg, questionClock)
	session := &workerAttachSession{
		runID:         runID,
		runDir:        runDir,
		store:         st,
		asJSON:        opts.json,
		stdout:        stdout,
		stderr:        stderr,
		tailer:        &streamTailer{path: worker.ACPStreamPath(runDir)},
		seenQuestions: make(map[string]bool),
	}

	if err := session.drainOnce(); err != nil {
		return conductError(stderr, err)
	}
	if !wa.follow {
		session.flushNewline()
		return exitOK
	}

	return session.followLoop()
}

type workerAttachSession struct {
	runID         string
	runDir        string
	store         *store.Store
	asJSON        bool
	stdout        io.Writer
	stderr        io.Writer
	tailer        *streamTailer
	seenQuestions map[string]bool
	midLine       bool
	sawDelta      bool
}

func (s *workerAttachSession) followLoop() int {
	ctx, stop := workerAttachSignalContext()
	defer stop()

	_, markerErr := worker.ReadACPMarker(s.runDir)
	startedLive := markerErr == nil

	tickCh, stopTicker := workerAttachNewTicker(workerAttachPollInterval)
	defer stopTicker()

	inputCh := startWorkerAttachInput(ctx)

	for {
		select {
		case <-ctx.Done():
			_ = s.drainOnce()
			s.flushNewline()
			return exitOK

		case <-tickCh:
			if err := s.drainOnce(); err != nil {
				s.flushNewline()
				return conductError(s.stderr, err)
			}
			if startedLive {
				if _, err := worker.ReadACPMarker(s.runDir); errors.Is(err, os.ErrNotExist) {
					_ = s.drainOnce()
					s.flushNewline()
					return exitOK
				}
			}

		case line, ok := <-inputCh:
			if !ok {
				inputCh = nil
				continue
			}
			if quit := s.handleInputLine(line); quit {
				s.flushNewline()
				return exitOK
			}
		}
	}
}

func startWorkerAttachInput(ctx context.Context) <-chan string {
	in := workerAttachInput
	if in == nil {
		if !isTerminal(os.Stdin) {
			return nil
		}
		in = os.Stdin
	}
	ch := make(chan string)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 4096), worker.SteerMaxBytes)
		for sc.Scan() {
			select {
			case ch <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func (s *workerAttachSession) handleInputLine(raw string) (quit bool) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return false
	}
	switch {
	case line == "/quit" || line == "/q":
		return true
	case line == "/answer" || strings.HasPrefix(line, "/answer "):
		rest := strings.TrimSpace(strings.TrimPrefix(line, "/answer"))
		if rest == "" {
			s.writeLine("[attach] usage: /answer [<question-id>] <text>")
			return false
		}
		targetID, ans, err := resolveAttachAnswerTarget(s.store, s.runID, rest)
		if err != nil {
			s.writeLine("[attach] %s", term.ScrubTerminalText(err.Error()))
			return false
		}
		qID, err := submitQuestionAnswer(s.store, s.runID, targetID, ans, s.stderr)
		if err != nil {
			s.writeLine("[attach] %s", term.ScrubTerminalText(err.Error()))
			return false
		}
		s.writeLine("[answered %s]", term.ScrubName(qID))
		return false
	case line == "/steer" || strings.HasPrefix(line, "/steer "):
		text := strings.TrimSpace(strings.TrimPrefix(line, "/steer"))
		if text == "" {
			s.writeLine("[attach] usage: /steer <text>")
			return false
		}
		s.sendSteer(text)
		return false
	default:
		s.sendSteer(line)
		return false
	}
}

func (s *workerAttachSession) sendSteer(text string) {
	msg, err := worker.WriteSteerFile(s.runDir, "operator", text)
	if err != nil {
		s.writeLine("[attach] steer failed: %s", term.ScrubTerminalText(err.Error()))
		return
	}
	s.writeLine("[steer queued %s]", term.ScrubName(msg.ID))
}

// resolveAttachAnswerTarget parses `/answer [<question-id>] <text>` against the
// run's pending questions. A single pending question allows the `/answer <text>`
// shorthand; multiple pending questions require an explicit `<question-id>`.
func resolveAttachAnswerTarget(st *store.Store, runID, rest string) (string, string, error) {
	run, err := st.LoadRun(runID)
	if err != nil {
		return "", "", err
	}
	var pending []model.Question
	for _, q := range run.Questions {
		if q.Pending() {
			pending = append(pending, q)
		}
	}
	if len(pending) == 0 {
		return "", "", fmt.Errorf("%s: no unanswered question", runID)
	}
	first, after, hasSpace := cutFirstField(rest)
	for _, q := range pending {
		if q.ID == first {
			ans := strings.TrimSpace(after)
			if !hasSpace || ans == "" {
				return "", "", fmt.Errorf("usage: /answer %s <text>", term.ScrubName(q.ID))
			}
			return q.ID, ans, nil
		}
	}
	if len(pending) == 1 {
		return pending[0].ID, rest, nil
	}
	ids := make([]string, len(pending))
	for i, q := range pending {
		ids[i] = term.ScrubName(q.ID)
	}
	return "", "", fmt.Errorf("multiple pending questions (%s); use /answer <question-id> <text>", strings.Join(ids, ", "))
}

func cutFirstField(s string) (string, string, bool) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func (s *workerAttachSession) drainOnce() error {
	records, err := s.tailer.drain()
	if err != nil {
		return err
	}
	for _, rec := range records {
		s.emitStreamRecord(rec)
	}
	return s.emitPendingQuestions()
}

func (s *workerAttachSession) emitPendingQuestions() error {
	run, err := s.store.LoadRun(s.runID)
	if err != nil {
		return err
	}
	for _, q := range run.Questions {
		if !q.Pending() || s.seenQuestions[q.ID] {
			continue
		}
		s.seenQuestions[q.ID] = true
		s.emitQuestion(q)
	}
	return nil
}

func (s *workerAttachSession) emitQuestion(q model.Question) {
	if s.asJSON {
		doc := map[string]any{
			"kind":        "question",
			"run":         s.runID,
			"question_id": q.ID,
			"question":    q.Text,
			"options":     q.Options,
			"admin_only":  q.AdminOnly,
		}
		if data, err := json.Marshal(doc); err == nil {
			_, _ = s.stdout.Write(append(data, '\n'))
		}
		return
	}
	s.writeLine("[ask %s] %s", term.ScrubName(q.ID), term.ScrubTerminalText(q.Text))
	if len(q.Options) > 0 {
		scrubbed := make([]string, len(q.Options))
		for i, o := range q.Options {
			scrubbed[i] = term.ScrubTerminalText(o)
		}
		s.writeLine("  options: %s", strings.Join(scrubbed, " | "))
	}
	s.writeLine("  answer with: %s answer --run %s --question-id %s --answer \"...\" (or /answer <text>)",
		config.Program, term.ScrubName(s.runID), term.ScrubName(q.ID))
}

func (s *workerAttachSession) emitStreamRecord(rec worker.ACPStreamRecord) {
	if s.asJSON {
		if data, err := json.Marshal(rec); err == nil {
			_, _ = s.stdout.Write(append(data, '\n'))
		}
		return
	}
	switch worker.ACPEventKind(rec.Kind) {
	case worker.ACPEventAgentStart:
		s.sawDelta = false
		s.writeLine("[worker] turn started")
	case worker.ACPEventTextDelta:
		s.writeDelta(term.ScrubTerminalText(rec.Text))
	case worker.ACPEventMessageEnd:
		if rec.Error != "" {
			s.writeLine("[worker] error: %s", term.ScrubTerminalText(rec.Error))
		} else if !s.sawDelta && rec.Text != "" {
			s.writeLine("%s", term.ScrubTerminalText(rec.Text))
		}
		s.sawDelta = false
	case worker.ACPEventAgentEnd:
		s.sawDelta = false
		s.writeLine("[worker] turn ended")
	case worker.ACPEventToolStart:
		s.writeLine("[tool] %s", term.ScrubName(rec.Tool))
	case worker.ACPEventToolEnd:
		if rec.Error != "" {
			s.writeLine("[tool] %s error: %s", term.ScrubName(rec.Tool), term.ScrubTerminalText(rec.Error))
		} else {
			s.writeLine("[tool] %s done", term.ScrubName(rec.Tool))
		}
	case worker.ACPEventSubagentState:
		s.writeLine("[subagent] %s %s", term.ScrubName(rec.Subagent), term.ScrubName(rec.Status))
	case worker.ACPEventContextStats:
		s.writeLine("[context] %d tokens", rec.Tokens)
	case worker.ACPEventProcessExit:
		if rec.Error != "" {
			s.writeLine("[worker] process exited: %s", term.ScrubTerminalText(rec.Error))
		} else {
			s.writeLine("[worker] process exited")
		}
	default:
		switch rec.Kind {
		case "steer":
			s.writeLine("[steer] (%s) %s", term.ScrubName(rec.SteerKind), term.ScrubTerminalText(rec.Text))
		case "steer_error", "steer_rejected":
			s.writeLine("[%s] (%s) %s", term.ScrubName(rec.Kind), term.ScrubName(rec.SteerID), term.ScrubTerminalText(rec.Error))
		default:
			detail := term.ScrubTerminalText(rec.Text)
			if detail == "" {
				detail = term.ScrubTerminalText(rec.Error)
			}
			if detail != "" {
				s.writeLine("[%s] %s", term.ScrubName(rec.Kind), detail)
			} else {
				s.writeLine("[%s]", term.ScrubName(rec.Kind))
			}
		}
	}
}

func (s *workerAttachSession) writeDelta(text string) {
	if text == "" {
		return
	}
	_, _ = io.WriteString(s.stdout, text)
	s.midLine = !strings.HasSuffix(text, "\n")
	s.sawDelta = true
}

func (s *workerAttachSession) writeLine(format string, args ...any) {
	if s.midLine {
		_, _ = io.WriteString(s.stdout, "\n")
		s.midLine = false
	}
	_, _ = fmt.Fprintf(s.stdout, format+"\n", args...)
}

func (s *workerAttachSession) flushNewline() {
	if s.midLine {
		_, _ = io.WriteString(s.stdout, "\n")
		s.midLine = false
	}
}

// streamTailer incrementally reads NDJSON worker.ACPStreamRecord entries from
// worker-stream.jsonl, preserving incomplete trailing lines across polls and
// resetting on size shrink (rotation).
type streamTailer struct {
	path    string
	offset  int64
	partial []byte
}

func (t *streamTailer) drain() ([]worker.ACPStreamRecord, error) {
	f, err := os.OpenFile(t.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // run-dir stream log path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", worker.ACPStreamFileName)
	}
	if fi.Size() < t.offset {
		t.offset = 0
		t.partial = nil
	}
	if fi.Size() == t.offset {
		return nil, nil
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, err
	}
	chunk, err := io.ReadAll(io.LimitReader(f, worker.ACPStreamMaxBytes+1))
	if err != nil {
		return nil, err
	}
	t.offset += int64(len(chunk))
	if len(chunk) == 0 {
		return nil, nil
	}

	buf := append(t.partial, chunk...)
	t.partial = nil

	var out []worker.ACPStreamRecord
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
			if len(buf) > 0 && int64(len(buf)) <= worker.ACPStreamMaxBytes {
				t.partial = append([]byte(nil), buf...)
			}
			break
		}
		line := bytes.TrimSpace(buf[:idx])
		buf = buf[idx+1:]
		if len(line) == 0 {
			continue
		}
		var rec worker.ACPStreamRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}
