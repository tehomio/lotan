// The offline `activate` subcommand.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"io"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
)

const activateSubcommand = "activate"

// activateUserSchema is the JSON document `activate --json` prints outside the
// source repository.
const activateUserSchema = "lotan.activate.user/v1"

// activateUserPayload is the JSON document of `activate` outside the source repository.
type activateUserPayload struct {
	Schema       string `json:"schema"`
	Settings     string `json:"settings"`
	Changed      bool   `json:"changed"`
	RepoSettings string `json:"repo_settings,omitempty"`
}

// runActivateSubcommand writes Pi settings from the tier ladder
// (internal/activation) according to the detected scope:
//   - source: `activate <profile>` writes the checkout's .pi/settings.json;
//   - consumer: re-renders <rendered>/.pi/settings.json and merges user bindings;
//     a <profile> argument exits 2;
//   - user (outside a repo): merges user bindings into $PI_CODING_AGENT_DIR/settings.json;
//     a <profile> argument exits 2.
//
// It is offline: no multiplexer session, tracker, journal, network or pi. An
// activation refusal prints the error to stderr, exits exitError and leaves the
// existing settings file untouched.
func runActivateSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(activateSubcommand)
	removed := addRemovedScopeFlags(fs)
	fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")
	if code, ok := parseSubcommand(fs, argv, activateUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := removed.check(activateSubcommand, stderr); !ok {
		return code
	}
	rs, err := resolveDetectedScope(opts)
	if err != nil {
		return admissionError(stderr, err)
	}
	if rs.scope != scopeSource {
		return runActivateNonSource(rs, opts, fs.NArg(), asJSON, stdout, stderr)
	}
	if asJSON {
		scrubbedPrintf(stderr, "%s: --json applies outside the source repository only\n", config.Program)
		activateUsage(stderr)
		return exitUsage
	}
	if fs.NArg() == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: the following arguments are required: profile\n", config.Program); err != nil {
			return exitUsage
		}
		activateUsage(stderr)
		return exitUsage
	}
	if code, ok := refuseExtras(fs, 1, activateUsage, stderr); !ok {
		return code
	}
	profile := fs.Arg(0)
	res, err := activation.Activate(rs.layout.RepoRoot, profile)
	if err != nil {
		return admissionError(stderr, err)
	}
	reportReplaced(stderr, res.Replaced)
	scrubbedPrintf(stdout, "activated profile %s: wrote %s\n", profile, res.Settings)
	return exitOK
}

// runActivateNonSource handles `activate` in a consumer repository (re-render
// <rendered>/.pi/settings.json + merge user bindings) or outside any repository
// (merge user bindings only). A positional <profile> argument exits 2.
func runActivateNonSource(rs resolvedScope, opts options, positionals int, asJSON bool, stdout, stderr io.Writer) int {
	if positionals != 0 {
		scrubbedPrintf(stderr, "%s: activate takes no profile argument outside the source repository\n", config.Program)
		activateUsage(stderr)
		return exitUsage
	}
	var repoRes activation.Result
	if rs.scope == scopeConsumer {
		cfg, cfgErr := resolveConfig(opts)
		if cfgErr != nil {
			cfg = config.DefaultConfig(rs.layout.RepoRoot)
		}
		roots := assetroots.Resolve(cfg, rs.layout)
		var err error
		if repoRes, err = activation.ActivateRendered(roots); err != nil {
			return admissionError(stderr, err)
		}
	}
	userRes, err := activation.ActivateUser(activation.UserOptions{})
	if err != nil {
		return admissionError(stderr, err)
	}
	reportReplaced(stderr, repoRes.Replaced, userRes.Replaced)
	doc := activateUserPayload{
		Schema:       activateUserSchema,
		Settings:     userRes.Settings,
		Changed:      userRes.Changed,
		RepoSettings: repoRes.Settings,
	}
	text := "user settings already current: " + userRes.Settings
	if userRes.Changed {
		text = "activated user settings: wrote " + userRes.Settings
	}
	if repoRes.Settings != "" {
		text = "activated repo settings: wrote " + repoRes.Settings + "\n" + text
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), asJSON)
	return exitOK
}

// reportReplaced writes one stderr notice per activation that overwrote model
// bindings differing from the tier ladder, naming the backup it kept.
func reportReplaced(stderr io.Writer, reps ...activation.Replacement) {
	for _, r := range reps {
		if msg := r.Message(); msg != "" {
			scrubbedPrintf(stderr, "%s: %s\n", config.Program, msg)
		}
	}
}

func activateUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--json] activate [--json] [profile]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  activate             in a consumer repository: re-render <rendered>/.pi/settings.json and merge user Pi bindings;"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "                       outside a repository: merge user Pi bindings ($PI_CODING_AGENT_DIR/settings.json)"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  activate <profile>   in tehomio/lotan: write .pi/settings.json from the tier ladder and named persona profile"); err != nil {
		return
	}
}
