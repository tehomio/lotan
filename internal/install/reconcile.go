package install

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// Refusal is one payload entry Reconcile would not write, and why. Path is
// payload-relative and "/"-separated.
type Refusal struct {
	Path   string
	Reason string
}

// ReconcileReport is the outcome of one Reconcile.
type ReconcileReport struct {
	Target    Target
	Installed bool     // false only from Reconcile: no payload entry was present before; nothing written
	Written   []string // payload paths written, sorted
	Retired   []string // generated Pi personas and agy agents removed from their old paths, and obsolete marker-bearing user-scope files (retireObsolete) removed, sorted
	// LegacyRetired are the legacy home-root user core files removed
	// (RetireLegacyUserCore), absolute and sorted; only a user Target that
	// carries the user render retires them.
	LegacyRetired []string
	Removed       []string  // retired managed overlay formulas removed, sorted
	Refused       []Refusal // sorted by Path
	Unexpected    []string  // paths Verify judged Unexpected, left in place, sorted
	After         Report    // Verify(t, entries) after writing; zero Report when !Installed
}

// OK is true when nothing was refused.
func (r ReconcileReport) OK() bool { return len(r.Refused) == 0 }

const (
	detailNotRegular = "not a regular file" // Asset.Detail for a non-regular leaf (see verify.go)
	reasonNotRegular = "not a regular file; left in place"
	reasonSymlinkFmt = "%s is a symlink; refusing to write through it"
	reasonNotDirFmt  = "%s is not a directory"
	reasonChangedFmt = "%s changed during the walk; refusing to write through it"
	reasonNotOwned   = "lacks the generated-adapter marker, so it is not shachar-owned; left in place"

	reasonHarnessUnresolved    = "the harness user directory is not resolved; not written"
	reasonHarnessUnresolvedFmt = "the harness user directory is not resolved (%s); not written"
)

// Unwritable reports whether Reconcile and Install are certain to refuse a's
// path rather than write it, as judged by Verify: a Modified asset that is not a
// regular file, or one reached through a symlinked directory ("symlink in
// path"); or a Missing asset behind a component that is not a directory ("not a
// directory in path"), or whose harness directory is not resolved. writeAssets
// refuses the first without touching disk; writeSplit refuses the rest, the path
// cases by its no-follow walk, whose reason names the component. init's plan
// lists these as refusals rather than overwrites or creates. A refusal that only
// the write itself discovers (a harness user directory that is, or sits behind,
// a symlink or non-directory, or a path swapped mid-run) is not predicted.
func Unwritable(a Asset) bool {
	switch a.State {
	case Modified:
		return a.Detail == detailNotRegular || a.Detail == detailSymlinkInPath || a.Detail == legacyConflict || a.Detail == legacyPersonaBlocked
	case Missing:
		return a.Detail == detailNotDirInPath || a.Detail == detailHarnessUnresolved
	}
	return false
}

// Reconcile brings an existing install of the payload in t up to date: every
// entry Missing or Modified is (re)written; local modifications to
// shachar-owned assets are overwritten. A rendered harness adapter (an entry
// outside payload.Roots() and outside every harness prefix) is shachar-owned
// only while the file on disk carries a generated-adapter marker: a Modified
// adapter path holding a file without it (a consumer's own
// .agents/agents/architect.md, say) is refused and left in place, never
// overwritten (bead tevel-m9zu6.193). It never installs a scope from
// nothing (when no payload entry under payload.Roots() is present it writes and
// creates nothing and reports Installed false). Unexpected files are listed
// and left in place. A generated Pi persona at the legacy path is removed
// only after its replacement matches; an unowned old slot blocks reconciliation.
//
// A harness entry (IsHarnessPath) is written below its harness user
// directory instead (Target.Split); only a user-scope Target has one, and an
// entry whose directory is unresolved is refused, never written. That
// directory, and every directory below it down to the entry, is created with
// mode 0700 when missing, through no symlink. Harness entries never count
// toward Installed.
//
// It refuses to write through a symlink or non-directory in any path
// component below the scope root (bead tevel-g0xvi.8 comment / tevel-jeb8i),
// and refuses a leaf that is not a regular file. The walk is fd-relative with
// O_NOFOLLOW, so a component swapped for a link mid-run is refused too. Each
// file is written to an exclusive temp file in its directory, fsynced, then
// renamed over the target, so a reader never sees a torn asset. The root
// itself may be reached through a symlink: it is the resolved scope root.
func Reconcile(t Target, entries []archive.Entry) (ReconcileReport, error) {
	return reconcile(t, entries, false)
}

// Install installs the payload into t: exactly Reconcile's writes and refusals
// (Missing and Modified entries are written, local modifications to
// shachar-owned assets are overwritten, Unexpected files are listed and left
// in place, generated legacy Pi personas are retired, and no symlink or non-directory in any
// path component below the root is written through), except that it also
// installs a scope from nothing, and that it overwrites a Modified adapter path
// whether or not the file carries the generated marker (init shows such a file
// as an overwrite and asks first). It never creates t.Root itself (a root that
// does not exist is an error), except the user core root of a user Target from
// ResolveTarget, which it creates private (0700). The report's Installed is always true.
func Install(t Target, entries []archive.Entry) (ReconcileReport, error) {
	return reconcile(t, entries, true)
}

// ensureUserCoreRoot creates the user core root of a user Target that
// carries the user render (ResolveTarget: ~/.lotan/user-assets) when it does
// not exist yet, as a private (0700) directory inside the private root. Every
// other Target root, and an existing one, is left alone.
func ensureUserCoreRoot(t Target) error {
	if t.legacyHome() == "" {
		return nil
	}
	if _, err := os.Lstat(t.Root); !errors.Is(err, fs.ErrNotExist) {
		return nil // present (or unreadable: the walk reports it)
	}
	if err := CheckCoreRoot(t.Root); err != nil {
		return err
	}
	return fspath.EnsurePrivateDir(t.Root)
}

// reconcileHook is called at fixed points of a reconcile so a test can change
// the destination between them; nothing outside a test reassigns it.
var reconcileHook = func(stage string) {}

// reconcile writes the plan; fresh installs from nothing and overwrites
// unmarked adapters (Install).
func reconcile(t Target, entries []archive.Entry, fresh bool) (ReconcileReport, error) {
	gated := !fresh
	if fresh {
		if err := ensureUserCoreRoot(t); err != nil {
			return ReconcileReport{}, err
		}
	}
	byPath := make(map[string]archive.Entry, len(entries))
	for _, e := range entries {
		byPath[e.Path] = e
	}
	var (
		before     Report
		unexpected []string
		installed  bool
		err        error
	)
	if gated {
		before, err = Verify(t, entries)
		if err != nil {
			return ReconcileReport{}, err
		}
		unexpected, installed = scanBefore(before, byPath)
		if !installed {
			return ReconcileReport{
				Target: t, Unexpected: unexpected,
				Written: []string{}, Refused: []Refusal{},
			}, nil
		}
	}

	roots := &rootFds{t: t}
	piFD, refusal, err := lockLotanDestination(roots, entries)
	if err != nil {
		return ReconcileReport{}, err
	}
	roots.lockFD, roots.lotanRefusal = piFD, refusal
	if piFD >= 0 {
		defer func() { _ = unix.Close(piFD) }()
		// Another writer may have completed a transition while we waited.
		before, err = verifyWith(t, entries, piFD)
		if err != nil {
			return ReconcileReport{}, err
		}
		unexpected, installed = scanBefore(before, byPath)
		if !installed && gated {
			return ReconcileReport{Target: t, Unexpected: unexpected, Written: []string{}, Refused: []Refusal{}}, nil
		}
	} else if !gated {
		before, err = Verify(t, entries)
		if err != nil {
			return ReconcileReport{}, err
		}
		unexpected, _ = scanBefore(before, byPath)
	}
	rep := ReconcileReport{
		Target: t, Installed: true, Unexpected: unexpected,
		Written: []string{}, Refused: []Refusal{},
	}
	return applyReconcile(roots, entries, byPath, before, rep, fresh)
}

// lockLotanDestination serializes Lotan writers against the resolved Pi
// destination, not the scope record (multiple homes may share it). A refusal
// returns no descriptor and prevents later writes through an unlocked reopen.
func lockLotanDestination(roots *rootFds, entries []archive.Entry) (int, string, error) {
	pi := roots.t.Harness.Pi
	if pi == "" || !hasLotanEntry(entries) {
		return -1, "", nil
	}
	fd, refusal, err := openHarnessRoot(pi, roots.mustExist())
	if err != nil || refusal != "" {
		return -1, refusal, err
	}
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		_ = unix.Close(fd)
		return -1, "", err
	}
	reconcileHook("locked")
	same, err := sameDir(pi, fd)
	if err == nil && same {
		return fd, "", nil
	}
	_ = unix.Close(fd)
	if err != nil {
		return -1, "", err
	}
	return -1, fmt.Sprintf(reasonDestChangedFmt, pi), nil
}

func applyReconcile(roots *rootFds, entries []archive.Entry, byPath map[string]archive.Entry, before Report, rep ReconcileReport, fresh bool) (ReconcileReport, error) {
	reconcileHook("planned")
	// Pi gives legacy slots priority: never install beneath an unowned one.
	for _, asset := range before.Assets {
		if asset.Detail == legacyPersonaBlocked {
			rep.Refused = append(rep.Refused, Refusal{Path: asset.Path, Reason: asset.Detail})
		}
	}
	if !rep.OK() {
		rep.After = before
		return rep, nil
	}

	before, err := prepareLegacyLotan(roots, entries, before, &rep)
	if err != nil {
		return ReconcileReport{}, err
	}
	if !rep.OK() {
		rep.After = before
		return rep, nil
	}

	if err := roots.openScope(); err != nil {
		return ReconcileReport{}, err
	}
	defer roots.close()
	if err := writeAssets(roots, before, byPath, !fresh, &rep); err != nil {
		return ReconcileReport{}, err
	}
	return finishReconcile(roots.t, entries, byPath, before, rep, fresh)
}

// prepareLegacyLotan never enables a second copy until the approved legacy
// root is safely saved. Refresh the plan after retirement, and refuse if the
// old root still appears in it.
func prepareLegacyLotan(roots *rootFds, entries []archive.Entry, before Report, rep *ReconcileReport) (Report, error) {
	idx := slices.IndexFunc(before.Assets, func(a Asset) bool { return a.Path == legacyLotanPath && a.State == Modified })
	if idx < 0 {
		return before, nil
	}
	a := before.Assets[idx]
	if a.Detail == legacyRecoverable && roots.lockFD >= 0 {
		stable := func() (bool, error) { return sameDir(roots.t.Harness.Pi, roots.lockFD) }
		retired, err := retireLegacy(roots.lockFD, stable)
		if err != nil {
			return Report{}, err
		}
		if retired {
			before, err = Verify(roots.t, entries)
			if err != nil {
				return Report{}, err
			}
			if !slices.ContainsFunc(before.Assets, func(a Asset) bool { return a.Path == legacyLotanPath }) {
				return before, nil
			}
		}
	}
	rep.Refused = append(rep.Refused, Refusal{Path: legacyLotanPath, Reason: legacyConflict})
	return before, nil
}

func finishReconcile(t Target, entries []archive.Entry, byPath map[string]archive.Entry, before Report, rep ReconcileReport, fresh bool) (ReconcileReport, error) {
	if err := retireLegacyPersonas(t, before, byPath, &rep); err != nil {
		return ReconcileReport{}, err
	}
	if err := retireLegacyAgyAgents(t, before, byPath, nil, &rep); err != nil {
		return ReconcileReport{}, err
	}
	if err := retireObsolete(t, before, &rep); err != nil {
		return ReconcileReport{}, err
	}
	if home := t.legacyHome(); home != "" {
		es, err := payload.Entries()
		if err != nil {
			return ReconcileReport{}, err
		}
		legacy, err := RetireLegacyUserCore(home, es)
		if err != nil {
			return ReconcileReport{}, err
		}
		rep.LegacyRetired = legacy.Removed
	}
	after, err := Verify(t, entries)
	if err != nil {
		return ReconcileReport{}, err
	}
	rep.After = after
	for _, a := range after.Assets {
		if a.IsLegacyPersona() && !slices.ContainsFunc(rep.Refused, func(r Refusal) bool { return r.Path == a.Path }) {
			rep.Refused = append(rep.Refused, Refusal{Path: a.Path, Reason: "legacy Pi persona still present after reconciliation"})
		}
	}
	sort.Strings(rep.Written)
	sort.Strings(rep.Retired)
	sort.Slice(rep.Refused, func(i, j int) bool { return rep.Refused[i].Path < rep.Refused[j].Path })
	return rep, nil
}

func (r *rootFds) openScope() error {
	rootFd, err := unix.Open(r.t.Root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("%s: %w", r.t.Root, err)
	}
	r.fds = map[string]int{r.t.Root: rootFd}
	if r.lockFD < 0 {
		return nil
	}
	// rootFds owns its descriptors; retain the lock descriptor independently.
	// Pi entries are written through the locked descriptor itself.
	dup, err := unix.Dup(r.lockFD)
	if err != nil {
		r.close()
		return err
	}
	if old, ok := r.fds[r.t.Harness.Pi]; ok {
		_ = unix.Close(old) // the scope root is the Pi destination: use the locked descriptor
	}
	r.fds[r.t.Harness.Pi] = dup
	return nil
}

// scanBefore lists the Unexpected paths (sorted) and reports whether any payload
// entry under payload.Roots() was already present (Matches or Modified). An
// entry outside the roots (a rendered harness adapter) or under a harness
// prefix (installed outside the scope root, in a harness user directory) never makes a scope
// count as installed.
func scanBefore(before Report, byPath map[string]archive.Entry) (unexpected []string, installed bool) {
	unexpected = []string{}
	for _, a := range before.Assets {
		if a.State == Unexpected {
			unexpected = append(unexpected, a.Path)
			continue
		}
		if entry, ok := byPath[a.Path]; ok && !IsOverlayFormula(entry) && inPayloadRoots(a.Path) && (a.State == Matches || a.State == Modified) {
			installed = true
		}
	}
	sort.Strings(unexpected)
	return unexpected, installed
}

// inPayloadRoots reports whether p is a payload file root or lies strictly
// beneath a payload directory root, and is not a harness path: only such
// entries decide whether a scope is already installed.
func inPayloadRoots(p string) bool {
	return !IsHarnessPath(p) && archive.UnderRoot(payloadRoots(), p)
}

// rootFds opens each destination root (the scope root, or a harness user
// directory) once, on first use, and keeps the descriptor for every later
// entry below it.
type rootFds struct {
	t       Target
	fds     map[string]int
	refused map[string]string // a harness root that could not be opened, and why
	// lockFD is the locked Pi destination descriptor, or -1 when the destination
	// lock is not held; lotanRefusal says why. A Lotan entry is written only
	// through a held lock whose pathname still names that descriptor.
	lockFD       int
	lotanRefusal string
}

const (
	reasonDestChangedFmt = "the harness user directory %s changed while it was locked; Lotan not written"
	reasonLotanNoLock    = "the harness user directory lock is not held; Lotan not written"
)

func hasLotanEntry(entries []archive.Entry) bool {
	for _, e := range entries {
		if isLotanEntry(e.Path) {
			return true
		}
	}
	return false
}

// lotanGate is the reason a Lotan entry must not be written now, or "": the
// Pi destination lock must be held and its pathname must still name the locked
// directory at the moment of the write.
func (r *rootFds) lotanGate() (string, error) {
	switch {
	case r.t.Harness.Pi == "":
		return "", nil // writeSplit refuses an unresolved directory
	case r.lotanRefusal != "":
		return r.lotanRefusal, nil
	case r.lockFD < 0:
		return reasonLotanNoLock, nil
	}
	same, err := sameDir(r.t.Harness.Pi, r.lockFD)
	if err != nil || same {
		return "", err
	}
	return fmt.Sprintf(reasonDestChangedFmt, r.t.Harness.Pi), nil
}

// open returns the descriptor for root, or a refusal. The scope root is
// opened up front by reconcile (it may be reached through a symlink: it is the
// resolved scope root) and never created; a harness root is created 0700 and
// walked from "/" without following any link.
func (r *rootFds) open(root string) (fd int, refusal string, err error) {
	if cached, ok := r.fds[root]; ok {
		return cached, "", nil
	}
	if reason, ok := r.refused[root]; ok {
		return -1, reason, nil
	}
	fd, refusal, err = openHarnessRoot(root, r.mustExist())
	if err != nil {
		return -1, "", fmt.Errorf("%s: %w", root, err)
	}
	if refusal != "" {
		if r.refused == nil {
			r.refused = map[string]string{}
		}
		r.refused[root] = refusal
		return -1, refusal, nil
	}
	r.fds[root] = fd
	return fd, "", nil
}

// mustExist lists the directories openHarnessRoot may pass through but never
// create: this scope's root and the user scope's root (the home directory
// Resolve recorded on the Target).
func (r *rootFds) mustExist() []string {
	keep := []string{filepath.Clean(r.t.Root)}
	if r.t.Harness.Home != "" {
		keep = append(keep, r.t.Harness.Home)
	}
	return keep
}

func (r *rootFds) close() {
	for _, fd := range r.fds {
		_ = unix.Close(fd)
	}
}

// writeAssets (re)writes every Missing or Modified payload asset into rep.
// With ownedOnly, a Modified adapter path whose file lacks the generated
// marker is refused instead (see Reconcile).
func writeAssets(roots *rootFds, before Report, byPath map[string]archive.Entry, ownedOnly bool, rep *ReconcileReport) error {
	t := roots.t
	dirtyDirs := make(map[string]struct{})
	var writeErr error
	for _, a := range before.Assets {
		e, ok := byPath[a.Path]
		if !ok || (a.State != Missing && a.State != Modified) {
			continue
		}
		reason, err := preWriteRefusal(t, a, ownedOnly)
		if err == nil && reason == "" {
			reason, err = writeSplit(roots, e)
		}
		switch {
		case err != nil:
			writeErr = fmt.Errorf("%s: %w", t.Path(a.Path), err)
		case reason != "":
			rep.Refused = append(rep.Refused, Refusal{Path: a.Path, Reason: reason})
		default:
			rep.Written = append(rep.Written, a.Path)
			if p := t.Path(a.Path); p != "" {
				dirtyDirs[filepath.Dir(p)] = struct{}{}
			}
		}
		if writeErr != nil {
			break
		}
	}
	return errors.Join(writeErr, syncDirtyDirs(dirtyDirs))
}

// preWriteRefusal is the reason a Missing or Modified asset a is refused
// before any write, or "": a Modified leaf that is not a regular file, and,
// with ownedOnly, a Modified rendered adapter whose file lacks the generated
// marker. A Modified asset with another Detail (a symlink in its path) is left
// to writeEntry, which refuses it on its own.
func preWriteRefusal(t Target, a Asset, ownedOnly bool) (string, error) {
	switch {
	case a.State != Modified:
		return "", nil
	case a.Detail == detailNotRegular:
		return reasonNotRegular, nil
	case !ownedOnly || a.Detail != "" || !isAdapterPath(a.Path):
		return "", nil
	}
	owned, err := carriesMarker(t.Path(a.Path))
	if err != nil || owned {
		return "", err
	}
	return reasonNotOwned, nil
}

// isAdapterPath reports whether p is a rendered harness adapter: an entry that
// lies outside payload.Roots() and outside every harness prefix.
func isAdapterPath(p string) bool { return !IsHarnessPath(p) && !inPayloadRoots(p) }

// carriesMarker reports whether the regular file at p holds a generated-adapter
// marker (adapters.HasGeneratedMarker). The leaf is opened without following a
// symlink and without blocking on a FIFO; a file that is gone, or is no longer
// a regular file, reads as not carrying it (it is then refused, never written
// over).
func carriesMarker(p string) (_ bool, err error) {
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return false, nil
	case err != nil:
		return false, err
	}
	f := os.NewFile(uintptr(fd), p)
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	return adapters.HasGeneratedMarker(b), nil
}

// writeSplit writes e below its destination root (Target.place).
func writeSplit(roots *rootFds, e archive.Entry) (refusal string, err error) {
	pl := roots.t.place(e.Path)
	if pl.root == "" {
		return unresolvedReason(pl.cause), nil
	}
	if isLotanEntry(e.Path) {
		if reason, err := roots.lotanGate(); err != nil || reason != "" {
			return reason, err
		}
	}
	rootFd, refusal, err := roots.open(pl.root)
	if err != nil || refusal != "" {
		return refusal, err
	}
	marker := ""
	if roots.t.Scope == ScopeRepo && IsOverlayFormula(e) {
		marker = formulaMarker(e.Path)
	}
	return writeEntry(rootFd, pl, e.Content, marker)
}

// unresolvedReason is the refusal for a harness entry whose directory was never
// resolved, naming the cause when Resolve recorded one.
func unresolvedReason(cause string) string {
	if cause == "" {
		return reasonHarnessUnresolved
	}
	return fmt.Sprintf(reasonHarnessUnresolvedFmt, cause)
}

// writeEntry writes content at pl.rel ("/"-separated) below rootFd without
// following any link, creating missing directories with pl.mode. pl.prefix
// plus the path below rootFd is the payload-relative path refusals name. A
// non-empty refusal means nothing was written for a policy reason; err is a
// real failure.
func writeEntry(rootFd int, pl placement, content []byte, marker string) (refusal string, err error) {
	dirs, name := splitRel(pl.rel)

	dirFd := rootFd
	defer func() {
		if dirFd != rootFd {
			_ = unix.Close(dirFd)
		}
	}()
	for i, c := range dirs {
		next, refusal, err := openChildDir(dirFd, c, pl.prefix+strings.Join(dirs[:i+1], "/"), pl.mode)
		if err != nil || refusal != "" {
			return refusal, err
		}
		if dirFd != rootFd {
			_ = unix.Close(dirFd)
		}
		dirFd = next
	}

	perm := uint32(archive.EntryMode)
	var st unix.Stat_t
	switch err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG:
		return reasonNotRegular, nil
	case err == nil:
		if marker != "" {
			owned, readErr := managedFormulaAt(dirFd, name, formulaMarker(pl.prefix+pl.rel))
			if readErr != nil {
				return "", readErr
			}
			if !owned {
				return reasonNotOwned, nil
			}
		}
		// Keep an existing file's mode (e.g. an executable script stays
		// 0o755) but never carry group/other write bits into the rewrite.
		perm = uint32(st.Mode) & 0o777 &^ 0o022
	case !errors.Is(err, unix.ENOENT):
		return "", err
	}
	return "", fspath.WriteFileAt(dirFd, name, content, fspath.WriteOptions{
		Perm: perm, Temp: fspath.TempName{Infix: ".shachar-tmp-"},
		Fsync: entrySync.file, DirFsync: noopDirFsync,
	})
}

func noopDirFsync(int) error { return nil }

// syncDirtyDirs fsyncs each directory in dirs once after a batch of atomic
// renames, matching fspath.WriteFileAt's directory durability semantics without
// repeating an fsync on the same directory for every file in it.
func syncDirtyDirs(dirs map[string]struct{}) error {
	fn := entrySync.dir
	if fn == nil {
		fn = unix.Fsync
	}
	for dir := range dirs {
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		err = fn(fd)
		_ = unix.Close(fd)
		if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOTSUP) {
			return fmt.Errorf("sync %s: %w", dir, err)
		}
	}
	return nil
}

// entrySync is the file and directory fsync writeEntry hands fspath.WriteFileAt.
// Its zero value (both nil) is the production behaviour: fspath uses unix.Fsync
// for each. Only this package's fake family reassigns it (SkipFsyncForTests),
// so a test binary whose tests install the whole payload many times over does
// not pay two real fsyncs per file (tevel-540x7j.19).
var entrySync struct{ file, dir func(fd int) error }

// childDirOpenAt is indirected so a test can swap a component between its stat
// and its open; nothing outside a test reassigns it.
var childDirOpenAt = unix.Openat

// openChildDir opens directory name below dirFd without following links,
// creating it with mode when absent. prefix is the path a refusal names. On a
// refusal or error no fd is returned (and none leaks); the caller keeps
// ownership of dirFd. The walk itself is fspath.OpenChildDir; this maps its
// refusals to install's refusal text.
func openChildDir(dirFd int, name, prefix string, mode uint32) (fd int, refusal string, err error) {
	fd, err = fspath.OpenChildDir(dirFd, name, fspath.ChildDirOptions{Mode: mode, Access: unix.O_RDONLY, OpenAt: childDirOpenAt})
	var r *fspath.RefusedError
	var op *fspath.OpError
	switch {
	case err == nil:
		return fd, "", nil
	case errors.As(err, &r) && r.Kind == fspath.ChildSymlink:
		return -1, fmt.Sprintf(reasonSymlinkFmt, prefix), nil
	case errors.As(err, &r) && r.Kind == fspath.ChildChanged:
		return -1, fmt.Sprintf(reasonChangedFmt, prefix), nil
	case errors.As(err, &r):
		return -1, fmt.Sprintf(reasonNotDirFmt, prefix), nil
	case errors.As(err, &op):
		return -1, "", op.Err // raw errno, as before; writeAssets wraps it
	default:
		return -1, "", err
	}
}

// retireObsolete removes, in a user-scope reconcile, every file the plan
// judged Unexpected that is a generated file nothing renders any more and
// that still carries the generated marker: a private Pi wrapper below
// .lotan/pi-resources/ (legacyPiWrapperPattern), a user render output below
// RenderedPrefix, a Gemini plugin skill wrapper
// (adapters.UserGeminiSkillWrapperPath) for a skill or workflow the payload
// no longer carries, or a per-repository overlay agy agent (agy-ovl-*) whose overlay or
// repository went away. Each removed path joins rep.Retired and
// leaves rep.Unexpected. An unmarked agy-ovl-* file is never removed: it stays
// Unexpected for verify to report. No symlink is followed.
func retireObsolete(t Target, before Report, rep *ReconcileReport) error {
	if t.Scope != ScopeUser {
		return nil
	}
	for _, a := range before.Assets {
		if a.State != Unexpected || a.Detail != "" || !retirable(a.Path) {
			continue
		}
		removed, err := unlinkMarked(t, a.Path)
		if err != nil {
			return fmt.Errorf("%s: %w", t.Path(a.Path), err)
		}
		if removed {
			rep.Retired = append(rep.Retired, a.Path)
			rep.Unexpected = slices.DeleteFunc(rep.Unexpected, func(p string) bool { return p == a.Path })
		}
	}
	return nil
}

// retirable reports whether an Unexpected user-scope path is a generated file
// retireObsolete may remove once it is no longer expected.
func retirable(p string) bool {
	switch {
	case strings.HasPrefix(p, ".lotan/pi-resources/skills/"), strings.HasPrefix(p, RenderedPrefix):
		return true
	case strings.HasPrefix(p, geminiSkillsDir+"/"):
		// Only the wrapper slot <name>/SKILL.md, as a release that dropped the
		// skill left it behind; any other file there is not generated output.
		name, ok := strings.CutSuffix(strings.TrimPrefix(p, geminiSkillsDir+"/"), "/SKILL.md")
		return ok && name != "" && !strings.Contains(name, "/")
	case strings.HasPrefix(p, adapters.UserAgyOverlayPrefix):
		return !strings.Contains(strings.TrimPrefix(p, adapters.UserAgyOverlayPrefix), "/") && strings.HasSuffix(p, ".md")
	}
	return false
}

// ClearUserGeneratedAdapters removes every marker-bearing generated agent
// adapter under the user-scope Pi and Gemini agent directories
// (adapters.UserPiAgentsRoot and adapters.UserGeminiAgentsRoot), walking
// without following symlinks and leaving unmarked user files untouched.
// Rollback calls this before the restored binary's `update --assets-only` so
// generated adapters introduced by the rolled-back release do not remain as
// unexpected files when rolling back to an older binary that does not know
// about them.
func ClearUserGeneratedAdapters(t Target) error {
	if t.Scope != ScopeUser {
		return nil
	}
	empty := map[string]archive.Entry{}
	for _, root := range []string{adapters.UserPiAgentsRoot, adapters.UserGeminiAgentsRoot} {
		assets, err := unexpectedUnder(t, root, empty)
		if err != nil {
			return err
		}
		for _, a := range assets {
			if a.Detail != "" {
				continue
			}
			if _, err := unlinkMarked(t, a.Path); err != nil {
				return fmt.Errorf("%s: %w", t.Path(a.Path), err)
			}
		}
	}
	return nil
}

// unlinkMarked removes the regular file at payload path p in t when it carries
// the generated marker, walking to it without following a symlink. It reports
// whether it removed the file.
func unlinkMarked(t Target, p string) (bool, error) {
	dest, rel := t.Split(p)
	if dest == "" {
		return false, nil
	}
	dirs, name := splitRel(rel)
	d, res, err := walkNoFollow(dest, dirs)
	if err != nil || res != walkOK {
		return false, err
	}
	defer d.close()
	owned, err := markerBelow(d.fd, []string{d.name(name)})
	if err != nil || !owned {
		return false, err
	}
	if err := unix.Unlinkat(d.fd, d.name(name), 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return false, err
	}
	return true, nil
}
