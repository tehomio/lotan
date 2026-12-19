package update

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// The start reconcile covers rendered adapters, not just the raw payload.
func TestReleaseWatchReconcileRestoresRenderedAdapter(t *testing.T) {
	const rel = ".agents/agents/architect.md"
	for name, damage := range map[string]func(string) error{
		"missing": os.Remove,
		"modified": func(p string) error {
			return os.WriteFile(p, []byte(adapters.GeneratedMarker+"\nlocal edit\n"), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			tg := install.Target{Scope: install.ScopeRepo, Root: repo}
			installPayload(t, tg)
			p := filepath.Join(repo, filepath.FromSlash(rel))
			want := readString(t, p)
			if err := damage(p); err != nil {
				t.Fatal(err)
			}
			var log, notes []string
			w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
			w.req.Targets = []install.Target{tg}
			w.Poll()
			if got := readString(t, p); got != want {
				t.Fatalf("%s not restored: %q", rel, got)
			}
		})
	}
}

// The start reconcile never overwrites a user-authored file (no generated
// marker) sitting at a rendered adapter path: it is refused and left in place.
func TestReleaseWatchReconcileLeavesUserAuthoredAdapter(t *testing.T) {
	const rel = ".agents/agents/architect.md"
	const mine = "my own architect agent\n"
	repo := t.TempDir()
	tg := install.Target{Scope: install.ScopeRepo, Root: repo}
	installPayload(t, tg)
	p := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.WriteFile(p, []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{tg}
	w.Poll()
	if got := readString(t, p); got != mine {
		t.Fatalf("%s overwritten: %q", rel, got)
	}
}

// The user-scope start reconcile restores the harness bundle at its harness
// destination, not under the scope root: a damaged or deleted extension file
// comes back in tg.Harness.
func TestReleaseWatchReconcileRestoresHarnessEntry(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"missing":  os.Remove,
		"modified": func(p string) error { return os.WriteFile(p, []byte("local edit"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			isolateHome(t)
			isolateState(t)
			repo := t.TempDir()
			tg := install.Target{Scope: install.ScopeUser, Root: repo, Harness: testHarness(t)}
			var bundle archive.Entry
			for _, e := range installPayload(t, tg) {
				if e.Path == harnessBundlePath {
					bundle = e
					break
				}
			}
			if bundle.Path == "" {
				t.Fatal("payload holds no harness entry")
			}
			p := tg.Path(bundle.Path)
			if !strings.HasPrefix(p, tg.Harness.Pi+string(filepath.Separator)) {
				t.Fatalf("harness entry %s maps to %s, want under %s", bundle.Path, p, tg.Harness.Pi)
			}
			if err := damage(p); err != nil {
				t.Fatal(err)
			}
			var log, notes []string
			w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
			w.req.Targets = []install.Target{tg}
			w.Poll()
			if got := readString(t, p); got != string(bundle.Content) {
				t.Fatalf("%s not restored at %s", bundle.Path, p)
			}
			if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(bundle.Path))); !os.IsNotExist(err) {
				t.Fatalf("harness entry written under the scope root: %v", err)
			}
		})
	}
}

// testHarness gives a test its own harness user directory, outside every scope root and never
// the real ~/.pi: Home is a fresh symlink-resolved temp dir and Pi is <Home>/.pi/agent.
func testHarness(t *testing.T) install.HarnessDirs {
	t.Helper()
	h, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return install.HarnessDirs{Pi: filepath.Join(h, ".pi", "agent"), Gemini: filepath.Join(h, ".gemini", "config"), Home: h}
}

// installPayload writes tg's expected set (install.ExpectedEntries: for a repo
// target the payload less harness entries plus rendered adapters; for a user
// target the payload) at tg's destinations and returns the payload entries a
// caller may pick victims from: the payload less harness entries for a repo
// target, the whole payload for a user target. A victim is located with
// tg.Path.
func installPayload(t *testing.T, tg install.Target) []archive.Entry {
	t.Helper()
	entries, err := install.ExpectedEntries(tg)
	if err != nil || len(entries) < 2 {
		t.Fatalf("expected entries: %d, %v", len(entries), err)
	}
	for _, e := range entries {
		writeAt(t, tg, e)
	}
	real, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if tg.Scope == install.ScopeUser {
		// The user scope also carries the private skill wrapper written above.
		return entries
	}
	return slices.DeleteFunc(slices.Clone(real), func(e archive.Entry) bool { return install.IsHarnessPath(e.Path) })
}

// writeAt writes e at its destination under tg (t.Fatal when the target cannot place it).
func writeAt(t *testing.T, tg install.Target, e archive.Entry) {
	t.Helper()
	p := tg.Path(e.Path)
	if p == "" {
		t.Fatalf("no destination for %s: target has no harness directory", e.Path)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, e.Content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// The watch reconciles several targets with a per-target entry set: the repo
// target gets its rendered adapters back, the user target (a populated home
// whose payload is installed, so the old single list WOULD write
// .pi/.agents there) gets the payload alone.
func TestReleaseWatchRendersAdaptersIntoRepoTargetOnly(t *testing.T) {
	const adapter = ".agents/agents/architect.md"
	repo, home := t.TempDir(), t.TempDir()
	repoT := install.Target{Scope: install.ScopeRepo, Root: repo}
	userT := install.Target{Scope: install.ScopeUser, Root: home, Harness: testHarness(t)}
	installPayload(t, repoT)
	installPayload(t, userT)
	repoAdapter := filepath.Join(repo, filepath.FromSlash(adapter))
	want := readString(t, repoAdapter)
	if err := os.Remove(repoAdapter); err != nil {
		t.Fatal(err)
	}
	userPayloadFile := filepath.Join(home, ".lotan", "personas", "architect.md")
	userWant := readString(t, userPayloadFile)
	if err := os.WriteFile(userPayloadFile, []byte("local edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{userT, repoT}
	w.Poll()
	if got := readString(t, repoAdapter); got != want {
		t.Fatalf("repo adapter not restored: %q", got)
	}
	if got := readString(t, userPayloadFile); got != userWant {
		t.Fatalf("user payload not reconciled: %q", got)
	}
	for _, rel := range []string{".pi", ".agents"} {
		if _, err := os.Lstat(filepath.Join(home, rel)); !os.IsNotExist(err) {
			t.Fatalf("user scope got %s: %v", rel, err)
		}
	}
}

// bundleOf returns the payload's one harness entry.
func bundleOf(t *testing.T) archive.Entry {
	t.Helper()
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if install.IsHarnessPath(e.Path) {
			return e
		}
	}
	t.Fatal("payload holds no harness entry")
	return archive.Entry{}
}

// capturingWatch is a start-up watch over tg whose reconcile reports are kept.
func capturingWatch(t *testing.T, tg install.Target) (*ReleaseWatch, *[]install.ReconcileReport, *[]string) {
	t.Helper()
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{tg}
	var reps []install.ReconcileReport
	real := w.reconcile
	w.reconcile = func(tg install.Target, es []archive.Entry) (install.ReconcileReport, error) {
		r, err := real(tg, es)
		reps = append(reps, r)
		return r, err
	}
	return w, &reps, &notes
}

func TestReleaseWatchRepoScopeReconcileLeavesDeletedHarnessBundleAbsent(t *testing.T) {
	isolateHome(t)
	isolateState(t)
	repoT := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	es, err := install.ExpectedEntries(repoT)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		writeAt(t, repoT, e)
	}
	victim := repoT.Path(".lotan/personas/architect.md")
	if err := os.WriteFile(victim, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHarness(t)
	userT := install.Target{Scope: install.ScopeUser, Root: t.TempDir(), Harness: h}
	if userT.Path(bundleOf(t).Path) == "" {
		t.Fatal("fixture: bundle has no destination")
	}
	w, reps, notes := capturingWatch(t, repoT)
	w.Poll()
	if len(*reps) != 1 {
		t.Fatalf("repo reconcile ran %d times", len(*reps))
	}
	for _, p := range (*reps)[0].Written {
		if install.IsHarnessPath(p) {
			t.Errorf("repo reconcile wrote harness path %s", p)
		}
	}
	for _, r := range (*reps)[0].Refused {
		if install.IsHarnessPath(r.Path) {
			t.Errorf("repo reconcile refused harness path %s", r.Path)
		}
	}
	for _, n := range *notes {
		if strings.Contains(n, ".lotan/harness/") {
			t.Errorf("note names a harness path: %s", n)
		}
	}
	if _, err := os.Lstat(userT.Path(bundleOf(t).Path)); !os.IsNotExist(err) {
		t.Fatalf("bundle appeared: %v", err)
	}
}

func TestReleaseWatchUserScopeReconcileRestoresDeletedHarnessBundle(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"missing":  os.Remove,
		"modified": func(p string) error { return os.WriteFile(p, []byte("local edit"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			isolateHome(t)
			isolateState(t)
			userT := install.Target{Scope: install.ScopeUser, Root: t.TempDir(), Harness: testHarness(t)}
			es, err := install.ExpectedEntries(userT)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range es {
				writeAt(t, userT, e)
			}
			bundle := bundleOf(t)
			p := userT.Path(bundle.Path)
			if err := damage(p); err != nil {
				t.Fatal(err)
			}
			w, reps, _ := capturingWatch(t, userT)
			w.Poll()
			if len(*reps) != 1 {
				t.Fatalf("reconcile ran %d times", len(*reps))
			}
			if got := readString(t, p); got != string(bundle.Content) {
				t.Fatalf("bundle not restored: %q", got)
			}
		})
	}
}

// In a git checkout the start reconcile publishes the repo scope instead of
// writing it: a publish kept on a local branch records nothing and is retried
// at the next hourly check, which (now online) opens the pull request.
func TestReleaseWatchPublishesRepoScopeAndRetriesLocalBranch(t *testing.T) {
	tg, _, rel, _ := publishRepo(t, true)
	gh := fakeGH(t)
	ghSet(t, gh, "auth", "1")
	var log, notes []string
	w, clock := newWatch(&log, func(Request) (Result, error) { return Result{From: "1.2.0", To: "1.2.0"}, nil }, &notes)
	w.req.Targets = []install.Target{tg}
	w.Poll()
	if len(notes) != 1 || !strings.Contains(notes[0], "not published") || !strings.Contains(notes[0], "gh pr create") {
		t.Fatalf("notes = %v", notes)
	}
	if got := recorded(t, tg); got != "" {
		t.Fatalf("unpublished update recorded %q", got)
	}
	if got := readString(t, tg.Path(rel)); got != "stale\n" {
		t.Fatalf("primary asset rewritten: %q", got)
	}
	w.Poll() // before the next check: no retry
	if len(notes) != 1 {
		t.Fatalf("retried early: %v", notes)
	}
	ghSet(t, gh, "auth", "0")
	*clock = clock.Add(WatchInterval)
	w.Poll()
	if len(notes) != 2 || !strings.Contains(notes[1], fakePRURL) || !strings.Contains(notes[1], "auto-merge requested") {
		t.Fatalf("notes = %v", notes)
	}
	if got := recorded(t, tg); got != "1.2.0" {
		t.Fatalf("record %q", got)
	}
	if s := gitIn(t, tg.Root, "status", "--porcelain"); s != "" {
		t.Fatalf("primary checkout dirtied:\n%s", s)
	}
}
