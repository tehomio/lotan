package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// fakeSink is a WakeSink with one connected supervisor.
type fakeSink struct {
	mu    sync.Mutex
	wakes []*hubpb.SupervisorWake
}

func (s *fakeSink) SendSupervisorWake(_ context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes = append(s.wakes, w)
	return 1, nil
}

func (s *fakeSink) got() []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*hubpb.SupervisorWake(nil), s.wakes...)
}

// attachableSink has no supervisor until attached is set.
type attachableSink struct {
	mu       sync.Mutex
	attached bool
	wakes    []*hubpb.SupervisorWake
}

func (s *attachableSink) SendSupervisorWake(_ context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.attached {
		return 0, nil
	}
	s.wakes = append(s.wakes, w)
	return 1, nil
}

func (s *attachableSink) attach() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attached = true
}

func (s *attachableSink) got() []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*hubpb.SupervisorWake(nil), s.wakes...)
}

// fakeForges hands every repo the same scripted forge.
type fakeForges struct{ f *supervisorforge.FakeClient }

func (o fakeForges) WithForge(_ context.Context, hubRepoID string, fn func(supervisorforge.Client, string) error) error {
	return fn(o.f, hubRepoID)
}

// fakePRSummaries lists a scripted forge's open PRs as the forge's list
// endpoint would (hubserver.OpenPRSummaryLister).
type fakePRSummaries struct{ f *supervisorforge.FakeClient }

func (o fakePRSummaries) ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return o.f.ListOpenPRs(ctx, repo.HubRepoID, nil, nil)
}

// fakeTags scripts the newest release tag per repo.
type fakeTags map[string]string

func (t fakeTags) LatestReleaseTag(_ context.Context, repo hubstore.Repo) (string, error) {
	return t[repo.HubRepoID], nil
}

// cloningTags answers ErrMirrorNotReady, as a mirror still being cloned
// does, until ready is set, then tag. Every call is sent on calls with
// whether the mirror was ready.
type cloningTags struct {
	tag   string
	ready atomic.Bool
	calls chan bool
}

func (t *cloningTags) LatestReleaseTag(context.Context, hubstore.Repo) (string, error) {
	ready := t.ready.Load()
	t.calls <- ready
	if !ready {
		return "", fmt.Errorf("%w: still cloning", hubcloseout.ErrMirrorNotReady)
	}
	return t.tag, nil
}

// fakeRenewer fails every renewal with err.
type fakeRenewer struct{ err error }

func (r fakeRenewer) Renew(context.Context) error { return r.err }

// fakeRunner records every deploy command and exits zero unless hook overrides it.
type fakeRunner struct {
	mu    sync.Mutex
	runs  [][]string
	onRun chan struct{}
	hook  func(argv []string) (process.CommandResult, error)
}

func (r *fakeRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.mu.Lock()
	r.runs = append(r.runs, argv)
	ch := r.onRun
	hook := r.hook
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	if hook != nil {
		return hook(argv)
	}
	return process.CommandResult{Argv: argv}, nil
}

func (r *fakeRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runs)
}

// fakeBeads records closed beads.
type fakeBeads struct {
	mu     sync.Mutex
	closed []string
}

func (b *fakeBeads) Close(beadID, _ string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = append(b.closed, beadID)
	return nil
}

func (b *fakeBeads) closedList() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.closed)
}

// fakeWaker counts DispatcherWaker.Wake calls.
type fakeWaker struct {
	calls atomic.Int32
}

func (w *fakeWaker) Wake() { w.calls.Add(1) }

// fakeCaller scripts Caller.Call replies by clientID.
type fakeCaller struct {
	mu    sync.Mutex
	fn    func(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error)
	calls []string
}

func (c *fakeCaller) Call(ctx context.Context, clientID string, req *hubpb.Request) (*hubpb.Reply, error) {
	c.mu.Lock()
	c.calls = append(c.calls, clientID)
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, clientID, req)
	}
	return &hubpb.Reply{}, nil
}

// fakeCloseoutForge scripts CloseoutPRCreator and CloseoutForgeGH.
type fakeCloseoutForge struct {
	mu      sync.Mutex
	ci      map[string]model.CiState
	ready   []int
	created []string
	nextPR  int
}

func (f *fakeCloseoutForge) CIState(_ context.Context, _ hubstore.Repo, headSHA string) (model.CiState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.ci[headSHA]; ok {
		return st, nil
	}
	return model.CiSuccess, nil
}

func (f *fakeCloseoutForge) MarkReady(_ context.Context, _ hubstore.Repo, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready = append(f.ready, number)
	return nil
}

func (f *fakeCloseoutForge) CreatePR(_ context.Context, _ hubstore.Repo, head, base, title, _ string, _ bool) (*hubforge.CreatedPR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextPR++
	f.created = append(f.created, fmt.Sprintf("%s->%s:%s", head, base, title))
	return &hubforge.CreatedPR{Number: 100 + f.nextPR, URL: "https://example.test/pr"}, nil
}

// fakeDoltTracker is a thread-safe in-memory beads.Client + FixBeadTracker.
type fakeDoltTracker struct {
	mu       sync.Mutex
	records  map[string]beads.Record
	comments map[string][]string
	closed   []string
	nextID   int
	prefix   string
	// onShow, when set, runs at the start of every Show, outside the lock:
	// a hook standing in for something that changes while a slow tracker
	// read is under way.
	onShow func(beadID string)
}

func newFakeDoltTracker(prefix string, recs ...beads.Record) *fakeDoltTracker {
	t := &fakeDoltTracker{
		records:  map[string]beads.Record{},
		comments: map[string][]string{},
		prefix:   prefix,
	}
	for _, r := range recs {
		if r.Status == "" {
			r.Status = beads.StatusOpen
		}
		t.records[r.ID] = r
	}
	return t
}

func (t *fakeDoltTracker) Unfinished() ([]beads.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []beads.Record
	for _, r := range t.records {
		if r.Status != beads.StatusClosed {
			out = append(out, r)
		}
	}
	return out, nil
}

func (t *fakeDoltTracker) Ready() ([]beads.Record, error) { return t.Unfinished() }

// List honours the label filter and the "all" status; any other filter reads
// as unfinished.
func (t *fakeDoltTracker) List(f doltbeads.ListFilter) ([]beads.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	all := slices.Equal(f.Statuses, []string{"all"})
	var out []beads.Record
	for _, r := range t.records {
		if (all || r.Status != beads.StatusClosed) && (f.Label == "" || slices.Contains(r.Labels, f.Label)) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (t *fakeDoltTracker) Show(beadID string) (beads.Record, error) {
	if t.onShow != nil {
		t.onShow(beadID)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.records[beadID]
	if !ok {
		return beads.Record{}, fmt.Errorf("bead %s not found", beadID)
	}
	return r, nil
}

func (t *fakeDoltTracker) ShowBounded(beadID string) (beads.Record, error) { return t.Show(beadID) }

func (t *fakeDoltTracker) Blockers(beadID string) ([]string, error) {
	r, err := t.Show(beadID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, d := range r.Dependencies {
		if d.Type == beads.BlockingDependency && d.DependsOnID != "" {
			out = append(out, d.DependsOnID)
		}
	}
	return out, nil
}

// FocusTree returns every record, closed and unfinished, so drain measurement
// counts closed scope beads the way the Dolt tracker does.
func (t *fakeDoltTracker) FocusTree([]string) ([]beads.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]beads.Record, 0, len(t.records))
	for _, r := range t.records {
		out = append(out, r)
	}
	return out, nil
}

func (t *fakeDoltTracker) ClosedSince(time.Time, []string) (int, error)   { return 0, nil }
func (t *fakeDoltTracker) ResearchGoals() (map[string]string, error)      { return nil, nil }
func (t *fakeDoltTracker) Subtree(root string) ([]beads.Record, error)    { return nil, nil }
func (t *fakeDoltTracker) Children(beadID string) ([]beads.Record, error) { return nil, nil }
func (t *fakeDoltTracker) Claim(string) error                             { return nil }
func (t *fakeDoltTracker) Release(string, string) error                   { return nil }
func (t *fakeDoltTracker) Block(string, string) error                     { return nil }
func (t *fakeDoltTracker) Note(string, string) error                      { return nil }
func (t *fakeDoltTracker) RemoveLabel(string, string) error               { return nil }

func (t *fakeDoltTracker) AddLabel(beadID, label string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.records[beadID]
	if !ok {
		return fmt.Errorf("bead %s not found", beadID)
	}
	r.Labels = append(r.Labels, label)
	t.records[beadID] = r
	return nil
}

func (t *fakeDoltTracker) StatusOf(beadID string) (string, error) {
	r, err := t.Show(beadID)
	return r.Status, err
}

func (t *fakeDoltTracker) Close(beadID, _ string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.records[beadID]
	if !ok {
		return fmt.Errorf("bead %s not found", beadID)
	}
	r.Status = beads.StatusClosed
	t.records[beadID] = r
	t.closed = append(t.closed, beadID)
	return nil
}

func (t *fakeDoltTracker) Comment(beadID, text string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.records[beadID]; !ok {
		return fmt.Errorf("bead %s not found", beadID)
	}
	t.comments[beadID] = append(t.comments[beadID], text)
	return nil
}

func (t *fakeDoltTracker) SetMetadata(beadID string, metadata json.RawMessage) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.records[beadID]
	if !ok {
		return fmt.Errorf("bead %s not found", beadID)
	}
	r.Metadata = slices.Clone(metadata)
	t.records[beadID] = r
	return nil
}

func (t *fakeDoltTracker) Create(req doltbeads.CreateBeadRequest) (beads.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := fmt.Sprintf("%s-fix%d", t.prefix, t.nextID)
	r := beads.Record{
		ID:          id,
		Title:       req.Title,
		Description: req.Description,
		IssueType:   req.IssueType,
		Priority:    req.Priority,
		Labels:      slices.Clone(req.Labels),
		Metadata:    slices.Clone(req.Metadata),
		Parent:      req.Parent,
		Status:      beads.StatusOpen,
	}
	for _, c := range req.CausedBy {
		r.Dependencies = append(r.Dependencies, beads.Dependency{DependsOnID: c, Type: beads.CausedByDependency})
	}
	t.records[id] = r
	return r, nil
}

// failCloseTracker is a tracker whose Close always fails with err.
type failCloseTracker struct {
	*fakeDoltTracker
	err error
}

func (t failCloseTracker) Close(string, string) error { return t.err }

// fakeLeaseAborter records AbortLease calls.
type fakeLeaseAborter struct {
	mu      sync.Mutex
	aborted []string
}

func (a *fakeLeaseAborter) AbortLease(_ context.Context, leaseID, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.aborted = append(a.aborted, leaseID)
	return nil
}

func (a *fakeLeaseAborter) got() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.aborted)
}

func (t *fakeDoltTracker) getComments(beadID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.comments[beadID])
}

func (t *fakeDoltTracker) closedIDs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.closed)
}

type fakeRotateExec struct {
	res hubrotate.Result
	err error
}

func (f fakeRotateExec) Execute(_ context.Context, _ hubrotate.Request) (hubrotate.Result, error) {
	return f.res, f.err
}

// fakeActions scripts the server forge's GitHub Actions surface: every
// ListWorkflowRuns answers runs (newest first) and every ListRunJobs answers
// one job per run with a cache verdict. It counts the calls.
type fakeActions struct {
	mu        sync.Mutex
	runs      []forge.ActionsRun
	quotaLow  bool
	runCalls  int
	jobCalls  int
	cacheHits bool
}

func (f *fakeActions) ListWorkflowRuns(context.Context, hubstore.Repo, forge.WorkflowRunsOptions) (forge.WorkflowRunsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runCalls++
	if f.quotaLow {
		return forge.WorkflowRunsResult{}, &forge.QuotaLowError{RetryAfter: time.Minute}
	}
	return forge.WorkflowRunsResult{Runs: slices.Clone(f.runs)}, nil
}

func (f *fakeActions) ListRunJobs(_ context.Context, _ hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobCalls++
	hit := f.cacheHits
	return forge.RunJobsResult{Jobs: []forge.ActionsJob{{
		ID: runID * 10, RunID: runID, Attempt: attempt, Name: "build", Conclusion: "success",
		RunnerClass: forge.RunnerUbuntu, QueueMS: 1000, RunMS: 60000, CacheHit: &hit,
	}}}, nil
}

// fakeSLO resolves every repository to one fixed SLO table.
type fakeSLO struct{ slo lifecycleconfig.DevOps }

func (f fakeSLO) ResolveDevOps(context.Context, hubstore.Repo) (lifecycleconfig.DevOps, error) {
	return f.slo, nil
}

// fakeFactoryStore serves fixed leases and drains.
type fakeFactoryStore struct {
	leases []hubstore.Lease
	drains []hubstore.Drain
}

func (f fakeFactoryStore) ListLeases(context.Context, hubstore.LeaseFilter) ([]hubstore.Lease, error) {
	return f.leases, nil
}

func (f fakeFactoryStore) ListDrains(context.Context, string) ([]hubstore.Drain, error) {
	return f.drains, nil
}

// fakeEscalations is an EscalationRelay over in-memory supervisor runtimes: it
// applies the resolve, park and unpark commands as a connected supervisor
// would, so the next OpenEscalations reflects them.
type fakeEscalations struct {
	mu   sync.Mutex
	sups map[string][]*hubpb.SupervisorEscalation
}

func newFakeEscalations(supervisorID string, escs ...*hubpb.SupervisorEscalation) *fakeEscalations {
	return &fakeEscalations{sups: map[string][]*hubpb.SupervisorEscalation{supervisorID: escs}}
}

func (f *fakeEscalations) OpenEscalations() []hubserver.SupervisorEscalations {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []hubserver.SupervisorEscalations
	for id, escs := range f.sups {
		cp := make([]*hubpb.SupervisorEscalation, len(escs))
		for i, e := range escs {
			cp[i] = proto.CloneOf(e)
		}
		out = append(out, hubserver.SupervisorEscalations{SupervisorID: id, Escalations: cp})
	}
	return out
}

func (f *fakeEscalations) SupervisorCall(_ context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	escs := f.sups[supervisorID]
	find := func(id string) int {
		return slices.IndexFunc(escs, func(e *hubpb.SupervisorEscalation) bool { return e.GetId() == id })
	}
	switch k := cmd.GetKind().(type) {
	case *hubpb.SupervisorCommand_Escalation:
		i := find(k.Escalation.GetEscalationId())
		if i < 0 {
			return nil, fmt.Errorf("unknown escalation %s", k.Escalation.GetEscalationId())
		}
		f.sups[supervisorID] = slices.Delete(escs, i, i+1)
	case *hubpb.SupervisorCommand_EscalationPark:
		i := find(k.EscalationPark.GetEscalationId())
		if i < 0 {
			return nil, fmt.Errorf("unknown escalation %s", k.EscalationPark.GetEscalationId())
		}
		escs[i].Disposition, escs[i].ParkedReason = "parked", k.EscalationPark.GetReason()
	case *hubpb.SupervisorCommand_EscalationUnpark:
		i := find(k.EscalationUnpark.GetEscalationId())
		if i < 0 {
			return nil, fmt.Errorf("unknown escalation %s", k.EscalationUnpark.GetEscalationId())
		}
		escs[i].Disposition, escs[i].ParkedReason = "needs_decision", ""
	default:
		return nil, fmt.Errorf("unexpected command %T", k)
	}
	return &hubpb.SupervisorReply{}, nil
}

// state is "id:disposition" of every open escalation of supervisorID, sorted.
func (f *fakeEscalations) state(supervisorID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.sups[supervisorID] {
		d := e.GetDisposition()
		if d == "" {
			d = "needs_decision"
		}
		out = append(out, e.GetId()+":"+d)
	}
	slices.Sort(out)
	return out
}

// fakeWakeFlow emits one preset WakeException on Tick, letting tests drive
// DeployRunner directly with a specific wake (including stale wake facts).
type fakeWakeFlow struct {
	name string
	wake supervisorflows.WakeException
}

func (f fakeWakeFlow) Name() string                             { return f.name }
func (f fakeWakeFlow) Enabled(config.Supervisor) bool           { return true }
func (f fakeWakeFlow) Interval(config.Supervisor) time.Duration { return time.Minute }
func (f fakeWakeFlow) Tick(context.Context, supervisorflows.Env) ([]supervisorflows.WakeException, error) {
	return []supervisorflows.WakeException{f.wake}, nil
}

// fakeHarness is a supervisorrun.HarnessDriver that accepts every call and
// never runs a turn, so a real Runner processes its inputs (wakes, answers)
// without an LLM.
type fakeHarness struct {
	mu     sync.Mutex
	events chan supervisorrun.DriverEvent
	closed bool
}

func newFakeHarness() *fakeHarness {
	return &fakeHarness{events: make(chan supervisorrun.DriverEvent, 16)}
}

func (*fakeHarness) Start(context.Context, []string) error    { return nil }
func (*fakeHarness) Prompt(context.Context, string) error     { return nil }
func (*fakeHarness) Steer(context.Context, string) error      { return nil }
func (*fakeHarness) Abort(context.Context) error              { return nil }
func (*fakeHarness) NewSession(context.Context, string) error { return nil }
func (*fakeHarness) TrimContext(context.Context) error        { return nil }
func (h *fakeHarness) Events() <-chan supervisorrun.DriverEvent {
	return h.events
}

func (h *fakeHarness) Close(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.events)
	}
	return nil
}
