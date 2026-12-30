package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/worktrees"
)

// hubModeFlag is `lotan loop --hub-mode`: empty when not given.
const hubModeFlag = "--hub-mode"

// serverFor is cfg's resolved [server] table: the user-global config.toml
// and the repository's local layers, so a worker mode set for one
// repository applies to that repository alone.
func serverFor(cfg config.Config) config.Server {
	return cfg.Server
}

// hubWorkerMode reports whether this loop runs as a hub worker: --hub-mode
// when given ("standalone" or "worker"), else [server] mode. A worker needs
// [server] enabled = true and a server-shape tracker; either missing is an
// error, so the loop exits before its first tick rather than ever selecting
// beads locally. A standalone loop never fails here: an unreadable [server]
// table is the hub client's warning, as it always was.
func hubWorkerMode(cfg config.Config, flagMode string) (bool, error) {
	switch flagMode {
	case "", config.ServerModeStandalone, config.ServerModeWorker:
	default:
		return false, errs.Configf("%s must be %q or %q", hubModeFlag, config.ServerModeStandalone, config.ServerModeWorker)
	}
	if flagMode == config.ServerModeStandalone {
		return false, nil
	}
	server := serverFor(cfg)
	if flagMode == "" && server.Mode != config.ServerModeWorker {
		return false, nil
	}
	if !server.Enabled {
		return false, errs.Configf(`hub worker mode needs [server] enabled = true: a worker takes its work only from lotan-server`)
	}
	identity, err := config.ReadTrackerIdentity(cfg.RepoRoot)
	if err != nil {
		return false, err
	}
	if identity.Shape != config.TrackerShapeServer {
		return false, sharedTrackerRefusal(cfg.RepoRoot)
	}
	return true, nil
}

// sharedTrackerRefusal is the worker-mode refusal for a repository whose
// tracker is local. It names the concrete per-repository user layer to edit
// (<RepoDir>/config.toml); it names `update --assets-only` only while the
// per-repository migration has not run, since once its marker exists that
// command seeds nothing.
func sharedTrackerRefusal(repoRoot string) error {
	target := config.UserTrackerConfigHint
	migrated := false
	if layout, err := config.ResolveLayout(repoRoot); err == nil && layout.LocalConfigPath != "" {
		target = layout.LocalConfigPath
		migrated = install.RepoLayoutMigrated(layout)
	}
	msg := fmt.Sprintf(`hub worker mode needs a shared tracker (this repository's tracker is local): add [tracker] shape = %q with server_host and server_port to %s, with the database named by dolt_database in %s`,
		config.TrackerShapeServer, target, config.TrackerMetadataRelPath)
	if !migrated {
		msg += fmt.Sprintf(`; or, to seed them from the committed .agents/lotan.toml [tracker] keys, run: %s --repo %s update --assets-only`,
			config.Program, shellWord(repoRoot))
	}
	return errs.Configf("%s", msg)
}

// buildConductConfig is buildConfig for the commands that start a conductor
// (loop, serve, attach, and drain start|restart for each target) and for
// `worker`: the user-layout migration runs first, so a repository upgraded
// from a release that read the committed [tracker] keys has its server-shape
// tracker seeded into the user layer before the hub worker-mode check reads
// it. The migration is best effort: a failure is a warning on stderr and the
// configuration loads as it is.
func buildConductConfig(opts options) (config.Config, error) {
	migrateUserLayoutQuietly(opts)
	return buildConfig(opts)
}

// migrateUserLayoutQuietly runs the full, idempotent install.MigrateUserLayout
// for the repository opts selects. The global part runs with it, so the
// one-time overlay.orig rollback snapshot is taken before the per-repository
// part first writes below ~/.lotan/overlay/repos/, and the core-root guard
// applies. Nothing happens outside a Git repository; an error is one warning
// line on stderr (never stdout, which may carry a --json document).
func migrateUserLayoutQuietly(opts options) {
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return // buildConfig reports it
	}
	layout, err := config.ResolveLayout(root)
	if err != nil || layout.GitCommonDir == "" {
		return
	}
	if _, err := install.MigrateUserLayout(layout); err != nil {
		stderrQuietly(fmt.Sprintf("%s: warning: user-layout migration for %s: %v (run `%s --repo %s update --assets-only` to retry)",
			config.Program, root, err, config.Program, shellWord(root)))
	}
}

// shellWord renders s as one POSIX shell word for a command hint: unchanged
// when every byte is safe unquoted, else single-quoted with each embedded
// quote spelled '\”.
func shellWord(s string) string {
	safe := s != ""
	for i := 0; i < len(s) && safe; i++ {
		c := s[i]
		safe = c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("/._-+:,=@%", c) >= 0
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// applyHubWorker binds a worker-mode conductor to hw: every scheduler it
// builds takes its work only from hw's leases, and its cadence wakes early
// when a lease or an abort arrives, so a lease is acked well within the
// hub's ack timeout.
func applyHubWorker(seams *conductor.Seams, hw *scheduler.HubWorker) {
	makeScheduler := seams.MakeScheduler
	if makeScheduler != nil {
		seams.MakeScheduler = func(cfg config.Config, probe func() *pressure.Snapshot, scope scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
			fleet, err := makeScheduler(cfg, probe, scope)
			if err != nil {
				return fleet, err
			}
			if sf, ok := fleet.(conductor.SchedulerFleet); ok && sf.Scheduler != nil {
				sf.UseHubWorker(hw)
			}
			return fleet, nil
		}
	}
	seams.Sleep = func(seconds float64) {
		t := time.NewTimer(time.Duration(seconds * float64(time.Second)))
		defer t.Stop()
		select {
		case <-t.C:
		case <-hw.Wake():
		}
	}
}

// workerIdentity completes a worker's registration: its mode, its
// capabilities and its repository's tracker. Every field is best effort.
func workerIdentity(req *hubpb.RegisterRequest, cfg config.Config, server config.Server) {
	req.Mode = hubclient.ModeWorker
	caps := &hubpb.WorkerCapabilities{
		Os: runtime.GOOS, Arch: runtime.GOARCH, Tags: append([]string(nil), server.WorkerTags...),
		MaxSlots: int32(max(0, min(cfg.Zellij.MaxPanes, 1<<20))), //nolint:gosec // clamped
	}
	for _, h := range cfg.Worker.HarnessList() {
		if h = strings.TrimSpace(h); h != "" {
			caps.Harnesses = append(caps.Harnesses, h)
		}
	}
	caps.Providers = append(caps.Providers, cfg.Usage.AuthKeys...)
	req.Capabilities = caps
	tracker := &hubpb.RepoTrackerInfo{DefaultBranch: defaultBranch(cfg.Worktree.BaseRef)}
	if id, err := config.ReadTrackerIdentity(cfg.RepoRoot); err == nil && id.Shape == config.TrackerShapeServer {
		tracker.DoltHost, tracker.DoltPort, tracker.DoltDatabase = id.ServerHost, int32(max(0, min(id.ServerPort, 65535))), id.ServerDatabase //nolint:gosec // clamped
	}
	tracker.DoltPrefix = trackerPrefix(trackerDirFor(cfg))
	tracker.GitRemoteUrl = gitRemoteURL(cfg.RepoRoot)
	req.Tracker = tracker
}

// defaultBranch is the branch of a [worktree] base_ref ("origin/main" ->
// "main").
func defaultBranch(baseRef string) string {
	remote := worktrees.RemoteOf(baseRef)
	return strings.TrimPrefix(baseRef, remote+"/")
}

// trackerPrefix is the bead id prefix bd records in the tracker workspace's
// .beads/config.yaml (issue-prefix), or "".
func trackerPrefix(trackerDir string) string {
	f, err := os.Open(filepath.Join(trackerDir, ".beads", "config.yaml")) //nolint:gosec // the repository's own tracker config
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := strings.Cut(sc.Text(), ":")
		if !ok || strings.TrimSpace(key) != "issue-prefix" {
			continue
		}
		return strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return ""
}

// gitRemoteURL is the origin remote URL of repoRoot, or "".
func gitRemoteURL(repoRoot string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", repoRoot, "remote", "get-url", "origin").Output() //nolint:gosec // fixed git subcommand
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// errWorkerTick refuses a one-shot tick in a worker-mode repository.
var errWorkerTick = errors.New(`this repository runs as a lotan-server hub worker ([server] mode = "worker"): ` +
	`its beads are selected and claimed by the hub, never by a one-shot tick; run ` + config.Program + ` loop`)

// refuseWorkerTick is errWorkerTick when cfg's [server] mode is worker.
func refuseWorkerTick(cfg config.Config) error {
	if serverFor(cfg).Mode == config.ServerModeWorker {
		return errWorkerTick
	}
	return nil
}
