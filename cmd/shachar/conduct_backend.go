package main

import (
	"fmt"
	"path/filepath"
	"strconv"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/tmux"
	"github.com/tehomio/lotan/internal/zellij"
)

// describeMultiplexer is the one line a conductor prints at start naming the backend it resolved,
// how it was chosen, and the session/socket it will drive. ok is false when the backend cannot be
// resolved (DetectWithSource failed) or its Source is one describeSource does not name; the caller
// then prints nothing and the existing path reports any error.
func describeMultiplexer(cfg config.Config, flag, session string, env map[string]string) (string, bool) {
	backend, from, err := multiplexer.DetectWithSource(flag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return "", false
	}
	source, ok := describeSource(from)
	if !ok {
		return "", false
	}
	// env text is untrusted: scrub and cap before it reaches a terminal.
	quote := func(v, empty string) string {
		if v == "" {
			return empty
		}
		return strconv.Quote(term.Head(term.ScrubName(v), 200))
	}
	if backend == multiplexer.BackendHerdrCore {
		return fmt.Sprintf("%s: multiplexer herdr-core (%s), terminal %s", config.Program, source,
			quote(env[multiplexer.EnvHerdrCoreInside], "(none)")), true
	}
	if backend == multiplexer.BackendHerdr {
		s := session
		if s == "" {
			s = env[herdr.EnvSession]
		}
		return fmt.Sprintf("%s: multiplexer herdr (%s), session %s, socket %s", config.Program, source,
			quote(s, "(herdr default)"), quote(env[herdr.EnvSocketPath], "(herdr default)")), true
	}
	if backend == multiplexer.BackendTmux {
		return fmt.Sprintf("%s: multiplexer tmux (%s), session %s, server %s", config.Program, source,
			quote(session, "(current)"), quote(tmux.Endpoint(env), "(none)")), true
	}
	if backend == multiplexer.BackendHeadless {
		return fmt.Sprintf("%s: multiplexer headless (%s), state %s", config.Program, source,
			quote(filepath.Join(cfg.StateDir, "headless"), "(none)")), true
	}
	s := zellij.ResolveSession(session, env)
	return fmt.Sprintf("%s: multiplexer zellij (%s), session %s", config.Program, source, quote(s, "(none)")), true
}

// describeSource names how a backend was chosen. Source is a string type, so Go does not enforce
// that this switch is exhaustive: ok is false for any value it does not name, rather than letting
// a Source added to multiplexer without a case here print as "auto: default".
func describeSource(from multiplexer.Source) (string, bool) {
	switch from {
	case multiplexer.SourceFlag:
		return "--multiplexer", true
	case multiplexer.SourceConfig:
		return "[multiplexer] backend", true
	case multiplexer.SourceEnvHerdr:
		return "auto: " + multiplexer.EnvHerdrInside + " is set", true
	case multiplexer.SourceEnvHerdrCore:
		return "auto: " + multiplexer.EnvHerdrCoreInside + " is set", true
	case multiplexer.SourceEnvTmux:
		return "auto: " + multiplexer.EnvTmuxInside + " is set", true
	case multiplexer.SourceEnvZellij:
		return "auto: " + multiplexer.EnvZellijInside + " is set", true
	case multiplexer.SourceDefault:
		return "auto: default", true
	default:
		return "", false
	}
}
