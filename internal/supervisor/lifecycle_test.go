package supervisor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// lifecycleRig is Options over a herdr-core fake plus a plain multiplexer
// fake, so the same lifecycle runs on either kind of backend.
type lifecycleRig struct {
	Options
	hc  *herdrcore.FakeHC
	mux *multiplexer.Fake
}

func newRig(t *testing.T, backend string) *lifecycleRig {
	t.Helper()
	r := &lifecycleRig{hc: herdrcore.NewFakeHC(), mux: multiplexer.NewFake()}
	core := herdrcore.NewCLI(r.hc, nil, 2, nil)
	r.Options = Options{
		Home:      testHome(t),
		LocalHost: testHost,
		Now:       func() time.Time { return testNow },
		Supervisor: config.Supervisor{
			Command: config.StringList{"pi", "/skill:lotan-supervisor"}, Multiplexer: backend, PaneName: "lotan-supervisor",
		},
		Env: map[string]string{},
		Client: func(b multiplexer.Backend, _ string) (multiplexer.Client, error) {
			if b == multiplexer.BackendHerdrCore {
				return core, nil
			}
			return r.mux, nil
		},
	}
	return r
}

func (r *lifecycleRig) registryIDs(t *testing.T) []string {
	t.Helper()
	entries, err := LoadLiveLocal(r.Home, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return ids(entries)
}

func TestStartIsSingletonAndNewAllowsASecond(t *testing.T) {
	r := newRig(t, "herdr-core")
	ctx := context.Background()

	first, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Action != ActionStarted || first.SupervisorID != testHost || first.MuxBackend != "herdr-core" || first.TerminalID == "" {
		t.Fatalf("first start = %+v", first)
	}
	terms := r.hc.Terminals()
	if len(terms) != 1 || terms[0].Labels[herdrcore.LabelSupervisor] != testHost {
		t.Fatalf("terminals = %+v", terms)
	}
	wantArgv := []string{"env", "LOTAN_SUPERVISOR_ID=box", "LOTAN_SUPERVISOR_MANAGED=1", "pi", "/skill:lotan-supervisor"}
	if !slices.Equal(terms[0].Argv, wantArgv) || terms[0].Cwd != r.Home {
		t.Fatalf("launched %v in %q, want %v in %q", terms[0].Argv, terms[0].Cwd, wantArgv, r.Home)
	}
	if got := r.registryIDs(t); !slices.Equal(got, []string{testHost}) {
		t.Fatalf("registry = %v", got)
	}

	again, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if again.Action != ActionAlreadyRunning || again.TerminalID != first.TerminalID || len(r.hc.Terminals()) != 1 {
		t.Fatalf("second start = %+v with %d terminals", again, len(r.hc.Terminals()))
	}

	second, err := Start(ctx, r.Options, StartRequest{New: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Action != ActionStarted || second.SupervisorID != testHost+"-2" || len(r.hc.Terminals()) != 2 {
		t.Fatalf("--new start = %+v with %d terminals", second, len(r.hc.Terminals()))
	}
}

func TestStartPrunesAPaneClosedExternallyAndRelaunches(t *testing.T) {
	r := newRig(t, "herdr-core")
	ctx := context.Background()
	first, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	r.hc.Finish(first.TerminalID)

	got, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Action != ActionStarted || got.TerminalID == first.TerminalID || !slices.Equal(got.Pruned, []string{testHost}) {
		t.Fatalf("restart = %+v (first pane %s)", got, first.TerminalID)
	}
	entries, err := LoadLiveLocal(r.Home, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].TerminalID != got.TerminalID {
		t.Fatalf("registry = %+v, want only the replacement pane %s", entries, got.TerminalID)
	}
}

func TestStartFailsClosedOnHeadlessAndOnEmptyCommand(t *testing.T) {
	r := newRig(t, "headless")
	if _, err := Start(context.Background(), r.Options, StartRequest{}); !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "headless") {
		t.Fatalf("headless: err = %v", err)
	}

	r = newRig(t, "herdr-core")
	r.Supervisor.Command = nil
	if _, err := Start(context.Background(), r.Options, StartRequest{}); !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "[supervisor] command") {
		t.Fatalf("empty command: err = %v", err)
	}
	if len(r.hc.Terminals()) != 0 || len(r.registryIDs(t)) != 0 {
		t.Fatal("a refused start launched a pane or seeded the registry")
	}
}

func TestStartOnPlainMultiplexersLaunchesInANewTab(t *testing.T) {
	for name, grouped := range map[string]bool{"tmux": false, "herdr": true} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, name)
			r.mux.Shape.Grouped = grouped
			got, err := Start(context.Background(), r.Options, StartRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if len(r.mux.Spawns) != 1 || r.mux.Spawns[0].PaneID != got.TerminalID ||
				!slices.Contains(r.mux.Spawns[0].Argv, "LOTAN_SUPERVISOR_ID=box") {
				t.Fatalf("spawns = %+v, result %+v", r.mux.Spawns, got)
			}
			if again, err := Start(context.Background(), r.Options, StartRequest{}); err != nil || again.Action != ActionAlreadyRunning {
				t.Fatalf("second start = %+v, %v", again, err)
			}
		})
	}
}

func TestStopClosesThePaneAndClearsTheRegistryIdempotently(t *testing.T) {
	r := newRig(t, "herdr-core")
	ctx := context.Background()
	if res, err := Stop(ctx, r.Options, StopRequest{}); err != nil || res.Action != ActionAlreadyStopped {
		t.Fatalf("stop with nothing running = %+v, %v", res, err)
	}
	if _, err := Start(ctx, r.Options, StartRequest{}); err != nil {
		t.Fatal(err)
	}

	res, err := Stop(ctx, r.Options, StopRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ActionStopped || len(res.Stopped) != 1 || len(r.hc.Terminals()) != 0 || len(r.registryIDs(t)) != 0 {
		t.Fatalf("stop = %+v, terminals %d, registry %v", res, len(r.hc.Terminals()), r.registryIDs(t))
	}
	if res, err := Stop(ctx, r.Options, StopRequest{}); err != nil || res.Action != ActionAlreadyStopped {
		t.Fatalf("second stop = %+v, %v", res, err)
	}
}

func TestStopWithSeveralLiveNeedsAnIDOrAll(t *testing.T) {
	r := newRig(t, "herdr-core")
	ctx := context.Background()
	for _, req := range []StartRequest{{}, {New: true}} {
		if _, err := Start(ctx, r.Options, req); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Stop(ctx, r.Options, StopRequest{}); err == nil || !strings.Contains(err.Error(), "box, box-2") {
		t.Fatalf("ambiguous stop: err = %v", err)
	}
	if len(r.hc.Terminals()) != 2 {
		t.Fatal("an ambiguous stop closed a pane")
	}
	if res, err := Stop(ctx, r.Options, StopRequest{ID: "box-2"}); err != nil || len(res.Stopped) != 1 || len(r.hc.Terminals()) != 1 {
		t.Fatalf("stop --id = %+v, %v", res, err)
	}
	if res, err := Stop(ctx, r.Options, StopRequest{All: true}); err != nil || len(res.Stopped) != 1 || len(r.hc.Terminals()) != 0 {
		t.Fatalf("stop --all = %+v, %v", res, err)
	}
}

func TestStopClearsAnEntryWhoseTerminalIsAlreadyGone(t *testing.T) {
	r := newRig(t, "tmux")
	e := localEntry("box", testNow)
	e.MuxBackend, e.Session = "tmux", "work"
	if err := UpsertRegistry(r.Home, e, testNow); err != nil {
		t.Fatal(err)
	}
	res, err := Stop(context.Background(), r.Options, StopRequest{})
	if err != nil || res.Action != ActionStopped || len(r.mux.Closed) != 0 || len(r.registryIDs(t)) != 0 {
		t.Fatalf("stop = %+v, %v, closed %v, registry %v", res, err, r.mux.Closed, r.registryIDs(t))
	}
}

func TestStatusReportsPaneLivenessWithoutPruning(t *testing.T) {
	r := newRig(t, "herdr-core")
	ctx := context.Background()
	started, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := Status(ctx, r.Options)
	if err != nil || len(st.Supervisors) != 1 || !st.Supervisors[0].PaneAlive || st.Supervisors[0].TerminalID != started.TerminalID {
		t.Fatalf("status = %+v, %v", st, err)
	}

	r.hc.Finish(started.TerminalID)
	st, err = Status(ctx, r.Options)
	if err != nil || len(st.Supervisors) != 1 || st.Supervisors[0].PaneAlive {
		t.Fatalf("status after the pane finished = %+v, %v", st, err)
	}
	if len(r.registryIDs(t)) != 1 {
		t.Fatal("status pruned the registry")
	}
}

func TestAttachFocusesTheLivePane(t *testing.T) {
	r := newRig(t, "tmux")
	ctx := context.Background()
	if _, err := Attach(ctx, r.Options, AttachRequest{}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("attach with nothing running: err = %v", err)
	}
	started, err := Start(ctx, r.Options, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := Attach(ctx, r.Options, AttachRequest{})
	if err != nil || !got.Focused || got.TerminalID != started.TerminalID || !slices.Equal(r.mux.FocusCalls, []string{started.TerminalID}) {
		t.Fatalf("attach = %+v, %v, focus calls %v", got, err, r.mux.FocusCalls)
	}

	r.mux.RemovePane(started.TerminalID)
	if _, err := Attach(ctx, r.Options, AttachRequest{}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("attach to a closed pane: err = %v", err)
	}
}

// sessionClient is a tmux-like client that names the session its panes launch in.
type sessionClient struct {
	*multiplexer.Fake
	session string
}

func (c sessionClient) CurrentSession() (string, error) { return c.session, nil }

func TestStartRecordsTheLaunchSessionSoAProbeFromAnotherSessionStillSeesIt(t *testing.T) {
	r := newRig(t, "tmux")
	r.Client = func(_ multiplexer.Backend, session string) (multiplexer.Client, error) {
		if session == "A" {
			return r.mux, nil
		}
		return sessionClient{Fake: r.mux, session: "A"}, nil
	}
	ctx := context.Background()
	first, err := Start(ctx, r.Options, StartRequest{})
	if err != nil || first.Session != "A" {
		t.Fatalf("first start = %+v, %v; want session A recorded", first, err)
	}
	// From now on a client built without a session sees only another session's
	// panes, so the second start finds the first pane only through the session
	// recorded in its entry.
	other := multiplexer.NewFake()
	r.Client = func(_ multiplexer.Backend, session string) (multiplexer.Client, error) {
		if session == "A" {
			return r.mux, nil
		}
		return sessionClient{Fake: other, session: "B"}, nil
	}
	again, err := Start(ctx, r.Options, StartRequest{})
	if err != nil || again.Action != ActionAlreadyRunning || len(r.mux.Spawns) != 1 || len(other.Spawns) != 0 {
		t.Fatalf("second start = %+v, %v with %d spawns", again, err, len(r.mux.Spawns))
	}

	// An entry with no recorded session, probed through a client that cannot see
	// its pane, is unverified: neither pruned nor reused, and its id is kept.
	legacy := localEntry("legacy", testNow)
	legacy.MuxBackend = "tmux"
	if err := UpsertRegistry(r.Home, legacy, testNow); err != nil {
		t.Fatal(err)
	}
	got, err := Start(ctx, r.Options, StartRequest{ID: "other", New: true})
	if err != nil || len(got.Pruned) != 0 || !slices.Contains(r.registryIDs(t), "legacy") {
		t.Fatalf("start with an unverified entry = %+v, %v, registry %v", got, err, r.registryIDs(t))
	}
	if _, err := Start(ctx, r.Options, StartRequest{ID: "legacy", New: true}); err == nil {
		t.Fatal("a new start took over the id of an unverified entry")
	}
}
