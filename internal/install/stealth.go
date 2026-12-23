// Zero-commit stealth install: everything `shachar init --stealth` writes, all
// of it under ~/.lotan and nothing in the checkout.

package install

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/sandbox"
)

// stealthFormulasPrefix is the payload root of the bd formulas.
const stealthFormulasPrefix = ".beads/formulas/"

// StealthOptions is one stealth install.
type StealthOptions struct {
	// Roots must be stealth roots (assetroots.Stealth).
	Roots assetroots.Roots
	// Runner runs bd; nil means process.Default.
	Runner process.Runner
	// Harnesses are the non-Pi harnesses whose adapters (.claude, .codex) are
	// rendered into Roots.RenderedRoot too (adapters.RenderHarnesses); empty
	// renders the Pi adapters only.
	Harnesses []string
	// SandboxHost is the machine the "auto" sandbox probe decides against; the
	// zero value means sandbox.DefaultHost().
	SandboxHost sandbox.Host
}

// StealthReport is what InstallStealth did.
type StealthReport struct {
	// Assets is the core payload install into Roots.CoreRoot.
	Assets ReconcileReport
	// TrackerInitialized is true when bd init ran (no .beads/ was there).
	TrackerInitialized bool
	// Formulas are the formula paths written under Roots.TrackerDir, sorted.
	Formulas []string
	// Rendered are the adapter paths written under Roots.RenderedRoot, sorted.
	Rendered []string
	// Settings is the activated Pi settings file.
	Settings string
	// ConfigWritten is true when the home-local config gained the stealth keys.
	ConfigWritten bool
	// SandboxBackend is the [worker.sandbox] backend the home-local config
	// holds after the install ("auto" when this install set it); empty when
	// none is configured.
	SandboxBackend string
	// SandboxNetwork is the [worker.sandbox] network the home-local config
	// holds after the install ("isolated" when this install set it); empty
	// when none is configured.
	SandboxNetwork string
	// SandboxWarning is set when the stealth install left workers unsandboxed
	// because the host offers no sandbox backend.
	SandboxWarning string
}

// StealthTarget is the core-payload scope of stealth roots: rooted at
// Roots.CoreRoot (~/.lotan/user-assets), with harness entries placed in the
// user's harness directories exactly as the user scope places them.
func StealthTarget(roots assetroots.Roots) (Target, error) {
	if !roots.Stealth || !filepath.IsAbs(roots.CoreRoot) {
		return Target{}, fmt.Errorf("stealth scope needs absolute stealth roots, got core root %q", roots.CoreRoot)
	}
	home, err := resolveHome()
	if err != nil {
		return Target{}, fmt.Errorf("stealth scope: %w", err)
	}
	return Target{Scope: ScopeUser, Root: filepath.Clean(roots.CoreRoot), Harness: resolveHarnessDirs(home)}, nil
}

// InstallStealth installs a repository in zero-commit stealth mode and touches
// no file in Roots.RepoRoot:
//
//  1. installs the core payload into Roots.CoreRoot (StealthTarget);
//  2. creates Roots.TrackerDir (0700), runs `bd init --non-interactive` in it
//     when it holds no .beads/, and writes the core and
//     overlay formulas into its .beads/formulas/;
//  3. renders the adapters (adapters.RenderStealth over the core payload and
//     the home overlays only — nothing committed in the checkout is read, plus the StealthOptions
//     Harnesses' derived .claude/.codex adapters) into Roots.RenderedRoot and
//     activates the Pi settings there (activation.ActivateStealth);
//  4. adds [repo] mode = "stealth" and [tracker] shape = "local" to the
//     home-local config, each only when unset (0600), plus
//     [worker.sandbox] backend = "auto" when the host can provide a sandbox
//     (sandbox.Select) and the backend is unset; when it cannot, the backend
//     stays unset and StealthReport.SandboxWarning says so. On Linux with both
//     bwrap and pasta it also adds network = "isolated" when the network is
//     unset, unless the config explicitly sets backend = "none".
//
// A refused payload asset is reported, not an error; every later step still
// runs only when the core install refused nothing.
func InstallStealth(o StealthOptions) (StealthReport, error) {
	roots := o.Roots
	var rep StealthReport
	target, err := StealthTarget(roots)
	if err != nil {
		return rep, err
	}
	for _, dir := range []string{roots.CoreRoot, roots.RepoHomeDir, roots.TrackerDir, roots.RenderedRoot} {
		if err := fspath.EnsurePrivateDir(dir); err != nil {
			return rep, err
		}
	}
	es, err := payload.Entries()
	if err != nil {
		return rep, err
	}
	expected, err := expectedEntries(target, es)
	if err != nil {
		return rep, err
	}
	if rep.Assets, err = Install(target, expected); err != nil || !rep.Assets.OK() {
		return rep, err
	}
	if rep.TrackerInitialized, err = initTracker(o); err != nil {
		return rep, err
	}
	// Nothing committed in the checkout is read: no .agents/tiers.toml override
	// and no .agents/overlay/ (a blank Root), only the home overlays.
	rendered, err := adapters.RenderStealth(adapters.RepoOptions{
		GlobalDir: roots.GlobalDir, RepoHomeDir: roots.RepoHomeDir, CoreRoot: roots.CoreRoot,
	}, es, nil)
	if err != nil {
		return rep, err
	}
	derived, err := adapters.RenderHarnesses(rendered, o.Harnesses...)
	if err != nil {
		return rep, err
	}
	var formulas, outputs []archive.Entry
	outputs = append(outputs, derived...)
	for _, e := range es {
		if strings.HasPrefix(e.Path, stealthFormulasPrefix) {
			formulas = append(formulas, e)
		}
	}
	for _, e := range rendered {
		if IsOverlayFormula(e) {
			formulas = append(formulas, e)
		} else {
			outputs = append(outputs, e)
		}
	}
	if rep.Formulas, err = writeTree(roots.TrackerDir, formulas); err != nil {
		return rep, err
	}
	if rep.Rendered, err = writeTree(roots.RenderedRoot, outputs); err != nil {
		return rep, err
	}
	act, err := activation.ActivateStealth(roots)
	if err != nil {
		return rep, err
	}
	rep.Settings = act.Settings
	keys := stealthKeys
	w, probeErr := sandbox.Select(config.Sandbox{Backend: "auto"}, o.SandboxHost)
	isolated := false
	if probeErr == nil {
		keys = append(append([]stealthKey{}, stealthKeys...), sandboxAutoKey)
		// Network isolation needs bwrap plus pasta; sandbox-exec on macOS and
		// a bwrap host without pasta stay on the default network.
		isolated = w != nil && w.Name() == sandbox.BackendBwrap &&
			sandbox.ValidateHost(config.Sandbox{Backend: "auto", Network: sandbox.NetworkIsolated}, "", "", nil, "", o.SandboxHost) == nil
		if isolated {
			keys = append(keys, sandboxIsolatedKey)
		}
	}
	var existing, existingNetwork string
	rep.ConfigWritten, existing, existingNetwork, err = writeStealthConfig(filepath.Join(roots.RepoHomeDir, "config.toml"), keys)
	if err != nil {
		return rep, err
	}
	switch {
	case existing != "":
		rep.SandboxBackend = existing
	case probeErr == nil:
		rep.SandboxBackend = "auto"
	default:
		rep.SandboxWarning = "no sandbox is available on this host (" + probeErr.Error() +
			"); [worker.sandbox] backend is left unset, so workers run unconfined until you install one and set backend = \"auto\""
	}
	switch {
	case existingNetwork != "":
		rep.SandboxNetwork = existingNetwork
	case isolated && existing != "none":
		rep.SandboxNetwork = sandbox.NetworkIsolated
	}
	return rep, nil
}

// stealthKeys are the home-local keys a stealth install sets when unset.
var stealthKeys = []stealthKey{
	{table: "repo", key: "mode", value: `"stealth"`},
	{table: "tracker", key: "shape", value: `"local"`},
}
