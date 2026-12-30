package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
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
		for _, tbl := range []string{"hub_notification_log", "hub_incident_events", "hub_incident_actions", "hub_incident_checks", "hub_incidents", "hub_sessions", "hub_release_steps", "hub_release_runs", "hub_security_audits", "hub_security_rotations", "hub_security_findings", "hub_devops_regressions", "hub_devops_tests", "hub_devops_jobs", "hub_devops_runs", "hub_release_promotions", "hub_release_qualifications", "hub_release_plans", "hub_defect_retros", "hub_deploy_auth", "hub_defect_events", "hub_defects", "hub_deploy_soaks", "hub_release_prs", "hub_supervisor_budgets", "hub_pr_sync_state", "hub_flow_state", "hub_vault_leases", "hub_reset_counters", "hub_release_train", "hub_action_audit", "hub_approvals", "hub_tokens", "hub_leases", "hub_drains", "hub_repos", "schema_migrations"} {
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

// TestPostgresConcurrentOpenMigratesOnce: stores opened at the same moment on
// a fresh Postgres schema, each its own connection pool as separate replicas
// would be, all migrate without error and record every version exactly once
// (lotan-71za: unserialized migrations raced creating schema_migrations).
func TestPostgresConcurrentOpenMigratesOnce(t *testing.T) {
	base := os.Getenv("LOTAN_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("LOTAN_TEST_POSTGRES_DSN not set")
	}
	ctx := t.Context()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("hubstore_conc_%d", time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create scratch schema: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE") })
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	dsn := u.String()

	const replicas = 6
	start := make(chan struct{})
	errs := make([]error, replicas)
	var wg sync.WaitGroup
	for i := range replicas {
		wg.Go(func() {
			<-start
			s, err := Open(ctx, Config{Driver: DriverPostgres, DSN: dsn})
			if err == nil {
				err = s.Close()
			}
			errs[i] = err
		})
	}
	close(start)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("concurrent Open on a fresh schema: %v", err)
	}
	var rows, latest int
	if err := admin.QueryRowContext(ctx, "SELECT COUNT(*), MAX(version) FROM "+schema+".schema_migrations").Scan(&rows, &latest); err != nil {
		t.Fatal(err)
	}
	if want := len(SchemaVersions()); rows != want || latest != LatestSchemaVersion() {
		t.Fatalf("schema_migrations holds %d rows, latest v%d; want each of the %d versions once up to v%d", rows, latest, want, LatestSchemaVersion())
	}
}

func runContract(t *testing.T, open backend) {
	for name, fn := range map[string]func(*testing.T, Store){
		"repo crud and config pin":                testRepos,
		"drains ordered, preserved, cascaded":     testDrains,
		"one active lease, monotonic fencing":     testLeaseExclusivityAndFencing,
		"concurrent create yields one winner":     testConcurrentCreate,
		"stale fencing refused":                   testStaleFencing,
		"expired leases":                          testExpiredLeases,
		"repo delete cascades":                    testCascade,
		"token revocation":                        testTokenRevocation,
		"config token sync":                       testConfigTokenSync,
		"pending lease rollback":                  testDeletePending,
		"transition refreshes expiry atomically":  testTransitionExpiry,
		"transition saves a lease report":         testTransitionReport,
		"supervisor role token":                   testSupervisorToken,
		"approval first decision wins":            testApprovals,
		"audit append and filter order":           testAudit,
		"release train upsert and read":           testReleaseTrain,
		"pr sync state":                           testPRSyncState,
		"reset counters":                          testCounters,
		"vault lease accessor lifecycle":          testVaultLeases,
		"flow state crud":                         testFlowState,
		"security findings dedupe and filters":    testSecurityFindings,
		"security missing source reconciled":      testSecurityReconcile,
		"security rotations and audits":           testSecurityRotationsAudits,
		"security zero-echo fails closed":         testSecurityZeroEcho,
		"security prune keeps open records":       testSecurityPrune,
		"security repo delete cascades":           testSecurityRepoDelete,
		"devops runs, jobs, tests, regressions":   testDevOps,
		"defect store":                            testDefectStore,
		"supervisor budgets rolling window":       testSupervisorBudgets,
		"release pr crud filter cascade":          testReleasePRs,
		"deploy auth grant revoke cascade":        testDeployAuth,
		"release pipeline store":                  testReleasePipeline,
		"release owner generations":               testReleaseOwnerGenerations,
		"release owner corrupt record":            testReleaseOwnerCorruptRecord,
		"release owner subject":                   testReleaseOwnerSubject,
		"release owner generation monotonic":      testReleaseOwnerGenerationMonotonic,
		"release plan conditional state update":   testUpdateReleasePlanIfState,
		"session idle and absolute expiry":        testSessionExpiry,
		"session revocation by id and subject":    testSessionRevocation,
		"session secret is never stored":          testSessionSecretNotStored,
		"release runs, steps, locks, hold_run_id": testReleaseRunsContract,
		"incident upsert, reopen, resolve":        testIncidentUpsertReopen,
		"incident parent/child blast radius":      testIncidentParentChild,
		"incident recurrence window":              testIncidentRecurrenceWindow,
		"incident action window, circuit, expiry": testIncidentActionQueries,
		"incident check runs":                     testIncidentChecks,
		"notification dedup and quiet-hours hold": testNotificationQueue,
		"incident retention prune":                testPruneIncidents,
		"incident repo delete cleanup":            testIncidentRepoDelete,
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
	if ds[0].MaxPriority != nil || ds[1].MaxPriority == nil || *ds[1].MaxPriority != 1 || len(ds[0].Allowed) != 0 {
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

func testTransitionReport(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.CreateLease(ctx, newLease("o/r", "b1", "L1", time.Minute, t0)); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.GetLease(ctx, "L1"); l.ReportOutcome != "" || l.ReportDetail != "" {
		t.Fatalf("new lease report = %q/%q, want empty", l.ReportOutcome, l.ReportDetail)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{
		LeaseID: "L1", Fencing: 1, From: []LeaseState{LeaseActive}, To: LeaseCompleting, Now: t0,
		Reason: "report pending: completed", Report: &LeaseReport{Outcome: "completed", Detail: "done"},
	}); err != nil {
		t.Fatal(err)
	}
	// A fenced transition saves nothing.
	if err := s.TransitionLease(ctx, LeaseTransition{
		LeaseID: "L1", Fencing: 2, From: []LeaseState{LeaseCompleting}, To: LeaseCompleting, Now: t0,
		Report: &LeaseReport{Outcome: "failed", Detail: "stale"},
	}); !errors.Is(err, ErrLeaseFenced) {
		t.Fatalf("fenced report transition = %v, want ErrLeaseFenced", err)
	}
	l, err := s.GetLease(ctx, "L1")
	if err != nil || l.State != LeaseCompleting || l.ReportOutcome != "completed" || l.ReportDetail != "done" {
		t.Fatalf("lease after report = %+v, %v", l, err)
	}
	// Releasing without a Report keeps the saved one.
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L1", Fencing: 1, From: []LeaseState{LeaseCompleting}, To: LeaseReleased, Reason: "completed: done", Now: t0}); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.GetLease(ctx, "L1"); l.State != LeaseReleased || l.ReportOutcome != "completed" || l.ReportDetail != "done" {
		t.Fatalf("released lease = %+v", l)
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
	if err := s.UpsertDeploySoak(ctx, DeploySoak{
		SoakID: "s1", HubRepoID: "o/r", Adapter: "k8s", DeploySHA: "abc",
		Status: "soaking", StartedAt: t0, SoakEndsAt: t0.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDeploySoak(ctx, DeploySoak{
		SoakID: "s-keep", HubRepoID: "o/keep", Adapter: "k8s", DeploySHA: "abc",
		Status: "soaking", StartedAt: t0, SoakEndsAt: t0.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertDefect(ctx, Defect{
		DefectID: "d1", HubRepoID: "o/r", Fingerprint: "fp1", SourceKind: "sentry",
		Severity: "p1", Status: "open", Title: "boom", FirstSeenAt: t0, LastSeenAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendDefectEvent(ctx, DefectEvent{
		EventID: "e1", DefectID: "d1", HubRepoID: "o/r", Source: "s", SourceKind: "sentry",
		Fingerprint: "fp1", Severity: "p1", OccurredAt: t0, IngestedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertDefectRetro(ctx, DefectRetro{
		RetroID: "r1", DefectID: "d1", HubRepoID: "o/r", EscapeStage: "unknown",
		Summary: "s", CreatedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if soaks, err := s.ListDeploySoaks(ctx, "o/r", 0); err != nil || len(soaks) != 0 {
		t.Fatalf("soaks survived repo delete: %+v, err=%v", soaks, err)
	}
	if soaks, err := s.ListDeploySoaks(ctx, "o/keep", 0); err != nil || len(soaks) != 1 {
		t.Fatalf("unrelated repo's soaks were deleted: %+v, err=%v", soaks, err)
	}
	if defs, err := s.ListDefects(ctx, DefectFilter{HubRepoID: "o/r"}); err != nil || len(defs) != 0 {
		t.Fatalf("defects survived repo delete: %+v, err=%v", defs, err)
	}
	if evs, err := s.ListDefectEvents(ctx, "d1", 0); err != nil || len(evs) != 0 {
		t.Fatalf("defect events survived repo delete: %+v, err=%v", evs, err)
	}
	if rets, err := s.ListDefectRetros(ctx, "o/r", "", 0); err != nil || len(rets) != 0 {
		t.Fatalf("defect retros survived repo delete: %+v, err=%v", rets, err)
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
	l2, err := s.CreateLease(ctx, newLease("o/r", "b1", "L2", time.Minute, t0))
	if err != nil || l2.FencingToken < 1 {
		t.Fatalf("lease after rollback = %+v, %v", l2, err)
	}
	if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: "L2", Fencing: l2.FencingToken, From: []LeaseState{LeasePendingAck}, To: LeaseActive, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteLease(ctx, "L2"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("deleting a non-pending lease = %v, want ErrLeaseNotFound", err)
	}
}

func testTokenRevocation(t *testing.T, s Store) {
	ctx := context.Background()
	raw := "s3cret"
	// Plain SHA-256 hex is the operator-facing contract for pre-hashed --auth-config tokens.
	if got, want := HashToken("abc"), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"; got != want {
		t.Fatalf("HashToken(abc) = %s, want %s", got, want)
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
}

func testSupervisorToken(t *testing.T, s Store) {
	ctx := context.Background()
	tok, err := s.CreateToken(ctx, NewToken{Name: "sup", TokenHash: HashToken("sup"), Role: RoleSupervisor, Repos: []string{"*"}, Now: t0})
	if err != nil || tok.Role != RoleSupervisor {
		t.Fatalf("CreateToken supervisor = %+v, %v", tok, err)
	}
	got, err := s.LookupTokenByHash(ctx, HashToken("sup"))
	if err != nil || got.Role != RoleSupervisor {
		t.Fatalf("LookupTokenByHash = %+v, %v", got, err)
	}
	if _, err := s.CreateToken(ctx, NewToken{Name: "bad", TokenHash: HashToken("bad"), Role: "root", Now: t0}); err == nil {
		t.Fatal("unknown role accepted")
	}
	if err := s.SyncConfigTokens(ctx, []ConfigToken{{Name: "cfg", TokenHash: HashToken("cfg"), Role: RoleSupervisor}}, t0); err != nil {
		t.Fatalf("SyncConfigTokens supervisor: %v", err)
	}
}

func testApprovals(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/other")
	if _, err := s.PutApproval(ctx, Approval{HubRepoID: "ghost", Kind: "deploy", Summary: "x", CreatedAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("approval for unknown repo = %v, want ErrNotFound", err)
	}
	a, err := s.PutApproval(ctx, Approval{ApprovalID: "A1", HubRepoID: "o/r", Kind: "deploy", TargetRef: "bd-1", Summary: "ship", CreatedAt: t0})
	if err != nil || a.Status != ApprovalPending || a.DetailsJSON != "{}" {
		t.Fatalf("PutApproval = %+v, %v", a, err)
	}
	if _, err := s.PutApproval(ctx, Approval{ApprovalID: "A1", HubRepoID: "o/r", Kind: "deploy", Summary: "again", CreatedAt: t0}); !errors.Is(err, ErrApprovalExists) {
		t.Fatalf("duplicate approval = %v", err)
	}
	if _, err := s.PutApproval(ctx, Approval{ApprovalID: "A2", HubRepoID: "o/r", Kind: "release-pr", Summary: "pr", CreatedAt: t0.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutApproval(ctx, Approval{ApprovalID: "A3", HubRepoID: "o/other", Kind: "deploy", Summary: "o", CreatedAt: t0.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetApproval(ctx, "nope"); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("GetApproval missing = %v", err)
	}

	if err := s.ResolveApproval(ctx, ApprovalDecision{ApprovalID: "A1", Status: ApprovalApproved, DecidedBy: "ops", Note: "lgtm", Now: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetApproval(ctx, "A1")
	if err != nil || got.Status != ApprovalApproved || got.DecidedBy != "ops" || got.DecisionNote != "lgtm" ||
		got.ResolvedAt == nil || !got.ResolvedAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("resolved approval = %+v, %v", got, err)
	}
	// First decision wins: later resolve / withdraw leave the row untouched.
	if err := s.ResolveApproval(ctx, ApprovalDecision{ApprovalID: "A1", Status: ApprovalRejected, DecidedBy: "late", Now: t0.Add(time.Hour)}); !errors.Is(err, ErrApprovalNotPending) {
		t.Fatalf("second resolve = %v, want ErrApprovalNotPending", err)
	}
	if err := s.WithdrawApproval(ctx, "A1", "late", "", t0.Add(time.Hour)); !errors.Is(err, ErrApprovalNotPending) {
		t.Fatalf("withdraw after resolve = %v, want ErrApprovalNotPending", err)
	}
	if again, _ := s.GetApproval(ctx, "A1"); !reflect.DeepEqual(again, got) {
		t.Fatalf("decided approval was overwritten: %+v != %+v", again, got)
	}

	if err := s.WithdrawApproval(ctx, "A2", "sup", "superseded", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveApproval(ctx, ApprovalDecision{ApprovalID: "A2", Status: ApprovalApproved, DecidedBy: "ops", Now: t0.Add(time.Hour)}); !errors.Is(err, ErrApprovalNotPending) {
		t.Fatalf("resolve after withdraw = %v, want ErrApprovalNotPending", err)
	}
	if w, _ := s.GetApproval(ctx, "A2"); w.Status != ApprovalWithdrawn {
		t.Fatalf("withdrawn approval status = %q", w.Status)
	}
	if err := s.ResolveApproval(ctx, ApprovalDecision{ApprovalID: "ghost", Status: ApprovalApproved, Now: t0}); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("resolve unknown = %v", err)
	}
	if err := s.ResolveApproval(ctx, ApprovalDecision{ApprovalID: "A3", Status: ApprovalPending, Now: t0}); err == nil {
		t.Fatal("resolve accepted a non-decision status")
	}

	pending, err := s.ListApprovals(ctx, ApprovalFilter{Status: ApprovalPending})
	if err != nil || len(pending) != 1 || pending[0].ApprovalID != "A3" {
		t.Fatalf("pending approvals = %+v, %v", pending, err)
	}
	repoAll, err := s.ListApprovals(ctx, ApprovalFilter{HubRepoID: "o/r"})
	if err != nil || len(repoAll) != 2 || repoAll[0].ApprovalID != "A1" || repoAll[1].ApprovalID != "A2" {
		t.Fatalf("repo approvals = %+v, %v", repoAll, err)
	}
}

func testAudit(t *testing.T, s Store) {
	ctx := context.Background()
	if _, err := s.AppendAudit(ctx, AuditEntry{At: t0, Action: "pr.merge", Outcome: "maybe"}); err == nil {
		t.Fatal("invalid outcome accepted")
	}
	for i, e := range []AuditEntry{
		{AuditID: "a", At: t0, HubRepoID: "o/r", Action: "pr.merge", Outcome: AuditOK, ActorRole: RoleSupervisor, ActorName: "sup", ActorTokenID: "t1", Target: "7"},
		{AuditID: "b", At: t0.Add(time.Second), HubRepoID: "o/r", Action: "deploy.exec", Outcome: AuditDenied, Reason: "hold"},
		{AuditID: "c", At: t0.Add(time.Second), HubRepoID: "o/other", Action: "pr.merge", Outcome: AuditFailed},
		{AuditID: "d", At: t0.Add(2 * time.Second), HubRepoID: "o/r", Action: "pr.merge", Outcome: AuditOK, DetailJSON: `{"sha":"x"}`},
	} {
		if _, err := s.AppendAudit(ctx, e); err != nil {
			t.Fatalf("AppendAudit %d: %v", i, err)
		}
	}
	ids := func(f AuditFilter) []string {
		t.Helper()
		got, err := s.ListAudit(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range got {
			out = append(out, e.AuditID)
		}
		return out
	}
	for _, tc := range []struct {
		name string
		f    AuditFilter
		want []string
	}{
		{"all, newest first, id breaks ties", AuditFilter{}, []string{"d", "c", "b", "a"}},
		{"repo", AuditFilter{HubRepoID: "o/r"}, []string{"d", "b", "a"}},
		{"action", AuditFilter{Action: "pr.merge"}, []string{"d", "c", "a"}},
		{"since is inclusive", AuditFilter{Since: t0.Add(time.Second)}, []string{"d", "c", "b"}},
		{"limit keeps newest", AuditFilter{HubRepoID: "o/r", Action: "pr.merge", Limit: 1}, []string{"d"}},
	} {
		if got := ids(tc.f); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	got, _ := s.ListAudit(ctx, AuditFilter{Action: "deploy.exec"})
	if len(got) != 1 || got[0].Reason != "hold" || got[0].Outcome != AuditDenied || got[0].DetailJSON != "{}" || !got[0].At.Equal(t0.Add(time.Second)) || got[0].ActorName != DefaultHubActor {
		t.Fatalf("audit round trip = %+v, want ActorName=%q", got, DefaultHubActor)
	}
	explicit, _ := s.ListAudit(ctx, AuditFilter{HubRepoID: "o/r", Action: "pr.merge"})
	if len(explicit) != 2 || explicit[1].ActorName != "sup" || explicit[0].ActorName != DefaultHubActor {
		t.Fatalf("pr.merge audit actor names = %+v, want explicit \"sup\" preserved and empty defaulted to %q", explicit, DefaultHubActor)
	}
	if e, err := s.AppendAudit(ctx, AuditEntry{At: t0, Action: "x", ActorName: "   ", Outcome: AuditOK}); err != nil || e.AuditID == "" || e.ActorName != DefaultHubActor {
		t.Fatalf("AppendAudit whitespace actor = %+v, %v; want generated id and ActorName=%q", e, err, DefaultHubActor)
	}
	wsRows, err := s.ListAudit(ctx, AuditFilter{Action: "x"})
	if err != nil || len(wsRows) != 1 || wsRows[0].ActorName != DefaultHubActor {
		t.Fatalf("ListAudit whitespace actor = %+v, %v; want ActorName=%q", wsRows, err, DefaultHubActor)
	}
}

func testReleaseTrain(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.GetReleaseTrain(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleaseTrain before write = %v", err)
	}
	if err := s.UpsertReleaseTrain(ctx, ReleaseTrain{HubRepoID: "ghost", UpdatedAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upsert for unknown repo = %v", err)
	}
	if err := s.UpsertReleaseTrain(ctx, ReleaseTrain{HubRepoID: "o/r", Mode: "bogus", UpdatedAt: t0}); err == nil {
		t.Fatal("invalid mode accepted")
	}
	if err := s.UpsertReleaseTrain(ctx, ReleaseTrain{HubRepoID: "o/r", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetReleaseTrain(ctx, "o/r"); err != nil || got.Mode != ModePatchOnly || got.DeployHold {
		t.Fatalf("default release train = %+v, %v", got, err)
	}
	want := ReleaseTrain{HubRepoID: "o/r", Mode: ModePatchOnly, LastMajorTag: "v2.0.0", DeployHold: true, ReleaseHold: true,
		HoldReason: "window", PromptApprovalID: "A1", UpdatedBy: "ops", UpdatedAt: t0.Add(time.Minute)}
	if err := s.UpsertReleaseTrain(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetReleaseTrain(ctx, "o/r"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("release train = %+v, %v; want %+v", got, err, want)
	}
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetReleaseTrain(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("release train survived repo delete: %v", err)
	}
}

func testCounters(t *testing.T, s Store) {
	ctx := context.Background()
	if n, err := s.GetCounter(ctx, "reset:o/r:main"); err != nil || n != 0 {
		t.Fatalf("GetCounter missing = %d, %v", n, err)
	}
	for want := 1; want <= 3; want++ {
		if n, err := s.IncrementCounter(ctx, "reset:o/r:main", t0); err != nil || n != want {
			t.Fatalf("IncrementCounter = %d, %v; want %d", n, err, want)
		}
	}
	if n, _ := s.IncrementCounter(ctx, "clear:c:run", t0); n != 1 {
		t.Fatalf("counters are not scoped: %d", n)
	}
	if err := s.ResetCounter(ctx, "reset:o/r:main", t0); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.GetCounter(ctx, "reset:o/r:main"); n != 0 {
		t.Fatalf("counter after reset = %d", n)
	}
	if n, _ := s.IncrementCounter(ctx, "reset:o/r:main", t0); n != 1 {
		t.Fatalf("increment after reset = %d", n)
	}
	if err := s.ResetCounter(ctx, "never-seen", t0); err != nil {
		t.Fatalf("reset of unknown scope = %v", err)
	}
}

func testVaultLeases(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if err := s.PutVaultLease(ctx, VaultLease{LeaseID: "ghost", TokenAccessor: "acc", PolicyName: "p", MintedAt: t0, ExpiresAt: t0}); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("vault lease for unknown lease = %v", err)
	}
	for i, id := range []string{"L1", "L2", "L3"} {
		bead := []string{"bd-1", "bd-2", "bd-3"}[i]
		if _, err := s.CreateLease(ctx, newLease("o/r", bead, id, time.Hour, t0)); err != nil {
			t.Fatal(err)
		}
		v := VaultLease{LeaseID: id, TokenAccessor: "acc-" + id, PolicyName: "worker", MintedAt: t0.Add(time.Duration(i) * time.Second), ExpiresAt: t0.Add(time.Hour)}
		if err := s.PutVaultLease(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	// Duplicate (lease_id, token_accessor) is rejected.
	if err := s.PutVaultLease(ctx, VaultLease{LeaseID: "L1", TokenAccessor: "acc-L1", PolicyName: "p", MintedAt: t0, ExpiresAt: t0}); !errors.Is(err, ErrVaultLeaseExists) {
		t.Fatalf("duplicate (lease_id, accessor) = %v, want ErrVaultLeaseExists", err)
	}
	// Distinct rotated accessors for the same lease are allowed.
	rotAt := t0.Add(10 * time.Second)
	for _, acc := range []string{"acc-L1-v2", "acc-L1-v3"} {
		if err := s.PutVaultLease(ctx, VaultLease{LeaseID: "L1", TokenAccessor: acc, PolicyName: "worker", MintedAt: rotAt, ExpiresAt: rotAt.Add(time.Hour)}); err != nil {
			t.Fatalf("PutVaultLease %s: %v", acc, err)
		}
	}
	// GetVaultLease returns the newest row (minted_at DESC, token_accessor DESC).
	if v, err := s.GetVaultLease(ctx, "L1"); err != nil || v.TokenAccessor != "acc-L1-v3" || v.PolicyName != "worker" || v.RevokedAt != nil {
		t.Fatalf("GetVaultLease = %+v, %v; want acc-L1-v3", v, err)
	}
	if _, err := s.GetVaultLease(ctx, "nope"); !errors.Is(err, ErrVaultLeaseNotFound) {
		t.Fatalf("GetVaultLease missing = %v", err)
	}
	// ListVaultLeases returns all rows ordered by (minted_at, token_accessor).
	listed, err := s.ListVaultLeases(ctx, "L1")
	if err != nil || len(listed) != 3 || listed[0].TokenAccessor != "acc-L1" || listed[1].TokenAccessor != "acc-L1-v2" || listed[2].TokenAccessor != "acc-L1-v3" {
		t.Fatalf("ListVaultLeases(L1) = %+v, %v", listed, err)
	}
	if empty, err := s.ListVaultLeases(ctx, "nope"); err != nil || len(empty) != 0 {
		t.Fatalf("ListVaultLeases(nope) = %+v, %v", empty, err)
	}
	// Non-terminal leases are never swept.
	if got, err := s.ListUnrevokedTerminalVaultLeases(ctx); err != nil || len(got) != 0 {
		t.Fatalf("sweep set with only live leases = %+v, %v", got, err)
	}
	for _, tr := range []struct {
		id string
		to LeaseState
	}{{"L1", LeaseAborted}, {"L2", LeaseExpired}} {
		if err := s.TransitionLease(ctx, LeaseTransition{LeaseID: tr.id, Fencing: 1, From: []LeaseState{LeasePendingAck}, To: tr.to, Now: t0}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ListUnrevokedTerminalVaultLeases(ctx)
	if err != nil || len(got) != 4 || got[0].TokenAccessor != "acc-L1" || got[1].TokenAccessor != "acc-L2" || got[2].TokenAccessor != "acc-L1-v2" || got[3].TokenAccessor != "acc-L1-v3" {
		t.Fatalf("sweep set = %+v, %v", got, err)
	}
	// Per-accessor revocation stamps only that row and keeps the first timestamp.
	tRev1 := t0.Add(time.Minute)
	if err := s.MarkVaultLeaseAccessorRevoked(ctx, "L1", "acc-L1", tRev1); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkVaultLeaseAccessorRevoked(ctx, "L1", "acc-L1", t0.Add(2*time.Hour)); err != nil {
		t.Fatalf("re-revoke accessor = %v, want no-op", err)
	}
	if err := s.MarkVaultLeaseAccessorRevoked(ctx, "L1", "missing-acc", t0); !errors.Is(err, ErrVaultLeaseNotFound) {
		t.Fatalf("revoke missing accessor = %v, want ErrVaultLeaseNotFound", err)
	}
	if err := s.MarkVaultLeaseAccessorRevoked(ctx, "nope", "acc-L1", t0); !errors.Is(err, ErrVaultLeaseNotFound) {
		t.Fatalf("revoke missing lease = %v, want ErrVaultLeaseNotFound", err)
	}
	listed, err = s.ListVaultLeases(ctx, "L1")
	if err != nil || len(listed) != 3 {
		t.Fatalf("ListVaultLeases after single revoke = %+v, %v", listed, err)
	}
	if listed[0].RevokedAt == nil || !listed[0].RevokedAt.Equal(tRev1) {
		t.Fatalf("acc-L1 revoked_at = %v, want %v", listed[0].RevokedAt, tRev1)
	}
	if listed[1].RevokedAt != nil || listed[2].RevokedAt != nil {
		t.Fatalf("sibling accessors unexpectedly stamped: %+v", listed)
	}
	// Lease-wide MarkVaultLeaseRevoked stamps remaining unrevoked rows without overwriting existing stamps.
	tRev2 := t0.Add(2 * time.Minute)
	if err := s.MarkVaultLeaseRevoked(ctx, "L1", tRev2); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkVaultLeaseRevoked(ctx, "L1", t0.Add(time.Hour)); err != nil {
		t.Fatalf("re-revoke = %v, want no-op", err)
	}
	listed, _ = s.ListVaultLeases(ctx, "L1")
	if listed[0].RevokedAt == nil || !listed[0].RevokedAt.Equal(tRev1) {
		t.Fatalf("acc-L1 revoked_at = %v, want first timestamp kept", listed[0].RevokedAt)
	}
	if listed[1].RevokedAt == nil || !listed[1].RevokedAt.Equal(tRev2) || listed[2].RevokedAt == nil || !listed[2].RevokedAt.Equal(tRev2) {
		t.Fatalf("remaining L1 accessors revoked_at = %v / %v, want %v", listed[1].RevokedAt, listed[2].RevokedAt, tRev2)
	}
	if got, _ := s.ListUnrevokedTerminalVaultLeases(ctx); len(got) != 1 || got[0].LeaseID != "L2" {
		t.Fatalf("sweep set after revoke = %+v", got)
	}
	if err := s.MarkVaultLeaseRevoked(ctx, "nope", t0); !errors.Is(err, ErrVaultLeaseNotFound) {
		t.Fatalf("revoke unknown = %v", err)
	}
	// DeleteRepo cascades through hub_leases to hub_vault_leases.
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if got, err := s.ListVaultLeases(ctx, "L1"); err != nil || len(got) != 0 {
		t.Fatalf("ListVaultLeases after DeleteRepo = %+v, %v; want empty", got, err)
	}
	if got, err := s.ListUnrevokedTerminalVaultLeases(ctx); err != nil || len(got) != 0 {
		t.Fatalf("sweep set after DeleteRepo = %+v, %v; want empty", got, err)
	}
}

// TestMigrateV14ToV16PreservesVaultLeases upgrades a store frozen at schema v14
// that already holds a hub_vault_leases row, verifying existing data survives,
// the widened (lease_id, token_accessor) PK accepts rotated accessors while
// rejecting duplicates, and reopening is a no-op.
func TestMigrateV14ToV16PreservesVaultLeases(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	cfg := Config{DSN: path}
	if err := MigrateTo(ctx, cfg, 14); err != nil {
		t.Fatalf("MigrateTo(14): %v", err)
	}
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, repo_name, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/r', 'o/r', 'dolt', 3306, 'db', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_leases (lease_id, hub_repo_id, bead_id, worker_client_id, worker_session_id, fencing_token, state, claimed_at, expires_at, updated_at)
VALUES ('L1', 'o/r', 'bd-1', 'w1', 's1', 1, 'active', ?, ?, ?)`, formatTime(t0), formatTime(t0.Add(time.Hour)), formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_vault_leases (lease_id, token_accessor, policy_name, minted_at, expires_at, revoked_at)
VALUES ('L1', 'acc-v14', 'worker', ?, ?, NULL)`, formatTime(t0), formatTime(t0.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_vault_leases (lease_id, token_accessor, policy_name, minted_at, expires_at, revoked_at)
VALUES ('L1', 'acc-second', 'worker', ?, ?, NULL)`, formatTime(t0.Add(time.Minute)), formatTime(t0.Add(2*time.Hour))); err == nil {
		t.Fatal("v14 schema unexpectedly accepted a second accessor for the same lease_id")
	}
	_ = db.Close()

	rotAt := t0.Add(time.Minute)
	for i := 0; i < 2; i++ { // upgrade, then idempotent reopen
		s, err := Open(ctx, cfg)
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if i == 0 {
			if v, err := s.GetVaultLease(ctx, "L1"); err != nil || v.TokenAccessor != "acc-v14" || v.PolicyName != "worker" || !v.MintedAt.Equal(t0) || v.RevokedAt != nil {
				t.Fatalf("open #0: preserved v14 row = %+v, %v", v, err)
			}
			if err := s.PutVaultLease(ctx, VaultLease{LeaseID: "L1", TokenAccessor: "acc-v16", PolicyName: "worker", MintedAt: rotAt, ExpiresAt: rotAt.Add(time.Hour)}); err != nil {
				t.Fatalf("open #0: PutVaultLease rotated accessor: %v", err)
			}
		}
		if err := s.PutVaultLease(ctx, VaultLease{LeaseID: "L1", TokenAccessor: "acc-v14", PolicyName: "worker", MintedAt: t0, ExpiresAt: t0.Add(time.Hour)}); !errors.Is(err, ErrVaultLeaseExists) {
			t.Fatalf("open #%d: duplicate (lease_id, token_accessor) = %v, want ErrVaultLeaseExists", i, err)
		}
		listed, err := s.ListVaultLeases(ctx, "L1")
		if err != nil || len(listed) != 2 || listed[0].TokenAccessor != "acc-v14" || listed[1].TokenAccessor != "acc-v16" {
			t.Fatalf("open #%d: ListVaultLeases = %+v, %v", i, listed, err)
		}
		if latest, err := s.GetVaultLease(ctx, "L1"); err != nil || latest.TokenAccessor != "acc-v16" {
			t.Fatalf("open #%d: GetVaultLease = %+v, %v; want acc-v16", i, latest, err)
		}
		_ = s.Close()
	}
}

// TestMigrateV1ToV2PreservesTokens upgrades a store frozen at schema v1 that
// already holds a token, then verifies the data survived, the widened role
// CHECK accepts supervisor, and re-opening is a no-op.
func TestMigrateV1ToV2PreservesTokens(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d := dialect{}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := applyMigration(ctx, db, d, migrations[0], t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_tokens (token_id, name, token_hash, role, repos_json, source, created_at)
VALUES ('t1', 'old', ?, 'admin', '["*"]', 'db', ?)`, HashToken("old"), formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_tokens (token_id, name, token_hash, role, repos_json, source, created_at)
VALUES ('t2', 'bad', ?, 'supervisor', '[]', 'db', ?)`, HashToken("bad"), formatTime(t0)); err == nil {
		t.Fatal("v1 schema unexpectedly accepted role supervisor")
	}
	_ = db.Close()

	for i := 0; i < 2; i++ { // upgrade, then idempotent re-open
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		old, err := s.LookupTokenByHash(ctx, HashToken("old"))
		if err != nil || old.TokenID != "t1" || old.Role != RoleAdmin || !reflect.DeepEqual(old.Repos, []string{"*"}) {
			t.Fatalf("open #%d: v1 token = %+v, %v", i, old, err)
		}
		if i == 0 {
			if _, err := s.CreateToken(ctx, NewToken{Name: "sup", TokenHash: HashToken("sup"), Role: RoleSupervisor, Now: t0}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.LookupTokenByHash(ctx, HashToken("sup")); err != nil && i > 0 {
			t.Fatalf("supervisor token lost on reopen: %v", err)
		}
		if _, err := s.CreateToken(ctx, NewToken{Name: "old", TokenHash: HashToken("dup"), Role: RoleWorker, Now: t0}); !errors.Is(err, ErrTokenExists) {
			t.Fatalf("open #%d: unique(name) lost in rebuild: %v", i, err)
		}
		_ = s.Close()
	}
}

func testPRSyncState(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/keep")
	if _, err := s.GetPRSyncState(ctx, "o/r", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPRSyncState before write = %v", err)
	}
	if err := s.UpsertPRSyncState(ctx, PRSyncState{HubRepoID: "ghost", PRNumber: 1, Status: PRSyncSynced, LastAttemptAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upsert for unknown repo = %v", err)
	}
	if err := s.UpsertPRSyncState(ctx, PRSyncState{HubRepoID: "o/r", PRNumber: 1, Status: "bogus", LastAttemptAt: t0}); err == nil {
		t.Fatal("invalid status accepted")
	}

	synced := t0.Add(time.Minute)
	first := PRSyncState{HubRepoID: "o/r", PRNumber: 7, HeadSHA: "h1", BaseSHA: "b1", Status: PRSyncSynced,
		LastAttemptAt: synced, LastSyncedAt: &synced}
	if err := s.UpsertPRSyncState(ctx, first); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetPRSyncState(ctx, "o/r", 7); err != nil || !reflect.DeepEqual(got, first) {
		t.Fatalf("pr sync state = %+v, %v; want %+v", got, err, first)
	}
	// Upsert replaces; a never-synced row round-trips a nil LastSyncedAt.
	second := PRSyncState{HubRepoID: "o/r", PRNumber: 7, HeadSHA: "h2", BaseSHA: "b2", Status: PRSyncConflict,
		ErrorMessage: "conflict in a.go", ConflictNotified: "h2", LastAttemptAt: t0.Add(2 * time.Minute)}
	if err := s.UpsertPRSyncState(ctx, second); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetPRSyncState(ctx, "o/r", 7); err != nil || !reflect.DeepEqual(got, second) {
		t.Fatalf("replaced pr sync state = %+v, %v; want %+v", got, err, second)
	}
	for _, n := range []int{3, 12} {
		if err := s.UpsertPRSyncState(ctx, PRSyncState{HubRepoID: "o/r", PRNumber: n, Status: PRSyncFailed, LastAttemptAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpsertPRSyncState(ctx, PRSyncState{HubRepoID: "o/keep", PRNumber: 3, Status: PRSyncSynced, LastAttemptAt: t0}); err != nil {
		t.Fatal(err)
	}
	prNumbers := func(repo string) []int {
		t.Helper()
		list, err := s.ListPRSyncStates(ctx, repo)
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, st := range list {
			out = append(out, st.PRNumber)
		}
		return out
	}
	if got, want := prNumbers("o/r"), []int{3, 7, 12}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ListPRSyncStates = %v, want %v", got, want)
	}

	if err := s.DeletePRSyncState(ctx, "o/r", 3); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePRSyncState(ctx, "o/r", 3); err != nil {
		t.Fatalf("deleting an absent row = %v", err)
	}
	if got, want := prNumbers("o/r"), []int{7, 12}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after delete = %v, want %v", got, want)
	}

	if err := s.PrunePRSyncStates(ctx, "o/r", []int{12, 99}); err != nil {
		t.Fatal(err)
	}
	if got, want := prNumbers("o/r"), []int{12}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after prune = %v, want %v", got, want)
	}
	if got := prNumbers("o/keep"); !reflect.DeepEqual(got, []int{3}) {
		t.Fatalf("prune touched another repo: %v", got)
	}
	if err := s.PrunePRSyncStates(ctx, "o/r", nil); err != nil {
		t.Fatal(err)
	}
	if got := prNumbers("o/r"); len(got) != 0 {
		t.Fatalf("prune with no keepers left %v", got)
	}

	if err := s.DeleteRepo(ctx, "o/keep"); err != nil {
		t.Fatal(err)
	}
	if got := prNumbers("o/keep"); len(got) != 0 {
		t.Fatalf("pr sync state survived repo delete: %v", got)
	}
}

// TestMigrateV3ToV4PreservesReleaseTrain upgrades a store frozen at schema v3
// that holds an accepting-capabilities release-train row, then verifies the
// row survived verbatim, new rows default to patch-only and the PR sync table
// exists.
func TestMigrateV3ToV4PreservesReleaseTrain(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d := dialect{}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:3] {
		if err := applyMigration(ctx, db, d, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/old', 'h', 1, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_release_train (hub_repo_id, mode, last_major_tag, deploy_hold, release_hold, hold_reason, prompt_approval_id, updated_by, updated_at)
VALUES ('o/old', 'accepting-capabilities', 'v1.0.0', 1, 1, 'window', 'A1', 'ops', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	want := ReleaseTrain{HubRepoID: "o/old", Mode: ModeAcceptingCapabilities, LastMajorTag: "v1.0.0", DeployHold: true,
		ReleaseHold: true, HoldReason: "window", PromptApprovalID: "A1", UpdatedBy: "ops", UpdatedAt: t0}
	if got, err := s.GetReleaseTrain(ctx, "o/old"); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("upgraded release train = %+v, %v; want %+v", got, err, want)
	}
	if err := s.UpsertPRSyncState(ctx, PRSyncState{HubRepoID: "o/old", PRNumber: 1, Status: PRSyncSynced, LastAttemptAt: t0}); err != nil {
		t.Fatalf("hub_pr_sync_state missing after upgrade: %v", err)
	}
}

// TestMigrateV5ToV6AddsReleasePRs upgrades a store frozen at schema v5 with
// pre-existing repo, PR-sync and budget rows, verifies existing data survives, confirms
// hub_release_prs works via the public ReleasePR methods, and checks that
// reopening the upgraded store is idempotent.
func TestMigrateV5ToV6AddsReleasePRs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d := dialect{}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:5] {
		if err := applyMigration(ctx, db, d, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/old', 'h', 3306, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_pr_sync_state (hub_repo_id, pr_number, head_sha, base_sha, status, last_attempt_at)
VALUES ('o/old', 7, 'h1', 'b1', 'synced', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_supervisor_budgets (entry_id, scope_key, hub_repo_id, action, target_key, created_at)
VALUES ('e1', 'o/old', 'o/old', 'fix_bead', 'b-1', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	wantPR := ReleasePR{
		HubRepoID:   "o/old",
		PRNumber:    42,
		HeadRef:     "release-please--branches--main",
		BaseRef:     "main",
		Version:     "1.2.3",
		BumpKind:    ReleasePRBumpMinor,
		Title:       "chore(main): release 1.2.3",
		State:       ReleasePRDiscovered,
		FirstSeenAt: t0,
		UpdatedAt:   t0,
	}

	for i := 0; i < 2; i++ { // upgrade, then idempotent re-open
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		repo, err := s.GetRepo(ctx, "o/old")
		if err != nil || repo.DoltHost != "h" || repo.DoltPort != 3306 || repo.DoltDatabase != "d" {
			t.Fatalf("open #%d: preserved repo = %+v, %v", i, repo, err)
		}
		syncState, err := s.GetPRSyncState(ctx, "o/old", 7)
		if err != nil || syncState.Status != PRSyncSynced || syncState.HeadSHA != "h1" {
			t.Fatalf("open #%d: preserved pr sync state = %+v, %v", i, syncState, err)
		}
		if n, err := s.CountSupervisorBudgetSince(ctx, "o/old", BudgetActionFixBead, "b-1", t0); err != nil || n != 1 {
			t.Fatalf("open #%d: preserved budget rows = %d, %v; want 1", i, n, err)
		}
		if i == 0 {
			if err := s.UpsertReleasePR(ctx, wantPR); err != nil {
				t.Fatalf("UpsertReleasePR after upgrade: %v", err)
			}
		}
		gotPR, err := s.GetReleasePR(ctx, "o/old", 42)
		if err != nil || !reflect.DeepEqual(gotPR, wantPR) {
			t.Fatalf("open #%d: GetReleasePR = %+v, %v; want %+v", i, gotPR, err, wantPR)
		}
		_ = s.Close()
	}
}

// TestMigrateV6ToV8AddsLeaseReport upgrades a store frozen at schema v6
// holding a live lease: the lease reads back with an empty report, and a
// report saved after the upgrade survives a reopen.
func TestMigrateV6ToV8AddsLeaseReport(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version > 6 {
			continue
		}
		if err := applyMigration(ctx, db, dialect{}, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/old', 'h', 3306, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_leases (lease_id, hub_repo_id, bead_id, worker_client_id, worker_session_id,
  fencing_token, state, claimed_at, expires_at, updated_at)
VALUES ('L1', 'o/old', 'b1', 'w', 's', 1, 'active', ?, ?, ?)`, formatTime(t0), formatTime(t0.Add(time.Hour)), formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	for i := 0; i < 2; i++ { // upgrade and save a report, then reopen
		s, err := Open(ctx, Config{DSN: path})
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		l, err := s.GetLease(ctx, "L1")
		if err != nil {
			t.Fatalf("open #%d: GetLease: %v", i, err)
		}
		if i == 0 {
			if l.State != LeaseActive || l.ReportOutcome != "" || l.ReportDetail != "" {
				t.Fatalf("upgraded lease = %+v", l)
			}
			if err := s.TransitionLease(ctx, LeaseTransition{
				LeaseID: "L1", Fencing: 1, From: []LeaseState{LeaseActive}, To: LeaseCompleting, Now: t0,
				Report: &LeaseReport{Outcome: "parked", Detail: "needs a human"},
			}); err != nil {
				t.Fatal(err)
			}
		} else if l.State != LeaseCompleting || l.ReportOutcome != "parked" || l.ReportDetail != "needs a human" {
			t.Fatalf("reopened lease = %+v", l)
		}
		_ = s.Close()
	}
}

func testReleasePRs(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/other")
	if _, err := s.GetReleasePR(ctx, "o/r", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleasePR before write = %v", err)
	}
	base := ReleasePR{HubRepoID: "o/r", PRNumber: 1, HeadRef: "release-please--branches--main", State: ReleasePRDiscovered}
	if err := s.UpsertReleasePR(ctx, ReleasePR{HubRepoID: "ghost", PRNumber: 1, HeadRef: "h", State: ReleasePRDiscovered, FirstSeenAt: t0, UpdatedAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upsert for unknown repo = %v", err)
	}
	bad := base
	bad.State = "bogus"
	if err := s.UpsertReleasePR(ctx, bad); err == nil {
		t.Fatal("invalid state accepted")
	}
	bad = base
	bad.BumpKind = "bogus"
	if err := s.UpsertReleasePR(ctx, bad); err == nil {
		t.Fatal("invalid bump_kind accepted")
	}

	// Unset base_ref and bump_kind take their defaults.
	if err := s.UpsertReleasePR(ctx, base); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetReleasePR(ctx, "o/r", 1); err != nil || got.BaseRef != "main" || got.BumpKind != ReleasePRBumpMajor {
		t.Fatalf("release pr defaults = %+v, %v", got, err)
	}
	if err := s.DeleteReleasePR(ctx, "o/r", 1); err != nil {
		t.Fatal(err)
	}

	nudged, merged, synced := t0.Add(time.Minute), t0.Add(2*time.Minute), t0.Add(30*time.Second)
	first := ReleasePR{HubRepoID: "o/r", PRNumber: 7, HeadRef: "release-please--branches--main--components--pkg", BaseRef: "main",
		Component: "pkg", Version: "1.2.0", BumpKind: ReleasePRBumpMinor, Title: "chore: release 1.2.0", URL: "https://x/pr/7",
		HeadSHA: "h1", BaseSHA: "b1", State: ReleasePRNudged, CIState: "unknown", Mergeable: "MERGEABLE", MergeStateStatus: "BEHIND",
		FirstSeenAt: t0, NudgeSHA: "h1", NudgedAt: &nudged, SyncPair: "h1:b1", SyncAttempts: 1, LastSyncAt: &synced,
		ApprovalID: "A1", MergeSHA: "m1", MergedAt: &merged, ReleaseRunID: "99", ReleaseRunURL: "https://x/run/99",
		ReleaseTag: "pkg-v1.2.0", LastError: "boom", UpdatedAt: t0.Add(time.Hour)}
	if err := s.UpsertReleasePR(ctx, first); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetReleasePR(ctx, "o/r", 7); err != nil || !reflect.DeepEqual(got, first) {
		t.Fatalf("GetReleasePR = %+v, %v; want %+v", got, err, first)
	}

	// Upsert replaces, including clearing optional timestamps.
	second := first
	second.State, second.HeadSHA, second.NudgedAt, second.MergedAt, second.UpdatedAt = ReleasePRHeld, "h2", nil, nil, t0.Add(2*time.Hour)
	if err := s.UpsertReleasePR(ctx, second); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetReleasePR(ctx, "o/r", 7); err != nil || !reflect.DeepEqual(got, second) {
		t.Fatalf("GetReleasePR after replace = %+v, %v; want %+v", got, err, second)
	}

	for _, p := range []ReleasePR{
		{HubRepoID: "o/r", PRNumber: 3, State: ReleasePRAwaitingCI},
		{HubRepoID: "o/other", PRNumber: 2, State: ReleasePRHeld},
	} {
		p.HeadRef, p.FirstSeenAt, p.UpdatedAt = "release-please--x", t0, t0
		if err := s.UpsertReleasePR(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	keys := func(f ReleasePRFilter) []string {
		t.Helper()
		list, err := s.ListReleasePRs(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range list {
			out = append(out, fmt.Sprintf("%s#%d", p.HubRepoID, p.PRNumber))
		}
		return out
	}
	for name, tc := range map[string]struct {
		f    ReleasePRFilter
		want []string
	}{
		"all":            {ReleasePRFilter{}, []string{"o/other#2", "o/r#3", "o/r#7"}},
		"repo":           {ReleasePRFilter{HubRepoID: "o/r"}, []string{"o/r#3", "o/r#7"}},
		"state":          {ReleasePRFilter{States: []string{ReleasePRHeld}}, []string{"o/other#2", "o/r#7"}},
		"multi state":    {ReleasePRFilter{States: []string{ReleasePRHeld, ReleasePRAwaitingCI}}, []string{"o/other#2", "o/r#3", "o/r#7"}},
		"repo and state": {ReleasePRFilter{HubRepoID: "o/r", States: []string{ReleasePRHeld}}, []string{"o/r#7"}},
		"no match":       {ReleasePRFilter{HubRepoID: "o/r", States: []string{ReleasePRReleased}}, nil},
	} {
		if got := keys(tc.f); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("ListReleasePRs %s = %v, want %v", name, got, tc.want)
		}
	}

	if err := s.DeleteReleasePR(ctx, "o/r", 3); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteReleasePR(ctx, "o/r", 3); err != nil {
		t.Fatalf("idempotent delete: %v", err)
	}
	if _, err := s.GetReleasePR(ctx, "o/r", 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleasePR after delete = %v", err)
	}

	// Deleting a repo cascades to its release PRs and leaves others alone.
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if got := keys(ReleasePRFilter{}); !reflect.DeepEqual(got, []string{"o/other#2"}) {
		t.Fatalf("release prs after repo delete = %v", got)
	}
}

func testFlowState(t *testing.T, s Store) {
	ctx := context.Background()
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	if _, err := s.GetFlowState(ctx, "alerts", "k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFlowState absent: got %v, want ErrNotFound", err)
	}
	if err := s.PutFlowState(ctx, FlowState{FlowName: "", StateKey: "k1"}); err == nil {
		t.Fatal("PutFlowState accepted empty flow_name")
	}
	if err := s.PutFlowState(ctx, FlowState{FlowName: "alerts", StateKey: ""}); err == nil {
		t.Fatal("PutFlowState accepted empty state_key")
	}

	// Defaults: SchemaVersion 0 -> 1, StateJSON "" -> "{}", zero UpdatedAt -> now.
	if err := s.PutFlowState(ctx, FlowState{FlowName: "alerts", StateKey: "b"}); err != nil {
		t.Fatalf("PutFlowState defaults: %v", err)
	}
	got, err := s.GetFlowState(ctx, "alerts", "b")
	if err != nil {
		t.Fatalf("GetFlowState b: %v", err)
	}
	if got.SchemaVersion != 1 || got.StateJSON != "{}" || got.UpdatedAt.IsZero() {
		t.Fatalf("unexpected defaults: %+v", got)
	}

	// Overwrite semantics + explicit fields.
	if err := s.PutFlowState(ctx, FlowState{
		FlowName:      "alerts",
		StateKey:      "b",
		SchemaVersion: 2,
		StateJSON:     `{"count":3}`,
		UpdatedAt:     t0,
	}); err != nil {
		t.Fatalf("PutFlowState overwrite: %v", err)
	}
	got, err = s.GetFlowState(ctx, "alerts", "b")
	if err != nil {
		t.Fatalf("GetFlowState b after overwrite: %v", err)
	}
	if got.SchemaVersion != 2 || got.StateJSON != `{"count":3}` || !got.UpdatedAt.Equal(t0) {
		t.Fatalf("unexpected overwritten row: %+v", got)
	}

	// Second key in same flow + key in another flow; ListFlowStates orders by state_key.
	if err := s.PutFlowState(ctx, FlowState{FlowName: "alerts", StateKey: "a", StateJSON: `{"a":1}`, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutFlowState(ctx, FlowState{FlowName: "other", StateKey: "x", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListFlowStates(ctx, "alerts")
	if err != nil {
		t.Fatalf("ListFlowStates: %v", err)
	}
	if len(list) != 2 || list[0].StateKey != "a" || list[1].StateKey != "b" {
		t.Fatalf("ListFlowStates order/len = %+v", list)
	}

	// Delete + idempotent re-delete.
	if err := s.DeleteFlowState(ctx, "alerts", "a"); err != nil {
		t.Fatalf("DeleteFlowState: %v", err)
	}
	if err := s.DeleteFlowState(ctx, "alerts", "a"); err != nil {
		t.Fatalf("DeleteFlowState idempotent: %v", err)
	}
	if _, err := s.GetFlowState(ctx, "alerts", "a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFlowState after delete: got %v, want ErrNotFound", err)
	}
}

// testSupervisorBudgets covers hub-repo and standalone (NULL hub_repo_id)
// rows, the rolling-window count boundary, dedup lookup, pruning, and the
// cascade from DeleteRepo.
func testSupervisorBudgets(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/keep")
	window := t0.Add(-24 * time.Hour)
	record := func(e BudgetEntry) BudgetEntry {
		t.Helper()
		got, err := s.RecordSupervisorBudget(ctx, e)
		if err != nil {
			t.Fatalf("RecordSupervisorBudget(%+v): %v", e, err)
		}
		return got
	}

	// Hub-repo row (scope = repo id) and standalone row (scope = client:<id>, no repo).
	hub := record(BudgetEntry{ScopeKey: "o/r", HubRepoID: "o/r", Action: BudgetActionKillPane, TargetKey: "pane-1",
		ActorRole: "supervisor", ActorName: "sup", CreatedAt: t0})
	if hub.EntryID == "" {
		t.Fatal("entry id not generated")
	}
	record(BudgetEntry{ScopeKey: "client:c1", Action: BudgetActionKillPane, TargetKey: "pane-1", CreatedAt: t0})
	_ = record(BudgetEntry{ScopeKey: "o/keep", HubRepoID: "o/keep", Action: BudgetActionKillPane, TargetKey: "pane-1", CreatedAt: t0})

	if _, err := s.RecordSupervisorBudget(ctx, BudgetEntry{ScopeKey: "x", HubRepoID: "ghost", Action: BudgetActionKillPane,
		TargetKey: "p", CreatedAt: t0}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown hub repo = %v, want ErrNotFound", err)
	}
	if _, err := s.RecordSupervisorBudget(ctx, BudgetEntry{ScopeKey: "o/r", Action: "bogus", TargetKey: "p", CreatedAt: t0}); err == nil {
		t.Fatal("invalid action accepted")
	}

	count := func(scope string, since time.Time) int {
		t.Helper()
		n, err := s.CountSupervisorBudgetSince(ctx, scope, BudgetActionKillPane, "pane-1", since)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count("o/r", window); n != 1 {
		t.Fatalf("hub count = %d, want 1", n)
	}
	if n := count("client:c1", window); n != 1 {
		t.Fatalf("standalone count = %d, want 1", n)
	}

	// Rolling 24h boundary: an entry exactly at the window start counts; one
	// nanosecond earlier does not.
	record(BudgetEntry{ScopeKey: "client:c1", Action: BudgetActionKillPane, TargetKey: "pane-1", CreatedAt: window})
	record(BudgetEntry{ScopeKey: "client:c1", Action: BudgetActionKillPane, TargetKey: "pane-1", CreatedAt: window.Add(-time.Nanosecond)})
	if n := count("client:c1", window); n != 2 {
		t.Fatalf("boundary count = %d, want 2 (inclusive start, exclusive before)", n)
	}
	if n := s2count(t, s, "client:c1", BudgetActionFixBead, "pane-1", window); n != 0 {
		t.Fatalf("other action leaked into count: %d", n)
	}

	// Dedup: hit, miss (other key), and outside the window.
	dedupAt := t0.Add(-time.Hour)
	fix := record(BudgetEntry{ScopeKey: "o/r", HubRepoID: "o/r", Action: BudgetActionFixBead, TargetKey: "repo",
		DedupKey: "k1", LinkedBeadID: "bd-9", CreatedAt: dedupAt})
	if got, err := s.FindActiveBudgetByDedup(ctx, "o/r", "k1", window); err != nil || got.EntryID != fix.EntryID ||
		got.LinkedBeadID != "bd-9" || !got.CreatedAt.Equal(dedupAt) || got.HubRepoID != "o/r" {
		t.Fatalf("dedup hit = %+v, %v", got, err)
	}
	if _, err := s.FindActiveBudgetByDedup(ctx, "o/r", "other", window); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dedup miss = %v", err)
	}
	if _, err := s.FindActiveBudgetByDedup(ctx, "o/r", "k1", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dedup outside window = %v", err)
	}
	if _, err := s.FindActiveBudgetByDedup(ctx, "o/r", "", window); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty dedup key = %v", err)
	}

	// Prune drops only entries strictly before the cutoff, across scopes.
	if err := s.PruneSupervisorBudgetsBefore(ctx, window); err != nil {
		t.Fatal(err)
	}
	if n := count("client:c1", window.Add(-time.Hour)); n != 2 {
		t.Fatalf("prune removed entries at/after cutoff: count = %d", n)
	}
	if n := count("client:c1", window); n != 2 {
		t.Fatalf("after prune count = %d, want 2", n)
	}
	if _, err := s.FindActiveBudgetByDedup(ctx, "o/r", "k1", window.Add(-time.Hour)); err != nil {
		t.Fatalf("recent dedup entry pruned: %v", err)
	}

	// Repo delete cascades hub rows only; the standalone client row survives.
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	if n := count("o/r", window.Add(-time.Hour)); n != 0 {
		t.Fatalf("hub budget rows survived repo delete: %d", n)
	}
	if _, err := s.FindActiveBudgetByDedup(ctx, "o/r", "k1", window.Add(-time.Hour)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dedup row survived repo delete: %v", err)
	}
	if n := count("client:c1", window); n != 2 {
		t.Fatalf("standalone rows affected by repo delete: %d", n)
	}
	if n := count("o/keep", window); n != 1 {
		t.Fatalf("unrelated repo rows affected: %d", n)
	}
}

func s2count(t *testing.T, s Store, scope, action, target string, since time.Time) int {
	t.Helper()
	n, err := s.CountSupervisorBudgetSince(context.Background(), scope, action, target, since)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMigrateV4ToV5 upgrades a store frozen at schema v4 and verifies the
// budget table accepts both hub-repo and standalone (NULL hub_repo_id) rows.
func TestMigrateV4ToV5(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d := dialect{}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:4] {
		if err := applyMigration(ctx, db, d, m, t0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/old', 'h', 1, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.RecordSupervisorBudget(ctx, BudgetEntry{ScopeKey: "o/old", HubRepoID: "o/old",
		Action: BudgetActionLeaseAbort, TargetKey: "L1", CreatedAt: t0}); err != nil {
		t.Fatalf("hub row after upgrade: %v", err)
	}
	if _, err := s.RecordSupervisorBudget(ctx, BudgetEntry{ScopeKey: "client:c1",
		Action: BudgetActionLeaseAbort, TargetKey: "L1", CreatedAt: t0}); err != nil {
		t.Fatalf("standalone row after upgrade: %v", err)
	}
	if n, err := s.CountSupervisorBudgetSince(ctx, "o/old", BudgetActionLeaseAbort, "L1", t0); err != nil || n != 1 {
		t.Fatalf("count after upgrade = %d, %v", n, err)
	}
}

func testDeployAuth(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	if _, err := s.GetDeployAuth(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDeployAuth before write = %v", err)
	}
	exp := t0.Add(time.Hour)
	base := DeployAuth{HubRepoID: "o/r", GrantedBy: "alice", GrantedAt: t0, ExpiresAt: &exp, Note: "ship it"}

	ghost := base
	ghost.HubRepoID = "ghost"
	if _, err := s.PutDeployAuth(ctx, ghost); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PutDeployAuth unknown repo = %v; want ErrNotFound", err)
	}
	both := base
	both.NoExpiry = true
	if _, err := s.PutDeployAuth(ctx, both); err == nil {
		t.Fatal("PutDeployAuth with NoExpiry and ExpiresAt succeeded")
	}
	neither := base
	neither.ExpiresAt = nil
	if _, err := s.PutDeployAuth(ctx, neither); err == nil {
		t.Fatal("PutDeployAuth with neither NoExpiry nor ExpiresAt succeeded")
	}

	put, err := s.PutDeployAuth(ctx, base)
	if err != nil {
		t.Fatalf("PutDeployAuth: %v", err)
	}
	if put.GrantID == "" {
		t.Fatal("PutDeployAuth did not generate a grant id")
	}
	got, err := s.GetDeployAuth(ctx, "o/r")
	if err != nil || !reflect.DeepEqual(got, put) {
		t.Fatalf("GetDeployAuth = %+v, %v; want %+v", got, err, put)
	}
	if !got.ActiveAt(t0) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) || got.Note != "ship it" || got.GrantedBy != "alice" {
		t.Fatalf("stored grant = %+v", got)
	}

	replaced, err := s.PutDeployAuth(ctx, DeployAuth{HubRepoID: "o/r", GrantID: "g2", GrantedBy: "bob", GrantedAt: t0, NoExpiry: true})
	if err != nil || replaced.GrantID != "g2" || replaced.GrantedBy != "bob" || !replaced.NoExpiry || replaced.ExpiresAt != nil {
		t.Fatalf("replacing PutDeployAuth = %+v, %v", replaced, err)
	}

	revokeAt := t0.Add(time.Minute)
	rev, ok, err := s.RevokeDeployAuth(ctx, "o/r", "carol", "stop", revokeAt)
	if err != nil || !ok || rev.RevokedBy != "carol" || rev.RevokeNote != "stop" || rev.RevokedAt == nil || !rev.RevokedAt.Equal(revokeAt) {
		t.Fatalf("RevokeDeployAuth active = %+v, %v, %v", rev, ok, err)
	}
	if rev.ActiveAt(revokeAt) {
		t.Fatal("revoked grant is active")
	}
	again, ok, err := s.RevokeDeployAuth(ctx, "o/r", "dave", "later", revokeAt.Add(time.Hour))
	if err != nil || ok || !reflect.DeepEqual(again, rev) {
		t.Fatalf("second revoke = %+v, %v, %v; want unchanged %+v, false", again, ok, err, rev)
	}

	// A put after a revoke is a fresh grant.
	fresh, err := s.PutDeployAuth(ctx, DeployAuth{HubRepoID: "o/r", GrantedBy: "alice", GrantedAt: revokeAt, ExpiresAt: &exp})
	if err != nil || fresh.GrantID == "" || fresh.GrantID == "g2" || fresh.RevokedAt != nil || fresh.RevokedBy != "" || fresh.RevokeNote != "" {
		t.Fatalf("PutDeployAuth after revoke = %+v, %v", fresh, err)
	}

	// An expired grant is not revoked.
	expired, ok, err := s.RevokeDeployAuth(ctx, "o/r", "carol", "late", exp)
	if err != nil || ok || expired.RevokedAt != nil || !reflect.DeepEqual(expired, fresh) {
		t.Fatalf("revoke expired = %+v, %v, %v", expired, ok, err)
	}

	mustRepo(t, s, "o/empty")
	if z, ok, err := s.RevokeDeployAuth(ctx, "o/empty", "carol", "x", t0); err != nil || ok || !reflect.DeepEqual(z, DeployAuth{}) {
		t.Fatalf("revoke without a row = %+v, %v, %v", z, ok, err)
	}

	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if _, err := s.GetDeployAuth(ctx, "o/r"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetDeployAuth after repo delete = %v; want ErrNotFound", err)
	}
}

func TestDeployAuthActiveAt(t *testing.T) {
	exp := t0.Add(time.Hour)
	revoked := t0
	tests := []struct {
		name string
		d    DeployAuth
		now  time.Time
		want bool
	}{
		{"one nanosecond before expiry", DeployAuth{GrantID: "g", ExpiresAt: &exp}, exp.Add(-time.Nanosecond), true},
		{"exactly at expiry", DeployAuth{GrantID: "g", ExpiresAt: &exp}, exp, false},
		{"after expiry", DeployAuth{GrantID: "g", ExpiresAt: &exp}, exp.Add(time.Nanosecond), false},
		{"no expiry", DeployAuth{GrantID: "g", NoExpiry: true}, exp.Add(1000 * time.Hour), true},
		{"nil expiry without no_expiry fails closed", DeployAuth{GrantID: "g"}, t0, false},
		{"empty grant id", DeployAuth{NoExpiry: true}, t0, false},
		{"revoked", DeployAuth{GrantID: "g", NoExpiry: true, RevokedAt: &revoked}, t0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.d.ActiveAt(tt.now); got != tt.want {
				t.Fatalf("ActiveAt(%v) = %v; want %v", tt.now, got, tt.want)
			}
		})
	}
}

func testReleasePipeline(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/other")

	// ---- ReleasePlans: Put, Get, Update, List, FreezeQueued ----
	if _, err := s.GetReleasePlan(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleasePlan(missing) = %v, want ErrNotFound", err)
	}
	if _, err := s.PutReleasePlan(ctx, ReleasePlan{
		HubRepoID: "ghost/repo", Archetype: ReleaseArchetypeVersionedArtifact,
		TrainKind: ReleaseTrainKindPatch, State: ReleasePlanDraft, CreatedAt: t0,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PutReleasePlan(ghost repo) = %v, want ErrNotFound", err)
	}

	p1, err := s.PutReleasePlan(ctx, ReleasePlan{
		PlanID:                  "plan-1",
		HubRepoID:               "o/r",
		Archetype:               ReleaseArchetypeVersionedArtifact,
		Component:               "lotan",
		TrainKind:               ReleaseTrainKindSolo,
		State:                   ReleasePlanAwaitingPlanApproval,
		TargetVersion:           "v0.20.0",
		RiskScore:               65,
		RiskReasonsJSON:         `["db-migration"]`,
		ItemsJSON:               `[{"pr":101}]`,
		MigrationVersionsJSON:   `[9]`,
		RequiresPlanApproval:    true,
		RequiresPromoteApproval: true,
		RequiresStaging:         true,
		PlanApprovalID:          "relplan-abc",
		CreatedBy:               "supervisor",
		CreatedAt:               t0,
		UpdatedAt:               t0,
	})
	if err != nil {
		t.Fatalf("PutReleasePlan(plan-1): %v", err)
	}
	if p1.MaxRCCycles != 2 {
		t.Fatalf("default MaxRCCycles = %d, want 2", p1.MaxRCCycles)
	}
	if _, err := s.PutReleasePlan(ctx, p1); !errors.Is(err, ErrReleasePlanExists) {
		t.Fatalf("duplicate PutReleasePlan = %v, want ErrReleasePlanExists", err)
	}
	gotPlan, err := s.GetReleasePlan(ctx, "plan-1")
	if err != nil || !reflect.DeepEqual(gotPlan, p1) {
		t.Fatalf("GetReleasePlan = (%+v, %v), want %+v", gotPlan, err, p1)
	}

	prevState := p1.State
	p1.State = ReleasePlanQualifying
	p1.RCTag = "v0.20.0-rc.1.abcdef1"
	p1.RCHeadSHA = "abcdef1234567890"
	p1.RCCyclesUsed = 1
	p1.WaitingReason = "waiting: release owned by aaron"
	p1.UpdatedAt = t0.Add(time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, p1, prevState); err != nil {
		t.Fatalf("UpdateReleasePlanIfState: %v", err)
	}
	if got, err := s.GetReleasePlan(ctx, "plan-1"); err != nil || got.WaitingReason != p1.WaitingReason || got.FreezeReason != "" {
		t.Fatalf("GetReleasePlan after waiting update = (%+v, %v), want waiting_reason=%q freeze_reason=\"\"", got, err, p1.WaitingReason)
	}
	if err := s.UpdateReleasePlanIfState(ctx, ReleasePlan{
		PlanID: "missing", Archetype: ReleaseArchetypeVersionedArtifact,
		TrainKind: ReleaseTrainKindPatch, State: ReleasePlanActive, UpdatedAt: t0,
	}, ReleasePlanActive); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleasePlanIfState(missing) = %v, want ErrNotFound", err)
	}

	// Seed additional plans across states and repos to verify List and FreezeQueued.
	for _, pl := range []ReleasePlan{
		{PlanID: "plan-active", HubRepoID: "o/r", Archetype: ReleaseArchetypeVersionedArtifact, Component: "lotan", TrainKind: ReleaseTrainKindBatchable, State: ReleasePlanActive, CreatedAt: t0, UpdatedAt: t0.Add(2 * time.Minute)},
		{PlanID: "plan-released", HubRepoID: "o/r", Archetype: ReleaseArchetypeVersionedArtifact, Component: "lotan", TrainKind: ReleaseTrainKindPatch, State: ReleasePlanReleased, CreatedAt: t0, UpdatedAt: t0.Add(3 * time.Minute)},
		{PlanID: "plan-human", HubRepoID: "o/r", Archetype: ReleaseArchetypeVersionedArtifact, Component: "lotan", TrainKind: ReleaseTrainKindSolo, State: ReleasePlanNeedsHuman, CreatedAt: t0, UpdatedAt: t0.Add(4 * time.Minute)},
		{PlanID: "plan-other", HubRepoID: "o/other", Archetype: ReleaseArchetypeContinuousGitOps, Component: "infra", TrainKind: ReleaseTrainKindPatch, State: ReleasePlanActive, CreatedAt: t0, UpdatedAt: t0.Add(5 * time.Minute)},
	} {
		if _, err := s.PutReleasePlan(ctx, pl); err != nil {
			t.Fatalf("PutReleasePlan(%s): %v", pl.PlanID, err)
		}
	}

	listed, err := s.ListReleasePlans(ctx, ReleasePlanFilter{
		HubRepoID: "o/r",
		States:    []string{ReleasePlanActive, ReleasePlanQualifying},
	})
	if err != nil || len(listed) != 2 || listed[0].PlanID != "plan-active" || listed[1].PlanID != "plan-1" {
		t.Fatalf("ListReleasePlans = (%+v, %v), want [plan-active, plan-1]", listed, err)
	}

	frozenN, err := s.FreezeQueuedReleasePlans(ctx, "o/r", "soak failure", t0.Add(10*time.Minute))
	if err != nil || frozenN != 2 {
		t.Fatalf("FreezeQueuedReleasePlans = (%d, %v), want 2", frozenN, err)
	}
	if p, err := s.GetReleasePlan(ctx, "plan-1"); err != nil || p.State != ReleasePlanFrozen || p.FreezeReason != "soak failure" {
		t.Fatalf("plan-1 after freeze = (%+v, %v)", p, err)
	}
	// Pre-freeze states are recorded atomically in hub_flow_state.
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-1"); err != nil || from != ReleasePlanQualifying {
		t.Fatalf("GetReleasePlanFreezeState(plan-1) = (%q, %v), want qualifying", from, err)
	}
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-active"); err != nil || from != ReleasePlanActive {
		t.Fatalf("GetReleasePlanFreezeState(plan-active) = (%q, %v), want active", from, err)
	}
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-released"); err != nil || from != "" {
		t.Fatalf("GetReleasePlanFreezeState(plan-released) = (%q, %v), want empty", from, err)
	}
	// Double-freeze via UpdateReleasePlanIfState leaves pre-freeze state untouched.
	p1Frozen, err := s.GetReleasePlan(ctx, "plan-1")
	if err != nil {
		t.Fatal(err)
	}
	p1Frozen.FreezeReason = "double freeze"
	p1Frozen.UpdatedAt = t0.Add(11 * time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, p1Frozen, ReleasePlanFrozen); err != nil {
		t.Fatalf("double-freeze UpdateReleasePlanIfState: %v", err)
	}
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-1"); err != nil || from != ReleasePlanQualifying {
		t.Fatalf("GetReleasePlanFreezeState after double-freeze = (%q, %v), want qualifying", from, err)
	}
	// Unfreezing clears the recorded pre-freeze state in the same tx.
	p1Unfrozen := p1Frozen
	p1Unfrozen.State, p1Unfrozen.FreezeReason, p1Unfrozen.UpdatedAt = ReleasePlanQualifying, "", t0.Add(12*time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, p1Unfrozen, ReleasePlanFrozen); err != nil {
		t.Fatalf("unfreeze UpdateReleasePlanIfState: %v", err)
	}
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-1"); err != nil || from != "" {
		t.Fatalf("GetReleasePlanFreezeState after unfreeze = (%q, %v), want empty", from, err)
	}
	// Re-freezing via UpdateReleasePlanIfState records the new pre-freeze state.
	p1Refrozen := p1Unfrozen
	p1Refrozen.State, p1Refrozen.FreezeReason, p1Refrozen.UpdatedAt = ReleasePlanFrozen, "re-frozen", t0.Add(13*time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, p1Refrozen, ReleasePlanQualifying); err != nil {
		t.Fatalf("re-freeze UpdateReleasePlanIfState: %v", err)
	}
	if from, err := s.GetReleasePlanFreezeState(ctx, "plan-1"); err != nil || from != ReleasePlanQualifying {
		t.Fatalf("GetReleasePlanFreezeState after re-freeze = (%q, %v), want qualifying", from, err)
	}
	if p, err := s.GetReleasePlan(ctx, "plan-released"); err != nil || p.State != ReleasePlanReleased {
		t.Fatalf("released plan mutated by freeze: %+v, %v", p, err)
	}
	if p, err := s.GetReleasePlan(ctx, "plan-human"); err != nil || p.State != ReleasePlanNeedsHuman {
		t.Fatalf("needs_human plan mutated by freeze: %+v, %v", p, err)
	}
	if p, err := s.GetReleasePlan(ctx, "plan-other"); err != nil || p.State != ReleasePlanActive {
		t.Fatalf("other repo plan mutated by freeze: %+v, %v", p, err)
	}

	// ---- ReleaseQualifications: idempotent upsert, latest-for-SHA, supersede ----
	if _, err := s.GetReleaseQualification(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleaseQualification(missing) = %v, want ErrNotFound", err)
	}
	if _, err := s.LatestQualificationForSHA(ctx, "o/r", "sha-none", "lotan"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LatestQualificationForSHA(missing) = %v, want ErrNotFound", err)
	}

	q1, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID:            "q-1",
		HubRepoID:         "o/r",
		PlanID:            "plan-1",
		HeadSHA:           "sha-old",
		RCTag:             "v0.20.0-rc.1.shaold",
		Component:         "lotan",
		Cycle:             1,
		Status:            ReleaseQualRunning,
		Layer1Status:      ReleaseCheckRunning,
		GoldenTierAStatus: ReleaseCheckPending,
		StartedAt:         t0,
		UpdatedAt:         t0,
	})
	if err != nil {
		t.Fatalf("UpsertReleaseQualification(q-1): %v", err)
	}

	// Second upsert for the same (hub_repo_id, head_sha, component, cycle) with a
	// colliding different QualID fails with ErrReleaseQualConflict without overwriting.
	doneAt := t0.Add(5 * time.Minute)
	if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID:    "q-dup-collides",
		HubRepoID: "o/r",
		PlanID:    "plan-1",
		HeadSHA:   "sha-old",
		Component: "lotan",
		Cycle:     1,
		Status:    ReleaseQualFailed,
		StartedAt: t0.Add(time.Hour),
		UpdatedAt: doneAt,
	}); !errors.Is(err, ErrReleaseQualConflict) {
		t.Fatalf("UpsertReleaseQualification(colliding qualId) err = %v, want ErrReleaseQualConflict", err)
	}

	// Second upsert for the same (hub_repo_id, head_sha, component, cycle) with an
	// empty QualID updates in place while preserving the original QualID & StartedAt.
	q1Updated, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		HubRepoID:         "o/r",
		PlanID:            "plan-1",
		HeadSHA:           "sha-old",
		RCTag:             "v0.20.0-rc.1.shaold",
		Component:         "lotan",
		Cycle:             1,
		Status:            ReleaseQualFailed,
		Layer1Status:      ReleaseCheckPassed,
		Layer1DurationMS:  42000,
		Layer2Status:      ReleaseCheckFailed,
		Layer2DurationMS:  18000,
		GoldenTierAStatus: ReleaseCheckPassed,
		GoldenTierBStatus: ReleaseCheckFailed,
		GoldenCostUSD:     1.25,
		AttestationJSON:   `{"verdict":"fail"}`,
		FiledBeadsJSON:    `["lotan-bug1"]`,
		StartedAt:         t0.Add(time.Hour),
		CompletedAt:       &doneAt,
		UpdatedAt:         doneAt,
	})
	if err != nil {
		t.Fatalf("UpsertReleaseQualification(idempotent): %v", err)
	}
	if q1Updated.QualID != q1.QualID || !q1Updated.StartedAt.Equal(t0) || q1Updated.Status != ReleaseQualFailed ||
		q1Updated.Layer1DurationMS != 42000 || q1Updated.GoldenCostUSD != 1.25 || q1Updated.CompletedAt == nil || !q1Updated.CompletedAt.Equal(doneAt) {
		t.Fatalf("idempotent upsert mismatch: %+v", q1Updated)
	}

	// Cycle 2 on the same SHA becomes the latest for that SHA.
	q2, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-2", HubRepoID: "o/r", PlanID: "plan-1", HeadSHA: "sha-old",
		Component: "lotan", Cycle: 2, Status: ReleaseQualPassed,
		Layer1Status: ReleaseCheckPassed, Layer2Status: ReleaseCheckPassed,
		GoldenTierAStatus: ReleaseCheckPassed, GoldenTierBStatus: ReleaseCheckPassed,
		StartedAt: doneAt, UpdatedAt: doneAt.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("UpsertReleaseQualification(q-2): %v", err)
	}
	latest, err := s.LatestQualificationForSHA(ctx, "o/r", "sha-old", "lotan")
	if err != nil || latest.QualID != q2.QualID || latest.Cycle != 2 {
		t.Fatalf("LatestQualificationForSHA = (%+v, %v), want q-2 cycle 2", latest, err)
	}

	// New SHA qualification + another component row.
	qNew, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-new", HubRepoID: "o/r", PlanID: "plan-1", HeadSHA: "sha-new",
		Component: "lotan", Cycle: 1, Status: ReleaseQualQueued,
		StartedAt: doneAt.Add(2 * time.Minute), UpdatedAt: doneAt.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("UpsertReleaseQualification(q-new): %v", err)
	}
	if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-other-comp", HubRepoID: "o/r", PlanID: "plan-1", HeadSHA: "sha-old",
		Component: "other-comp", Cycle: 1, Status: ReleaseQualPassed,
		StartedAt: t0, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification(other-comp): %v", err)
	}
	if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-other-repo", HubRepoID: "o/other", HeadSHA: "sha-old",
		Component: "lotan", Cycle: 1, Status: ReleaseQualPassed,
		StartedAt: t0, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification(other-repo): %v", err)
	}

	if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-waived", HubRepoID: "o/r", PlanID: "plan-1", HeadSHA: "sha-waived",
		Component: "lotan", Cycle: 1, Status: ReleaseQualWaived,
		WaivedBy: "alice", WaiverRole: "admin", WaiverReason: "verified",
		StartedAt: t0, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification(q-waived): %v", err)
	}

	supersededN, err := s.SupersedeOldQualifications(ctx, "o/r", "lotan", "SHA-NEW", t0.Add(20*time.Minute))
	if err != nil || supersededN != 2 {
		t.Fatalf("SupersedeOldQualifications = (%d, %v), want 2", supersededN, err)
	}
	if g, err := s.GetReleaseQualification(ctx, "q-waived"); err != nil || g.Status != ReleaseQualWaived {
		t.Fatalf("waived qualification mutated by supersede = (%+v, %v), want waived", g, err)
	}
	if g, err := s.GetReleaseQualification(ctx, q2.QualID); err != nil || g.Status != ReleaseQualSuperseded {
		t.Fatalf("q-2 after supersede = (%+v, %v), want superseded", g, err)
	}
	if g, err := s.GetReleaseQualification(ctx, qNew.QualID); err != nil || g.Status != ReleaseQualQueued {
		t.Fatalf("q-new mutated by supersede = (%+v, %v)", g, err)
	}
	if g, err := s.GetReleaseQualification(ctx, "q-other-comp"); err != nil || g.Status != ReleaseQualPassed {
		t.Fatalf("other component mutated by supersede = (%+v, %v)", g, err)
	}
	if g, err := s.GetReleaseQualification(ctx, "q-other-repo"); err != nil || g.Status != ReleaseQualPassed {
		t.Fatalf("other repo mutated by supersede = (%+v, %v)", g, err)
	}

	quals, err := s.ListReleaseQualifications(ctx, ReleaseQualificationFilter{HubRepoID: "o/r", Status: ReleaseQualSuperseded})
	if err != nil || len(quals) != 2 {
		t.Fatalf("ListReleaseQualifications(superseded) = (%+v, %v), want 2", quals, err)
	}

	// SupersedeOldQualificationsBefore must leave qualifications started after
	// observedAt untouched (stale observation race) while still superseding
	// non-waived rows started at or before observedAt.
	if _, err := s.UpsertReleaseQualification(ctx, ReleaseQualification{
		QualID: "q-newer", HubRepoID: "o/r", PlanID: "plan-1", HeadSHA: "sha-newer",
		Component: "lotan", Cycle: 1, Status: ReleaseQualFailed,
		StartedAt: t0.Add(25 * time.Minute), UpdatedAt: t0.Add(25 * time.Minute),
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification(q-newer): %v", err)
	}
	if n, err := s.SupersedeOldQualificationsBefore(ctx, "o/r", "lotan", "sha-old", t0.Add(22*time.Minute), t0.Add(26*time.Minute)); err != nil || n != 1 {
		t.Fatalf("SupersedeOldQualificationsBefore(stale) = (%d, %v), want 1 (only q-new, not q-newer)", n, err)
	}
	if g, err := s.GetReleaseQualification(ctx, "q-newer"); err != nil || g.Status != ReleaseQualFailed {
		t.Fatalf("q-newer after stale supersede = (%+v, %v), want failed unchanged", g, err)
	}
	if g, err := s.GetReleaseQualification(ctx, "q-waived"); err != nil || g.Status != ReleaseQualWaived {
		t.Fatalf("q-waived after SupersedeOldQualificationsBefore = (%+v, %v), want waived unchanged", g, err)
	}

	// ---- ReleasePromotions: Upsert, Get, List ----
	if _, err := s.GetReleasePromotion(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetReleasePromotion(missing) = %v, want ErrNotFound", err)
	}
	pr1, err := s.UpsertReleasePromotion(ctx, ReleasePromotion{
		PromoID:    "promo-1",
		HubRepoID:  "o/r",
		PlanID:     "plan-1",
		ReleaseTag: "v0.20.0",
		Component:  "lotan",
		CommitSHA:  "sha-new",
		Ring:       ReleaseRing1ProdSoak,
		Status:     ReleasePromoSoaking,
		SoakID:     "soak-1",
		OriginEpic: "lotan-xc5p6",
		StartedAt:  t0,
		UpdatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("UpsertReleasePromotion(promo-1): %v", err)
	}
	pr1.Status = ReleasePromoRolledBack
	pr1.FixBeadID = "lotan-fix1"
	pr1.FailureReason = "5xx spike"
	pr1.CompletedAt = &doneAt
	pr1.UpdatedAt = doneAt
	pr1Upd, err := s.UpsertReleasePromotion(ctx, pr1)
	if err != nil || pr1Upd.Status != ReleasePromoRolledBack || pr1Upd.FixBeadID != "lotan-fix1" || !pr1Upd.StartedAt.Equal(t0) {
		t.Fatalf("UpsertReleasePromotion update = (%+v, %v)", pr1Upd, err)
	}
	if _, err := s.UpsertReleasePromotion(ctx, ReleasePromotion{
		PromoID: "promo-other", HubRepoID: "o/other", ReleaseTag: "v1.0.0", CommitSHA: "sha-x",
		Ring: ReleaseRing2Fleet, Status: ReleasePromoHealthy, StartedAt: t0, UpdatedAt: t0,
	}); err != nil {
		t.Fatalf("UpsertReleasePromotion(other): %v", err)
	}
	promos, err := s.ListReleasePromotions(ctx, ReleasePromotionFilter{
		HubRepoID: "o/r", Ring: ReleaseRing1ProdSoak, Status: ReleasePromoRolledBack,
	})
	if err != nil || len(promos) != 1 || promos[0].PromoID != "promo-1" {
		t.Fatalf("ListReleasePromotions = (%+v, %v), want [promo-1]", promos, err)
	}

	// ---- Cascade on DeleteRepo ----
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatalf("DeleteRepo(o/r): %v", err)
	}
	if _, err := s.GetReleasePlan(ctx, "plan-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("plan survived DeleteRepo: %v", err)
	}
	if _, err := s.GetReleaseQualification(ctx, qNew.QualID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("qualification survived DeleteRepo: %v", err)
	}
	if _, err := s.GetReleasePromotion(ctx, "promo-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("promotion survived DeleteRepo: %v", err)
	}
	// Unrelated repo rows survive.
	if _, err := s.GetReleasePlan(ctx, "plan-other"); err != nil {
		t.Fatalf("other repo plan deleted: %v", err)
	}
	if _, err := s.GetReleaseQualification(ctx, "q-other-repo"); err != nil {
		t.Fatalf("other repo qualification deleted: %v", err)
	}
	if _, err := s.GetReleasePromotion(ctx, "promo-other"); err != nil {
		t.Fatalf("other repo promotion deleted: %v", err)
	}
}

func testUpdateReleasePlanIfState(t *testing.T, s Store) {
	ctx := context.Background()
	if err := s.UpsertRepo(ctx, Repo{HubRepoID: "o/r"}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	plan, err := s.PutReleasePlan(ctx, ReleasePlan{
		PlanID:      "plan-cas",
		HubRepoID:   "o/r",
		Archetype:   ReleaseArchetypeVersionedArtifact,
		TrainKind:   ReleaseTrainKindPatch,
		State:       ReleasePlanQualifying,
		MaxRCCycles: 2,
		CreatedAt:   t0,
		UpdatedAt:   t0,
	})
	if err != nil {
		t.Fatalf("PutReleasePlan: %v", err)
	}

	// Matching expectedState succeeds.
	plan.State = ReleasePlanFrozen
	plan.FreezeReason = "owner freeze"
	plan.UpdatedAt = t0.Add(time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, plan, ReleasePlanQualifying); err != nil {
		t.Fatalf("UpdateReleasePlanIfState(matching) = %v, want nil", err)
	}

	// Stale expectedState returns ErrReleasePlanConflict without modifying the stored row.
	stale := plan
	stale.State = ReleasePlanNeedsHuman
	stale.FreezeReason = ""
	stale.UpdatedAt = t0.Add(2 * time.Minute)
	if err := s.UpdateReleasePlanIfState(ctx, stale, ReleasePlanQualifying); !errors.Is(err, ErrReleasePlanConflict) {
		t.Fatalf("UpdateReleasePlanIfState(stale) = %v, want ErrReleasePlanConflict", err)
	}
	got, err := s.GetReleasePlan(ctx, "plan-cas")
	if err != nil {
		t.Fatalf("GetReleasePlan: %v", err)
	}
	if got.State != ReleasePlanFrozen || got.FreezeReason != "owner freeze" {
		t.Fatalf("stored plan after conflict = (%q, %q), want (frozen, owner freeze)", got.State, got.FreezeReason)
	}

	// Missing plan_id returns ErrNotFound.
	missing := stale
	missing.PlanID = "plan-missing"
	if err := s.UpdateReleasePlanIfState(ctx, missing, ReleasePlanQualifying); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleasePlanIfState(missing) = %v, want ErrNotFound", err)
	}
}
