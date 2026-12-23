package install

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// State is the verdict on one asset.
type State string

const (
	// Matches: present and byte-identical to the payload.
	Matches State = "matches"
	// Modified: present at an expected path but not identical, or not a regular file,
	// or reached through a symlinked directory.
	Modified State = "modified"
	// Missing: expected by the payload, absent on disk (including when a path
	// component is not a directory, or the harness directory is not resolved).
	Missing State = "missing"
	// Unexpected: present in a payload root but not carried by the payload, or a
	// generated adapter (it carries the marker) that the payload no longer renders.
	Unexpected State = "unexpected"
)

// Asset is one judged path. Path is payload-relative and "/"-separated. Detail is "" except
// "not a regular file" (Modified or Unexpected for a non-regular file), "not a directory"
// (Unexpected for a non-directory sitting where a directory root belongs), "symlink"
// (Unexpected for a symlink sitting where a directory root belongs, or for a directory
// root reached through a symlinked directory below the destination root; it is not
// followed), "too deep" (Unexpected for a directory more than maxWalkDepth levels below
// its walked payload root; it is not opened), "symlink in path" (see detailSymlinkInPath),
// "not a directory in path" (see detailNotDirInPath) and "harness directory not resolved"
// (see detailHarnessUnresolved).
type Asset struct {
	Path   string
	State  State
	Detail string
}

// Counts tallies assets per state.
type Counts struct{ Matches, Modified, Missing, Unexpected int }

// Report is the result of verifying one Target.
type Report struct {
	Target Target
	Assets []Asset
	// LegacyUserCore lists, as absolute paths, the files of the legacy
	// home-root user core (~/.lotan/{skills,scripts,...}, see LegacyUserCore)
	// still present beside a user Target that carries the user render: each is
	// a DetailLegacyUserCore finding. It never changes Clean, which judges the
	// install itself.
	LegacyUserCore []string
}

// Counts tallies the report's assets by state.
func (r Report) Counts() Counts {
	var c Counts
	for _, a := range r.Assets {
		switch a.State {
		case Matches:
			c.Matches++
		case Modified:
			c.Modified++
		case Missing:
			c.Missing++
		case Unexpected:
			c.Unexpected++
		}
	}
	return c
}

// Clean is true only when Assets is non-empty and every asset Matches.
func (r Report) Clean() bool {
	if len(r.Assets) == 0 {
		return false
	}
	for _, a := range r.Assets {
		if a.State != Matches {
			return false
		}
	}
	return true
}

const formulasRoot = archive.FormulasRoot

// detailSymlinkInPath is the Asset.Detail of a Modified entry when a directory
// between its destination root and itself is a symlink; the link is not followed.
const detailSymlinkInPath = "symlink in path"

// detailNotDirInPath is the Asset.Detail of a Missing entry when a component
// between its destination root and itself exists but is neither a directory
// nor a symlink: the entry cannot exist there, and Reconcile refuses to write it.
const detailNotDirInPath = "not a directory in path"

// detailHarnessUnresolved is the Asset.Detail of a Missing harness entry whose
// harness user directory was never resolved; it is neither read nor written.
const detailHarnessUnresolved = "harness directory not resolved"

// Asset.Detail values for an Unexpected directory: a root that is not a plain
// directory, or a subdirectory more than maxWalkDepth levels below its payload
// root, which is not opened.
const (
	detailSymlink      = "symlink"
	detailNotDirectory = "not a directory"
	detailTooDeep      = "too deep"
)

func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// Verify judges every payload entry in t, every unexpected file under the
// payload's directory roots, and, in the repo scope, every marker-bearing
// adapter file this payload no longer renders (obsoleteAdapters), each at its
// Target.Path. A harness root is judged
// only inside its own destination directory; nothing else under a harness
// user directory is read. No symlink in any path component below the
// destination root (the scope root, or a harness user directory) is followed:
// these are exactly the components Reconcile refuses to write through. The
// destination root itself is the resolved root and may be reached through a
// symlink. Verify is strictly read-only.
func Verify(t Target, entries []archive.Entry) (Report, error) {
	return verifyWith(t, entries, -1)
}

// verifyWith is Verify with the legacy Lotan state read relative to piFD, the
// locked Pi destination descriptor, instead of reopening the Pi pathname. A
// negative piFD inspects the resolved Pi path with a read-only no-follow walk.
func verifyWith(t Target, entries []archive.Entry, piFD int) (Report, error) {
	if len(entries) == 0 {
		return Report{}, errors.New("payload carries no entries")
	}
	expected := make(map[string]archive.Entry, len(entries))
	for _, e := range entries {
		expected[e.Path] = e
	}
	var assets []Asset
	tracking := formulaTracking{root: t.Root}
	for _, e := range entries {
		a, err := judgeExpected(t, e, &tracking)
		if err != nil {
			return Report{}, err
		}
		assets = append(assets, a)
	}
	roots := payloadRoots()
	for _, r := range roots {
		if archive.IsFileRoot(r) {
			continue
		}
		extra, err := unexpectedUnder(t, r, expected, &tracking)
		if err != nil {
			return Report{}, err
		}
		assets = append(assets, extra...)
	}
	if t.Scope == ScopeUser && !slices.Contains(roots, adapters.UserPiAgentsRoot) {
		extra, err := unexpectedUnder(t, adapters.UserPiAgentsRoot, expected, &tracking)
		if err != nil {
			return Report{}, err
		}
		assets = append(assets, extra...)
	}
	obsolete, err := obsoleteAdapters(t, entries, expected)
	if err != nil {
		return Report{}, err
	}
	assets = append(assets, obsolete...)
	legacy, err := legacyPersonas(t, entries)
	if err != nil {
		return Report{}, err
	}
	assets = append(assets, legacy...)
	if t.Scope == ScopeUser {
		for _, e := range entries {
			if isLotanEntry(e.Path) {
				var state legacyState
				var err error
				if piFD >= 0 {
					state, err = classifyLegacyLotanFD(piFD)
				} else {
					state, err = classifyLegacyLotan(t.Harness.Pi)
				}
				if err != nil {
					return Report{}, err
				}
				if state == legacyApproved || state == legacyUnsafe {
					detail := legacyConflict
					if state == legacyApproved {
						detail = legacyRecoverable
					}
					assets = append(assets, Asset{Path: legacyLotanPath, State: Modified, Detail: detail})
				}
				break
			}
		}
	}
	sort.Slice(assets, func(i, j int) bool { return assets[i].Path < assets[j].Path })
	rep := Report{Target: t, Assets: assets}
	if home := t.legacyHome(); home != "" {
		if rep.LegacyUserCore, err = LegacyUserCore(home); err != nil {
			return Report{}, err
		}
	}
	return rep, nil
}

// dirAt is a directory reached below a destination root without following a
// link. fd is an open directory descriptor, or unix.AT_FDCWD while still AT the
// destination root, which is never opened (it may be search-only) and is named
// by base.
type dirAt struct {
	fd   int
	base string
}

// name is c as the path argument of an *at call relative to d.fd.
func (d dirAt) name(c string) string {
	if d.fd == unix.AT_FDCWD {
		return filepath.Join(d.base, c)
	}
	return c
}

func (d dirAt) close() {
	if d.fd != unix.AT_FDCWD {
		_ = unix.Close(d.fd)
	}
}

type walkResult int

const (
	walkOK      walkResult = iota // the directory was reached
	walkAbsent                    // a component is missing (or ENOTDIR from a non-directory above the walk)
	walkSymlink                   // a component is a symlink; it was not followed
	walkNotDir                    // a component exists but is neither a directory nor a symlink
)

const openDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// dirKind classifies what sits at a directory path: the outcome of
// openDirNoFollow, or of kindOf for a stat mode.
type dirKind int

const (
	dirInvalid   dirKind = iota // no classification: the result that accompanies an error
	dirDirectory                // a directory (from openDirNoFollow: opened, and the caller owns fd)
	dirAbsent                   // nothing there (ENOENT, or ENOTDIR from a non-directory above it)
	dirSymlink                  // a symlink; it was not followed
	dirNotDir                   // neither a directory nor a symlink
)

// maxWalkDepth bounds how many directory levels below a payload root
// walk opens: one fd is held per open level, so an unbounded chain
// would exhaust the process's descriptors.
const maxWalkDepth = 64

// openDirNoFollow opens the directory name relative to dirFd (the path name when
// dirFd is unix.AT_FDCWD) read-only without following a symlink. fd is -1 unless
// kind is dirDirectory; err is a real failure (returned unwrapped, with kind
// dirInvalid; callers add the path).
func openDirNoFollow(dirFd int, name string) (fd int, kind dirKind, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if absent(err) {
			return -1, dirAbsent, nil
		}
		return -1, dirInvalid, err
	}
	if k := kindOf(uint32(st.Mode)); k != dirDirectory { //nolint:unconvert // uint16 on darwin, uint32 on linux
		return -1, k, nil
	}
	fd, err = unix.Openat(dirFd, name, openDir, 0)
	if err == nil {
		return fd, dirDirectory, nil
	}
	k, ferr := openDirFailure(dirFd, name, err)
	if k == dirDirectory {
		// ENOTDIR, yet a directory on the re-stat: the path was swapped back between
		// the open and the re-stat, so the ENOTDIR was stale. Retry the open once; a
		// second contradiction returns that ENOTDIR as an error rather than guess.
		// Only a concurrent swap reaches this, so no test drives it deterministically.
		if fd, err = unix.Openat(dirFd, name, openDir, 0); err == nil {
			return fd, dirDirectory, nil
		}
		if k, ferr = openDirFailure(dirFd, name, err); k == dirDirectory {
			return -1, dirInvalid, err
		}
	}
	return -1, k, ferr
}

// kindOf classifies a stat mode: a directory is dirDirectory, a symlink dirSymlink,
// anything else dirNotDir.
func kindOf(mode uint32) dirKind {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return dirDirectory
	case unix.S_IFLNK:
		return dirSymlink
	}
	return dirNotDir
}

// openDirFailure classifies a failed no-follow directory Openat. Linux reports
// ENOTDIR, not ELOOP, for O_DIRECTORY|O_NOFOLLOW on a symlink, so ENOTDIR is
// re-checked with AT_SYMLINK_NOFOLLOW: a symlink swapped in after the Fstatat is
// a symlink, not absent. dirDirectory means the re-stat found a directory, so the
// ENOTDIR was stale and the caller may retry the open; it never means opened.
// A real failure is returned with dirInvalid.
func openDirFailure(dirFd int, name string, err error) (dirKind, error) {
	switch {
	case errors.Is(err, unix.ELOOP):
		return dirSymlink, nil
	case errors.Is(err, unix.ENOENT):
		return dirAbsent, nil
	case errors.Is(err, unix.ENOTDIR):
		var st unix.Stat_t
		if serr := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); serr != nil {
			if absent(serr) {
				return dirAbsent, nil
			}
			return dirInvalid, serr
		}
		return kindOf(uint32(st.Mode)), nil //nolint:unconvert // uint16 on darwin, uint32 on linux
	}
	return dirInvalid, err
}

// walkNoFollow descends dirs below the destination root dest, never following a
// symlink. The caller closes the returned dirAt only on walkOK.
func walkNoFollow(dest string, dirs []string) (dirAt, walkResult, error) {
	cur := dirAt{fd: unix.AT_FDCWD, base: dest}
	for _, c := range dirs {
		fd, kind, err := openDirNoFollow(cur.fd, cur.name(c))
		cur.close()
		switch {
		case err != nil:
			return dirAt{}, 0, err
		case kind == dirAbsent:
			return dirAt{}, walkAbsent, nil
		case kind == dirNotDir:
			return dirAt{}, walkNotDir, nil
		case kind == dirSymlink:
			return dirAt{}, walkSymlink, nil
		}
		cur = dirAt{fd: fd}
	}
	return cur, walkOK, nil
}

// splitRel splits a destination-relative path into its directories and leaf.
func splitRel(rel string) (dirs []string, name string) {
	comps := strings.Split(rel, "/")
	return comps[:len(comps)-1], comps[len(comps)-1]
}

// judgeEntry decides the state of one payload entry on disk. No symlink below
// the destination root is followed; the full path is used only in error text.
func judgeEntry(t Target, e archive.Entry) (Asset, error) {
	dest, rel := t.Split(e.Path)
	if dest == "" { // a harness entry whose directory was never resolved
		return Asset{Path: e.Path, State: Missing, Detail: detailHarnessUnresolved}, nil
	}
	p := t.Path(e.Path)
	dirs, name := splitRel(rel)
	d, res, err := walkNoFollow(dest, dirs)
	switch {
	case err != nil:
		return Asset{}, fmt.Errorf("%s: %w", p, err)
	case res == walkAbsent:
		return Asset{Path: e.Path, State: Missing}, nil
	case res == walkSymlink:
		return Asset{Path: e.Path, State: Modified, Detail: detailSymlinkInPath}, nil
	case res == walkNotDir:
		return Asset{Path: e.Path, State: Missing, Detail: detailNotDirInPath}, nil
	}
	defer d.close()
	return judgeLeaf(d, name, p, e)
}

// judgeLeaf judges the payload entry e, named name in the directory d, without
// following a symlink. p is the full path, used only in error text.
func judgeLeaf(d dirAt, name, p string, e archive.Entry) (_ Asset, err error) {
	var st unix.Stat_t
	if err := unix.Fstatat(d.fd, d.name(name), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if absent(err) {
			return Asset{Path: e.Path, State: Missing}, nil
		}
		return Asset{}, fmt.Errorf("%s: %w", p, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return Asset{Path: e.Path, State: Modified, Detail: detailNotRegular}, nil
	}
	// O_NONBLOCK: a FIFO swapped in after the Fstatat must not block the open;
	// judgeContent re-checks IsRegular on the opened file.
	fd, err := unix.Openat(d.fd, d.name(name), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ELOOP):
		return Asset{Path: e.Path, State: Modified, Detail: detailNotRegular}, nil
	case errors.Is(err, unix.ENOENT):
		return Asset{Path: e.Path, State: Missing}, nil
	case err != nil:
		return Asset{}, fmt.Errorf("%s: %w", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	defer func() { err = errors.Join(err, f.Close()) }()
	return judgeContent(f, p, e)
}

// judgeContent hashes the opened file f and compares it with the payload entry
// e. p is the full path, used only in error text.
func judgeContent(f *os.File, p string, e archive.Entry) (Asset, error) {
	info, err := f.Stat()
	if err != nil {
		return Asset{}, fmt.Errorf("%s: %w", p, err)
	}
	if !info.Mode().IsRegular() {
		return Asset{Path: e.Path, State: Modified, Detail: detailNotRegular}, nil
	}
	if info.Size() != int64(len(e.Content)) { // a size mismatch cannot match; skip hashing an arbitrarily large file
		return Asset{Path: e.Path, State: Modified}, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return Asset{}, fmt.Errorf("%s: %w", p, err)
	}
	if hex.EncodeToString(h.Sum(nil)) == payload.Digest(e) {
		return Asset{Path: e.Path, State: Matches}, nil
	}
	return Asset{Path: e.Path, State: Modified}, nil
}

// unexpectedUnder lists files under the directory root r that the payload does
// not carry. No symlink below the destination root is followed: a root that is
// a symlink, or sits behind a symlinked directory, is one Unexpected asset
// ("symlink") and is not walked, so a link to a large or foreign tree cannot
// make verify walk it.
func unexpectedUnder(t Target, root string, expected map[string]archive.Entry, tracking *formulaTracking) ([]Asset, error) {
	dest, rel := t.Split(root)
	if dest == "" { // a harness root whose directory was never resolved
		return nil, nil
	}
	dir := t.Path(root)
	dirs, name := splitRel(rel)
	d, res, err := walkNoFollow(dest, dirs)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %w", dir, err)
	case res == walkAbsent, res == walkNotDir:
		return nil, nil
	case res == walkSymlink:
		return []Asset{{Path: root, State: Unexpected, Detail: detailSymlink}}, nil
	}
	defer d.close()
	fd, detail, err := openRoot(d, name, dir)
	switch {
	case err != nil:
		return nil, err
	case detail != "":
		return []Asset{{Path: root, State: Unexpected, Detail: detail}}, nil
	case fd < 0:
		return nil, nil
	}
	w := unexpectedWalk{root: root, expected: expected}
	if root == formulasRoot && t.Scope == ScopeRepo {
		w.formulas = tracking
	}
	out, err := w.walk(fd, "", 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return out, nil
}

// openRoot opens the root directory name in d without following a symlink. It
// returns the open fd, which the caller owns; or fd -1 with a non-empty detail
// when the root is itself an Unexpected asset ("symlink" or "not a directory");
// or fd -1 with an empty detail when it is absent. dir is the full path, used
// only in error text.
func openRoot(d dirAt, name, dir string) (fd int, detail string, err error) {
	fd, kind, err := openDirNoFollow(d.fd, d.name(name))
	switch {
	case err != nil:
		return -1, "", fmt.Errorf("%s: %w", dir, err)
	case kind == dirAbsent:
		return -1, "", nil
	case kind == dirSymlink:
		return -1, detailSymlink, nil
	case kind == dirNotDir:
		return -1, detailNotDirectory, nil
	}
	return fd, "", nil
}

// unexpectedWalk holds the state that stays fixed across one walk for
// unexpected files: the walked root and the payload entries that are expected.
type unexpectedWalk struct {
	root     string
	expected map[string]archive.Entry
	formulas *formulaTracking
}

// walk lists the unexpected files under the directory fd (which it
// owns and closes), which is w.root + "/" + prefix. Subdirectories are opened
// relative to fd with O_NOFOLLOW; a symlink is a non-regular file, not a
// directory to descend into. depth is how many levels fd is below the walked
// root (the root is 0); a directory deeper than maxWalkDepth is reported, not opened.
func (w unexpectedWalk) walk(fd int, prefix string, depth int) (_ []Asset, err error) {
	root, expected := w.root, w.expected
	f := os.NewFile(uintptr(fd), root)
	defer func() { err = errors.Join(err, f.Close()) }()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name() < ents[j].Name() })
	var out []Asset
	for _, ent := range ents {
		r := prefix + ent.Name()
		if ent.IsDir() {
			if archive.IsSkippedDir(ent.Name()) || archive.IsSkillTestPath(root+"/"+r) {
				continue
			}
			if depth+1 > maxWalkDepth {
				out = append(out, Asset{Path: root + "/" + r, State: Unexpected, Detail: detailTooDeep})
				continue
			}
			more, handled, err := w.descend(fd, ent.Name(), r, depth+1)
			if err != nil {
				return nil, err
			}
			if handled {
				out = append(out, more...)
				continue
			}
		}
		if w.formulas != nil && ent.Type().IsRegular() {
			rel := root + "/" + r
			if _, carried := expected[rel]; !carried {
				a, handled, err := w.formulas.unexpected(fd, ent.Name(), rel)
				if err != nil {
					return nil, err
				}
				if handled {
					if a.State != "" {
						out = append(out, a)
					}
					continue
				}
			}
		}
		if a, ok := unexpectedAsset(root, r, !ent.Type().IsRegular(), expected); ok {
			out = append(out, a)
		}
	}
	return out, nil
}

// descend walks the subdirectory name of the directory fd, which is
// w.root + "/" + r, opening it with O_NOFOLLOW. handled is false when the
// subdirectory was swapped for a link or file mid-walk, so the caller treats
// it as a non-regular file; it is true when the walk ran, or, with no assets,
// when the subdirectory vanished.
func (w unexpectedWalk) descend(fd int, name, r string, depth int) (out []Asset, handled bool, err error) {
	sub, kind, err := openDirNoFollow(fd, name)
	switch {
	case err != nil:
		return nil, false, err
	case kind == dirAbsent:
		return nil, true, nil
	case kind != dirDirectory:
		return nil, false, nil
	}
	out, err = w.walk(sub, r+"/", depth)
	return out, true, err
}

// unexpectedAsset reports root + "/" + r as an Unexpected asset unless the
// payload carries it or it is a non-formula under the formulas root.
func unexpectedAsset(root, r string, nonRegular bool, expected map[string]archive.Entry) (Asset, bool) {
	rel := root + "/" + r
	if _, ok := expected[rel]; ok {
		return Asset{}, false
	}
	if root == formulasRoot && !archive.IsCoreFormula(path.Base(rel)) {
		return Asset{}, false
	}
	a := Asset{Path: rel, State: Unexpected}
	if nonRegular {
		a.Detail = detailNotRegular
	}
	return a, true
}

// Shadowed lists payload formulas that also exist (in any form) in the
// repo-local scope while verifying the user scope: bd loads the repo copy
// first. Informational only; callers must never fold it into a State.
func Shadowed(user, repo Target, entries []archive.Entry) ([]string, error) {
	if filepath.Clean(user.Root) == filepath.Clean(repo.Root) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Path, formulasRoot+"/") {
			continue
		}
		_, err := os.Lstat(repo.Path(e.Path))
		switch {
		case err == nil:
			out = append(out, e.Path)
		case absent(err):
		default:
			return nil, fmt.Errorf("%s: %w", repo.Path(e.Path), err)
		}
	}
	sort.Strings(out)
	return out, nil
}
