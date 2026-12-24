// The one-time user-layout migration of user-scope-default-install: copy the
// user's old per-machine files into the two user layers (~/.lotan/overlay and
// ~/.lotan/overlay/repos/<key>), and seed them once from a repository's
// committed settings so running loops keep working until the operator's own
// user layers arrive. It copies forward and never deletes a source file.

package install

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

const (
	// migrationName keys this change's migration markers and snapshot.
	migrationName = "user-scope-default-install"
	// migrationsDirName holds the markers below the private root and below a
	// repository home.
	migrationsDirName = "migrations"
	// migrationReadLimit bounds one copied file.
	migrationReadLimit = 4 << 20
)

// MigrationCopy is one file the migration wrote, as absolute paths. From
// names the source file; a seeded key names its table key after a "#".
type MigrationCopy struct {
	From string
	To   string
	// Seed is true for a one-time seed from a committed repository file.
	Seed bool
}

// MigrationReport is what MigrateUserLayout did.
type MigrationReport struct {
	// Snapshot is the overlay.orig directory taken in this run, "" when none.
	Snapshot string
	// Copied lists every file copied or key seeded, in order.
	Copied []MigrationCopy
	// GlobalDone and RepoDone are true when that part had already run
	// (its marker existed) and so did nothing now.
	GlobalDone, RepoDone bool
}

// layerFiles are the per-layer settings files the migration copies forward.
var (
	globalLayerFiles = []string{"lifecycle.toml", "tiers.toml", "agy-tiers.toml"}
	repoLayerFiles   = []string{"lifecycle.toml", "tiers.toml", "agy-tiers.toml", "blast-radius.toml"}
	trackerSeedKeys  = []string{"shape", "server_host", "server_port"}
)

// MigrateUserLayout runs the one-time user-layout migration for layout. It is
// idempotent: a global part keyed by
// ~/.lotan/migrations/user-scope-default-install.done and, for a layout in a
// repository, a per-repository part keyed by
// <RepoDir>/migrations/user-scope-default-install.done; a part whose marker
// exists does nothing.
//
// The global part snapshots an existing ~/.lotan/overlay once to
// ~/.lotan/migrations/user-scope-default-install/overlay.orig/ (the rollback
// copy older binaries can read), then copies ~/.lotan/{lifecycle,tiers,
// agy-tiers}.toml into UserLayerDir.
//
// The per-repository part copies <RepoDir>/{lifecycle,tiers,agy-tiers,
// blast-radius}.toml and <RepoDir>/overlay/** into RepoLayerDir, then seeds
// once from committed files, each only when no user layer sets it:
//   - the committed .agents/lotan.toml [tracker] shape, server_host and
//     server_port into <RepoDir>/config.toml (every repository, including the
//     Lotan source checkout);
//   - for a consumer repository only: the committed .agents/overlay/** into
//     RepoLayerDir, a committed deploy_adapter as deploy_adapter = "deploy" in
//     RepoLayerDir/lifecycle.toml, and .agents/blast-radius.toml into
//     RepoLayerDir.
//
// A file is only ever copied to a destination that does not exist; nothing is
// overwritten or deleted, and every copy is reported. A home whose core root
// would need shell quoting is refused before anything is written.
func MigrateUserLayout(layout config.Layout) (MigrationReport, error) {
	var rep MigrationReport
	if layout.PrivateRoot == "" || layout.UserLayerDir == "" {
		return rep, errors.New("migration needs a resolved layout (private root and user layer)")
	}
	if err := CheckCoreRoot(layout.UserCoreRoot); err != nil {
		return rep, err
	}
	m := migration{rep: &rep}
	globalMarker := filepath.Join(layout.PrivateRoot, migrationsDirName, migrationName+".done")
	if exists(globalMarker) {
		rep.GlobalDone = true
	} else {
		if err := m.global(layout); err != nil {
			return rep, err
		}
		if err := writeMarker(globalMarker); err != nil {
			return rep, err
		}
	}
	return rep, m.repoPart(layout)
}

// MigrateRepoLayout runs only the per-repository part of MigrateUserLayout
// for layout (keyed by the same <RepoDir>/migrations marker, so either entry
// point runs it once). The commands that start or restart a conductor run it
// before reading their configuration: after an upgrade a hub worker's
// server-shape tracker is seeded from the committed [tracker] keys before the
// worker-mode check reads the user layers, without waiting for `update` or
// the release watch. A layout outside a repository does nothing.
func MigrateRepoLayout(layout config.Layout) (MigrationReport, error) {
	var rep MigrationReport
	if layout.PrivateRoot == "" || layout.UserLayerDir == "" {
		return rep, errors.New("migration needs a resolved layout (private root and user layer)")
	}
	m := migration{rep: &rep}
	return rep, m.repoPart(layout)
}

// RepoLayoutMigrated reports whether the per-repository part of the
// user-layout migration has already run for layout (its marker exists), so a
// later `update --assets-only` would seed nothing into the user layers.
func RepoLayoutMigrated(layout config.Layout) bool {
	return layout.RepoDir != "" && exists(repoMarkerPath(layout))
}

func repoMarkerPath(layout config.Layout) string {
	return filepath.Join(layout.RepoDir, migrationsDirName, migrationName+".done")
}

// repoPart runs the per-repository part once, keyed by its marker.
func (m migration) repoPart(layout config.Layout) error {
	if layout.RepoDir == "" || layout.RepoLayerDir == "" || layout.RepoRoot == "" {
		return nil
	}
	repoMarker := repoMarkerPath(layout)
	if exists(repoMarker) {
		m.rep.RepoDone = true
		return nil
	}
	if err := m.repo(layout); err != nil {
		return err
	}
	return writeMarker(repoMarker)
}

type migration struct{ rep *MigrationReport }

func (m migration) global(layout config.Layout) error {
	snapshot := filepath.Join(layout.PrivateRoot, migrationsDirName, migrationName, "overlay.orig")
	if isDir(layout.UserLayerDir) && !exists(snapshot) {
		if err := copyTree(layout.UserLayerDir, snapshot, nil); err != nil {
			return fmt.Errorf("snapshot %s: %w", layout.UserLayerDir, err)
		}
		m.rep.Snapshot = snapshot
	}
	for _, name := range globalLayerFiles {
		if err := m.copy(filepath.Join(layout.PrivateRoot, name), filepath.Join(layout.UserLayerDir, name), false); err != nil {
			return err
		}
	}
	return nil
}

func (m migration) repo(layout config.Layout) error {
	for _, name := range repoLayerFiles {
		if err := m.copy(filepath.Join(layout.RepoDir, name), filepath.Join(layout.RepoLayerDir, name), false); err != nil {
			return err
		}
	}
	if err := copyTree(filepath.Join(layout.RepoDir, "overlay"), layout.RepoLayerDir, m.rep); err != nil {
		return err
	}
	if err := m.seedTracker(layout); err != nil {
		return err
	}
	if config.IsLotanSource(layout) {
		return nil
	}
	committed := filepath.Join(layout.RepoRoot, ".agents")
	if !exists(filepath.Join(layout.RepoLayerDir, "overlay.toml")) {
		if err := copyTreeSeed(filepath.Join(committed, "overlay"), layout.RepoLayerDir, m.rep); err != nil {
			return err
		}
	}
	// The deploy adapter is seeded on its own: a repository layer that already
	// had an overlay (so the committed one was skipped) still lacks deploy/.
	if !exists(filepath.Join(layout.RepoLayerDir, "deploy")) {
		if err := copyTreeSeed(filepath.Join(committed, "overlay", "deploy"), filepath.Join(layout.RepoLayerDir, "deploy"), m.rep); err != nil {
			return err
		}
	}
	if err := m.seedDeploy(layout); err != nil {
		return err
	}
	if !exists(filepath.Join(layout.UserLayerDir, "blast-radius.toml")) {
		return m.copy(filepath.Join(committed, "blast-radius.toml"), filepath.Join(layout.RepoLayerDir, "blast-radius.toml"), true)
	}
	return nil
}

// copy copies src to dst when src is a regular file and dst does not exist.
func (m migration) copy(src, dst string, seed bool) error {
	copied, err := copyNew(src, dst)
	if err != nil {
		return err
	}
	if copied {
		m.rep.Copied = append(m.rep.Copied, MigrationCopy{From: src, To: dst, Seed: seed})
	}
	return nil
}

// seedTracker copies each committed [tracker] identity key no user config
// layer sets into <RepoDir>/config.toml.
func (m migration) seedTracker(layout config.Layout) error {
	committedFile := filepath.Join(layout.RepoRoot, ".agents", "lotan.toml")
	committed, md, ok, err := decodeTOML(committedFile)
	if err != nil || !ok {
		return err
	}
	tracker, _ := committed["tracker"].(map[string]any)
	layers := []string{
		filepath.Join(layout.UserLayerDir, "config.toml"), layout.UserConfigPath,
		filepath.Join(layout.RepoLayerDir, "config.toml"), filepath.Join(layout.RepoDir, "config.toml"),
	}
	var keys []stealthKey
	var from []string
	for _, k := range trackerSeedKeys {
		if !md.IsDefined("tracker", k) {
			continue
		}
		set, err := anyDefines(layers, "tracker", k)
		if err != nil {
			return err
		}
		if set {
			continue
		}
		value, err := tomlValue(tracker[k])
		if err != nil {
			return fmt.Errorf("%s: [tracker] %s: %w", committedFile, k, err)
		}
		keys = append(keys, stealthKey{table: "tracker", key: k, value: value})
		from = append(from, k)
	}
	if len(keys) == 0 {
		return nil
	}
	if err := fspath.EnsurePrivateDir(layout.RepoDir); err != nil {
		return err
	}
	dst := filepath.Join(layout.RepoDir, "config.toml")
	if _, _, _, err := writeStealthConfig(dst, keys); err != nil {
		return err
	}
	for _, k := range from {
		m.rep.Copied = append(m.rep.Copied, MigrationCopy{From: committedFile + "#tracker." + k, To: dst, Seed: true})
	}
	return nil
}

// seedDeploy sets deploy_adapter = "deploy" in RepoLayerDir/lifecycle.toml
// when the committed .agents/lifecycle.toml sets a non-empty deploy_adapter,
// RepoLayerDir/deploy is a directory (deploy_adapter resolves there and fails
// closed otherwise), and no user lifecycle layer sets it.
func (m migration) seedDeploy(layout config.Layout) error {
	committedFile := filepath.Join(layout.RepoRoot, ".agents", "lifecycle.toml")
	raw, _, ok, err := decodeTOML(committedFile)
	if err != nil || !ok {
		return err
	}
	if v, _ := raw["deploy_adapter"].(string); strings.TrimSpace(v) == "" || !isDir(filepath.Join(layout.RepoLayerDir, "deploy")) {
		return nil
	}
	dst := filepath.Join(layout.RepoLayerDir, "lifecycle.toml")
	set, err := anyDefines([]string{filepath.Join(layout.UserLayerDir, "lifecycle.toml"), dst}, "deploy_adapter")
	if err != nil || set {
		return err
	}
	existing, err := readRegular(dst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	content := append([]byte("deploy_adapter = \"deploy\"\n"), existing...)
	var probe map[string]any
	if _, err := toml.Decode(string(content), &probe); err != nil {
		return fmt.Errorf("%s: adding deploy_adapter would not give valid TOML; nothing was written", dst)
	}
	if err := writePrivate(dst, content, existing != nil); err != nil {
		return err
	}
	m.rep.Copied = append(m.rep.Copied, MigrationCopy{From: committedFile + "#deploy_adapter", To: dst, Seed: true})
	return nil
}

// anyDefines reports whether any of the TOML files defines key (a path of
// table names and a key). An absent file defines nothing; an invalid one is
// an error naming it.
func anyDefines(files []string, key ...string) (bool, error) {
	for _, f := range files {
		if f == "" {
			continue
		}
		_, md, ok, err := decodeTOML(f)
		if err != nil {
			return false, err
		}
		if ok && md.IsDefined(key...) {
			return true, nil
		}
	}
	return false, nil
}

// decodeTOML decodes a regular file; ok is false when it does not exist.
func decodeTOML(file string) (map[string]any, toml.MetaData, bool, error) {
	data, err := readRegular(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, toml.MetaData{}, false, nil
	}
	if err != nil {
		return nil, toml.MetaData{}, false, err
	}
	var raw map[string]any
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, toml.MetaData{}, false, fmt.Errorf("%s: %w", file, err)
	}
	return raw, md, true, nil
}

// tomlValue is v as a TOML value literal.
func tomlValue(v any) (string, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any{"v": v}); err != nil {
		return "", err
	}
	_, value, ok := strings.Cut(strings.TrimSpace(buf.String()), " = ")
	if !ok || strings.Contains(value, "\n") {
		return "", fmt.Errorf("value %v is not a plain TOML value", v)
	}
	return value, nil
}

// copyTreeSeed copies every regular file below src into dst (seeded).
func copyTreeSeed(src, dst string, rep *MigrationReport) error {
	if !isDir(src) {
		return nil
	}
	before := len(rep.Copied)
	if err := copyTree(src, dst, rep); err != nil {
		return err
	}
	for i := before; i < len(rep.Copied); i++ {
		rep.Copied[i].Seed = true
	}
	return nil
}

// copyTree copies every regular file below src (absent or not a directory:
// nothing) to the same relative path below dst when that destination does not
// exist, reporting each copy in rep when it is non-nil. Symlinks are skipped,
// never followed.
func copyTree(src, dst string, rep *MigrationReport) error {
	if !isDir(src) {
		return nil
	}
	var files []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, p := range files {
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		copied, err := copyNew(p, to)
		if err != nil {
			return err
		}
		if copied && rep != nil {
			rep.Copied = append(rep.Copied, MigrationCopy{From: p, To: to})
		}
	}
	return nil
}

// copyNew copies the regular file src to dst (0600, parents 0700) when dst
// does not exist; a missing or non-regular src copies nothing.
func copyNew(src, dst string) (bool, error) {
	if _, err := os.Lstat(dst); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false, nil // present (or unreadable): never overwritten
	}
	data, err := readRegular(src)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNotRegularFile) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := writePrivate(dst, data, false); err != nil {
		return false, err
	}
	return true, nil
}

var errNotRegularFile = errors.New("not a regular file")

// readRegular reads a regular file without following a symlink at the leaf.
func readRegular(p string) ([]byte, error) {
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	case errors.Is(err, unix.ELOOP):
		return nil, fmt.Errorf("%s: %w", p, errNotRegularFile)
	case err != nil:
		return nil, fmt.Errorf("open %s: %w", p, err)
	}
	f := os.NewFile(uintptr(fd), p)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", p, errNotRegularFile)
	}
	data, err := io.ReadAll(io.LimitReader(f, migrationReadLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p, err)
	}
	if len(data) > migrationReadLimit {
		return nil, fmt.Errorf("%s: larger than %d bytes", p, migrationReadLimit)
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

// writePrivate writes data to dst as a private (0600) file, creating missing
// parents 0700. With replace false an existing dst is never touched.
func writePrivate(dst string, data []byte, replace bool) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if !replace {
		var st unix.Stat_t
		if err := unix.Fstatat(fd, filepath.Base(dst), &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			return nil
		}
	}
	if err := fspath.WriteFileAt(fd, filepath.Base(dst), data, fspath.WriteOptions{Perm: 0o600}); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	return nil
}

// writeMarker records a finished migration part.
func writeMarker(p string) error {
	return writePrivate(p, []byte(migrationName+"\n"), false)
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func isDir(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}
