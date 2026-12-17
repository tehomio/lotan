package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/model"
)

var t0 = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

// backend yields a fresh, empty store for one test.
type backend func(t *testing.T) Store

func sqliteBackend(t *testing.T) Store {
	t.Helper()
	s, err := Open(context.Background(), Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func postgresBackend(dsn string) backend {
	return func(t *testing.T) Store {
		t.Helper()
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		for _, tbl := range []string{"hub_tokens", "hub_leases", "hub_drains", "hub_repos", "schema_migrations"} {
			if _, err := db.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
				t.Fatal(err)
			}
		}
		_ = db.Close()
		s, err := Open(context.Background(), Config{Driver: DriverPostgres, DSN: dsn})
		if err != nil {
			t.Fatalf("Open postgres: %v", err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
}

func TestSQLiteContract(t *testing.T) { runContract(t, sqliteBackend) }

func TestPostgresContract(t *testing.T) {
	dsn := os.Getenv("LOTAN_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("LOTAN_TEST_POSTGRES_DSN not set")
	}
	runContract(t, postgresBackend(dsn))
}

func runContract(t *testing.T, open backend) {
	for name, fn := range map[string]func(*testing.T, Store){
		"repo crud and config pin":               testRepos,
		"drains ordered, preserved, cascaded":    testDrains,
		"one active lease, monotonic fencing":    testLeaseExclusivityAndFencing,
		"concurrent create yields one winner":    testConcurrentCreate,
		"stale fencing refused":                  testStaleFencing,
		"expired leases":                         testExpiredLeases,
		"repo delete cascades":                   testCascade,
		"token revocation":                       testTokenRevocation,
		"config token sync":                      testConfigTokenSync,
		"pending lease rollback":                 testDeletePending,
		"transition refreshes expiry atomically": testTransitionExpiry,
	} {
		t.Run(name, func(t *testing.T) { fn(t, open(t)) })
	}
}

func mustRepo(t *testing.T, s Store, id string) {
	t.Helper()
	if err := s.UpsertRepo(context.Background(), Repo{HubRepoID: id, DoltHost: "dolt", DoltPort: 3306, DoltDatabase: "db", UpdatedAt: t0}); err != nil {
		t.Fatalf("UpsertRepo %s: %v", id, err)
	}
}

func newLease(repo, bead, id string, ttl time.Duration, now time.Time) NewLease {
	return NewLease{LeaseID: id, HubRepoID: repo, BeadID: bead, WorkerClientID: "w1", WorkerSessionID: "s1", Now: now, ExpiresAt: now.Add(ttl)}
}

func testRepos(t *testing.T, s Store) {
	ctx := context.Background()
	if _, err := s.GetRepo(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRepo missing: %v", err)
	}
	want := Repo{HubRepoID: "o/r", RepoName: "o/r", DoltHost: "h", DoltPort: 3307, DoltDatabase: "d", DoltPrefix: "p",
		GitRemoteURL: "git@x:o/r.git", DefaultBranch: "trunk", UpdatedAt: t0.Add(123 * time.Nanosecond)}
	if err := s.UpsertRepo(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRepo(ctx, "o/r")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, %v; want %+v", got, err, want)
	}
	mustRepo(t, s, "a/b")
	if g, _ := s.GetRepo(ctx, "a/b"); g.DefaultBranch != "main" {
		t.Fatalf("default branch = %q, want main", g.DefaultBranch)
	}
	repos, err := s.ListRepos(ctx)
	if err != nil || len(repos) != 2 || repos[0].HubRepoID != "a/b" {
		t.Fatalf("ListRepos = %+v, %v", repos, err)
	}

	// Worker-advertised writes update an unpinned repo ...
	upd := want
	upd.DoltHost = "h2"
	if err := s.UpsertRepo(ctx, upd); err != nil {
		t.Fatal(err)
	}
	// ... static config pins it ...
	pin := want
	pin.DoltHost, pin.ConfigOverride = "pinned", true
	if err := s.UpsertRepo(ctx, pin); err != nil {
		t.Fatal(err)
	}
	// ... and workers can no longer overwrite it.
	if err := s.UpsertRepo(ctx, upd); !errors.Is(err, ErrRepoPinned) {
		t.Fatalf("worker overwrite of pinned repo = %v, want ErrRepoPinned", err)
	}
	if g, _ := s.GetRepo(ctx, "o/r"); g.DoltHost != "pinned" || !g.ConfigOverride {
		t.Fatalf("pinned repo changed: %+v", g)
	}
	// Static config may still update its own pin.
	pin.DoltHost = "pinned2"
	if err := s.UpsertRepo(ctx, pin); err != nil {
		t.Fatal(err)
	}
}

func testDrains(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	prio := 1
	put := func(bead string, rank int) {
		t.Helper()
		d := Drain{HubRepoID: "o/r", BeadID: bead, Kind: "epic", Rank: rank, Note: "n", SetBy: "me", SetAt: t0}
		if bead == "b2" {
			d.MaxPriority = &prio
		}
		if err := s.PutDrain(ctx, d); err != nil {
			t.Fatalf("PutDrain %s: %v", bead, err)
		}
	}
	put("b3", 3)
	put("b1", 1)
	put("b2", 2)
	ds, err := s.ListDrains(ctx, "o/r")
	if err != nil || len(ds) != 3 || ds[0].BeadID != "b1" || ds[1].BeadID != "b2" || ds[2].BeadID != "b3" {
		t.Fatalf("ListDrains order = %+v, %v", ds, err)
	}
	if ds[0].MaxPriority != nil || ds[1].MaxPriority == nil || *ds[1].MaxPriority != 1 || ds[0].Allowed == nil || len(ds[0].Allowed) != 0 {
		t.Fatalf("drain fields wrong: %+v", ds[:2])
	}

	if err := s.SetDrainAllowed(ctx, "o/r", "b1", []string{"x-1", "x-2"}); err != nil {
		t.Fatal(err)
	}
	co := &model.EpicCloseout{Epic: "b1", Stage: model.CloseoutPROpen, PRNumber: 7, PRURL: "u"}
	if err := s.SetDrainCloseout(ctx, "o/r", "b1", co, 2); err != nil {
		t.Fatal(err)
	}
	// Re-putting (e.g. a rank change) keeps allowed and closeout state.
	if err := s.PutDrain(ctx, Drain{HubRepoID: "o/r", BeadID: "b1", Kind: "bead", Rank: 9, SetAt: t0}); err != nil {
		t.Fatal(err)
	}
	ds, _ = s.ListDrains(ctx, "o/r")
	last := ds[len(ds)-1]
	if last.BeadID != "b1" || last.Kind != "bead" || !reflect.DeepEqual(last.Allowed, []string{"x-1", "x-2"}) ||
		!reflect.DeepEqual(last.Closeout, co) || last.CloseoutFails != 2 {
		t.Fatalf("drain after re-put = %+v", last)
	}
	if err := s.SetDrainCloseout(ctx, "o/r", "b1", nil, 0); err != nil {
		t.Fatal(err)
	}
	if ds, _ = s.ListDrains(ctx, "o/r"); ds[len(ds)-1].Closeout != nil {
		t.Fatalf("closeout not cleared: %+v", ds[len(ds)-1])
	}

	if err := s.RemoveDrain(ctx, "o/r", "b2"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveDrain(ctx, "o/r", "b2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second RemoveDrain = %v", err)
	}
	if err := s.SetDrainAllowed(ctx, "o/r", "nope", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetDrainAllowed missing = %v", err)
	}
	if err := s.PutDrain(ctx, Drain{HubRepoID: "ghost/repo", BeadID: "b", Kind: "bead", SetAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PutDrain for unknown repo = %v", err)
	}
	if err := s.PutDrain(ctx, Drain{HubRepoID: "o/r", BeadID: "b", Kind: "bogus", SetAt: t0}); err == nil {
		t.Fatal("PutDrain accepted an invalid kind")
	}
}

func testLeaseExclusivityAndFencing(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/other")

	l1, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", time.Minute, t0))
	if err != nil {
		t.Fatal(err)
	}
	if l1.FencingToken != 1 || l1.State != LeasePendingAck || l1.Workflow != "build" {
		t.Fatalf("first lease = %+v", l1)
	}
	got, err := s.GetLease(ctx, "L1")
	if err != nil || !reflect.DeepEqual(got, l1) {
		t.Fatalf("GetLease = %+v, %v; want %+v", got, err, l1)
	}

	// Every non-terminal state blocks a second lease for the same bead.
	for _, st := range []LeaseState{LeasePendingAck, LeaseActive, LeaseCompleting} {
		if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "dup-"+string(st), time.Minute, t0)); !errors.Is(err, ErrActiveLeaseExists) {
			t.Fatalf("second lease while %s = %v, want ErrActiveLeaseExists", st, err)
		}
		next := LeaseActive
		if st == LeaseActive {
			next = LeaseCompleting
		}
		if st != LeaseCompleting {
			if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{st}, To: next, Now: t0}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The same bead id in another repo, and another bead, are independent.
	if l, err := s.CreateLease(ctx, newLease("o/other", "b1", "L-other", time.Minute, t0)); err != nil || l.FencingToken != 1 {
		t.Fatalf("other repo lease = %+v, %v", l, err)
	}
	if _, err := s.CreateLease(ctx, newLease("o/r", "b2", "L-b2", time.Minute, t0)); err != nil {
		t.Fatal(err)
	}
	if a, err := s.ActiveLease(ctx, "o/r", "b1"); err != nil || a.LeaseID != "L1" || a.State != LeaseCompleting {
		t.Fatalf("ActiveLease = %+v, %v", a, err)
	}

	// After release or expiry a new lease succeeds with fencing token + 1.
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{LeaseCompleting}, To: LeaseReleased, Reason: "done", Now: t0}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveLease(ctx, "o/r", "b1"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("ActiveLease after release = %v", err)
	}
	l2, err := s.CreateLease(ctx, newLease("o/r", "b1", "L2", time.Minute, t0))
	if err != nil || l2.FencingToken != 2 {
		t.Fatalf("lease after release = %+v, %v", l2, err)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L2", Fencing: 2, From: []LeaseState{LeasePendingAck}, To: LeaseExpired, Reason: "ttl", Now: t0}); err != nil {
		t.Fatal(err)
	}
	if l3, err := s.CreateLease(ctx, newLease("o/r", "b1", "L3", time.Minute, t0)); err != nil || l3.FencingToken != 3 {
		t.Fatalf("lease after expiry = %+v, %v", l3, err)
	}
	if rel, _ := s.GetLease(ctx, "L1"); rel.State != LeaseReleased || rel.ReleaseReason != "done" {
		t.Fatalf("released lease = %+v", rel)
	}

	if _, err := s.CreateLease(ctx, newLease("ghost/repo", "b", "Lg", time.Minute, t0)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("lease for unknown repo = %v", err)
	}
	all, err := s.ListLeases(ctx, LeaseFilter{HubRepoID: "o/r"})
	if err != nil || len(all) != 4 {
		t.Fatalf("ListLeases repo = %d, %v", len(all), err)
	}
	live, err := s.ListLeases(ctx, LeaseFilter{HubRepoID: "o/r", States: []LeaseState{LeasePendingAck, LeaseActive, LeaseCompleting}})
	if err != nil || len(live) != 2 {
		t.Fatalf("ListLeases live = %+v, %v", live, err)
	}
}

func testConcurrentCreate(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.CreateLease(ctx, newLease("o/r", "b1", "", time.Minute, t0))
		}()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !errors.Is(err, ErrActiveLeaseExists):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent creates succeeded, want exactly 1", wins)
	}
}

func testStaleFencing(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", time.Minute, t0)); err != nil {
		t.Fatal(err)
	}
	ack := LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0, ExpiresAt: ptr(t0.Add(5 * time.Minute))}
	stale := ack
	stale.Fencing = 7
	if err := s.TransitionLease(ctx, stale); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("stale-fencing transition = %v, want ErrLeaseFenced", err)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "nope", Fencing: 1, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0}); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("missing lease transition = %v", err)
	}
	if err := s.RenewLease(ctx, "L1", 1, t0.Add(time.Hour), t0); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("renewing a pending_ack lease = %v, want ErrLeaseFenced", err)
	}
	if err := s.TransitionLease(ctx, ack); err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionLease(ctx, ack); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("replayed transition (state moved on) = %v, want ErrLeaseFenced", err)
	}
	if err := s.RenewLease(ctx, "L1", 2, t0.Add(time.Hour), t0); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("stale-fencing renewal = %v, want ErrLeaseFenced", err)
	}
	if err := s.RenewLease(ctx, "missing", 1, t0.Add(time.Hour), t0); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("renewing missing lease = %v", err)
	}
	if err := s.RenewLease(ctx, "L1", 1, t0.Add(time.Hour), t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	l, _ := s.GetLease(ctx, "L1")
	if !l.ExpiresAt.Equal(t0.Add(time.Hour)) || !l.UpdatedAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("renewed lease = %+v", l)
	}
}

func testTransitionExpiry(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", 15*time.Second, t0)); err != nil {
		t.Fatal(err)
	}
	exp := t0.Add(5 * time.Minute)
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0, ExpiresAt: &exp}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.GetLease(ctx, "L1"); l.State != LeaseActive || !l.ExpiresAt.Equal(exp) {
		t.Fatalf("lease after ack = %+v", l)
	}
}

func ptr[T any](v T) *T { return &v }

func testExpiredLeases(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mk := func(bead, id string, exp time.Time, to LeaseState) {
		t.Helper()
		if _, err := s.CreateLease(ctx, NewLease{LeaseID: id, HubRepoID: "o/r", BeadID: bead, WorkerClientID: "w", WorkerSessionID: "s", Now: t0, ExpiresAt: exp}); err != nil {
			t.Fatal(err)
		}
		if to != LeasePendingAck {
			if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: id, Fencing: 1, From: []LeaseState{LeasePendingAck}, To: to, Now: t0}); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := t0.Add(time.Minute)
	mk("a", "overdue-pending", now.Add(-time.Second), LeasePendingAck)
	mk("b", "overdue-active", now.Add(-time.Hour), LeaseActive)
	mk("c", "fresh-active", now.Add(time.Second), LeaseActive)
	mk("d", "at-boundary", now, LeaseActive)                            // not strictly before now
	mk("e", "sub-second", now.Add(-time.Nanosecond), LeaseActive)       // fixed-width text must sort correctly
	mk("f", "overdue-completing", now.Add(-time.Hour), LeaseCompleting) // completing leases never expire
	mk("g", "overdue-released", now.Add(-time.Hour), LeaseReleased)     // terminal
	got, err := s.ExpiredLeases(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range got {
		ids = append(ids, l.LeaseID)
	}
	if want := []string{"overdue-active", "overdue-pending", "sub-second"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("ExpiredLeases = %v, want %v", ids, want)
	}
}

func testCascade(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/keep")
	_ = s.PutDrain(ctx, Drain{HubRepoID: "o/r", BeadID: "e1", Kind: "epic", SetAt: t0})
	_ = s.PutDrain(ctx, Drain{HubRepoID: "o/keep", BeadID: "e1", Kind: "epic", SetAt: t0})
	if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", time.Minute, t0)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if ds, _ := s.ListDrains(ctx, "o/r"); len(ds) != 0 {
		t.Fatalf("drains survived repo delete: %+v", ds)
	}
	if _, err := s.GetLease(ctx, "L1"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("lease survived repo delete: %v", err)
	}
	if ds, _ := s.ListDrains(ctx, "o/keep"); len(ds) != 1 {
		t.Fatal("unrelated repo's drains were deleted")
	}
	if err := s.DeleteRepo(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteRepo = %v", err)
	}
}

func testDeletePending(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", time.Minute, t0)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLease(ctx, "L1"); err != nil {
		t.Fatal(err)
	}
	if l, err := s.CreateLease(ctx, newLease("o/r", "b1", "L2", time.Minute, t0)); err != nil || l.FencingToken != 1 {
		t.Fatalf("lease after rollback = %+v, %v", l, err)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L2", Fencing: 1, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLease(ctx, "L2"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("deleting a non-pending lease = %v, want ErrLeaseNotFound", err)
	}
}

func testTokenRevocation(t *testing.T, s Store) {
	ctx := context.Background()
	raw := "s3cret"
	if len(HashToken(raw)) != 64 || HashToken(raw) != HashToken("s3cret") || HashToken(raw) == HashToken("other") {
		t.Fatal("HashToken must be a stable 64-char digest")
	}
	tok, err := s.CreateToken(ctx, NewToken{Name: "w1", TokenHash: HashToken(raw), Role: RoleWorker, Repos: []string{"o/r"}, Now: t0})
	if err != nil || tok.TokenID == "" || tok.Source != SourceDB {
		t.Fatalf("CreateToken = %+v, %v", tok, err)
	}
	if _, err := s.CreateToken(ctx, NewToken{Name: "w1", TokenHash: HashToken("x"), Role: RoleWorker, Now: t0}); !errors.Is(err, ErrTokenExists) {
		t.Fatalf("duplicate name = %v", err)
	}
	if _, err := s.CreateToken(ctx, NewToken{Name: "w2", TokenHash: HashToken(raw), Role: RoleWorker, Now: t0}); !errors.Is(err, ErrTokenExists) {
		t.Fatalf("duplicate hash = %v", err)
	}
	if _, err := s.CreateToken(ctx, NewToken{Name: "bad", TokenHash: raw, Role: RoleWorker, Now: t0}); err == nil {
		t.Fatal("CreateToken accepted a raw (unhashed) secret")
	}
	got, err := s.LookupTokenByHash(ctx, HashToken(raw))
	if err != nil || got.TokenID != tok.TokenID || !reflect.DeepEqual(got.Repos, []string{"o/r"}) || got.RevokedAt != nil {
		t.Fatalf("LookupTokenByHash = %+v, %v", got, err)
	}
	if err := s.TouchTokenUsed(ctx, tok.TokenID, t0.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeToken(ctx, "w1", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupTokenByHash(ctx, HashToken(raw)); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("revoked token still resolves: %v", err)
	}
	if err := s.RevokeToken(ctx, tok.TokenID, t0.Add(time.Hour)); err != nil {
		t.Fatalf("re-revoke by id = %v, want no-op", err)
	}
	if err := s.RevokeToken(ctx, "ghost", t0); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("revoke unknown = %v", err)
	}
	all, err := s.ListTokens(ctx)
	if err != nil || len(all) != 1 || all[0].RevokedAt == nil || !all[0].RevokedAt.Equal(t0.Add(time.Minute)) ||
		all[0].LastUsedAt == nil || !all[0].LastUsedAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("ListTokens = %+v, %v", all, err)
	}
}

func testConfigTokenSync(t *testing.T, s Store) {
	ctx := context.Background()
	dbTok, err := s.CreateToken(ctx, NewToken{Name: "ops", TokenHash: HashToken("ops"), Role: RoleAdmin, Repos: []string{"*"}, Now: t0})
	if err != nil {
		t.Fatal(err)
	}
	a := ConfigToken{Name: "a", TokenHash: HashToken("a"), Role: RoleWorker, Repos: []string{"o/a"}}
	b := ConfigToken{Name: "b", TokenHash: HashToken("b"), Role: RoleWorker, Repos: []string{"o/b"}}
	if err := s.SyncConfigTokens(ctx, []ConfigToken{a, b}, t0); err != nil {
		t.Fatal(err)
	}
	before, _ := s.ListTokens(ctx)
	if err := s.SyncConfigTokens(ctx, []ConfigToken{a, b}, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if after, _ := s.ListTokens(ctx); !reflect.DeepEqual(before, after) {
		t.Fatalf("second identical sync changed tokens:\n%+v\n%+v", before, after)
	}
	if got, err := s.LookupTokenByHash(ctx, a.TokenHash); err != nil || got.Source != SourceConfig {
		t.Fatalf("config token lookup = %+v, %v", got, err)
	}

	// Dropping b (and rotating a's secret and repos) revokes b only; db rows are untouched.
	a2 := ConfigToken{Name: "a", TokenHash: HashToken("a2"), Role: RoleWorker, Repos: []string{"o/a", "o/c"}}
	if err := s.SyncConfigTokens(ctx, []ConfigToken{a2}, t0.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupTokenByHash(ctx, b.TokenHash); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("removed config token still active: %v", err)
	}
	if _, err := s.LookupTokenByHash(ctx, a.TokenHash); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("rotated-out hash still active: %v", err)
	}
	if got, err := s.LookupTokenByHash(ctx, a2.TokenHash); err != nil || !reflect.DeepEqual(got.Repos, a2.Repos) {
		t.Fatalf("rotated token = %+v, %v", got, err)
	}
	if got, err := s.LookupTokenByHash(ctx, dbTok.TokenHash); err != nil || got.Source != SourceDB {
		t.Fatalf("db token disturbed by sync: %+v, %v", got, err)
	}

	// An empty declared set revokes every config token, still sparing db rows.
	if err := s.SyncConfigTokens(ctx, nil, t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupTokenByHash(ctx, a2.TokenHash); !errors.Is(err, ErrTokenNotFound) {
		t.Fatalf("config token survived empty sync: %v", err)
	}
	if _, err := s.LookupTokenByHash(ctx, dbTok.TokenHash); err != nil {
		t.Fatalf("db token revoked by sync: %v", err)
	}
	// Re-declaring a revoked config token reactivates it.
	if err := s.SyncConfigTokens(ctx, []ConfigToken{a2}, t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupTokenByHash(ctx, a2.TokenHash); err != nil {
		t.Fatalf("re-declared config token inactive: %v", err)
	}
	// A config entry may not hijack a db token's name or hash.
	if err := s.SyncConfigTokens(ctx, []ConfigToken{{Name: "ops", TokenHash: HashToken("z"), Role: RoleWorker}}, t0); !errors.Is(err, ErrTokenExists) {
		t.Fatalf("config/db name clash = %v, want ErrTokenExists", err)
	}
	if err := s.SyncConfigTokens(ctx, []ConfigToken{{Name: "z", TokenHash: dbTok.TokenHash, Role: RoleWorker}}, t0); !errors.Is(err, ErrTokenExists) {
		t.Fatalf("config/db hash clash = %v, want ErrTokenExists", err)
	}
	// A failed sync rolls back entirely: the earlier re-declared token is intact.
	if _, err := s.LookupTokenByHash(ctx, a2.TokenHash); err != nil {
		t.Fatalf("failed sync was not atomic: %v", err)
	}
}

func TestOpenMigratesIdempotentlyAndPersists(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "nested", "hub.sqlite")
	s, err := Open(ctx, Config{Driver: DriverSQLite, DSN: path})
	if err != nil {
		t.Fatal(err)
	}
	mustRepo(t, s, "o/r")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, Config{DSN: path}) // migrations apply a second time
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.GetRepo(ctx, "o/r"); err != nil {
		t.Fatalf("data lost across reopen: %v", err)
	}
	// Foreign keys are enforced on the live connection.
	if _, err := s.CreateLease(ctx, newLease("missing", "b", "L", time.Minute, t0)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FK not enforced: %v", err)
	}
}

func TestOpenRejectsBadConfig(t *testing.T) {
	ctx := context.Background()
	if _, err := Open(ctx, Config{Driver: "mysql", DSN: "x"}); err == nil {
		t.Fatal("unsupported driver accepted")
	}
	if _, err := Open(ctx, Config{Driver: DriverSQLite}); err == nil {
		t.Fatal("empty sqlite DSN accepted")
	}
}

func TestRebindQuestion(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"SELECT 1", "SELECT 1"},
		{"SELECT * FROM t WHERE a = ? AND b = ?", "SELECT * FROM t WHERE a = $1 AND b = $2"},
		{"SELECT '?' , x FROM t WHERE a = ?", "SELECT '?' , x FROM t WHERE a = $1"},
		{"SELECT 'it''s ?', ?", "SELECT 'it''s ?', $1"},
	} {
		if got := rebindQuestion(tc.in); got != tc.want {
			t.Errorf("rebind(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := (dialect{}).rebind("a = ?"); got != "a = ?" {
		t.Errorf("sqlite dialect must not rebind, got %q", got)
	}
}
