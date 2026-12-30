package agyacp

import (
	"bytes"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/redact"
)

// DefaultStderrRingBytes is the default capacity of a StderrRing.
const DefaultStderrRingBytes = 64 << 10

// StderrRing is a concurrency-safe io.Writer that retains the last max bytes
// written and scrubs configured secret literals plus redact.Secrets patterns
// when Tail is read.
type StderrRing struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	secrets []string
}

// NewStderrRing returns a StderrRing keeping up to maxBytes (defaulting to
// DefaultStderrRingBytes when <= 0) and scrubbing secrets in Tail.
func NewStderrRing(maxBytes int, secrets []string) *StderrRing {
	if maxBytes <= 0 {
		maxBytes = DefaultStderrRingBytes
	}
	return &StderrRing{
		max:     maxBytes,
		secrets: append([]string(nil), secrets...),
	}
}

// Write appends b to the ring, discarding the oldest bytes (and any partial
// leading line so a split secret never survives redaction) when capacity is
// exceeded.
func (r *StderrRing) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, b...)
	if over := len(r.buf) - r.max; over > 0 {
		r.buf = append(r.buf[:0], r.buf[over:]...)
		// Drop the cut line so a half secret never survives redaction.
		if i := bytes.IndexByte(r.buf, '\n'); i >= 0 {
			r.buf = append(r.buf[:0], r.buf[i+1:]...)
		} else {
			r.buf = r.buf[:0]
		}
	}
	return len(b), nil
}

// Tail returns the scrubbed last n bytes, trimmed of surrounding whitespace.
// When n <= 0, the full retained buffer is returned.
func (r *StderrRing) Tail(n int) string {
	r.mu.Lock()
	s := string(r.buf)
	secrets := r.secrets
	r.mu.Unlock()
	for _, v := range secrets {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[REDACTED]")
		}
	}
	s = redact.Secrets(s)
	if n > 0 && len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.TrimSpace(strings.ToValidUTF8(s, ""))
}
