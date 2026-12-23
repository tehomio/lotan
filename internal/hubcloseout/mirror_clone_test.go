package hubcloseout

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/process"
)

// cloneRunner is a git double for first-clone tests. A clone of a remote in
// gates waits for its release (signalling started first); a clone of a
// remote fail names fails; any other clone creates its target, as git does.
// Every other command succeeds, or runs for real when real is set.
type cloneRunner struct {
	real bool

	mu    sync.Mutex
	gates map[string]*cloneGate
	fail  map[string]error
	calls []cloneCall
}

type cloneGate struct{ started, release chan struct{} }

type cloneCall struct {
	argv    []string
	cmdOpts process.Options
}

func newCloneRunner() *cloneRunner {
	return &cloneRunner{gates: map[string]*cloneGate{}, fail: map[string]error{}}
}

// gate makes every clone of remote wait until the returned gate's release
// is closed.
func (r *cloneRunner) gate(remote string) *cloneGate {
	g := &cloneGate{started: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	r.gates[remote] = g
	r.mu.Unlock()
	return g
}

func (r *cloneRunner) setFail(remote string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.fail, remote)
		return
	}
	r.fail[remote] = err
}

func (r *cloneRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, cloneCall{argv: slices.Clone(argv), cmdOpts: opts})
	i := slices.Index(argv, "clone")
	if i < 0 {
		r.mu.Unlock()
		if r.real {
			return process.Default.Run(argv, opts)
		}
		return process.CommandResult{Argv: argv}, nil
	}
	remote := argv[len(argv)-2]
	g, failErr := r.gates[remote], r.fail[remote]
	r.mu.Unlock()
	if g != nil {
		close(g.started)
		<-g.release
	}
	if failErr != nil {
		return process.CommandResult{Argv: argv}, failErr
	}
	if r.real {
		return process.Default.Run(argv, opts)
	}
	return process.CommandResult{Argv: argv}, os.MkdirAll(argv[len(argv)-1], 0o750)
}

// clones is the clone commands of remote, in order.
func (r *cloneRunner) clones(remote string) []cloneCall {
	return r.matching(func(argv []string) bool { return slices.Contains(argv, "clone") && argv[len(argv)-2] == remote })
}

func (r *cloneRunner) matching(match func([]string) bool) []cloneCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []cloneCall
	for _, c := range r.calls {
		if match(c.argv) {
			out = append(out, c)
		}
	}
	return out
}

func noop(string, process.Runner) error { return nil }

// TestMirrorSlowFirstCloneRunsOnceInTheBackgroundUnderItsOwnTimeout: a slow
// first clone runs once however many flows ask for the mirror, under
// DefaultCloneTimeout while a refresh keeps the ordinary timeout; a session
// that must not wait fails at once with ErrMirrorNotReady, another repo's
// mirror is unaffected, and a waiting session (WaitForClone lifting the
// mark) gets the mirror when the clone ends.
func TestMirrorSlowFirstCloneRunsOnceInTheBackgroundUnderItsOwnTimeout(t *testing.T) {
	slow := hubstore.Repo{HubRepoID: "acme/slow", GitRemoteURL: "https://forge.example.com/acme/slow.git"}
	fast := hubstore.Repo{HubRepoID: "acme/fast", GitRemoteURL: "https://forge.example.com/acme/fast.git"}
	run := newCloneRunner()
	gate := run.gate(slow.GitRemoteURL)
	m := &Mirrors{Dir: t.TempDir(), Runner: run}
	t.Cleanup(m.waitClones)
	released := false
	t.Cleanup(func() {
		if !released {
			close(gate.release)
		}
	})
	noWait := NoCloneWait(context.Background())

	if err := m.WithContext(noWait, slow, noop); !errors.Is(err, ErrMirrorNotReady) {
		t.Fatalf("session during the first clone: err = %v, want ErrMirrorNotReady", err)
	}
	<-gate.started
	waited := make(chan error, 1)
	// WaitForClone lifts NoCloneWait: that session waits for the clone.
	go func() { waited <- m.WithContext(WaitForClone(noWait), slow, noop) }()
	if err := m.WithContext(noWait, slow, noop); !errors.Is(err, ErrMirrorNotReady) {
		t.Fatalf("second session during the first clone: err = %v, want ErrMirrorNotReady", err)
	}
	if err := m.With(fast, noop); err != nil {
		t.Fatalf("another repo's mirror waited on the slow clone: %v", err)
	}

	close(gate.release)
	released = true
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("waiting session: %v", err)
		}
	case <-time.After(acquireTimeout):
		t.Fatal("the waiting session never got the mirror")
	}
	if err := m.WithContext(noWait, slow, noop); err != nil {
		t.Fatalf("session after the clone: %v", err)
	}
	clones := run.clones(slow.GitRemoteURL)
	if len(clones) != 1 {
		t.Fatalf("slow mirror cloned %d times, want once", len(clones))
	}
	if got := clones[0].cmdOpts.Timeout; got != DefaultCloneTimeout {
		t.Errorf("first clone timeout = %v, want %v", got, DefaultCloneTimeout)
	}
	fetches := run.matching(func(argv []string) bool { return slices.Contains(argv, "fetch") })
	if len(fetches) == 0 {
		t.Fatal("no refresh ran")
	}
	for _, f := range fetches {
		if f.cmdOpts.Timeout != 0 {
			t.Errorf("refresh %v timeout = %v, want the ordinary default", f.argv, f.cmdOpts.Timeout)
		}
	}
}

// TestMirrorFailedFirstCloneBacksOffAndLogsOncePerEpisode: a failed first
// clone is not retried until its backoff (doubling per failure) has passed,
// a session that waited for a failing clone and sessions in between fail
// with ErrMirrorNotReady, the episode logs
// one warning however often it is retried, and the success that ends it logs
// one recovery.
func TestMirrorFailedFirstCloneBacksOffAndLogsOncePerEpisode(t *testing.T) {
	repo := hubstore.Repo{HubRepoID: "acme/widget", GitRemoteURL: "https://forge.example.com/acme/widget.git"}
	run := newCloneRunner()
	run.setFail(repo.GitRemoteURL, errors.New("timed out"))
	var logs bytes.Buffer
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := &Mirrors{
		Dir: t.TempDir(), Runner: run,
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		now: func() time.Time { return now },
	}
	t.Cleanup(m.waitClones)
	count := func(msg string) int { return strings.Count(logs.String(), msg) }
	notReady := func(when string) {
		t.Helper()
		for _, ctx := range []context.Context{context.Background(), NoCloneWait(context.Background())} {
			if err := m.WithContext(ctx, repo, noop); !errors.Is(err, ErrMirrorNotReady) {
				t.Fatalf("%s: err = %v, want ErrMirrorNotReady", when, err)
			}
		}
	}

	if err := m.With(repo, noop); !OnlyMirrorNotReady(err) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("first clone: err = %v, want ErrMirrorNotReady naming the clone failure", err)
	}
	notReady("within the first backoff")
	if n := len(run.clones(repo.GitRemoteURL)); n != 1 {
		t.Fatalf("clones within the backoff = %d, want 1", n)
	}

	now = now.Add(cloneBackoffBase + time.Second)
	if err := m.With(repo, noop); !OnlyMirrorNotReady(err) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("retry: err = %v, want ErrMirrorNotReady naming the clone failure", err)
	}
	now = now.Add(cloneBackoffBase + time.Second)
	notReady("within the doubled backoff")
	if n := len(run.clones(repo.GitRemoteURL)); n != 2 {
		t.Fatalf("clones after one retry = %d, want 2", n)
	}
	if n := count("first clone failed; backing off"); n != 1 {
		t.Fatalf("failure warnings = %d, want 1 for the episode\n%s", n, logs.String())
	}

	now = now.Add(cloneBackoffBase)
	run.setFail(repo.GitRemoteURL, nil)
	if err := m.With(repo, noop); err != nil {
		t.Fatalf("clone after the backoff: %v", err)
	}
	if err := m.WithContext(NoCloneWait(context.Background()), repo, noop); err != nil {
		t.Fatalf("session after recovery: %v", err)
	}
	if n := len(run.clones(repo.GitRemoteURL)); n != 3 {
		t.Fatalf("clones = %d, want 3", n)
	}
	if n := count("first clone recovered"); n != 1 {
		t.Fatalf("recovery logs = %d, want 1\n%s", n, logs.String())
	}
	if n := count("first clone failed; backing off"); n != 1 {
		t.Fatalf("failure warnings = %d, want still 1\n%s", n, logs.String())
	}
}

// TestCloseoutTickSkipsARepoWhoseMirrorIsStillCloning: a closeout tick does
// not wait on one repository's slow first clone; the repositories after it
// are closed out in the same tick and the slow one is not an error.
func TestCloseoutTickSkipsARepoWhoseMirrorIsStillCloning(t *testing.T) {
	h := newHub(t)
	slow := hubstore.Repo{HubRepoID: "org/aaa-slow", GitRemoteURL: "https://forge.example.com/org/aaa-slow.git", UpdatedAt: h.now}
	ctx := context.Background()
	if err := h.store.UpsertRepo(ctx, slow); err != nil {
		t.Fatal(err)
	}
	if err := h.store.PutDrain(ctx, hubstore.Drain{HubRepoID: slow.HubRepoID, BeadID: epic, Kind: "epic", SetAt: h.now}); err != nil {
		t.Fatal(err)
	}
	run := newCloneRunner()
	run.real = true
	// The slow clone fails once released, so it never reaches the network.
	run.setFail(slow.GitRemoteURL, errors.New("clone cancelled by the test"))
	gate := run.gate(slow.GitRemoteURL)
	m := &Mirrors{Dir: h.mirrors, Runner: run}
	t.Cleanup(m.waitClones)
	t.Cleanup(func() { close(gate.release) })
	if err := m.With(hubstore.Repo{HubRepoID: repoID, GitRemoteURL: h.upstream}, noop); err != nil {
		t.Fatalf("warming the ready repo's mirror: %v", err)
	}
	r := New(Options{
		Store:   h.store,
		Mirrors: m,
		Beads:   func(hubstore.Repo) (beads.Client, error) { return h.beads, nil },
		Forge:   func(hubstore.Repo, string) (forge.Forge, error) { return h.forge, nil },
		ReleaseResolver: func(hubstore.Repo, []string) (lifecycleconfig.Release, error) {
			return h.release, nil
		},
		Publisher: h.pub,
		Now:       func() time.Time { return h.now },
	})

	done := make(chan error, 1)
	go func() { done <- r.Tick(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
	case <-time.After(acquireTimeout):
		t.Fatal("the tick waited on the slow repo's first clone")
	}
	select {
	case <-gate.started:
	case <-time.After(acquireTimeout):
		t.Fatal("the slow repo's first clone was never started")
	}
	if len(h.forge.Created) != 1 || h.forge.Created[0].Head != branch {
		t.Fatalf("created PRs = %+v, want the ready repo's integration PR", h.forge.Created)
	}
}
