package main

import (
	"fmt"
	"io"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

const compactSubcommand = "compact"

// compactResetter is the command's narrow boundary over a built compactor.
// It lets command tests supply both observable ResetNow outcomes without
// changing the declared compactorFor builder seam.
type compactResetter interface {
	ResetNow(string, *scheduler.TickReport, string) compact.Outcome
}

// compactorFor is buildCompactor behind the command's test seam.
var compactorFor = func(
	cfg config.Config, mux multiplexer.Client, st *store.Store, homePaneID, domain string, env map[string]string,
) (compactResetter, error) {
	return buildCompactor(cfg, mux, st, homePaneID, domain, env)
}

// runCompactSubcommand resets the pane this command was launched from.
func runCompactSubcommand(argv []string, rawSession string, opts options, stdout, stderr io.Writer) int {
	var reason string
	fs := newSubcommandFlags(compactSubcommand)
	fs.StringVar(&reason, "reason", "asked for by hand", "reason to record for this reset")
	if code, ok := parseNoPositional(fs, argv, compactUsage, stdout, stderr); !ok {
		return code
	}

	cfg, err := buildConfig(opts)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if !cfg.Compact.Enabled {
		if _, err := fmt.Fprintf(stderr, "%s: [compact] enabled is false, so nothing may type into the home pane. That switch is the only assertion that an agent, rather than a shell, is reading it — set it in the home-local config layer (the local_config path `shachar config --paths` prints) along with `reset_line` and `skill_command`.\n", config.Program); err != nil {
			return exitUsage
		}
		return exitError
	}

	session, err := sessionName(rawSession, cfg)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	env := zellij.EnvironMap()
	mux, homePaneID, err := compactMultiplexer(cfg, opts.multiplexer, session, env)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	st := store.New(cfg, nil)
	compactor, err := compactorFor(cfg, mux, st, homePaneID, "", env)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	outcome := compactor.ResetNow(reason, nil, prompts.Resolve(cfg).Supervisor)
	payload := compactPayloadFromOutcome(outcome)
	emit(payload, outcome.Describe(), opts.json)
	if len(outcome.Errors) > 0 {
		return exitTickFailed
	}
	return exitOK
}

// compactMultiplexer builds the session-bound client and the home pane it
// resets. The ambient pane id is checked against the bound session before
// anything is typed into it, on every backend. On zellij a
// ZELLIJ_SESSION_NAME other than the bound session is refused by the client's
// HomePaneID inside boundHomePane, still before any zellij call.
func compactMultiplexer(cfg config.Config, muxFlag, session string, env map[string]string) (multiplexer.Client, string, error) {
	backend, err := multiplexer.Detect(muxFlag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return nil, "", err
	}
	mux, err := newMultiplexer(cfg, backend, session, env)
	if err != nil {
		return nil, "", err
	}
	homePaneID, err := boundHomePane(mux)
	if err != nil {
		return nil, "", err
	}
	return mux, homePaneID, nil
}

// compactPayloadFromOutcome renders the compact outcome as its --json payload.
func compactPayloadFromOutcome(outcome compact.Outcome) struct {
	Reason  string   `json:"reason"`
	Nonce   string   `json:"nonce"`
	Settled bool     `json:"settled"`
	Sent    bool     `json:"sent"`
	Errors  []string `json:"errors"`
} {
	errors := outcome.Errors
	if errors == nil {
		errors = []string{}
	}
	return struct {
		Reason  string   `json:"reason"`
		Nonce   string   `json:"nonce"`
		Settled bool     `json:"settled"`
		Sent    bool     `json:"sent"`
		Errors  []string `json:"errors"`
	}{
		Reason: outcome.Reason, Nonce: outcome.Nonce, Settled: outcome.Settled,
		Sent: outcome.Sent, Errors: errors,
	}
}

func compactUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] compact [--reason REASON]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Reset the home pane now, without waiting for a trigger."); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "\noptions:"); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "  --reason string   reason to record for this reset (default: \"asked for by hand\")"); err != nil {
		return
	}
}
