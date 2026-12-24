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
	removed := addRemovedScopeFlags(flags)
	if code, ok := parseSubcommand(flags, argv, tiersUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := removed.check(tiersSubcommand+" "+tiersVerbResolve, stderr); !ok {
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
	}

	loadOpts, err := resolveTierLoadOptions(opts)
	if err != nil {
		return tiersFailure(stderr, err)
	}
	ladder, err := loadTierLadder(loadOpts, agy)
	if err != nil && os.Getenv(assetroots.EnvAssetsRoot) != "" && errors.Is(err, fs.ErrPermission) {
		// A sandboxed consumer worker may mask ~/.lotan while exposing the core
		// explicitly through $LOTAN_ASSETS_ROOT: drop unreadable home layers.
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

// resolveTierLoadOptions maps the invocation's detected scope onto the four-layer
// load options using config.Layout. For tiers resolve, a linked worktree's own
// git toplevel takes precedence over $LOTAN_REPO so branch-local .agents/*
// overrides apply.
func resolveTierLoadOptions(opts options) (tiers.LoadOptions, error) {
	if opts.repo == "" {
		lastGitFailure = nil
		if out, ok := runGit("rev-parse", "--show-toplevel"); ok && strings.TrimSpace(out) != "" {
			if top, err := fspath.ResolvePrefix(strings.TrimSuffix(out, "\n")); err == nil {
				opts.repo = top
			}
		}
	}
	rs, err := resolveDetectedScope(opts)
	if err != nil {
		return tiers.LoadOptions{}, err
	}
	switch rs.scope {
	case scopeSource:
		return tiers.LoadOptions{
			CoreRoot:    rs.layout.RepoRoot,
			GlobalDir:   rs.layout.UserLayerDir,
			RepoRoot:    rs.layout.RepoRoot,
			RepoHomeDir: rs.layout.RepoLayerDir,
		}, nil
	case scopeConsumer:
		core := rs.layout.UserCoreRoot
		if env := os.Getenv(assetroots.EnvAssetsRoot); env != "" {
			core = env
		}
		return tiers.LoadOptions{
			CoreRoot:    core,
			GlobalDir:   rs.layout.UserLayerDir,
			RepoRoot:    rs.layout.RepoRoot,
			RepoHomeDir: rs.layout.RepoLayerDir,
		}, nil
	default:
		return tiers.LoadOptions{
			CoreRoot:  rs.layout.UserCoreRoot,
			GlobalDir: rs.layout.UserLayerDir,
		}, nil
	}
}

func tiersUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--repo TARGET] [--json] tiers resolve [--agy] [--family FAMILY] [--provider PROVIDER] [--json] <persona>\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprint(w, `Print one persona's tier binding from the layered ladder (offline, read-only).

  resolve  Pi provider binding by default; --agy resolves the Antigravity family
           binding (default family unless --family)

Exit 0 resolved, 1 the ladder could not satisfy the request, 2 usage.
`); err != nil {
		return
	}
}
