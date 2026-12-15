package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// LocalLogDefaultMaxBytes is the local log's cap when SHACHAR_TELEMETRY_LOCAL_LOG_MAX_BYTES is
// absent: 100 MiB.
const LocalLogDefaultMaxBytes int64 = 104857600

// localLogMaxSegment is the largest segment limit, 4 MiB.
const localLogMaxSegment int64 = 4194304

// The local log's signals, which are also the stems of the active and rotated file names.
const (
	LocalLogTraces  = "traces"
	LocalLogMetrics = "metrics"
	LocalLogLogs    = "logs"
)

// localLogSignals lists the signals Append accepts.
var localLogSignals = []string{LocalLogTraces, LocalLogMetrics, LocalLogLogs}

// Rules a LocalLogError names. A rule never carries content.
const (
	// LocalLogRuleSymlink: the directory, a component of its path or an active file is a symbolic link.
	LocalLogRuleSymlink = "symlink"
	// LocalLogRuleNotDirectory: a component of the directory's path is not a directory.
	LocalLogRuleNotDirectory = "not-directory"
	// LocalLogRuleChanged: a component changed while the path was walked.
	LocalLogRuleChanged = "changed"
	// LocalLogRuleNotRegular: an active file is not a regular file.
	LocalLogRuleNotRegular = "not-regular"
	// LocalLogRuleOwner: the directory or an active file is not owned by the user.
	LocalLogRuleOwner = "owner"
	// LocalLogRuleMode: the directory or an active file grants a permission to group or others.
	LocalLogRuleMode = "mode"
	// LocalLogRuleUnwritable: a system call on the directory or an active file failed.
	LocalLogRuleUnwritable = "unwritable"
	// LocalLogRuleLock: another writer held the directory lock past the wait bound.
	LocalLogRuleLock = "lock"
	// LocalLogRuleSegment: the line is longer than the segment limit and was dropped.
	LocalLogRuleSegment = "segment-limit"
	// LocalLogRuleCap: the line did not fit under the cap with no rotated file left and was dropped.
	LocalLogRuleCap = "cap"
	// LocalLogRuleWrite: the append failed or was short.
	LocalLogRuleWrite = "write"
	// LocalLogRuleEncode: the export request could not be decoded or encoded as OTLP JSON.
	LocalLogRuleEncode = "encode"
	// LocalLogRuleInvalid: the directory is not absolute, the signal is unknown or the line holds a newline.
	LocalLogRuleInvalid = "invalid"
)

// LocalLogError says why a line was not written to the local log. It never carries content: Path
// is the directory, Rule one of the LocalLogRule constants and Err, when set, a system-call error.
type LocalLogError struct {
	Path string
	Rule string
	Err  error
}

// Error implements error.
func (e *LocalLogError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("telemetry local log: %s: %s: %v", e.Path, e.Rule, e.Err)
	}
	return fmt.Sprintf("telemetry local log: %s: %s", e.Path, e.Rule)
}

// Unwrap returns the system-call error, if any.
func (e *LocalLogError) Unwrap() error { return e.Err }

// Test seams; nothing outside a test reassigns them.
var (
	// localLogUID is the uid the directory and active files must belong to.
	localLogUID = os.Getuid
	// localLogNow stamps rotated file names.
	localLogNow = time.Now
	// localLogRandomRead supplies the rotated name's random suffix.
	localLogRandomRead = rand.Read
	// localLogWrite performs the single append of a line.
	localLogWrite = unix.Write
	// localLogLockWait bounds the wait for another writer's lock.
	localLogLockWait = time.Second
	// localLogReportOnce limits the stderr report to the first failure of the process.
	localLogReportOnce sync.Once
	localLogReportDone chan struct{}
)

// Only one filesystem operation may be outstanding per process, including after its caller
// times out. A stuck kernel call retains at most one record and its descriptors; later callers
// wait within their own budget rather than spawning more workers. No queue or idle worker exists.
var localLogIO = make(chan struct{}, 1)

const localLogIOBudget = time.Second

// localLogLockPoll and localLogLockPollMax bound the interval between attempts to take a
// contended lock, which doubles from the first to the second.
const (
	localLogLockPoll    = 50 * time.Microsecond
	localLogLockPollMax = time.Millisecond
)

// localLogRotated matches a rotated file name; group 1 is the signal, group 2 the timestamp.
var localLogRotated = regexp.MustCompile(`^(traces|metrics|logs)-([0-9]{8}T[0-9]{6}Z)-[0-9a-f]{8}\.jsonl$`)

// LocalLogDir locates the local log directory, or returns "" when no absolute home exists. An
// absolute XDG_STATE_HOME is used verbatim: $XDG_STATE_HOME/lotan/telemetry, or
// $XDG_STATE_HOME/shachar/telemetry while only the legacy tree exists (xdgAppDirFor). Otherwise the home
// (HOME, else the user database) has its existing prefix symlink-resolved, as OTLPFilePath does,
// so a system symlink such as /home -> /var/home does not make the writer refuse the path:
// ~/.local/state/lotan/telemetry (or .../shachar/telemetry, as above). A symlink below the
// resolved home is still refused by Append.
func LocalLogDir(getenv func(string) string) string {
	if x := getenv("XDG_STATE_HOME"); filepath.IsAbs(x) {
		return xdgAppPath(x, "telemetry")
	}
	home := getenv("HOME")
	if home == "" {
		if h, ok := fspath.ExpandUser("~"); ok {
			home = h
		}
	}
	if !filepath.IsAbs(home) {
		return ""
	}
	home, err := fspath.ResolvePrefix(home)
	if err != nil {
		return ""
	}
	return xdgAppPath(filepath.Join(home, ".local", "state"), "telemetry")
}

// LocalLogSegmentLimit returns the segment limit for a cap: min(4194304, maxBytes/8), at least 1.
func LocalLogSegmentLimit(maxBytes int64) int64 {
	return max(1, min(localLogMaxSegment, maxBytes/8))
}

// LocalLog is a rolling OTLP JSON-lines writer over one directory: the local log (contract
// local-log), which keeps the telemetry of a disabled process on the machine. It holds no
// descriptor between appends, so any number of LocalLogs, in this process or others, may share
// the directory.
//
// Directory: $XDG_STATE_HOME/lotan/telemetry when XDG_STATE_HOME is absolute, else
// ~/.local/state/lotan/telemetry, each under shachar/ in place of lotan/ while only that legacy
// tree exists (LocalLogDir). Missing components are created mode 0700 and
// every file mode 0600. The directory is walked from "/" without following any link, and a
// directory or file that is a symbolic link, is not owned by the user or grants any permission
// to group or others is never written to.
//
// Files: the active files traces.jsonl, metrics.jsonl and logs.jsonl, and rotated files named
// <signal>-<UTC yyyymmddThhmmssZ>-<8 lowercase hex>.jsonl. Each line is one OTLP export request
// for that signal in the OTLP JSON encoding, ends with a newline and is appended by a single
// O_APPEND write.
//
// Rotation and cap: the segment limit is S = min(4194304, cap/8), at least 1. Before an append
// that would take the active file past S the writer renames it to a rotated name (a rename lost
// to another process is ignored). Before every append it deletes rotated files oldest first (by
// the timestamp in the name, then by name) until the size of every *.jsonl in the directory plus
// the pending line is at most the cap. A line longer than S is dropped, and so is a line that
// still does not fit once no rotated file is left. A writer never deletes an active file and
// tolerates files that vanish. Go writers serialise each check, rotate, delete and append on an
// advisory flock of the directory, so concurrent writers never take the directory past the cap.
//
// A failure never fails the process: the line is dropped, Append returns a *LocalLogError and
// the first failure of the process is reported as one stderr line naming the directory and the
// rule, never the content. The caller waits at most one second, or its context deadline when
// earlier, including filesystem and stderr stalls. A kernel operation already in progress cannot
// be interrupted; it may complete after the caller returns. Outstanding filesystem work and
// stderr reporting are each limited to one worker per process, even across LocalLog instances.
type LocalLog struct {
	dir      string
	maxBytes int64
	segment  int64
}

// NewLocalLog returns a writer for dir under the cap maxBytes. A cap of 0 or less writes nothing.
// Nothing is touched until the first Append.
func NewLocalLog(dir string, maxBytes int64) *LocalLog {
	return &LocalLog{dir: filepath.Clean(dir), maxBytes: maxBytes, segment: LocalLogSegmentLimit(maxBytes)}
}

// Dir returns the directory the writer appends to.
func (l *LocalLog) Dir() string { return l.dir }

// SegmentLimit returns the size past which an active file is rotated.
func (l *LocalLog) SegmentLimit() int64 { return l.segment }

// Append writes record followed by a newline as one line of signal's active file, rotating it
// and deleting the oldest rotated files first as the package's local-log rules require. On any
// failure the line is dropped (unless a kernel write was already in progress), the first failure of the process is reported on stderr, and a
// *LocalLogError is returned. It never panics and waits for another writer only within ctx and
// localLogLockWait.
func (l *LocalLog) Append(ctx context.Context, signal string, record []byte) error {
	if l == nil || l.maxBytes <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, localLogIOBudget)
	defer cancel()
	var err error
	if ctx.Err() != nil {
		err = l.fail(LocalLogRuleLock, ctx.Err())
	} else if int64(len(record)) >= l.segment {
		err = l.fail(LocalLogRuleSegment, nil)
	} else {
		select {
		case localLogIO <- struct{}{}:
			// Own the bytes before returning to a caller that may reuse its buffer.
			record = bytes.Clone(record)
			done := make(chan error, 1)
			go func() {
				err := l.append(ctx, signal, record)
				<-localLogIO
				done <- err
			}()
			select {
			case err = <-done:
			case <-ctx.Done():
				err = l.fail(LocalLogRuleLock, ctx.Err())
			}
		case <-ctx.Done():
			err = l.fail(LocalLogRuleLock, ctx.Err())
		}
	}
	if err != nil {
		reportLocalLog(ctx, err)
	}
	return err
}

// reportLocalLog writes the process's one local-log failure line without letting a full stderr
// pipe block an exporter. The once guards launching, not the potentially blocking write.
func reportLocalLog(ctx context.Context, err error) {
	ctx, cancel := context.WithTimeout(ctx, localLogIOBudget)
	defer cancel()
	localLogReportOnce.Do(func() {
		localLogReportDone = make(chan struct{})
		sink := stderr
		go func() {
			defer close(localLogReportDone)
			_, _ = fmt.Fprintf(sink, "shachar: %s\n", err.Error())
		}()
	})
	select {
	case <-localLogReportDone:
	case <-ctx.Done():
	}
}

func (l *LocalLog) fail(rule string, err error) *LocalLogError {
	return &LocalLogError{Path: l.dir, Rule: rule, Err: err}
}

func (l *LocalLog) append(ctx context.Context, signal string, record []byte) error {
	if !filepath.IsAbs(l.dir) || !slices.Contains(localLogSignals, signal) || bytes.ContainsAny(record, "\r\n") {
		return l.fail(LocalLogRuleInvalid, nil)
	}
	line := make([]byte, 0, len(record)+1)
	line = append(append(line, record...), '\n')
	n := int64(len(line))
	if n > l.segment {
		return l.fail(LocalLogRuleSegment, nil)
	}
	if err := ctx.Err(); err != nil {
		return l.fail(LocalLogRuleLock, err)
	}
	dirFd, err := l.openDir()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFd) }()
	if err := l.lock(ctx, dirFd); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(dirFd, unix.LOCK_UN) }()

	active := signal + ".jsonl"
	fd, size, err := l.openActive(dirFd, active)
	if err != nil {
		return err
	}
	if size+n > l.segment {
		_ = unix.Close(fd)
		if err := l.rotate(dirFd, signal, active); err != nil {
			return err
		}
		if fd, _, err = l.openActive(dirFd, active); err != nil {
			return err
		}
	}
	defer func() { _ = unix.Close(fd) }()
	if err := l.enforceCap(dirFd, n); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return l.fail(LocalLogRuleLock, err)
	}
	w, err := localLogWrite(fd, line)
	if err != nil {
		return l.fail(LocalLogRuleWrite, err)
	}
	if int64(w) != n {
		return l.fail(LocalLogRuleWrite, nil)
	}
	return nil
}

// openDir walks l.dir from "/" without following a link, creating missing components 0700, and
// returns a read descriptor of the directory once it is owned by the user and private.
func (l *LocalLog) openDir() (int, error) {
	fd, err := unix.Open("/", otlpDirFlags, 0)
	if err != nil {
		return -1, l.fail(LocalLogRuleUnwritable, err)
	}
	parts := strings.Split(strings.TrimPrefix(l.dir, "/"), "/")
	for i, el := range parts {
		access := otlpDirFlags
		if i == len(parts)-1 {
			// The directory itself is read (listed) and locked, which O_PATH does not allow.
			access = unix.O_RDONLY
		}
		next, err := fspath.OpenChildDir(fd, el, fspath.ChildDirOptions{Mode: 0o700, Access: access})
		_ = unix.Close(fd)
		if err != nil {
			return -1, l.walkError(err)
		}
		fd = next
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, l.fail(LocalLogRuleUnwritable, err)
	}
	if rule := localLogOwnerRule(&st); rule != "" {
		_ = unix.Close(fd)
		return -1, l.fail(rule, nil)
	}
	return fd, nil
}

// walkError maps an fspath walk failure to a LocalLogError.
func (l *LocalLog) walkError(err error) error {
	var r *fspath.RefusedError
	var op *fspath.OpError
	switch {
	case errors.As(err, &r) && r.Kind == fspath.ChildSymlink:
		return l.fail(LocalLogRuleSymlink, nil)
	case errors.As(err, &r) && r.Kind == fspath.ChildChanged:
		return l.fail(LocalLogRuleChanged, nil)
	case errors.As(err, &r):
		return l.fail(LocalLogRuleNotDirectory, nil)
	case errors.As(err, &op):
		return l.fail(LocalLogRuleUnwritable, op.Err)
	}
	return l.fail(LocalLogRuleUnwritable, nil)
}

// localLogOwnerRule returns the owner or mode rule st breaks, or "".
func localLogOwnerRule(st *unix.Stat_t) string {
	if int64(st.Uid) != int64(localLogUID()) {
		return LocalLogRuleOwner
	}
	if st.Mode&0o077 != 0 {
		return LocalLogRuleMode
	}
	return ""
}

// lock takes the directory's exclusive advisory lock, polling while another writer holds it, for
// at most localLogLockWait and never past ctx.
func (l *LocalLog) lock(ctx context.Context, dirFd int) error {
	deadline := time.Now().Add(localLogLockWait)
	poll := localLogLockPoll
	for {
		if ctx.Err() != nil {
			return l.fail(LocalLogRuleLock, nil)
		}
		err := unix.Flock(dirFd, unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK):
			return l.fail(LocalLogRuleUnwritable, err)
		}
		if time.Now().After(deadline) {
			return l.fail(LocalLogRuleLock, nil)
		}
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return l.fail(LocalLogRuleLock, nil)
		case <-t.C:
		}
		poll = min(2*poll, localLogLockPollMax)
	}
}

// openActive opens (creating 0600) the active file name for appending without following a link
// and returns it with its size once it is a regular file owned by the user and private.
func (l *LocalLog) openActive(dirFd int, name string) (int, int64, error) {
	fd, err := unix.Openat(dirFd, name, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.ELOOP) {
		return -1, 0, l.fail(LocalLogRuleSymlink, nil)
	}
	if err != nil {
		return -1, 0, l.fail(LocalLogRuleUnwritable, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, 0, l.fail(LocalLogRuleUnwritable, err)
	}
	rule := localLogOwnerRule(&st)
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		rule = LocalLogRuleNotRegular
	}
	if rule != "" {
		_ = unix.Close(fd)
		return -1, 0, l.fail(rule, nil)
	}
	return fd, st.Size, nil
}

// rotate renames the active file to a fresh rotated name. An active file another process already
// renamed away is not an error.
func (l *LocalLog) rotate(dirFd int, signal, active string) error {
	for range 8 {
		var suffix [4]byte
		if _, err := localLogRandomRead(suffix[:]); err != nil {
			return l.fail(LocalLogRuleUnwritable, err)
		}
		name := fmt.Sprintf("%s-%s-%s.jsonl", signal, localLogNow().UTC().Format("20060102T150405Z"), hex.EncodeToString(suffix[:]))
		// Reserve the name under the directory lock before renaming, so a random
		// suffix collision cannot overwrite an older segment (on Linux or macOS).
		fd, err := unix.Openat(dirFd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return l.fail(LocalLogRuleUnwritable, err)
		}
		_ = unix.Close(fd)
		if err := unix.Renameat(dirFd, active, dirFd, name); err != nil {
			_ = unix.Unlinkat(dirFd, name, 0)
			if !errors.Is(err, unix.ENOENT) {
				return l.fail(LocalLogRuleUnwritable, err)
			}
		}
		return nil
	}
	return l.fail(LocalLogRuleUnwritable, unix.EEXIST)
}

// localLogFile is one *.jsonl entry of the directory.
type localLogFile struct {
	name, stamp string
	size        int64
}

// enforceCap deletes rotated files oldest first (by name timestamp, then name) until every
// *.jsonl in the directory plus pending bytes fits the cap. Active and foreign files count but
// are never deleted; a file that vanishes is skipped.
func (l *LocalLog) enforceCap(dirFd int, pending int64) error {
	total, rotated, err := l.scan(dirFd)
	if err != nil {
		return err
	}
	slices.SortFunc(rotated, func(a, b localLogFile) int {
		if c := strings.Compare(a.stamp, b.stamp); c != 0 {
			return c
		}
		return strings.Compare(a.name, b.name)
	})
	for _, f := range rotated {
		if total+pending <= l.maxBytes {
			break
		}
		if err := unix.Unlinkat(dirFd, f.name, 0); err == nil || errors.Is(err, unix.ENOENT) {
			total -= f.size
		}
	}
	if total+pending > l.maxBytes {
		return l.fail(LocalLogRuleCap, nil)
	}
	return nil
}

// scan sums the size of every regular *.jsonl in the directory and lists the rotated ones.
func (l *LocalLog) scan(dirFd int) (int64, []localLogFile, error) {
	dup, err := unix.Dup(dirFd)
	if err != nil {
		return 0, nil, l.fail(LocalLogRuleUnwritable, err)
	}
	unix.CloseOnExec(dup)
	d := os.NewFile(uintptr(dup), l.dir)
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return 0, nil, l.fail(LocalLogRuleUnwritable, errors.Unwrap(err))
	}
	var total int64
	var rotated []localLogFile
	for _, name := range names {
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		var st unix.Stat_t
		if unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		total += st.Size
		if m := localLogRotated.FindStringSubmatch(name); m != nil {
			rotated = append(rotated, localLogFile{name: name, stamp: m[2], size: st.Size})
		}
	}
	return total, rotated, nil
}
