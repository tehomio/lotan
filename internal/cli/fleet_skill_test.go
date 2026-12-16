package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/supervisor"
)

const skillTestDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func skillTestHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { // the private helpers refuse a group-writable home
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// TestSkillDeliveryBriefsTheRegisteredSupervisorOnceAcrossCalls: a same-host
// supervisor in the registry is typed the notice through its backend's client,
// and a second delivery of the same digest (another conductor, a retry) writes
// nothing.
func TestSkillDeliveryBriefsTheRegisteredSupervisorOnceAcrossCalls(t *testing.T) {
	home := skillTestHome(t)
	host, _ := os.Hostname()
	entry := supervisor.Entry{SupervisorID: host + ":t1", Host: host, TerminalID: "t1", MuxBackend: string(multiplexer.BackendHerdrCore)}
	if err := supervisor.UpsertRegistry(home, entry, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := multiplexer.NewFake()
	d := skillDelivery{
		Home: home, Bound: multiplexer.BackendHerdrCore,
		Client: func(supervisor.Entry) (multiplexer.Client, error) { return fake, nil },
	}

	delivered, err := d.Deliver(context.Background(), skillTestDigest)
	if err != nil || !delivered {
		t.Fatalf("first delivery = %v, %v; want delivered", delivered, err)
	}
	if len(fake.Written) != 1 || fake.Written[0][0] != "t1" {
		t.Fatalf("written = %v, want one notice typed into t1", fake.Written)
	}
	if delivered, err = d.Deliver(context.Background(), skillTestDigest); err != nil || delivered || len(fake.Written) != 1 {
		t.Fatalf("second delivery = %v, %v with %d writes; want a deduped no-op", delivered, err, len(fake.Written))
	}
}

// TestSkillDeliveryWithNoLiveSupervisorIsNotAnError: nobody to tell is a
// finished job, and no client is ever built for it.
func TestSkillDeliveryWithNoLiveSupervisorIsNotAnError(t *testing.T) {
	d := skillDelivery{
		Home: skillTestHome(t),
		Client: func(supervisor.Entry) (multiplexer.Client, error) {
			return nil, errors.New("no client should be built")
		},
	}
	if delivered, err := d.Deliver(context.Background(), skillTestDigest); err != nil || delivered {
		t.Fatalf("delivery = %v, %v; want false, nil", delivered, err)
	}
}

// TestSkillDeliveryPaneWriteFailureIsReturnedForRetry: the conductor keeps its
// baseline on an error, so a pane that refused the write must surface one.
func TestSkillDeliveryPaneWriteFailureIsReturnedForRetry(t *testing.T) {
	home := skillTestHome(t)
	host, _ := os.Hostname()
	entry := supervisor.Entry{SupervisorID: host + ":t1", Host: host, TerminalID: "t1", MuxBackend: string(multiplexer.BackendHerdrCore)}
	if err := supervisor.UpsertRegistry(home, entry, time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := multiplexer.NewFake()
	fake.WriteErrors = map[string]error{"t1": errors.New("pane gone")}
	d := skillDelivery{Home: home, Client: func(supervisor.Entry) (multiplexer.Client, error) { return fake, nil }}

	delivered, err := d.Deliver(context.Background(), skillTestDigest)
	if err == nil || delivered {
		t.Fatalf("delivery = %v, %v; want an error and no delivery", delivered, err)
	}
}

// TestSkillClientForRoutesByBackendAndSession: an entry in the conductor's own
// backend and session (or naming none) reuses the bound operations client, an
// entry elsewhere gets a client built for it, and headless has no pane to type
// into.
func TestSkillClientForRoutesByBackendAndSession(t *testing.T) {
	bound := multiplexer.NewFake()
	built := multiplexer.NewFake()
	mux := seamMultiplexers{backend: multiplexer.BackendHerdrCore, bound: bound}
	var builtFor []string
	build := func(b multiplexer.Backend, session string) (multiplexer.Client, error) {
		builtFor = append(builtFor, string(b)+"/"+session)
		return built, nil
	}

	for _, tc := range []struct {
		name      string
		entry     supervisor.Entry
		want      multiplexer.Client
		wantBuilt string
		wantErr   bool
	}{
		{name: "empty backend is the bound one", entry: supervisor.Entry{}, want: bound},
		{name: "same backend, no session", entry: supervisor.Entry{MuxBackend: "herdr-core"}, want: bound},
		{name: "same backend, same session", entry: supervisor.Entry{MuxBackend: "herdr-core", Session: "s1"}, want: bound},
		{name: "same backend, other session", entry: supervisor.Entry{MuxBackend: "herdr-core", Session: "s2"}, want: built, wantBuilt: "herdr-core/s2"},
		{name: "other backend", entry: supervisor.Entry{MuxBackend: "tmux", Session: "s1"}, want: built, wantBuilt: "tmux/s1"},
		{name: "headless refused", entry: supervisor.Entry{MuxBackend: "headless"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builtFor = nil
			got, err := skillClientFor(tc.entry, mux, "s1", build)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if got != tc.want {
				t.Fatalf("client = %v, want %v", got, tc.want)
			}
			if gotBuilt := strings.Join(builtFor, ","); gotBuilt != tc.wantBuilt {
				t.Fatalf("built %q, want %q", gotBuilt, tc.wantBuilt)
			}
		})
	}
}
