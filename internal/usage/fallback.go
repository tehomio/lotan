package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// The google-ai-ultra -> agy fallback latch: one user-wide file
// (~/.lotan/agy-fallback.json, config.Layout.AgyFallbackPath) shared by the
// scheduler, the CLI and the Pi extension. It is 0600 inside the 0700 private
// home, replaced atomically, and every read-modify-write runs under a sibling
// lock file.
const (
	// AgyFallbackVersion is the file's schema version.
	AgyFallbackVersion = 1
	// MaxFallbackBytes bounds a read; a larger file is refused, never truncated.
	MaxFallbackBytes = 16384
	// FallbackWindow is the sliding window in which consecutive 429s latch.
	FallbackWindow = 5 * time.Minute
	// FallbackConsecutive429s is how many 429s within FallbackWindow latch.
	FallbackConsecutive429s = 2
	// MaxRecent429 bounds AgyFallbackState.Recent429Ms.
	MaxRecent429 = 8

	// Latch sources.
	AgyFallbackSourceAuto   = "auto"
	AgyFallbackSourceManual = "manual"
	// Latch reasons.
	AgyFallbackReasonQuota       = "quota-exhausted"
	AgyFallbackReasonConsecutive = "consecutive-429"
	AgyFallbackReasonManual      = "manual"

	fallbackLockTimeout = 2 * time.Second
	fallbackLockPoll    = 10 * time.Millisecond
)

// ErrAgyFallbackInvalid reports a latch file that is oversized, unparseable,
// of an unsupported version or otherwise unusable. Readers treat it as
// inactive: a corrupt latch must never wedge the fleet.
var ErrAgyFallbackInvalid = errors.New("usage: agy fallback file is invalid")

// ErrAgyFallbackUnsafe reports a latch file or directory that is not a
// same-user private (0600/0700) real path.
var ErrAgyFallbackUnsafe = errors.New("usage: agy fallback path is not a private same-user path")

// ErrAgyFallbackLocked reports that the lock could not be acquired in time.
var ErrAgyFallbackLocked = errors.New("usage: agy fallback lock is busy")

// ErrAgyFallbackIO is any other read/write failure.
var ErrAgyFallbackIO = errors.New("usage: agy fallback file I/O failed")

// AgyFallbackState is the persisted latch.
type AgyFallbackState struct {
	Version int  `json:"version"`
	Active  bool `json:"active"`
	// Source is "auto", "manual" or "" when inactive.
	Source string `json:"source"`
	// Reason is "quota-exhausted", "consecutive-429", "manual" or "" when inactive.
	Reason string `json:"reason"`
	// LatchedAtMs is when the latch activated (Unix ms); 0 when inactive.
	LatchedAtMs int64 `json:"latchedAtMs"`
	// ExpiresAtMs is the auto-latch's NextMonthResetUTC in Unix ms; 0 for a
	// manual latch (it lasts until cleared) and when inactive.
	ExpiresAtMs int64 `json:"expiresAtMs"`
	// Recent429Ms holds the recent google-ai-ultra 429 timestamps inside
	// FallbackWindow, at most MaxRecent429.
	Recent429Ms []int64 `json:"recent429Ms"`
	Note        string  `json:"note"`
}

// NextMonthResetUTC is 00:00:00 UTC on the 1st of the month after now's.
func NextMonthResetUTC(now time.Time) time.Time {
	t := now.UTC()
	return time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// IsActive reports whether the latch is in force at now: Active, and either
// not an auto latch, or an auto latch with no expiry or one still ahead.
func (s AgyFallbackState) IsActive(now time.Time) bool {
	return s.Active && (s.Source != AgyFallbackSourceAuto || s.ExpiresAtMs == 0 || now.UnixMilli() < s.ExpiresAtMs)
}

// IsExpired reports an auto latch that is still recorded Active but whose
// expiry has passed: the conductor clears it on its next rotation.
func (s AgyFallbackState) IsExpired(now time.Time) bool {
	return s.Active && s.Source == AgyFallbackSourceAuto && s.ExpiresAtMs != 0 && now.UnixMilli() >= s.ExpiresAtMs
}

// ReadAgyFallback reads the latch at path. A missing file is the zero
// (inactive) state with a nil error. A corrupt, oversized, wrong-version or
// unsafe file returns the zero state with ErrAgyFallbackInvalid or
// ErrAgyFallbackUnsafe, so a caller that ignores the error fails closed to
// inactive. Nothing is created or repaired.
func ReadAgyFallback(path string) (AgyFallbackState, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err != nil {
		return AgyFallbackState{}, classifyFallbackOpen(err, true)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, MaxFallbackBytes+1))
	if err != nil {
		return AgyFallbackState{}, ErrAgyFallbackIO
	}
	return decodeAgyFallback(raw)
}

func classifyFallbackOpen(err error, missingOK bool) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if missingOK {
			return nil
		}
		return ErrAgyFallbackIO
	case errors.Is(err, fspath.ErrUnsafePrivatePath), errors.Is(err, fspath.ErrOutsidePrivateRoot):
		return ErrAgyFallbackUnsafe
	default:
		return ErrAgyFallbackIO
	}
}

func decodeAgyFallback(raw []byte) (AgyFallbackState, error) {
	if len(raw) > MaxFallbackBytes {
		return AgyFallbackState{}, ErrAgyFallbackInvalid
	}
	var s AgyFallbackState
	if err := json.Unmarshal(raw, &s); err != nil || s.Version != AgyFallbackVersion {
		return AgyFallbackState{}, ErrAgyFallbackInvalid
	}
	if len(s.Recent429Ms) > MaxRecent429 {
		s.Recent429Ms = s.Recent429Ms[len(s.Recent429Ms)-MaxRecent429:]
	}
	return s, nil
}

// WriteAgyFallback atomically replaces the latch at path with s (a unique 0600
// temp file written, fsynced and renamed, then the directory fsynced) under
// the lock. The private directory is created 0700 when missing.
func WriteAgyFallback(path string, s AgyFallbackState) error {
	return UpdateAgyFallback(path, func(AgyFallbackState) (AgyFallbackState, bool) { return s, true })
}

// UpdateAgyFallback is the locked read-modify-write. update receives the
// current state (zero when missing or invalid) and returns the replacement and
// whether to write it. The lock is acquired with bounded retry; on timeout
// ErrAgyFallbackLocked is returned and nothing is written.
func UpdateAgyFallback(path string, update func(AgyFallbackState) (AgyFallbackState, bool)) error {
	dir, err := fspath.OpenPrivateDir(filepath.Dir(path), true)
	if err != nil {
		return classifyFallbackOpen(err, false)
	}
	defer func() { _ = dir.Close() }()
	unlock, err := lockAgyFallback(path)
	if err != nil {
		return err
	}
	defer unlock()

	cur, _ := ReadAgyFallback(path) // invalid or unsafe reads as inactive; the write replaces it
	next, write := update(cur)
	if !write {
		return nil
	}
	next.Version = AgyFallbackVersion
	if next.Recent429Ms == nil {
		next.Recent429Ms = []int64{}
	}
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > MaxFallbackBytes {
		return ErrAgyFallbackInvalid
	}
	opts := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), filepath.Base(path), raw, opts); err != nil {
		return fmt.Errorf("%w: %v", ErrAgyFallbackIO, err)
	}
	return nil
}

// lockAgyFallback takes an exclusive flock on the sibling .lock file, polling
// non-blockingly until fallbackLockTimeout.
func lockAgyFallback(path string) (func(), error) {
	lockPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".lock"
	f, err := fspath.CreatePrivateRegular(lockPath)
	if err != nil {
		return nil, classifyFallbackOpen(err, false)
	}
	deadline := time.Now().Add(fallbackLockTimeout)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN); _ = f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) || time.Now().After(deadline) {
			_ = f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil, ErrAgyFallbackLocked
			}
			return nil, ErrAgyFallbackIO
		}
		time.Sleep(fallbackLockPoll)
	}
}

// RecordAgyFallback429 records one google-ai-ultra 429 at now and latches
// when the rule is met: immediately for a quota/monthly exhaustion, else when
// FallbackConsecutive429s land inside FallbackWindow. It returns the resulting
// state and whether this call newly activated the latch. An already-active
// latch (auto or manual) is left untouched, as are its timestamps.
func RecordAgyFallback429(path string, now time.Time, quotaExhausted bool) (AgyFallbackState, bool, error) {
	var out AgyFallbackState
	activated := false
	err := UpdateAgyFallback(path, func(cur AgyFallbackState) (AgyFallbackState, bool) {
		out = cur
		if cur.IsActive(now) {
			return cur, false
		}
		nowMs := now.UnixMilli()
		recent := make([]int64, 0, MaxRecent429)
		for _, ts := range cur.Recent429Ms {
			if age := nowMs - ts; age >= 0 && age <= FallbackWindow.Milliseconds() {
				recent = append(recent, ts)
			}
		}
		recent = append(recent, nowMs)
		if len(recent) > MaxRecent429 {
			recent = recent[len(recent)-MaxRecent429:]
		}
		next := AgyFallbackState{Version: AgyFallbackVersion, Recent429Ms: recent}
		switch {
		case quotaExhausted:
			next.Reason = AgyFallbackReasonQuota
		case len(recent) >= FallbackConsecutive429s:
			next.Reason = AgyFallbackReasonConsecutive
		}
		if next.Reason != "" {
			next.Active, next.Source = true, AgyFallbackSourceAuto
			next.LatchedAtMs = nowMs
			next.ExpiresAtMs = NextMonthResetUTC(now).UnixMilli()
			activated = true
		}
		out = next
		return next, true
	})
	if err != nil {
		return AgyFallbackState{}, false, err
	}
	return out, activated, nil
}

// SetAgyFallbackManual latches the fallback on by hand: source and reason
// "manual", no expiry, until ClearAgyFallback.
func SetAgyFallbackManual(path string, now time.Time, note string) (AgyFallbackState, error) {
	s := AgyFallbackState{
		Version: AgyFallbackVersion, Active: true,
		Source: AgyFallbackSourceManual, Reason: AgyFallbackReasonManual,
		LatchedAtMs: now.UnixMilli(), Recent429Ms: []int64{}, Note: note,
	}
	return s, WriteAgyFallback(path, s)
}

// ClearAgyFallback atomically resets the latch to inactive with no recent
// 429s, whether it was auto or manual.
func ClearAgyFallback(path string) error {
	return WriteAgyFallback(path, AgyFallbackState{Version: AgyFallbackVersion, Recent429Ms: []int64{}})
}
