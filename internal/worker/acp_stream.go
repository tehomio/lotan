package worker

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/tehomio/lotan/internal/redact"
)

const (
	// ACPStreamFileName is the bounded rolling NDJSON event log in <runDir>.
	ACPStreamFileName = "worker-stream.jsonl"
	// ACPStreamRotatedFileName is the single rotated backup of worker-stream.jsonl.
	ACPStreamRotatedFileName = "worker-stream.jsonl.1"
	// ACPStreamMaxBytes is the default byte cap before worker-stream.jsonl rotates once (4 MiB).
	ACPStreamMaxBytes int64 = 4 << 20
)

// ACPStreamPath returns <runDir>/worker-stream.jsonl.
func ACPStreamPath(runDir string) string {
	return filepath.Join(runDir, ACPStreamFileName)
}

// ACPStreamRecord is one NDJSON line written to <runDir>/worker-stream.jsonl.
type ACPStreamRecord struct {
	Seq       uint64 `json:"seq"`
	Timestamp string `json:"ts"`
	Kind      string `json:"kind"`
	Text      string `json:"text,omitempty"`
	Tool      string `json:"tool,omitempty"`
	Subagent  string `json:"subagent,omitempty"`
	Status    string `json:"status,omitempty"`
	SteerID   string `json:"steer_id,omitempty"`
	SteerKind string `json:"steer_kind,omitempty"`
	Tokens    int    `json:"tokens,omitempty"`
	Error     string `json:"error,omitempty"`
}

// secretScrubber applies redact.Secrets plus literal secret replacements.
type secretScrubber struct {
	replacer *strings.Replacer
}

func newSecretScrubber(secrets []string) secretScrubber {
	var pairs []string
	for _, s := range secrets {
		if s != "" {
			pairs = append(pairs, s, redact.Placeholder)
		}
	}
	if len(pairs) == 0 {
		return secretScrubber{}
	}
	return secretScrubber{replacer: strings.NewReplacer(pairs...)}
}

func (s secretScrubber) scrub(text string) string {
	if text == "" {
		return ""
	}
	out := redact.Secrets(text)
	if s.replacer != nil {
		out = s.replacer.Replace(out)
	}
	return out
}

// rollingStreamWriter appends NDJSON records to a 0600 worker-stream.jsonl file
// and rotates it once to worker-stream.jsonl.1 when maxBytes would be exceeded.
type rollingStreamWriter struct {
	dir      string
	maxBytes int64
	f        *os.File
	size     int64
}

func openRollingStream(runDir string, maxBytes int64) (*rollingStreamWriter, error) {
	if runDir == "" {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = ACPStreamMaxBytes
	}
	w := &rollingStreamWriter{
		dir:      runDir,
		maxBytes: maxBytes,
	}
	if err := w.openAppend(); err != nil {
		return nil, err
	}
	return w, nil
}

func openStreamFile(path string, flags int) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW, 0o600) //nolint:gosec // run-dir stream log path
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func (w *rollingStreamWriter) openAppend() error {
	f, fi, err := openStreamFile(ACPStreamPath(w.dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return err
	}
	w.f = f
	w.size = fi.Size()
	return nil
}

func (w *rollingStreamWriter) rotate() error {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	src := ACPStreamPath(w.dir)
	dst := filepath.Join(w.dir, ACPStreamRotatedFileName)
	_ = os.Rename(src, dst)
	f, _, err := openStreamFile(src, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	w.f = f
	w.size = 0
	return nil
}

func (w *rollingStreamWriter) WriteRecord(rec ACPStreamRecord) error {
	if w == nil {
		return nil
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if w.size > 0 && w.size+int64(len(line)) > w.maxBytes {
		if err := w.rotate(); err != nil {
			return err
		}
	}
	if w.f == nil {
		if err := w.openAppend(); err != nil {
			return err
		}
	}
	n, err := w.f.Write(line)
	w.size += int64(n)
	return err
}

func (w *rollingStreamWriter) Close() error {
	if w == nil || w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// progressWriter formats secret-scrubbed ACP progress lines to an io.Writer,
// keeping streamed text deltas cleanly separated from structured status lines.
type progressWriter struct {
	w        io.Writer
	midLine  bool
	sawDelta bool
}

func (p *progressWriter) writeDelta(text string) {
	if p.w == nil || text == "" {
		return
	}
	_, _ = io.WriteString(p.w, text)
	p.midLine = !strings.HasSuffix(text, "\n")
	p.sawDelta = true
}

func (p *progressWriter) writeLine(format string, args ...any) {
	if p.w == nil {
		return
	}
	if p.midLine {
		_, _ = io.WriteString(p.w, "\n")
		p.midLine = false
	}
	_, _ = fmt.Fprintf(p.w, format+"\n", args...)
}

func (p *progressWriter) resetDelta() {
	p.sawDelta = false
}
