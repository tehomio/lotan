//go:build integration_live

package itestlive_test

// IT-LIVE-04: lotan-server's hub store on a real Postgres
// (LOTAN_TEST_POSTGRES_DSN): a server migrating a fresh schema, a second
// replica on the migrated one, state shared between them and kept across a
// restart, lease
// exclusivity and fencing under concurrent creates from two store
// connections, as the servers then report it, and the hub_flow_state table
// (migration v3) round-tripping flow state between them. Everything lives in a scratch
// schema dropped at the end, so the DSN may name a shared database.

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// scratchSchema creates a uniquely named schema in the Postgres dsn names,
// drops it when the test ends, and returns dsn scoped to it (search_path).
func scratchSchema(t *testing.T, dsn string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("%s must be a postgres:// URL (lotan-server picks its driver by that prefix)", envPostgresDSN)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "lotan_itest_" + hex.EncodeToString(b)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// CREATE SCHEMA is also the reachability probe: only once it succeeds is
	// there a schema to drop, so an unreachable server stays a skip.
	if _, err := db.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		missing(t, "Postgres at %s is unusable: %v", envPostgresDSN, err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE"); err != nil {
			t.Errorf("drop scratch schema %s: %v", schema, err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// TestITLivePostgresHubStoreMigratesSharesAndFencesLeases: a lotan-server
// migrates a fresh Postgres schema and a second replica comes up on it (its
// migration a no-op); a worker token minted on one is listed by the other and survives a
// restart; of eight concurrent lease creates for one bead across two store
// connections exactly one wins with fencing token 1, a stale fencing token
// is refused, the next lease gets token 2, and both servers report that
// history. The migrated schema records migration v3 and its hub_flow_state
// rows can be put, read back (also from the second connection), upserted,
// listed per flow in state-key order and deleted idempotently.
func TestITLivePostgresHubStoreMigratesSharesAndFencesLeases(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-04",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/web/spec.md#Persistent hub store and per-worker credential RBAC",
			"openspec/specs/lotan/admission/spec.md#Lease TTL expiry, handoff release, and stale-worker fencing",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state",
		},
		MaxDuration: 2 * time.Minute,
	})
	base := os.Getenv(envPostgresDSN)
	if base == "" {
		missing(t, "%s is not set (a postgres:// URL the journey may create a scratch schema in)", envPostgresDSN)
	}
	dsn := scratchSchema(t, base)

	e := NewEnv(t)
	repos := filepath.Join(e.Root, "repos.toml")
	writeFile(t, repos, fmt.Sprintf("[[repos]]\nrepo_name = %q\ndolt_host = \"127.0.0.1\"\ndolt_port = 1\ndolt_database = \"app\"\n", liveRepoName), 0o600)
	launch := func(name string) *Server {
		return e.LaunchServer(filepath.Join(e.Root, name), dsn, "--repos-config", repos)
	}
	// One at a time: replicas starting at the same moment on a fresh
	// schema race creating schema_migrations (no advisory lock).
	a := launch("hub-a")
	a.Ready(t)
	b := launch("hub-b")
	b.Ready(t)

	listed := func(s *Server) []string {
		var list hubpb.HubTokenList
		s.Get(t, "/api/v1/tokens", &list)
		var names []string
		for _, tok := range list.GetTokens() {
			names = append(names, tok.GetName())
		}
		return names
	}
	a.MintWorkerToken(t, "w-live", liveRepoName)
	if got := listed(b); !slices.Equal(got, []string{"w-live"}) {
		t.Fatalf("replica b lists tokens %q, want the one replica a minted", got)
	}
	a.Stop()
	a = launch("hub-a")
	a.Ready(t)
	if got := listed(a); !slices.Equal(got, []string{"w-live"}) {
		t.Fatalf("replica a after a restart lists tokens %q, want w-live kept in Postgres", got)
	}

	// Two store connections race to lease one bead.
	stores := make([]hubstore.Store, 2)
	for i := range stores {
		st, err := hubstore.Open(ctx, hubstore.Config{Driver: hubstore.DriverPostgres, DSN: dsn})
		if err != nil {
			t.Fatalf("open the hub store: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		stores[i] = st
	}
	const bead = "app-live-4"
	now := time.Now().UTC()
	newLease := func(worker string) hubstore.NewLease {
		return hubstore.NewLease{HubRepoID: liveRepoName, BeadID: bead, WorkerClientID: worker, WorkerSessionID: worker,
			Now: now, ExpiresAt: now.Add(5 * time.Minute)}
	}
	const racers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []hubstore.Lease
		errs    []error
	)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := stores[i%2].CreateLease(ctx, newLease(fmt.Sprintf("w%d", i)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				winners = append(winners, l)
			case !errors.Is(err, hubstore.ErrActiveLeaseExists):
				errs = append(errs, err)
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 || len(winners) != 1 || winners[0].FencingToken != 1 {
		t.Fatalf("%d concurrent creates: winners %+v, unexpected errors %v; want exactly one winner with fencing token 1", racers, winners, errs)
	}
	first := winners[0]
	stale := hubstore.LeaseTransition{LeaseID: first.LeaseID, Fencing: 7, From: []hubstore.LeaseState{hubstore.LeasePendingAck},
		To: hubstore.LeaseActive, Now: now}
	if err := stores[1].TransitionLease(ctx, stale); !errors.Is(err, hubstore.ErrLeaseFenced) {
		t.Fatalf("transition with a stale fencing token: %v, want ErrLeaseFenced", err)
	}
	release := hubstore.LeaseTransition{LeaseID: first.LeaseID, Fencing: 1, From: []hubstore.LeaseState{hubstore.LeasePendingAck},
		To: hubstore.LeaseReleased, Reason: "itest release", Now: now}
	if err := stores[0].TransitionLease(ctx, release); err != nil {
		t.Fatalf("release lease 1: %v", err)
	}
	second, err := stores[1].CreateLease(ctx, newLease("w-next"))
	if err != nil || second.FencingToken != 2 {
		t.Fatalf("the next lease after release = %+v, %v; want fencing token 2", second, err)
	}

	for _, s := range []*Server{a, b} {
		var list hubpb.LeaseList
		s.Get(t, "/api/v1/leases?state=all", &list)
		var got []string
		for _, l := range list.GetLeases() {
			if l.GetBeadId() == bead {
				got = append(got, fmt.Sprintf("%d:%s", l.GetFencingToken(), l.GetState()))
			}
		}
		slices.Sort(got)
		if want := []string{"1:released", "2:pending_ack"}; !slices.Equal(got, want) {
			t.Errorf("%s reports the leases of %s as %q, want %q", s.Name, bead, got, want)
		}
	}

	// hub_flow_state (migration v3): the server's migration created it, and
	// flow state written on one connection reads back on the other.
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var v3 int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = 3`).Scan(&v3); err != nil || v3 != 1 {
		t.Fatalf("schema_migrations records migration v3 %d times (%v), want once", v3, err)
	}
	put := func(st hubstore.Store, flow, key, json string) {
		t.Helper()
		if err := st.PutFlowState(ctx, hubstore.FlowState{FlowName: flow, StateKey: key, StateJSON: json, UpdatedAt: now}); err != nil {
			t.Fatalf("PutFlowState %s/%s: %v", flow, key, err)
		}
	}
	put(stores[0], "alerts", "webhook:grafana", `{"cursor":"c1"}`)
	put(stores[0], "alerts", "poll:zaphon", `{"cursor":"c2"}`)
	put(stores[0], "renovate", "default", `{"repos":{}}`)
	got, err := stores[1].GetFlowState(ctx, "alerts", "poll:zaphon")
	if err != nil || got.StateJSON != `{"cursor":"c2"}` || got.SchemaVersion != 1 {
		t.Fatalf("GetFlowState on the other connection = %+v, %v; want the stored JSON at schema version 1", got, err)
	}
	put(stores[1], "alerts", "poll:zaphon", `{"cursor":"c3"}`)
	if got, err = stores[0].GetFlowState(ctx, "alerts", "poll:zaphon"); err != nil || got.StateJSON != `{"cursor":"c3"}` {
		t.Fatalf("GetFlowState after an upsert = %+v, %v; want cursor c3", got, err)
	}
	keys := func(flow string) []string {
		t.Helper()
		rows, err := stores[0].ListFlowStates(ctx, flow)
		if err != nil {
			t.Fatalf("ListFlowStates %s: %v", flow, err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.StateKey)
		}
		return out
	}
	if got := keys("alerts"); !slices.Equal(got, []string{"poll:zaphon", "webhook:grafana"}) {
		t.Fatalf("ListFlowStates alerts = %q, want both keys in state-key order and none of renovate's", got)
	}
	for range 2 { // idempotent
		if err := stores[1].DeleteFlowState(ctx, "alerts", "poll:zaphon"); err != nil {
			t.Fatalf("DeleteFlowState: %v", err)
		}
	}
	if _, err := stores[0].GetFlowState(ctx, "alerts", "poll:zaphon"); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("GetFlowState after a delete: %v, want ErrNotFound", err)
	}
	if got := keys("alerts"); !slices.Equal(got, []string{"webhook:grafana"}) {
		t.Fatalf("ListFlowStates alerts after a delete = %q, want webhook:grafana only", got)
	}
}
