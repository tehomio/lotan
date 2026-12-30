package worker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/fspath"
)

const (
	// SteerSchema is the schema identifier for run-directory steering IPC files.
	SteerSchema = "lotan.worker.steer/v1"
	// SteerFilePrefix starts the name of every steering IPC file.
	SteerFilePrefix = "steer-"
	// SteerMaxBytes is the maximum permitted size of a steering IPC file (16 KiB).
	SteerMaxBytes = 16 << 10
	// SteerMaxClaimsPerScan bounds how many steer files one poll pass claims.
	SteerMaxClaimsPerScan = 32

	steerHiddenPrefix = "."
	steerFileSuffix   = ".json"
	steerTmpSuffix    = ".tmp"
	steerAckedSuffix  = ".acked"
	steerMaxIDLen     = 64
)

// ErrSteerTooLarge marks a steer file that exceeds SteerMaxBytes.
var ErrSteerTooLarge = errors.New("steer file exceeds the size cap")

// SteerMessage is the JSON body of an atomic 0600 <runDir>/steer-*.json file.
type SteerMessage struct {
	Schema    string `json:"schema"`
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	CreatedAt string `json:"created_at"`
}

// ClaimedSteer is one steer file claimed by renaming <name>.json to
// <name>.json.acked. If Err is non-nil, the file failed validation (wrong mode,
// non-regular file, oversized, malformed JSON, bad schema, mismatched ID, or
// empty text); the caller should still call Remove to unlink the claimed file.
type ClaimedSteer struct {
	ID        string
	Message   SteerMessage
	AckedPath string
	Err       error
}

// Remove deletes the claimed .acked file.
func (c ClaimedSteer) Remove() {
	if c.AckedPath != "" {
		_ = os.Remove(c.AckedPath)
	}
}

// WriteSteerFile writes an atomic 0600 steer-<id>.json file in runDir using
// time.Now() for the timestamp and returns the written SteerMessage.
func WriteSteerFile(runDir, kind, text string) (SteerMessage, error) {
	return WriteSteerFileAt(runDir, kind, text, time.Now())
}

// WriteSteerFileAt writes an atomic 0600 steer-<id>.json file in runDir
// stamped with now and returns the written SteerMessage.
func WriteSteerFileAt(runDir, kind, text string, now time.Time) (SteerMessage, error) {
	if strings.TrimSpace(text) == "" {
		return SteerMessage{}, errors.New("steer text must not be empty")
	}
	if strings.TrimSpace(kind) == "" {
		kind = "steer"
	}
	id, err := newSteerID(now)
	if err != nil {
		return SteerMessage{}, err
	}
	msg := SteerMessage{
		Schema:    SteerSchema,
		ID:        id,
		Kind:      kind,
		Text:      text,
		CreatedAt: now.UTC().Format(time.RFC3339Nano),
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return SteerMessage{}, err
	}
	if len(data) > SteerMaxBytes {
		return SteerMessage{}, ErrSteerTooLarge
	}
	name := SteerFilePrefix + id + steerFileSuffix
	if err := writeAtomicPrivateFile(runDir, name, data); err != nil {
		return SteerMessage{}, err
	}
	return msg, nil
}

// ClaimSteerFiles claims up to SteerMaxClaimsPerScan steer-*.json files in
// runDir in lexicographical (chronological) order by renaming each to
// <name>.acked and validating its mode, size, and JSON payload.
// A missing runDir returns (nil, nil).
func ClaimSteerFiles(runDir string) ([]ClaimedSteer, error) {
	return ClaimSteerFilesN(runDir, SteerMaxClaimsPerScan)
}

// ClaimSteerFilesN claims at most maxClaims steer-*.json files in runDir
// (defaulting to SteerMaxClaimsPerScan when maxClaims <= 0).
func ClaimSteerFilesN(runDir string, maxClaims int) ([]ClaimedSteer, error) {
	if runDir == "" {
		return nil, nil
	}
	if maxClaims <= 0 {
		maxClaims = SteerMaxClaimsPerScan
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var claimed []ClaimedSteer
	for _, e := range entries {
		if len(claimed) >= maxClaims {
			break
		}
		id, ok := parseSteerFilename(e.Name())
		if !ok || e.IsDir() {
			continue
		}
		src := filepath.Join(runDir, e.Name())
		acked := src + steerAckedSuffix
		if err := os.Rename(src, acked); err != nil {
			continue // already claimed or removed concurrently
		}
		c := ClaimedSteer{ID: id, AckedPath: acked}
		msg, err := readSteerFile(acked, id)
		if err != nil {
			c.Err = err
		} else {
			c.Message = msg
		}
		claimed = append(claimed, c)
	}
	return claimed, nil
}

// HasPendingSteerFiles reports whether runDir contains at least one unclaimed
// steer-*.json file with a valid filename ID.
func HasPendingSteerFiles(runDir string) bool {
	if runDir == "" {
		return false
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if _, ok := parseSteerFilename(e.Name()); ok {
			return true
		}
	}
	return false
}

// RemoveSteerFiles deletes any leftover steer-* and .steer-* files in runDir.
func RemoveSteerFiles(runDir string) {
	if runDir == "" {
		return
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.TrimPrefix(e.Name(), steerHiddenPrefix)
		if strings.HasPrefix(name, SteerFilePrefix) {
			_ = os.Remove(filepath.Join(runDir, e.Name()))
		}
	}
}

func newSteerID(now time.Time) (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%019d-%s", now.UTC().UnixNano(), hex.EncodeToString(b[:])), nil
}

func parseSteerFilename(name string) (string, bool) {
	if !strings.HasPrefix(name, SteerFilePrefix) || !strings.HasSuffix(name, steerFileSuffix) {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(name, SteerFilePrefix), steerFileSuffix)
	if !validSteerID(id) {
		return "", false
	}
	return id, true
}

func validSteerID(id string) bool {
	if len(id) == 0 || len(id) > steerMaxIDLen {
		return false
	}
	for i, c := range id {
		isAlnum := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z')
		if i == 0 && !isAlnum {
			return false
		}
		if !isAlnum && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// readSteerFile opens path without following symlinks, verifies it is a
// private 0600 regular file owned by this user, caps the read at SteerMaxBytes,
// and decodes and validates a single SteerMessage JSON object.
func readSteerFile(path, expectedID string) (SteerMessage, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // run-dir path built from validated steer ID
	if err != nil {
		return SteerMessage{}, err
	}
	defer func() { _ = f.Close() }()

	if err := fspath.CheckPrivateFile(f); err != nil {
		return SteerMessage{}, fmt.Errorf("steer file %s rejected: %w", filepath.Base(path), err)
	}

	data, err := io.ReadAll(io.LimitReader(f, SteerMaxBytes+1))
	if err != nil {
		return SteerMessage{}, err
	}
	if len(data) > SteerMaxBytes {
		return SteerMessage{}, ErrSteerTooLarge
	}

	var msg SteerMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&msg); err != nil {
		return SteerMessage{}, fmt.Errorf("decode steer file: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return SteerMessage{}, errors.New("steer file has trailing data after JSON object")
	}
	if msg.Schema != SteerSchema {
		return SteerMessage{}, fmt.Errorf("steer file has schema %q, want %q", msg.Schema, SteerSchema)
	}
	if msg.ID != expectedID {
		return SteerMessage{}, fmt.Errorf("steer file id %q does not match filename id %q", msg.ID, expectedID)
	}
	if strings.TrimSpace(msg.Text) == "" {
		return SteerMessage{}, errors.New("steer file has empty text")
	}
	return msg, nil
}

// writeAtomicPrivateFile writes data to filepath.Join(dir, name) through a
// unique 0600 hidden tmp file in dir, fsynced, closed, and renamed into place.
func writeAtomicPrivateFile(dir, name string, data []byte) error {
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	tmp := filepath.Join(dir, steerHiddenPrefix+name+"."+hex.EncodeToString(nonce[:])+steerTmpSuffix)
	final := filepath.Join(dir, name)

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // run-dir path built from validated filename
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
