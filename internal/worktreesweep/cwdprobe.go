package worktreesweep

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// liveProcRoot is the real process directory. A probe pointed anywhere else
// is a test override and always reads the /proc layout.
const liveProcRoot = "/proc"

// procRoot is the directory the probe reads process state from. It is a
// variable so tests can point it at a fake tree.
var procRoot = liveProcRoot

// readlinkCwd reads one <root>/<pid>/cwd link. It is a variable so tests can
// inject the permission failure a non-dumpable process returns, which a
// fixture cannot produce when the tests run as root.
var readlinkCwd = os.Readlink

// exitLooks and exitWait bound how long the probe waits for a process with a
// live status but no cwd to finish exiting.
const (
	exitLooks = 10
	exitWait  = 10 * time.Millisecond
)

// busyPaths returns the set of working directories of the running processes
// on this platform (see busyPathsAt in the per-platform files).
func busyPaths() (map[string]bool, error) {
	return busyPathsAt(procRoot)
}

// procScan configures scanProc. selfCheck, when set, lets a same-uid
// process whose cwd fails with a permission error be skipped, but only once
// selfCheck succeeds: it proves the probe can read its own cwd, so the
// failure is that one process's (non-dumpable or confined), not a broken
// /proc. A nil selfCheck keeps every such failure fatal.
type procScan struct {
	selfCheck func() error
}

// scanProc reads the <root>/<pid>/cwd symlink of every numeric entry.
//
// A cwd that cannot be read is skipped only when the process is provably not
// a threat to a tree: its status file is gone (it exited), its State is Z
// (a zombie holds no cwd), both its real and effective uid differ from ours
// (another user's process), or — with a selfCheck that passes — the cwd
// read failed with a permission error while its status parses. Everything
// else, including a status that cannot be read or parsed and a same-uid
// process whose cwd stays missing, is an error, so the caller can treat the
// whole probe as "every tree in use". The uids come from the status file's
// Uid: line, never from the ownership of the /proc entry, which a
// non-dumpable process of the same user shows as root.
func scanProc(root string, scan procScan) (map[string]bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}
	self := os.Getuid()
	busy := make(map[string]bool)
	var selfErr error
	selfChecked := false
	for _, entry := range entries {
		pid := entry.Name()
		if !isPid(pid) {
			continue
		}
		cwd, info, err, probeErr := readProcess(root, pid, self)
		if err == nil {
			busy[filepath.Clean(cwd)] = true
			continue
		}
		if probeErr != nil {
			return nil, fmt.Errorf("pid %s: cwd unreadable (%v): %w", pid, err, probeErr)
		}
		if info.skip(self) {
			continue
		}
		if !errors.Is(err, fs.ErrPermission) || scan.selfCheck == nil {
			return nil, fmt.Errorf("pid %s: read cwd: %w", pid, err)
		}
		if !selfChecked {
			selfErr, selfChecked = scan.selfCheck(), true
		}
		if selfErr != nil {
			return nil, fmt.Errorf("pid %s: read cwd: %w (and this process's own cwd could not be read: %v)", pid, err, selfErr)
		}
	}
	return busy, nil
}

// readProcess reads <root>/<pid>/cwd and, when that fails, the process's
// status. The kernel drops an exiting process's cwd just before it marks the
// process a zombie, so a missing cwd on a live status is looked at again, up
// to exitLooks times, until the process is gone, a zombie or readable.
func readProcess(root, pid string, self int) (cwd string, info procStatus, cwdErr, statusErr error) {
	for look := 1; ; look++ {
		if cwd, cwdErr = readlinkCwd(filepath.Join(root, pid, "cwd")); cwdErr == nil {
			return cwd, procStatus{}, nil, nil
		}
		info, statusErr = readStatus(root, pid)
		if statusErr != nil || info.skip(self) || !errors.Is(cwdErr, fs.ErrNotExist) || look == exitLooks {
			return "", info, cwdErr, statusErr
		}
		time.Sleep(exitWait)
	}
}

// isPid reports whether name is a non-empty run of ASCII digits.
func isPid(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// procStatus is what the probe reads from a /proc/<pid>/status file. exited
// is set when the file is gone.
type procStatus struct {
	exited          bool
	state           string
	realUID, effUID int
}

// skip reports whether a process with this status may be left out of the
// busy set whatever its cwd read said: it exited, is a zombie, or belongs to
// another user.
func (s procStatus) skip(self int) bool {
	return s.exited || s.state == "Z" || (s.realUID != self && s.effUID != self)
}

// readStatus reads <root>/<pid>/status. It errors when the status cannot be
// read or parsed; a missing file, or ESRCH from one whose process went away
// after the open, is an exited process.
func readStatus(root, pid string) (procStatus, error) {
	data, err := os.ReadFile(filepath.Join(root, pid, "status"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return procStatus{exited: true}, nil
	}
	if err != nil {
		return procStatus{}, fmt.Errorf("read status: %w", err)
	}
	state, realUID, effUID, err := parseStatus(data)
	if err != nil {
		return procStatus{}, err
	}
	return procStatus{state: state, realUID: realUID, effUID: effUID}, nil
}

// parseStatus extracts the State letter and the real and effective uid from
// the contents of a /proc/<pid>/status file. It errors when either line is
// missing or malformed.
func parseStatus(data []byte) (state string, realUID, effUID int, err error) {
	var haveState, haveUID bool
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		switch key {
		case "State":
			if len(fields) == 0 {
				return "", 0, 0, errors.New("parse status: empty State line")
			}
			state, haveState = fields[0], true
		case "Uid":
			if realUID, effUID, err = parseUIDs(line, fields); err != nil {
				return "", 0, 0, err
			}
			haveUID = true
		}
	}
	if !haveState {
		return "", 0, 0, errors.New("parse status: no State line")
	}
	if !haveUID {
		return "", 0, 0, errors.New("parse status: no Uid line")
	}
	return state, realUID, effUID, nil
}

// parseUIDs reads the real and effective uid from the fields of a Uid: line.
func parseUIDs(line string, fields []string) (realUID, effUID int, err error) {
	if len(fields) < 2 {
		return 0, 0, fmt.Errorf("parse status: short Uid line %q", line)
	}
	if realUID, err = strconv.Atoi(fields[0]); err != nil {
		return 0, 0, fmt.Errorf("parse status: Uid line %q: %w", line, err)
	}
	if effUID, err = strconv.Atoi(fields[1]); err != nil {
		return 0, 0, fmt.Errorf("parse status: Uid line %q: %w", line, err)
	}
	return realUID, effUID, nil
}

// parseLsofCwd reads the output of `lsof -F pn -d cwd`: a p<pid> line opens
// each process and an n<path> line names its cwd; any other field line is
// ignored. It errors on empty output, a malformed pid, a name before any
// pid, or output that does not list selfPid with a cwd — the proof that the
// listing saw this user's processes at all.
func parseLsofCwd(out []byte, selfPid int) (map[string]bool, error) {
	busy := map[string]bool{}
	pid := -1
	sawSelf := false
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.Atoi(line[1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("lsof: malformed pid line %q", line)
			}
			pid = n
		case 'n':
			if pid < 0 {
				return nil, fmt.Errorf("lsof: name line %q before any pid", line)
			}
			path := line[1:]
			if !filepath.IsAbs(path) {
				continue
			}
			busy[filepath.Clean(path)] = true
			if pid == selfPid {
				sawSelf = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("lsof: reading output: %w", err)
	}
	if len(busy) == 0 {
		return nil, errors.New("lsof listed no process cwd")
	}
	if !sawSelf {
		return nil, fmt.Errorf("lsof did not list this process's own cwd (pid %d)", selfPid)
	}
	return busy, nil
}

// inUse reports whether any path in busy is tree or lies under it. The
// comparison is by path component on cleaned paths, so /a/tree2 is not under
// /a/tree.
func inUse(busy map[string]bool, tree string) bool {
	tree = filepath.Clean(tree)
	prefix := tree
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	for path := range busy {
		path = filepath.Clean(path)
		if path == tree || strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
