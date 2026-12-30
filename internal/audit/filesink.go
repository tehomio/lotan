package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// DefaultFileMaxBytes caps a FileSink's active NDJSON file before rotating once
// to <path>.1 (4 MiB, matching worker-stream.jsonl).
const DefaultFileMaxBytes int64 = 4 * 1024 * 1024

// FileSink appends sanitized audit Events as single-line NDJSON to a private
// 0600 file, rotating once to <path>.1 when maxBytes is exceeded.
type FileSink struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	f        *os.File
	written  int64
}

// OpenFileSink opens (or creates) a private 0600 NDJSON audit file at path.
// Existing symlinks at path are refused. maxBytes <= 0 uses DefaultFileMaxBytes.
func OpenFileSink(path string, maxBytes int64) (*FileSink, error) {
	if path == "" {
		return nil, errors.New("audit file path is empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultFileMaxBytes
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create audit directory: %w", err)
	}
	s := &FileSink{
		path:     path,
		maxBytes: maxBytes,
	}
	if err := s.openLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *FileSink) openLocked() error {
	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink audit file: %s", s.path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular audit file: %s", s.path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	s.f = f
	s.written = info.Size()
	return nil
}

// Emit marshals ev as one NDJSON line and appends it to the audit file,
// rotating once to <path>.1 if the write would exceed maxBytes.
func (s *FileSink) Emit(_ context.Context, ev Event) error {
	if s == nil {
		return nil
	}
	line, err := json.Marshal(Sanitize(ev))
	if err != nil {
		return err
	}
	line = append(line, '\n')

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.f == nil {
		return errors.New("audit file sink is closed")
	}
	if s.written > 0 && s.written+int64(len(line)) > s.maxBytes {
		if err := s.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := s.f.Write(line)
	s.written += int64(n)
	return err
}

func (s *FileSink) rotateLocked() error {
	if err := s.f.Close(); err != nil {
		s.f = nil
		return err
	}
	s.f = nil
	rotated := s.path + ".1"
	_ = os.Remove(rotated)
	if err := os.Rename(s.path, rotated); err != nil && !os.IsNotExist(err) {
		return err
	}
	return s.openLocked()
}

// Close closes the underlying audit file.
func (s *FileSink) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}
