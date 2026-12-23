package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// SnapshotSchema is the schema identifier for snapshot manifest.json files.
	SnapshotSchema = "lotan.rollback.snapshot/v1"
	// HoldSchema is the schema identifier for rollback hold.json files.
	HoldSchema = "lotan.rollback.hold/v1"
	// DefaultKeepSnapshots is the default number of pre-upgrade snapshots retained.
	DefaultKeepSnapshots = 3

	rollbackLeaf     = "rollback"
	snapshotsLeaf    = "snapshots"
	manifestFileName = "manifest.json"
	holdFileName     = "hold.json"
	maxHoldReasonLen = 512
	maxManifestBytes = 1 << 20 // 1 MiB
	maxHoldBytes     = 64 << 10
)

// ErrRollbackHold is returned when an active rollback hold blocks an upgrade.
var ErrRollbackHold = errors.New("rollback hold active")

// ReconcileBackup records one backed-up reconcile record file and its SHA-256.
type ReconcileBackup struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// SnapshotManifest describes a pre-upgrade host snapshot stored under
// $XDG_STATE_HOME/lotan/rollback/snapshots/<snapshot_id>/manifest.json.
type SnapshotManifest struct {
	Schema           string            `json:"schema"`
	SnapshotID       string            `json:"snapshot_id"`
	Version          string            `json:"version"`
	CreatedAt        string            `json:"created_at"`
	ExePath          string            `json:"exe_path"`
	ExeSHA256        string            `json:"exe_sha256"`
	ExePerm          uint32            `json:"exe_perm,omitempty"`
	ServerPath       string            `json:"server_path,omitempty"`
	ServerSHA256     string            `json:"server_sha256,omitempty"`
	ServerPerm       uint32            `json:"server_perm,omitempty"`
	ReconcileRecords []ReconcileBackup `json:"reconcile_records"`
	UserAssetsSHA256 map[string]string `json:"user_assets_sha256,omitempty"`
}

// RollbackHold is the anti-oscillation hold pin persisted at
// $XDG_STATE_HOME/lotan/rollback/hold.json.
type RollbackHold struct {
	Schema          string `json:"schema"`
	BlockedVersion  string `json:"blocked_version"`
	RestoredVersion string `json:"restored_version,omitempty"`
	SnapshotID      string `json:"snapshot_id,omitempty"`
	Reason          string `json:"reason,omitempty"`
	FailedRollback  bool   `json:"failed_rollback"`
	DefectBead      string `json:"defect_bead,omitempty"`
	SetAt           string `json:"set_at"`
}

// SnapshotOptions configures CaptureSnapshot.
type SnapshotOptions struct {
	Version       string
	ExePath       string // "" resolves the running binary via executable()
	KeepSnapshots int    // <= 0 defaults to DefaultKeepSnapshots (3)
	Now           func() time.Time
}

// RollbackDir returns the host rollback state directory:
// <state>/lotan/rollback, where <state> is an absolute XDG_STATE_HOME, else
// ~/.local/state.
func RollbackDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(base) {
		home, ok := fspath.ExpandUser("~")
		if !ok || !filepath.IsAbs(home) {
			return "", errors.New("rollback state: the home directory cannot be resolved")
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, recordAppDir, rollbackLeaf), nil
}

// CaptureSnapshot captures the pre-upgrade lotan binary, sibling lotan-server
// (when present), and reconcile records into a 0700 snapshot directory under
// $XDG_STATE_HOME/lotan/rollback/snapshots/<UTC-ts>-<version>/ with SHA-256
// digests in manifest.json, fsyncing before returning and pruning older
// snapshots beyond opts.KeepSnapshots.
func CaptureSnapshot(opts SnapshotOptions) (SnapshotManifest, error) {
	exePath := opts.ExePath
	if exePath == "" {
		var err error
		exePath, err = executable()
		if err != nil {
			return SnapshotManifest{}, fmt.Errorf("capture snapshot: resolve executable: %w", err)
		}
	}
	exeInfo, err := os.Stat(exePath)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: stat %s: %w", exePath, err)
	}
	if !exeInfo.Mode().IsRegular() {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: %s is not a regular file", exePath)
	}

	rbDir, err := RollbackDir()
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: %w", err)
	}
	snapsDir := filepath.Join(rbDir, snapshotsLeaf)
	if err := ensurePrivateDir(rbDir); err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: %w", err)
	}
	if err := ensurePrivateDir(snapsDir); err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: %w", err)
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	verLabel := sanitizeSnapshotSegment(opts.Version)
	if verLabel == "" {
		verLabel = "unknown"
	}
	baseID := fmt.Sprintf("%s-%s", now.Format("20060102T150405Z"), verLabel)
	snapID, err := allocateSnapshotID(snapsDir, baseID)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: %w", err)
	}

	stageDir, err := os.MkdirTemp(snapsDir, ".staging-"+snapID+"-")
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: create staging dir: %w", err)
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		_ = os.RemoveAll(stageDir)
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: chmod staging dir: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(stageDir)
		}
	}()

	exeSHA, err := copyFileAndHash(exePath, filepath.Join(stageDir, Binary), 0o600)
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: copy %s: %w", exePath, err)
	}

	manifest := SnapshotManifest{
		Schema:           SnapshotSchema,
		SnapshotID:       snapID,
		Version:          strings.TrimSpace(opts.Version),
		CreatedAt:        now.Format(time.RFC3339),
		ExePath:          exePath,
		ExeSHA256:        exeSHA,
		ExePerm:          uint32(exeInfo.Mode().Perm()),
		ReconcileRecords: []ReconcileBackup{},
	}

	// Capture sibling lotan-server if present beside exePath.
	serverPath := filepath.Join(filepath.Dir(exePath), ServerBinary)
	if serverPath != exePath {
		if srvInfo, serr := os.Stat(serverPath); serr == nil && srvInfo.Mode().IsRegular() {
			srvSHA, cerr := copyFileAndHash(serverPath, filepath.Join(stageDir, ServerBinary), 0o600)
			if cerr != nil {
				return SnapshotManifest{}, fmt.Errorf("capture snapshot: copy %s: %w", serverPath, cerr)
			}
			manifest.ServerPath = serverPath
			manifest.ServerSHA256 = srvSHA
			manifest.ServerPerm = uint32(srvInfo.Mode().Perm())
		}
	}

	// Capture reconciled/*.json from RecordDir() when present.
	if recDir, rerr := RecordDir(); rerr == nil {
		backups, berr := copyReconcileRecords(recDir, filepath.Join(stageDir, recordLeaf))
		if berr != nil {
			return SnapshotManifest{}, fmt.Errorf("capture snapshot: copy reconcile records: %w", berr)
		}
		manifest.ReconcileRecords = backups
	}

	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: marshal manifest: %w", err)
	}
	raw = append(raw, '\n')
	if err := writeFileSync(filepath.Join(stageDir, manifestFileName), raw, 0o600); err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: write manifest: %w", err)
	}
	syncDir(stageDir)

	finalDir := filepath.Join(snapsDir, snapID)
	if err := os.Rename(stageDir, finalDir); err != nil {
		return SnapshotManifest{}, fmt.Errorf("capture snapshot: commit %s: %w", snapID, err)
	}
	committed = true
	syncDir(snapsDir)

	keep := opts.KeepSnapshots
	if keep <= 0 {
		keep = DefaultKeepSnapshots
	}
	_ = pruneSnapshots(snapsDir, keep)
	return manifest, nil
}

// ListSnapshots returns all valid snapshots under $XDG_STATE_HOME/lotan/rollback/snapshots/,
// sorted newest-first.
func ListSnapshots() ([]SnapshotManifest, error) {
	rbDir, err := RollbackDir()
	if err != nil {
		return nil, err
	}
	snapsDir := filepath.Join(rbDir, snapshotsLeaf)
	ents, err := os.ReadDir(snapsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list snapshots: %w", err)
	}
	var out []SnapshotManifest
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		m, err := readManifestFile(filepath.Join(snapsDir, e.Name(), manifestFileName))
		if err != nil {
			continue
		}
		out = append(out, m)
	}
	sortSnapshotsNewestFirst(out)
	return out, nil
}

// LatestSnapshot returns the newest snapshot manifest, or (zero, false, nil)
// when none exist.
func LatestSnapshot() (SnapshotManifest, bool, error) {
	snaps, err := ListSnapshots()
	if err != nil || len(snaps) == 0 {
		return SnapshotManifest{}, false, err
	}
	return snaps[0], true, nil
}

// LoadSnapshot reads the manifest for snapshotID and returns both the manifest
// and the on-disk snapshot directory path.
func LoadSnapshot(snapshotID string) (SnapshotManifest, string, error) {
	if !validSnapshotID(snapshotID) {
		return SnapshotManifest{}, "", fmt.Errorf("invalid snapshot id %q", snapshotID)
	}
	rbDir, err := RollbackDir()
	if err != nil {
		return SnapshotManifest{}, "", err
	}
	snapDir := filepath.Join(rbDir, snapshotsLeaf, snapshotID)
	m, err := readManifestFile(filepath.Join(snapDir, manifestFileName))
	if err != nil {
		return SnapshotManifest{}, "", fmt.Errorf("load snapshot %s: %w", snapshotID, err)
	}
	return m, snapDir, nil
}

// ReadHold reads $XDG_STATE_HOME/lotan/rollback/hold.json. When no hold file
// exists, it returns (RollbackHold{}, false, nil).
func ReadHold() (RollbackHold, bool, error) {
	rbDir, err := RollbackDir()
	if err != nil {
		return RollbackHold{}, false, err
	}
	path := filepath.Join(rbDir, holdFileName)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return RollbackHold{}, false, nil
	}
	if err != nil {
		return RollbackHold{}, false, fmt.Errorf("read rollback hold: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxHoldBytes+1))
	if err != nil {
		return RollbackHold{}, false, fmt.Errorf("read rollback hold: %w", err)
	}
	if len(data) > maxHoldBytes {
		return RollbackHold{}, false, errors.New("read rollback hold: file exceeds size limit")
	}
	var hold RollbackHold
	if err := json.Unmarshal(data, &hold); err != nil {
		return RollbackHold{}, false, fmt.Errorf("read rollback hold: decode %s: %w", path, err)
	}
	return hold, true, nil
}

// WriteHold atomically writes $XDG_STATE_HOME/lotan/rollback/hold.json (0600).
func WriteHold(h RollbackHold) error {
	rbDir, err := RollbackDir()
	if err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	if err := ensurePrivateDir(rbDir); err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	h.Schema = HoldSchema
	if h.SetAt == "" {
		h.SetAt = time.Now().UTC().Format(time.RFC3339)
	}
	if h.Reason != "" {
		h.Reason = sanitizeHoldReason(h.Reason)
	}
	raw, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(rbDir, ".hold-*.tmp")
	if err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write rollback hold: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write rollback hold: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	if err := os.Rename(tmpPath, filepath.Join(rbDir, holdFileName)); err != nil {
		return fmt.Errorf("write rollback hold: %w", err)
	}
	cleanup = false
	syncDir(rbDir)
	return nil
}

// ClearHold removes $XDG_STATE_HOME/lotan/rollback/hold.json. It returns
// cleared=true if a hold file was removed, or cleared=false if none existed.
func ClearHold() (bool, error) {
	rbDir, err := RollbackDir()
	if err != nil {
		return false, fmt.Errorf("clear rollback hold: %w", err)
	}
	err = os.Remove(filepath.Join(rbDir, holdFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("clear rollback hold: %w", err)
	}
	syncDir(rbDir)
	return true, nil
}

// HoldBlocksVersion reports whether hold prevents upgrading to candidate.
// Any upgrade is refused when FailedRollback is true; otherwise any version
// <= BlockedVersion is refused.
func HoldBlocksVersion(hold RollbackHold, candidate Version) (bool, string) {
	if hold.FailedRollback {
		return true, fmt.Sprintf("previous host rollback failed (blocked %s, snapshot %s); manual recovery and clear-hold required",
			hold.BlockedVersion, hold.SnapshotID)
	}
	if strings.TrimSpace(hold.BlockedVersion) == "" {
		return false, ""
	}
	blocked, err := ParseVersion(hold.BlockedVersion)
	if err != nil {
		return true, fmt.Sprintf("unparseable blocked_version %q in rollback hold; clear-hold required", hold.BlockedVersion)
	}
	if Compare(candidate, blocked) <= 0 {
		msg := fmt.Sprintf("version %s is blocked by rollback hold (<= %s", candidate.String(), blocked.String())
		if hold.SnapshotID != "" {
			msg += ", snapshot " + hold.SnapshotID
		}
		if hold.Reason != "" {
			msg += ": " + hold.Reason
		}
		msg += ")"
		return true, msg
	}
	return false, ""
}

func sanitizeHoldReason(s string) string {
	s = redact.SecretsAndPII(term.ScrubTerminalText(strings.TrimSpace(s)))
	if len(s) > maxHoldReasonLen {
		s = s[:maxHoldReasonLen]
	}
	return s
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func sanitizeSnapshotSegment(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "._")
}

func validSnapshotID(id string) bool {
	if id == "" || id == "." || id == ".." || strings.HasPrefix(id, ".") {
		return false
	}
	return !strings.ContainsAny(id, `/\`)
}

func allocateSnapshotID(snapsDir, baseID string) (string, error) {
	candidate := baseID
	for i := 0; i < 1000; i++ {
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d", baseID, i)
		}
		_, err := os.Lstat(filepath.Join(snapsDir, candidate))
		if errors.Is(err, fs.ErrNotExist) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("too many snapshots with prefix %s", baseID)
}

func copyFileAndHash(src, dst string, perm os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, perm); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, perm)
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func copyReconcileRecords(srcDir, dstDir string) ([]ReconcileBackup, error) {
	ents, err := os.ReadDir(srcDir)
	if errors.Is(err, fs.ErrNotExist) {
		return []ReconcileBackup{}, nil
	}
	if err != nil {
		return nil, err
	}
	backups := []ReconcileBackup{}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		srcPath := filepath.Join(srcDir, e.Name())
		fi, err := os.Lstat(srcPath)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if len(backups) == 0 {
			if err := ensurePrivateDir(dstDir); err != nil {
				return nil, err
			}
		}
		sum, err := copyFileAndHash(srcPath, filepath.Join(dstDir, e.Name()), 0o600)
		if err != nil {
			return nil, err
		}
		backups = append(backups, ReconcileBackup{Name: e.Name(), SHA256: sum})
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].Name < backups[j].Name })
	if len(backups) > 0 {
		syncDir(dstDir)
	}
	return backups, nil
}

func readManifestFile(path string) (SnapshotManifest, error) {
	f, err := os.Open(path)
	if err != nil {
		return SnapshotManifest{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return SnapshotManifest{}, err
	}
	if len(data) > maxManifestBytes {
		return SnapshotManifest{}, errors.New("manifest exceeds size limit")
	}
	var m SnapshotManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return SnapshotManifest{}, err
	}
	if m.SnapshotID == "" || m.ExeSHA256 == "" {
		return SnapshotManifest{}, errors.New("incomplete snapshot manifest")
	}
	return m, nil
}

func sortSnapshotsNewestFirst(snaps []SnapshotManifest) {
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].CreatedAt != snaps[j].CreatedAt {
			return snaps[i].CreatedAt > snaps[j].CreatedAt
		}
		return snaps[i].SnapshotID > snaps[j].SnapshotID
	})
}

func pruneSnapshots(snapsDir string, keep int) error {
	if keep <= 0 {
		keep = DefaultKeepSnapshots
	}
	ents, err := os.ReadDir(snapsDir)
	if err != nil {
		return err
	}
	var snaps []SnapshotManifest
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		m, err := readManifestFile(filepath.Join(snapsDir, e.Name(), manifestFileName))
		if err != nil {
			continue
		}
		snaps = append(snaps, m)
	}
	if len(snaps) <= keep {
		return nil
	}
	sortSnapshotsNewestFirst(snaps)
	for _, old := range snaps[keep:] {
		if validSnapshotID(old.SnapshotID) {
			_ = os.RemoveAll(filepath.Join(snapsDir, old.SnapshotID))
		}
	}
	syncDir(snapsDir)
	return nil
}
