package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// ACPMarkerFileName is the run-directory marker present while an ACP worker
	// session is live.
	ACPMarkerFileName = "worker-acp.json"
	// ACPMarkerSchema is the schema identifier for worker-acp.json.
	ACPMarkerSchema = "lotan.worker.acp/v1"

	// ACPHeartbeatFileName is the run-directory liveness heartbeat updated by
	// an ACP worker session.
	ACPHeartbeatFileName = "worker-heartbeat.json"
	// ACPHeartbeatSchema is the schema identifier for worker-heartbeat.json.
	ACPHeartbeatSchema = "lotan.worker.heartbeat/v1"

	acpStateMaxBytes = 16 << 10
)

// ACPMarker is the body of <runDir>/worker-acp.json written atomically (0600)
// when an ACP worker session starts and removed on every exit.
type ACPMarker struct {
	Schema    string `json:"schema"`
	PID       int    `json:"pid"`
	Spawn     string `json:"spawn"`
	Harness   string `json:"harness"`
	Model     string `json:"model,omitempty"`
	StartedAt string `json:"started_at"`
}

// ACPHeartbeat is the body of <runDir>/worker-heartbeat.json updated atomically
// (0600) by RunACP and read by the scheduler and Hub for liveness/stall checks.
type ACPHeartbeat struct {
	Schema            string `json:"schema"`
	Spawn             string `json:"spawn"`
	EventSeq          uint64 `json:"event_seq"`
	LastEventAt       string `json:"last_event_at"`
	TurnActive        bool   `json:"turn_active"`
	LastEventKind     string `json:"last_event_kind"`
	ContextUsedTokens int    `json:"context_used_tokens,omitempty"`
	RateLimited       bool   `json:"rate_limited"`
	RateLimitDetail   string `json:"rate_limit_detail,omitempty"`
	StateDigest       string `json:"state_digest"`
}

// ACPMarkerPath returns <runDir>/worker-acp.json.
func ACPMarkerPath(runDir string) string {
	return filepath.Join(runDir, ACPMarkerFileName)
}

// ACPHeartbeatPath returns <runDir>/worker-heartbeat.json.
func ACPHeartbeatPath(runDir string) string {
	return filepath.Join(runDir, ACPHeartbeatFileName)
}

// WriteACPMarker atomically writes m as a 0600 worker-acp.json in runDir.
func WriteACPMarker(runDir string, m ACPMarker) error {
	m.Schema = ACPMarkerSchema
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomicPrivateFile(runDir, ACPMarkerFileName, data)
}

// ReadACPMarker reads and validates <runDir>/worker-acp.json.
func ReadACPMarker(runDir string) (ACPMarker, error) {
	data, err := readBoundedRegularFile(ACPMarkerPath(runDir), acpStateMaxBytes)
	if err != nil {
		return ACPMarker{}, err
	}
	var m ACPMarker
	if err := json.Unmarshal(data, &m); err != nil {
		return ACPMarker{}, fmt.Errorf("decode %s: %w", ACPMarkerFileName, err)
	}
	if m.Schema != ACPMarkerSchema {
		return ACPMarker{}, fmt.Errorf("%s has schema %q, want %q", ACPMarkerFileName, m.Schema, ACPMarkerSchema)
	}
	return m, nil
}

// RemoveACPMarker removes <runDir>/worker-acp.json if present.
func RemoveACPMarker(runDir string) {
	if runDir == "" {
		return
	}
	_ = os.Remove(ACPMarkerPath(runDir))
}

// LastEventTime is last_event_at parsed; false when it is empty or malformed
// (a heartbeat written before the first event carries none).
func (hb ACPHeartbeat) LastEventTime() (time.Time, bool) {
	if hb.LastEventAt == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, hb.LastEventAt)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// ComputeStateDigest returns a deterministic hex digest summarizing the
// observable progress fields of hb so stall checks and Hub PaneDigest can
// detect state transitions without scraping terminal output.
func (hb ACPHeartbeat) ComputeStateDigest() string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%d\x00%t\x00%s\x00%d\x00%t\x00%s",
		hb.Spawn,
		hb.EventSeq,
		hb.TurnActive,
		hb.LastEventKind,
		hb.ContextUsedTokens,
		hb.RateLimited,
		hb.RateLimitDetail,
	)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// WriteACPHeartbeat atomically writes hb as a 0600 worker-heartbeat.json in
// runDir, stamping Schema and recomputing StateDigest.
func WriteACPHeartbeat(runDir string, hb ACPHeartbeat) error {
	hb.Schema = ACPHeartbeatSchema
	hb.StateDigest = hb.ComputeStateDigest()
	data, err := json.Marshal(hb)
	if err != nil {
		return err
	}
	return writeAtomicPrivateFile(runDir, ACPHeartbeatFileName, data)
}

// ReadACPHeartbeat reads and validates <runDir>/worker-heartbeat.json.
func ReadACPHeartbeat(runDir string) (ACPHeartbeat, error) {
	data, err := readBoundedRegularFile(ACPHeartbeatPath(runDir), acpStateMaxBytes)
	if err != nil {
		return ACPHeartbeat{}, err
	}
	var hb ACPHeartbeat
	if err := json.Unmarshal(data, &hb); err != nil {
		return ACPHeartbeat{}, fmt.Errorf("decode %s: %w", ACPHeartbeatFileName, err)
	}
	if hb.Schema != ACPHeartbeatSchema {
		return ACPHeartbeat{}, fmt.Errorf("%s has schema %q, want %q", ACPHeartbeatFileName, hb.Schema, ACPHeartbeatSchema)
	}
	return hb, nil
}

// readBoundedRegularFile opens path without following symlinks or blocking on
// FIFOs, ensures it is a regular file, and reads up to maxBytes.
func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // run-dir state file path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), maxBytes)
	}
	return data, nil
}
