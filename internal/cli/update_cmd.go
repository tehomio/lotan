package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const updateSubcommand = "update"

const updateChannelUsage = "release channel to follow: \"stable\" (stable releases only) or \"nightly\" (stable plus nightly prereleases); default: [update] channel from the configuration, else stable"

const updateAssetsOnlyUsage = "only reconcile the installed agent assets from this binary's payload; never contact GitHub or replace the binary"

// applyUpdate is the test seam over the release-swap primitive.
var applyUpdate = update.Apply

type updateRefusal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type updateAssetsDocument struct {
	Scope            string          `json:"scope"`
	Root             string          `json:"root"`
	Installed        bool            `json:"installed"`
	OK               bool            `json:"ok"`
	Removed          []string        `json:"removed,omitempty"`
	Written          []string        `json:"written"`
	Refused          []updateRefusal `json:"refused"`
	Unexpected       []string        `json:"unexpected"`
	CheckoutRetired  []string        `json:"checkout_retired,omitempty"`
	CheckoutDeferred []string        `json:"checkout_deferred,omitempty"`
	// ServiceWarnings are the warnings of the best-effort refresh of the installed OS service
	// units; they never fail the update.
	ServiceWarnings []string `json:"service_warnings,omitempty"`
}

type updateDocument struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Swapped bool   `json:"swapped"`
	Exe     string `json:"exe"`
	// Server is the hub server (lotan-server) installed
	// beside Exe by a swap; omitted when nothing was swapped or the release
	// published no server asset.
	Server string `json:"server,omitempty"`
	// Siblings are the further binaries a swap installed beside Exe (the
	// lotan binary an exe not named lotan gains).
	Siblings []string          `json:"siblings,omitempty"`
	Assets   []json.RawMessage `json:"assets"`
	Channel  string            `json:"channel"`
	// SnapshotID is the pre-upgrade rollback snapshot captured before the swap
	// (omitted when none was captured).
	SnapshotID string `json:"snapshot_id,omitempty"`
	// RolledBack is true when the post-swap health or soak check failed and the
	// host was restored from SnapshotID; Swapped is then false.
	RolledBack bool `json:"rolled_back"`
	// RollbackError is set when that rollback itself failed (the host holds
	// further updates until `lotan rollback clear-hold --host`).
	RollbackError string `json:"rollback_error,omitempty"`
	// ServiceWarnings are the warnings of the best-effort refresh of the installed OS service
	// units after the swap; the swap is never rolled back for them.
	ServiceWarnings []string `json:"service_warnings,omitempty"`
}

// runUpdateSubcommand swaps in the newest release on the chosen channel (--channel,
// else the [update] channel, else stable) and has the new binary reconcile the
// user-scope assets; --assets-only is the child contract that reconcile step
// runs (and a standalone way to refresh assets). In every scope (source,
// consumer, or outside a repo), update targets the user scope only and never
// reconciles any repository checkout.
func runUpdateSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(updateSubcommand)
	removed := addRemovedScopeFlags(fs)
	assetsOnly := fs.Bool("assets-only", false, updateAssetsOnlyUsage)
	channelFlag := fs.String("channel", "", updateChannelUsage)
	if code, ok := parseNoPositional(fs, argv, updateUsage, stdout, stderr); !ok {
		return code
	}
	forceUser, code, ok := removed.checkLegacyUser(updateSubcommand, stderr)
	if !ok {
		return code
	}
	if *assetsOnly && fs.Changed("channel") {
		if _, err := fmt.Fprintf(stderr, "%s: %s: --channel has no effect with --assets-only, which never contacts GitHub\n", config.Program, updateSubcommand); err != nil {
			return exitUsage
		}
		return exitUsage
	}
	fail := func(err error) int { return updateFail(stderr, err) }
	rs, err := resolveScope(opts, forceUser)
	if err != nil {
		return fail(err)
	}
	userTarget, err := resolveUserTarget(rs.layout)
	if err != nil {
		return fail(err)
	}
	if *assetsOnly {
		code, err := updateAssetsOnly(rs, userTarget, opts, stdout, stderr)
		if err != nil {
			return fail(err)
		}
		return code
	}
	if !update.WatchEligible(version) {
		if _, err := fmt.Fprintf(stderr, "%s: %s: this binary's version %q is not a release build; only a release build can be replaced by a newer release. Run `%s update --assets-only` to reconcile the installed agent assets from this binary's payload.\n",
			config.Program, updateSubcommand, version, config.Program); err != nil {
			return exitUsage
		}
		return exitError
	}
	ch, code, ok := resolveUpdateChannel(opts, forceUser, *channelFlag, fs.Changed("channel"), stderr)
	if !ok {
		return code
	}
	return updateApplyAndEmit(ch, opts, forceUser, rs, userTarget, stdout, stderr)
}

// updateApplyAndEmit swaps in the newest release on ch and prints the outcome.
func updateApplyAndEmit(ch update.Channel, opts options, forceUser bool, rs resolvedScope, userTarget install.Target, stdout, stderr io.Writer) int {
	fail := func(err error) int { return updateFail(stderr, err) }
	repoRoot := ""
	if rs.inRepo {
		repoRoot = rs.layout.RepoRoot
	}
	soak, keep := updateRollbackSettings(opts, forceUser)
	res, err := applyUpdate(update.Request{Current: version, RepoRoot: repoRoot,
		Targets: []install.Target{userTarget}, JSON: opts.json, Channel: ch,
		VerifyHealth: userTarget.Scope == install.ScopeUser, SoakDuration: soak, KeepSnapshots: keep})
	if err != nil {
		if res.RolledBack || res.RollbackError != "" {
			return updateEmitRolledBack(res, ch, err, opts.json, stdout, stderr)
		}
		return fail(err)
	}
	if !res.Swapped {
		if runningNightlyOnStable(ch) {
			if _, err := fmt.Fprintf(stderr, "%s: %s: %s\n", config.Program, updateSubcommand, nightlyOnStableNotice()); err != nil {
				return exitUsage
			}
		}
		code, err := updateEmitCurrent(res, ch, rs, userTarget, opts, stdout, stderr)
		if err != nil {
			return fail(err)
		}
		return code
	}
	return updateEmitSwapped(res, ch, opts.json, stdout, stderr)
}

// updateConfig loads the configuration update reads (the [update] table). Under the deprecated
// --user it reads the user-global layers only and never the repository that --repo,
// $LOTAN_REPO or the working directory names.
func updateConfig(opts options, forceUser bool) (config.Config, error) {
	if forceUser {
		return resolveUserConfig(opts)
	}
	return buildConfig(opts)
}

// updateRollbackSettings is the [update] soak window and snapshot retention
// the swap runs with. A configuration that cannot load falls back to no soak
// and the default retention: update is the repair path for a binary that does
// not know a key the configuration now carries (see updateChannel).
func updateRollbackSettings(opts options, forceUser bool) (soak time.Duration, keep int) {
	cfg, err := updateConfig(opts, forceUser)
	if err != nil {
		return 0, config.DefaultRollbackKeepSnapshots
	}
	return time.Duration(cfg.Update.SoakSeconds) * time.Second, cfg.Update.RollbackKeepSnapshots
}

// updateEmitRolledBack reports an update whose swapped binary failed its
// post-swap health or soak check: the host was restored from the pre-upgrade
// snapshot (rolled_back), or the restore itself failed (rollback_error). The
// document goes to stdout with --json; the failure is always on stderr and the
// exit status is the runtime-error one.
func updateEmitRolledBack(res update.Result, ch update.Channel, cause error, asJSON bool, stdout, stderr io.Writer) int {
	out := updateDocument{From: res.From, To: res.To, Swapped: false, Exe: res.Exe, Assets: []json.RawMessage{}, Channel: string(ch),
		SnapshotID: res.SnapshotID, RolledBack: res.RolledBack, RollbackError: res.RollbackError}
	if asJSON {
		emitTo(stdout, stderr, out, "", true)
	}
	return updateFail(stderr, cause)
}

// updateAssetsOnly reconciles the user scope from this binary and prints the result.
func updateAssetsOnly(rs resolvedScope, userTarget install.Target, opts options, stdout, stderr io.Writer) (int, error) {
	doc, text, code, err := updateReconcileAssets(rs, userTarget, opts, stderr)
	if err != nil {
		return 0, err
	}
	// The internal child of update.Apply / update.Rollback runs with a scrubbed environment, so
	// it leaves the service refresh to its parent, which has the real one.
	if os.Getenv(update.ChildEnvVar) == "" {
		if exe, exeErr := serviceExecutable(); exeErr == nil {
			doc.ServiceWarnings = refreshServicesAfterUpdate(exe)
			for _, w := range doc.ServiceWarnings {
				text += "\nwarning: " + w
			}
		}
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), opts.json)
	return code, nil
}

// resolveUpdateChannel resolves the update channel; on failure it has printed
// the error and returns the usage exit code with ok false.
func resolveUpdateChannel(opts options, forceUser bool, flagVal string, changed bool, stderr io.Writer) (update.Channel, int, bool) {
	ch, err := updateChannel(opts, forceUser, flagVal, changed, stderr)
	if err != nil {
		updateFail(stderr, err)
		return "", exitUsage, false
	}
	return ch, 0, true
}

// updateFail prints err as an update failure and returns the runtime-error
// exit status.
func updateFail(stderr io.Writer, err error) int {
	if _, werr := fmt.Fprintf(stderr, "%s: %s: %s\n", config.Program, updateSubcommand, term.ScrubTerminalText(err.Error())); werr != nil {
		return exitUsage
	}
	return refusalExit(err)
}

// exitUnsafeHome is init's and update's status for a refused unsafe home path.
const exitUnsafeHome = 1

// refusalExit is the exit status of a failed init or update: 1 when it
// refused an unsafe home path (install.UnsafeCoreRootError), else exitError.
func refusalExit(err error) int {
	if install.IsUnsafeCoreRoot(err) {
		return exitUnsafeHome
	}
	return exitError
}

// updateEmitCurrent reconciles the user scope from this binary after an update
// found nothing newer, and prints the combined document.
func updateEmitCurrent(res update.Result, ch update.Channel, rs resolvedScope, userTarget install.Target, opts options, stdout, stderr io.Writer) (int, error) {
	doc, text, code, err := updateReconcileAssets(rs, userTarget, opts, stderr)
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return 0, err
	}
	out := updateDocument{From: res.From, To: res.To, Swapped: false, Exe: res.Exe, Assets: []json.RawMessage{raw}, Channel: string(ch),
		SnapshotID: res.SnapshotID}
	noun := "stable"
	if ch == update.ChannelNightly {
		noun = "stable or nightly"
	}
	text = fmt.Sprintf("shachar %s is current: no newer %s release is published\n", res.From, noun) + text
	emitTo(stdout, stderr, out, term.ScrubTerminalText(text), opts.json)
	return code, nil
}

// updateEmitSwapped prints the swap outcome with each child's reconcile output.
func updateEmitSwapped(res update.Result, ch update.Channel, asJSON bool, stdout, stderr io.Writer) int {
	out := updateDocument{From: res.From, To: res.To, Swapped: true, Exe: res.Exe, Server: res.Server, Siblings: res.Siblings, Assets: []json.RawMessage{}, Channel: string(ch),
		SnapshotID: res.SnapshotID}
	var text strings.Builder
	exeName := filepath.Base(res.Exe)
	fmt.Fprintf(&text, "updated %s %s -> %s at %s\nnote: a running loop with [reload] enabled re-execs onto it at its next service boundary\n", exeName, res.From, res.To, res.Exe)
	if res.Server != "" {
		server := filepath.Base(res.Server)
		fmt.Fprintf(&text, "updated %s at %s\nnote: a running %s keeps its version until it is restarted\n", server, res.Server, server)
	} else {
		fmt.Fprintf(&text, "note: release %s publishes no hub server for this platform; installed %s alone\n", res.To, exeName)
	}
	for _, s := range res.Siblings {
		fmt.Fprintf(&text, "installed %s at %s\n", filepath.Base(s), s)
	}
	if res.SnapshotID != "" {
		fmt.Fprintf(&text, "rollback snapshot: %s (see `%s rollback status --host`)\n", res.SnapshotID, config.Program)
	}
	for _, a := range res.Assets {
		_, _ = io.WriteString(stderr, term.ScrubTerminalText(a.Stderr))
		trimmed := strings.TrimSpace(a.Stdout)
		if json.Valid([]byte(trimmed)) {
			out.Assets = append(out.Assets, json.RawMessage(trimmed))
		} else {
			out.Assets = append(out.Assets, json.RawMessage("null"))
		}
		text.WriteString(a.Stdout)
	}
	// The swap is done and kept whatever happens here: a refresh that cannot run is a warning.
	out.ServiceWarnings = refreshServicesAfterUpdate(res.Exe)
	for _, w := range out.ServiceWarnings {
		fmt.Fprintf(&text, "warning: %s\n", w)
	}
	emitTo(stdout, stderr, out, term.ScrubTerminalText(text.String()), asJSON)
	if res.AssetsOK() {
		return exitOK
	}
	return exitDrift
}

// updateReconcileAssets runs the 4-step user-scope reconcile pipeline:
//  1. MigrateUserLayout for the current repository (global part outside one).
//  2. ReconcileRecorded on the user target (fresh install when ~/.lotan/user-assets
//     is empty on a host with legacy core, user record or registered repos).
//  3. Re-render every registered consumer whose RenderedRoot exists.
//  4. RetireCheckoutInstall for the current consumer repository (live = any live run).
func updateReconcileAssets(rs resolvedScope, userTarget install.Target, opts options, stderr io.Writer) (updateAssetsDocument, string, int, error) {
	if rs.scope == scopeConsumer {
		if err := requirePrivateRoot(rs.layout); err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
	}
	if _, err := install.MigrateUserLayout(rs.layout); err != nil {
		return updateAssetsDocument{}, "", 0, err
	}
	entries, err := install.ExpectedEntries(userTarget)
	if err != nil {
		return updateAssetsDocument{}, "", 0, err
	}
	rep, err := update.ReconcileRecorded(userTarget, version, entries)
	if err != nil {
		return updateAssetsDocument{}, "", 0, err
	}
	if rep.Installed && rep.OK() {
		replaced, err := rerenderRegisteredConsumers(rs.layout.HomeDir)
		reportReplaced(stderr, replaced...)
		if err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
	}
	var retireRep install.CheckoutRetireReport
	if rs.scope == scopeConsumer {
		cfg, cfgErr := resolveConfig(opts)
		live := true
		if cfgErr != nil {
			// Config could not be loaded (e.g. unknown key or unsafe private dir),
			// so effective state_dir is unknown: fail closed and defer checkout
			// retirement rather than probing DefaultConfig's legacy checkout path.
			cfg = config.DefaultConfig(rs.layout.RepoRoot)
			cfg.StateDir = rs.layout.DefaultStateDir
		} else {
			live = hasLiveRun(cfg)
		}
		roots := assetroots.Resolve(cfg, rs.layout)
		if retireRep, err = install.RetireCheckoutInstall(roots, live); err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
	}
	refused, body := renderReconcileReport(rep)
	doc := updateAssetsDocument{
		Scope: string(userTarget.Scope), Root: userTarget.Root, Installed: rep.Installed, OK: rep.OK(),
		Removed: rep.Removed, Written: append([]string{}, rep.Written...), Refused: refused,
		Unexpected:      append([]string{}, rep.Unexpected...),
		CheckoutRetired: retireRep.Removed, CheckoutDeferred: retireRep.Pending,
	}
	lines := append([]string{fmt.Sprintf("scope: %s (%s)", userTarget.Scope, term.ScrubName(userTarget.Root))}, body...)
	if !rep.Installed {
		lines = append(lines, fmt.Sprintf("note: nothing from this binary's payload is installed under %s; update keeps an existing install current and wrote nothing (installing is `init`'s job)", term.ScrubName(userTarget.Root)))
	}
	for _, p := range retireRep.Removed {
		lines = append(lines, "retired checkout: "+term.ScrubName(p))
	}
	for _, p := range retireRep.Pending {
		lines = append(lines, "deferred checkout retirement (run live): "+term.ScrubName(p))
	}
	lines = append(lines, reconcileSummary(rep))
	code := exitOK
	if rep.Installed && !rep.OK() {
		code = update.ExitRefused
	}
	return doc, strings.Join(lines, "\n"), code, nil
}

// requirePrivateRoot refuses, before anything is written, a private root (~/.lotan) that exists
// but is not private (0700, owner-owned, reached without a symlink, under a home only its owner
// can write). It is the check init's consumer onboarding meets when it registers the repository
// in ~/.lotan/repos.json, so update in a consumer repository refuses the same unsafe root with the
// same error and exit status. A missing root is not refused: the reconcile creates it private.
func requirePrivateRoot(layout config.Layout) error {
	dir, err := fspath.OpenPrivateDir(layout.GlobalDir(), false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return dir.Close()
}

// updateChannel resolves the release channel: the flag when set, else the
// [update] channel of the loaded configuration. A configuration that cannot
// load (or names an unknown channel) falls back to stable with a warning on
// stderr rather than failing.
func updateChannel(opts options, forceUser bool, flag string, set bool, stderr io.Writer) (update.Channel, error) {
	if set {
		ch, err := update.ParseChannel(flag)
		if err != nil {
			return "", err
		}
		return ch, nil
	}
	cfg, err := updateConfig(opts, forceUser)
	if err == nil {
		var ch update.Channel
		if ch, err = channelFromConfig(cfg); err == nil {
			return ch, nil
		}
	}
	if _, err := fmt.Fprintf(stderr, "%s: %s: warning: cannot load the configuration for the release channel; falling back to the stable channel (pass --channel to choose one): %s\n",
		config.Program, updateSubcommand, term.ScrubTerminalText(err.Error())); err != nil {
		return "", err
	}
	return update.ChannelStable, nil
}

func updateUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] update [--assets-only] [--channel stable|nightly]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Fetch the newest release of v<version> on tehomio/lotan on the chosen channel (stable: stable releases only, prereleases ignored; nightly: stable releases plus the nightly prereleases; never a downgrade), verify its checksum, and atomically swap the running binary; the new binary then reconciles the user-scope agent assets and registered consumer renders. Dev builds refuse. Running loops re-exec onto the new binary at their next service boundary. Before the swap the prior binaries and reconcile records are snapshotted under $XDG_STATE_HOME/lotan/rollback; a swapped binary that fails its health check (and the [update] soak_seconds window) is rolled back from that snapshot and its version held (see `lotan rollback`).\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Exit status: 0 swapped or current and assets reconciled, 1 an asset was refused or the new binary's reconcile failed, 2 a usage, network or I/O error."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json update`.\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n  --assets-only\n    \t%s\n  --channel\n    \t%s\n", updateAssetsOnlyUsage, updateChannelUsage); err != nil {
		return
	}
}
