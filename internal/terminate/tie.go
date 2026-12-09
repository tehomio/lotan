package terminate

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// ParseEnviron parses a /proc/<pid>/environ image: NUL-separated KEY=VALUE
// entries, split at the FIRST "="; an entry with no "=" or an empty key is
// skipped; when a key repeats the FIRST occurrence wins (what getenv returns).
// Only entries whose key is in keys are kept; the result is always non-nil and
// does not alias data.
func ParseEnviron(data []byte, keys []string) map[string]string {
	env := map[string]string{}
	for len(data) > 0 {
		entry := data
		if i := bytes.IndexByte(data, 0); i >= 0 {
			entry, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		eq := bytes.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		key := entry[:eq]
		if !slices.ContainsFunc(keys, func(k string) bool { return k == string(key) }) {
			continue
		}
		if _, seen := env[string(key)]; !seen {
			env[string(key)] = string(entry[eq+1:])
		}
	}
	return env
}

// maxEnvironBytes bounds the environment image ReadProcEnviron will read; a
// larger one is refused with errEnvironTooLarge (so the pid reads as not tied).
const maxEnvironBytes = 16 << 20

// errEnvironTooLarge is readZeroing's refusal of an image over its limit.
var errEnvironTooLarge = errors.New("process environment exceeds the read limit")

// ReadProcEnviron reads /proc/<pid>/environ: the INITIAL environment of pid.
// It returns ONLY the variables in multiplexer.TieEnvKeys(). The raw image is
// read into buffers this function owns (readZeroing), and every one of them —
// each buffer outgrown while reading, and the final image — is zeroed before
// it is dropped; none is retained or logged. A successful read returns a
// non-nil map. Linux only; on any other platform the open errors, so the pid
// is never signalled (a missing /proc reads as fs.ErrNotExist, i.e. "already
// gone"). Any open or read error is returned as-is (with a nil map) — the key
// filter applies only to a successful read, so a pid that no longer exists
// still reads as fs.ErrNotExist. An image over maxEnvironBytes is refused
// with errEnvironTooLarge.
func ReadProcEnviron(pid int) (map[string]string, error) {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := readZeroing(f, maxEnvironBytes)
	if err != nil {
		return nil, err
	}
	env := ParseEnviron(data, multiplexer.TieEnvKeys())
	clear(data)
	return env, nil
}

// readZeroing reads r to EOF into a buffer it owns, growing it by copying and
// ZEROING each buffer it outgrows (os.ReadFile cannot: /proc reports a size
// of 0, so its append-grown discards would hold unzeroed prefixes of the
// image until the GC reuses them). On a read error, or once the image would
// exceed limit bytes (errEnvironTooLarge), the partial buffer is zeroed and
// nil is returned. On success the caller owns the result and must clear it.
func readZeroing(r io.Reader, limit int) ([]byte, error) {
	buf := make([]byte, 0, min(4096, limit+1))
	for {
		if len(buf) == cap(buf) {
			next := make([]byte, len(buf), min(2*cap(buf), limit+1))
			copy(next, buf)
			clear(buf)
			buf = next
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if len(buf) > limit {
			clear(buf)
			return nil, errEnvironTooLarge
		}
		if errors.Is(err, io.EOF) {
			return buf, nil
		}
		if err != nil {
			clear(buf)
			return nil, err
		}
	}
}

// ErrNotTied is what a ReleaseOptions.Tied predicate built by TiedVia
// returns for a pid it refuses without a read error: paneID "", pid <= 1,
// or an environment that does not name paneID through paneOf.
var ErrNotTied = errors.New("wrapper pid is not tied to the pane")

// TiedVia builds a ReleaseOptions.Tied predicate. The result is nil (tied)
// exactly when paneID != "", pid > 1, read(int(pid)) succeeds, and
// paneOf(env) — the active backend's own pane variable, in snapshot
// form — is non-empty and equal to paneID. A read error is returned as-is
// (so a pid that no longer exists reads as fs.ErrNotExist); every other
// refusal is ErrNotTied. Any non-nil result is "not tied": the check fails
// closed. The environment is used only for that comparison; it is never
// logged or retained.
func TiedVia(read func(pid int) (map[string]string, error), paneOf func(env map[string]string) string) func(pid int64, paneID string) error {
	return func(pid int64, paneID string) error {
		if paneID == "" || pid <= 1 {
			return ErrNotTied
		}
		env, err := read(int(pid))
		if err != nil {
			return err
		}
		got := paneOf(env)
		if got == "" || got != paneID {
			return ErrNotTied
		}
		return nil
	}
}
