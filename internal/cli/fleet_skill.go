package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/supervisor"
)

// skillDelivery is what briefing the live same-host supervisors about a
// supervisor skill update needs from the world; buildSeams binds it to the
// real home, [server] table and multiplexers, and the tests to fakes.
type skillDelivery struct {
	// Home is the user's home directory.
	Home string
	// Server is the resolved [server] table; the Hub is asked only when it is
	// enabled.
	Server config.Server
	// HubURL overrides the Hub's base URL; "" derives it from Server.
	HubURL string
	// HubTokenFile holds the Hub admin token discovery sends; "" means
	// Server.TokenFile.
	HubTokenFile string
	// Bound is the conductor's bound backend, the fallback for a Hub-only
	// supervisor that names none.
	Bound multiplexer.Backend
	// Client returns the multiplexer client that can type into e's pane.
	Client func(e supervisor.Entry) (multiplexer.Client, error)
}

// Deliver types the soft-refresh notice for digest into every live same-host
// supervisor pane once per (supervisor, digest) across the host's conductors.
// It reports whether any pane received the notice now.
//
// An error means "retry on the next tick": a pane write failed, or nobody could
// be found while a discovery source was failing (the supervisor may simply be on
// the source that could not be read). A host with no live supervisor is not an
// error — there is nobody to tell.
func (d skillDelivery) Deliver(ctx context.Context, digest string) (bool, error) {
	found := supervisor.DiscoverSameHost(ctx, supervisor.DiscoverOptions{
		Home: d.Home, Server: d.Server, HubURL: d.HubURL, HubTokenFile: d.HubTokenFile, BoundBackend: d.Bound,
	})
	if len(found.Entries) == 0 {
		return false, errors.Join(found.Warnings...)
	}
	res, err := supervisor.BriefOnSkillChange(supervisor.BriefOptions{
		Home: d.Home,
		WriteChars: func(e supervisor.Entry, text string) error {
			client, err := d.Client(e)
			if err != nil {
				return err
			}
			return client.WriteChars(e.TerminalID, text)
		},
	}, found.Entries, digest)
	return len(res.Briefed) > 0, err
}

// supervisorSkillNotifier is Seams.NotifySupervisorSkill for a conductor bound
// to mux. A supervisor in the conductor's own backend (and session, when the
// entry names one) is reached through the bound, non-headless client; one in
// another backend or session gets a client built for it.
func supervisorSkillNotifier(cfg config.Config, mux seamMultiplexers, session string, env map[string]string) func(string) (bool, error) {
	return func(digest string) (bool, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		server, err := config.LoadServer(home)
		if err != nil {
			return false, err
		}
		hubURL := ""
		if server.Enabled {
			if hubURL, err = supervisorHubURL(server.Address); err != nil {
				return false, err
			}
		}
		d := skillDelivery{
			Home: home, Server: server, HubURL: hubURL, HubTokenFile: hubAdminTokenFile(server, ""), Bound: mux.backend,
			Client: func(e supervisor.Entry) (multiplexer.Client, error) {
				return skillClientFor(e, mux, session, func(backend multiplexer.Backend, session string) (multiplexer.Client, error) {
					return newMultiplexer(cfg, backend, session, env)
				})
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return d.Deliver(ctx, digest)
	}
}

// skillClientFor picks the client that can type into e's pane: the bound,
// session-bound operations client when e is in the conductor's own backend (and
// session, when e names one), else whatever build makes for e's backend and
// session. An entry naming no backend is in the bound one; a headless backend
// has no panes and is refused.
func skillClientFor(e supervisor.Entry, mux seamMultiplexers, session string, build func(multiplexer.Backend, string) (multiplexer.Client, error)) (multiplexer.Client, error) {
	backend := multiplexer.Backend(e.MuxBackend)
	if backend == "" {
		backend = mux.backend
	}
	if backend == multiplexer.BackendHeadless || backend == "" {
		return nil, fmt.Errorf("supervisor %s: backend %q has no panes to type into", e.SupervisorID, backend)
	}
	if backend == mux.backend && (e.Session == "" || e.Session == session) {
		return mux.operations()
	}
	return build(backend, e.Session)
}
