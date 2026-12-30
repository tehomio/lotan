package hubserver

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
)

// Registry errors. The HTTP layer maps each to a status (see errorFor).
var (
	ErrClientNotFound     = errors.New("client not found")
	ErrUnknownSession     = errors.New("unknown session")
	ErrSupersededSession  = errors.New("session superseded by a newer registration")
	ErrClientLive         = errors.New("client is live")
	ErrNoState            = errors.New("client has pushed no state yet")
	ErrSupervisorNotFound = errors.New("supervisor not found")
	// ErrSupervisorNoState: the managed supervisor has pushed no runtime
	// state yet.
	ErrSupervisorNoState = errors.New("supervisor has pushed no runtime state yet")
)

// ChangeKind classifies a registry change.
type ChangeKind string

// The change kinds a subscriber receives.
const (
	// ChangeClients: the client set or a client's liveness changed.
	ChangeClients ChangeKind = "clients"
	// ChangeState: ClientID pushed a new state.
	ChangeState ChangeKind = "state"
	// ChangeTerminals: ClientID's terminal set changed.
	ChangeTerminals ChangeKind = "terminals"
	// ChangeSupervisors: the supervisor set or a supervisor's liveness changed.
	ChangeSupervisors ChangeKind = "supervisors"
	// ChangeDrains: HubRepoID's shared drains changed.
	ChangeDrains ChangeKind = "drains"
	// ChangeLeases: HubRepoID's bead leases changed.
	ChangeLeases ChangeKind = "leases"
	// ChangeReleaseTrain: HubRepoID's release-train mode or holds changed.
	ChangeReleaseTrain ChangeKind = "release-train"
	// ChangeApprovals: a server-held approval card of HubRepoID was created
	// or decided.
	ChangeApprovals ChangeKind = "approvals"
	// ChangeDevOps: HubRepoID's DevOps telemetry (runs, tests or regressions)
	// changed.
	ChangeDevOps ChangeKind = "devops"
	// ChangeDefects: a defect, deploy soak or retro of HubRepoID changed (SSE
	// event "defects").
	ChangeDefects ChangeKind = "defects"
	// ChangeReleasePRs: a tracked Release Please PR of HubRepoID changed
	// state.
	ChangeReleasePRs ChangeKind = "release-prs"
	// ChangeDeployAuth: HubRepoID's blanket deploy authorization (or the
	// deploy_hold it is evaluated against) changed (SSE event "deploy-auth").
	ChangeDeployAuth ChangeKind = "deploy-auth"
	// ChangeReleasePipeline: a release plan, RC qualification or ringed
	// promotion of HubRepoID changed (SSE event "release-pipeline").
	ChangeReleasePipeline ChangeKind = "release-pipeline"
	// ChangeSecurity: HubRepoID's security findings, rotations or audits changed.
	ChangeSecurity ChangeKind = "security"
	// ChangeReleaseRuns: a release run or one of its steps of HubRepoID
	// changed (SSE event "release-runs").
	ChangeReleaseRuns ChangeKind = "release-runs"
	// ChangeIncidents: an incident, its timeline, a patrol check run or a
	// remediation action of HubRepoID changed (SSE event "incidents").
	ChangeIncidents ChangeKind = "incidents"
	// ChangeResync: the subscriber fell behind and lost changes; it should
	// re-read everything.
	ChangeResync ChangeKind = "resync"
)

// Change is one registry change event.
type Change struct {
	Kind     ChangeKind
	ClientID string
	// HubRepoID is the repository of a ChangeDrains, ChangeLeases,
	// ChangeReleaseTrain, ChangeApprovals, ChangeDefects, ChangeReleasePRs,
	// ChangeReleasePipeline, ChangeReleaseRuns, ChangeDevOps, ChangeSecurity or
	// ChangeDeployAuth.
	HubRepoID string
}

// PublishHubChange publishes a repository-scoped change (ChangeDrains,
// ChangeLeases, ChangeReleaseTrain, ChangeApprovals, ChangeDefects,
// ChangeReleasePRs, ChangeReleasePipeline, ChangeReleaseRuns, ChangeDevOps,
// ChangeSecurity or ChangeDeployAuth) for hubRepoID.
func (r *Registry) PublishHubChange(kind ChangeKind, hubRepoID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publishLocked(Change{Kind: kind, HubRepoID: hubRepoID})
}

// Client dispatch modes (RegisterRequest.mode).
const (
	modeStandalone = "standalone"
	modeWorker     = "worker"
	// modeWatcherRunner is a beadless watcher runner: it runs WatchJobs only
	// and is never enrolled in bead dispatch.
	modeWatcherRunner = "watcher-runner"
)

// subscriberBuffer is the per-subscriber change buffer.
const subscriberBuffer = 64

// ClientID derives a client's stable id from its identity inputs: the
// lowercase hex of the first 8 bytes of sha256 over the four values joined by
// NUL. Re-registering the same loop keeps its id.
func ClientID(machineID, host, repoKey, stateDir string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{machineID, host, repoKey, stateDir}, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms.
	return hex.EncodeToString(b)
}

type client struct {
	id           string
	repoKey      string
	repoRoot     string
	repoName     string
	host         string
	version      string
	registeredAt time.Time
	lastSeen     time.Time
	session      string
	// done is closed when session is superseded or the client is forgotten.
	done  chan struct{}
	state *hubpb.RepoState
	// live is the liveness last published, so Sweep reports each crossing once.
	live bool

	// mode is the dispatch mode the client registered with ("standalone"
	// when empty); the remaining fields describe a hub-dispatched worker.
	mode         string
	hubRepoID    string
	capabilities *hubpb.WorkerCapabilities
	freeSlots    int32
	activeLeases int32
	// watchCaps is what the client can run as a watcher runner (or a
	// watch-capable worker); nil when it advertised none.
	watchCaps *hubpb.WatchRunnerCapabilities
}

type supervisor struct {
	id               string
	host             string
	statusText       string
	terminalClientID string
	terminalMachine  string
	terminalID       string
	managedRepos     []string
	registeredAt     time.Time
	lastSeen         time.Time
	// live is the liveness last published, so Sweep reports each crossing once.
	live bool
	// managed is true while a managed runtime holds a SupervisorConnect
	// stream for this supervisor.
	managed bool
	// runtime is the latest state the managed runtime pushed; nil before the
	// first push. It outlives the stream so a reconnect starts from it.
	runtime *hubpb.SupervisorRuntimeState
	// credentialRole is the authenticated Principal.Role of the supervisor's
	// SupervisorConnect stream (e.g. "supervisor" or "admin").
	credentialRole string
	// credentialRepos is the credential scope: the union of the Repos of
	// every authenticated principal that connected or heartbeated as this
	// supervisor. Empty or holding "*" is a wildcard that only an all-repo
	// principal covers. An all-repo heartbeat never widens a non-empty scope
	// (see HeartbeatSupervisorAs). It resets only when the record is
	// forgotten.
	credentialRepos []string
	// checks is the hub's check state of each open escalation, by id: when a
	// needs-you candidate was first seen (or last worsened) and when the hub
	// last confirmed its cause still holds. Pruned on every runtime push.
	checks map[string]*escalationCheck
}

// escalationCheck is the hub's check state of one open escalation.
type escalationCheck struct {
	// since is when the escalation became a needs-you candidate: first seen,
	// or seen with a new what_changed (a worsening). Zero when it is not one.
	since time.Time
	// whatChanged is the what_changed last seen, so a new worsening re-arms
	// the check.
	whatChanged string
	// checkedAt is when the hub last confirmed the cause still holds.
	checkedAt time.Time
	// published is the needs-you state the hub last published for it, so a
	// flip nobody pushed (the check grace running out) is still published.
	published bool
}

// unionScopeLocked adds each of repos not already in sv's credential scope
// (case-insensitively) and reports whether anything was added.
func unionScopeLocked(sv *supervisor, repos []string) (widened bool) {
	for _, r := range repos {
		if r == "" || slices.ContainsFunc(sv.credentialRepos, func(have string) bool { return strings.EqualFold(have, r) }) {
			continue
		}
		sv.credentialRepos = append(sv.credentialRepos, r)
		widened = true
	}
	return widened
}

// Registry is the hub's in-memory client and supervisor registry. All methods
// are safe for concurrent use.
type Registry struct {
	staleAfter            time.Duration
	forgetAfter           time.Duration
	supervisorStaleAfter  time.Duration
	supervisorForgetAfter time.Duration
	now                   func() time.Time

	mu          sync.Mutex
	clients     map[string]*client
	supervisors map[string]*supervisor
	subs        map[chan Change]struct{}
	supSubs     map[string]map[chan SupervisorUpdate]struct{} // by supervisor id
	// onNewSev1, when set, is called (on its own goroutine) for every new or
	// worsened needs-you candidate a runtime push brings, so its cause is
	// checked before it is shown (SetOnNewSev1).
	onNewSev1 func(supervisorID string, e *hubpb.SupervisorEscalation)
}

// NewRegistry returns an empty registry. A client silent for longer than
// staleAfter is stale; a client silent for longer than forgetAfter is dropped
// by Sweep (forgetAfter <= 0 keeps stale clients until Forget). now defaults to
// time.Now.
func NewRegistry(staleAfter, forgetAfter time.Duration, now func() time.Time) *Registry {
	if now == nil {
		now = time.Now
	}
	return &Registry{
		staleAfter:            staleAfter,
		forgetAfter:           forgetAfter,
		supervisorStaleAfter:  DefaultSupervisorStaleAfter,
		supervisorForgetAfter: DefaultSupervisorForgetAfter,
		now:                   now,
		clients:               map[string]*client{},
		supervisors:           map[string]*supervisor{},
		subs:                  map[chan Change]struct{}{},
		supSubs:               map[string]map[chan SupervisorUpdate]struct{}{},
	}
}

// SetSupervisorTimeouts overrides the supervisor stale and forget thresholds.
// Non-positive values keep the existing setting.
func (r *Registry) SetSupervisorTimeouts(staleAfter, forgetAfter time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if staleAfter > 0 {
		r.supervisorStaleAfter = staleAfter
	}
	if forgetAfter > 0 {
		r.supervisorForgetAfter = forgetAfter
	}
}

func (r *Registry) isLive(c *client, now time.Time) bool {
	return now.Sub(c.lastSeen) <= r.staleAfter
}

func (r *Registry) isSupervisorLive(sv *supervisor, now time.Time) bool {
	return now.Sub(sv.lastSeen) <= r.supervisorStaleAfter
}

// Register creates the client or starts a new session for it, superseding the
// previous session (its done channel closes). The client is live afterwards.
func (r *Registry) Register(req *hubpb.RegisterRequest) (clientID, sessionID string) {
	return r.RegisterDispatched(req, "")
}

// RegisterDispatched is Register for a client the hub dispatches beads to:
// hubRepoID is the canonical repository the hub resolved for it (empty for a
// standalone client). Free slots and held leases reset until the client
// reports capacity again.
func (r *Registry) RegisterDispatched(req *hubpb.RegisterRequest, hubRepoID string) (clientID, sessionID string) {
	clientID, sessionID, _ = r.RegisterDispatchedAs(req, hubRepoID, nil)
	return clientID, sessionID
}

// RegisterDispatchedAs is RegisterDispatched for a caller limited by admit:
// when the derived client already exists and admit (when set) refuses its
// registered repository name, nothing changes (the existing session is not
// superseded) and ok is false; clientID is still returned. admit runs under
// the registry lock: it must be pure.
func (r *Registry) RegisterDispatchedAs(req *hubpb.RegisterRequest, hubRepoID string, admit func(repoName string) bool) (clientID, sessionID string, ok bool) {
	clientID = ClientID(req.GetMachineId(), req.GetHost(), req.GetRepoKey(), req.GetStateDir())
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c != nil && admit != nil && !admit(c.repoName) {
		return clientID, "", false
	}
	sessionID = randomHex(16)
	now := r.now()
	if c == nil {
		c = &client{id: clientID, registeredAt: now}
		r.clients[clientID] = c
	} else {
		close(c.done)
	}
	c.repoKey, c.repoRoot, c.repoName, c.host, c.version = req.GetRepoKey(), req.GetRepoRoot(), req.GetRepoName(), req.GetHost(), req.GetClientVersion()
	c.mode, c.hubRepoID, c.capabilities = cmp.Or(req.GetMode(), modeStandalone), hubRepoID, proto.CloneOf(req.GetCapabilities())
	c.watchCaps = proto.CloneOf(req.GetWatchCapabilities())
	c.freeSlots, c.activeLeases = 0, 0
	c.session = sessionID
	c.done = make(chan struct{})
	c.lastSeen = now
	c.live = true
	r.publishLocked(Change{Kind: ChangeClients, ClientID: clientID})
	return clientID, sessionID, true
}

// lookupLocked resolves the current session of clientID.
func (r *Registry) lookupLocked(clientID, sessionID string) (*client, error) {
	c := r.clients[clientID]
	switch {
	case c == nil || sessionID == "":
		return nil, ErrUnknownSession
	case c.session != sessionID:
		return nil, ErrSupersededSession
	}
	return c, nil
}

// Session validates that sessionID is clientID's current session and returns
// the channel closed when it is superseded or the client is forgotten.
func (r *Registry) Session(clientID, sessionID string) (<-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.lookupLocked(clientID, sessionID)
	if err != nil {
		return nil, err
	}
	return c.done, nil
}

// RepoName returns the owner/repo name a client registered with (empty when
// it did not report one).
func (r *Registry) RepoName(clientID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c == nil {
		return "", ErrUnknownSession
	}
	return c.repoName, nil
}

// Dispatched returns the hub repository, host name and capabilities of a
// client the hub dispatches to; hubRepoID is empty for a standalone client.
// host is the name the client registered with, which hubdispatch matches
// against a bead's host:<hostname> labels.
func (r *Registry) Dispatched(clientID string) (hubRepoID, host string, caps *hubpb.WorkerCapabilities, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c == nil {
		return "", "", nil, ErrUnknownSession
	}
	return c.hubRepoID, c.host, proto.CloneOf(c.capabilities), nil
}

// Watched returns the mode, owner/repo name, host and watch capabilities a
// client registered with (caps is nil when it advertised none), refreshed by
// SetWatchCapacity.
func (r *Registry) Watched(clientID string) (mode, repoName, host string, caps *hubpb.WatchRunnerCapabilities, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c == nil {
		return "", "", "", nil, ErrUnknownSession
	}
	return c.mode, c.repoName, c.host, proto.CloneOf(c.watchCaps), nil
}

// SetWatchCapacity records the watch capabilities a watcher runner reports
// with its capacity on its current session, publishing ChangeClients when
// they changed. A report without capabilities keeps the registered ones.
func (r *Registry) SetWatchCapacity(clientID, sessionID string, capacity *hubpb.WatchRunnerCapacity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.lookupLocked(clientID, sessionID)
	if err != nil {
		return err
	}
	if caps := capacity.GetCapabilities(); caps != nil && !proto.Equal(caps, c.watchCaps) {
		c.watchCaps = proto.CloneOf(caps)
		r.publishLocked(Change{Kind: ChangeClients, ClientID: clientID})
	}
	return nil
}

// ClientVersion returns the client version a client registered with.
func (r *Registry) ClientVersion(clientID string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c == nil {
		return "", ErrUnknownSession
	}
	return c.version, nil
}

// SetCapacity records a worker's reported free slots, held lease count and
// (when sent) changed capabilities on its current session, and publishes
// ChangeClients when any of them changed.
func (r *Registry) SetCapacity(clientID, sessionID string, capacity *hubpb.WorkerCapacity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.lookupLocked(clientID, sessionID)
	if err != nil {
		return err
	}
	free := capacity.GetFreeSlots()
	held := int32(min(len(capacity.GetActiveLeases()), math.MaxInt32))
	changed := free != c.freeSlots || held != c.activeLeases
	c.freeSlots, c.activeLeases = free, held
	if caps := capacity.GetCapabilities(); caps != nil && !proto.Equal(caps, c.capabilities) {
		c.capabilities = proto.CloneOf(caps)
		changed = true
	}
	if changed {
		r.publishLocked(Change{Kind: ChangeClients, ClientID: clientID})
	}
	return nil
}

// Touch records a heartbeat on the current session. A stale client that
// heartbeats again is live again.
func (r *Registry) Touch(clientID, sessionID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.lookupLocked(clientID, sessionID)
	if err != nil {
		return err
	}
	c.lastSeen = r.now()
	if !c.live {
		c.live = true
		r.publishLocked(Change{Kind: ChangeClients, ClientID: clientID})
	}
	return nil
}

// SetState stores a copy of the client's latest state. It never changes
// liveness: only Register and Touch do.
func (r *Registry) SetState(clientID, sessionID string, st *hubpb.RepoState) error {
	_, err := r.SetStateQuestions(clientID, sessionID, st)
	return err
}

// NewQuestion is an unanswered worker question (lotan ask) that appeared in a
// client's state push.
type NewQuestion struct {
	ClientID  string
	RepoKey   string
	RepoName  string
	HubRepoID string
	// Bead is the bead of the asking run, when the fleet lists the run.
	Bead     string
	Question *hubpb.QuestionView
}

// questionKey identifies a question across state pushes.
func questionKey(q *hubpb.QuestionView) string { return q.GetRun() + "\x00" + q.GetQuestionId() }

// SetStateQuestions is SetState that also returns the fleet questions the
// new state holds and the previous one (if any) did not, by (run,
// question_id), in the order the state lists them.
func (r *Registry) SetStateQuestions(clientID, sessionID string, st *hubpb.RepoState) ([]NewQuestion, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.lookupLocked(clientID, sessionID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, q := range c.state.GetBoard().GetFleet().GetQuestions() {
		seen[questionKey(q)] = true
	}
	var added []NewQuestion
	for _, q := range st.GetBoard().GetFleet().GetQuestions() {
		if q.GetQuestionId() == "" || seen[questionKey(q)] {
			continue
		}
		seen[questionKey(q)] = true
		added = append(added, NewQuestion{
			ClientID: c.id, RepoKey: c.repoKey, RepoName: c.repoName, HubRepoID: c.hubRepoID,
			Bead: runBead(st.GetBoard().GetFleet(), q.GetRun()), Question: proto.CloneOf(q),
		})
	}
	c.state = proto.CloneOf(st)
	r.publishLocked(Change{Kind: ChangeState, ClientID: clientID})
	return added, nil
}

// runBead is the bead of run in fleet's in-progress or attention runs, or "".
func runBead(fleet *hubpb.FleetView, run string) string {
	for _, rv := range append(slices.Clone(fleet.GetInProgress()), fleet.GetAttention()...) {
		if rv.GetRun() == run {
			return rv.GetBead()
		}
	}
	return ""
}

// TerminalsChanged publishes ChangeTerminals for a known client; it is a no-op
// for an unknown one.
func (r *Registry) TerminalsChanged(clientID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients[clientID] != nil {
		r.publishLocked(Change{Kind: ChangeTerminals, ClientID: clientID})
	}
}

// Live reports whether clientID is registered and live.
func (r *Registry) Live(clientID string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	if c == nil {
		return false, ErrClientNotFound
	}
	return r.isLive(c, r.now()), nil
}

func (r *Registry) infoLocked(c *client, now time.Time) *hubpb.ClientInfo {
	status := hubpb.ClientStatus_CLIENT_STATUS_STALE
	if r.isLive(c, now) {
		status = hubpb.ClientStatus_CLIENT_STATUS_LIVE
	}
	return &hubpb.ClientInfo{
		ClientId:      c.id,
		RepoKey:       c.repoKey,
		RepoRoot:      c.repoRoot,
		RepoName:      c.repoName,
		Host:          c.host,
		ClientVersion: c.version,
		Status:        status,
		RegisteredAt:  formatTime(c.registeredAt),
		LastSeen:      formatTime(c.lastSeen),
		Mode:          c.mode,
		Capabilities:  proto.CloneOf(c.capabilities),
		FreeSlots:     c.freeSlots,
		ActiveLeases:  c.activeLeases,
		HubRepoId:     c.hubRepoID,
	}
}

// List returns every client sorted by repo name, repo root, repo key, then client id.
func (r *Registry) List() *hubpb.ClientList {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := &hubpb.ClientList{}
	for _, c := range r.clients {
		out.Clients = append(out.Clients, r.infoLocked(c, now))
	}
	slices.SortFunc(out.Clients, func(a, b *hubpb.ClientInfo) int {
		return cmp.Or(
			cmp.Compare(a.GetRepoName(), b.GetRepoName()),
			cmp.Compare(a.GetRepoRoot(), b.GetRepoRoot()),
			cmp.Compare(a.GetRepoKey(), b.GetRepoKey()),
			cmp.Compare(a.GetClientId(), b.GetClientId()),
		)
	})
	return out
}

func (r *Registry) supervisorInfoLocked(sv *supervisor, now time.Time) *hubpb.SupervisorInfo {
	status := hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE
	degradedReason := ""
	if r.isSupervisorLive(sv, now) {
		if sv.runtime != nil && sv.runtime.GetDegraded() {
			status = hubpb.SupervisorStatus_SUPERVISOR_STATUS_DEGRADED
			degradedReason = sv.runtime.GetDegradedReason()
		} else {
			status = hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE
		}
	}
	info := &hubpb.SupervisorInfo{
		SupervisorId:     sv.id,
		Host:             sv.host,
		StatusText:       sv.statusText,
		TerminalClientId: sv.terminalClientID,
		TerminalMachine:  sv.terminalMachine,
		TerminalId:       sv.terminalID,
		ManagedRepos:     slices.Clone(sv.managedRepos),
		Status:           status,
		RegisteredAt:     formatTime(sv.registeredAt),
		LastSeen:         formatTime(sv.lastSeen),
		ManagedRuntime:   sv.managed,
		CredentialRole:   sv.credentialRole,
		DegradedReason:   degradedReason,
	}
	if sv.managed && sv.runtime != nil {
		info.ContextTokens = sv.runtime.GetContext().GetEstimatedTokens()
		info.ContextHighTokens = sv.runtime.GetContext().GetTrimHighTokens()
		info.PendingApprovals = int32(min(len(sv.runtime.GetPendingApprovals()), math.MaxInt32))
		n := countEscalations(r.stampedRuntimeLocked(sv, now))
		info.OpenEscalations = int32(min(n.open, math.MaxInt32))
		info.ParkedEscalations = int32(min(n.parked, math.MaxInt32))
		info.TriagingEscalations = int32(min(n.triaging, math.MaxInt32))
		info.NeedsYouEscalations = int32(min(n.needsYou, math.MaxInt32))
		info.DigestEscalations = int32(min(n.digest, math.MaxInt32))
		info.InFlightSubagents = int32(min(len(sv.runtime.GetInFlightSubagents()), math.MaxInt32))
	}
	return info
}

// HeartbeatSupervisor upserts a supervisor record, refreshes its liveness, and
// publishes ChangeSupervisors. It records no credential scope.
func (r *Registry) HeartbeatSupervisor(hb *hubpb.SupervisorHeartbeat) *hubpb.SupervisorInfo {
	info, _ := r.HeartbeatSupervisorAs(hb, nil, nil)
	return info
}

// HeartbeatSupervisorAs is HeartbeatSupervisor on behalf of a principal
// scoped to repos. When the record exists and admit (when set) refuses its
// credential scope, nothing is written and ok is false. Otherwise repos join
// the scope; a widened scope of an existing record publishes a Resync to the
// supervisor's subscribers. An all-repo principal (repos holding "*") only
// refreshes an existing record with a non-empty scope: an operator's
// heartbeat must not lock the supervisor's own scoped token out. admit runs
// under the registry lock: it must be pure.
func (r *Registry) HeartbeatSupervisorAs(hb *hubpb.SupervisorHeartbeat, repos []string, admit func(scope []string) bool) (*hubpb.SupervisorInfo, bool) {
	now := r.now()
	id := hb.GetSupervisorId()
	machine := hb.GetTerminalMachine()
	if machine == "" {
		machine = "local"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	existed := sv != nil
	if existed && admit != nil && !admit(slices.Clone(sv.credentialRepos)) {
		return nil, false
	}
	if !existed {
		sv = &supervisor{id: id, registeredAt: now}
		r.supervisors[id] = sv
	}
	sv.host = hb.GetHost()
	sv.statusText = hb.GetStatusText()
	sv.terminalClientID = hb.GetTerminalClientId()
	sv.terminalMachine = machine
	sv.terminalID = hb.GetTerminalId()
	sv.managedRepos = slices.Clone(hb.GetManagedRepos())
	if !sv.managed {
		sv.runtime = nil
	}
	sv.lastSeen = now
	sv.live = true
	keepScope := existed && len(sv.credentialRepos) > 0 && slices.Contains(repos, repoAny)
	if !keepScope && unionScopeLocked(sv, repos) && existed {
		r.publishSupervisorLocked(id, SupervisorUpdate{Resync: true})
	}
	r.publishLocked(Change{Kind: ChangeSupervisors})
	return r.supervisorInfoLocked(sv, now), true
}

// SupervisorUpdate is one change to a managed supervisor's live view.
type SupervisorUpdate struct {
	// Event is a live runtime event; nil for the other kinds.
	Event *hubpb.SupervisorEvent
	// State is a new runtime state snapshot; nil for the other kinds.
	State *hubpb.SupervisorRuntimeState
	// Resync is set when the subscriber fell behind and lost updates; it
	// should re-read the runtime state.
	Resync bool
}

// supervisorUpdateBuffer is the per-subscriber update buffer.
const supervisorUpdateBuffer = 256

// ConnectSupervisorAs upserts the supervisor as a managed runtime holding a
// SupervisorConnect stream, refreshes its liveness, records its authenticated
// credential role and joins repos to its credential scope, and publishes
// ChangeSupervisors. An empty host keeps the known one. When the record exists
// and admit (when set) refuses its credential scope, nothing is written and
// ok is false. A widened scope of an existing record publishes a Resync to the
// supervisor's subscribers. admit runs under the registry lock: it must be
// pure.
func (r *Registry) ConnectSupervisorAs(id, host, credentialRole string, repos []string, admit func(scope []string) bool) (*hubpb.SupervisorInfo, bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	existed := sv != nil
	if existed && admit != nil && !admit(slices.Clone(sv.credentialRepos)) {
		return nil, false
	}
	if !existed {
		sv = &supervisor{id: id, registeredAt: now, terminalMachine: "local"}
		r.supervisors[id] = sv
	}
	if host != "" {
		sv.host = host
	}
	if credentialRole != "" {
		sv.credentialRole = credentialRole
	}
	sv.managed = true
	sv.lastSeen = now
	sv.live = true
	if unionScopeLocked(sv, repos) && existed {
		r.publishSupervisorLocked(id, SupervisorUpdate{Resync: true})
	}
	r.publishLocked(Change{Kind: ChangeSupervisors})
	return r.supervisorInfoLocked(sv, now), true
}

// SupervisorScope returns a copy of the supervisor's credential scope, or
// ErrSupervisorNotFound.
func (r *Registry) SupervisorScope(id string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	if sv == nil {
		return nil, ErrSupervisorNotFound
	}
	return slices.Clone(sv.credentialRepos), nil
}

// DisconnectSupervisor marks the supervisor's managed stream gone. The record
// and its last runtime state stay until the supervisor is forgotten.
func (r *Registry) DisconnectSupervisor(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	if sv == nil || !sv.managed {
		return
	}
	sv.managed = false
	r.publishLocked(Change{Kind: ChangeSupervisors})
}

// TouchSupervisor records a heartbeat from a managed supervisor. A stale
// supervisor that heartbeats again is live again.
func (r *Registry) TouchSupervisor(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	if sv == nil {
		return ErrSupervisorNotFound
	}
	sv.lastSeen = r.now()
	if !sv.live {
		sv.live = true
		r.publishLocked(Change{Kind: ChangeSupervisors})
	}
	return nil
}

// SetSupervisorRuntime stores a copy of the managed supervisor's runtime
// state, counts it as a heartbeat, and publishes it, stamped with the hub's
// escalation checks, to the supervisor's subscribers and ChangeSupervisors
// (the summary counts changed). Every new or worsened needs-you candidate it
// brings is handed to the SetOnNewSev1 hook on its own goroutine.
func (r *Registry) SetSupervisorRuntime(id string, st *hubpb.SupervisorRuntimeState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	if sv == nil {
		return ErrSupervisorNotFound
	}
	now := r.now()
	st = proto.CloneOf(st)
	st.SupervisorId = id
	sv.runtime = st
	sv.lastSeen = now
	sv.live = true
	fresh := r.trackChecksLocked(sv, st, now)
	r.syncNeedsYouLocked(sv, now)
	r.publishLocked(Change{Kind: ChangeSupervisors})
	r.publishSupervisorLocked(id, SupervisorUpdate{State: r.stampedRuntimeLocked(sv, now)})
	if hook := r.onNewSev1; hook != nil {
		for _, e := range fresh {
			go hook(id, e)
		}
	}
	return nil
}

// PublishSupervisorEvent relays a live runtime event to the supervisor's
// subscribers.
func (r *Registry) PublishSupervisorEvent(id string, ev *hubpb.SupervisorEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	if sv == nil {
		return ErrSupervisorNotFound
	}
	sv.lastSeen = r.now()
	r.publishSupervisorLocked(id, SupervisorUpdate{Event: ev})
	return nil
}

// SupervisorRuntime returns a copy of the supervisor's last runtime state,
// with checked_at and needs_you stamped on its escalations from the hub's
// checks: ErrSupervisorNotFound for an unknown supervisor and ErrSupervisorNoState
// before its first push. The state is kept while the supervisor is offline.
func (r *Registry) SupervisorRuntime(id string) (*hubpb.SupervisorRuntimeState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[id]
	switch {
	case sv == nil:
		return nil, ErrSupervisorNotFound
	case sv.runtime == nil:
		return nil, ErrSupervisorNoState
	}
	return r.stampedRuntimeLocked(sv, r.now()), nil
}

// SubscribeSupervisor returns a channel of updates for one supervisor and a
// cancel func that ends the subscription. A subscriber that falls behind its
// buffer loses the pending updates and receives one Resync in their place;
// publishing never blocks. The subscription survives the supervisor's
// reconnects.
func (r *Registry) SubscribeSupervisor(id string) (<-chan SupervisorUpdate, func(), error) {
	ch := make(chan SupervisorUpdate, supervisorUpdateBuffer)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.supervisors[id] == nil {
		return nil, nil, ErrSupervisorNotFound
	}
	if r.supSubs[id] == nil {
		r.supSubs[id] = map[chan SupervisorUpdate]struct{}{}
	}
	r.supSubs[id][ch] = struct{}{}
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			delete(r.supSubs[id], ch)
			if len(r.supSubs[id]) == 0 {
				delete(r.supSubs, id)
			}
		})
	}, nil
}

func (r *Registry) publishSupervisorLocked(id string, u SupervisorUpdate) {
	for ch := range r.supSubs[id] {
		select {
		case ch <- u:
			continue
		default:
		}
		// Full: replace everything pending with one resync.
	drain:
		for {
			select {
			case <-ch:
			default:
				break drain
			}
		}
		ch <- SupervisorUpdate{Resync: true}
	}
}

// Supervisors returns every registered supervisor sorted by host, then id.
func (r *Registry) Supervisors() *hubpb.SupervisorList { return r.SupervisorsWhere(nil) }

// SupervisorsWhere is Supervisors limited to the records whose credential
// scope keep (when set) accepts. keep runs under the registry lock: it must
// be pure.
func (r *Registry) SupervisorsWhere(keep func(scope []string) bool) *hubpb.SupervisorList {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := &hubpb.SupervisorList{}
	for _, sv := range r.supervisors {
		if keep != nil && !keep(slices.Clone(sv.credentialRepos)) {
			continue
		}
		out.Supervisors = append(out.Supervisors, r.supervisorInfoLocked(sv, now))
	}
	slices.SortFunc(out.Supervisors, func(a, b *hubpb.SupervisorInfo) int {
		return cmp.Or(cmp.Compare(a.GetHost(), b.GetHost()), cmp.Compare(a.GetSupervisorId(), b.GetSupervisorId()))
	})
	return out
}

// RemoveSupervisor removes a registered supervisor and publishes ChangeSupervisors.
func (r *Registry) RemoveSupervisor(supervisorID string) error {
	return r.RemoveSupervisorIf(supervisorID, nil)
}

// RemoveSupervisorIf is RemoveSupervisor when admit (when set) accepts the
// supervisor's credential scope, and errSupervisorNotCovered otherwise. admit
// runs under the registry lock: it must be pure.
func (r *Registry) RemoveSupervisorIf(supervisorID string, admit func(scope []string) bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	sv := r.supervisors[supervisorID]
	if sv == nil {
		return ErrSupervisorNotFound
	}
	if admit != nil && !admit(slices.Clone(sv.credentialRepos)) {
		return errSupervisorNotCovered
	}
	delete(r.supervisors, supervisorID)
	r.publishLocked(Change{Kind: ChangeSupervisors})
	r.publishSupervisorLocked(supervisorID, SupervisorUpdate{Resync: true})
	return nil
}

// State returns a copy of the client's last state, kept while it is stale.
func (r *Registry) State(clientID string) (*hubpb.RepoState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	switch {
	case c == nil:
		return nil, ErrClientNotFound
	case c.state == nil:
		return nil, ErrNoState
	}
	return proto.CloneOf(c.state), nil
}

// Forget removes a stale client; a live client is refused with ErrClientLive.
func (r *Registry) Forget(clientID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[clientID]
	switch {
	case c == nil:
		return ErrClientNotFound
	case r.isLive(c, r.now()):
		return ErrClientLive
	}
	r.removeLocked(c)
	r.publishLocked(Change{Kind: ChangeClients, ClientID: clientID})
	return nil
}

func (r *Registry) removeLocked(c *client) {
	close(c.done)
	delete(r.clients, c.id)
}

// Sweep publishes ChangeClients once for every client that crossed from live
// to stale since the last sweep, and drops clients silent for longer than
// forgetAfter. It publishes ChangeSupervisors, and the stamped state to the
// supervisor's subscribers, when a supervisor's needs-you count changed with
// no push (a sev1 whose check grace ran out). The server calls it on a ticker.
func (r *Registry) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	changed := false
	for _, c := range r.clients {
		if r.forgetAfter > 0 && now.Sub(c.lastSeen) > r.forgetAfter {
			r.removeLocked(c)
			changed = true
			continue
		}
		if c.live && !r.isLive(c, now) {
			c.live = false
			changed = true
		}
	}
	if changed {
		r.publishLocked(Change{Kind: ChangeClients})
	}
	svChanged := false
	for id, sv := range r.supervisors {
		if r.supervisorForgetAfter > 0 && now.Sub(sv.lastSeen) > r.supervisorForgetAfter {
			delete(r.supervisors, id)
			r.publishSupervisorLocked(id, SupervisorUpdate{Resync: true})
			svChanged = true
			continue
		}
		if sv.live && !r.isSupervisorLive(sv, now) {
			sv.live = false
			svChanged = true
		}
		if r.syncNeedsYouLocked(sv, now) {
			r.publishSupervisorLocked(id, SupervisorUpdate{State: r.stampedRuntimeLocked(sv, now)})
			svChanged = true
		}
	}
	if svChanged {
		r.publishLocked(Change{Kind: ChangeSupervisors})
	}
}

// Subscribe returns a channel of changes and a cancel func that ends the
// subscription. A subscriber that falls behind its buffer loses the pending
// changes and receives one ChangeResync in their place; publishing never
// blocks.
func (r *Registry) Subscribe() (<-chan Change, func()) {
	ch := make(chan Change, subscriberBuffer)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, ch)
			r.mu.Unlock()
		})
	}
}

func (r *Registry) publishLocked(ev Change) {
	for ch := range r.subs {
		select {
		case ch <- ev:
			continue
		default:
		}
		// Full: replace everything pending with one resync.
	drain:
		for {
			select {
			case <-ch:
			default:
				break drain
			}
		}
		ch <- Change{Kind: ChangeResync}
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
