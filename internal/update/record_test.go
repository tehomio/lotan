package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
)

// TestMain keeps every record this package's tests write out of the real
// user state directory.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "shachar-update-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = os.Setenv("XDG_STATE_HOME", dir)
	_ = os.Setenv("PI_CODING_AGENT_DIR", "")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// isolateState gives the test its own record directory.
func isolateState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	return filepath.Join(dir, "lotan", "reconciled")
}

// TestRecordDirFollowsTheLegacyTreeUntilMigrated: an un-migrated host keeps
// using $XDG_STATE_HOME/shachar/reconciled; a lotan tree, once present, wins;
// a fresh host starts under lotan.
func TestRecordDirFollowsTheLegacyTreeUntilMigrated(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	legacy, lotan := filepath.Join(state, "shachar", "reconciled"), filepath.Join(state, "lotan", "reconciled")
	if d, err := RecordDir(); err != nil || d != lotan {
		t.Fatalf("fresh RecordDir = %q, %v; want %q", d, err, lotan)
	}
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if d, _ := RecordDir(); d != legacy {
		t.Fatalf("un-migrated RecordDir = %q, want %q", d, legacy)
	}
	if err := os.MkdirAll(lotan, 0o700); err != nil {
		t.Fatal(err)
	}
	if d, _ := RecordDir(); d != lotan {
		t.Fatalf("migrated RecordDir = %q, want %q", d, lotan)
	}
}

// recorded reads t's record straight off disk; "" when there is none.
func recorded(t *testing.T, tg install.Target) string {
	t.Helper()
	dir, err := RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, RecordName(tg)+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	var rec scopeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("record %q: %v", b, err)
	}
	return rec.Version
}

func mustRecord(t *testing.T, tg install.Target, v string) {
	t.Helper()
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileRecorded(tg, v, entries); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, tg); got != v {
		t.Fatalf("record = %q, want %q", got, v)
	}
}

// startWatch is a fresh loop image at version cur (a re-exec, config-only or
// not), with one repo target, whose check finds nothing newer.
func startWatch(t *testing.T, cur string, tg install.Target) (*ReleaseWatch, *int, *[]string) {
	t.Helper()
	var log, notes []string
	w, _ := newWatch(&log, func(Request) (Result, error) { return Result{From: cur, To: cur}, nil }, &notes)
	w.req.Current = cur
	w.req.Targets = []install.Target{tg}
	return w, countReconciles(w), &notes
}

// editedInstall installs the payload into a fresh repo scope and returns it
// with the path of one entry and a function that makes a local edit to it.
func editedInstall(t *testing.T) (install.Target, string, func()) {
	t.Helper()
	repo := t.TempDir()
	tg := install.Target{Scope: install.ScopeRepo, Root: repo}
	entries := installPayload(t, tg)
	p := tg.Path(entries[0].Path)
	return tg, p, func() {
		if err := os.WriteFile(p, []byte("deliberate local edit"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStartReconcileSkippedWhenSameReleaseRecorded(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	mustRecord(t, tg, "1.2.0")
	edit()
	// Two fresh images of the same release: a plain restart and a
	// config-layer-only re-exec look identical to the watch.
	for i := 0; i < 2; i++ {
		w, calls, notes := startWatch(t, "1.2.0", tg)
		w.Poll()
		if *calls != 0 || len(*notes) != 0 {
			t.Fatalf("start %d: reconciles %d notes %v", i, *calls, *notes)
		}
	}
	if readString(t, edited) != "deliberate local edit" {
		t.Fatal("local edit overwritten by a start of the same release")
	}
}

func TestStartReconcileRunsWhenRecordAbsentOrOlder(t *testing.T) {
	for _, prior := range []string{"", "1.1.0", "1.2.0-rc.1"} {
		t.Run("prior="+prior, func(t *testing.T) {
			isolateState(t)
			tg, edited, edit := editedInstall(t)
			if prior != "" {
				mustRecord(t, tg, prior)
			}
			edit()
			w, calls, notes := startWatch(t, "1.2.0", tg)
			w.Poll()
			if *calls != 1 || readString(t, edited) == "deliberate local edit" {
				t.Fatalf("not reconciled: calls %d", *calls)
			}
			if got := recorded(t, tg); got != "1.2.0" {
				t.Fatalf("record = %q, want 1.2.0", got)
			}
			if len(*notes) != 1 || !strings.Contains((*notes)[0], "1 written") {
				t.Fatalf("notes = %v", *notes)
			}
		})
	}
}

func TestStartReconcileNeverDowngrades(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	mustRecord(t, tg, "1.3.0")
	edit()
	w, calls, notes := startWatch(t, "1.2.0", tg)
	w.Poll()
	if *calls != 0 || len(*notes) != 0 || readString(t, edited) != "deliberate local edit" {
		t.Fatalf("older image wrote over a newer scope: calls %d notes %v", *calls, *notes)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record = %q, want 1.3.0", got)
	}
}

// An explicit CLI reconcile is not gated: an older binary's
// `update --assets-only` writes its own payload and records its own version
// over a newer record (a newer loop's next start brings the scope back up).
func TestExplicitReconcileFromOlderVersionOverwritesNewerRecord(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	mustRecord(t, tg, "1.3.0")
	edit()
	mustRecord(t, tg, "1.2.0")
	if readString(t, edited) == "deliberate local edit" {
		t.Fatal("explicit reconcile from an older version did not write its payload")
	}
	w, calls, _ := startWatch(t, "1.3.0", tg)
	w.Poll()
	if *calls != 1 || recorded(t, tg) != "1.3.0" {
		t.Fatalf("newer loop start did not bring the scope back up: calls %d record %q", *calls, recorded(t, tg))
	}
}

func TestStartReconcileTreatsJunkRecordAsAbsent(t *testing.T) {
	dir := isolateState(t)
	tg, _, edit := editedInstall(t)
	mustRecord(t, tg, "1.2.0")
	edit()
	for _, junk := range []string{"not json", `{"scope":"repo","root":"/elsewhere","version":"9.9.9"}`,
		`{"scope":"repo","root":"` + tg.Root + `","version":"dev"}`} {
		if err := os.WriteFile(filepath.Join(dir, RecordName(tg)+".json"), []byte(junk), 0o600); err != nil {
			t.Fatal(err)
		}
		w, calls, _ := startWatch(t, "1.2.0", tg)
		w.Poll()
		if *calls != 1 || recorded(t, tg) != "1.2.0" {
			t.Fatalf("junk %q: calls %d record %q", junk, *calls, recorded(t, tg))
		}
	}
}

func TestStartReconcileNotInstalledRecordsNothing(t *testing.T) {
	isolateState(t)
	tg := install.Target{Scope: install.ScopeUser, Root: t.TempDir()}
	w, calls, notes := startWatch(t, "1.2.0", tg)
	w.Poll()
	if *calls != 1 || len(*notes) != 0 || recorded(t, tg) != "" {
		t.Fatalf("calls %d notes %v record %q", *calls, *notes, recorded(t, tg))
	}
	if ents, _ := os.ReadDir(tg.Root); len(ents) != 0 {
		t.Fatalf("wrote into a not-installed scope: %v", ents)
	}
}

func TestDevBuildNeverRecords(t *testing.T) {
	dir := isolateState(t)
	tg, edited, edit := editedInstall(t)
	edit()
	entries, _ := install.ExpectedEntries(tg)
	rep, err := ReconcileRecorded(tg, "dev", entries)
	if err != nil || !rep.Installed || readString(t, edited) == "deliberate local edit" {
		t.Fatalf("dev reconcile: %+v %v", rep, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dev build touched the record dir: %v", err)
	}
	edit()
	w, calls, _ := startWatch(t, "dev", tg)
	w.Poll()
	if *calls != 0 || readString(t, edited) != "deliberate local edit" {
		t.Fatalf("dev image start-reconciled: %d", *calls)
	}
	// A dev-labelled record is never "newer": a release start reconciles.
	mustRecord(t, tg, "1.0.0")
	if _, err := ReconcileRecorded(tg, "dev", entries); err != nil || recorded(t, tg) != "1.0.0" {
		t.Fatalf("dev changed the record: %v %q", err, recorded(t, tg))
	}
}

func TestRecordLivesOutsideTheScopeAndVerifyIgnoresIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("XDG_STATE_HOME", "")
	tg := install.Target{Scope: install.ScopeUser, Root: home,
		Harness: install.HarnessDirs{Pi: filepath.Join(home, ".pi", "agent"), Gemini: filepath.Join(home, ".gemini", "config"), Home: home}}
	entries := installPayload(t, tg)
	mustRecord(t, tg, "1.2.0")
	dir, _ := RecordDir()
	if want := filepath.Join(home, ".local", "state", "lotan", "reconciled"); dir != want {
		t.Fatalf("RecordDir = %q, want %q", dir, want)
	}
	rep, err := install.Verify(tg, entries)
	if err != nil || !rep.Clean() {
		t.Fatalf("verify sees the record: %+v %v", rep.Counts(), err)
	}
	// Relative XDG_STATE_HOME is ignored per the XDG spec.
	t.Setenv("XDG_STATE_HOME", "rel")
	if d, _ := RecordDir(); d != dir {
		t.Fatalf("relative XDG_STATE_HOME honoured: %q", d)
	}
}

func TestRecordSharedAcrossSymlinkedRoots(t *testing.T) {
	isolateState(t)
	tg, edited, edit := editedInstall(t)
	link := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(tg.Root, link); err != nil {
		t.Fatal(err)
	}
	mustRecord(t, install.Target{Scope: install.ScopeRepo, Root: link}, "1.3.0")
	edit()
	w, calls, _ := startWatch(t, "1.2.0", tg)
	w.Poll()
	if *calls != 0 || readString(t, edited) != "deliberate local edit" {
		t.Fatalf("a second path to the same scope downgraded it: %d", *calls)
	}
}

func TestRecordRefusesSymlinks(t *testing.T) {
	dir := isolateState(t)
	tg, edited, edit := editedInstall(t)
	mustRecord(t, tg, "1.0.0")
	edit()
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(dir, RecordName(tg)+".json")
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, rec); err != nil {
		t.Fatal(err)
	}
	w, calls, notes := startWatch(t, "1.2.0", tg)
	w.Poll()
	if *calls != 0 || len(*notes) != 1 || !strings.Contains((*notes)[0], "failed") || readString(t, edited) != "deliberate local edit" {
		t.Fatalf("symlinked record: calls %d notes %v", *calls, *notes)
	}
	entries, _ := install.ExpectedEntries(tg)
	if _, err := ReconcileRecorded(tg, "1.2.0", entries); err != nil {
		t.Fatal(err) // rename replaces the link itself, never writing through it
	}
	if readString(t, outside) != "secret" {
		t.Fatal("wrote through a symlinked record")
	}
	if fi, err := os.Lstat(rec); err != nil || !fi.Mode().IsRegular() || recorded(t, tg) != "1.2.0" {
		t.Fatalf("record after rewrite: %v %v", fi, err)
	}

	// The record directory itself being a symlink is refused.
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := os.MkdirAll(filepath.Join(state, "shachar"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(state, "shachar", "reconciled")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconcileRecorded(tg, "1.2.0", entries); err == nil {
		t.Fatal("record dir symlink followed")
	}
}

func TestRecordConcurrentWritersNeverDowngradeOrCorrupt(t *testing.T) {
	dir := isolateState(t)
	tg, _, _ := editedInstall(t)
	entries, _ := install.ExpectedEntries(tg)
	versions := []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0"}
	var mu sync.Mutex
	var written []Version // the payload versions, in the order they hit the scope
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		v, _ := ParseVersion(versions[i%len(versions)])
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := reconcileIfBehind(tg, v, func() ([]archive.Entry, error) { return entries, nil },
				func(tg install.Target, _ []archive.Entry) (install.ReconcileReport, error) {
					mu.Lock()
					written = append(written, v)
					mu.Unlock()
					return install.ReconcileReport{Target: tg, Installed: true}, nil
				})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for i := 1; i < len(written); i++ {
		if Compare(written[i], written[i-1]) <= 0 {
			t.Fatalf("start reconcile wrote %s after %s", written[i], written[i-1])
		}
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("record = %q", got)
	}
	// Explicit CLI reconciles race too: the record is always one whole version.
	for i := 0; i < 16; i++ {
		v := versions[i%len(versions)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ReconcileRecorded(tg, v, entries); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := recorded(t, tg); !strings.HasPrefix(got, "1.") {
		t.Fatalf("record = %q", got)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp residue %s", e.Name())
		}
	}
}

func TestInstallRecordedRecordsReleaseOnBareScope(t *testing.T) {
	isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	if ents, _ := os.ReadDir(tg.Root); len(ents) != 0 {
		t.Fatalf("root not bare: %v", ents)
	}
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InstallRecorded(tg, "1.3.0", entries)
	if err != nil || !rep.Installed || !rep.After.Clean() {
		t.Fatalf("install: %+v %v", rep, err)
	}
	if got := recorded(t, tg); got != "1.3.0" {
		t.Fatalf("recorded %q, want 1.3.0", got)
	}
}

func TestInstallRecordedDevBuildRecordsNothing(t *testing.T) {
	dir := isolateState(t)
	tg := install.Target{Scope: install.ScopeRepo, Root: t.TempDir()}
	if ents, _ := os.ReadDir(tg.Root); len(ents) != 0 {
		t.Fatalf("root not bare: %v", ents)
	}
	entries, err := install.ExpectedEntries(tg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := InstallRecorded(tg, "dev", entries)
	if err != nil || !rep.Installed || !rep.After.Clean() {
		t.Fatalf("install: %+v %v", rep, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dev build touched the record dir: %v", err)
	}
}
