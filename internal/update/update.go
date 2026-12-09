// Package update replaces the running shachar binary with the newest
// published release on the chosen channel and reconciles the installed agent assets from it
// (bead tevel-g0xvi.11).
//
// Design, briefly:
//
//   - Releases are GitHub releases tagged shachar/<version> on ReleaseRepo,
//     listed and downloaded through the operator's own gh (and its auth).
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
//   - The release's shachar-server (hub) asset, when published, rides along:
//     it is downloaded in the same gh call, verified and probed exactly like
//     shachar, and renamed to shachar-server beside the binary. Both are
//     verified before either is replaced. A release without it (one that
//     predates the hub) installs shachar alone; Result.Server is then "".
//     A running shachar-server is never restarted.
//   - The sidecar gives transport integrity only: it proves the bytes match
//     what was uploaded, not provenance. Anyone with the release credential
//     can ship a binary.
//   - After the swap the NEW binary reconciles the assets, run as a child
//     (`shachar --repo R [--json] update --assets-only [--user]`), because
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
//   - No lock on the swap: concurrent loops each stage their own temp dir;
//     the last rename wins with identical bytes. Asset reconciles by a
//     release build (CLI and watch alike) take the scope's record flock and
//     record their version.
package update

import (
	"fmt"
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
	Current  string           // running version (main.version)
	Exe      string           // binary to replace; "" = reload.Executable()
	RepoRoot string           // repo-local root, passed as --repo to the child
	Targets  []install.Target // scopes the NEW binary reconciles after a swap
	JSON     bool             // child prints its JSON document
	Runner   process.Runner   // nil = process.Default
	Channel  Channel          // which releases to follow; "" = ChannelStable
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
	// Server is the shachar-server path installed beside Exe by the swap; ""
	// when the release published no server asset for this platform.
	Server string
	Assets []AssetRun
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

// AssetsArgv is the child command that reconciles one scope's assets.
// The argv and the child's exit statuses (see ExitRefused) are a stable
// cross-version contract a release must never renumber or drop.
func AssetsArgv(exe, repoRoot string, t install.Target, asJSON bool) []string {
	argv := []string{exe, "--repo", repoRoot}
	if asJSON {
		argv = append(argv, "--json")
	}
	argv = append(argv, "update", "--assets-only")
	if t.Scope == install.ScopeUser {
		argv = append(argv, "--user")
	}
	return argv
}

// Apply swaps in the newest release on req.Channel when it is newer than
// req.Current, then has the new binary reconcile each target's assets.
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
	newest, ok := NewestIn(rels, req.Channel)
	if !ok || Compare(newest, cur) <= 0 {
		return Result{From: cur.String(), To: cur.String(), Exe: exe}, nil
	}
	res := Result{From: cur.String(), To: newest.String(), Exe: exe}
	server, err := swap(runner, exe, newest.String())
	if err != nil {
		return res, err
	}
	res.Server = server
	res.Swapped = true
	res.Assets = reconcileTargets(runner, exe, req)
	return res, nil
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
func reconcileTargets(runner process.Runner, exe string, req Request) []AssetRun {
	var runs []AssetRun
	for _, t := range req.Targets {
		argv := AssetsArgv(exe, req.RepoRoot, t, req.JSON)
		out, runErr := runner.Run(argv, process.Options{Timeout: 2 * time.Minute, NoCheck: true})
		run := AssetRun{Target: t, Argv: argv, ExitCode: out.ReturnCode, Stdout: out.Stdout, Stderr: out.Stderr}
		if runErr != nil {
			run.ExitCode, run.Stderr = -1, runErr.Error()
		}
		runs = append(runs, run)
	}
	return runs
}

// swap stages the release's shachar and, when published, shachar-server
// beside exe; downloads, verifies and probes both, and only then renames
// them into place (server first). It returns the installed server path, ""
// when the release has none.
func swap(r process.Runner, exe, version string) (string, error) {
	info, err := os.Stat(exe)
	if err != nil {
		return "", fmt.Errorf("cannot stage the new binary beside %s: %w", exe, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("cannot stage the new binary beside %s: not a regular file", exe)
	}
	tmp, err := os.MkdirTemp(filepath.Dir(exe), ".shachar-update-")
	if err != nil {
		return "", fmt.Errorf("cannot stage the new binary beside %s: %w", exe, err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	candidate, server, err := download(r, version, tmp)
	if err != nil {
		return "", err
	}
	if err := verifyChecksum(candidate, candidate+".sha256", AssetName(version)); err != nil {
		return "", err
	}
	if server != "" {
		if err := verifyChecksum(server, server+".sha256", ServerAssetName(version)); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(candidate, info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("prepare the new binary: %w", err)
	}
	if err := probeVersion(r, candidate, "shachar", version); err != nil {
		return "", err
	}
	if server == "" {
		return "", renameInto(candidate, exe)
	}
	if err := os.Chmod(server, info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("prepare the new %s: %w", ServerBinary, err)
	}
	if err := probeVersion(r, server, ServerBinary, version); err != nil {
		return "", err
	}
	serverPath := filepath.Join(filepath.Dir(exe), ServerBinary)
	if err := renameInto(server, serverPath); err != nil {
		return "", err
	}
	return serverPath, renameInto(candidate, exe)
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
