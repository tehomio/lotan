// Session and loop-registration helpers for conduct: resolving which
// multiplexer session a conduct run binds to, and its home pane.

package main

import (
	"errors"
	"os"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/zellij"
)

// noZellijSessionMessage is the refusal when a zellij fleet has no session to
// act on. It is zellij-only: herdr discovers its own socket.
const noZellijSessionMessage = "no zellij session to work against: pass --session <name>, set [zellij] session in the home-local config layer (the local_config path `shachar config --paths` prints), or start this from inside the session itself ($ZELLIJ_SESSION_NAME)"

// zellijBoundSession is the zellij session a conductor is bound to, read from
// the client itself (zellij.BoundSession) so buildSeams hands the conductor the
// session its client was actually built with, not a second derivation of the
// "bound session, else $ZELLIJ_SESSION_NAME" rule (zellij.ResolveSession). nil
// on herdr, or when the client knows no session.
func zellijBoundSession(bound multiplexer.Client) *string {
	name, ok := zellij.BoundSession(bound)
	if !ok || name == "" {
		return nil
	}
	return &name
}

// zellijHomeSession is the zellij session a home pane taken from this
// process's environment is known to live in, for stamping into a
// registration: $ZELLIJ_SESSION_NAME only. nil on herdr, or when it is unset —
// even if --session or [zellij] session names one, because the pane is then
// only known to be in the bound session by pane-id membership, which can
// coincide across sessions, and a stamp reads as verified to a conductor bound
// to that session. At the stamping call sites HomePaneID has already refused a
// bound session that differs from a set $ZELLIJ_SESSION_NAME, so a stamp is
// always the bound session when one is bound. The backend is read from bound,
// the client the home pane was checked against, rather than detected again.
func zellijHomeSession(bound multiplexer.Client, env map[string]string) *string {
	if _, ok := zellij.BoundSession(bound); !ok {
		return nil
	}
	name := env[zellij.EnvSession]
	if name == "" {
		return nil
	}
	return &name
}

// requireServeSession refuses a zellij serve that has no session to run in:
// with no session named, the ambient multiplexer must itself be inside one.
func requireServeSession(cfg config.Config, muxFlag, session string, env map[string]string) error {
	backend, err := multiplexer.Detect(muxFlag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return err
	}
	if backend != multiplexer.BackendZellij || session != "" {
		return nil
	}
	if !newAmbientMultiplexer(cfg, backend, env).Inside() {
		return errors.New(noZellijSessionMessage)
	}
	return nil
}

// attachHomePane requires the ambient multiplexer to be inside a session, then
// returns the home pane of the (possibly named) bound session. On every
// backend the ambient pane id (HERDR_PANE_ID, or ZELLIJ_PANE_ID normalised to
// terminal_<n>) must be in the bound session's snapshot: it belongs to the
// session this process was launched in, --session may name another, and pane
// ids coincide across sessions on both backends. On zellij a
// ZELLIJ_SESSION_NAME that differs from the bound session is refused by the
// zellij client's HomePaneID, before the pane check and before any zellij call.
func attachHomePane(cfg config.Config, muxFlag, session string, env map[string]string) (string, error) {
	paneID, _, err := attachBoundHomePane(cfg, muxFlag, session, env)
	return paneID, err
}

// attachBoundHomePane is attachHomePane that also returns the session-bound
// client it checked the pane against, so a caller stamping the home pane's
// session reads it from that client (zellijHomeSession) instead of detecting
// the backend a second time.
func attachBoundHomePane(cfg config.Config, muxFlag, session string, env map[string]string,
) (string, multiplexer.Client, error) {
	backend, err := multiplexer.Detect(muxFlag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return "", nil, err
	}
	if err := newAmbientMultiplexer(cfg, backend, env).RequireInside(); err != nil {
		return "", nil, err
	}
	bound, err := newMultiplexer(cfg, backend, session, env)
	if err != nil {
		return "", nil, err
	}
	paneID, err := boundHomePane(bound)
	if err != nil {
		return "", nil, err
	}
	return paneID, bound, nil
}

// boundHomePane returns bound's home pane. On every backend it must also be in
// the bound session's snapshot: the ambient pane id belongs to the session
// this process was launched in, and --session may name another whose pane ids
// coincide (zellij's are small per-session integers). Membership is therefore
// necessary, not sufficient: on zellij the client's HomePaneID also refuses a
// ZELLIJ_SESSION_NAME other than the bound session. The membership refusal is
// scheduler.HomePane's, the one loop and tick give.
func boundHomePane(bound multiplexer.Client) (string, error) {
	paneID, err := bound.HomePaneID()
	if err != nil {
		return "", err
	}
	snapshot, err := bound.Snapshot()
	if err != nil {
		return "", err
	}
	if _, err := scheduler.HomePane(snapshot, paneID); err != nil {
		return "", err
	}
	return paneID, nil
}

func conductLoopRegistration(cfg config.Config, muxFlag, rawSession string) (*fleets.Registration, error) {
	env := zellij.EnvironMap()
	backend, err := multiplexer.Detect(muxFlag, cfg.Multiplexer.Backend, env)
	if err != nil {
		return nil, err
	}
	ambient := newAmbientMultiplexer(cfg, backend, env)
	if !ambient.Inside() {
		return conductDetachedLoopRegistration(cfg, rawSession, ambient, backend)
	}
	return conductAttachedLoopRegistration(cfg, rawSession, env, backend)
}

func conductDetachedLoopRegistration(cfg config.Config, rawSession string,
	ambient ambientMultiplexer, backend multiplexer.Backend,
) (*fleets.Registration, error) {
	registered, _ := fleets.Scan(cfg.StateDir)
	if len(registered) == 0 {
		return nil, ambient.RequireInside()
	}
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return nil, err
	}
	if session == "" && backend == multiplexer.BackendZellij {
		return nil, errors.New(noZellijSessionMessage)
	}
	return nil, nil
}

func conductAttachedLoopRegistration(cfg config.Config, rawSession string,
	env map[string]string, backend multiplexer.Backend,
) (*fleets.Registration, error) {
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		return nil, err
	}
	zc, err := newMultiplexer(cfg, backend, session, env)
	if err != nil {
		return nil, err
	}
	paneID, err := zc.HomePaneID()
	if err != nil {
		return nil, err
	}
	snapshot, err := zc.Snapshot()
	if err != nil {
		return nil, err
	}
	tab, err := scheduler.HomeTabBase(cfg, snapshot, paneID)
	if err != nil {
		return nil, err
	}
	// The tab is only where the fleet's pane lives, shown as the registration's
	// tab_base: it never names the fleet. A tab with no name, or one a
	// registration cannot carry, falls back to the repository-derived default tab
	// base. A tab read from the home terminal is explicit: RegisterSelf adopts it
	// over a stale stored tab_base, where a defaulted one never replaces it.
	domain := fleetRegistryName(cfg)
	explicit := false
	if _, err := fleets.RequireTabBase(tab); err != nil {
		tab = conductDefaultTab(cfg, domain)
	} else {
		explicit = true
	}
	reg := conductRegistration(domain, tab, &paneID, fleets.SourceLoop)
	reg.TabExplicit = explicit
	// The loop's own pid bounds this registration's life (fleets.StaleLoop): a conductor
	// stops serving it once this process is gone, even if the pane outlives it.
	pid := os.Getpid()
	reg.LoopPID = &pid
	reg.HomePaneSession = zellijHomeSession(zc, env)
	return &reg, nil
}
