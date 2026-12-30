package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/term"
)

const rollbackHelpTimeout = 15 * time.Second

// RollbackRequest configures an atomic host rollback from a pre-upgrade snapshot.
type RollbackRequest struct {
	SnapshotID      string         // "" selects the newest available snapshot
	BlockedVersion  string         // version to pin in hold.json when non-empty
	Reason          string         // recorded in hold.json
	DefectBead      string         // optional defect bead reference
	Exe             string         // override restore path; "" uses manifest.ExePath
	RepoRoot        string         // deprecated: rollback always resets user scope in an isolated non-repo dir
	Runner          process.Runner // nil -> process.Default
	SkipHold        bool           // skip writing hold.json on healthy rollback
	SkipHealth      bool           // skip post-rollback ProbeHealth
	SkipVerifyUser  bool           // skip user-scope verify during post-rollback ProbeHealth
	SkipAssets      bool           // skip user-asset reconcile during rollback (test seam)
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
//  3. Detects whether the restored binary expects the legacy `--user` flag
//     and invokes `<exe> update --assets-only [--user]` in an isolated non-repo
//     directory with a scrubbed environment so ReconcileRecorded (`recordAlways`)
//     resets user assets and reconcile records to the restored version.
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
	// `update --assets-only` (with `--user` for pre-scope-unification binaries)
	// in an isolated non-repo directory with scrubbed env so a pre-epic binary
	// can never resolve a repo scope or open a PR.
	var (
		postErr    error
		legacyUser bool
	)
	if !req.SkipAssets {
		workDir, dirErr := os.MkdirTemp("", "lotan-rollback-assets-*")
		if dirErr != nil {
			postErr = fmt.Errorf("restore user assets: temp dir: %w", dirErr)
		} else {
			defer func() { _ = os.RemoveAll(workDir) }()
			legacyUser = probeLegacyUserFlag(runner, exeDst, workDir)
			// Clear generated user-scope agent adapters written by this release
			// before the restored binary reconciles its own payload, so agents
			// added after the restored release do not linger as unexpected files
			// during post-rollback verify. Skip when a fake runner is injected so
			// unit tests that do not isolate HOME never touch the host's files.
			if runner == process.Default {
				if userTarget, tErr := install.Resolve(true, ""); tErr == nil {
					if cErr := install.ClearUserGeneratedAdapters(userTarget); cErr != nil {
						postErr = fmt.Errorf("clear generated user adapters before restore: %w", cErr)
					}
				}
			}
			if postErr == nil {
				reconcileArgv := rollbackAssetsArgv(exeDst, legacyUser)
				out, runErr := runner.Run(reconcileArgv, process.Options{
					Cwd:     workDir,
					Env:     UserScopeEnv(),
					Timeout: 2 * time.Minute,
					NoCheck: true,
				})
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
					reset, chkErr := checkRollbackReconcileOutput(out.Stdout)
					if chkErr != nil {
						postErr = chkErr
					} else {
						res.AssetsReset = reset
					}
				}
			}
		}
	}

	// Post-rollback health check (unless skipped).
	if postErr == nil && !req.SkipHealth {
		hRes, hErr := ProbeHealth(ctx, HealthProbeOptions{
			Exe:             exeDst,
			ExpectedVersion: manifest.Version,
			Runner:          runner,
			VerifyUser:      !req.SkipVerifyUser,
			LegacyUserFlag:  legacyUser,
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

func rollbackAssetsArgv(exe string, legacyUser bool) []string {
	if legacyUser {
		return []string{exe, "update", "--assets-only", "--user"}
	}
	return []string{exe, "update", "--assets-only"}
}

// probeLegacyUserFlag detects whether the restored binary at exe uses the
// pre-scope-unification CLI contract where `update` and `verify` require
// `--user` to target the user scope. Probing `<exe> update --help` directly
// tests the binary's actual flag surface without hardcoding release versions.
func probeLegacyUserFlag(runner process.Runner, exe, cwd string) bool {
	out, err := runner.Run([]string{exe, "update", "--help"}, process.Options{
		Cwd:     cwd,
		Env:     UserScopeEnv(),
		Timeout: rollbackHelpTimeout,
		NoCheck: true,
	})
	if err != nil || out.ReturnCode != 0 {
		return false
	}
	return hasUserScopeFlag(out.Stdout + "\n" + out.Stderr)
}

func hasUserScopeFlag(help string) bool {
	for _, line := range strings.Split(help, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "--user" ||
			strings.HasPrefix(trimmed, "--user ") ||
			strings.HasPrefix(trimmed, "--user\t") ||
			strings.Contains(trimmed, "[--user]") {
			return true
		}
	}
	return false
}

// checkRollbackReconcileOutput verifies that a zero-exit `update --assets-only`
// child actually reconciled the user scope rather than silently targeting repo
// scope or writing nothing because nothing was installed.
func checkRollbackReconcileOutput(stdout string) (bool, error) {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return true, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var doc struct {
			Scope     string `json:"scope"`
			Installed *bool  `json:"installed"`
		}
		if err := json.Unmarshal([]byte(trimmed), &doc); err == nil {
			if doc.Scope != "" && doc.Scope != "user" {
				return false, fmt.Errorf("restore user assets resolved to scope %q, want %q", doc.Scope, "user")
			}
			if doc.Installed != nil && !*doc.Installed {
				return false, nil
			}
			return true, nil
		}
	}
	notInstalled := false
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "scope: ") && !strings.HasPrefix(line, "scope: user") {
			return false, fmt.Errorf("restore user assets resolved to %q, want user scope", line)
		}
		if strings.Contains(line, "nothing from this binary's payload is installed") {
			notInstalled = true
		}
	}
	if notInstalled {
		return false, nil
	}
	return true, nil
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
