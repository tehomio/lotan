package herdr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fixedNow is the clock the lifetime tests pin a store to.
var fixedNow = time.Unix(1_800_000_000, 0)

// testCreatedAt is the created_at fr and fixtureNow stamp: the test binary's
// start, so every record they build is live (for FreshRootMaxAge) and equal
// across calls.
var testCreatedAt = time.Now().Unix()

// fr builds a record stamped testCreatedAt.
func fr(server, ws, tab, pane string) freshRoot {
	return freshRoot{Server: server, WorkspaceID: ws, TabID: tab, PaneID: pane, CreatedAt: testCreatedAt}
}

// fixtureNow substitutes testCreatedAt for every NOW in body, so a
// hand-written state file holds live records equal to fr's.
func fixtureNow(body string) string {
	return strings.ReplaceAll(body, "NOW", fmt.Sprint(testCreatedAt))
}

func upsertOne(t *testing.T, s *freshStore, r freshRoot) {
	t.Helper()
	err := s.update(func(roots []freshRoot) ([]freshRoot, bool, error) {
		return upsertFreshRoot(roots, r), true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFreshStoreDisabledAndNoIO(t *testing.T) {
	if newFreshStore("") != nil {
		t.Fatal("empty dir must disable the store")
	}
	dir := t.TempDir()
	if newFreshStore(dir) == nil {
		t.Fatal("store nil")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("newFreshStore did IO: %v", entries)
	}
}

func TestFreshStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	want := fr("session:s", "w1", "w1:t2", "w1:p2")
	upsertOne(t, s, want)
	got, err := s.read()
	if err != nil || !reflect.DeepEqual(got, []freshRoot{want}) {
		t.Fatalf("read = %v, %v", got, err)
	}
	path := filepath.Join(dir, FreshStateFilename)
	data, _ := os.ReadFile(path)
	var doc freshFile
	if err := json.Unmarshal(data, &doc); err != nil || doc.Version != 2 || len(doc.Roots) != 1 {
		t.Fatalf("doc = %s, %v", data, err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, FreshLockFilename)); err != nil {
		t.Fatal(err)
	}
}

func TestFreshStoreMissingFile(t *testing.T) {
	got, err := newFreshStore(t.TempDir()).read()
	if err != nil || len(got) != 0 {
		t.Fatalf("read = %v, %v", got, err)
	}
}

func TestFreshStoreBadFilesReadEmpty(t *testing.T) {
	good := fixtureNow(`{"version":2,"roots":[{"server":"a","workspace_id":"b","tab_id":"c","pane_id":"d","created_at":NOW}]}`)
	cases := map[string]string{
		"malformed": `{not json`,
		"trailing":  good + ` {}`,
		"version1":  fixtureNow(`{"version":1,"roots":[{"server":"a","workspace_id":"b","tab_id":"c","pane_id":"d","created_at":NOW}]}`),
		"version3":  fixtureNow(`{"version":3,"roots":[{"server":"a","workspace_id":"b","tab_id":"c","pane_id":"d","created_at":NOW}]}`),
		"oversize":  good + strings.Repeat(" ", 1<<20),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := newFreshStore(dir)
			path := filepath.Join(dir, FreshStateFilename)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := s.read()
			if err != nil || len(got) != 0 {
				t.Fatalf("read = %v, %v", got, err)
			}
			upsertOne(t, s, fr("s", "w", "t", "p"))
			data, _ := os.ReadFile(path)
			var doc freshFile
			if err := json.Unmarshal(data, &doc); err != nil || doc.Version != 2 || len(doc.Roots) != 1 {
				t.Fatalf("not overwritten: %s", data)
			}
		})
	}
}

func TestFreshStoreDropsIncompleteRecords(t *testing.T) {
	dir := t.TempDir()
	body := fixtureNow(`{"version":2,"roots":[
{"server":"s","workspace_id":"w","tab_id":"t1","pane_id":"p1","created_at":NOW},
{"server":"","workspace_id":"w","tab_id":"t","pane_id":"p","created_at":NOW},
{"server":"s","workspace_id":"","tab_id":"t","pane_id":"p","created_at":NOW},
{"server":"s","workspace_id":"w","tab_id":"","pane_id":"p","created_at":NOW},
{"server":"s","workspace_id":"w","tab_id":"t","pane_id":"","created_at":NOW},
{"server":"s","workspace_id":"w","tab_id":"t2","pane_id":"p2","created_at":NOW}]}`)
	if err := os.WriteFile(filepath.Join(dir, FreshStateFilename), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := newFreshStore(dir).read()
	want := []freshRoot{fr("s", "w", "t1", "p1"), fr("s", "w", "t2", "p2")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("read = %v, %v", got, err)
	}
}

func TestUpsertReplacesSameServerTab(t *testing.T) {
	roots := upsertFreshRoot(nil, fr("s", "w", "t", "p1"))
	roots = upsertFreshRoot(roots, fr("s", "w", "t", "p2"))
	if len(roots) != 1 || roots[0].PaneID != "p2" {
		t.Fatalf("roots = %v", roots)
	}
	roots = upsertFreshRoot(roots, fr("other", "w", "t", "p3"))
	if len(roots) != 2 {
		t.Fatalf("roots = %v", roots)
	}
}

func TestUpsertCapDropsOldestAndKeepsInput(t *testing.T) {
	var roots []freshRoot
	for i := 0; i <= maxFreshRoots; i++ {
		before := append([]freshRoot(nil), roots...)
		roots = upsertFreshRoot(roots, fr("s", "w", fmt.Sprintf("t%d", i), "p"))
		if i > 0 && i < maxFreshRoots && len(roots) != len(before)+1 {
			t.Fatalf("len = %d", len(roots))
		}
	}
	if len(roots) != maxFreshRoots {
		t.Fatalf("len = %d", len(roots))
	}
	if roots[0].TabID != "t1" {
		t.Fatalf("first = %v", roots[0])
	}
	in := []freshRoot{fr("s", "w", "a", "p"), fr("s", "w", "b", "p")}
	snapshot := append([]freshRoot(nil), in...)
	_ = upsertFreshRoot(in, fr("s", "w", "a", "q"))
	if !reflect.DeepEqual(in, snapshot) {
		t.Fatalf("input mutated: %v", in)
	}
}

func TestRemoveAndFind(t *testing.T) {
	roots := []freshRoot{fr("s", "w", "t1", "p1"), fr("s", "w", "t2", "p2"), fr("o", "w", "t1", "p3")}
	got := removeFreshRoot(roots, "s", "t1")
	want := []freshRoot{fr("s", "w", "t2", "p2"), fr("o", "w", "t1", "p3")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if len(roots) != 3 {
		t.Fatal("input mutated")
	}
	dup := []freshRoot{fr("s", "w", "t", "p1"), fr("s", "w", "t", "p2")}
	if r, ok := findFreshRoot(dup, "s", "t"); !ok || r.PaneID != "p2" {
		t.Fatalf("find must return the last match, got %v %v", r, ok)
	}
	if r, ok := findFreshRoot(roots, "o", "t1"); !ok || r.PaneID != "p3" {
		t.Fatalf("find = %v %v", r, ok)
	}
	if _, ok := findFreshRoot(roots, "s", "t9"); ok {
		t.Fatal("found nonexistent")
	}
}

func TestUpdateErrorAndNoWrite(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	path := filepath.Join(dir, FreshStateFilename)
	// no-write on absent file leaves it absent
	if err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		return []freshRoot{fr("x", "x", "x", "x")}, false, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file created: %v", err)
	}
	upsertOne(t, s, fr("s", "w", "t", "p"))
	before, _ := os.ReadFile(path)
	// no-write against an existing file leaves it byte-identical
	if err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		return []freshRoot{fr("x", "x", "x", "x")}, false, nil
	}); err != nil {
		t.Fatal(err)
	}
	if kept, _ := os.ReadFile(path); string(kept) != string(before) {
		t.Fatalf("write=false changed file: %s", kept)
	}
	sentinel := errors.New("boom")
	err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		return nil, true, sentinel
	})
	if err != sentinel {
		t.Fatalf("err = %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("file changed")
	}
}

func TestFreshStoreRejectsDirAndSymlink(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	path := filepath.Join(dir, FreshStateFilename)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.read(); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory state path err = %v, want not a regular file", err)
	}
	_ = os.Remove(path)
	target := filepath.Join(dir, "real.json")
	if err := os.WriteFile(target, []byte(`{"version":2,"roots":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.read(); err == nil {
		t.Fatal("symlink state path must error")
	}
}

func TestFreshStoreConcurrentUpdates(t *testing.T) {
	s := newFreshStore(t.TempDir())
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.update(func(roots []freshRoot) ([]freshRoot, bool, error) {
				return upsertFreshRoot(roots, fr("s", "w", fmt.Sprintf("t%d", i), "p")), true, nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.read()
	if err != nil || len(got) != n {
		t.Fatalf("read = %d records, %v", len(got), err)
	}
}

func TestFreshStoreUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := newFreshStore(dir).update(func(r []freshRoot) ([]freshRoot, bool, error) {
		return upsertFreshRoot(r, fr("s", "w", "t", "p")), true, nil
	})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestFreshStoreEmptyUpdateWritesEmptyArray(t *testing.T) {
	for name, next := range map[string][]freshRoot{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s := newFreshStore(dir)
			upsertOne(t, s, fr("s", "w", "t", "p"))
			err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) { return next, true, nil })
			if err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(filepath.Join(dir, FreshStateFilename))
			if !strings.Contains(string(data), `"roots":[]`) {
				t.Fatalf("file = %s, want roots:[]", data)
			}
		})
	}
}

func TestFreshStoreDirUnderRegularFileErrors(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newFreshStore(filepath.Join(blocker, "sub"))
	called := false
	err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		called = true
		return upsertFreshRoot(r, fr("s", "w", "t", "p")), true, nil
	})
	if err == nil || called {
		t.Fatalf("err = %v, called = %v; want error before fn", err, called)
	}
	if _, err := s.read(); err == nil {
		t.Fatal("read must error")
	}
}

func TestFreshStoreLockPathIsDirErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, FreshLockFilename), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := newFreshStore(dir).read(); err == nil {
		t.Fatal("lock path directory must error")
	}
}

func TestFindFreshRootDistinguishesServer(t *testing.T) {
	roots := []freshRoot{fr("o", "w", "t1", "pX"), fr("s", "w", "t1", "p1")}
	if r, ok := findFreshRoot(roots, "s", "t1"); !ok || r.PaneID != "p1" {
		t.Fatalf("find(s,t1) = %v %v, want p1", r, ok)
	}
	if r, ok := findFreshRoot(roots, "o", "t1"); !ok || r.PaneID != "pX" {
		t.Fatalf("find(o,t1) = %v %v, want pX", r, ok)
	}
}

func TestFreshStoreFileExactlyMaxIsRead(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	body := fixtureNow(`{"version":2,"roots":[{"server":"s","workspace_id":"w","tab_id":"t","pane_id":"p","created_at":NOW}]}`)
	data := body + strings.Repeat(" ", freshFileMax-len(body))
	if len(data) != freshFileMax {
		t.Fatalf("fixture size %d", len(data))
	}
	if err := os.WriteFile(filepath.Join(dir, FreshStateFilename), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	if want := []freshRoot{fr("s", "w", "t", "p")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFreshStoreSaveFailureRemovesTemp(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	path := filepath.Join(dir, FreshStateFilename)
	err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		// A directory at the state path makes the final rename fail.
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return []freshRoot{fr("s", "w", "t", "p")}, true, nil
	})
	if err == nil {
		t.Fatal("update must error when rename fails")
	}
	tmps, _ := filepath.Glob(filepath.Join(dir, "."+FreshStateFilename+".tmp-*"))
	if len(tmps) != 0 {
		t.Fatalf("temp files left behind: %v", tmps)
	}
}

func TestFreshStoreLockPathSymlinkErrors(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	target := filepath.Join(dir, "real.lock")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, FreshLockFilename)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.lock(); err == nil {
		t.Fatal("lock through a symlink must error")
	}
	called := false
	err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		called = true
		return nil, false, nil
	})
	if err == nil || called {
		t.Fatalf("update err=%v called=%v, want error without calling fn", err, called)
	}
}

func TestRemoveFreshRootPane(t *testing.T) {
	in := []freshRoot{
		fr("a", "w1", "t1", "p1"),
		fr("b", "w1", "t1", "p1"),
		fr("a", "w1", "t2", "p2"),
		fr("a", "w2", "t3", "p1"),
	}
	orig := append([]freshRoot(nil), in...)
	got := removeFreshRootPane(in, "a", "p1")
	want := []freshRoot{fr("b", "w1", "t1", "p1"), fr("a", "w1", "t2", "p2")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !reflect.DeepEqual(in, orig) {
		t.Fatalf("input modified: %v", in)
	}
}

func TestFreshStoreFIFOAtStatePathErrorsWithoutHanging(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, FreshStateFilename), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := newFreshStore(dir).read()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO state path err = %v, want not a regular file", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("read blocked on a FIFO at the state path")
	}
}

func shortFreshLockWait(t *testing.T, wait time.Duration) {
	t.Helper()
	prevWait, prevPoll := freshLockWait, freshLockPoll
	freshLockWait, freshLockPoll = wait, time.Millisecond
	t.Cleanup(func() { freshLockWait, freshLockPoll = prevWait, prevPoll })
}

func holdFreshLock(t *testing.T, dir string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, FreshLockFilename), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = f.Close() }) }
	t.Cleanup(release)
	return release
}

func TestFreshStoreHeldLockTimesOut(t *testing.T) {
	shortFreshLockWait(t, 50*time.Millisecond)
	dir := t.TempDir()
	holdFreshLock(t, dir)
	s := newFreshStore(dir)
	start := time.Now()
	if _, err := s.read(); err == nil || !strings.Contains(err.Error(), "lock still held") {
		t.Fatalf("read err = %v, want lock still held", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("read took %s, want bounded by the lock wait", elapsed)
	}
	called := false
	err := s.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		called = true
		return r, false, nil
	})
	if err == nil || called {
		t.Fatalf("update err = %v, called = %v; want timeout before fn", err, called)
	}
}

func TestFreshStoreLockReleasedWithinWaitSucceeds(t *testing.T) {
	shortFreshLockWait(t, 5*time.Second)
	dir := t.TempDir()
	release := holdFreshLock(t, dir)
	time.AfterFunc(20*time.Millisecond, release)
	if _, err := newFreshStore(dir).read(); err != nil {
		t.Fatalf("read after release = %v, want nil", err)
	}
}

func TestFreshStoreDropsRecordsOutsideTheirLifetime(t *testing.T) {
	dir := t.TempDir()
	s := newFreshStore(dir)
	s.now = func() time.Time { return fixedNow }
	at := func(tab string, created time.Time) freshRoot {
		r := freshRoot{Server: "s", WorkspaceID: "w", TabID: tab, PaneID: "p"}
		if !created.IsZero() {
			r.CreatedAt = created.Unix()
		}
		return r
	}
	all := []freshRoot{
		at("young", fixedNow.Add(-FreshRootMaxAge+time.Second)),
		at("expired", fixedNow.Add(-FreshRootMaxAge)),
		at("ancient", fixedNow.Add(-72*time.Hour)),
		at("skewed", fixedNow.Add(freshClockSkew)),
		at("future", fixedNow.Add(freshClockSkew+time.Second)),
		at("unstamped", time.Time{}),
		at("now", fixedNow),
	}
	if err := s.update(func([]freshRoot) ([]freshRoot, bool, error) { return all, true, nil }); err != nil {
		t.Fatal(err)
	}
	got, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	want := []freshRoot{all[0], all[3], all[6]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("read = %v, want %v", got, want)
	}
	// The next write drops the dead records from disk too.
	upsertOne(t, s, at("new", fixedNow))
	data, _ := os.ReadFile(filepath.Join(dir, FreshStateFilename))
	var doc freshFile
	if err := json.Unmarshal(data, &doc); err != nil || len(doc.Roots) != 4 {
		t.Fatalf("doc = %s, %v", data, err)
	}
}

func TestFreshStoreStampsWithItsClock(t *testing.T) {
	s := newFreshStore(t.TempDir())
	s.now = func() time.Time { return fixedNow }
	if got := s.stamp(freshRoot{PaneID: "p", CreatedAt: 7}); got.CreatedAt != fixedNow.Unix() || got.PaneID != "p" {
		t.Fatalf("stamp = %+v", got)
	}
}
