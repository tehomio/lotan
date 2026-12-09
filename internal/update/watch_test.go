package update

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/reload"
)

type fakeSource struct {
	log *[]string
	on  func()
	dec reload.Decision
}

func (f *fakeSource) Poll() reload.Decision {
	*f.log = append(*f.log, "source")
	if f.on != nil {
		f.on()
	}
	return f.dec
}

func newWatch(log *[]string, apply func(Request) (Result, error), notes *[]string) (*ReleaseWatch, *time.Time) {
	clock := time.Unix(1000, 0)
	w := NewReleaseWatch(&fakeSource{log: log}, Request{Current: "1.2.0"}, func(s string) { *notes = append(*notes, s) })
	w.now = func() time.Time { return clock }
	w.apply = func(r Request) (Result, error) { *log = append(*log, "apply"); return apply(r) }
	return w, &clock
}

func TestReleaseWatchCadenceAndDedupe(t *testing.T) {
	var log, notes []string
	var errNow = errors.New("e1")
	w, clock := newWatch(&log, func(Request) (Result, error) { return Result{}, errNow }, &notes)

	w.Poll()
	w.Poll()
	if strings.Join(log, ",") != "apply,source,source" {
		t.Fatalf("log = %v", log)
	}
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if len(notes) != 1 {
		t.Fatalf("same error notified: %v", notes)
	}
	errNow = errors.New("e2")
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if len(notes) != 2 {
		t.Fatalf("notes = %v", notes)
	}
	errNow = nil
	*clock = clock.Add(WatchInterval)
	w.Poll() // current: resets
	errNow = errors.New("e2")
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if len(notes) != 3 {
		t.Fatalf("notes after reset = %v", notes)
	}
	if WatchInterval != time.Hour {
		t.Error("interval")
	}
}

func TestReleaseWatchPassesThroughSourceDecision(t *testing.T) {
	var log, notes []string
	want := reload.Decision{Restart: true, Refused: "1.9.9"}
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{}, errors.New("x") }, &notes)
	w.source = &fakeSource{log: &log, dec: want}
	if d := w.Poll(); d != want {
		t.Fatalf("decision = %+v, want %+v", d, want)
	}
	// A swap does not make the watch restart by itself: only the source decides.
	w2, _ := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Swapped: true}, nil
	}, &notes)
	if d := w2.Poll(); d.Restart || d.Refused != "" {
		t.Fatalf("watch returned its own decision: %+v", d)
	}
}

func TestReleaseWatchSwapNotifiesAndAdvances(t *testing.T) {
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true}, nil
	}, &notes)
	if d := w.Poll(); d != (reload.Decision{}) {
		t.Fatalf("decision = %+v", d)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "swapped shachar 1.2.0 -> 1.3.0") {
		t.Fatalf("notes = %v", notes)
	}
	if w.Request().Current != "1.3.0" {
		t.Errorf("current = %s", w.Request().Current)
	}
}

func TestReleaseWatchAssetFailureMessage(t *testing.T) {
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true, Assets: []AssetRun{
			{Target: install.Target{Scope: install.ScopeUser}, ExitCode: 1, Stderr: "a\nboom\n\n"}}}, nil
	}, &notes)
	w.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "user: exit 1: boom") || !strings.Contains(notes[0], "update --assets-only") {
		t.Fatalf("notes = %v", notes)
	}
}

func TestReleaseWatchNilNotifyAndSource(t *testing.T) {
	w := NewReleaseWatch(nil, Request{Current: "1.2.0"}, nil)
	w.apply = func(Request) (Result, error) { return Result{}, errors.New("x") }
	if d := w.Poll(); d != (reload.Decision{}) {
		t.Fatal(d)
	}
}

func TestReleaseWatchSwapsBeforeDelegatePoll(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script("1.3.0", "")
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: cand}
	var log, notes []string
	var seen string
	want := reload.Decision{Restart: true}
	src := &fakeSource{log: &log, dec: want, on: func() { b, _ := os.ReadFile(exe); seen = string(b) }}
	w := NewReleaseWatch(src, Request{Current: "1.2.0", Exe: exe, Runner: s}, func(m string) { notes = append(notes, m) })
	if d := w.Poll(); d != want {
		t.Fatalf("decision = %+v, want %+v", d, want)
	}
	if seen != cand {
		t.Fatalf("delegate saw %q", seen)
	}
	if len(notes) != 1 || w.Request().Current != "1.3.0" {
		t.Fatalf("notes %v current %s", notes, w.Request().Current)
	}
}

// countReconciles wraps w.reconcile and returns the number of calls so far.
func countReconciles(w *ReleaseWatch) *int {
	n := 0
	real := w.reconcile
	w.reconcile = func(tg install.Target, es []archive.Entry) (install.ReconcileReport, error) {
		n++
		return real(tg, es)
	}
	return &n
}

func readString(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReleaseWatchReconcilesOwnTargetsOnceWhenNotSwapped(t *testing.T) {
	outcomes := map[string]func(Request) (Result, error){
		"current": func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil },
		"error":   func(Request) (Result, error) { return Result{From: "1.2.0"}, errors.New("gh down") },
	}
	for name, apply := range outcomes {
		t.Run(name, func(t *testing.T) {
			repo, home := t.TempDir(), t.TempDir()
			h := testHarness(t)
			repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
			userT := install.Target{Scope: install.ScopeUser, Root: home, Harness: h}
			entries := installPayload(t, repoT)
			missing, modified := entries[0], entries[len(entries)-1]
			missingPath := repoT.Path(missing.Path)
			modifiedPath := repoT.Path(modified.Path)
			if err := os.Remove(missingPath); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modifiedPath, []byte("local edit"), 0o644); err != nil {
				t.Fatal(err)
			}
			var log, notes []string
			w, clock := newWatch(&log, apply, &notes)
			w.req.Targets = []install.Target{repoT, userT}
			calls := countReconciles(w)

			w.Poll()
			if *calls != 2 {
				t.Fatalf("reconciles after first poll = %d, want 2 (one per target)", *calls)
			}
			if readString(t, missingPath) != string(missing.Content) || readString(t, modifiedPath) != string(modified.Content) {
				t.Fatal("missing/modified entry not restored")
			}
			if ents, _ := os.ReadDir(home); len(ents) != 0 {
				t.Fatalf("not-installed user scope was written: %v", ents)
			}
			var hit int
			for _, n := range notes {
				if strings.Contains(n, "repo scope") && strings.Contains(n, "2 written, 0 refused") {
					hit++
				}
				if strings.Contains(n, "user scope") {
					t.Errorf("not-installed scope notified: %q", n)
				}
			}
			if hit != 1 {
				t.Fatalf("notes = %v", notes)
			}

			// A later local edit survives later polls and later hourly checks.
			if err := os.WriteFile(modifiedPath, []byte("deliberate"), 0o644); err != nil {
				t.Fatal(err)
			}
			w.Poll()
			*clock = clock.Add(WatchInterval)
			w.Poll()
			*clock = clock.Add(WatchInterval)
			w.Poll()
			if *calls != 2 || readString(t, modifiedPath) != "deliberate" {
				t.Fatalf("reconciled again: calls %d", *calls)
			}
		})
	}
}

func TestReleaseWatchReconcileQuietWhenClean(t *testing.T) {
	repo := t.TempDir()
	h := testHarness(t)
	repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
	installPayload(t, repoT)
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{repoT, {Scope: install.ScopeUser, Root: t.TempDir(), Harness: h}}
	calls := countReconciles(w)
	w.Poll()
	if *calls != 2 || len(notes) != 0 {
		t.Fatalf("calls %d notes %v", *calls, notes)
	}
}

func TestReleaseWatchReconcileNotifiesRefusal(t *testing.T) {
	repo := t.TempDir()
	repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
	entries := installPayload(t, repoT)
	victim := repoT.Path(entries[0].Path)
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(victim, 0o755); err != nil { // a directory where a file belongs: refused, root or not
		t.Fatal(err)
	}
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{repoT}
	w.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "0 written, 1 refused") || !strings.Contains(notes[0], entries[0].Path) {
		t.Fatalf("notes = %v", notes)
	}
	if fi, err := os.Lstat(victim); err != nil || !fi.IsDir() {
		t.Fatalf("refused entry was touched: %v %v", fi, err)
	}
}

func TestReleaseWatchReconcileFailuresNotify(t *testing.T) {
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{}, nil }, &notes)
	w.req.Targets = []install.Target{{Scope: install.ScopeRepo, Root: "/r"}}
	w.reconcile = func(install.Target, []archive.Entry) (install.ReconcileReport, error) {
		return install.ReconcileReport{}, errors.New("disk \x1b[2Jgone")
	}
	w.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "repo scope (/r)") || !strings.Contains(notes[0], "disk [2Jgone") ||
		strings.Contains(notes[0], "\x1b") {
		t.Fatalf("notes = %q", notes)
	}

	notes = nil
	w2, _ := newWatch(&log, func(Request) (Result, error) { return Result{}, nil }, &notes)
	w2.req.Targets = []install.Target{{Scope: install.ScopeRepo, Root: "/r"}}
	w2.entries = func(install.Target) ([]archive.Entry, error) { return nil, errors.New("bad payload") }
	w2.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "bad payload") {
		t.Fatalf("notes = %v", notes)
	}
}

func TestReleaseWatchNoInProcessReconcileAfterSwapOrBeforeRestart(t *testing.T) {
	var log, notes []string
	w, clock := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true}, nil
	}, &notes)
	w.req.Targets = []install.Target{{Scope: install.ScopeRepo, Root: t.TempDir()}}
	calls := countReconciles(w)
	w.Poll()
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if *calls != 0 {
		t.Fatalf("this image's (stale) payload was reconciled after a swap: %d", *calls)
	}

	// Another process swapped the binary: the source restarts on this poll,
	// so the new image (not this one) reconciles.
	w2, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w2.req.Targets = []install.Target{{Scope: install.ScopeRepo, Root: t.TempDir()}}
	w2.source = &fakeSource{log: &log, dec: reload.Decision{Restart: true}}
	calls2 := countReconciles(w2)
	if d := w2.Poll(); !d.Restart || *calls2 != 0 {
		t.Fatalf("decision %+v reconciles %d", d, *calls2)
	}
}

func TestReleaseWatchNoInProcessReconcileAfterFailedChild(t *testing.T) {
	var log, notes []string
	w, clock := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true, Assets: []AssetRun{
			{Target: install.Target{Scope: install.ScopeRepo}, ExitCode: 2, Stderr: "boom\n"}}}, nil
	}, &notes)
	repo := t.TempDir()
	repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
	entries := installPayload(t, repoT)
	if err := os.Remove(repoT.Path(entries[0].Path)); err != nil {
		t.Fatal(err)
	}
	w.req.Targets = []install.Target{repoT}
	calls := countReconciles(w)
	w.Poll()
	w.Poll() // inside the interval: no check, and still no in-process reconcile
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if *calls != 0 {
		t.Fatalf("this image's (stale) payload was reconciled after a swap whose child failed: %d", *calls)
	}
	if len(notes) == 0 || !strings.Contains(notes[0], "if the binary watch accepts the new binary") ||
		!strings.Contains(notes[0], "otherwise run `shachar update --assets-only`") {
		t.Fatalf("notes = %v", notes)
	}
}

func swappedWith(runs ...AssetRun) func(Request) (Result, error) {
	return func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true, Assets: runs}, nil
	}
}

// A child that refused assets recorded the new release, so the restarted
// loop skips the scope: the message must not promise an automatic retry.
func TestReleaseWatchRefusedChildMessageNoRetryPromise(t *testing.T) {
	var log, notes []string
	w, _ := newWatch(&log, swappedWith(AssetRun{Target: install.Target{Scope: install.ScopeRepo}, ExitCode: 1, Stderr: "refused x\n"}), &notes)
	w.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "refused assets stay as they are until the obstruction is removed and `shachar update --assets-only` is run") {
		t.Fatalf("notes = %v", notes)
	}
	if strings.Contains(notes[0], "restarted loop retries") {
		t.Fatalf("refusal promised an automatic retry: %v", notes)
	}
}

// A hard failure (any other exit, or -1 could-not-run) recorded nothing, so
// the restarted loop retries — conditionally on the binary watch.
func TestReleaseWatchHardChildFailureMessageConditionalRetry(t *testing.T) {
	for _, code := range []int{2, -1} {
		var log, notes []string
		w, _ := newWatch(&log, swappedWith(AssetRun{Target: install.Target{Scope: install.ScopeUser}, ExitCode: code, Stderr: "boom"}), &notes)
		w.Poll()
		if len(notes) != 1 || !strings.Contains(notes[0], "if the binary watch accepts the new binary, the restarted loop retries it, otherwise run `shachar update --assets-only`") ||
			strings.Contains(notes[0], "refused assets stay") {
			t.Fatalf("exit %d: notes = %v", code, notes)
		}
	}
}

func TestReleaseWatchChildFailureMessageScrubbed(t *testing.T) {
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) {
		return Result{From: "1.2.0", To: "1.3.0", Exe: "/x", Swapped: true, Assets: []AssetRun{
			{Target: install.Target{Scope: install.ScopeRepo}, ExitCode: 1, Stderr: "x\n\x1b]0;evil\x07boom\n"}}}, nil
	}, &notes)
	w.Poll()
	if len(notes) != 1 || strings.ContainsAny(notes[0], "\x1b\x07") || !strings.Contains(notes[0], "]0;evilboom") {
		t.Fatalf("notes = %q", notes)
	}
}

func TestReleaseWatchReconcileNoteDoesNotBreakCheckDedupe(t *testing.T) {
	repo := t.TempDir()
	repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
	entries := installPayload(t, repoT)
	if err := os.Remove(repoT.Path(entries[0].Path)); err != nil {
		t.Fatal(err)
	}
	var log, notes []string
	w, clock := newWatch(&log, func(Request) (Result, error) { return Result{}, errors.New("gh down") }, &notes)
	w.req.Targets = []install.Target{repoT}
	w.Poll()
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if len(notes) != 2 || !strings.Contains(notes[0], "gh down") || !strings.Contains(notes[1], "1 written") {
		t.Fatalf("notes = %v", notes)
	}
}
