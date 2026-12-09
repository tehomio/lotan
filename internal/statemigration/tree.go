// The legacy tree: a no-follow manifest of what will move, and the private
// copy of it into the stage.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/election"
)

// Names at the top of the legacy tree that the copy treats specially: the legacy config becomes
// the home-local config, and the ephemeral conductor lock is not carried into the new state.
const (
	legacyConfigName = "config.toml"
	stageConfigName  = "config.toml"
	stageStateName   = "state"
)

// maxTreeEntries bounds the manifest so a pathological tree is refused rather than walked forever.
const maxTreeEntries = 1 << 18

// treeEntry is one object of the legacy tree.
type treeEntry struct {
	rel   string
	dir   bool
	id    ident
	size  int64
	mtime int64
}

// manifest is the legacy tree as it was scanned: every object below the root, by relative path.
type manifest struct {
	entries   map[string]treeEntry
	files     int
	dirs      int
	bytes     int64
	hasConfig bool
	skipped   []string
}

// fingerprint is a digest of the manifest that changes when any object is added, removed,
// replaced, resized or rewritten.
func (m *manifest) fingerprint() string {
	keys := make([]string, 0, len(m.entries))
	for k := range m.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		e := m.entries[k]
		_, _ = fmt.Fprintf(h, "%s\x00%t\x00%d\x00%d\x00%d\x00%d\n", e.rel, e.dir, e.id.Dev, e.id.Ino, e.size, e.mtime)
	}
	_, _ = fmt.Fprintf(h, "config=%t\n", m.hasConfig)
	return hex.EncodeToString(h.Sum(nil))
}

// excludedTop reports whether a top-level name stays out of the stage's state directory.
func excludedTop(rel string) bool {
	return rel == legacyConfigName || rel == election.LockFilename
}

// scanTree builds the manifest of the tree rooted at rootFd. Everything must be a directory or a
// single-link regular file owned by this user on the root's own device: a symlink, special file,
// hardlink, foreign-owned object or mount point is refused. The top-level conductor lock is
// checked but left out of the manifest: the stopped-state proof itself may create it.
func scanTree(rootFd int, display string) (*manifest, error) {
	var rootSt unix.Stat_t
	if err := unix.Fstat(rootFd, &rootSt); err != nil {
		return nil, fmt.Errorf("%s: cannot examine: %w", display, err)
	}
	m := &manifest{entries: map[string]treeEntry{}}
	if err := scanDir(rootFd, "", display, uint64(rootSt.Dev), m); err != nil {
		return nil, err
	}
	return m, nil
}

func scanDir(dirFd int, rel, display string, dev uint64, m *manifest) error {
	names, err := listNames(dirFd)
	if err != nil {
		return fmt.Errorf("%s: cannot list %s: %w", display, relOrRoot(rel), err)
	}
	slices.Sort(names)
	for _, name := range names {
		childRel := path.Join(rel, name)
		where := display + "/" + childRel
		if len(m.entries) >= maxTreeEntries {
			return fmt.Errorf("%s: the legacy tree has more than %d entries; refusing to migrate it", display, maxTreeEntries)
		}
		st, ok, err := lstatAt(dirFd, name)
		if err != nil || !ok {
			return fmt.Errorf("%s: cannot examine (it changed during the scan?): %v", where, err)
		}
		id := identOf(&st)
		mode := uint32(st.Mode) & unix.S_IFMT
		switch {
		case id.Dev != dev:
			return fmt.Errorf("%s: is a mount point or on another filesystem; refusing to migrate across it", where)
		case int(st.Uid) != ownerUID():
			return fmt.Errorf("%s: is owned by another user; refusing to migrate it", where)
		}
		switch mode {
		case unix.S_IFDIR:
			if rel == "" && name == legacyConfigName {
				return fmt.Errorf("%s: the legacy config is not a regular file", where)
			}
			fd, err := openDirAt(dirFd, name)
			if err != nil {
				return fmt.Errorf("%s: cannot open: %w", where, err)
			}
			var got unix.Stat_t
			serr := unix.Fstat(fd, &got)
			if serr != nil || identOf(&got) != id {
				_ = unix.Close(fd)
				return fmt.Errorf("%s: changed during the scan", where)
			}
			m.entries[childRel] = treeEntry{rel: childRel, dir: true, id: id}
			m.dirs++
			err = scanDir(fd, childRel, display, dev, m)
			_ = unix.Close(fd)
			if err != nil {
				return err
			}
		case unix.S_IFREG:
			if st.Nlink != 1 {
				return fmt.Errorf("%s: has %d hard links; refusing to migrate a file with other names", where, st.Nlink)
			}
			if rel == "" && name == election.LockFilename {
				m.skipped = append(m.skipped, childRel)
				continue
			}
			size, mtime, err := regularFacts(dirFd, name, id)
			if err != nil {
				return fmt.Errorf("%s: %w", where, err)
			}
			m.entries[childRel] = treeEntry{rel: childRel, id: id, size: size, mtime: mtime}
			if rel == "" && name == legacyConfigName {
				m.hasConfig = true
			} else {
				m.files++
				m.bytes += size
			}
		default:
			return fmt.Errorf("%s: is a symlink or special file; refusing to migrate it", where)
		}
	}
	return nil
}

func relOrRoot(rel string) string {
	if rel == "" {
		return "the tree"
	}
	return rel
}

// regularFacts opens name (no-follow, non-blocking) and returns its size and modification time,
// confirming the opened object is the one that was examined.
func regularFacts(dirFd int, name string, want ident) (size, mtime int64, err error) {
	f, err := openRegularAt(dirFd, name, want)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, fmt.Errorf("cannot examine: %w", err)
	}
	return info.Size(), info.ModTime().UnixNano(), nil
}

// openRegularAt opens name read-only without following a link and requires the opened object to
// be the regular file with identity want.
func openRegularAt(dirFd int, name string, want ident) (*os.File, error) {
	fd, err := unix.Openat(dirFd, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open: %w", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || identOf(&st) != want || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, errors.New("changed while it was being examined")
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// errSourceChanged reports a legacy tree that no longer matches the manifest the operator
// approved.
var errSourceChanged = errors.New("the legacy tree changed since it was previewed; nothing was moved — stop whatever is writing to it and run the migration again")

// copier copies the legacy tree into the stage, checking every object against the manifest.
type copier struct {
	m      *manifest
	seen   int
	source string
}

// stageTree fills stageFd: the legacy config as config.toml and every other entry (except the
// conductor lock) below state/, as 0700 directories and 0600 files, each fsynced.
func (c *copier) stageTree(srcFd, stageFd int) error {
	if c.m.hasConfig {
		if err := c.copyFile(srcFd, legacyConfigName, legacyConfigName, stageFd, stageConfigName); err != nil {
			return err
		}
	}
	if _, err := mkdirPrivateAt(stageFd, stageStateName); err != nil {
		return fmt.Errorf("cannot create the staged state directory: %w", err)
	}
	stateFd, err := openDirAt(stageFd, stageStateName)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(stateFd) }()
	if err := c.copyDir(srcFd, "", stateFd, true); err != nil {
		return err
	}
	if err := unix.Fsync(stateFd); err != nil {
		return err
	}
	if err := unix.Fsync(stageFd); err != nil {
		return err
	}
	if c.seen != len(c.m.entries) {
		return errSourceChanged
	}
	return nil
}

func (c *copier) copyDir(srcFd int, rel string, dstFd int, top bool) error {
	names, err := listNames(srcFd)
	if err != nil {
		return err
	}
	slices.Sort(names)
	for _, name := range names {
		childRel := path.Join(rel, name)
		if top && excludedTop(childRel) {
			continue
		}
		want, ok := c.m.entries[childRel]
		if !ok {
			return errSourceChanged
		}
		if want.dir {
			if err := c.copySubdir(srcFd, name, childRel, dstFd, want); err != nil {
				return err
			}
			continue
		}
		if err := c.copyFile(srcFd, name, childRel, dstFd, name); err != nil {
			return err
		}
	}
	return nil
}

func (c *copier) copySubdir(srcFd int, name, rel string, dstFd int, want treeEntry) error {
	sub, err := openDirAt(srcFd, name)
	if err != nil {
		return errSourceChanged
	}
	defer func() { _ = unix.Close(sub) }()
	var st unix.Stat_t
	if err := unix.Fstat(sub, &st); err != nil || identOf(&st) != want.id {
		return errSourceChanged
	}
	c.seen++
	if _, err := mkdirPrivateAt(dstFd, name); err != nil {
		return fmt.Errorf("cannot create the staged directory %s: %w", rel, err)
	}
	dsub, err := openDirAt(dstFd, name)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dsub) }()
	if err := c.copyDir(sub, rel, dsub, false); err != nil {
		return err
	}
	return unix.Fsync(dsub)
}

// copyFile copies the regular file srcName (manifest key rel) to a new 0600 dstName, refusing if
// it does not match the manifest before and after the read.
func (c *copier) copyFile(srcFd int, srcName, rel string, dstFd int, dstName string) error {
	want, ok := c.m.entries[rel]
	if !ok || want.dir {
		return errSourceChanged
	}
	src, err := openRegularAt(srcFd, srcName, want.id)
	if err != nil {
		return errSourceChanged
	}
	defer func() { _ = src.Close() }()
	if !sameFacts(src, want) {
		return errSourceChanged
	}
	fd, err := unix.Openat(dstFd, dstName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot create the staged copy of %s: %w", rel, err)
	}
	dst := os.NewFile(uintptr(fd), dstName)
	defer func() { _ = dst.Close() }()
	if err := dst.Chmod(0o600); err != nil {
		return err
	}
	n, err := io.Copy(dst, src)
	if err != nil {
		return fmt.Errorf("cannot copy %s: %w", rel, err)
	}
	if n != want.size || !sameFacts(src, want) {
		return errSourceChanged
	}
	if err := dst.Sync(); err != nil {
		return fmt.Errorf("cannot sync the staged copy of %s: %w", rel, err)
	}
	c.seen++
	return nil
}

func sameFacts(f *os.File, want treeEntry) bool {
	info, err := f.Stat()
	return err == nil && info.Size() == want.size && info.ModTime().UnixNano() == want.mtime
}

// removeOwnTree deletes the directory name inside dirFd and everything below it, after
// confirming it is the directory with identity want. It is used only on a stage this transaction
// created and recorded, never on originals; it refuses anything but directories and regular files.
func removeOwnTree(dirFd int, name string, want ident) error {
	fd, err := openDirAt(dirFd, name)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || identOf(&st) != want {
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
			return fmt.Errorf("%s is not a file or directory this migration made", strconv.Quote(name))
		}
	}
	return nil
}
