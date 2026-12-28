package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/overlay"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/term"
)

const verifySubcommand = "verify"

// verifySandboxHost is the machine the sandbox check validates against. A test
// seam; the zero value means the real host.
var verifySandboxHost sandbox.Host

// consumerUnsandboxedDetail is the warning verify and the conductor give a
// consumer repository whose workers run without a sandbox.
const consumerUnsandboxedDetail = `consumer repository is running with [worker.sandbox] backend = "none"; set backend = "auto" to confine workers`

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
// payload according to the detected scope. It is read-only: exit 0 clean,
// exitDrift on any finding or asset drift, exitError on a usage or I/O failure.
func runVerifySubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(verifySubcommand)
	removed := addRemovedScopeFlags(fs)
	if code, ok := parseNoPositional(fs, argv, verifyUsage, stdout, stderr); !ok {
		return code
	}
	forceUser, code, ok := removed.checkLegacyUser(verifySubcommand, stderr)
	if !ok {
		return code
	}
	fail := func(err error) int {
		if _, err := fmt.Fprintf(stderr, "%s: %s\n", config.Program, term.ScrubTerminalText(err.Error())); err != nil {
			return exitUsage
		}
		return exitError
	}
	rs, err := resolveScope(opts, forceUser)
	if err != nil {
		return fail(err)
	}
	target := rs.target

	var cfg config.Config
	var cfgErr error
	if rs.inRepo {
		cfg, cfgErr = resolveConfig(opts)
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

	// Misplaced lifecycle tables in any config layer are a finding (exit 1) in all scopes.
	findings = append(findings, verifyMisplacedLifecycleTables(rs, opts)...)

	if rs.inRepo && cfgErr == nil {
		findings = append(findings, verifyHarnessBundles(cfg)...)
	}

	var warnings []verifyFinding
	var tp *tiersPayload
	var tc tiersCheck

	switch rs.scope {
	case scopeConsumer:
		if cfgErr != nil {
			findings = append(findings, verifyFinding{Check: "config", Detail: cfgErr.Error()})
		}
		effectiveCfg := cfg
		if cfgErr != nil {
			effectiveCfg = config.DefaultConfig(rs.layout.RepoRoot)
		}
		roots := assetroots.Resolve(effectiveCfg, rs.layout)
		if !overlayRefused {
			if ovlFinding := verifyConsumerOverlay(roots); ovlFinding != nil {
				overlayRefused = true
				findings = append(findings, *ovlFinding)
			}
		}
		if info, statErr := os.Stat(roots.RenderedRoot); statErr != nil || !info.IsDir() {
			findings = append(findings, verifyFinding{
				Check:  "rendered",
				Detail: fmt.Sprintf("rendered root %s is missing; run `%s init --yes`", roots.RenderedRoot, config.Program),
			})
		}
		if finding, lerr := verifyLifecycle(rs.layout.RepoRoot, overlayRefused); lerr != nil {
			return fail(lerr)
		} else if finding != nil {
			findings = append(findings, *finding)
		}
		if !overlayRefused && cfgErr == nil && piHarness(cfg) {
			if finding := verifyPiSettings(rs.layout.RepoRoot, true, roots, piAuthKeys(cfg)); finding != nil {
				findings = append(findings, *finding)
			}
		}
		if cfgErr == nil {
			sandboxFinding, sandboxWarning := verifySandbox(cfg, true)
			if sandboxFinding != nil {
				findings = append(findings, *sandboxFinding)
			}
			if sandboxWarning != nil {
				warnings = append(warnings, *sandboxWarning)
			}
		}
		leftovers, lerr := verifyCommittedLeftovers(rs.layout.RepoRoot)
		if lerr != nil {
			return fail(lerr)
		}
		findings = append(findings, leftovers...)
		findings = append(findings, verifyLegacyLayers(rs.layout, true)...)
		if !overlayRefused {
			tp, tc = runVerifyTiers(cfg, cfgErr)
		}

	case scopeSource:
		if finding, lerr := verifyLifecycle(rs.layout.RepoRoot, overlayRefused); lerr != nil {
			return fail(lerr)
		} else if finding != nil {
			findings = append(findings, *finding)
		}
		if !overlayRefused && cfgErr == nil && piHarness(cfg) {
			if finding := verifyPiSettings(rs.layout.RepoRoot, false, assetroots.Roots{}, piAuthKeys(cfg)); finding != nil {
				findings = append(findings, *finding)
			}
		}
		if cfgErr == nil {
			sandboxFinding, _ := verifySandbox(cfg, false)
			if sandboxFinding != nil {
				findings = append(findings, *sandboxFinding)
			}
		}
		if !overlayRefused {
			tp, tc = runVerifyTiers(cfg, cfgErr)
		}

	case scopeUser:
		findings = append(findings, verifyLegacyLayers(rs.layout, false)...)
	}

	report := install.Report{Target: target}
	if !overlayRefused || rs.scope == scopeConsumer {
		// In consumer scope, a repo-layer overlay refusal does not prevent
		// verifying the user core itself (entries came from the user target).
		if entries != nil {
			report, err = install.Verify(target, entries)
			if err != nil {
				return fail(err)
			}
			// A kept (user-edited) legacy home-root core file is reported as a
			// warning, never a failing finding: the post-swap health probe runs
			// verify, and a kept file must not roll an update back.
			for _, p := range report.LegacyUserCore {
				warnings = append(warnings, verifyFinding{Check: install.DetailLegacyUserCore, Detail: p})
			}
		}
	}

	var vaultCfg config.Config
	vaultCfgLoaded := false
	if rs.inRepo && cfgErr == nil {
		vaultCfg = cfg
		vaultCfgLoaded = true
	} else if !rs.inRepo {
		if ucfg, uerr := resolveUserConfig(opts); uerr == nil {
			vaultCfg = ucfg
			vaultCfgLoaded = true
		}
	}
	warnings = append(warnings, verifyVaultTokenWarnings(rs.layout.HomeDir, vaultCfg, vaultCfgLoaded)...)

	tel := runVerifyTelemetry(cfg, cfgErr)
	doc := newVerifyPayload(report, nil, target, tel, tp, tc, findings)
	doc.Scope = string(rs.scope)
	doc.Warnings = warnings
	text := renderVerify(report, rs.scope, target, tel, tp, tc, findings, warnings)
	if rs.inRepo && cfgErr == nil {
		text += "\n" + billingLine(cfg.Usage)
	}
	emitTo(stdout, stderr, doc, text, opts.json)
	if doc.OK {
		return exitOK
	}
	if forceUser {
		// The older release's health probe (`verify --user`) reads only stderr as the failure
		// reason, so it would otherwise see just the deprecation line: name the cause too.
		_, _ = fmt.Fprintln(stderr, verifyFailureSummary(doc))
	}
	return exitDrift
}

// verifyFailureSummary is the one stderr line a failing deprecated `verify --user` adds: the refusal checks and
// the drift counts, scrubbed, never the full report.
func verifyFailureSummary(doc verifyPayload) string {
	parts := make([]string, 0, len(doc.Findings)+1)
	for _, f := range doc.Findings {
		parts = append(parts, fmt.Sprintf("refused [%s]: %s", f.Check, term.ScrubName(f.Detail)))
	}
	c := doc.Counts
	parts = append(parts, fmt.Sprintf("%d modified, %d missing, %d unexpected", c.Modified, c.Missing, c.Unexpected))
	return fmt.Sprintf("%s: verify failed: %s", config.Program, strings.Join(parts, "; "))
}

// verifyConsumerOverlay checks the repository's user overlay layers and refuses
// per-repository overlay formulas or invalid overlays.
func verifyConsumerOverlay(roots assetroots.Roots) *verifyFinding {
	es, err := payload.Entries()
	if err != nil {
		return &verifyFinding{Check: "overlay", Detail: err.Error()}
	}
	// Check per-repository overlay formulas explicitly (bd has no per-repo formula path outside the checkout).
	if roots.RepoLayerDir != "" {
		res, err := overlay.LoadLayered(overlay.UserLayers("", roots.RepoLayerDir), overlay.CoreIndex{})
		if err != nil {
			return &verifyFinding{Check: "overlay", Detail: err.Error()}
		}
		for _, a := range res.Assets {
			if a.Kind == overlay.Formula {
				return &verifyFinding{
					Check:  "overlay",
					Detail: fmt.Sprintf("per-repository overlay formula %q is not supported; move shared formulas to %s", a.Source, roots.UserLayerDir),
				}
			}
		}
	}
	_, err = adapters.RenderRepoLayered(adapters.RepoOptions{
		GlobalDir: roots.UserLayerDir, RepoHomeDir: roots.RepoLayerDir, CoreRoot: roots.CoreRoot,
	}, es, nil)
	if err != nil {
		return &verifyFinding{Check: "overlay", Detail: err.Error()}
	}
	return nil
}

// verifyCommittedLeftovers inspects tracked files (git ls-files) in a consumer
// repository for leftover committed Lotan assets:
//   - tracked .lotan/**
//   - tracked .agents/{agents,agy-agents,skills}/** carrying GeneratedMarker
//   - tracked .beads/formulas/lotan-* or mol-lotan-*
//   - tracked .agents/overlay/**
//   - tracked .pi/settings.json carrying Lotan subagents keys
func verifyCommittedLeftovers(repoRoot string) ([]verifyFinding, error) {
	tracked, err := gitTrackedFiles(repoRoot, ".lotan", ".agents", ".beads/formulas", ".pi/settings.json")
	if err != nil {
		return nil, err
	}
	var findings []verifyFinding
	for _, rel := range tracked {
		switch {
		case rel == ".lotan" || strings.HasPrefix(rel, ".lotan/"):
			findings = append(findings, verifyFinding{
				Check:  "committed-lotan",
				Detail: rel + ": tracked Lotan core file in a consumer repository; remove it from Git",
			})
		case rel == ".agents/overlay" || strings.HasPrefix(rel, ".agents/overlay/"):
			findings = append(findings, verifyFinding{
				Check:  "committed-overlay",
				Detail: rel + ": committed .agents/overlay/ is no longer read; move overlays to ~/.lotan/overlay",
			})
		case strings.HasPrefix(rel, ".beads/formulas/"):
			base := filepath.Base(rel)
			if strings.HasPrefix(base, "lotan-") || strings.HasPrefix(base, "mol-lotan-") {
				findings = append(findings, verifyFinding{
					Check:  "committed-formula",
					Detail: rel + ": tracked Lotan formula in a consumer repository; remove it from Git",
				})
			}
		case strings.HasPrefix(rel, ".agents/agents/") || strings.HasPrefix(rel, ".agents/agy-agents/") || strings.HasPrefix(rel, ".agents/skills/"):
			data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
			if err == nil && (adapters.HasGeneratedMarker(data) || adapters.IsGeneratedManifest(data)) {
				findings = append(findings, verifyFinding{
					Check:  "committed-generated-adapter",
					Detail: rel + ": tracked generated Lotan wrapper in a consumer repository; remove it from Git",
				})
			}
		case rel == ".pi/settings.json":
			if hasLotanPiSettingsKeys(filepath.Join(repoRoot, filepath.FromSlash(rel))) {
				findings = append(findings, verifyFinding{
					Check:  "committed-pi-settings",
					Detail: ".pi/settings.json: contains Lotan subagents keys (agentOverrides/agentOverridesByProvider/reviewerBindings); remove them from the committed file",
				})
			}
		}
	}
	return findings, nil
}

// gitTrackedFiles runs `git ls-files -z -- <paths...>` in repoRoot.
func gitTrackedFiles(repoRoot string, paths ...string) ([]string, error) {
	args := append([]string{"ls-files", "-z", "--"}, paths...)
	cmd := exec.Command("git", args...)
	cmd.Dir = repoRoot
	cmd.Env = []string{"LC_ALL=C", "GIT_OPTIONAL_LOCKS=0"}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") && !strings.HasPrefix(kv, "LC_ALL=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", repoRoot, err)
	}
	var files []string
	for name := range strings.SplitSeq(string(out), "\x00") {
		if name != "" {
			files = append(files, name)
		}
	}
	slices.Sort(files)
	return files, nil
}

// hasLotanPiSettingsKeys reports whether a .pi/settings.json file defines any
// of the Lotan-managed subagents keys.
func hasLotanPiSettingsKeys(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return false
	}
	sub, ok := doc["subagents"].(map[string]any)
	if !ok {
		return false
	}
	for _, k := range []string{"agentOverrides", "agentOverridesByProvider", "reviewerBindings"} {
		if _, present := sub[k]; present {
			return true
		}
	}
	return false
}

// verifyMisplacedLifecycleTables checks every existing configuration layer of
// the resolved scope for lifecycle-owned top-level tables (e.g. [ux], [review]).
func verifyMisplacedLifecycleTables(rs resolvedScope, opts options) []verifyFinding {
	type layerCandidate struct {
		path      string
		committed bool
	}
	var candidates []layerCandidate
	if rs.layout.UserLayerDir != "" {
		candidates = append(candidates, layerCandidate{path: filepath.Join(rs.layout.UserLayerDir, "config.toml")})
	}
	if rs.layout.UserConfigPath != "" {
		candidates = append(candidates, layerCandidate{path: rs.layout.UserConfigPath})
	}
	if rs.inRepo {
		candidates = append(candidates, layerCandidate{
			path:      filepath.Join(rs.layout.RepoRoot, ".agents", "lotan.toml"),
			committed: true,
		})
		if rs.layout.RepoLayerDir != "" {
			candidates = append(candidates, layerCandidate{path: filepath.Join(rs.layout.RepoLayerDir, "config.toml")})
		}
		if rs.layout.LocalConfigPath != "" {
			candidates = append(candidates, layerCandidate{path: rs.layout.LocalConfigPath})
		}
	}
	if envCfg := os.Getenv("LOTAN_CONFIG"); envCfg != "" {
		candidates = append(candidates, layerCandidate{path: envCfg})
	}
	if opts.config != "" {
		if exp, ok := expandUser(opts.config); ok {
			candidates = append(candidates, layerCandidate{path: exp})
		}
	}
	var findings []verifyFinding
	seen := map[string]bool{}
	for _, c := range candidates {
		if c.path == "" || seen[c.path] {
			continue
		}
		seen[c.path] = true
		info, err := os.Lstat(c.path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		var raw map[string]any
		md, err := toml.DecodeFile(c.path, &raw)
		if err != nil {
			continue
		}
		target := "lifecycle.toml"
		if c.committed {
			target = ".agents/lifecycle.toml"
		}
		for _, tbl := range config.MisplacedLifecycleTables(md) {
			findings = append(findings, verifyFinding{
				Check:  "misplaced-table",
				Detail: fmt.Sprintf("%s: [%s] belongs in %s", c.path, tbl, target),
			})
		}
	}
	return findings
}

// verifyLegacyLayers reports unmigrated legacy layer files whose destination
// under ~/.lotan/overlay/ does not yet exist.
func verifyLegacyLayers(layout config.Layout, inRepo bool) []verifyFinding {
	layerFiles := []string{"lifecycle.toml", "tiers.toml", "agy-tiers.toml", "blast-radius.toml"}
	var findings []verifyFinding
	checkPair := func(oldPath, newPath string) {
		if oldPath == "" || newPath == "" {
			return
		}
		if _, err := os.Lstat(oldPath); err != nil {
			return
		}
		if _, err := os.Lstat(newPath); errors.Is(err, fs.ErrNotExist) {
			findings = append(findings, verifyFinding{
				Check:  "legacy-layer",
				Detail: fmt.Sprintf("%s has not been migrated to %s; run `%s init --yes` or `%s update --assets-only`", oldPath, newPath, config.Program, config.Program),
			})
		}
	}
	if layout.PrivateRoot != "" && layout.UserLayerDir != "" {
		for _, f := range layerFiles {
			checkPair(filepath.Join(layout.PrivateRoot, f), filepath.Join(layout.UserLayerDir, f))
		}
	}
	if inRepo && layout.RepoDir != "" && layout.RepoLayerDir != "" {
		for _, f := range layerFiles {
			checkPair(filepath.Join(layout.RepoDir, f), filepath.Join(layout.RepoLayerDir, f))
		}
		checkPair(filepath.Join(layout.RepoDir, "overlay", "overlay.toml"), filepath.Join(layout.RepoLayerDir, "overlay.toml"))
	}
	return findings
}

// verifySandbox checks the worker sandbox posture of a consumer or source repository.
// A configured non-none backend the host cannot provide is a finding (exit 1);
// a consumer repository running unsandboxed is a warning (ok: true, exit 0).
func verifySandbox(cfg config.Config, consumer bool) (*verifyFinding, *verifyFinding) {
	sb := cfg.Worker.Sandbox
	if sb.Backend == "" || sb.Backend == "none" {
		if !consumer {
			return nil, nil
		}
		return nil, &verifyFinding{Check: "sandbox", Detail: consumerUnsandboxedDetail}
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

// verifyHarnessBundles checks the embedded payload carries the complete
// runtime bundle of every configured worker harness that has one (archive.HarnessBundles),
// so a worker run is never dispatched to a harness whose bundle is broken.
func verifyHarnessBundles(cfg config.Config) []verifyFinding {
	var findings []verifyFinding
	for _, b := range archive.HarnessBundles {
		if !cfg.Worker.HasHarness(b.Harness) {
			continue
		}
		if _, err := payload.HarnessBundle(b.Harness); err != nil {
			findings = append(findings, verifyFinding{Check: "harness-bundle", Detail: err.Error()})
		}
	}
	return findings
}

// piHarness reports whether Pi is among the configured worker harnesses (the default).
func piHarness(cfg config.Config) bool {
	return cfg.Worker.Harness == "" || cfg.Worker.HasHarness(config.WorkerHarnessPi)
}

// piAuthKeys is the auth_keys providers Pi can route: agy providers are served
// by the agy harness and never rendered into .pi/settings.json.
func piAuthKeys(cfg config.Config) []string {
	var keys []string
	for _, p := range cfg.Usage.AuthKeys {
		if config.ProviderHarnessCompatible(p, config.WorkerHarnessPi) {
			keys = append(keys, p)
		}
	}
	return keys
}

// verifyPiSettings compares .pi/settings.json with what activating the repo's
// persona profile or rendered settings would write and checks that every
// auth_keys provider is routable.
func verifyPiSettings(root string, consumer bool, roots assetroots.Roots, authKeys []string) *verifyFinding {
	var (
		report activation.DriftReport
		err    error
	)
	if consumer {
		report, err = activation.CheckRendered(roots, authKeys)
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

func renderVerify(report install.Report, scope detectedScope, harnessTarget install.Target, tel verifyTelemetry, tp *tiersPayload, tc tiersCheck, findings, warnings []verifyFinding) string {
	target := report.Target
	lines := []string{fmt.Sprintf("scope: %s (%s)", scope, term.ScrubName(target.Root))}
	for _, a := range report.Assets {
		line := fmt.Sprintf("%-10s  %s", a.State, term.ScrubName(a.Path))
		if a.Detail != "" {
			line += " (" + a.Detail + ")"
		}
		lines = append(lines, line)
	}
	lines = append(lines, harnessNoteLines(harnessDestinations(harnessTarget), "are checked at")...)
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
	return term.ScrubTerminalText(strings.Join(lines, "\n"))
}

func verifyUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] verify\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, "Check the installed agent-asset suite against the payload embedded in this binary according to the detected scope (consumer repository, tehomio/lotan source checkout, or user scope outside a repository). Read-only: nothing on disk is changed.\n\n"); err != nil {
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
	if _, err := fmt.Fprintln(w, "\nExit status: 0 when every asset matches and no finding is refused, 1 on any other state, 2 on a usage or I/O error."); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "Global options go BEFORE it, e.g. `%s --repo /path --json verify`.\n", config.Program); err != nil {
		return
	}
}
