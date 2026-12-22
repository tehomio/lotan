package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/term"
)

const verifySubcommand = "verify"

// verifySandboxHost is the machine the sandbox check validates against. A test
// seam; the zero value means the real host.
var verifySandboxHost sandbox.Host

// stealthUnsandboxedDetail is the warning verify and the conductor give a
// stealth repository whose workers run without a sandbox.
const stealthUnsandboxedDetail = `stealth mode is running with [worker.sandbox] backend = "none"; set backend = "auto" to confine workers`

// exitDrift is verify's "completed, and the install differs from the payload" status.
const exitDrift = 1

type verifyCounts struct {
	Matches    int `json:"matches"`
	Modified   int `json:"modified"`
	Missing    int `json:"missing"`
	Unexpected int `json:"unexpected"`
}

type verifyAsset struct {
	Path   string `json:"path"`
	State  string `json:"state"`
	Detail string `json:"detail"`
}

type verifyFinding struct {
	Check  string `json:"check"`
	Detail string `json:"detail"`
}

type verifyPayload struct {
	Scope     string               `json:"scope"`
	Root      string               `json:"root"`
	OK        bool                 `json:"ok"`
	Counts    verifyCounts         `json:"counts"`
	Assets    []verifyAsset        `json:"assets"`
	Shadowed  []string             `json:"shadowed"`
	Harness   []harnessDestination `json:"harness"`
	Telemetry verifyTelemetry      `json:"telemetry"`
	Tiers     *tiersPayload        `json:"tiers,omitempty"`
	Findings  []verifyFinding      `json:"findings,omitempty"`
	// Warnings never change ok or the exit status.
	Warnings []verifyFinding `json:"warnings,omitempty"`
}

// runVerifySubcommand compares the installed asset suite with the embedded
// payload. It is read-only: exit 0 clean, exitDrift on any other state,
// exitError on a usage or I/O failure.
func runVerifySubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(verifySubcommand)
	user := addScopeFlag(fs)
	if code, ok := parseNoPositional(fs, argv, verifyUsage, stdout, stderr); !ok {
		return code
	}
	// An I/O error names a filesystem-derived path, untrusted exactly as the
	// report's paths are (see renderVerify), so it is scrubbed too.
	fail := func(err error) int {
		if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, term.ScrubTerminalText(err.Error())); err != nil {
			return exitUsage
		}
		return exitError
	}
	target, repoTarget, err := resolveInstallTargets(opts, *user)
	if err != nil {
		return fail(err)
	}
	// Resolved once, side-effect free (never buildConfig: verify is read-only),
	// and shared by the stealth scope, the telemetry line and the billing line
	// so a layer's retired-key warnings are written once per invocation.
	cfg, cfgErr := resolveConfig(opts)
	// A repository configured [repo] mode = "stealth" keeps its install under
	// ~/.lotan/user-assets: that is the scope verify checks.
	stealth := !*user && cfgErr == nil && cfg.Repo.Mode == config.RepoModeStealth
	var stealthRoots assetroots.Roots
	if stealth {
		roots, err := assetroots.Load(cfg)
		if err != nil {
			return fail(err)
		}
		if target, err = install.StealthTarget(roots); err != nil {
			return fail(err)
		}
		stealthRoots = roots
	}
	entries, err := install.ExpectedEntries(target)
	overlayRefused := adapters.IsOverlayRefusal(err)
	var findings []verifyFinding
	switch {
	case overlayRefused:
		findings = append(findings, verifyFinding{Check: "overlay", Detail: err.Error()})
	case err != nil:
		return fail(err)
	}
	if target.Scope == install.ScopeRepo {
		finding, err := verifyLifecycle(target.Root, overlayRefused)
		if err != nil {
			return fail(err)
		}
		if finding != nil {
			findings = append(findings, *finding)
		}
	}
	if !overlayRefused && (target.Scope == install.ScopeRepo || stealth) && cfgErr == nil && piHarness(cfg) {
		if finding := verifyPiSettings(target.Root, stealth, stealthRoots, cfg.Usage.AuthKeys); finding != nil {
			findings = append(findings, *finding)
		}
	}
	var warnings []verifyFinding
	if !*user && cfgErr == nil {
		sandboxFinding, sandboxWarning := verifySandbox(cfg, stealth)
		if sandboxFinding != nil {
			findings = append(findings, *sandboxFinding)
		}
		if sandboxWarning != nil {
			warnings = append(warnings, *sandboxWarning)
		}
	}
	// The expected asset set is unknown when the overlay is refused. Do not
	// manufacture missing/unexpected results from a partial expectation.
	report := install.Report{Target: target}
	if !overlayRefused {
		report, err = install.Verify(target, entries)
		if err != nil {
			return fail(err)
		}
	}
	shadowed, err := userShadows(target, repoTarget, entries)
	if err != nil {
		return fail(err)
	}
	tel := runVerifyTelemetry(cfg, cfgErr)
	// The tier check is the repository scope's only (stealth included): the
	// user scope holds the payload alone and runs nothing new.
	var tp *tiersPayload
	var tc tiersCheck
	if (target.Scope == install.ScopeRepo || stealth) && !overlayRefused {
		tp, tc = runVerifyTiers(cfg, cfgErr)
	}
	doc := newVerifyPayload(report, shadowed, target, tel, tp, tc, findings)
	doc.Warnings = warnings
	text := renderVerify(report, shadowed, repoTarget, target, tel, tp, tc, findings, warnings)
	if cfgErr == nil {
		text += "\n" + billingLine(cfg.Usage)
	}
	emitTo(stdout, stderr, doc, text, opts.json)
	if doc.OK {
		return exitOK
	}
	return exitDrift
}

// verifySandbox checks the worker sandbox posture of the repo or stealth scope.
// A configured non-none backend the host cannot provide is a finding (exit 1);
// stealth mode running unsandboxed is only a warning. Committed and
// uninitialized repositories with backend "none" report nothing.
func verifySandbox(cfg config.Config, stealth bool) (*verifyFinding, *verifyFinding) {
	sb := cfg.Worker.Sandbox
	if sb.Backend == "" || sb.Backend == "none" {
		if !stealth {
			return nil, nil
		}
		return nil, &verifyFinding{Check: "sandbox", Detail: stealthUnsandboxedDetail}
	}
	home := ""
	if layout, err := config.ResolveLayout(cfg.RepoRoot); err == nil {
		home = layout.HomeDir
	}
	if err := sandbox.ValidateHost(sb, cfg.Server.Address, cfg.Server.TokenFile, append(hubAdminTokenFiles(cfg.Server), supervisorTokenFiles(cfg.Server)...), home, verifySandboxHost); err != nil {
		return &verifyFinding{Check: "sandbox", Detail: err.Error()}, nil
	}
	return nil, nil
}

// piHarness reports whether the configured worker harness is Pi (the default).
func piHarness(cfg config.Config) bool {
	return cfg.Worker.Harness == "" || cfg.Worker.Harness == config.WorkerHarnessPi
}

// verifyPiSettings compares .pi/settings.json with what activating the repo's
// persona profile would write and checks that every auth_keys provider is
// routable. It returns nil when the settings are current (or the checkout has
// no persona profile) and a "pi-settings" finding naming the drift and its
// remediation otherwise; a check that cannot run is itself a finding. It is
// read-only.
func verifyPiSettings(root string, stealth bool, roots assetroots.Roots, authKeys []string) *verifyFinding {
	var (
		report activation.DriftReport
		err    error
	)
	if stealth {
		report, err = activation.CheckStealth(roots, authKeys)
	} else {
		report, err = activation.Check(root, authKeys)
	}
	if err != nil {
		return &verifyFinding{Check: "pi-settings", Detail: fmt.Sprintf("cannot check %s: %v", activation.SettingsPath, err)}
	}
	if report.Skipped || report.Clean() {
		return nil
	}
	var problems []string
	if report.Drifted {
		problems = append(problems, "differs from what the persona profile and tier ladder render")
	}
	if len(report.MissingProviders) > 0 {
		problems = append(problems, "has no build-orchestrator route for auth_keys provider(s) "+strings.Join(report.MissingProviders, ", "))
	}
	if report.MissingReviewerBindings {
		problems = append(problems, "lacks subagents.reviewerBindings")
	}
	return &verifyFinding{Check: "pi-settings", Detail: fmt.Sprintf("%s is stale: it %s; run `%s`", activation.SettingsPath, strings.Join(problems, " and "), report.Remediation)}
}

// userShadows lists payload formulas shadowed by the repo-local scope; it
// is empty unless target is the user scope.
func userShadows(target, repo install.Target, entries []archive.Entry) ([]string, error) {
	if target.Scope != install.ScopeUser {
		return nil, nil
	}
	return install.Shadowed(target, repo, entries)
}

// shadowNoteLines renders one note per payload formula the repo-local scope
// shadows (see userShadows); verify and init --user print them.
func shadowNoteLines(shadowed []string, repo install.Target) []string {
	var lines []string
	for _, p := range shadowed {
		lines = append(lines, fmt.Sprintf("note: %s is shadowed by the repo-local copy at %s, which is what bd loads", p, term.ScrubName(repo.Path(p))))
	}
	return lines
}

func newVerifyPayload(report install.Report, shadowed []string, target install.Target, tel verifyTelemetry, tp *tiersPayload, tc tiersCheck, findings []verifyFinding) verifyPayload {
	c := report.Counts()
	assets := make([]verifyAsset, 0, len(report.Assets))
	for _, a := range report.Assets {
		assets = append(assets, verifyAsset{Path: a.Path, State: string(a.State), Detail: a.Detail})
	}
	shadow := make([]string, 0, len(shadowed))
	shadow = append(shadow, shadowed...)
	return verifyPayload{
		Scope: string(report.Target.Scope), Root: report.Target.Root, OK: report.Clean() && !tc.refused && len(findings) == 0,
		Counts: verifyCounts{Matches: c.Matches, Modified: c.Modified, Missing: c.Missing, Unexpected: c.Unexpected},
		Assets: assets, Shadowed: shadow, Harness: harnessDestinations(target), Telemetry: tel, Tiers: tp, Findings: findings,
	}
}

func renderVerify(report install.Report, shadowed []string, repoTarget, harnessTarget install.Target, tel verifyTelemetry, tp *tiersPayload, tc tiersCheck, findings, warnings []verifyFinding) string {
	target := report.Target
	lines := []string{fmt.Sprintf("scope: %s (%s)", target.Scope, term.ScrubName(target.Root))}
	for _, a := range report.Assets {
		line := fmt.Sprintf("%-10s  %s", a.State, term.ScrubName(a.Path))
		if a.Detail != "" {
			line += " (" + a.Detail + ")"
		}
		lines = append(lines, line)
	}
	lines = append(lines, shadowNoteLines(shadowed, repoTarget)...)
	lines = append(lines, harnessNoteLines(harnessDestinations(harnessTarget), "are checked at")...)
	if target.Scope == install.ScopeRepo {
		lines = append(lines, repoHarnessVerifyNote())
	}
	for _, finding := range findings {
		lines = append(lines, fmt.Sprintf("refused [%s]: %s", finding.Check, term.ScrubName(finding.Detail)))
	}
	for _, w := range warnings {
		lines = append(lines, fmt.Sprintf("warning [%s]: %s", w.Check, term.ScrubName(w.Detail)))
	}
	if report.Assets == nil {
		lines = append(lines, "summary: asset checks skipped because the overlay was refused")
	} else {
		if install.NeverInstalled(report) {
			lines = append(lines, fmt.Sprintf("note: nothing from this binary's payload is installed under %s; this scope may never have been installed", term.ScrubName(target.Root)))
		}
		c := report.Counts()
		lines = append(lines, fmt.Sprintf("summary: %d matches, %d modified, %d missing, %d unexpected", c.Matches, c.Modified, c.Missing, c.Unexpected))
	}
	lines = append(lines, tel.line())
	lines = append(lines, renderTiersReport(tp)...)
	lines = append(lines, tc.lines...)
	// Every path above is filesystem-derived (the root, a stray file name, a
	// shadowing repo path) and so untrusted: a committed file name carrying an
	// escape sequence must not reach the operator's terminal live. Asset names
	// and root paths (the scope root, the shadowing repo path; the repo root is
	// found by walking up from the working directory, so a clone directory's
	// name is attacker-influencable) go through term.ScrubName, which also
	// strips newline, tab and bidi controls so a name cannot forge or reorder a
	// report line; the joined document is then scrubbed once,
	// as renderBoard does. JSON stays exact: the
	// encoder escapes control characters itself.
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

func verifyUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] verify [--user]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, "Check the installed agent-asset suite against the payload embedded in this binary, including, in the repo scope, the harness adapters rendered from it (the user scope holds the payload only). Harness assets install to the harness's user directory in the user scope only, so only verify --user judges them; the repo scope prints one note pointing at --user instead. Read-only: nothing on disk is changed. It also reports, informationally, whether the user telemetry configuration file is present and accepted or carries the disabled marker (telemetry: disabled), and, with --json, the credential source kind the configuration names (vault, env, file or none; never a credential); that never changes the exit status. In the repository scope verify also prints the tier binding table and checks every tiered binding of a provider in use against pi --list-models, refusing a model id the catalog does not list for a logged-in provider (exit 1), reporting a provider without a login unverified and an effort a model cannot use clamped. With the Pi harness, the repository and stealth scopes also compare .pi/settings.json with what activating the persona profile would write and check that every [usage] auth_keys provider routes build-orchestrator, refusing stale settings with the activate or init command that repairs them (pi-settings, exit 1).\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  matches     present and byte-identical to the payload"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  modified    present but different from the payload"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  missing     in the payload but not installed"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  unexpected  installed under a payload root but not in the payload, or a generated adapter no longer rendered"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "\nExit status: 0 when every asset matches and no tier binding is refused, 1 on any other state, 2 on a usage or I/O error."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json verify --user`.\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n  --user\n    \t%s\n", scopeFlagUsage); err != nil {
		return
	}
}
