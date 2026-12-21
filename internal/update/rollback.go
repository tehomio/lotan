package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

// RollbackRequest configures an atomic host rollback from a pre-upgrade snapshot.
type RollbackRequest struct {
	SnapshotID      string         // "" selects the newest available snapshot
	BlockedVersion  string         // version to pin in hold.json when non-empty
	Reason          string         // recorded in hold.json
	DefectBead      string         // optional defect bead reference
	Exe             string         // override restore path; "" uses manifest.ExePath
	RepoRoot        string         // optional repo root for child reconcile argv
	Runner          process.Runner // nil -> process.Default
	SkipHold        bool           // skip writing hold.json on healthy rollback
	SkipHealth      bool           // skip post-rollback ProbeHealth
	SkipVerifyUser  bool           // skip `verify --user` during post-rollback ProbeHealth
	ServerHealthURL string         // optional server /healthz URL during post-rollback ProbeHealth
	Now             func() time.Time
}

// RollbackResult describes the outcome of Rollback.
type RollbackResult struct {
	SnapshotID      string `json:"snapshot_id"`
	RestoredVersion string `json:"restored_version"`
	BlockedVersion  string `json:"blocked_version,omitempty"`
	Exe             string `json:"exe"`
	Server          string `json:"server,omitempty"`
	RolledBack      bool   `json:"rolled_back"`
	AssetsReset     bool   `json:"assets_reset"`
	HealthOK        bool   `json:"health_ok"`
	FailedRollback  bool   `json:"failed_rollback"`
	HoldWritten     bool   `json:"hold_written"`
	Error           string `json:"error,omitempty"`
}

// Rollback atomically restores a pre-upgrade snapshot:
//  1. Verifies SHA-256 checksums of all snapshot files against manifest.json.
//  2. Stages and atomically renames lotan-server first (when captured), then exe last.
//  3. Invokes restored `<exe> update --assets-only --user` so ReconcileRecorded
//     (`recordAlways`) resets user assets and reconcile records to the restored version.
//  4. Runs post-rollback ProbeHealth (unless SkipHealth).
//  5. Writes hold.json pinning BlockedVersion (or failed_rollback=true if post-rollback
//     asset reset or health check fails — Circuit Breaker D).
func Rollback(ctx context.Context, req RollbackRequest) (res RollbackResult, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := req.Runner
	if runner == nil {
		runner = process.Default
	}
	nowFn := req.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var (
		manifest       SnapshotManifest
		snapDir        string
		partialRestore bool
		err            error
	)
	// On any rollback failure when blocking a version (or after a partial binary
	// restore), persist a failed_rollback=true hold so the bad version cannot
	// reinstall and overwrite snapshots before manual recovery.
	defer func() {
		if retErr == nil || res.HoldWritten || res.HealthOK {
			return
		}
		if strings.TrimSpace(req.BlockedVersion) == "" && !partialRestore {
			return
		}
		res.FailedRollback = true
		if res.Error == "" {
			res.Error = redact.SecretsAndPII(term.ScrubTerminalText(retErr.Error()))
		}
		reason := req.Reason
		if reason != "" {
			reason += "; " + retErr.Error()
		} else {
			reason = retErr.Error()
		}
		snapID := manifest.SnapshotID
		if snapID == "" {
			snapID = req.SnapshotID
		}
		if herr := WriteHold(RollbackHold{
			BlockedVersion:  req.BlockedVersion,
			RestoredVersion: manifest.Version,
			SnapshotID:      snapID,
			Reason:          reason,
			FailedRollback:  true,
			DefectBead:      req.DefectBead,
			SetAt:           nowFn().UTC().Format(time.RFC3339),
		}); herr == nil {
			res.HoldWritten = true
		}
	}()

	if req.SnapshotID == "" {
		var ok bool
		manifest, ok, err = LatestSnapshot()
		if err != nil {
			return res, fmt.Errorf("rollback: find latest snapshot: %w", err)
		}
		if !ok {
			return res, errors.New("rollback: no host rollback snapshots available")
		}
		manifest, snapDir, err = LoadSnapshot(manifest.SnapshotID)
	} else {
		manifest, snapDir, err = LoadSnapshot(req.SnapshotID)
	}
	if err != nil {
		return res, fmt.Errorf("rollback: %w", err)
	}

	res = RollbackResult{
		SnapshotID:      manifest.SnapshotID,
		RestoredVersion: manifest.Version,
		BlockedVersion:  req.BlockedVersion,
	}

	if err := verifySnapshotIntegrity(manifest, snapDir); err != nil {
		return res, fmt.Errorf("rollback: verify snapshot %s: %w", manifest.SnapshotID, err)
	}

	exeDst := req.Exe
	if exeDst == "" {
		exeDst = manifest.ExePath
	}
	if exeDst == "" {
		return res, errors.New("rollback: snapshot manifest has no exe_path")
	}
	res.Exe = exeDst

	// Stage beside exeDst so each rename is atomic.
	stageDir, err := os.MkdirTemp(filepath.Dir(exeDst), ".lotan-rollback-")
	if err != nil {
		return res, fmt.Errorf("rollback: stage beside %s: %w", exeDst, err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	var steps []installStep
	// Swap lotan-server FIRST so exe is always swapped last.
	if manifest.ServerSHA256 != "" {
		serverDst := manifest.ServerPath
		if serverDst == "" || filepath.Dir(serverDst) != filepath.Dir(exeDst) {
			serverDst = filepath.Join(filepath.Dir(exeDst), ServerBinary)
		}
		srvPerm := os.FileMode(manifest.ServerPerm)
		if srvPerm == 0 {
			srvPerm = 0o755
		}
		stagedSrv := filepath.Join(stageDir, ServerBinary)
		gotSrv, err := copyFileAndHash(filepath.Join(snapDir, ServerBinary), stagedSrv, srvPerm)
		if err != nil {
			return res, fmt.Errorf("rollback: stage %s: %w", ServerBinary, err)
		}
		if gotSrv != manifest.ServerSHA256 {
			return res, fmt.Errorf("rollback: staged %s checksum mismatch: manifest %s, staged %s", ServerBinary, manifest.ServerSHA256, gotSrv)
		}
		steps = append(steps, installStep{staged: stagedSrv, dst: serverDst})
		res.Server = serverDst
	}

	exePerm := os.FileMode(manifest.ExePerm)
	if exePerm == 0 {
		exePerm = 0o755
	}
	stagedExe := filepath.Join(stageDir, Binary)
	gotExe, err := copyFileAndHash(filepath.Join(snapDir, Binary), stagedExe, exePerm)
	if err != nil {
		return res, fmt.Errorf("rollback: stage %s: %w", Binary, err)
	}
	if gotExe != manifest.ExeSHA256 {
		return res, fmt.Errorf("rollback: staged %s checksum mismatch: manifest %s, staged %s", Binary, manifest.ExeSHA256, gotExe)
	}
	steps = append(steps, installStep{staged: stagedExe, dst: exeDst})

	for _, st := range steps {
		if err := renameInto(st.staged, st.dst); err != nil {
			return res, fmt.Errorf("rollback: %w", err)
		}
		partialRestore = true
	}
	res.RolledBack = true

	// Reset user assets and reconcile records via the restored binary's
	// `update --assets-only --user` (ReconcileRecorded -> recordAlways).
	var postErr error
	reconcileArgv := rollbackAssetsArgv(exeDst, req.RepoRoot)
	out, runErr := runner.Run(reconcileArgv, process.Options{Timeout: 2 * time.Minute, NoCheck: true})
	switch {
	case runErr != nil:
		postErr = fmt.Errorf("restore user assets (%s): %w", strings.Join(reconcileArgv, " "), runErr)
	case out.ReturnCode != 0:
		detail := strings.TrimSpace(out.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(out.Stdout)
		}
		detail = redact.SecretsAndPII(term.ScrubTerminalText(detail))
		postErr = fmt.Errorf("restore user assets exited %d: %s", out.ReturnCode, detail)
	default:
		res.AssetsReset = true
	}

	// Post-rollback health check (unless skipped).
	if postErr == nil && !req.SkipHealth {
		hRes, hErr := ProbeHealth(ctx, HealthProbeOptions{
			Exe:             exeDst,
			ExpectedVersion: manifest.Version,
			Runner:          runner,
			VerifyUser:      !req.SkipVerifyUser,
			ServerHealthURL: req.ServerHealthURL,
			Now:             nowFn,
		})
		if hErr != nil || !hRes.Healthy {
			postErr = fmt.Errorf("post-rollback health check failed: %w", hErr)
		} else {
			res.HealthOK = true
		}
	} else if postErr == nil {
		res.HealthOK = true
	}

	if postErr != nil {
		// Circuit Breaker D: post-rollback verification failed. Pin
		// failed_rollback=true to halt all automatic updates until manual recovery.
		res.FailedRollback = true
		res.Error = redact.SecretsAndPII(term.ScrubTerminalText(postErr.Error()))
		reason := req.Reason
		if reason != "" {
			reason += "; " + postErr.Error()
		} else {
			reason = postErr.Error()
		}
		if herr := WriteHold(RollbackHold{
			BlockedVersion:  req.BlockedVersion,
			RestoredVersion: manifest.Version,
			SnapshotID:      manifest.SnapshotID,
			Reason:          reason,
			FailedRollback:  true,
			DefectBead:      req.DefectBead,
			SetAt:           nowFn().UTC().Format(time.RFC3339),
		}); herr == nil {
			res.HoldWritten = true
		}
		return res, fmt.Errorf("rollback failed post-restore verification: %w", postErr)
	}

	if !req.SkipHold && strings.TrimSpace(req.BlockedVersion) != "" {
		if herr := WriteHold(RollbackHold{
			BlockedVersion:  req.BlockedVersion,
			RestoredVersion: manifest.Version,
			SnapshotID:      manifest.SnapshotID,
			Reason:          req.Reason,
			FailedRollback:  false,
			DefectBead:      req.DefectBead,
			SetAt:           nowFn().UTC().Format(time.RFC3339),
		}); herr != nil {
			return res, fmt.Errorf("rollback restored %s but failed writing hold.json: %w", manifest.Version, herr)
		}
		res.HoldWritten = true
	}

	return res, nil
}

func rollbackAssetsArgv(exe, repoRoot string) []string {
	if repoRoot != "" {
		return []string{exe, "--repo", repoRoot, "update", "--assets-only", "--user"}
	}
	return []string{exe, "update", "--assets-only", "--user"}
}

func verifySnapshotIntegrity(m SnapshotManifest, snapDir string) error {
	gotExe, err := hashFileSHA256(filepath.Join(snapDir, Binary))
	if err != nil {
		return fmt.Errorf("hash %s: %w", Binary, err)
	}
	if gotExe != m.ExeSHA256 {
		return fmt.Errorf("checksum mismatch for %s: manifest %s, disk %s", Binary, m.ExeSHA256, gotExe)
	}
	if m.ServerSHA256 != "" {
		gotSrv, err := hashFileSHA256(filepath.Join(snapDir, ServerBinary))
		if err != nil {
			return fmt.Errorf("hash %s: %w", ServerBinary, err)
		}
		if gotSrv != m.ServerSHA256 {
			return fmt.Errorf("checksum mismatch for %s: manifest %s, disk %s", ServerBinary, m.ServerSHA256, gotSrv)
		}
	}
	for _, rec := range m.ReconcileRecords {
		if strings.ContainsAny(rec.Name, `/\`) || rec.Name == "" || rec.Name == "." || rec.Name == ".." {
			return fmt.Errorf("invalid reconcile backup name %q", rec.Name)
		}
		gotRec, err := hashFileSHA256(filepath.Join(snapDir, recordLeaf, rec.Name))
		if err != nil {
			return fmt.Errorf("hash reconcile record %s: %w", rec.Name, err)
		}
		if gotRec != rec.SHA256 {
			return fmt.Errorf("checksum mismatch for reconcile record %s: manifest %s, disk %s", rec.Name, rec.SHA256, gotRec)
		}
	}
	return nil
}
