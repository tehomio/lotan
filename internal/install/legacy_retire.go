package install

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// retireBeforeMove runs after the last pre-move identity recheck so a test can
// replace the source; nothing outside a test reassigns it.
var retireBeforeMove = func() {}

// markUnverified leaves a persistent, never-removed note in a transaction whose
// move could not be verified, so a retry refuses instead of treating the
// vanished source as a successful retirement. The moved object stays put.
func markUnverified(txn int) error {
	fd, err := unix.Openat(txn, "unverified", unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	if err == nil {
		_ = unix.Close(fd)
	}
	return unix.Fsync(txn)
}

// retireLegacy preserves the approved directory in a private, non-discovery
// location. The caller holds the Pi destination lock throughout the transition;
// stable reports whether the Pi pathname still names the locked descriptor pi.
// Retirement is refused when another principal could modify the Pi destination,
// its extensions directory or the bundle, since a rename moves whatever sits at
// the name. A move that cannot be verified afterwards is never undone or
// deleted: it is marked so the next run refuses.
func retireLegacy(pi int, stable func() (bool, error)) (done bool, err error) {
	ext, kind, err := openDirNoFollow(pi, "extensions")
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(ext) }()
	if !retirementSafe(pi, ext) {
		return false, nil
	}
	if ok, err := stable(); err != nil || !ok {
		return false, err
	}
	state, err := classifyLegacyAt(ext, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var source unix.Stat_t
	if err := unix.Fstatat(ext, "tevel-telemetry", &source, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if err := unix.Mkdirat(pi, "shachar-retired", 0700); err != nil && err != unix.EEXIST {
		return false, err
	}
	retired, kind, err := openDirNoFollow(pi, "shachar-retired")
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(retired) }()
	var st unix.Stat_t
	if err := unix.Fstat(retired, &st); err != nil {
		return false, err
	}
	if st.Uid != uint32(os.Geteuid()) || st.Mode&0777 != 0700 {
		return false, nil
	}
	if err := unix.Fsync(pi); err != nil {
		return false, err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return false, err
	}
	name := "lotan-" + hex.EncodeToString(random[:])
	if err := unix.Mkdirat(retired, name, 0700); err != nil {
		return false, err
	}
	txn, kind, err := openDirNoFollow(retired, name)
	if err != nil {
		return false, err
	}
	if kind != dirDirectory {
		return false, nil
	}
	// Closing a read-only handle is best-effort; it cannot change the completed operation.
	defer func() { _ = unix.Close(txn) }()
	moved := false
	defer func() {
		if moved && !done {
			err = errors.Join(err, markUnverified(txn))
		}
	}()
	if err := unix.Fsync(retired); err != nil {
		return false, err
	}
	// Recheck content and identity immediately before the atomic move.
	state, err = classifyLegacyAt(ext, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var current unix.Stat_t
	if err := unix.Fstatat(ext, "tevel-telemetry", &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if source.Dev != current.Dev || source.Ino != current.Ino {
		return false, nil
	}
	retireBeforeMove()
	if ok, err := stable(); err != nil || !ok {
		return false, err
	}
	if err := renameNoReplace(ext, "tevel-telemetry", txn, "tevel-telemetry"); err != nil {
		return false, fmt.Errorf("retire %s: %w", legacyLotanPath, err)
	}
	moved = true
	if err := unix.Fsync(ext); err != nil {
		return false, err
	}
	if err := unix.Fsync(txn); err != nil {
		return false, err
	}
	return verifyRetiredLegacy(pi, ext, txn, source)
}

func verifyRetiredLegacy(pi, ext, txn int, source unix.Stat_t) (bool, error) {
	// A concurrent non-cooperating writer may have swapped the source; never
	// activate unless the saved object is still the one that was approved.
	var current unix.Stat_t
	if err := unix.Fstatat(txn, "tevel-telemetry", &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	if source.Dev != current.Dev || source.Ino != current.Ino {
		return false, nil
	}
	state, err := classifyLegacyAt(txn, "tevel-telemetry")
	if err != nil || state != legacyApproved {
		return false, err
	}
	var live unix.Stat_t
	if err := unix.Fstatat(pi, "extensions", &live, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(ext, &st); err != nil {
		return false, err
	}
	if live.Dev != st.Dev || live.Ino != st.Ino {
		return false, nil
	}
	state, err = classifyLegacyAt(ext, "tevel-telemetry")
	return state == legacyAbsent, err
}

// DetailLegacyUserCore names a file of the legacy home-root user core that
// was left in place because it is neither a payload copy nor generated: the
// user edited it. Verify reports each as Report.LegacyUserCore, and `lotan
// verify` lists it as a warning that never fails the run or the health probe.
const DetailLegacyUserCore = "legacy-user-core"

// legacyUserCoreDirs are the directories below the private root (~/.lotan)
// that the retired home-root user install (`--user` before the user core moved
// to ~/.lotan/user-assets) wrote, each walked in full. adapters/*.toml is
// handled on its own: ~/.lotan/adapters holds nothing else of Lotan's.
var legacyUserCoreDirs = []string{"adapters/templates", "personas", "schemas", "scripts", "skills", "workflows", "pi-resources"}

// legacyReadLimit bounds the bytes read from one legacy core file.
const legacyReadLimit = 4 << 20

// LegacyCoreReport is what RetireLegacyUserCore did, as absolute paths.
type LegacyCoreReport struct {
	// Removed are the legacy files that equalled a payload entry or carried the
	// generated marker, sorted.
	Removed []string
	// Kept are the legacy files left in place (DetailLegacyUserCore), sorted.
	Kept []string
}

// legacyHome is the home directory whose private root holds the legacy
// home-root core of t: only a user Target that carries the user render
// (ResolveTarget) has one, because only its core lives elsewhere.
func (t Target) legacyHome() string {
	if t.Scope != ScopeUser || t.UserLayerDir == "" || t.Harness.Home == "" {
		return ""
	}
	if filepath.Clean(t.Root) == filepath.Clean(t.Harness.Home) {
		return ""
	}
	return t.Harness.Home
}

// LegacyUserCore lists, read-only and sorted, every file of the legacy
// home-root user core below home's private root: ~/.lotan/adapters/*.toml and
// everything under ~/.lotan/{adapters/templates,personas,schemas,scripts,
// skills,workflows,pi-resources}. No symlink is followed; a symlink is listed
// as a file.
func LegacyUserCore(home string) ([]string, error) {
	var out []string
	err := walkLegacyUserCore(home, func(p string, _ fs.DirEntry) error {
		out = append(out, p)
		return nil
	})
	sort.Strings(out)
	return out, err
}

// releasedLegacyDigestsText lists the SHA-256 digests of the legacy home-root
// core files the published releases shipped (see the file's header).
//
//go:embed legacy_payload_sha256.txt
var releasedLegacyDigestsText string

// releasedLegacyDigests is the parsed releasedLegacyDigestsText.
var releasedLegacyDigests = sync.OnceValue(func() map[string]bool {
	set := map[string]bool{}
	for _, line := range strings.Split(releasedLegacyDigestsText, "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			set[line] = true
		}
	}
	return set
})

// RetireLegacyUserCore removes every legacy home-root user core file (see
// LegacyUserCore) whose bytes equal a recorded payload — the payload entry at
// its path (payload carries the raw, unrewritten bytes the home-root install
// wrote) or a file a published release shipped (legacy_payload_sha256.txt),
// so an upgrade from an older release retires that release's unedited copies
// — or that carries the generated marker, then the directories it emptied.
// Every other file, and every symlink, is kept and reported. Nothing outside
// the legacy directories is touched.
func RetireLegacyUserCore(home string, payloadEntries []archive.Entry) (LegacyCoreReport, error) {
	byPath := make(map[string][]byte, len(payloadEntries))
	for _, e := range payloadEntries {
		byPath[e.Path] = e.Content
	}
	root := fspath.PrivateRootUnder(home)
	var rep LegacyCoreReport
	err := walkLegacyUserCore(home, func(p string, d fs.DirEntry) error {
		if !d.Type().IsRegular() {
			rep.Kept = append(rep.Kept, p)
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		retire, err := legacyCopy(p, byPath[fspath.AppDirName+"/"+filepath.ToSlash(rel)])
		if err != nil {
			return err
		}
		if !retire {
			rep.Kept = append(rep.Kept, p)
			return nil
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		rep.Removed = append(rep.Removed, p)
		return nil
	})
	if err != nil {
		return rep, err
	}
	for _, d := range append(slices.Clone(legacyUserCoreDirs), "adapters") {
		if realDirBelow(root, d) {
			pruneEmptyDirs(filepath.Join(root, filepath.FromSlash(d)))
		}
	}
	sort.Strings(rep.Removed)
	sort.Strings(rep.Kept)
	return rep, nil
}

// legacyCopy reports whether the regular file p equals want (when the payload
// carries its path) or a file a published release shipped, or carries the
// generated marker. It is read without following a symlink.
func legacyCopy(p string, want []byte) (bool, error) {
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if unjudged(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), p)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, err
	}
	if info.Size() > legacyReadLimit {
		return false, nil // far larger than any core file: the user's own
	}
	b, err := io.ReadAll(io.LimitReader(f, legacyReadLimit))
	if err != nil {
		return false, err
	}
	if (want != nil && bytes.Equal(b, want)) || adapters.HasGeneratedMarker(b) {
		return true, nil
	}
	sum := sha256.Sum256(b)
	return releasedLegacyDigests()[hex.EncodeToString(sum[:])], nil
}

// walkLegacyUserCore calls fn for every non-directory entry of the legacy
// home-root core below home, without following a symlink. A legacy directory
// that is absent, a symlink or not a directory is skipped.
func walkLegacyUserCore(home string, fn func(p string, d fs.DirEntry) error) error {
	if home == "" {
		return nil
	}
	root := fspath.PrivateRootUnder(home)
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return nil
	}
	adaptersDir := filepath.Join(root, "adapters")
	if info, err := os.Lstat(adaptersDir); err == nil && info.IsDir() {
		ents, err := os.ReadDir(adaptersDir)
		if err != nil {
			return err
		}
		for _, d := range ents {
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".toml") {
				continue
			}
			if err := fn(filepath.Join(adaptersDir, d.Name()), d); err != nil {
				return err
			}
		}
	}
	for _, rel := range legacyUserCoreDirs {
		if !realDirBelow(root, rel) {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(rel))
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			return fn(p, d)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// realDirBelow reports whether every component of the "/"-separated rel
// below root is a directory, not a symlink, so ~/.lotan/adapters as a symlink
// keeps adapters/templates from being walked or pruned through it.
func realDirBelow(root, rel string) bool {
	dir := root
	for _, part := range strings.Split(rel, "/") {
		dir = filepath.Join(dir, part)
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// pruneEmptyDirs removes dir and every directory below it that holds nothing,
// deepest first, never following a symlink. A directory that still holds
// anything stays.
func pruneEmptyDirs(dir string) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, d := range ents {
		if d.IsDir() {
			pruneEmptyDirs(filepath.Join(dir, d.Name()))
		}
	}
	_ = os.Remove(dir) // fails, harmlessly, while anything is left
}

// CheckoutRetireReport is what RetireCheckoutInstall did. Paths are relative
// to Checkout and "/"-separated.
type CheckoutRetireReport struct {
	// Checkout is the primary checkout that was examined; "" when nothing was
	// (the Lotan source checkout, or no Git checkout).
	Checkout string
	// Deferred is true when a run of the repository is live and there is
	// something to retire: nothing was removed and Pending lists what a later
	// idle run removes.
	Deferred bool
	// Pending are the retirable files left in place because a run is live.
	Pending []string
	// Removed are the files removed, sorted.
	Removed []string
}

// checkoutGitTimeout bounds the git calls RetireCheckoutInstall makes.
const checkoutGitTimeout = 30 * time.Second

// RetireCheckoutInstall retires an older repo-scope install from a consumer
// repository's primary checkout (init, update and the release watch call it):
// the untracked files under .lotan/ that Git ignores, the untracked
// .beads/formulas/lotan-*.formula.toml and mol-lotan-*.formula.toml (bd reads
// <checkout>/.beads/formulas before ~/.beads/formulas, so stale repo-relative
// copies would shadow the user formulas), and the untracked .agents/ wrappers
// that carry the generated marker. "Untracked" is what `git ls-files --others`
// says, so a tracked file is never touched. With live true (a run of the
// repository is live, and its worktrees and molecules still read those copies)
// nothing is removed and the report is Deferred. The Lotan source checkout
// (roots that are not consumer roots) is never examined.
func RetireCheckoutInstall(roots assetroots.Roots, live bool) (CheckoutRetireReport, error) {
	var rep CheckoutRetireReport
	if roots.Scope != assetroots.ScopeConsumer || roots.RepoRoot == "" {
		return rep, nil
	}
	primary, err := primaryCheckout(roots.RepoRoot)
	if err != nil || primary == "" {
		return rep, err
	}
	rep.Checkout = primary
	out, errOut, exit, err := config.RunGit(checkoutGitTimeout, primary, "ls-files", "-z", "--others", "--", ".lotan", ".beads/formulas", ".agents")
	if err != nil {
		return rep, err
	}
	if exit != 0 {
		return rep, fmt.Errorf("git ls-files in %s: %s", primary, strings.TrimSpace(errOut))
	}
	// A .lotan/ file is retired only when Git also ignores it: an untracked file the user has not
	// ignored may be their own work in progress, never an install leftover.
	ignoredOut, errOut, exit, err := config.RunGit(checkoutGitTimeout, primary, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--", ".lotan")
	if err != nil {
		return rep, err
	}
	if exit != 0 {
		return rep, fmt.Errorf("git ls-files in %s: %s", primary, strings.TrimSpace(errOut))
	}
	ignored := map[string]bool{}
	for _, rel := range strings.Split(ignoredOut, "\x00") {
		ignored[rel] = true
	}
	var candidates []string
	for _, rel := range strings.Split(out, "\x00") {
		if strings.HasPrefix(rel, ".lotan/") && !ignored[rel] {
			continue
		}
		ok, err := retirableCheckoutFile(primary, rel)
		if err != nil {
			return rep, err
		}
		if ok {
			candidates = append(candidates, rel)
		}
	}
	sort.Strings(candidates)
	if live {
		rep.Deferred = len(candidates) > 0
		rep.Pending = candidates
		return rep, nil
	}
	for _, rel := range candidates {
		if err := os.Remove(filepath.Join(primary, filepath.FromSlash(rel))); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return rep, err
		}
		rep.Removed = append(rep.Removed, rel)
		if strings.HasPrefix(rel, ".agents/") {
			pruneUpTo(filepath.Dir(filepath.Join(primary, filepath.FromSlash(rel))), filepath.Join(primary, ".agents"))
		}
	}
	pruneEmptyDirs(filepath.Join(primary, ".lotan"))
	return rep, nil
}

// retirableCheckoutFile reports whether the untracked checkout path rel is a
// leftover of a repo-scope install (see RetireCheckoutInstall).
func retirableCheckoutFile(primary, rel string) (bool, error) {
	switch {
	case rel == "":
		return false, nil
	case strings.HasPrefix(rel, ".lotan/"):
		return true, nil
	case strings.HasPrefix(rel, formulasPrefix):
		base := strings.TrimPrefix(rel, formulasPrefix)
		return !strings.Contains(base, "/") && archive.IsCoreFormula(base) && strings.HasSuffix(base, ".formula.toml"), nil
	case strings.HasPrefix(rel, ".agents/"):
		return carriesMarker(filepath.Join(primary, filepath.FromSlash(rel)))
	}
	return false, nil
}

// primaryCheckout is the primary worktree of the repository holding dir: the
// parent of its Git common directory; "" for a bare or unusual layout.
func primaryCheckout(dir string) (string, error) {
	out, errOut, exit, err := config.RunGit(checkoutGitTimeout, dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if exit != 0 {
		return "", fmt.Errorf("git rev-parse in %s: %s", dir, strings.TrimSpace(errOut))
	}
	common := filepath.Clean(strings.TrimSpace(out))
	if filepath.Base(common) != ".git" {
		return "", nil
	}
	return filepath.Dir(common), nil
}

// pruneUpTo removes dir and its empty parents, stopping below stop.
func pruneUpTo(dir, stop string) {
	for underDir(dir, stop) && filepath.Clean(dir) != filepath.Clean(stop) {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}
