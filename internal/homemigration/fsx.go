// Descriptor-relative filesystem primitives: no-follow opens, the tree walk
// that both previews and stages a tree, removal of a stage this package made,
// and the live-lock probe.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package homemigration

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// ident is a filesystem object's identity: device and inode.
type ident struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func (i ident) zero() bool { return i.Dev == 0 && i.Ino == 0 }

func identOf(st *unix.Stat_t) ident { return ident{Dev: uint64(st.Dev), Ino: st.Ino} } //nolint:unconvert // Dev is int32 on darwin

// ownerUID is the owner every migrated object must have; a variable so a test can stand in a
// foreign owner without root.
var ownerUID = os.Geteuid

func unsafePath(display, reason string) error {
	return fmt.Errorf("%w: %s: %s", fspath.ErrUnsafePrivatePath, display, reason)
}

// lstatAt stats name inside dirFd without following a final symlink; ok=false means absent.
func lstatAt(dirFd int, name string) (st unix.Stat_t, ok bool, err error) {
	err = unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return st, false, nil
	}
	return st, err == nil, err
}

// identAt is the identity of name inside dirFd (no-follow); ok=false when absent.
func identAt(dirFd int, name string) (ident, bool, error) {
	st, ok, err := lstatAt(dirFd, name)
	if err != nil || !ok {
		return ident{}, ok, err
	}
	return identOf(&st), true, nil
}

// openDirAt opens name inside dirFd as a directory without following a link.
func openDirAt(dirFd int, name string) (int, error) {
	return unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openAbsDir opens the absolute, clean path one component at a time from the root with no-follow
// directory opens, so a symlink at any component is refused. ok=false (with a nil error) means a
// component does not exist.
func openAbsDir(p string) (fd int, ok bool, err error) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return -1, false, fmt.Errorf("homemigration: %s is not an absolute, clean path", p)
	}
	cur, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, false, fmt.Errorf("homemigration: cannot open the filesystem root: %w", err)
	}
	for _, component := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if component == "" {
			continue
		}
		next, oerr := openDirAt(cur, component)
		_ = unix.Close(cur)
		switch {
		case errors.Is(oerr, unix.ENOENT):
			return -1, false, nil
		case errors.Is(oerr, unix.ELOOP), errors.Is(oerr, unix.ENOTDIR):
			return -1, false, unsafePath(p, "a component is a symbolic link or not a directory")
		case oerr != nil:
			return -1, false, fmt.Errorf("homemigration: open %s: %w", p, oerr)
		}
		cur = next
	}
	return cur, true, nil
}

// listNames returns the sorted entry names of the directory fd refers to, leaving fd open.
func listNames(fd int) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "dir")
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// maxTreeEntries bounds a walk so a pathological tree is refused rather than walked forever.
const maxTreeEntries = 1 << 18

// walker previews or stages one tree. With dst < 0 it only inspects; otherwise every entry is
// recreated below dst with its permission bits and modification time.
type walker struct {
	tree     string // "home", "config" or "state"
	display  string // the source root, for messages
	dev      uint64
	entries  int
	files    int
	dirs     int
	bytes    int64
	warnings []string
}

// walk inspects (dst < 0) or copies the directory srcFd (relative path rel) into dst. Every
// object must be a directory or regular file owned by this user on the tree's own device; a
// symbolic link, a FIFO or device, a foreign-owned object or a mount point is refused. A socket
// is skipped with a warning: it belongs to a process that must already be stopped.
func (w *walker) walk(srcFd int, rel string, dst int) error {
	names, err := listNames(srcFd)
	if err != nil {
		return fmt.Errorf("homemigration: cannot list %s: %w", w.where(rel), err)
	}
	for _, name := range names {
		childRel := path.Join(rel, name)
		where := w.where(childRel)
		if w.entries++; w.entries > maxTreeEntries {
			return fmt.Errorf("homemigration: %s has more than %d entries; refusing to migrate it", w.display, maxTreeEntries)
		}
		st, ok, err := lstatAt(srcFd, name)
		if err != nil || !ok {
			return fmt.Errorf("homemigration: cannot examine %s (it changed during the walk?): %v", where, err)
		}
		kind := uint32(st.Mode) & unix.S_IFMT
		switch {
		case kind == unix.S_IFLNK:
			return unsafePath(where, "a symbolic link")
		case uint64(st.Dev) != w.dev: //nolint:unconvert // Dev is int32 on darwin
			return fmt.Errorf("homemigration: %s is a mount point or on another filesystem; refusing to migrate across it", where)
		case int(st.Uid) != ownerUID():
			return unsafePath(where, "owned by another user")
		}
		switch kind {
		case unix.S_IFDIR:
			if err := w.walkDir(srcFd, name, childRel, dst, &st); err != nil {
				return err
			}
		case unix.S_IFREG:
			if err := w.copyFile(srcFd, name, childRel, dst, &st); err != nil {
				return err
			}
		case unix.S_IFSOCK:
			w.warn("%s is a socket and is not carried over", where)
		default:
			return unsafePath(where, "a special file")
		}
	}
	return nil
}

func (w *walker) where(rel string) string {
	if rel == "" {
		return w.display
	}
	return w.display + "/" + rel
}

func (w *walker) warn(format string, a ...any) {
	w.warnings = append(w.warnings, fmt.Sprintf(format, a...))
}

func (w *walker) walkDir(srcFd int, name, rel string, dst int, st *unix.Stat_t) error {
	sub, err := openDirAt(srcFd, name)
	if err != nil {
		return fmt.Errorf("homemigration: cannot open %s: %w", w.where(rel), err)
	}
	defer func() { _ = unix.Close(sub) }()
	var got unix.Stat_t
	if err := unix.Fstat(sub, &got); err != nil || identOf(&got) != identOf(st) {
		return fmt.Errorf("homemigration: %s changed during the walk", w.where(rel))
	}
	w.dirs++
	if dst < 0 {
		return w.walk(sub, rel, -1)
	}
	if err := unix.Mkdirat(dst, name, 0o700); err != nil {
		return fmt.Errorf("homemigration: cannot create the staged %s: %w", rel, err)
	}
	dsub, err := openDirAt(dst, name)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dsub) }()
	if err := w.walk(sub, rel, dsub); err != nil {
		return err
	}
	if err := unix.Fchmod(dsub, uint32(st.Mode)&0o777); err != nil {
		return err
	}
	return unix.Fsync(dsub)
}

// copyFile copies the regular file name to a new file of the same permissions and modification
// time in dst (or, with dst < 0, only counts it). It also applies the per-file staging rules:
// SHACHAR_TELEMETRY_* keys in the config tree's otlp.env become LOTAN_TELEMETRY_*, and a
// config.toml naming ~/.shachar earns a warning (user TOML is never rewritten).
func (w *walker) copyFile(srcFd int, name, rel string, dst int, st *unix.Stat_t) error {
	w.files++
	w.bytes += st.Size
	upgrade := w.tree == treeConfig && rel == otlpFileName
	scanTOML := name == "config.toml"
	if dst < 0 && !upgrade && !scanTOML {
		return nil
	}
	fd, err := unix.Openat(srcFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("homemigration: cannot open %s: %w", w.where(rel), err)
	}
	src := os.NewFile(uintptr(fd), name)
	defer func() { _ = src.Close() }()
	var got unix.Stat_t
	if err := unix.Fstat(fd, &got); err != nil || identOf(&got) != identOf(st) {
		return fmt.Errorf("homemigration: %s changed during the walk", w.where(rel))
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		return err
	}
	var content io.Reader = src
	if upgrade || scanTOML {
		data, err := io.ReadAll(src)
		if err != nil {
			return fmt.Errorf("homemigration: cannot read %s: %w", w.where(rel), err)
		}
		if scanTOML && (bytes.Contains(data, []byte("~/.shachar")) || bytes.Contains(data, []byte("/.shachar/"))) {
			w.warn("%s names ~/.shachar; update it to ~/.lotan by hand (it is copied unchanged)", w.where(rel))
		}
		if upgrade {
			if data, err = upgradeOTLP(data); err != nil {
				return fmt.Errorf("homemigration: %s: %w", w.where(rel), err)
			}
		}
		content = bytes.NewReader(data)
	}
	if dst < 0 {
		return nil
	}
	out, err := unix.Openat(dst, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("homemigration: cannot create the staged %s: %w", rel, err)
	}
	f := os.NewFile(uintptr(out), name)
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(f, content); err != nil {
		return fmt.Errorf("homemigration: cannot copy %s: %w", w.where(rel), err)
	}
	if err := unix.Fchmod(out, uint32(st.Mode)&0o777); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	times := []unix.Timespec{st.Atim, st.Mtim}
	_ = unix.UtimesNanoAt(dst, name, times, unix.AT_SYMLINK_NOFOLLOW)
	return nil
}

// Telemetry key spellings in otlp.env.
const (
	legacyTelemetryPrefix = "SHACHAR_TELEMETRY_"
	lotanTelemetryPrefix  = "LOTAN_TELEMETRY_"
)

// upgradeOTLP rewrites every SHACHAR_TELEMETRY_<X>= line of an otlp.env to LOTAN_TELEMETRY_<X>=,
// leaving every other byte as it was. A key the file already spells both ways is refused (the
// telemetry reader refuses that file too). Values are never part of an error.
func upgradeOTLP(data []byte) ([]byte, error) {
	var out bytes.Buffer
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), len(data)+1)
	sc.Split(scanLinesKeepEOL)
	for sc.Scan() {
		line := sc.Text()
		if rest, ok := strings.CutPrefix(line, legacyTelemetryPrefix); ok && strings.Contains(rest, "=") {
			line = lotanTelemetryPrefix + rest
		}
		if key, _, ok := strings.Cut(line, "="); ok && strings.HasPrefix(key, lotanTelemetryPrefix) {
			if seen[key] {
				return nil, fmt.Errorf("it sets %s under both the %s and %s spellings; remove one and run the migration again",
					strings.TrimPrefix(key, lotanTelemetryPrefix), legacyTelemetryPrefix, lotanTelemetryPrefix)
			}
			seen[key] = true
		}
		out.WriteString(line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// scanLinesKeepEOL splits after each "\n", keeping it, so the rewrite preserves the file byte for
// byte apart from the renamed keys.
func scanLinesKeepEOL(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// removeOwnTree deletes the directory name inside dirFd and everything below it after confirming
// it is the directory with identity want (any directory when want is zero). It is used only on a
// stage this package created under a transaction-unique name, never on originals, and refuses
// anything but directories and regular files.
func removeOwnTree(dirFd int, name string, want ident) error {
	fd, err := openDirAt(dirFd, name)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || (!want.zero() && identOf(&st) != want) {
		_ = unix.Close(fd)
		return fmt.Errorf("%s is not the recorded staging directory", name)
	}
	err = removeContents(fd)
	_ = unix.Close(fd)
	if err != nil {
		return err
	}
	return unix.Unlinkat(dirFd, name, unix.AT_REMOVEDIR)
}

func removeContents(dirFd int) error {
	names, err := listNames(dirFd)
	if err != nil {
		return err
	}
	for _, name := range names {
		st, ok, err := lstatAt(dirFd, name)
		if err != nil || !ok {
			return fmt.Errorf("cannot examine %s: %v", name, err)
		}
		switch uint32(st.Mode) & unix.S_IFMT {
		case unix.S_IFDIR:
			if err := removeOwnTree(dirFd, name, identOf(&st)); err != nil {
				return err
			}
		case unix.S_IFREG:
			if err := unix.Unlinkat(dirFd, name, 0); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%q is not a file or directory this migration made", name)
		}
	}
	return nil
}

// Lock files whose holders must all be stopped before a private home moves: the usage lease
// and hub autostart lock at the root, and each repository's conductor lock in its state
// directory (loop.lock; scheduler.lock is also honoured).
var (
	rootLockNames  = []string{"usage.lock", "hub-server.lock"}
	stateLockNames = []string{"loop.lock", "scheduler.lock"}
	keyedDirNames  = []string{"repos", "dirs"}
)

// openStateDir opens <key>/state inside kfd, following no link at either component.
func openStateDir(kfd int, key string) (int, bool) {
	dfd, err := openDirAt(kfd, key)
	if err != nil {
		return -1, false
	}
	defer func() { _ = unix.Close(dfd) }()
	sfd, err := openDirAt(dfd, "state")
	return sfd, err == nil
}

// heldLocks is a set of flocks this process holds on a private home's lock files.
type heldLocks struct{ fds []int }

func (h *heldLocks) release() {
	for _, fd := range h.fds {
		_ = unix.Close(fd)
	}
	h.fds = nil
}

// lockTree takes a non-blocking exclusive flock on every lock file present in the private home
// rootName inside parentFd, keeping each until release. It returns the display paths of the
// locks another process holds; nothing is created.
func (h *heldLocks) lockTree(parentFd int, rootName, display string) (held []string, err error) {
	root, err := openDirAt(parentFd, rootName)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return nil, unsafePath(display, "a symbolic link or not a directory")
	case err != nil:
		return nil, fmt.Errorf("homemigration: open %s: %w", display, err)
	}
	defer func() { _ = unix.Close(root) }()
	try := func(dirFd int, name, shown string) error {
		fd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		switch {
		case errors.Is(err, unix.ENOENT):
			return nil
		case errors.Is(err, unix.ELOOP):
			return unsafePath(shown, "a symbolic link")
		case err != nil:
			return fmt.Errorf("homemigration: open %s: %w", shown, err)
		}
		if ferr := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); ferr != nil {
			_ = unix.Close(fd)
			if errors.Is(ferr, unix.EWOULDBLOCK) {
				held = append(held, shown)
				return nil
			}
			return fmt.Errorf("homemigration: lock %s: %w", shown, ferr)
		}
		h.fds = append(h.fds, fd)
		return nil
	}
	for _, name := range rootLockNames {
		if err := try(root, name, display+"/"+name); err != nil {
			return held, err
		}
	}
	for _, keyed := range keyedDirNames {
		kfd, err := openDirAt(root, keyed)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return held, unsafePath(display+"/"+keyed, "not a directory, or a symbolic link")
		}
		keys, err := listNames(kfd)
		if err != nil {
			_ = unix.Close(kfd)
			return held, err
		}
		for _, key := range keys {
			shown := display + "/" + keyed + "/" + key + "/state"
			sfd, ok := openStateDir(kfd, key)
			if !ok {
				continue // not a repository directory with a state directory; the walk refuses links
			}
			for _, name := range stateLockNames {
				if err = try(sfd, name, shown+"/"+name); err != nil {
					break
				}
			}
			_ = unix.Close(sfd)
			if err != nil {
				_ = unix.Close(kfd)
				return held, err
			}
		}
		_ = unix.Close(kfd)
	}
	return held, nil
}
