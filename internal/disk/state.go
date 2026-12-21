// Atomic 0600 persistence for <stateDir>/disk-state.json.

package disk

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// StateFile is the filename persisted inside <stateDir>.
const StateFile = "disk-state.json"

// State is the persisted disk pressure and reclaim snapshot stored at
// <stateDir>/disk-state.json.
type State struct {
	HoldActive       bool         `json:"hold_active"`
	HoldReason       string       `json:"hold_reason,omitempty"`
	HoldEnteredAt    *time.Time   `json:"hold_entered_at,omitempty"`
	Tier             PressureTier `json:"tier"`
	SoftPressure     bool         `json:"soft_pressure"`
	HardPressure     bool         `json:"hard_pressure"`
	LastCheckedAt    time.Time    `json:"last_checked_at"`
	LastReclaimAt    time.Time    `json:"last_reclaim_at,omitempty"`
	LastReclaimBytes int64        `json:"last_reclaim_bytes,omitempty"`
	LastReclaimTier  string       `json:"last_reclaim_tier,omitempty"`
	Mounts           []MountInfo  `json:"mounts,omitempty"`
}

// StatePath returns <stateDir>/disk-state.json.
func StatePath(stateDir string) string {
	return filepath.Join(stateDir, StateFile)
}

// LoadState reads <stateDir>/disk-state.json. A missing file returns a zero
// State and nil error.
func LoadState(stateDir string) (State, error) {
	if stateDir == "" {
		return State{}, nil
	}
	raw, err := os.ReadFile(StatePath(stateDir))
	if errors.Is(err, os.ErrNotExist) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("disk: reading state %s: %w", StatePath(stateDir), err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return State{}, fmt.Errorf("disk: decoding state %s: %w", StatePath(stateDir), err)
	}
	return st, nil
}

// SaveState atomically writes st to <stateDir>/disk-state.json with mode 0600.
func SaveState(stateDir string, st State) error {
	if stateDir == "" {
		return nil
	}
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("disk: encoding state: %w", err)
	}
	body = append(body, '\n')
	return writeFileAtomic(StatePath(stateDir), body, 0o600)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("disk: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("disk: create temp in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("disk: chmod temp %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("disk: write temp %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("disk: sync temp %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("disk: close temp %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("disk: rename %s -> %s: %w", tmpPath, path, err)
	}
	return nil
}
