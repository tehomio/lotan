package worktreesweep

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procRoot is the directory the probe reads process state from. It is a
// variable so tests can point it at a fake tree.
var procRoot = "/proc"

// busyPaths returns the set of working directories of the running processes,
// read from the <procRoot>/<pid>/cwd symlink of every numeric entry.
//
// A cwd that cannot be read is skipped only when the process is provably not
// a threat to a tree: its status file is gone (it exited), its State is Z
// (a zombie holds no cwd), or both its real and effective uid differ from
// ours (another user's process). Everything else, including a status that
// cannot be read or parsed and a same-uid process whose cwd fails, is an
// error, so the caller can treat the whole probe as "every tree in use".
// The uids come from the status file's Uid: line, never from the ownership of
// the /proc entry, which a non-dumpable process of the same user shows as root.
func busyPaths() (map[string]bool, error) {
	return busyPathsAt(procRoot)
}

func busyPathsAt(root string) (map[string]bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}
	self := os.Getuid()
	busy := make(map[string]bool)
	for _, entry := range entries {
		pid := entry.Name()
		if !isPid(pid) {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(root, pid, "cwd"))
		if err == nil {
			busy[filepath.Clean(cwd)] = true
			continue
		}
		skip, probeErr := skippable(root, pid, self)
		if probeErr != nil {
			return nil, fmt.Errorf("pid %s: cwd unreadable (%v): %w", pid, err, probeErr)
		}
		if !skip {
			return nil, fmt.Errorf("pid %s: read cwd: %w", pid, err)
		}
	}
	return busy, nil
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

// skippable decides, from <procRoot>/<pid>/status, whether a process whose
// cwd could not be read may be left out of the busy set. It errors when the
// status cannot be read or parsed.
func skippable(root, pid string, self int) (bool, error) {
	data, err := os.ReadFile(filepath.Join(root, pid, "status"))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read status: %w", err)
	}
	state, realUID, effUID, err := parseStatus(data)
	if err != nil {
		return false, err
	}
	if state == "Z" {
		return true, nil
	}
	return realUID != self && effUID != self, nil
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
