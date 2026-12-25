package hubcmd

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/netutil"
	"github.com/tehomio/lotan/internal/releasesoak"
)

// The signal readers of the release soak (supervisor-release-control design
// §8) over the hub's own process, log handler, client registry and store.
// Every reader answers an error rather than a guess when it cannot read, so
// the soak treats the signal as missing data and never as a pass.

// healthProbeTimeout bounds one probe of the hub's own /healthz.
const healthProbeTimeout = 5 * time.Second

// soakProbeTimeout bounds one configured URL or workflow soak probe.
const soakProbeTimeout = 10 * time.Second

// soakWorkflowForge is the part of *hubforge.Client that workflow soak probes use.
type soakWorkflowForge interface {
	ListWorkflowFileRuns(ctx context.Context, repo hubstore.Repo, workflow string, q hubforge.WorkflowRunQuery) ([]github.WorkflowRun, error)
}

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
	process    *hubProcess
	logs       *LogCounter
	registry   soakRegistry
	store      soakStore
	forge      soakWorkflowForge
	httpClient *http.Client
	// now is real time in lotan-server, never the WithClock seam: the drain
	// and stuck-work readers compare it with lease timestamps the dispatcher
	// and hubserver write on real time.
	now func() time.Time

	mu     sync.Mutex
	drains map[string]*drainReader
}

// sources are the signal readers of repo's soak. Probes is wired whenever the
// repository configures probes or requires them; a repository that requires
// probes with none configured gets a reader that reports missing data so it
// can never silently pass.
func (s *soakReaders) sources(repo hubstore.Repo, pol hubsupervisor.ReleaseControlRepoPolicy) releasesoak.Sources {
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
	src := releasesoak.Sources{
		Health:    s.process,
		Restarts:  s.process,
		LogRate:   s.logs,
		Clients:   clientReader{registry: s.registry},
		Drains:    d,
		StuckWork: stuckWorkReader{registry: s.registry, store: s.store, now: s.clock},
		Alerts:    alertReader{store: s.store, hubRepoID: repo.HubRepoID},
	}
	if len(pol.Probes) > 0 || (pol.RequireProbes != nil && *pol.RequireProbes) {
		if s.httpClient == nil {
			s.httpClient = netutil.NewHTTPClient(soakProbeTimeout, true)
		}
		src.Probes = &probeReader{
			repo:   repo,
			probes: maps.Clone(pol.Probes),
			forge:  s.forge,
			client: s.httpClient,
		}
	}
	return src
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

// probeReader runs the configured URL and workflow probes of a repository
// ([repos."<id>".release_control.probes]). Unreadable probes (missing config,
// forge error, no workflow runs, or a workflow run still in progress) return
// an error so the soak treats them as missing data and never passes.
type probeReader struct {
	repo   hubstore.Repo
	probes map[string]hubsupervisor.ReleaseProbe
	forge  soakWorkflowForge
	client *http.Client
}

var _ releasesoak.ProbeReader = (*probeReader)(nil)

func (p *probeReader) RunProbes(ctx context.Context) ([]releasesoak.ProbeReading, error) {
	if len(p.probes) == 0 {
		return nil, errors.New("probes are required for this repository but none are configured")
	}
	names := slices.Sorted(maps.Keys(p.probes))
	out := make([]releasesoak.ProbeReading, 0, len(names))
	var errs []error
	for _, name := range names {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		cfg := p.probes[name]
		switch {
		case cfg.URL != "":
			reading, err := p.runURLProbe(ctx, name, cfg.URL)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			out = append(out, reading)
		case cfg.Workflow != "":
			reading, err := p.runWorkflowProbe(ctx, name, cfg)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			out = append(out, reading)
		default:
			errs = append(errs, fmt.Errorf("probe %s has neither url nor workflow configured", name))
		}
	}
	return out, errors.Join(errs...)
}

func (p *probeReader) runURLProbe(ctx context.Context, name, rawURL string) (releasesoak.ProbeReading, error) {
	probeCtx, cancel := context.WithTimeout(ctx, soakProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return releasesoak.ProbeReading{}, fmt.Errorf("probe %s: invalid request URL", name)
	}
	client := p.client
	if client == nil {
		client = netutil.NewHTTPClient(soakProbeTimeout, true)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return releasesoak.ProbeReading{}, ctx.Err()
		}
		return releasesoak.ProbeReading{Name: name, OK: false, Detail: urlProbeErrorDetail(err)}, nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return releasesoak.ProbeReading{Name: name, OK: false, Detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}, nil
	}
	return releasesoak.ProbeReading{Name: name, OK: true, Detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}, nil
}

// urlProbeErrorDetail strips *url.Error wrappers so probe errors never include
// the configured URL (or any query string or userinfo it might carry).
func urlProbeErrorDetail(err error) string {
	for {
		var ue *url.Error
		if !errors.As(err, &ue) || ue.Err == nil {
			break
		}
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	return err.Error()
}

func (p *probeReader) runWorkflowProbe(ctx context.Context, name string, cfg hubsupervisor.ReleaseProbe) (releasesoak.ProbeReading, error) {
	if p.forge == nil {
		return releasesoak.ProbeReading{}, fmt.Errorf("probe %s: no server forge is configured", name)
	}
	branch := cmp.Or(strings.TrimSpace(cfg.Ref), "main")
	targetRepo := p.repo
	if cfg.Repo != "" && !strings.EqualFold(cfg.Repo, p.repo.HubRepoID) && !strings.EqualFold(cfg.Repo, p.repo.RepoName) {
		targetRepo = hubstore.Repo{
			HubRepoID:     cfg.Repo,
			RepoName:      cfg.Repo,
			GitRemoteURL:  "https://github.com/" + cfg.Repo + ".git",
			DefaultBranch: branch,
		}
	}
	query := hubforge.WorkflowRunQuery{Branch: branch}
	minCreatedAt, hasMin := releasesoak.ProbeMinCreatedAt(ctx)
	if hasMin {
		query.Since = minCreatedAt
	}
	probeCtx, cancel := context.WithTimeout(ctx, soakProbeTimeout)
	defer cancel()
	runs, err := p.forge.ListWorkflowFileRuns(probeCtx, targetRepo, cfg.Workflow, query)
	if err != nil {
		return releasesoak.ProbeReading{}, fmt.Errorf("probe %s (%s): %w", name, cfg.Workflow, err)
	}
	if hasMin {
		cutoff := minCreatedAt.UTC().Truncate(time.Second)
		filtered := runs[:0]
		for _, r := range runs {
			if !r.CreatedAt.IsZero() && !r.CreatedAt.Before(cutoff) {
				filtered = append(filtered, r)
			}
		}
		runs = filtered
	}
	if len(runs) == 0 {
		if hasMin {
			return releasesoak.ProbeReading{}, fmt.Errorf("probe %s: no workflow runs found for %s on %s created since %s", name, cfg.Workflow, branch, minCreatedAt.UTC().Format(time.RFC3339))
		}
		return releasesoak.ProbeReading{}, fmt.Errorf("probe %s: no workflow runs found for %s on %s", name, cfg.Workflow, branch)
	}
	latest := runs[0]
	if !strings.EqualFold(strings.TrimSpace(latest.Status), "completed") {
		return releasesoak.ProbeReading{}, fmt.Errorf("probe %s: workflow %s run %d is %s", name, cfg.Workflow, latest.DatabaseID, cmp.Or(strings.TrimSpace(latest.Status), "pending"))
	}
	if strings.EqualFold(strings.TrimSpace(latest.Conclusion), "success") {
		return releasesoak.ProbeReading{
			Name:   name,
			OK:     true,
			Detail: fmt.Sprintf("workflow %s run %d succeeded", cfg.Workflow, latest.DatabaseID),
		}, nil
	}
	return releasesoak.ProbeReading{
		Name:   name,
		OK:     false,
		Detail: fmt.Sprintf("workflow %s run %d concluded %s", cfg.Workflow, latest.DatabaseID, cmp.Or(strings.TrimSpace(latest.Conclusion), "unknown")),
	}, nil
}
