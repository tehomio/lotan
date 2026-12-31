package supervisorrun

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// fakePane is one pane the fakeLauncher opened or was seeded with.
type fakePane struct {
	key  string
	live bool
}

// fakeLauncher is an in-memory PromptLauncher. List reports every pane it
// holds, finished ones included, unless noList is set.
type fakeLauncher struct {
	mu       sync.Mutex
	n        int
	panes    map[string]*fakePane
	launches []PromptLaunch // every attempt, failed ones included
	closed   []string
	lists    int
	noList   bool
	dead     bool  // launched panes are finished at once
	err      error // every Launch fails
}

func newFakeLauncher() *fakeLauncher { return &fakeLauncher{panes: map[string]*fakePane{}} }

func (f *fakeLauncher) Launch(_ context.Context, p PromptLaunch) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launches = append(f.launches, p)
	if f.err != nil {
		return "", f.err
	}
	f.n++
	id := fmt.Sprintf("pane-%d", f.n)
	f.panes[id] = &fakePane{key: p.Key, live: !f.dead}
	return id, nil
}

func (f *fakeLauncher) Live(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.panes[id]
	return p != nil && p.live, nil
}

func (f *fakeLauncher) Close(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.panes, id)
	f.closed = append(f.closed, id)
	return nil
}

func (f *fakeLauncher) List(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists++
	if f.noList {
		return nil, ErrPromptListUnsupported
	}
	out := map[string]string{}
	for id, p := range f.panes {
		out[p.key] = id
	}
	return out, nil
}

func (f *fakeLauncher) seed(id, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panes[id] = &fakePane{key: key, live: true}
}

func (f *fakeLauncher) snapshot() (launches []PromptLaunch, closed []string, open map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	open = map[string]string{}
	for id, p := range f.panes {
		open[id] = p.key
	}
	return slices.Clone(f.launches), slices.Clone(f.closed), open
}

func (f *fakeLauncher) passes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// fakeQuestions is a settable PendingQuestionSource.
type fakeQuestions struct {
	mu    sync.Mutex
	qs    []PendingQuestion
	err   error
	calls int
}

func (s *fakeQuestions) set(err error, qs ...PendingQuestion) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qs, s.err = qs, err
}

func (s *fakeQuestions) PendingQuestions(context.Context) ([]PendingQuestion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return slices.Clone(s.qs), s.err
}

// fakeAnswer is one recorded deterministic answer call.
type fakeAnswer struct {
	Question PendingQuestion
	Answer   string
}

// fakeAnswerer is an in-memory QuestionAnswerer that records calls and
// optionally removes answered questions from src (matching real backend
// behavior) or returns a configured error.
type fakeAnswerer struct {
	mu      sync.Mutex
	answers []fakeAnswer
	err     error
	src     *fakeQuestions
	keep    bool // keep answered questions in src to simulate stale/unapplied answers
}

func (a *fakeAnswerer) AnswerQuestion(_ context.Context, q PendingQuestion, answer string) error {
	a.mu.Lock()
	a.answers = append(a.answers, fakeAnswer{Question: q, Answer: answer})
	err := a.err
	src := a.src
	keep := a.keep
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if src != nil && !keep {
		src.mu.Lock()
		src.qs = slices.DeleteFunc(src.qs, func(x PendingQuestion) bool {
			return x.RepoID == q.RepoID && x.RunID == q.RunID && x.QuestionID == q.QuestionID
		})
		src.mu.Unlock()
	}
	return nil
}

func (a *fakeAnswerer) snapshot() []fakeAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.answers)
}
