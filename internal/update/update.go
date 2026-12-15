// Package update replaces the running lotan (or shachar) binary with the newest
// published release on the chosen channel and reconciles the installed agent assets from it
// (bead tevel-g0xvi.11).
//
// Design, briefly:
//
//   - Releases are GitHub releases on ReleaseRepo tagged v<version> (lotan +
//     lotan-server assets) and, during Expand, the pre-rebrand
//     shachar/<version> (shachar + shachar-server assets), compared by
//     version alone (NewestReleaseIn), listed and downloaded through the
//     operator's own gh (and its auth). A shachar binary whose newest release
//     is a v<version> one crosses the bridge: the swap installs lotan and
//     lotan-server beside it, refreshes an existing shachar-server, and
//     replaces the running binary with the lotan bytes so a reloading loop
//     keeps running under its old path (see swap).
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
	// (lotan-server, or shachar-server for a shachar/<version> release swapped
	// under a shachar exe); "" when the release published no server asset for
	// this platform.
	Server string
	// Siblings are the further paths the swap installed beside Exe: crossing
	// from a shachar exe to a v<version> release installs the canonical lotan
	// beside it, and refreshes an existing shachar-server with the lotan-server
	// bytes so both names run the new release.
	Siblings []string
	Assets   []AssetRun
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
	newest, ok := NewestReleaseIn(rels, req.Channel)
	if !ok || Compare(newest.Version, cur) <= 0 {
		return Result{From: cur.String(), To: cur.String(), Exe: exe}, nil
	}
	res := Result{From: cur.String(), To: newest.Version.String(), Exe: exe}
	server, siblings, err := swap(runner, exe, newest)
	if err != nil {
		return res, err
	}
	res.Server, res.Siblings = server, siblings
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

// installStep renames a staged, verified file onto dst.
type installStep struct{ staged, dst string }

// swap stages rel's CLI and, when published, its server beside exe;
// downloads, verifies and probes both, and only then renames them into place
// (the servers and siblings first, exe last, each rename atomic). It returns
// the installed server path ("" when the release has none) and the further
// sibling paths it installed.
//
// A shachar/<version> release installs shachar over exe and its server beside
// exe (shachar-server, or lotan-server beside a lotan exe). A v<version>
// release installs lotan over exe and lotan-server beside it; when exe is not
// named lotan (a shachar bridge binary crossing to lotan) it also installs the
// canonical lotan beside exe, and an existing shachar-server beside exe is
// refreshed with the lotan-server bytes, so a running loop's reload re-execs
// exe onto the new release while lotan and lotan-server are ready for cutover.
func swap(r process.Runner, exe string, rel ResolvedRelease) (server string, siblings []string, err error) {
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

	fam, version := rel.family(), rel.Version.String()
	candidate, staged, err := download(r, rel, tmp)
	if err != nil {
		return "", nil, err
	}
	if err := verifyChecksum(candidate, candidate+".sha256", assetName(fam.cli, version)); err != nil {
		return "", nil, err
	}
	if staged != "" {
		if err := verifyChecksum(staged, staged+".sha256", assetName(fam.server, version)); err != nil {
			return "", nil, err
		}
	}
	perm := info.Mode().Perm()
	if err := os.Chmod(candidate, perm); err != nil {
		return "", nil, fmt.Errorf("prepare the new binary: %w", err)
	}
	if err := probeVersion(r, candidate, fam.cli, version); err != nil {
		return "", nil, err
	}
	if staged != "" {
		if err := os.Chmod(staged, perm); err != nil {
			return "", nil, fmt.Errorf("prepare the new %s: %w", fam.server, err)
		}
		if err := probeVersion(r, staged, fam.server, version); err != nil {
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
		serverName := fam.server
		if !rel.Canonical() && filepath.Base(exe) == Binary {
			serverName = ServerBinary
		}
		server = filepath.Join(dir, serverName)
		if rel.Canonical() {
			legacy := filepath.Join(dir, LegacyServerBinary)
			if fi, err := os.Lstat(legacy); err == nil && fi.Mode().IsRegular() {
				if err := stageCopy(staged, legacy); err != nil {
					return "", nil, err
				}
			}
		}
		steps = append(steps, installStep{staged, server})
	}
	if rel.Canonical() && filepath.Base(exe) != Binary {
		if err := stageCopy(candidate, filepath.Join(dir, Binary)); err != nil {
			return "", nil, err
		}
	}
	steps = append(steps, installStep{candidate, exe})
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
