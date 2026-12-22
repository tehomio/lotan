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
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/term"
)

const activateSubcommand = "activate"

// activateUserSchema is the JSON document `activate --user --json` prints.
const activateUserSchema = "lotan.activate.user/v1"

// activateUserPayload is the JSON document of `activate --user`.
type activateUserPayload struct {
	Schema   string `json:"schema"`
	Settings string `json:"settings"`
	Changed  bool   `json:"changed"`
}

// runActivateSubcommand writes Pi settings from the tier ladder
// (internal/activation). `activate <profile>` writes the checkout's
// .pi/settings.json for one persona profile; `activate --user` merges the
// ladder's subagent bindings into the operator's user-scope Pi settings. It is
// offline: no multiplexer session, tracker, journal, network or pi. An
// activation refusal prints the error to stderr, exits exitError and leaves the
// existing settings file untouched.
func runActivateSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	asJSON := opts.json
	fs := newSubcommandFlags(activateSubcommand)
	userScope := addScopeFlag(fs)
	fs.BoolVar(&asJSON, "json", opts.json, "print the JSON document")
	if code, ok := parseSubcommand(fs, argv, activateUsage, stdout, stderr); !ok {
		return code
	}
	if *userScope {
		return runActivateUser(fs.NArg(), asJSON, stdout, stderr)
	}
	if asJSON {
		scrubbedPrintf(stderr, "%s: --json applies to `activate --user` only\n", config.Program)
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
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return admissionError(stderr, err)
	}
	res, err := activation.Activate(root, profile)
	if err != nil {
		return admissionError(stderr, err)
	}
	scrubbedPrintf(stdout, "activated profile %s: wrote %s\n", profile, res.Settings)
	return exitOK
}

// runActivateUser is `activate --user`: it takes no positional and reads no
// repository, so --repo is ignored.
func runActivateUser(positionals int, asJSON bool, stdout, stderr io.Writer) int {
	if positionals != 0 {
		scrubbedPrintf(stderr, "%s: --user takes no profile argument\n", config.Program)
		activateUsage(stderr)
		return exitUsage
	}
	res, err := activation.ActivateUser(activation.UserOptions{})
	if err != nil {
		return admissionError(stderr, err)
	}
	text := "user settings already current: " + res.Settings
	if res.Changed {
		text = "activated user settings: wrote " + res.Settings
	}
	emitTo(stdout, stderr, activateUserPayload{Schema: activateUserSchema, Settings: res.Settings, Changed: res.Changed},
		term.ScrubTerminalText(text), asJSON)
	return exitOK
}

func activateUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [--json] activate [--user] [--json] [profile]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  activate <profile>   write .pi/settings.json from the tier ladder and the named persona profile"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  activate --user      merge the ladder's subagent bindings into the user-scope Pi settings"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "                       ($PI_CODING_AGENT_DIR/settings.json); takes no profile; --json prints a document"); err != nil {
		return
	}
}
