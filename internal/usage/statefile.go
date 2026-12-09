package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// FailoverStateFileName is the harness multi-account extension's state file,
// beside the auth store.
const FailoverStateFileName = "provider-failover-state.json"

// MaxFailoverStateBytes bounds a state-file read; a larger file is refused,
// never truncated.
const MaxFailoverStateBytes = 4 << 20

const (
	failoverStateVersion = 5
	stateFiveHourSeconds = 18000
	stateSevenDaySeconds = 604800
	// stateMillisLimit is the exclusive upper bound for millisecond values;
	// values at or above it do not fit int64.
	stateMillisLimit float64 = 1 << 63
	// stateGroupOtherRead is the group/other read permission bits.
	stateGroupOtherRead fs.FileMode = 0o044
)

var (
	errFailoverStateShape   = errors.New("failover state is not a regular file of at most 4 MiB")
	errFailoverStateVersion = errors.New("failover state has an unsupported stateVersion")
	errFailoverStateSyntax  = errors.New("failover state is not parseable JSON")
)

// failoverStateOwner is the owner-uid seam: tests replace it to fake a foreign
// owner (CI runs as root).
var failoverStateOwner = func(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// FailoverStatePath is the state file beside the given auth file.
func FailoverStatePath(authFile string) string {
	return filepath.Join(filepath.Dir(authFile), FailoverStateFileName)
}

// StateReading is one account's usage as recorded in the state file.
type StateReading struct {
	// Key is the provider key the reading was requested under.
	Key string
	// FetchedAt is when the harness fetched the usage (the entry's fetchedAt).
	FetchedAt time.Time
	// Sample holds the mapped windows; ObservedAt equals FetchedAt.
	Sample Sample
}

func stateErr(path string, err error) error {
	return fmt.Errorf("usage: failover state %q: %w", path, err)
}

// Transition-only: ReadFailoverState and its helpers serve the scheduler's
// pre-snapshot wiring and are removed when it switches; the snapshot path never
// consults them.
//
// ReadFailoverState reads the harness failover state file and returns the
// readings for the requested keys that carry at least one usable window. The
// map is non-nil on success and nil on every error. The file is opened
// O_NONBLOCK|O_NOFOLLOW and checked with fstat on the descriptor, so a
// symlink, directory or FIFO is refused without blocking.
func ReadFailoverState(path string, keys []string) (map[string]StateReading, error) {
	raw, err := stateReadRaw(path)
	if err != nil {
		return nil, stateErr(path, err)
	}
	providers, err := stateDecodeProviders(raw)
	if err != nil {
		return nil, stateErr(path, err)
	}
	out := make(map[string]StateReading)
	for _, k := range keys {
		entry, ok := providers[k]
		if !ok {
			continue
		}
		if r, ok := stateEntryReading(k, entry); ok {
			out[k] = r
		}
	}
	return out, nil
}

// stateReadRaw opens the file without following symlinks or blocking, checks
// the descriptor is a regular file and returns at most MaxFailoverStateBytes.
func stateReadRaw(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errFailoverStateShape
	}
	raw, err := io.ReadAll(io.LimitReader(f, MaxFailoverStateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxFailoverStateBytes {
		return nil, errFailoverStateShape
	}
	return raw, nil
}

// stateDecodeProviders validates stateVersion and returns the raw
// usageByProvider entries. Only the sentinel errors are returned.
func stateDecodeProviders(raw []byte) (map[string]json.RawMessage, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, errFailoverStateSyntax
	}
	if v, ok := stateNumber(top["stateVersion"]); !ok || v != failoverStateVersion {
		return nil, errFailoverStateVersion
	}
	var providers map[string]json.RawMessage
	if usage := top["usageByProvider"]; len(usage) > 0 && !bytes.Equal(bytes.TrimSpace(usage), []byte("null")) {
		if err := json.Unmarshal(usage, &providers); err != nil {
			return nil, errFailoverStateSyntax
		}
	}
	return providers, nil
}

// stateNumber decodes raw as a JSON number; missing, null and non-numbers are
// not ok.
func stateNumber(raw json.RawMessage) (float64, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return 0, false
	}
	var v float64
	if err := json.Unmarshal(t, &v); err != nil {
		return 0, false
	}
	return v, true
}

func stateEntryReading(key string, raw json.RawMessage) (StateReading, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return StateReading{}, false
	}
	f, ok := stateNumber(fields["fetchedAt"])
	if !ok || f <= 0 || f >= stateMillisLimit {
		return StateReading{}, false
	}
	fetched := time.UnixMilli(int64(f))
	s := Sample{ObservedAt: fetched}
	for _, slot := range []struct {
		raw      json.RawMessage
		fallback time.Duration
	}{{fields["primary"], FiveHour}, {fields["secondary"], SevenDay}} {
		length, w, ok := stateSlot(slot.raw, slot.fallback, fetched)
		if !ok {
			continue
		}
		stateMergeSlot(&s, length, w)
	}
	if !s.FiveHour.Present && !s.SevenDay.Present {
		return StateReading{}, false
	}
	return StateReading{Key: key, FetchedAt: fetched, Sample: s}, true
}

// stateMergeSlot stores w in the window matching length unless already set.
func stateMergeSlot(s *Sample, length time.Duration, w Window) {
	target := &s.FiveHour
	if length == SevenDay {
		target = &s.SevenDay
	}
	if !target.Present {
		*target = w
	}
}

// stateWindowLength resolves windowSeconds; absent, null or 0 use fallback.
func stateWindowLength(raw json.RawMessage, fallback time.Duration) (time.Duration, bool) {
	ws := bytes.TrimSpace(raw)
	if len(ws) == 0 || bytes.Equal(ws, []byte("null")) {
		return fallback, true
	}
	n, isNum := stateNumber(ws)
	switch {
	case !isNum:
		return 0, false
	case n == 0:
		return fallback, true
	case n == stateFiveHourSeconds:
		return FiveHour, true
	case n == stateSevenDaySeconds:
		return SevenDay, true
	}
	return 0, false
}

// stateResetAt returns the recorded reset time, or a nominal one (fetched plus
// length) with nominal true when resetAt is unusable.
func stateResetAt(raw json.RawMessage, fetched time.Time, length time.Duration) (at time.Time, nominal bool) {
	if r, isNum := stateNumber(raw); isNum && r > 0 && r < stateMillisLimit {
		return time.UnixMilli(int64(r)), false
	}
	return fetched.Add(length), true
}

func stateSlot(raw json.RawMessage, fallback time.Duration, fetched time.Time) (time.Duration, Window, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return 0, Window{}, false
	}
	pct, ok := stateNumber(fields["usedPercent"])
	if !ok {
		return 0, Window{}, false
	}
	length, ok := stateWindowLength(fields["windowSeconds"], fallback)
	if !ok {
		return 0, Window{}, false
	}
	w := Window{Utilization: clampPct(pct), Present: true}
	w.ResetsAt, w.NominalReset = stateResetAt(fields["resetAt"], fetched, length)
	return length, w, true
}

// FailoverStateExposure reports whether the state file at path is readable by
// group or others or owned by another uid. The warning names the path, the
// octal mode and the owning uid only, never file contents. A missing path or a
// non-regular file (including a symlink) is not exposed; no bytes are read.
func FailoverStateExposure(path string) (warning string, exposed bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	perm := info.Mode().Perm()
	me := uint32(os.Getuid())
	owner, known := failoverStateOwner(info)
	var reasons []string
	if perm&stateGroupOtherRead != 0 {
		reasons = append(reasons, "is readable by group/others (chmod 600 it)")
	}
	if known && owner != me {
		reasons = append(reasons, "is owned by another user")
	}
	if len(reasons) == 0 {
		return "", false
	}
	why := strings.Join(reasons, " and ")
	if known {
		return fmt.Sprintf("shachar: warning: usage failover state file %q (mode %04o, owner uid %d) %s", path, uint32(perm), owner, why), true
	}
	return fmt.Sprintf("shachar: warning: usage failover state file %q (mode %04o) %s", path, uint32(perm), why), true
}
