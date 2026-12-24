package hubcmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasesoak"
)

// The signal readers of the release soak (supervisor-release-control design
// §8) over the hub's own process, log handler, client registry and store.
// Every reader answers an error rather than a guess when it cannot read, so
// the soak treats the signal as missing data and never as a pass.

// healthProbeTimeout bounds one probe of the hub's own /healthz.
const healthProbeTimeout = 5 * time.Second

// soakRegistry is the part of *hubserver.Registry the readers use.
type soakRegistry interface {
	List() *hubpb.ClientList
	Supervisors() *hubpb.SupervisorList
	State(clientID string) (*hubpb.RepoState, error)
}

// soakStore is the part of the hub store the readers use.
type soakStore interface {
	ExpiredLeases(ctx context.Context, now time.Time) ([]hubstore.Lease, error)
	ListLeases(ctx context.Context, f hubstore.LeaseFilter) ([]hubstore.Lease, error)
	ListDefects(ctx context.Context, f hubstore.DefectFilter) ([]hubstore.Defect, error)
}

// hubProcess is this lotan-server process: the version it runs, who it is
// (a boot id changes with every start) and how to probe its own /healthz.
type hubProcess struct {
	version   string
	bootID    string
	startedAt time.Time
	// healthURL is the hub's own /healthz; read when it is probed, since the
	// listener is bound after the process starts.
	healthURL func() string
	client    *http.Client
}

var (
	_ releasesoak.HealthReader     = (*hubProcess)(nil)
	_ releasesoak.RestartReader    = (*hubProcess)(nil)
	_ hubsupervisor.ReleaseRuntime = (*hubProcess)(nil)
)

// CheckHealth implements releasesoak.HealthReader: one GET of /healthz.
func (p *hubProcess) CheckHealth(ctx context.Context) (releasesoak.HealthReading, error) {
	url := ""
	if p.healthURL != nil {
		url = p.healthURL()
	}
	if url == "" {
		return releasesoak.HealthReading{}, errors.New("the hub is not listening yet")
	}
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return releasesoak.HealthReading{}, err
	}
	client := p.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		// A failed probe is a reading: the service is not healthy.
		return releasesoak.HealthReading{Healthy: false, Detail: err.Error()}, nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return releasesoak.HealthReading{Healthy: false, Detail: fmt.Sprintf("/healthz answered %d", resp.StatusCode)}, nil
	}
	return releasesoak.HealthReading{Healthy: true}, nil
}

// ReadProcess implements releasesoak.RestartReader.
func (p *hubProcess) ReadProcess(context.Context) (releasesoak.ProcessReading, error) {
	return releasesoak.ProcessReading{BootID: p.bootID, StartedAt: p.startedAt}, nil
}

// ReadRuntime implements hubsupervisor.ReleaseRuntime: the version this
// process runs and whether its /healthz answers, read from inside the
// process so a rollout of the hub itself needs no cluster access.
func (p *hubProcess) ReadRuntime(ctx context.Context) (hubsupervisor.ReleaseRuntimeReading, error) {
	h, err := p.CheckHealth(ctx)
	if err != nil {
		return hubsupervisor.ReleaseRuntimeReading{}, err
	}
	return hubsupervisor.ReleaseRuntimeReading{
		Version: strings.TrimPrefix(strings.TrimSpace(p.version), "v"), Healthy: h.Healthy, BootID: p.bootID, StartedAt: p.startedAt,
	}, nil
}

// probeHost is the host to probe the listener at: the address it is bound to,
// or loopback when it listens on every interface (a wildcard address is not
// something to dial) or reports none.
func probeHost(tcp *net.TCPAddr) string {
	switch {
	case len(tcp.IP) == 0:
		return "127.0.0.1"
	case tcp.IP.IsUnspecified():
		if tcp.IP.To4() == nil {
			return "::1"
		}
		return "127.0.0.1"
	}
	return tcp.IP.String()
}

// newHubProcess identifies this process: a fresh boot id, its start time on
// the release control clock now, and the address of its own listener for the
// /healthz probe.
func newHubProcess(version string, addr net.Addr, now func() time.Time) (*hubProcess, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("drawing a boot id: %w", err)
	}
	url := ""
	if tcp, ok := addr.(*net.TCPAddr); ok {
		url = "http://" + net.JoinHostPort(probeHost(tcp), strconv.Itoa(tcp.Port)) + "/healthz"
	}
	return &hubProcess{
		version: version, bootID: hex.EncodeToString(b[:]), startedAt: now().UTC(),
		healthURL: func() string { return url }, client: &http.Client{Timeout: healthProbeTimeout},
	}, nil
}

// soakReaders builds the soak signal readers of the repositories with release
// control.
type soakReaders struct {
	process  *hubProcess
	logs     *LogCounter
	registry soakRegistry
	store    soakStore
	// now is real time in lotan-server, never the WithClock seam: the drain
	// and stuck-work readers compare it with lease timestamps the dispatcher
	// and hubserver write on real time.
	now func() time.Time

	mu     sync.Mutex
	drains map[string]*drainReader
}

// sources are the signal readers of repo's soak. The probe signal has no
// reader: a configured URL or workflow probe is companion work of the other
// repositories.
func (s *soakReaders) sources(repo hubstore.Repo) releasesoak.Sources {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drains == nil {
		s.drains = map[string]*drainReader{}
	}
	d := s.drains[repo.HubRepoID]
	if d == nil {
		d = &drainReader{registry: s.registry, store: s.store, now: s.clock, last: s.clock(), closed: map[string]int{}}
		s.drains[repo.HubRepoID] = d
	}
	return releasesoak.Sources{
		Health:    s.process,
		Restarts:  s.process,
		LogRate:   s.logs,
		Clients:   clientReader{registry: s.registry},
		Drains:    d,
		StuckWork: stuckWorkReader{registry: s.registry, store: s.store, now: s.clock},
		Alerts:    alertReader{store: s.store, hubRepoID: repo.HubRepoID},
	}
}

func (s *soakReaders) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// clientReader lists the live workers and supervisors. The hub restarts its
// clients only for a fleet update, which starts after the soak, so none is a
// planned restart.
type clientReader struct{ registry soakRegistry }

func (c clientReader) ReadClients(context.Context) (releasesoak.ClientsReading, error) {
	var out releasesoak.ClientsReading
	for _, cl := range c.registry.List().GetClients() {
		if cl.GetStatus() == hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			out.Live = append(out.Live, "worker:"+cl.GetClientId())
		}
	}
	for _, sv := range c.registry.Supervisors().GetSupervisors() {
		if sv.GetStatus() == hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE {
			out.Live = append(out.Live, "supervisor:"+sv.GetSupervisorId())
		}
	}
	slices.Sort(out.Live)
	return out, nil
}

// liveStates are the board states of the live clients, by hub repository id
// ("" for a client the hub did not dispatch).
func liveStates(reg soakRegistry) (map[string][]*hubpb.RepoState, error) {
	out := map[string][]*hubpb.RepoState{}
	for _, cl := range reg.List().GetClients() {
		if cl.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_LIVE {
			continue
		}
		st, err := reg.State(cl.GetClientId())
		if errors.Is(err, hubserver.ErrNoState) || errors.Is(err, hubserver.ErrClientNotFound) {
			continue // a client with no state yet has nothing to count
		}
		if err != nil {
			return nil, fmt.Errorf("reading the state of client %s: %w", cl.GetClientId(), err)
		}
		out[cl.GetHubRepoId()] = append(out[cl.GetHubRepoId()], st)
	}
	return out, nil
}

// drainReader reads each repository's workable beads and what moved since its
// previous read: drains' closed beads from the clients' boards and the leases
// that completed in the store.
type drainReader struct {
	registry soakRegistry
	store    soakStore
	now      func() time.Time

	mu     sync.Mutex
	last   time.Time
	closed map[string]int
}

func (d *drainReader) ReadDrains(ctx context.Context) ([]releasesoak.RepoDrainReading, error) {
	states, err := liveStates(d.registry)
	if err != nil {
		return nil, err
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []releasesoak.RepoDrainReading
	nextClosed := maps.Clone(d.closed)
	for repo, sts := range states {
		if repo == "" {
			continue
		}
		// Every live client of the repository reports the same drains, so a
		// drain counts once however many workers show it: the highest value
		// any of them reports, not their sum.
		workableBy, closedBy := map[string]int{}, map[string]int{}
		for _, st := range sts {
			for _, dv := range st.GetBoard().GetDrains() {
				workableBy[dv.GetId()] = max(workableBy[dv.GetId()], int(dv.GetWorkable()))
				closedBy[dv.GetId()] = max(closedBy[dv.GetId()], int(dv.GetClosed()))
			}
		}
		workable, closed := 0, 0
		for _, n := range workableBy {
			workable += n
		}
		for _, n := range closedBy {
			closed += n
		}
		leases, err := d.store.ListLeases(ctx, hubstore.LeaseFilter{HubRepoID: repo, States: []hubstore.LeaseState{hubstore.LeaseReleased}})
		if err != nil {
			return nil, fmt.Errorf("listing leases of %s: %w", repo, err)
		}
		// A released lease is not a completed one: a failed, parked or
		// refused run, or an acknowledgement that timed out, ends released
		// too. Only the worker's completed outcome is progress.
		completed := 0
		for _, l := range leases {
			if l.ReportOutcome == hubdispatch.OutcomeCompleted && l.UpdatedAt.After(d.last) {
				completed++
			}
		}
		r := releasesoak.RepoDrainReading{Repo: repo, WorkableBeads: workable, LeasesCompleted: completed}
		if prev, seen := d.closed[repo]; seen && closed > prev {
			r.BeadsClosed = closed - prev
		}
		nextClosed[repo] = closed
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b releasesoak.RepoDrainReading) int { return strings.Compare(a.Repo, b.Repo) })
	// A failed read leaves the previous baseline whole, so the next read
	// still counts what moved since it.
	d.closed = nextClosed
	d.last = now
	return out, nil
}

// stuckWorkReader counts stalled and exhausted runs on the clients' boards and
// the leases past their expiry, acceptance runs apart.
type stuckWorkReader struct {
	registry soakRegistry
	store    soakStore
	now      func() time.Time
}

func (s stuckWorkReader) ReadStuckWork(ctx context.Context) (releasesoak.StuckWorkReading, error) {
	var out releasesoak.StuckWorkReading
	states, err := liveStates(s.registry)
	if err != nil {
		return out, err
	}
	for _, sts := range states {
		for _, st := range sts {
			seen := map[string]bool{}
			fleet := st.GetBoard().GetFleet()
			for _, run := range slices.Concat(fleet.GetInProgress(), fleet.GetAttention()) {
				if seen[run.GetRun()] {
					continue
				}
				seen[run.GetRun()] = true
				switch run.GetStage() {
				case "stalled":
					out.Stalled++
				case "exhausted":
					out.Exhausted++
				}
			}
		}
	}
	expired, err := s.store.ExpiredLeases(ctx, s.now())
	if err != nil {
		return out, fmt.Errorf("listing expired leases: %w", err)
	}
	for _, l := range expired {
		if l.Workflow == events.WorkflowAcceptance {
			out.OverdueAcceptance++
		} else {
			out.Overdue++
		}
	}
	return out, nil
}

// alertReader lists the repository's defects that are still active.
type alertReader struct {
	store     soakStore
	hubRepoID string
}

// maxSoakDefects bounds the defects one sample reads.
const maxSoakDefects = 500

func (a alertReader) ReadAlerts(ctx context.Context) ([]releasesoak.AlertReading, error) {
	defs, err := a.store.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: a.hubRepoID, Limit: maxSoakDefects})
	if err != nil {
		return nil, fmt.Errorf("listing defects of %s: %w", a.hubRepoID, err)
	}
	var out []releasesoak.AlertReading
	for _, d := range defs {
		switch d.Status {
		case "resolved", "fixed", "unreproducible", "suppressed":
			continue
		}
		out = append(out, releasesoak.AlertReading{ID: d.DefectID, Title: d.Title, Service: d.Service})
	}
	return out, nil
}
