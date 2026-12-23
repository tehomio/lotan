package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const initSubcommand = "init"

const initYesUsage = "install without asking for confirmation (non-interactive); required when stdin is not a terminal and there is anything to write"

// initStdin and initStdinIsTerminal are the prompt's test seams.
var initStdin io.Reader = os.Stdin

var initStdinIsTerminal = func() bool { return isTerminal(os.Stdin) }

// isTerminal reports whether f is a terminal: the termios read ioctl succeeds on
// it. A character device that is not a terminal (/dev/null) is not one, which an
// os.ModeCharDevice test got wrong (tevel-m9zu6.183).
func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlReadTermios)
	return err == nil
}

type initDocument struct {
	Scope            string               `json:"scope"`
	Root             string               `json:"root"`
	OK               bool                 `json:"ok"`
	AlreadyInstalled bool                 `json:"already_installed"`
	Written          []string             `json:"written"`
	Refused          []updateRefusal      `json:"refused"`
	Unexpected       []string             `json:"unexpected"`
	Shadowed         []string             `json:"shadowed"`
	Harness          []harnessDestination `json:"harness"`
	Telemetry        initTelemetry        `json:"telemetry"`
	// Activation reports the repo scope's .pi/settings.json re-activation; it
	// is absent in the user scope and when the checkout has no persona profile.
	Activation *initActivation `json:"activation,omitempty"`
}

// initActivation is the outcome of re-activating .pi/settings.json.
type initActivation struct {
	Profile  string `json:"profile,omitempty"`
	Settings string `json:"settings,omitempty"`
	// Changed is true when init wrote Settings.
	Changed bool `json:"changed"`
	// Error is set when the settings could not be re-activated (an ambiguous
	// profile choice or an unreadable input); init still reports the install.
	Error string `json:"error,omitempty"`
	// failed marks an Error that is not an ambiguous profile choice; init then
	// exits 2 (an ambiguous choice is a note: `shachar activate <profile>` resolves it).
	failed bool
}

func (a *initActivation) line() string {
	switch {
	case a == nil:
		return ""
	case a.Error != "":
		return "activation: .pi/settings.json not updated: " + a.Error
	case a.Changed:
		return fmt.Sprintf("activated: .pi/settings.json (profile %s)", a.Profile)
	}
	return ""
}

// initSettingsDrift reports the profile whose activated .pi/settings.json
// differs from the checkout's (empty when it matches, the checkout has no
// persona profile or the check cannot run yet: the post-install Sync decides).
// It never writes.
func initSettingsDrift(target install.Target) string {
	if target.Scope != install.ScopeRepo {
		return ""
	}
	rep, err := activation.Check(target.Root, nil)
	if err != nil || rep.Skipped || !rep.Drifted {
		return ""
	}
	return rep.Profile
}

// initActivate re-activates .pi/settings.json of the repo scope after the
// payload is installed, so a refreshed tiers.toml reaches Pi at once. It
// returns nil when the checkout has no persona profile.
func initActivate(target install.Target) *initActivation {
	res, err := activation.Sync(target.Root)
	switch {
	case err != nil:
		return &initActivation{Error: err.Error(), failed: !errors.Is(err, activation.ErrAmbiguousProfile)}
	case res.Skipped:
		return nil
	}
	return &initActivation{Profile: res.Profile, Settings: res.Settings, Changed: res.Changed}
}

// initState is what init learns about a scope before it decides anything.
type initState struct {
	target, repo install.Target
	entries      []archive.Entry
	before       install.Report
	shadowed     []string
}

// gatherInitState resolves the targets, checks the scope root and verifies it.
func gatherInitState(opts options, user bool) (initState, error) {
	var st initState
	var err error
	if st.target, st.repo, err = resolveInstallTargets(opts, user); err != nil {
		return st, err
	}
	if err = initCheckRoot(st.target); err != nil {
		return st, err
	}
	if st.entries, err = install.ExpectedEntries(st.target); err != nil {
		return st, err
	}
	if st.before, err = install.Verify(st.target, st.entries); err != nil {
		return st, err
	}
	st.shadowed, err = userShadows(st.target, st.repo, st.entries)
	return st, err
}

// runInitSubcommand installs the agent assets and formulas this binary carries
// into a scope, from nothing if need be. It writes no asset when every asset
// already matches (the telemetry step may still write the user OTLP file), and otherwise shows the plan and asks (unless --yes);
// a refusal-only plan writes nothing, so it asks nothing.
// With --yes it never reads, stats or otherwise touches stdin, so an inherited
// open pipe nobody writes cannot block it
// (TestInitYesCompletesWithAnOpenNeverWrittenStdinPipe).
func runInitSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(initSubcommand)
	user := addScopeFlag(fs)
	yes := fs.Bool("yes", false, initYesUsage)
	stealth := fs.Bool("stealth", false, initStealthUsage)
	var modes initSubmodes
	fs.BoolVar(&modes.migrate, "migrate-state", false, initMigrateUsage)
	fs.BoolVar(&modes.rollback, "rollback-state", false, initRollbackUsage)
	fs.BoolVar(&modes.seed, "seed-local-telemetry", false, initSeedUsage)
	if code, ok := parseNoPositional(fs, argv, initUsage, stdout, stderr); !ok {
		return code
	}
	if *stealth && modes.count() > 0 {
		if _, err := fmt.Fprintf(stderr, "%s: %s: --stealth does not combine with --migrate-state, --rollback-state or --seed-local-telemetry; nothing changed\n", config.Program, initSubcommand); err != nil {
			return exitUsage
		}
		return exitUsage
	}
	// The migration, rollback and seed workflows return here, before any payload, record, Vault
	// or telemetry step.
	if code, handled := runInitSubmode(modes, *user, *yes, opts, stdout, stderr); handled {
		return code
	}
	fail := func(err error) int {
		if _, err := fmt.Fprintf(stderr, "%s: %s: %v\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error())); err != nil {
			return exitUsage
		}
		return exitError
	}
	if *stealth {
		if *user {
			if _, err := fmt.Fprintf(stderr, "%s: %s: --stealth and --user are mutually exclusive; nothing written\n", config.Program, initSubcommand); err != nil {
				return exitUsage
			}
			return exitUsage
		}
		return runInitStealth(*yes, opts, stdout, stderr, fail)
	}
	st, err := gatherInitState(opts, *user)
	if err != nil {
		return fail(err)
	}
	// gatherInitState only reads; nothing below may write while a migration is pending.
	if err := initRefusePendingMigration(opts); err != nil {
		return fail(err)
	}
	target, repoTarget, entries, shadowed := st.target, st.repo, st.entries, st.shadowed
	create, overwrite, retire, refuse, unexpected := initPlan(st.before)
	// A drifted .pi/settings.json is written even when every payload asset
	// matches, so it bypasses the no-op shortcut and joins the plan; a plan that
	// refuses writes no settings (Sync runs only after a clean install).
	settingsProfile := ""
	if len(refuse) == 0 {
		settingsProfile = initSettingsDrift(target)
	}
	if len(create)+len(overwrite)+len(retire)+len(refuse) == 0 && settingsProfile == "" {
		if err := update.RecordMatching(target, version, entries); err != nil {
			return fail(err)
		}
		return initEmitNoOp(st, unexpected, opts, stdout, stderr)
	}
	// A refusal-only plan writes nothing, so it asks nothing.
	if !*yes && (len(create)+len(overwrite)+len(retire) > 0 || settingsProfile != "") {
		if code, ok := initConfirm(target, len(create), overwrite, retire, refuse, settingsProfile, stderr); !ok {
			return code
		}
	}
	// When Install writes nothing (every write refused) InstallRecorded records
	// only over an absent or older record, as RecordMatching does: a write-nothing
	// init never lowers a newer release's record.
	rep, err := update.InstallRecorded(target, version, entries)
	if err != nil {
		return fail(err)
	}
	refused, body := renderReconcileReport(rep)
	doc := initDocument{
		Scope: string(target.Scope), Root: target.Root, OK: rep.OK(),
		AlreadyInstalled: len(create)+len(overwrite)+len(retire)+len(refuse) == 0,
		Written:          append([]string{}, rep.Written...), Refused: refused,
		Unexpected: append([]string{}, rep.Unexpected...), Shadowed: append([]string{}, shadowed...),
	}
	if target.Scope == install.ScopeRepo && rep.OK() {
		doc.Activation = initActivate(target)
	}
	doc.Harness = harnessDestinations(target)
	tel := runInitTelemetry(opts)
	doc.Telemetry = tel
	lines := append([]string{fmt.Sprintf("scope: %s (%s)", target.Scope, term.ScrubName(target.Root))}, body...)
	if l := doc.Activation.line(); l != "" {
		lines = append(lines, l)
	}
	lines = append(lines, shadowNoteLines(shadowed, repoTarget)...)
	lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
	if target.Scope == install.ScopeRepo {
		lines = append(lines, repoHarnessInitNote())
	}
	lines = append(lines, reconcileSummary(rep), tel.line())
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if !rep.OK() {
		return exitDrift
	}
	if doc.Activation != nil && doc.Activation.failed {
		return exitError
	}
	return exitOK
}

// initEmitNoOp reports that every payload asset already matches; it writes no
// asset (a release build may record itself, update.RecordMatching, done by the
// caller), and it runs the telemetry step, which may still write the user OTLP file.
func initEmitNoOp(st initState, unexpected []string, opts options, stdout, stderr io.Writer) int {
	target, repo, shadowed := st.target, st.repo, st.shadowed
	doc := initDocument{
		Scope: string(target.Scope), Root: target.Root, OK: true, AlreadyInstalled: true,
		Written: []string{}, Refused: []updateRefusal{}, Unexpected: append([]string{}, unexpected...),
		Shadowed: append([]string{}, shadowed...), Harness: harnessDestinations(target),
	}
	doc.Telemetry = runInitTelemetry(opts)
	lines := []string{fmt.Sprintf("scope: %s (%s)", target.Scope, term.ScrubName(target.Root))}
	lines = append(lines, unexpectedLines(unexpected)...)
	lines = append(lines, "already installed: every payload asset matches; no asset written")
	if len(unexpected) > 0 {
		lines = append(lines, fmt.Sprintf("note: %d unexpected file(s) are left in place; `%s verify` reports them", len(unexpected), config.Program))
	}
	lines = append(lines, shadowNoteLines(shadowed, repo)...)
	lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
	if target.Scope == install.ScopeRepo {
		lines = append(lines, repoHarnessInitNote())
	}
	lines = append(lines, doc.Telemetry.line())
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	return exitOK
}

// initConfirm shows the plan on stderr and reads one answer from stdin. ok is
// false (with the exit code to return) when nothing may be written.
func initConfirm(target install.Target, creates int, overwrite, retire []string, refuse []install.Asset, settingsProfile string, stderr io.Writer) (int, bool) {
	if !initStdinIsTerminal() {
		if _, err := fmt.Fprintf(stderr, "%s: %s: stdin is not a terminal; pass --yes to install without prompting (nothing written)\n", config.Program, initSubcommand); err != nil {
			return exitUsage, false
		}
		return exitUsage, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s will install into %s (%s scope):\n", config.Program, initSubcommand, term.ScrubName(target.Root), target.Scope)
	if creates > 0 {
		fmt.Fprintf(&b, "  create     %d asset(s)\n", creates)
	}
	for _, p := range overwrite {
		fmt.Fprintf(&b, "  overwrite  %s (modified locally)\n", p)
	}
	for _, p := range retire {
		fmt.Fprintf(&b, "  retire     %s (generated Pi persona at its old path)\n", p)
	}
	for _, a := range refuse {
		outcome := "left in place"
		if a.State == install.Missing {
			outcome = "not written"
		}
		fmt.Fprintf(&b, "  refuse     %s (%s; %s)\n", a.Path, a.Detail, outcome)
	}
	if settingsProfile != "" {
		fmt.Fprintf(&b, "  activate   %s (profile %s; out of date)\n", activation.SettingsPath, term.ScrubName(settingsProfile))
	}
	for _, d := range target.HarnessDestinations() {
		fmt.Fprintf(&b, "  harness    %s -> %s\n", d.Root, term.ScrubName(d.Path))
	}
	b.WriteString("Proceed? [y/N] ")
	_, _ = io.WriteString(stderr, term.ScrubTerminalText(b.String()))
	line, err := bufio.NewReader(initStdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		if _, err := fmt.Fprintf(stderr, "%s: %s: cannot read the answer: %s; nothing written\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error())); err != nil {
			return exitUsage, false
		}
		return exitError, false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	if answer != "y" && answer != "yes" {
		if _, err := fmt.Fprintf(stderr, "%s: %s: aborted; nothing written\n", config.Program, initSubcommand); err != nil {
			return exitUsage, false
		}
		return exitUsage, false
	}
	return 0, true
}

func initUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] init [--user | --stealth] [--yes]\n       %s [--repo PATH] init --migrate-state | --rollback-state | --seed-local-telemetry\n\n", config.Program, config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Install the agent-asset suite and bd formulas this binary carries, and, in the repo scope only, the harness adapters rendered from it (at the paths .lotan/adapters/adapter.toml routes them to; the user scope gets the payload alone), into a scope, from nothing if need be: missing assets are written, locally modified ones are overwritten (after confirmation), unexpected files are left in place, generated Pi personas at their old paths are retired once their replacements match, and nothing is written through a symlink or non-directory below the scope root. When every asset already matches it writes no asset (a release build still records itself as the scope's reconciling release when no release, or only an older one, is recorded). Without --yes it shows the plan and asks before writing (a plan that only refuses asks nothing); with stdin not a terminal (a pipe, a file, /dev/null) it refuses instead of prompting. The scope root must already exist. Harness assets install to the harness's user directory in the user scope only; the repo scope neither installs nor judges them and prints one note pointing at --user. After installing (or finding everything installed) it configures user telemetry from the [telemetry] table: with an endpoint it reads the OTLP credential from the one inferred source (the operator's existing vault session, the environment variable credential_env names, or the private file credential_file names), if any, and writes the user OTLP file; with enabled = false it contacts no credential source and writes the disabled marker instead (telemetry: disabled); with no endpoint it writes only the configured attributes, or removes a disabled marker. This never changes the exit status. In the repo scope, when .pi/persona-profiles/ holds a persona profile, it also re-activates .pi/settings.json (as `shachar activate` would) whenever that file differs from what the profile and tiers.toml render, even when every payload asset already matches; it is part of the plan, and reported as `activation` in --json output. A checkout with no profile is left alone. While legacy per-checkout state or an unfinished migration exists, init refuses before writing anything.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "--stealth installs in zero-commit mode and writes nothing in the repository: the core assets go to ~/.lotan/user-assets (harness assets to the harness's user directory), the bd tracker is initialized under ~/.lotan/repos/<key>/tracker, the adapters (pointing at the absolute core sources) and the activated .pi/settings.json are rendered under ~/.lotan/repos/<key>/rendered, and [repo] mode = \"stealth\" and [tracker] shape = \"local\" are added to the home-local config when unset.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "--migrate-state and --rollback-state preview the attended state migration (paths and counts only), then act only after a typed confirmation on a terminal; stop every loop and serve for the repository first. --seed-local-telemetry adds the [telemetry] source table piped on stdin to the home-local config when it defines no telemetry yet. These three are exclusive and accept none of --user, --yes, --json, --config or --state-dir.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Exit status: 0 installed or already installed, 1 an asset was refused, 2 a usage or I/O error, a declined prompt, or no terminal without --yes (nothing written)."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json init --yes`.\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n  --user\n    \t%s\n  --stealth\n    \t%s\n  --yes\n    \t%s\n  --migrate-state\n    \t%s\n  --rollback-state\n    \t%s\n  --seed-local-telemetry\n    \t%s\n",
		scopeFlagUsage, initStealthUsage, initYesUsage, initMigrateUsage, initRollbackUsage, initSeedUsage); err != nil {
		return
	}
}

// initPlan classifies the pre-write verification into the paths init would
// create, overwrite, refuse (install.Unwritable: missing or modified entries
// reconcile is certain to refuse, never written) and merely leave in place
// (unexpected).
func initPlan(before install.Report) (create, overwrite, retire []string, refuse []install.Asset, unexpected []string) {
	for _, a := range before.Assets {
		switch {
		case install.Unwritable(a):
			refuse = append(refuse, a)
		case a.State == install.Missing:
			create = append(create, a.Path)
		case a.State == install.Modified && a.IsLegacyPersona():
			retire = append(retire, a.Path)
		case a.State == install.Modified:
			overwrite = append(overwrite, a.Path)
		case a.State == install.Unexpected:
			unexpected = append(unexpected, a.Path)
		}
	}
	if slices.ContainsFunc(refuse, install.Asset.IsLegacyPersona) {
		return nil, nil, nil, refuse, unexpected // Reconcile refuses the whole plan.
	}
	return create, overwrite, retire, refuse, unexpected
}

// renderReconcileReport renders the wrote/refused/unexpected lines of a
// reconcile report (shared by init and update) and the refusals as JSON rows.
func renderReconcileReport(rep install.ReconcileReport) (refused []updateRefusal, lines []string) {
	refused = []updateRefusal{}
	for _, p := range rep.Removed {
		lines = append(lines, "removed retired overlay formula: "+term.ScrubName(p))
	}
	for _, p := range rep.Written {
		lines = append(lines, "wrote       "+p)
	}
	for _, p := range rep.Retired {
		lines = append(lines, "retired     "+p)
	}
	for _, r := range rep.Refused {
		refused = append(refused, updateRefusal{Path: r.Path, Reason: r.Reason})
		lines = append(lines, fmt.Sprintf("refused     %s (%s)", r.Path, r.Reason))
	}
	lines = append(lines, unexpectedLines(rep.Unexpected)...)
	return refused, lines
}

// unexpectedLines renders the left-in-place rows. An unexpected path is a name
// read from disk, so it goes through term.ScrubName, which also strips newline
// and tab: the ScrubTerminalText applied to the whole document keeps newlines, so
// a newline in a file name would otherwise forge a report line. JSON stays exact.
func unexpectedLines(paths []string) []string {
	var lines []string
	for _, p := range paths {
		lines = append(lines, fmt.Sprintf("unexpected  %s (left in place)", term.ScrubName(p)))
	}
	return lines
}

// initCheckRoot fails before any plan or prompt when the scope root is not an
// existing directory: init never creates it (install.Install's contract), so
// asking first would only fail after consent.
func initCheckRoot(target install.Target) error {
	root := target.Root
	fi, err := os.Stat(root)
	if errors.Is(err, fs.ErrNotExist) && target.UserLayerDir != "" {
		return nil // the user core root: install.Install creates it
	}
	if err != nil {
		return fmt.Errorf("scope root: %w; init never creates it", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("scope root %s is not a directory; init never creates it", root)
	}
	return nil
}

// reconcileSummary is the closing summary line of a reconcile report.
func reconcileSummary(rep install.ReconcileReport) string {
	return fmt.Sprintf("summary: %d written, %d refused, %d unexpected left in place", len(rep.Written), len(rep.Refused), len(rep.Unexpected))
}
