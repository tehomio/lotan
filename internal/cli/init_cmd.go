package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/update"
)

const initSubcommand = "init"

const initYesUsage = "install without asking for confirmation (non-interactive); required when stdin is not a terminal and there is anything to write"

// initStdin and initStdinIsTerminal are the prompt's test seams.
var initStdin io.Reader = os.Stdin

var initStdinIsTerminal = func() bool { return isTerminal(os.Stdin) }

// initRunner runs bd for externalized consumer trackers; nil means process.Default.
// A test seam.
var initRunner process.Runner

// initSandboxHost is the machine the sandbox probe decides against; the zero
// value means the real host. A test seam.
var initSandboxHost sandbox.Host

// isTerminal reports whether f is a terminal: the termios read ioctl succeeds on
// it. A character device that is not a terminal (/dev/null) is not one, which an
// os.ModeCharDevice test got wrong (tevel-m9zu6.183).
func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlReadTermios)
	return err == nil
}

type initDocument struct {
	Scope              string               `json:"scope"`
	Root               string               `json:"root"`
	OK                 bool                 `json:"ok"`
	AlreadyInstalled   bool                 `json:"already_installed"`
	CoreRoot           string               `json:"core_root,omitempty"`
	RenderedRoot       string               `json:"rendered_root,omitempty"`
	TrackerDir         string               `json:"tracker_dir,omitempty"`
	Written            []string             `json:"written"`
	Refused            []updateRefusal      `json:"refused"`
	Unexpected         []string             `json:"unexpected"`
	Shadowed           []string             `json:"shadowed"`
	Harness            []harnessDestination `json:"harness"`
	Rendered           int                  `json:"rendered,omitempty"`
	Settings           string               `json:"settings,omitempty"`
	UserSettings       string               `json:"user_settings,omitempty"`
	TrackerInitialized bool                 `json:"tracker_initialized,omitempty"`
	ConfigWritten      bool                 `json:"config_written,omitempty"`
	SandboxBackend     string               `json:"sandbox_backend,omitempty"`
	SandboxNetwork     string               `json:"sandbox_network,omitempty"`
	SandboxWarning     string               `json:"sandbox_warning,omitempty"`
	CheckoutRetired    []string             `json:"checkout_retired,omitempty"`
	CheckoutDeferred   []string             `json:"checkout_deferred,omitempty"`
	Telemetry          initTelemetry        `json:"telemetry"`
	// Activation reports the source scope's .pi/settings.json re-activation; it
	// is absent outside source scope and when the checkout has no persona profile.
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

// initActivate re-activates .pi/settings.json of the source scope after the
// payload is installed, so a refreshed tiers.toml reaches Pi at once, and
// reports any model binding it replaced on stderr. It returns nil when the
// checkout has no persona profile.
func initActivate(target install.Target, stderr io.Writer) *initActivation {
	res, err := activation.Sync(target.Root)
	switch {
	case err != nil:
		return &initActivation{Error: err.Error(), failed: !errors.Is(err, activation.ErrAmbiguousProfile)}
	case res.Skipped:
		return nil
	}
	reportReplaced(stderr, res.Replaced)
	return &initActivation{Profile: res.Profile, Settings: res.Settings, Changed: res.Changed}
}

// runInitSubcommand installs the agent assets and formulas this binary carries
// according to the detected scope (source, consumer, or user outside a repo).
func runInitSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(initSubcommand)
	removed := addRemovedScopeFlags(fs)
	yes := fs.Bool("yes", false, initYesUsage)
	var modes initSubmodes
	fs.BoolVar(&modes.migrate, "migrate-state", false, initMigrateUsage)
	fs.BoolVar(&modes.rollback, "rollback-state", false, initRollbackUsage)
	fs.BoolVar(&modes.seed, "seed-local-telemetry", false, initSeedUsage)
	if code, ok := parseNoPositional(fs, argv, initUsage, stdout, stderr); !ok {
		return code
	}
	forceUser, code, ok := removed.checkLegacyUser(initSubcommand, stderr)
	if !ok {
		return code
	}
	if forceUser && modes.count() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: %s: --user cannot be combined with %s; nothing changed\n", config.Program, initSubcommand, modes.flag())
		return exitUsage
	}
	// The migration, rollback and seed workflows return here, before any payload, record, Vault
	// or telemetry step.
	if code, handled := runInitSubmode(modes, *yes, opts, stdout, stderr); handled {
		return code
	}
	fail := func(err error) int {
		if _, werr := fmt.Fprintf(stderr, "%s: %s: %v\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error())); werr != nil {
			return exitUsage
		}
		return refusalExit(err)
	}
	rs, err := resolveScope(opts, forceUser)
	if err != nil {
		return fail(err)
	}
	switch rs.scope {
	case scopeSource:
		return runInitSource(rs, *yes, opts, stdout, stderr, fail)
	case scopeConsumer:
		return runInitConsumer(rs, *yes, opts, stdout, stderr, fail)
	default:
		return runInitUser(rs, *yes, forceUser, opts, stdout, stderr, fail)
	}
}

// runInitSource runs repo-scope init in the Lotan source checkout.
func runInitSource(rs resolvedScope, yes bool, opts options, stdout, stderr io.Writer, fail func(error) int) int {
	target := rs.target
	if err := initCheckRoot(target); err != nil {
		return fail(err)
	}
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		return fail(err)
	}
	before, err := install.Verify(target, entries)
	if err != nil {
		return fail(err)
	}
	if err := initRefusePendingMigration(opts); err != nil {
		return fail(err)
	}
	// A refused config layer (an unsafe ~/.lotan file or directory) fails here, naming the layer,
	// before anything is written, as consumer init does. The full load waits until after the
	// install: it validates tier references against the checkout's own core, which init repairs.
	if err := checkConfigLayers(opts); err != nil {
		return fail(err)
	}
	create, overwrite, retire, refuse, unexpected := initPlan(before)
	settingsProfile := ""
	if len(refuse) == 0 {
		settingsProfile = initSettingsDrift(target)
	}
	if len(create)+len(overwrite)+len(retire)+len(refuse) == 0 && settingsProfile == "" {
		if err := update.RecordMatching(target, version, entries); err != nil {
			return fail(err)
		}
		return initEmitNoOp(target, unexpected, opts, stdout, stderr, fail)
	}
	if !yes && (len(create)+len(overwrite)+len(retire) > 0 || settingsProfile != "") {
		if code, ok := initConfirm(target, len(create), overwrite, retire, refuse, settingsProfile, stderr); !ok {
			return code
		}
	}
	rep, err := update.InstallRecorded(target, version, entries)
	if err != nil {
		return fail(err)
	}
	refused, body := renderReconcileReport(rep)
	doc := initDocument{
		Scope: string(scopeSource), Root: target.Root, OK: rep.OK(),
		AlreadyInstalled: len(create)+len(overwrite)+len(retire)+len(refuse) == 0,
		Written:          append([]string{}, rep.Written...), Refused: refused,
		Unexpected: append([]string{}, rep.Unexpected...), Shadowed: []string{},
	}
	if rep.OK() {
		doc.Activation = initActivate(target, stderr)
	}
	doc.Harness = harnessDestinations(target)
	tel := runInitTelemetry(opts, false)
	doc.Telemetry = tel
	configErr := initSourceConfigError(opts, tel)
	if configErr != nil {
		doc.OK = false
	}
	lines := append([]string{fmt.Sprintf("scope: %s (%s)", scopeSource, term.ScrubName(target.Root))}, body...)
	if l := doc.Activation.line(); l != "" {
		lines = append(lines, l)
	}
	lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
	lines = append(lines, reconcileSummary(rep), tel.line())
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if !rep.OK() {
		return exitDrift
	}
	if configErr != nil {
		return fail(configErr)
	}
	if doc.Activation != nil && doc.Activation.failed {
		return exitError
	}
	return exitOK
}

// runInitUser installs the user scope outside any repository:
// global MigrateUserLayout -> user Install -> user Pi settings -> telemetry.
func runInitUser(rs resolvedScope, yes, forceUser bool, opts options, stdout, stderr io.Writer, fail func(error) int) int {
	// The deprecated --user ignores --repo: it never reads the repository's pending legacy state.
	if opts.repo != "" && !forceUser {
		if err := initRefusePendingMigration(opts); err != nil {
			return fail(err)
		}
	}
	target := rs.target
	if err := initCheckRoot(target); err != nil {
		return fail(err)
	}
	entries, err := install.ExpectedEntries(target)
	if err != nil {
		return fail(err)
	}
	before, err := install.Verify(target, entries)
	if err != nil {
		return fail(err)
	}
	create, overwrite, retire, refuse, unexpected := initPlan(before)
	if !yes && len(create)+len(overwrite)+len(retire) > 0 {
		if code, ok := initConfirm(target, len(create), overwrite, retire, refuse, "", stderr); !ok {
			return code
		}
	}
	migRep, err := install.MigrateUserLayout(rs.layout)
	if err != nil {
		return fail(err)
	}
	// Recompute expected entries only when migration copied files (e.g. global overlay).
	if len(migRep.Copied) > 0 {
		if entries, err = install.ExpectedEntries(target); err != nil {
			return fail(err)
		}
	}
	if len(create)+len(overwrite)+len(retire)+len(refuse) == 0 {
		if err := update.RecordMatching(target, version, entries); err != nil {
			return fail(err)
		}
		act, err := activation.ActivateUser(activation.UserOptions{})
		if err != nil {
			return fail(err)
		}
		reportReplaced(stderr, act.Replaced)
		doc := initDocument{
			Scope: string(scopeUser), Root: target.Root, OK: true, AlreadyInstalled: true,
			CoreRoot: target.Root, Written: []string{}, Refused: []updateRefusal{},
			Unexpected: append([]string{}, unexpected...), Shadowed: []string{},
			Harness: harnessDestinations(target), UserSettings: act.Settings,
		}
		doc.Telemetry = runInitTelemetry(opts, forceUser)
		lines := []string{fmt.Sprintf("scope: %s (%s)", scopeUser, term.ScrubName(target.Root))}
		lines = append(lines, unexpectedLines(unexpected)...)
		lines = append(lines, "already installed: every payload asset matches; no asset written")
		if len(unexpected) > 0 {
			lines = append(lines, fmt.Sprintf("note: %d unexpected file(s) are left in place; `%s verify` reports them", len(unexpected), config.Program))
		}
		lines = append(lines, "user settings: "+term.ScrubName(act.Settings))
		lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
		lines = append(lines, doc.Telemetry.line())
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
		return exitOK
	}
	rep, err := update.InstallRecorded(target, version, entries)
	if err != nil {
		return fail(err)
	}
	var userSettings string
	if rep.OK() {
		act, err := activation.ActivateUser(activation.UserOptions{})
		if err != nil {
			return fail(err)
		}
		reportReplaced(stderr, act.Replaced)
		userSettings = act.Settings
	}
	refused, body := renderReconcileReport(rep)
	doc := initDocument{
		Scope: string(scopeUser), Root: target.Root, OK: rep.OK(),
		AlreadyInstalled: len(create)+len(overwrite)+len(retire)+len(refuse) == 0 && len(rep.Written) == 0,
		CoreRoot:         target.Root,
		Written:          append([]string{}, rep.Written...), Refused: refused,
		Unexpected: append([]string{}, rep.Unexpected...), Shadowed: []string{},
		Harness: harnessDestinations(target), UserSettings: userSettings,
	}
	if doc.OK {
		doc.Telemetry = runInitTelemetry(opts, forceUser)
	}
	lines := append([]string{fmt.Sprintf("scope: %s (%s)", scopeUser, term.ScrubName(target.Root))}, body...)
	if userSettings != "" {
		lines = append(lines, "user settings: "+term.ScrubName(userSettings))
	}
	if len(unexpected) > 0 && len(rep.Written) == 0 {
		lines = append(lines, fmt.Sprintf("note: %d unexpected file(s) are left in place; `%s verify` reports them", len(unexpected), config.Program))
	}
	lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
	lines = append(lines, reconcileSummary(rep))
	if doc.OK {
		lines = append(lines, doc.Telemetry.line())
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if !rep.OK() {
		return exitDrift
	}
	return exitOK
}

// runInitConsumer onboards a consumer repository without writing to its checkout:
// MigrateUserLayout -> user Install -> InstallRepoRender -> user Pi settings ->
// repos.Touch -> RetireCheckoutInstall -> telemetry.
func runInitConsumer(rs resolvedScope, yes bool, opts options, stdout, stderr io.Writer, fail func(error) int) int {
	if err := initRefusePendingMigration(opts); err != nil {
		return fail(err)
	}
	cfg, err := resolveConfig(opts)
	if err != nil {
		return fail(err)
	}
	h, err := harness.For(cfg.Worker.Harness)
	if err != nil {
		return fail(err)
	}
	roots := assetroots.Resolve(cfg, rs.layout)
	if !yes {
		if code, ok := initConsumerConfirm(roots, stderr); !ok {
			return code
		}
	}
	if _, err := install.MigrateUserLayout(rs.layout); err != nil {
		return fail(err)
	}
	entries, err := install.ExpectedEntries(rs.target)
	if err != nil {
		return fail(err)
	}
	rep, err := update.InstallRecorded(rs.target, version, entries)
	if err != nil {
		return fail(err)
	}
	if !rep.OK() {
		refused, body := renderReconcileReport(rep)
		doc := initDocument{
			Scope: string(scopeConsumer), Root: rs.layout.RepoRoot, OK: false,
			CoreRoot: roots.CoreRoot, RenderedRoot: roots.RenderedRoot, TrackerDir: roots.TrackerDir,
			Written: append([]string{}, rep.Written...), Refused: refused,
			Unexpected: append([]string{}, rep.Unexpected...), Shadowed: []string{},
			Harness: harnessDestinations(rs.target),
		}
		lines := append([]string{fmt.Sprintf("scope: %s (%s)", scopeConsumer, term.ScrubName(rs.layout.RepoRoot))}, body...)
		lines = append(lines, reconcileSummary(rep))
		emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
		return exitDrift
	}
	renderRep, err := install.InstallRepoRender(roots, install.RepoRenderOptions{
		Runner: initRunner, Harnesses: []string{string(h.Kind())}, SandboxHost: initSandboxHost,
	})
	if err != nil {
		return fail(err)
	}
	userAct, err := activation.ActivateUser(activation.UserOptions{})
	if err != nil {
		return fail(err)
	}
	reportReplaced(stderr, renderRep.SettingsReplaced, userAct.Replaced)
	if _, err := repos.Touch(rs.layout, time.Now()); err != nil {
		return fail(err)
	}
	// Now that the repository is registered and its rendered root exists,
	// refresh the user target if any per-repo agy overlay agent changed.
	if entries2, err := install.ExpectedEntries(rs.target); err == nil && !slices.EqualFunc(entries, entries2, func(a, b archive.Entry) bool {
		return a.Path == b.Path && bytes.Equal(a.Content, b.Content)
	}) {
		if rep2, err := update.InstallRecorded(rs.target, version, entries2); err != nil {
			return fail(err)
		} else {
			rep.Written = append(rep.Written, rep2.Written...)
			rep.Retired = append(rep.Retired, rep2.Retired...)
			rep.Refused = append(rep.Refused, rep2.Refused...)
			rep.Unexpected = rep2.Unexpected
		}
	}
	retireRep, err := install.RetireCheckoutInstall(roots, hasLiveRun(cfg))
	if err != nil {
		return fail(err)
	}
	refused, body := renderReconcileReport(rep)
	doc := initDocument{
		Scope: string(scopeConsumer), Root: rs.layout.RepoRoot, OK: rep.OK(),
		CoreRoot: roots.CoreRoot, RenderedRoot: roots.RenderedRoot, TrackerDir: renderRep.TrackerDir,
		Written: append([]string{}, rep.Written...), Refused: refused,
		Unexpected: append([]string{}, rep.Unexpected...), Shadowed: []string{},
		Harness:  harnessDestinations(rs.target),
		Rendered: len(renderRep.Rendered), Settings: renderRep.Settings, UserSettings: userAct.Settings,
		TrackerInitialized: renderRep.TrackerInitialized, ConfigWritten: renderRep.ConfigWritten,
		SandboxBackend: renderRep.SandboxBackend, SandboxNetwork: renderRep.SandboxNetwork, SandboxWarning: renderRep.SandboxWarning,
		CheckoutRetired: retireRep.Removed, CheckoutDeferred: retireRep.Pending,
	}
	if doc.OK {
		doc.Telemetry = runInitTelemetry(opts, false)
	}
	lines := []string{
		fmt.Sprintf("scope: %s (%s; nothing written in the repository)", scopeConsumer, term.ScrubName(rs.layout.RepoRoot)),
		"core assets: " + term.ScrubName(roots.CoreRoot),
	}
	lines = append(lines, body...)
	if doc.OK {
		tracker := "tracker: " + term.ScrubName(renderRep.TrackerDir) + " (existing)"
		if renderRep.TrackerInitialized {
			tracker = "tracker: " + term.ScrubName(renderRep.TrackerDir) + " (initialized)"
		}
		lines = append(lines, tracker,
			fmt.Sprintf("rendered: %d adapter(s) and %s", len(renderRep.Rendered), term.ScrubName(renderRep.Settings)),
			"user settings: "+term.ScrubName(userAct.Settings))
		var sandboxKeys []string
		if renderRep.SandboxBackend != "" {
			sandboxKeys = append(sandboxKeys, "backend = "+strconv.Quote(renderRep.SandboxBackend))
		}
		if renderRep.SandboxNetwork != "" {
			sandboxKeys = append(sandboxKeys, "network = "+strconv.Quote(renderRep.SandboxNetwork))
		}
		if len(sandboxKeys) > 0 {
			lines = append(lines, "sandbox: [worker.sandbox] "+strings.Join(sandboxKeys, ", "))
		}
		if renderRep.SandboxWarning != "" {
			lines = append(lines, "warning: "+renderRep.SandboxWarning)
		}
		for _, p := range retireRep.Removed {
			lines = append(lines, "retired checkout: "+term.ScrubName(p))
		}
		for _, p := range retireRep.Pending {
			lines = append(lines, "deferred checkout retirement (run live): "+term.ScrubName(p))
		}
		lines = append(lines, doc.Telemetry.line())
	}
	lines = append(lines, reconcileSummary(rep))
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if !doc.OK {
		return exitDrift
	}
	return exitOK
}

// initConsumerConfirm shows where a consumer install writes and reads one answer.
func initConsumerConfirm(roots assetroots.Roots, stderr io.Writer) (int, bool) {
	if !initStdinIsTerminal() {
		_, _ = fmt.Fprintf(stderr, "%s: %s: stdin is not a terminal; pass --yes to install without prompting (nothing written)\n", config.Program, initSubcommand)
		return exitUsage, false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s will write nothing in %s and install into:\n", config.Program, initSubcommand, term.ScrubName(roots.RepoRoot))
	fmt.Fprintf(&b, "  core assets  %s\n  rendered     %s\n  tracker      %s\n  config       %s/config.toml\n",
		term.ScrubName(roots.CoreRoot), term.ScrubName(roots.RenderedRoot), term.ScrubName(roots.TrackerDir), term.ScrubName(roots.RepoHomeDir))
	b.WriteString("Proceed? [y/N] ")
	_, _ = io.WriteString(stderr, term.ScrubTerminalText(b.String()))
	line, err := bufio.NewReader(initStdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		_, _ = fmt.Fprintf(stderr, "%s: %s: cannot read the answer: %s; nothing written\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error()))
		return exitError, false
	}
	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		_, _ = fmt.Fprintf(stderr, "%s: %s: aborted; nothing written\n", config.Program, initSubcommand)
		return exitUsage, false
	}
	return 0, true
}

// initEmitNoOp reports that every payload asset already matches in source scope.
func initEmitNoOp(target install.Target, unexpected []string, opts options, stdout, stderr io.Writer, fail func(error) int) int {
	doc := initDocument{
		Scope: string(scopeSource), Root: target.Root, OK: true, AlreadyInstalled: true,
		Written: []string{}, Refused: []updateRefusal{}, Unexpected: append([]string{}, unexpected...),
		Shadowed: []string{}, Harness: harnessDestinations(target),
	}
	doc.Telemetry = runInitTelemetry(opts, false)
	configErr := initSourceConfigError(opts, doc.Telemetry)
	if configErr != nil {
		doc.OK = false
	}
	lines := []string{fmt.Sprintf("scope: %s (%s)", scopeSource, term.ScrubName(target.Root))}
	lines = append(lines, unexpectedLines(unexpected)...)
	lines = append(lines, "already installed: every payload asset matches; no asset written")
	if len(unexpected) > 0 {
		lines = append(lines, fmt.Sprintf("note: %d unexpected file(s) are left in place; `%s verify` reports them", len(unexpected), config.Program))
	}
	lines = append(lines, harnessNoteLines(doc.Harness, "install to")...)
	lines = append(lines, doc.Telemetry.line())
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(strings.Join(lines, "\n")), opts.json)
	if configErr != nil {
		return fail(configErr)
	}
	return exitOK
}

// initSourceConfigError is the source-scope configuration failure once the checkout's core is
// current: the load error, named, when telemetry could only report "config-error", else nil. A
// configuration that does not load fails source init as it fails consumer init, rather than
// hiding behind the telemetry reason.
func initSourceConfigError(opts options, tel initTelemetry) error {
	if tel.Reason != telemetryReasonConfigError {
		return nil
	}
	if _, err := resolveConfig(opts); err != nil {
		return fmt.Errorf("the configuration does not load: %w", err)
	}
	return nil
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
	if _, err := fmt.Fprintf(w, "usage: %s [options] init [--yes]\n       %s [--repo PATH] init --migrate-state | --rollback-state | --seed-local-telemetry\n\n", config.Program, config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Install the agent-asset suite and bd formulas this binary carries according to the detected scope:\n  - consumer repository: installs user core (~/.lotan/user-assets), formulas (~/.beads/formulas), harness assets, per-repository rendered adapters (~/.lotan/repos/<hash>/rendered), user Pi settings, tracker (under ~/.lotan only when .beads/ is absent), and writes nothing in the checkout;\n  - outside a repository: installs the user core, formulas, harness assets, user render and user Pi settings;\n  - tehomio/lotan source checkout: installs into the checkout.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "--migrate-state and --rollback-state preview the attended state migration (paths and counts only), then act only after a typed confirmation on a terminal; stop every loop and serve for the repository first. --seed-local-telemetry adds the [telemetry] source table piped on stdin to the home-local config when it defines no telemetry yet. These three are exclusive and accept none of --yes, --json, --config or --state-dir.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Exit status: 0 installed or already installed, 1 an asset was refused, 2 a usage or I/O error, a declined prompt, or no terminal without --yes (nothing written)."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json init --yes`.\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n  --yes\n    \t%s\n  --migrate-state\n    \t%s\n  --rollback-state\n    \t%s\n  --seed-local-telemetry\n    \t%s\n",
		initYesUsage, initMigrateUsage, initRollbackUsage, initSeedUsage); err != nil {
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

// unexpectedLines renders the left-in-place rows.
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
