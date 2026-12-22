// The offline `tiers` subcommand: resolve one persona's tier binding from the
// layered ladder, the single reader launch.mjs and other harness shims call.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/tiers"
)

const (
	tiersSubcommand     = "tiers"
	tiersVerbResolve    = "resolve"
	tiersResolveV1      = "lotan.tiers.resolve/v1"
	tiersTargetPi       = "pi"
	tiersTargetAgy      = "agy"
	exitTiersUnresolved = 1 // a well-formed request the ladder could not satisfy
)

// tiersPersonaRe is the persona name grammar the ladder itself enforces.
var tiersPersonaRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// tiersResolvePayload is the `tiers resolve --json` document. Family is set for
// the agy target and Provider for the pi target; the other is omitted.
type tiersResolvePayload struct {
	Schema   string `json:"schema"`
	Persona  string `json:"persona"`
	Tier     string `json:"tier"`
	Target   string `json:"target"`
	Family   string `json:"family,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
}

// runTiersSubcommand is `tiers resolve`: it loads the layered ladder for the
// working repository (or the user scope), applies the persona floors and prints
// one persona's binding. It is offline and read-only. Exit 0 resolved, 1 the
// ladder could not satisfy the request, 2 usage.
func runTiersSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	var agy bool
	var family, provider string
	flags := newSubcommandFlags(tiersSubcommand)
	flags.BoolVar(&asJSON, "json", opts.json, "print the JSON document")
	flags.BoolVar(&agy, "agy", false, "resolve the Antigravity (agy) family binding instead of the Pi provider binding")
	flags.StringVar(&family, "family", "", "agy family (default: the ladder's default family; needs --agy)")
	flags.StringVar(&provider, "provider", "", "Pi provider (default: the ladder's default provider; not with --agy)")
	user := addScopeFlag(flags)
	if code, ok := parseSubcommand(flags, argv, tiersUsage, stdout, stderr); !ok {
		return code
	}
	usageErr := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: "+format+"\n", append([]any{config.Program}, args...)...)
		tiersUsage(stderr)
		return exitUsage
	}
	if flags.NArg() == 0 {
		return usageErr("tiers: a verb is required (want %s)", tiersVerbResolve)
	}
	if verb := flags.Arg(0); verb != tiersVerbResolve {
		return usageErr("unknown tiers verb %q (want %s)", verb, tiersVerbResolve)
	}
	if flags.NArg() < 2 {
		return usageErr("the following arguments are required: persona")
	}
	if code, ok := refuseExtras(flags, 2, tiersUsage, stderr); !ok {
		return code
	}
	persona := flags.Arg(1)
	switch {
	case !tiersPersonaRe.MatchString(persona):
		return usageErr("invalid persona %q (want lowercase letters, digits and hyphens)", persona)
	case flags.Changed("family") && !agy:
		return usageErr("--family applies to --agy only")
	case flags.Changed("provider") && agy:
		return usageErr("--provider does not apply to --agy (use --family)")
	case *user && opts.repo != "":
		return usageErr("--user cannot be combined with --repo")
	}

	loadOpts, tolerant, err := resolveTierLoadOptions(opts, *user)
	if err != nil {
		return tiersFailure(stderr, err)
	}
	ladder, err := loadTierLadder(loadOpts, agy)
	if err != nil && tolerant && errors.Is(err, fs.ErrPermission) {
		// A stealth worker in an OS sandbox that hides ~/.lotan was handed its
		// core explicitly through $LOTAN_ASSETS_ROOT: the home layers are
		// absent rather than fatal. Anything else stays fatal.
		loadOpts.GlobalDir, loadOpts.RepoHomeDir = "", ""
		ladder, err = loadTierLadder(loadOpts, agy)
	}
	if err != nil {
		return tiersFailure(stderr, err)
	}
	payload, err := bindTierPersona(ladder, persona, agy, family, provider)
	if err != nil {
		return tiersFailure(stderr, err)
	}
	label := payload.Provider
	if agy {
		label = payload.Family
	}
	text := fmt.Sprintf("%s (%s): %s %s / %s", payload.Persona, payload.Tier, label, payload.Model, payload.Effort)
	emitTo(stdout, stderr, payload, term.ScrubTerminalText(text), asJSON)
	return exitOK
}

func tiersFailure(stderr io.Writer, err error) int {
	scrubbedPrintf(stderr, "%s: %v\n", config.Program, err)
	return exitTiersUnresolved
}

// loadTierLadder loads the layered ladder, validates the Antigravity companion
// when agy is set and holds the floored personas to their tier floors.
func loadTierLadder(opts tiers.LoadOptions, agy bool) (*tiers.Ladder, error) {
	ladder, err := tiers.LoadLayered(opts)
	if err != nil {
		return nil, err
	}
	if agy {
		if err := ladder.ValidateAgy(); err != nil {
			return nil, err
		}
	}
	if err := adapters.ValidatePersonaFloors(ladder); err != nil {
		return nil, err
	}
	return ladder, nil
}

// bindTierPersona resolves persona's binding for the agy family or the Pi
// provider, refusing an unknown persona, an unbound family or provider and an
// empty model or effort.
func bindTierPersona(ladder *tiers.Ladder, persona string, agy bool, family, provider string) (tiersResolvePayload, error) {
	p, ok := ladder.Persona(persona)
	if !ok {
		return tiersResolvePayload{}, fmt.Errorf("tiers: unknown persona %q", persona)
	}
	out := tiersResolvePayload{Schema: tiersResolveV1, Persona: persona, Tier: p.Tier, Target: tiersTargetPi}
	var b tiers.Binding
	if agy {
		out.Target = tiersTargetAgy
		if family == "" {
			family = ladder.AgyDefaultFamily()
		}
		if family == "" {
			return tiersResolvePayload{}, errors.New("tiers: no agy family: the ladder declares no default_family")
		}
		if b, ok = ladder.AgyBinding(persona, family); !ok {
			return tiersResolvePayload{}, fmt.Errorf("tiers: persona %q has no agy binding for family %q", persona, family)
		}
		out.Family = family
	} else {
		if provider == "" {
			provider = ladder.DefaultProvider()
		}
		if provider == "" {
			return tiersResolvePayload{}, errors.New("tiers: no provider: the ladder declares no default_provider")
		}
		if b, ok = p.Bindings[provider]; !ok {
			return tiersResolvePayload{}, fmt.Errorf("tiers: persona %q has no binding for provider %q", persona, provider)
		}
		out.Provider = provider
	}
	if b.Model == "" || b.Effort == "" {
		return tiersResolvePayload{}, fmt.Errorf("tiers: persona %q resolves to an empty model or effort", persona)
	}
	out.Model, out.Effort = b.Model, b.Effort
	return out, nil
}

// resolveTierLoadOptions maps the invocation onto the four-layer load options.
//
//   - --user: the core is the user's home (else ~/.lotan/user-assets), no repo.
//   - stealth (LOTAN_STEALTH=1 or the trusted local [repo] mode = "stealth"):
//     RepoRoot is blank so no checkout .agents/* file is read, and the core is
//     $LOTAN_ASSETS_ROOT, else ~/.lotan/user-assets, else home.
//   - otherwise the workspace repoRoot (--repo, else the git toplevel of the
//     cwd so a linked worktree honors its own .agents/*, else $LOTAN_REPO,
//     else none) is the repo layer, and the core is the first of repoRoot,
//     $LOTAN_REPO, the primary checkout, $LOTAN_ASSETS_ROOT, home and
//     ~/.lotan/user-assets that carries an adapter manifest.
//
// tolerant reports that unreadable home layers may be dropped (LOTAN_STEALTH=1
// with an explicitly passed, valid $LOTAN_ASSETS_ROOT).
func resolveTierLoadOptions(opts options, user bool) (load tiers.LoadOptions, tolerant bool, err error) {
	home, err := registryHome()
	if err != nil {
		return tiers.LoadOptions{}, false, err
	}
	global := fspath.PrivateRootUnder(home)
	userAssets := config.UserAssetsDir(home)
	envStealth := os.Getenv(assetroots.EnvStealth) == "1"
	assets := os.Getenv(assetroots.EnvAssetsRoot)
	if user {
		return tiers.LoadOptions{CoreRoot: firstTierCore(home, userAssets), GlobalDir: global}, false, nil
	}

	repoRoot, err := tierWorkspaceRoot(opts)
	if err != nil {
		return tiers.LoadOptions{}, false, err
	}
	var layout config.Layout
	var layoutErr error
	if repoRoot != "" {
		layout, layoutErr = config.ResolveLayout(repoRoot)
	}
	stealth := envStealth
	if !stealth && repoRoot != "" {
		if layoutErr != nil {
			return tiers.LoadOptions{}, false, layoutErr
		}
		if stealth, err = localTierStealth(repoRoot, opts); err != nil {
			return tiers.LoadOptions{}, false, err
		}
	}
	if stealth {
		repoHome := ""
		if layoutErr == nil {
			repoHome = layout.RepoDir
		}
		return tiers.LoadOptions{
			CoreRoot:    firstTierCore(assets, userAssets, home),
			GlobalDir:   global,
			RepoHomeDir: repoHome,
		}, envStealth && hasTierAdapter(assets), nil
	}
	if repoRoot != "" && layoutErr != nil {
		return tiers.LoadOptions{}, false, layoutErr
	}
	candidates := []string{repoRoot, os.Getenv(repoEnv)}
	if layout.GitCommonDir != "" {
		candidates = append(candidates, filepath.Dir(layout.GitCommonDir))
	}
	candidates = append(candidates, assets, home, userAssets)
	return tiers.LoadOptions{
		CoreRoot:    firstTierCore(candidates...),
		GlobalDir:   global,
		RepoRoot:    repoRoot,
		RepoHomeDir: layout.RepoDir,
	}, false, nil
}

// tierWorkspaceRoot is the repository whose .agents/* layers apply: --repo,
// else the git toplevel of the cwd, else $LOTAN_REPO, else "" (outside any
// repository, the user scope). An ambiguous git failure with no $LOTAN_REPO
// refuses rather than quietly reading no repository layers.
func tierWorkspaceRoot(opts options) (string, error) {
	if opts.repo != "" {
		return resolveRepoTarget(opts.repo, "--repo")
	}
	lastGitFailure = nil
	out, ok := runGit("rev-parse", "--show-toplevel")
	if ok && strings.TrimSpace(out) != "" {
		return fspath.ResolvePrefix(strings.TrimSuffix(out, "\n"))
	}
	if env := os.Getenv(repoEnv); env != "" {
		return fspath.ResolvePrefix(env)
	}
	if !ok && lastGitFailure != nil {
		return "", fmt.Errorf("cannot determine the repository root (%w); pass --repo to choose it", lastGitFailure)
	}
	return "", nil
}

// localTierStealth reports whether the trusted local layers resolve
// [repo] mode = "stealth" for repoRoot. Only the explicit mode isolates the
// checkout; "auto" (a repository that merely lacks .lotan/) does not.
func localTierStealth(repoRoot string, opts options) (bool, error) {
	explicit := ""
	if opts.config != "" {
		expanded, ok := expandUser(opts.config)
		if !ok {
			return false, homeDirError("--config", opts.config)
		}
		explicit = expanded
	}
	cfg, err := config.LoadWithOptions(repoRoot, explicit, config.LoadOptions{TolerateUnreadableHome: true})
	if err != nil {
		return false, err
	}
	return cfg.Repo.Mode == config.RepoModeStealth, nil
}

// hasTierAdapter reports whether root carries an adapter manifest.
func hasTierAdapter(root string) bool {
	if root == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(root, filepath.FromSlash(tiers.AdapterPath)))
	return err == nil && info.Mode().IsRegular()
}

// firstTierCore is the first non-blank candidate carrying an adapter manifest,
// else the last candidate (whose absent ladder then refuses the persona).
func firstTierCore(candidates ...string) string {
	last := ""
	for _, c := range candidates {
		if c == "" {
			continue
		}
		last = c
		if hasTierAdapter(c) {
			return c
		}
	}
	return last
}

func tiersUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--repo TARGET] [--json] tiers resolve [--agy] [--family FAMILY] [--provider PROVIDER] [--user] [--json] <persona>\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, `Print one persona's tier binding from the layered ladder (offline, read-only).

  resolve  Pi provider binding by default; --agy resolves the Antigravity family
           binding (default family unless --family); --user reads the user scope
           (no repository layers)

Exit 0 resolved, 1 the ladder could not satisfy the request, 2 usage.
`); err != nil {
		return
	}
}
