package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorforge"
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

// fakeTags scripts the newest release tag per repo.
type fakeTags map[string]string

func (t fakeTags) LatestReleaseTag(_ context.Context, repo hubstore.Repo) (string, error) {
	return t[repo.HubRepoID], nil
}

// fakeRenewer fails every renewal with err.
type fakeRenewer struct{ err error }

func (r fakeRenewer) Renew(context.Context) error { return r.err }

// fakeRunner records every deploy command and exits zero.
type fakeRunner struct {
	mu    sync.Mutex
	runs  [][]string
	onRun chan struct{}
}

func (r *fakeRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.mu.Lock()
	r.runs = append(r.runs, argv)
	ch := r.onRun
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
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

func (t *fakeDoltTracker) Show(beadID string) (beads.Record, error) {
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

func (t *fakeDoltTracker) FocusTree([]string) ([]beads.Record, error)     { return t.Unfinished() }
func (t *fakeDoltTracker) ClosedSince(time.Time, []string) (int, error)   { return 0, nil }
func (t *fakeDoltTracker) ResearchGoals() (map[string]string, error)      { return nil, nil }
func (t *fakeDoltTracker) Subtree(root string) ([]beads.Record, error)    { return nil, nil }
func (t *fakeDoltTracker) Children(beadID string) ([]beads.Record, error) { return nil, nil }
func (t *fakeDoltTracker) Claim(string) error                             { return nil }
func (t *fakeDoltTracker) Release(string, string) error                   { return nil }
func (t *fakeDoltTracker) Block(string, string) error                     { return nil }
func (t *fakeDoltTracker) Note(string, string) error                      { return nil }
func (t *fakeDoltTracker) AddLabel(string, string) error                  { return nil }
func (t *fakeDoltTracker) RemoveLabel(string, string) error               { return nil }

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
		Status:      beads.StatusOpen,
	}
	t.records[id] = r
	return r, nil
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
