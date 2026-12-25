// Package update replaces the running lotan binary with the newest
// published release on the chosen channel and reconciles the installed agent assets from it
// (bead tevel-g0xvi.11).
//
// Design, briefly:
//
//   - Releases are GitHub releases on ReleaseRepo tagged v<version> (lotan +
//     lotan-server assets), compared by version alone (NewestReleaseIn),
//     listed and downloaded through the operator's own gh (and its auth). A
//     binary not named lotan that updates also gets lotan installed beside it,
//     and is itself replaced with the lotan bytes so a reloading loop keeps
//     running under its old path (see swap).
//     The stable channel (default) counts only stable (non-draft,
//     non-prerelease, no '-' suffix) versions; the nightly channel adds
//     nightly-shaped prereleases (see Channel). Only strictly newer versions
//     are taken, in either channel: the binary is never downgraded.
//   - A "dev" (or otherwise unparsable) version is never updated: it returns
//     ErrDevBuild before anything runs.
//   - Self-update supports linux/amd64 only (darwin/arm64 assets are
//     published but unsupported here); other platforms refuse early.
//   - Order matters: download into a temp dir beside the target, verify the
//     .sha256 sidecar, and only THEN execute the candidate (a --version probe
//     that must report the target version), then atomically rename it over
//     the running binary. Nothing is executed before the checksum matches.
//   - The release's hub server asset, when published, rides along: it is
//     downloaded in the same gh call, verified and probed exactly like the
//     CLI, and renamed beside the binary. Everything is verified before
//     anything is replaced. A release without it (one that predates the hub)
//     installs the CLI alone; Result.Server is then "". A running hub server
//     is never restarted.
//   - The sidecar gives transport integrity only: it proves the bytes match
//     what was uploaded, not provenance. Anyone with the release credential
//     can ship a binary.
//   - After the swap the NEW binary reconciles the assets, run as a child
//     (`lotan --repo R [--json] update --assets-only`), because
//     the new payload lives in the new binary, not this one. A child failure
//     does not fail Apply; it is reported per target in Result.Assets.
//   - A running loop does not restart panes: ReleaseWatch calls Apply and the
//     wrapped reload.SourceWatch, seeing the binary change, performs the
//     existing re-exec at its next service boundary. Once per process image
//     the watch also reconciles, in-process from its own payload, each of its
//     targets whose reconcile record (RecordDir) names no release or an older
//     one, so a loop restarted by another process's swap (or whose post-swap
//     child reconcile did not complete, recording nothing) still brings its
//     assets current, while a restart of the same release leaves local edits
//     alone and an older image's start reconcile never writes over a newer
//     scope. A child that refused assets recorded the new release, so its
//     refused paths wait for the operator's `update --assets-only`. An
//     explicit CLI reconcile always writes its own payload and records its
//     own version, older or not; a newer loop's next start brings the scope
//     back up.
//   - A pinned Request.Version installs exactly that published release (a hub
//     fleet target; see Follower in hub_follow.go), still subject to
//     hold.json and never older than the running version.
//   - No lock on the swap: concurrent loops each stage their own temp dir;
//     the last rename wins with identical bytes. Asset reconciles by a
//     release build (CLI and watch alike) take the scope's record flock and
//     record their version.
package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
)

// Request describes one update.
type Request struct {
	Current  string           // running version (the stamped main.version)
	Exe      string           // binary to replace; "" = reload.Executable()
	RepoRoot string           // repo-local root, passed as --repo to the child
	Targets  []install.Target // scopes the NEW binary reconciles after a swap
	JSON     bool             // child prints its JSON document
	Runner   process.Runner   // nil = process.Default
	Channel  Channel          // which releases to follow; "" = ChannelStable
	// Version pins the exact release to install (no leading "v"), as a hub
	// fleet target names it; "" takes the newest release on Channel. A
	// pinned version must be a published, non-draft v<Version> release and
	// is still subject to hold.json; one not newer than Current is never
	// installed (a downgrade is a Rollback).
	Version string
	// BeforeReconcile and AfterReconcile are optional hooks run by the
	// release watch's start-of-image reconcile (migration before user-core
	// reconcile; registered consumer renders and checkout retirement after).
	// A failure warns and never stops the loop.
	BeforeReconcile func() error
	AfterReconcile  func() error
	// Context bounds optional post-swap health/soak probes and rollback.
	Context context.Context
	// SoakDuration is an optional post-swap soak window; 0 runs only an immediate probe.
	SoakDuration time.Duration
	// KeepSnapshots controls pre-upgrade snapshot retention; <= 0 uses DefaultKeepSnapshots.
	KeepSnapshots int
	// SkipSnapshot disables pre-upgrade snapshot capture when true.
	SkipSnapshot bool
	// VerifyHealth runs post-swap ProbeHealth (including user-scope `verify`) and
	// auto-rolls back from the pre-upgrade snapshot on failure.
	VerifyHealth bool
	// ServerHealthURL is an optional http(s)://.../healthz URL verified during ProbeHealth.
	ServerHealthURL string
	// Sleep and Now are test seams for soak windows and timestamps.
	Sleep func(context.Context, time.Duration) error
	Now   func() time.Time
}

// AssetRun is one child reconcile. ExitCode is -1 when the child could not
// be run at all (Stderr then holds the error text).
type AssetRun struct {
	Target   install.Target
	Argv     []string
	ExitCode int
	Stdout   string
	Stderr   string
}

// Result is what Apply did.
type Result struct {
	From, To, Exe string
	Swapped       bool
	// Server is the hub server path installed beside Exe by the swap
	// (lotan-server); "" when the release published no server asset for this
	// platform.
	Server string
	// Siblings are the further paths the swap installed beside Exe: an exe
	// not named lotan gets the canonical lotan installed beside it.
	Siblings []string
	Assets   []AssetRun
	// SnapshotID is the pre-upgrade rollback snapshot captured before swap.
	SnapshotID string
	// RolledBack is true when post-swap health/soak failed and the host was
	// restored from SnapshotID.
	RolledBack bool
	// RollbackError is non-empty when post-swap health failed and the rollback
	// itself also failed (Circuit Breaker D).
	RollbackError string
}

// AssetsOK reports whether every child reconcile exited 0 (true when none).
func (r Result) AssetsOK() bool {
	for _, a := range r.Assets {
		if a.ExitCode != 0 {
			return false
		}
	}
	return true
}

// ExitRefused is the `update --assets-only` child's exit status when it
// reconciled the scope but refused some assets; it recorded the release. The
// child's argv (see AssetsArgv) and its exit statuses (0 = ok, ExitRefused = 1 =
// refused and recorded, anything else = nothing recorded) are a stable
// cross-version contract: an older binary reads a newer one's status, so a
// release must never renumber them. The child returns this constant.
const ExitRefused = 1

// executable is the seam for locating the running binary.
var executable = reload.Executable

// AssetsArgv is the child command that reconciles the user scope's assets.
// The argv and the child's exit statuses (see ExitRefused) are a stable
// cross-version contract a release must never renumber or drop. With no
// repository (repoRoot "", a supervisor-only host reconciling the user
// scope) the argv carries no --repo, as the rollback's reconcile does.
func AssetsArgv(exe, repoRoot string, _ install.Target, asJSON bool) []string {
	argv := []string{exe}
	if repoRoot != "" {
		argv = append(argv, "--repo", repoRoot)
	}
	if asJSON {
		argv = append(argv, "--json")
	}
	argv = append(argv, "update", "--assets-only")
	return argv
}

// Apply swaps in the newest release on req.Channel (or exactly req.Version,
// when pinned) when it is newer than req.Current, then has the new binary reconcile each target's assets.
func Apply(req Request) (Result, error) {
	cur, err := ParseVersion(req.Current)
	if err != nil {
		return Result{From: req.Current}, err
	}
	if goos != "linux" || goarch != "amd64" {
		return Result{From: cur.String()}, fmt.Errorf("self-update is not supported on %s/%s (linux/amd64 only)", goos, goarch)
	}
	exe, runner, err := applyDefaults(req)
	if err != nil {
		return Result{From: cur.String()}, err
	}
	rels, err := ListReleases(runner)
	if err != nil {
		return Result{From: cur.String(), Exe: exe}, err
	}
	newest, ok := NewestReleaseIn(rels, req.Channel)
	if req.Version != "" {
		if newest, err = pinnedRelease(rels, req.Version); err != nil {
			return Result{From: cur.String(), Exe: exe}, err
		}
		ok = true
	}
	if !ok || Compare(newest.Version, cur) <= 0 {
		return Result{From: cur.String(), To: cur.String(), Exe: exe}, nil
	}
	if hold, hasHold, herr := ReadHold(); herr != nil {
		return Result{From: cur.String(), Exe: exe}, fmt.Errorf("read rollback hold: %w", herr)
	} else if hasHold {
		if blocked, reason := HoldBlocksVersion(hold, newest.Version); blocked {
			return Result{From: cur.String(), To: newest.Version.String(), Exe: exe}, fmt.Errorf("%w: %s", ErrRollbackHold, reason)
		}
	}
	res := Result{From: cur.String(), To: newest.Version.String(), Exe: exe}
	var snapID string
	beforeSwap := func() error {
		if req.SkipSnapshot {
			return nil
		}
		m, serr := CaptureSnapshot(SnapshotOptions{
			Version:       cur.String(),
			ExePath:       exe,
			KeepSnapshots: req.KeepSnapshots,
			Now:           req.Now,
		})
		if serr != nil {
			return serr
		}
		snapID = m.SnapshotID
		return nil
	}
	server, siblings, err := swap(runner, exe, newest, beforeSwap)
	if err != nil {
		res.SnapshotID = snapID
		return res, err
	}
	res.SnapshotID = snapID
	res.Server, res.Siblings = server, siblings
	res.Swapped = true
	res.Assets = reconcileTargets(runner, exe, req)

	if req.VerifyHealth || req.SoakDuration > 0 || req.ServerHealthURL != "" {
		ctx := req.Context
		if ctx == nil {
			ctx = context.Background()
		}
		_, healthErr := ProbeHealth(ctx, HealthProbeOptions{
			Exe:             exe,
			ExpectedVersion: newest.Version.String(),
			Runner:          runner,
			VerifyUser:      req.VerifyHealth,
			ServerHealthURL: req.ServerHealthURL,
			SoakDuration:    req.SoakDuration,
			Sleep:           req.Sleep,
			Now:             req.Now,
		})
		if healthErr != nil {
			if snapID == "" {
				return res, fmt.Errorf("post-update health check failed: %w", healthErr)
			}
			// Roll back with cancellation detached: a half-probed new binary is
			// unverified, so even if the caller's context was cancelled during
			// probe/soak we still want rollback + post-rollback ProbeHealth to
			// complete rather than turning cancellation into a permanent
			// failed_rollback hold. Bound the detached rollback so it cannot hang.
			rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			defer rbCancel()
			rbRes, rbErr := Rollback(rbCtx, RollbackRequest{
				SnapshotID:      snapID,
				BlockedVersion:  newest.Version.String(),
				Reason:          healthErr.Error(),
				Exe:             exe,
				RepoRoot:        req.RepoRoot,
				Runner:          runner,
				SkipVerifyUser:  !req.VerifyHealth,
				ServerHealthURL: req.ServerHealthURL,
				Now:             req.Now,
			})
			res.Swapped = false
			res.RolledBack = rbRes.RolledBack
			if rbErr != nil {
				res.RollbackError = rbErr.Error()
				return res, fmt.Errorf("post-update health check failed (%v); rollback also failed: %w", healthErr, rbErr)
			}
			return res, fmt.Errorf("post-update health check failed (rolled back to %s from snapshot %s): %w", cur.String(), snapID, healthErr)
		}
	}
	return res, nil
}

// pinnedRelease is the published, non-draft v<version> release among rels.
func pinnedRelease(rels []Release, version string) (ResolvedRelease, error) {
	want, err := ParseVersion(version)
	if err != nil {
		return ResolvedRelease{}, fmt.Errorf("pinned version: %w", err)
	}
	for _, rel := range rels {
		if rel.Draft {
			continue
		}
		if v, ok := parseTag(rel.Tag); ok && Compare(v, want) == 0 {
			return ResolvedRelease{Tag: rel.Tag, Version: v}, nil
		}
	}
	return ResolvedRelease{}, fmt.Errorf("pinned version %s is not a published release of %s", version, ReleaseRepo)
}

// applyDefaults resolves the binary to replace and the runner to use.
func applyDefaults(req Request) (exe string, runner process.Runner, err error) {
	exe = req.Exe
	if exe == "" {
		if exe, err = executable(); err != nil {
			return "", nil, fmt.Errorf("resolve the running binary: %w", err)
		}
	}
	runner = req.Runner
	if runner == nil {
		runner = process.Default
	}
	return exe, runner, nil
}

// reconcileTargets has the new binary at exe reconcile each target's assets;
// a failed child is reported in its AssetRun, never as an error.
//
// Without a RepoRoot (user scope, including the deprecated --user) each child
// runs in a fresh temp directory with UserScopeEnv, like ProbeHealth and
// Rollback, so it cannot resolve the caller's working directory or
// $LOTAN_REPO into a repository scope and touch that checkout.
func reconcileTargets(runner process.Runner, exe string, req Request) []AssetRun {
	var runs []AssetRun
	for _, t := range req.Targets {
		argv := AssetsArgv(exe, req.RepoRoot, t, req.JSON)
		opts := process.Options{Timeout: 2 * time.Minute, NoCheck: true}
		if req.RepoRoot == "" {
			dir, dirErr := os.MkdirTemp("", "lotan-update-assets-*")
			if dirErr != nil {
				runs = append(runs, AssetRun{Target: t, Argv: argv, ExitCode: -1, Stderr: "temp dir: " + dirErr.Error()})
				continue
			}
			defer func() { _ = os.RemoveAll(dir) }()
			opts.Cwd, opts.Env = dir, childScopeEnv()
		}
		out, runErr := runner.Run(argv, opts)
		run := AssetRun{Target: t, Argv: argv, ExitCode: out.ReturnCode, Stdout: out.Stdout, Stderr: out.Stderr}
		if runErr != nil {
			run.ExitCode, run.Stderr = -1, runErr.Error()
		}
		runs = append(runs, run)
	}
	return runs
}

// installStep renames a staged, verified file onto dst.
type installStep struct{ staged, dst string }

// swap stages rel's CLI and, when published, its server beside exe;
// downloads, verifies and probes both, and only then renames them into place
// (the servers and siblings first, exe last, each rename atomic). It returns
// the installed server path ("" when the release has none) and the further
// sibling paths it installed.
//
// A v<version> release installs lotan over exe and lotan-server beside it;
// when exe is not named lotan it also installs the canonical lotan beside exe,
// so a running loop's reload re-execs exe onto the new release while lotan and
// lotan-server are ready.
func swap(r process.Runner, exe string, rel ResolvedRelease, beforeRename func() error) (server string, siblings []string, err error) {
	info, err := os.Stat(exe)
	if err != nil {
		return "", nil, fmt.Errorf("cannot stage the new binary beside %s: %w", exe, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("cannot stage the new binary beside %s: not a regular file", exe)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(exe), ".lotan-update-")
	if err != nil {
		return "", nil, fmt.Errorf("cannot stage the new binary beside %s: %w", exe, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	version := rel.Version.String()
	candidate, staged, err := download(r, rel, tmp)
	if err != nil {
		return "", nil, err
	}
	if err := verifyChecksum(candidate, candidate+".sha256", assetName(Binary, version)); err != nil {
		return "", nil, err
	}
	if staged != "" {
		if err := verifyChecksum(staged, staged+".sha256", assetName(ServerBinary, version)); err != nil {
			return "", nil, err
		}
	}
	perm := info.Mode().Perm()
	if err := os.Chmod(candidate, perm); err != nil {
		return "", nil, fmt.Errorf("prepare the new binary: %w", err)
	}
	if err := probeVersion(r, candidate, Binary, version); err != nil {
		return "", nil, err
	}
	if staged != "" {
		if err := os.Chmod(staged, perm); err != nil {
			return "", nil, fmt.Errorf("prepare the new %s: %w", ServerBinary, err)
		}
		if err := probeVersion(r, staged, ServerBinary, version); err != nil {
			return "", nil, err
		}
	}

	dir := filepath.Dir(exe)
	var steps []installStep
	// stageCopy stages a second copy of a verified file for one more
	// destination: one staged file can be renamed only once.
	stageCopy := func(src, dst string) error {
		cp := filepath.Join(tmp, filepath.Base(dst)+".copy")
		if err := copyFile(src, cp, perm); err != nil {
			return fmt.Errorf("prepare %s: %w", dst, err)
		}
		steps = append(steps, installStep{cp, dst})
		siblings = append(siblings, dst)
		return nil
	}
	if staged != "" {
		server = filepath.Join(dir, ServerBinary)
		steps = append(steps, installStep{staged, server})
	}
	if filepath.Base(exe) != Binary {
		if err := stageCopy(candidate, filepath.Join(dir, Binary)); err != nil {
			return "", nil, err
		}
	}
	steps = append(steps, installStep{candidate, exe})
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return "", nil, err
		}
	}
	for _, st := range steps {
		if err := renameInto(st.staged, st.dst); err != nil {
			return "", nil, err
		}
	}
	return server, siblings, nil
}

// copyFile writes src's bytes to the new file dst with mode perm.
func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}

func renameInto(candidate, path string) error {
	if err := os.Rename(candidate, path); err != nil {
		return fmt.Errorf("swap %s: %w", path, err)
	}
	return nil
}

// probeVersion runs the staged candidate's --version and requires it to
// report version.
func probeVersion(r process.Runner, candidate, binary, version string) error {
	out, err := r.Run([]string{candidate, "--version"}, process.Options{Timeout: reload.PreflightTimeout, NoCheck: true})
	if err != nil {
		return fmt.Errorf("the downloaded %s %s does not report version %s (could not run --version: %w)", binary, version, version, err)
	}
	if out.ReturnCode != 0 || strings.TrimSpace(out.Stdout) != version {
		return fmt.Errorf("the downloaded %s %s does not report version %s (exit %d, output %q)",
			binary, version, version, out.ReturnCode, strings.TrimSpace(out.Stdout))
	}
	return nil
}
