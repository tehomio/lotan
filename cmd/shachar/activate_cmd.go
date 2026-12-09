// The offline `activate` subcommand.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package main

import (
	"fmt"
	"io"

	"github.com/tehomio/lotan/internal/activation"
	"github.com/tehomio/lotan/internal/config"
)

const activateSubcommand = "activate"

// runActivateSubcommand writes the checkout's Pi settings for one persona
// profile, from the tier ladder (internal/activation). It is offline: no
// multiplexer session, tracker, journal, network or pi. An activation refusal
// prints the error to stderr, exits exitError and leaves the existing settings
// file untouched.
func runActivateSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	fs := newSubcommandFlags(activateSubcommand)
	if code, ok := parseSubcommand(fs, argv, activateUsage, stdout, stderr); !ok {
		return code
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

func activateUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s activate <profile>\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Write .pi/settings.json from the tier ladder and the named persona profile."); err != nil {
		return
	}
}
