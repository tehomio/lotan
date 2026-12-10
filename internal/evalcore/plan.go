package evalcore

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
)

// MaxRecordBytes bounds one record or judgment file.
const MaxRecordBytes = 16 << 20

// TrialIDRE matches an opaque trial ID.
var TrialIDRE = regexp.MustCompile(`^t-[0-9a-f]{12}$`)

// ErrTrialIDCollision is AssignTrials' failure when two random trial IDs
// collide; the caller retries.
var ErrTrialIDCollision = errors.New("trial id collision; retry")

// AssignTrials gives every case × repeat a matched pair of opaque trials, one
// per arm, in a crypto-seeded shuffled order with the arm that runs first
// alternating (counterbalancing). It returns the blind trials and the
// private trial-to-arm mapping.
func AssignTrials(caseIDs []string, arms [2]string, repeats int) ([]Trial, map[string]string, error) {
	type pair struct {
		caseID string
		repeat int
	}
	var pairs []pair
	for _, id := range caseIDs {
		for r := range repeats {
			pairs = append(pairs, pair{id, r})
		}
	}
	var seed [32]byte
	_, _ = rand.Read(seed[:])
	rng := mrand.New(mrand.NewChaCha8(seed))
	rng.Shuffle(len(pairs), func(i, j int) { pairs[i], pairs[j] = pairs[j], pairs[i] })
	flip := int(binary.LittleEndian.Uint64(seed[:8]) & 1)
	var trials []Trial
	mapping := map[string]string{}
	for i, p := range pairs {
		first, second := arms[0], arms[1]
		if (i+flip)%2 == 1 {
			first, second = second, first
		}
		for _, arm := range []string{first, second} {
			id := "t-" + RandHex(6)
			if _, dup := mapping[id]; dup {
				return nil, nil, ErrTrialIDCollision
			}
			mapping[id] = arm
			trials = append(trials, Trial{ID: id, Case: p.caseID, Pair: i})
		}
	}
	return trials, mapping, nil
}

// AssignMatrixTrials generalizes AssignTrials to N arms: every case × repeat
// becomes one matched block (Trial.Pair is the block index) holding one
// opaque trial per arm. Blocks are shuffled with a crypto-seeded ChaCha8 and
// the arm order rotates by one cyclic shift per block from a random offset,
// so across consecutive blocks every arm takes every position equally often
// (counterbalancing order effects). It refuses fewer than two arms, empty or
// duplicate arm names and repeats below one. It returns the blind trials and
// the private trial-to-arm mapping.
func AssignMatrixTrials(caseIDs []string, arms []string, repeats int) ([]Trial, map[string]string, error) {
	if len(arms) < 2 {
		return nil, nil, Refusef("a matrix needs at least 2 arms, got %d", len(arms))
	}
	seen := map[string]bool{}
	for _, a := range arms {
		if a == "" {
			return nil, nil, Refusef("empty arm name")
		}
		if seen[a] {
			return nil, nil, Refusef("duplicate arm %q", a)
		}
		seen[a] = true
	}
	if repeats < 1 {
		return nil, nil, Refusef("repeats must be at least 1, got %d", repeats)
	}
	type block struct {
		caseID string
		repeat int
	}
	var blocks []block
	for _, id := range caseIDs {
		for r := range repeats {
			blocks = append(blocks, block{id, r})
		}
	}
	var seed [32]byte
	_, _ = rand.Read(seed[:])
	rng := mrand.New(mrand.NewChaCha8(seed))
	rng.Shuffle(len(blocks), func(i, j int) { blocks[i], blocks[j] = blocks[j], blocks[i] })
	n := len(arms)
	offset := rng.IntN(n)
	var trials []Trial
	mapping := map[string]string{}
	for i, b := range blocks {
		shift := (i + offset) % n
		for k := range n {
			id := "t-" + RandHex(6)
			if _, dup := mapping[id]; dup {
				return nil, nil, ErrTrialIDCollision
			}
			mapping[id] = arms[(shift+k)%n]
			trials = append(trials, Trial{ID: id, Case: b.caseID, Pair: i})
		}
	}
	return trials, mapping, nil
}

// RandHex is n crypto-random bytes as lowercase hex.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

// MkdirPrivate creates the directory path 0700 (whatever the umask).
func MkdirPrivate(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

// WritePrivateJSON creates path (which must not exist) 0600 with v as
// indented JSON.
func WritePrivateJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WritePrivate(path, append(b, '\n'), 0o600)
}

// WritePrivate creates path, which must not exist, with mode and data.
func WritePrivate(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ReadJSON decodes a bounded regular file, refusing symlinks and unknown
// fields.
func ReadJSON(path string, limit int64, v any) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if info.Size() > limit {
		return fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(io.LimitReader(f, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}
