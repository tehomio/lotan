package supervisorflows

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/tehomio/lotan/internal/model"
)

// FakeCounters is an in-memory Counters.
type FakeCounters struct {
	mu sync.Mutex
	M  map[string]int
}

// Get implements Counters.
func (c *FakeCounters) Get(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.M[key]
}

// Add implements Counters.
func (c *FakeCounters) Add(key string, delta int) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.M == nil {
		c.M = map[string]int{}
	}
	c.M[key] += delta
	return c.M[key], nil
}

var _ Counters = (*FakeCounters)(nil)

// FakeCloseoutSource scripts CloseoutSource and records the epics it closed.
type FakeCloseoutSource struct {
	List   []CloseoutEpic
	Err    error
	Closed []string
}

// Epics implements CloseoutSource.
func (f *FakeCloseoutSource) Epics(context.Context) ([]CloseoutEpic, error) {
	return slices.Clone(f.List), f.Err
}

// CloseEpic implements CloseoutSource.
func (f *FakeCloseoutSource) CloseEpic(_ context.Context, _, epic, _ string) error {
	f.Closed = append(f.Closed, epic)
	return nil
}

var _ CloseoutSource = (*FakeCloseoutSource)(nil)

// FakeCloseoutGit scripts CloseoutGit. Every tree it opens shares its Calls
// log, in the order git would have run: "archive <change>", "merge <onto>",
// "push <branch>", "publish <branch>".
type FakeCloseoutGit struct {
	// Active is the set of "ref|change" pairs whose change is still active.
	Active map[string]bool
	// ActiveErr, when keyed by ref, fails ChangeActive for that ref.
	ActiveErr map[string]error
	// ArchiveErr, when set, fails Archive; give an *ArchiveRefusal to refuse.
	ArchiveErr error
	// Merge is what Merge reports.
	Merge MergeResult
	// PublishedPR is the PR number PublishArchive reports.
	PublishedPR int

	// ActiveChecks records the refs queried via ChangeActive.
	ActiveChecks []string
	// OpenedRefs records the refs passed to OpenTree.
	OpenedRefs []string
	Calls      []string
	// Opened counts open trees; Closed counts removed ones.
	Opened, Closed int
}

// ChangeActive implements CloseoutGit.
func (f *FakeCloseoutGit) ChangeActive(_ context.Context, _, ref, change string) (bool, error) {
	f.ActiveChecks = append(f.ActiveChecks, ref)
	if err := f.ActiveErr[ref]; err != nil {
		return false, err
	}
	return f.Active[ref+"|"+change], nil
}

// OpenTree implements CloseoutGit.
func (f *FakeCloseoutGit) OpenTree(_ context.Context, _, ref string) (CloseoutTree, error) {
	f.Opened++
	f.OpenedRefs = append(f.OpenedRefs, ref)
	return &fakeCloseoutTree{g: f}, nil
}

var _ CloseoutGit = (*FakeCloseoutGit)(nil)

type fakeCloseoutTree struct{ g *FakeCloseoutGit }

func (t *fakeCloseoutTree) Archive(_ context.Context, change, _ string) error {
	if t.g.ArchiveErr != nil {
		return t.g.ArchiveErr
	}
	t.g.Calls = append(t.g.Calls, "archive "+change)
	return nil
}

func (t *fakeCloseoutTree) Merge(_ context.Context, onto string) (MergeResult, error) {
	t.g.Calls = append(t.g.Calls, "merge "+onto)
	return t.g.Merge, nil
}

func (t *fakeCloseoutTree) Push(_ context.Context, branch string) error {
	t.g.Calls = append(t.g.Calls, "push "+branch)
	return nil
}

func (t *fakeCloseoutTree) PublishArchive(_ context.Context, branch, _, _ string) (int, error) {
	t.g.Calls = append(t.g.Calls, "publish "+branch)
	return t.g.PublishedPR, nil
}

func (t *fakeCloseoutTree) Close() error {
	t.g.Closed++
	return nil
}

// FakeCloseoutGH scripts CloseoutGH: CI by head SHA (CiUnknown when absent).
type FakeCloseoutGH struct {
	CI    map[string]model.CiState
	Ready []int
}

// CIState implements CloseoutGH.
func (f *FakeCloseoutGH) CIState(_ context.Context, _, sha string) (model.CiState, error) {
	if s, ok := f.CI[sha]; ok {
		return s, nil
	}
	return model.CiUnknown, nil
}

// ReadyPR implements CloseoutGH.
func (f *FakeCloseoutGH) ReadyPR(_ context.Context, _ string, number int) error {
	if number <= 0 {
		return fmt.Errorf("fake: bad PR number %d", number)
	}
	f.Ready = append(f.Ready, number)
	return nil
}

var _ CloseoutGH = (*FakeCloseoutGH)(nil)
