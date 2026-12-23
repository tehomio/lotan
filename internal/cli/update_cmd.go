package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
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
	Scope      string          `json:"scope"`
	Root       string          `json:"root"`
	Installed  bool            `json:"installed"`
	OK         bool            `json:"ok"`
	Removed    []string        `json:"removed,omitempty"`
	Written    []string        `json:"written"`
	Refused    []updateRefusal `json:"refused"`
	Unexpected []string        `json:"unexpected"`
	// The repo scope of a git checkout is published, not written in place
	// (update.PublishRepoAssets): the pull request, its branch, whether
	// auto-squash-merge was requested, the fallback taken and any warning.
	PRURL     string `json:"pr_url,omitempty"`
	PRBranch  string `json:"pr_branch,omitempty"`
	AutoMerge bool   `json:"auto_merge,omitempty"`
	Fallback  string `json:"fallback,omitempty"`
	Warning   string `json:"warning,omitempty"`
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
}

// runUpdateSubcommand swaps in the newest release on the chosen channel (--channel,
// else the [update] channel, else stable) and has the new
// binary reconcile the installed assets; --assets-only is the child contract
// that reconcile step runs (and a standalone way to refresh assets).
func runUpdateSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(updateSubcommand)
	user := addScopeFlag(fs)
	assetsOnly := fs.Bool("assets-only", false, updateAssetsOnlyUsage)
	channelFlag := fs.String("channel", "", updateChannelUsage)
	if code, ok := parseNoPositional(fs, argv, updateUsage, stdout, stderr); !ok {
		return code
	}
	if *assetsOnly && fs.Changed("channel") {
		if _, err := fmt.Fprintf(stderr, "%s: %s: --channel has no effect with --assets-only, which never contacts GitHub\n", config.Program, updateSubcommand); err != nil {
			return exitUsage
		}
		return exitUsage
	}
	fail := func(err error) int { return updateFail(stderr, err) }
	target, repoTarget, err := resolveInstallTargets(opts, *user)
	if err != nil {
		return fail(err)
	}
	if *assetsOnly {
		code, err := updateAssetsOnly(target, opts.json, stdout, stderr)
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
	ch, code, ok := resolveUpdateChannel(opts, *channelFlag, fs.Changed("channel"), stderr)
	if !ok {
		return code
	}
	return updateApplyAndEmit(ch, opts, repoTarget.Root, target, stdout, stderr)
}

// updateApplyAndEmit swaps in the newest release on ch and prints the outcome.
func updateApplyAndEmit(ch update.Channel, opts options, repoRoot string, target install.Target, stdout, stderr io.Writer) int {
	fail := func(err error) int { return updateFail(stderr, err) }
	soak, keep := updateRollbackSettings(opts)
	res, err := applyUpdate(update.Request{Current: version, RepoRoot: repoRoot,
		Targets: []install.Target{target}, JSON: opts.json, Channel: ch,
		VerifyHealth: target.Scope == install.ScopeUser, SoakDuration: soak, KeepSnapshots: keep})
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
		code, err := updateEmitCurrent(res, ch, target, opts.json, stdout, stderr)
		if err != nil {
			return fail(err)
		}
		return code
	}
	return updateEmitSwapped(res, ch, opts.json, stdout, stderr)
}

// updateRollbackSettings is the [update] soak window and snapshot retention
// the swap runs with. A configuration that cannot load falls back to no soak
// and the default retention: update is the repair path for a binary that does
// not know a key the configuration now carries (see updateChannel).
func updateRollbackSettings(opts options) (soak time.Duration, keep int) {
	cfg, err := buildConfig(opts)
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

// updateAssetsOnly reconciles target from this binary and prints the result.
func updateAssetsOnly(target install.Target, asJSON bool, stdout, stderr io.Writer) (int, error) {
	doc, text, code, err := updateReconcileAssets(target)
	if err != nil {
		return 0, err
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), asJSON)
	return code, nil
}

// resolveUpdateChannel resolves the update channel; on failure it has printed
// the error and returns the usage exit code with ok false (only a bad
// --channel value fails: a configuration that cannot load falls back to
// stable with a warning, see updateChannel).
func resolveUpdateChannel(opts options, flagVal string, changed bool, stderr io.Writer) (update.Channel, int, bool) {
	ch, err := updateChannel(opts, flagVal, changed, stderr)
	if err != nil {
		updateFail(stderr, err)
		return "", exitUsage, false
	}
	return ch, 0, true
}

// updateFail prints err as an update failure and returns the runtime-error
// exit status. The error names filesystem-derived paths, so its text is
// scrubbed as verify's is.
func updateFail(stderr io.Writer, err error) int {
	if _, err := fmt.Fprintf(stderr, "%s: %s: %s\n", config.Program, updateSubcommand, term.ScrubTerminalText(err.Error())); err != nil {
		return exitUsage
	}
	return exitError
}

// updateEmitCurrent reconciles target from this binary after an update found
// nothing newer, and prints the combined document.
func updateEmitCurrent(res update.Result, ch update.Channel, target install.Target, asJSON bool, stdout, stderr io.Writer) (int, error) {
	doc, text, code, err := updateReconcileAssets(target)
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
	emitTo(stdout, stderr, out, term.ScrubTerminalText(text), asJSON)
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
	emitTo(stdout, stderr, out, term.ScrubTerminalText(text.String()), asJSON)
	if res.AssetsOK() {
		return exitOK
	}
	return exitDrift
}

// updateReconcileAssets reconciles target from this binary's payload and,
// for a release build, records this version as the one that last reconciled
// it (so a loop start of the same release leaves it alone). The repo scope is
// published through a pull request (update.PublishRepoAssets), which falls
// back to the in-place reconcile outside a git checkout; the user scope is
// always reconciled in place.
func updateReconcileAssets(target install.Target) (updateAssetsDocument, string, int, error) {
	var pub update.PublishResult
	if target.Scope == install.ScopeRepo {
		var err error
		if pub, err = update.PublishRepoAssets(update.PublishRequest{Target: target, Version: version}); err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
	} else {
		entries, err := install.ExpectedEntries(target)
		if err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
		if pub.Reconcile, err = update.ReconcileRecorded(target, version, entries); err != nil {
			return updateAssetsDocument{}, "", 0, err
		}
	}
	rep := pub.Reconcile
	refused, body := renderReconcileReport(rep)
	doc := updateAssetsDocument{
		Scope: string(target.Scope), Root: target.Root, Installed: rep.Installed, OK: rep.OK(),
		Removed: rep.Removed, Written: append([]string{}, rep.Written...), Refused: refused,
		Unexpected: append([]string{}, rep.Unexpected...),
		PRURL:      pub.PRURL, PRBranch: pub.Branch, AutoMerge: pub.AutoMerge, Fallback: pub.Fallback, Warning: pub.Warning,
	}
	lines := append([]string{fmt.Sprintf("scope: %s (%s)", target.Scope, term.ScrubName(target.Root))}, body...)
	lines = append(lines, publishLines(pub)...)
	if !rep.Installed {
		lines = append(lines, fmt.Sprintf("note: nothing from this binary's payload is installed under %s; update keeps an existing install current and wrote nothing (installing is `init`'s job)", term.ScrubName(target.Root)))
	}
	lines = append(lines, reconcileSummary(rep))
	code := exitOK
	if rep.Installed && !rep.OK() {
		code = update.ExitRefused
	}
	return doc, strings.Join(lines, "\n"), code, nil
}

// publishLines describes a repo-scope publish: the pull request, or the
// branch kept locally, and any warning. Empty for an in-place reconcile.
func publishLines(pub update.PublishResult) []string {
	var lines []string
	switch {
	case pub.PRURL != "":
		merge := "auto-merge requested"
		if !pub.AutoMerge {
			merge = "auto-merge not enabled"
		}
		lines = append(lines, fmt.Sprintf("published: %s (branch %s, %s); the checkout was not modified", pub.PRURL, pub.Branch, merge))
	case pub.Fallback == update.FallbackLocalBranch && pub.Branch != "":
		lines = append(lines, fmt.Sprintf("not published: kept on local branch %s; the checkout was not modified", pub.Branch))
	case pub.Fallback == update.FallbackLocalBranch || pub.Fallback == update.FallbackNotPublished:
		lines = append(lines, "not published; the checkout was not modified")
	}
	if pub.Warning != "" {
		lines = append(lines, "warning: "+pub.Warning)
	}
	return lines
}

// updateChannel resolves the release channel: the flag when set, else the
// [update] channel of the loaded configuration. A configuration that cannot
// load (or names an unknown channel) falls back to stable with a warning on
// stderr rather than failing: update is the repair path for an older binary
// that does not know a key the configuration now carries, so it must not
// depend on that configuration loading. Stable is the safe fallback because
// it can never pull a nightly the fleet did not opt into.
func updateChannel(opts options, flag string, set bool, stderr io.Writer) (update.Channel, error) {
	if set {
		ch, err := update.ParseChannel(flag)
		if err != nil {
			return "", err
		}
		return ch, nil
	}
	cfg, err := buildConfig(opts)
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
	if _, err := fmt.Fprintf(w, "usage: %s [options] update [--user] [--assets-only] [--channel stable|nightly]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Fetch the newest release of v<version> on tehomio/lotan on the chosen channel (stable: stable releases only, prereleases ignored; nightly: stable releases plus the nightly prereleases; never a downgrade), verify its checksum, and atomically swap the running binary; the new binary then reconciles the installed agent assets. Dev builds refuse. Running loops re-exec onto the new binary at their next service boundary. Before the swap the prior binaries and reconcile records are snapshotted under $XDG_STATE_HOME/lotan/rollback; a swapped binary that fails its health check (and the [update] soak_seconds window) is rolled back from that snapshot and its version held (see `lotan rollback`).\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Exit status: 0 swapped or current and assets reconciled, 1 an asset was refused or the new binary's reconcile failed, 2 a usage, network or I/O error."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json update --user`.\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n  --user\n    \t%s\n  --assets-only\n    \t%s\n  --channel\n    \t%s\n", scopeFlagUsage, updateAssetsOnlyUsage, updateChannelUsage); err != nil {
		return
	}
}
