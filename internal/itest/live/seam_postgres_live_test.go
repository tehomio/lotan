//go:build integration_live

package itestlive_test

// IT-LIVE-04: lotan-server's hub store on a real Postgres
// (LOTAN_TEST_POSTGRES_DSN): a server migrating a fresh schema, a second
// replica on the migrated one, state shared between them and kept across a
// restart, lease
// exclusivity and fencing under concurrent creates from two store
// connections, as the servers then report it, the hub_flow_state table
// (migration v3) round-tripping flow state between them, the
// hub_supervisor_budgets table (migration v5) counting rolling-window
// supervisor budgets for hub repositories and standalone clients, finding live
// dedup entries and cascading a repository's deletion, and the migration v7
// defect tables (hub_deploy_soaks, hub_defects, hub_defect_events,
// hub_defect_retros) shared between the connections, pruned by retention and
// cleaned by DeleteRepo, and the migration v9 release-pipeline tables
// (hub_release_plans, hub_release_qualifications, hub_release_promotions)
// sharing plans, freezes, qualification superseding, promotions, and
// ON DELETE CASCADE across connections. Everything lives in a scratch schema
// dropped at the end, so the DSN may name a shared database.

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
// history. The migrated schema's hub_flow_state
// rows can be put, read back (also from the second connection), upserted,
// listed per flow in state-key order and deleted idempotently. Its
// hub_supervisor_budgets rows, hub-repository scoped (hub_repo_id set) and
// standalone ("client:<id>" with a NULL hub_repo_id), count within the rolling
// 24h window from either connection, resolve a live dedup key, prune by age,
// and the hub-repository rows go with their repository (ON DELETE CASCADE).
// Its migration v7 defect tables hold a soaking deploy, a defect deduplicated
// on (hub_repo_id, fingerprint) across both connections, its events (a
// redelivered event_id refused) and its escape retro; PruneDefects drops only
// aged events and resolved defects; and DeleteRepo removes every defect row
// of the repository and no other repository's.
func TestITLivePostgresHubStoreMigratesSharesAndFencesLeases(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=pr-697
	// itaudit:drift-reviewed=lotan-xc5p6.20
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-LIVE-04",
		Boundary: "live",
		SpecRefs: []string{
			"openspec/specs/lotan/testing/spec.md#Tier-2 live integration tests exercise real external dependencies",
			"openspec/specs/lotan/web/spec.md#Persistent hub store and per-worker credential RBAC",
			"openspec/specs/lotan/admission/spec.md#Lease TTL expiry, handoff release, and stale-worker fencing",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Four deterministic defect circuit breakers and durable migration v7 store",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Deterministic release-plan risk scoring and migration collision gate",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Pre-release RC qualification gate before stable Release Please merge",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Ringed post-release promotion and automatic train freeze on soak failure",
			"openspec/specs/lotan/testing/spec.md#Closed-loop QA, defect ingest, and rollback integration journeys",
			"openspec/specs/lotan/supervisor-server-actions/spec.md#Persisted release runs that survive restarts",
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

	// hub_flow_state (migration v3): flow state written on one connection
	// reads back on the other.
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

	// Migration v7: the defect tables, shared between the two connections.
	const defectRepo, otherRepo = "org/live-defects", "org/live-other"
	for _, id := range []string{defectRepo, otherRepo} {
		if err := stores[0].UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: id, DoltHost: "127.0.0.1", DoltPort: 1, DoltDatabase: "app"}); err != nil {
			t.Fatalf("UpsertRepo %s: %v", id, err)
		}
	}
	old := now.AddDate(0, 0, -120)
	for _, repo := range []string{defectRepo, otherRepo} {
		if err := stores[0].UpsertDeploySoak(ctx, hubstore.DeploySoak{SoakID: "soak-" + repo, HubRepoID: repo, Adapter: "prod",
			DeploySHA: "2222222", PreviousSHA: "1111111", Status: "soaking", ErrorThreshold: 1, StartedAt: now, SoakEndsAt: now.Add(10 * time.Minute)}); err != nil {
			t.Fatalf("UpsertDeploySoak %s: %v", repo, err)
		}
	}
	if soak, ok, err := stores[1].ActiveDeploySoak(ctx, defectRepo); err != nil || !ok || soak.SoakID != "soak-"+defectRepo {
		t.Fatalf("ActiveDeploySoak on the other connection = %+v, %v, %v; want the soaking deploy", soak, ok, err)
	}
	defect := func(id, repo, fp, status string, seen time.Time) hubstore.Defect {
		return hubstore.Defect{DefectID: id, HubRepoID: repo, Fingerprint: fp, SourceKind: "sentry", Severity: "p1", Status: status,
			Title: "checkout " + id, OriginEpic: "app-epic1", OriginConfidence: "confirmed", FirstSeenAt: seen, LastSeenAt: seen}
	}
	if _, err := stores[0].UpsertDefect(ctx, defect("def-1", defectRepo, "00000000000000a1", "open", now)); err != nil {
		t.Fatalf("UpsertDefect: %v", err)
	}
	again := defect("def-1", defectRepo, "00000000000000a1", "remediating", now)
	again.BeadID, again.OccurrenceCount = "app-fix1", 2
	if _, err := stores[1].UpsertDefect(ctx, again); err != nil {
		t.Fatalf("UpsertDefect on the other connection: %v", err)
	}
	for _, d := range []hubstore.Defect{
		defect("def-old", defectRepo, "00000000000000b2", "resolved", old),
		defect("def-other", otherRepo, "00000000000000a1", "open", now),
	} {
		if _, err := stores[0].UpsertDefect(ctx, d); err != nil {
			t.Fatalf("UpsertDefect %s: %v", d.DefectID, err)
		}
	}
	if got, err := stores[0].GetDefectByFingerprint(ctx, defectRepo, "00000000000000a1"); err != nil || got.DefectID != "def-1" || got.Status != "remediating" || got.BeadID != "app-fix1" {
		t.Fatalf("GetDefectByFingerprint = %+v, %v; want def-1 updated in place by the other connection", got, err)
	}
	event := func(id string, at time.Time) hubstore.DefectEvent {
		return hubstore.DefectEvent{EventID: id, DefectID: "def-1", HubRepoID: defectRepo, Source: "sentry-prod", SourceKind: "sentry",
			Fingerprint: "00000000000000a1", Severity: "p1", OccurredAt: at, IngestedAt: at, PayloadJSON: `{"title":"[REDACTED_PII]"}`}
	}
	for _, ev := range []hubstore.DefectEvent{event("evt-new", now), event("evt-old", old)} {
		if err := stores[0].AppendDefectEvent(ctx, ev); err != nil {
			t.Fatalf("AppendDefectEvent %s: %v", ev.EventID, err)
		}
	}
	if err := stores[1].AppendDefectEvent(ctx, event("evt-new", now)); err == nil {
		t.Fatalf("a redelivered event_id was appended twice")
	}
	if err := stores[1].UpsertDefectRetro(ctx, hubstore.DefectRetro{RetroID: "retro-def-1", DefectID: "def-1", HubRepoID: defectRepo, OriginEpic: "app-epic1",
		EscapeStage: "over-mocked-test", EscapeClass: "unchecked-id", Summary: "an unloaded cart id", SiblingsFound: 1, SiblingsFiled: 1,
		Tier2Eligible: true, Tier2BeadID: "app-guard1", CreatedAt: now, ReportJSON: `{"schema":"lotan.defect.retro/v1"}`}); err != nil {
		t.Fatalf("UpsertDefectRetro: %v", err)
	}
	if retros, err := stores[0].ListDefectRetros(ctx, defectRepo, "app-epic1", 10); err != nil || len(retros) != 1 || !retros[0].Tier2Eligible {
		t.Fatalf("ListDefectRetros = %+v, %v; want the Tier-2 eligible retro", retros, err)
	}
	if n, err := stores[1].CountDistinctFingerprintsSince(ctx, defectRepo, now.Add(-time.Hour)); err != nil || n != 1 {
		t.Fatalf("CountDistinctFingerprintsSince = %d, %v; want 1", n, err)
	}
	if n, err := stores[0].PruneDefects(ctx, defectRepo, now.AddDate(0, 0, -90)); err != nil || n != 2 {
		t.Fatalf("PruneDefects = %d, %v; want the aged event and the aged resolved defect", n, err)
	}
	if events, err := stores[1].ListDefectEvents(ctx, "def-1", 10); err != nil || len(events) != 1 || events[0].EventID != "evt-new" {
		t.Fatalf("ListDefectEvents after the prune = %+v, %v; want evt-new only", events, err)
	}
	if err := stores[1].DeleteRepo(ctx, defectRepo); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	gone, err := stores[0].ListDefects(ctx, hubstore.DefectFilter{HubRepoID: defectRepo})
	soaks, serr := stores[0].ListDeploySoaks(ctx, defectRepo, 10)
	retros, rerr := stores[0].ListDefectRetros(ctx, defectRepo, "", 10)
	events, eerr := stores[0].ListDefectEvents(ctx, "def-1", 10)
	if err := errors.Join(err, serr, rerr, eerr); err != nil || len(gone)+len(soaks)+len(retros)+len(events) != 0 {
		t.Fatalf("after DeleteRepo: %d defects, %d soaks, %d retros, %d events (%v); want none", len(gone), len(soaks), len(retros), len(events), err)
	}
	if kept, err := stores[0].ListDefects(ctx, hubstore.DefectFilter{HubRepoID: otherRepo}); err != nil || len(kept) != 1 {
		t.Fatalf("the other repository's defects after DeleteRepo = %+v, %v; want its one defect kept", kept, err)
	}
	// hub_supervisor_budgets (migration v5).
	const (
		budgetRepo = "org/budget-cascade"
		standalone = "client:c-live"
		dedupKey   = "fix-for:app-9:rffmpeg-argv"
	)
	if err := stores[0].UpsertRepo(ctx, hubstore.Repo{HubRepoID: budgetRepo, RepoName: budgetRepo, DoltHost: "127.0.0.1", DoltPort: 1, DoltDatabase: "app"}); err != nil {
		t.Fatalf("UpsertRepo %s: %v", budgetRepo, err)
	}
	record := func(e hubstore.BudgetEntry) {
		t.Helper()
		if _, err := stores[0].RecordSupervisorBudget(ctx, e); err != nil {
			t.Fatalf("RecordSupervisorBudget %+v: %v", e, err)
		}
	}
	record(hubstore.BudgetEntry{ScopeKey: budgetRepo, HubRepoID: budgetRepo, Action: hubstore.BudgetActionFixBead, TargetKey: "app-9",
		DedupKey: dedupKey, LinkedBeadID: "app-fix1", FixesBeadID: "app-9", CreatedAt: now})
	record(hubstore.BudgetEntry{ScopeKey: budgetRepo, HubRepoID: budgetRepo, Action: hubstore.BudgetActionFixBead, TargetKey: "app-9",
		CreatedAt: now.Add(-25 * time.Hour)})
	record(hubstore.BudgetEntry{ScopeKey: standalone, Action: hubstore.BudgetActionClearExhausted, TargetKey: "run-1", CreatedAt: now})
	if _, err := stores[0].RecordSupervisorBudget(ctx, hubstore.BudgetEntry{ScopeKey: "org/missing", HubRepoID: "org/missing",
		Action: hubstore.BudgetActionKillPane, TargetKey: "run-1", CreatedAt: now}); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("RecordSupervisorBudget for an unknown repository: %v, want ErrNotFound (the foreign key)", err)
	}
	count := func(scope, action, target string, since time.Time) int {
		t.Helper()
		n, err := stores[1].CountSupervisorBudgetSince(ctx, scope, action, target, since)
		if err != nil {
			t.Fatalf("CountSupervisorBudgetSince %s/%s/%s: %v", scope, action, target, err)
		}
		return n
	}
	window := now.Add(-24 * time.Hour)
	if n := count(budgetRepo, hubstore.BudgetActionFixBead, "app-9", window); n != 1 {
		t.Errorf("fix_bead budget of %s in the last 24h = %d, want 1 (the 25h-old entry is outside the window)", budgetRepo, n)
	}
	if n := count(standalone, hubstore.BudgetActionClearExhausted, "run-1", window); n != 1 {
		t.Errorf("clear_exhausted budget of %s = %d, want 1", standalone, n)
	}
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var nulls int
	if err := raw.QueryRowContext(ctx, "SELECT COUNT(*) FROM hub_supervisor_budgets WHERE scope_key = $1 AND hub_repo_id IS NULL", standalone).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("standalone budget rows with a NULL hub_repo_id = %d (%v), want 1", nulls, err)
	}
	hit, err := stores[1].FindActiveBudgetByDedup(ctx, budgetRepo, dedupKey, window)
	if err != nil || hit.LinkedBeadID != "app-fix1" || hit.HubRepoID != budgetRepo {
		t.Errorf("FindActiveBudgetByDedup %s = %+v, %v; want the entry linking app-fix1", dedupKey, hit, err)
	}
	if _, err := stores[1].FindActiveBudgetByDedup(ctx, budgetRepo, dedupKey, now.Add(time.Minute)); !errors.Is(err, hubstore.ErrNotFound) {
		t.Errorf("FindActiveBudgetByDedup past the window: %v, want ErrNotFound", err)
	}
	if err := stores[1].PruneSupervisorBudgetsBefore(ctx, window); err != nil {
		t.Fatalf("PruneSupervisorBudgetsBefore: %v", err)
	}
	if n := count(budgetRepo, hubstore.BudgetActionFixBead, "app-9", time.Time{}); n != 1 {
		t.Errorf("fix_bead entries of %s after pruning = %d, want 1 (the 25h-old one pruned)", budgetRepo, n)
	}
	if err := stores[0].DeleteRepo(ctx, budgetRepo); err != nil {
		t.Fatalf("DeleteRepo %s: %v", budgetRepo, err)
	}
	if n := count(budgetRepo, hubstore.BudgetActionFixBead, "app-9", time.Time{}); n != 0 {
		t.Errorf("fix_bead entries of %s after deleting it = %d, want 0 (ON DELETE CASCADE)", budgetRepo, n)
	}
	if n := count(standalone, hubstore.BudgetActionClearExhausted, "run-1", time.Time{}); n != 1 {
		t.Errorf("standalone budget entries after a repository deletion = %d, want 1 (untouched)", n)
	}

	// Release-pipeline tables (hub_release_plans, hub_release_qualifications,
	// hub_release_promotions): shared CRUD across both connections,
	// FreezeQueuedReleasePlans, SupersedeOldQualifications, and ON DELETE CASCADE.
	const rpRepo, rpOther = "org/live-rp", "org/live-rp-other"
	for _, id := range []string{rpRepo, rpOther} {
		if err := stores[0].UpsertRepo(ctx, hubstore.Repo{HubRepoID: id, RepoName: id, DoltHost: "127.0.0.1", DoltPort: 1, DoltDatabase: "app"}); err != nil {
			t.Fatalf("UpsertRepo %s: %v", id, err)
		}
	}
	if _, err := stores[0].PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-live-1", HubRepoID: rpRepo, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindSolo, State: hubstore.ReleasePlanActive,
		TargetVersion: "0.19.0", RiskScore: 75, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutReleasePlan %s: %v", rpRepo, err)
	}
	if _, err := stores[0].PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "plan-live-other", HubRepoID: rpOther, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, State: hubstore.ReleasePlanActive,
		TargetVersion: "0.19.1", RiskScore: 5, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutReleasePlan %s: %v", rpOther, err)
	}
	if got, err := stores[1].GetReleasePlan(ctx, "plan-live-1"); err != nil || got.TrainKind != hubstore.ReleaseTrainKindSolo {
		t.Fatalf("GetReleasePlan on the other connection = %+v, %v; want solo plan-live-1", got, err)
	}
	if n, err := stores[1].FreezeQueuedReleasePlans(ctx, rpRepo, "live soak failure", now); err != nil || n != 1 {
		t.Fatalf("FreezeQueuedReleasePlans = %d, %v; want 1", n, err)
	}
	if got, err := stores[0].GetReleasePlan(ctx, "plan-live-1"); err != nil || got.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("GetReleasePlan after freeze = %+v, %v; want frozen", got, err)
	}
	shaA, shaB := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := stores[0].UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "qual-live-1", HubRepoID: rpRepo, PlanID: "plan-live-1", HeadSHA: shaA,
		Cycle: 1, Status: hubstore.ReleaseQualPassed, Layer1Status: hubstore.ReleaseCheckPassed,
		GoldenTierAStatus: hubstore.ReleaseCheckPassed, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification shaA: %v", err)
	}
	if _, err := stores[1].UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "qual-live-2", HubRepoID: rpRepo, PlanID: "plan-live-1", HeadSHA: shaB,
		Cycle: 1, Status: hubstore.ReleaseQualPassed, Layer1Status: hubstore.ReleaseCheckPassed,
		GoldenTierAStatus: hubstore.ReleaseCheckPassed, StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertReleaseQualification shaB: %v", err)
	}
	if n, err := stores[0].SupersedeOldQualifications(ctx, rpRepo, "", shaB, now); err != nil || n != 1 {
		t.Fatalf("SupersedeOldQualifications = %d, %v; want 1", n, err)
	}
	if q, err := stores[1].GetReleaseQualification(ctx, "qual-live-1"); err != nil || q.Status != hubstore.ReleaseQualSuperseded {
		t.Fatalf("qual-live-1 after supersede = %+v, %v; want superseded", q, err)
	}
	if _, err := stores[0].UpsertReleasePromotion(ctx, hubstore.ReleasePromotion{
		PromoID: "promo-live-1", HubRepoID: rpRepo, PlanID: "plan-live-1", ReleaseTag: "v0.19.0",
		CommitSHA: shaB, Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking,
		StartedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("UpsertReleasePromotion: %v", err)
	}

	// Release control tables (hub_release_runs, hub_release_steps and
	// hub_release_train.hold_run_id): a run written on one connection is
	// driven on the other, an operator step is claimed exactly once, a step
	// lock held by one instance refuses the other, and the run-scoped hold
	// survives across connections until it is cleared.
	run, err := stores[0].CreateReleaseRun(ctx, hubstore.ReleaseRun{
		PlanID: "plan-live-1", HubRepoID: rpRepo, State: hubstore.ReleaseRunPreparing,
		ControlJSON: `{"items":[{"pr":7,"coupling":"none"}]}`, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun: %v", err)
	}
	run.State, run.ControlDigest, run.UpdatedAt = hubstore.ReleaseRunMerging, "sha256:live", now.Add(time.Second)
	if err := stores[1].UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunPreparing); err != nil {
		t.Fatalf("UpdateReleaseRunIfState on the other connection: %v", err)
	}
	if err := stores[0].UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunPreparing); !errors.Is(err, hubstore.ErrReleaseRunConflict) {
		t.Fatalf("a stale UpdateReleaseRunIfState = %v; want ErrReleaseRunConflict", err)
	}
	step, err := stores[1].CreateReleaseStep(ctx, hubstore.ReleaseStep{
		RunID: run.RunID, Seq: 8, Kind: "operator", Status: hubstore.ReleaseStepDispatched, CreatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateReleaseStep: %v", err)
	}
	claims := make(chan error, 2)
	for i := range stores {
		go func() {
			claims <- stores[i].TransitionReleaseStepStatus(ctx, step.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepRunning,
				fmt.Sprintf("run-%d", i), "{}", now.Add(2*time.Second))
		}()
	}
	var won, lost int
	for range stores {
		switch err := <-claims; {
		case err == nil:
			won++
		case errors.Is(err, hubstore.ErrReleaseStepConflict):
			lost++
		default:
			t.Fatalf("racing claims: %v", err)
		}
	}
	if won != 1 || lost != 1 {
		t.Fatalf("racing claims of one dispatched step: %d won, %d lost; want exactly one claim", won, lost)
	}
	if _, err := stores[0].AcquireReleaseStepLock(ctx, step.StepID, "hub-a", now, time.Minute); err != nil {
		t.Fatalf("AcquireReleaseStepLock hub-a: %v", err)
	}
	if _, err := stores[1].AcquireReleaseStepLock(ctx, step.StepID, "hub-b", now.Add(time.Second), time.Minute); !errors.Is(err, hubstore.ErrReleaseStepLocked) {
		t.Fatalf("AcquireReleaseStepLock hub-b while hub-a holds it = %v; want ErrReleaseStepLocked", err)
	}
	if err := stores[0].UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: rpRepo, Mode: hubstore.ModePatchOnly, ReleaseHold: true, UpdatedAt: now, UpdatedBy: "lotan-server"}); err != nil {
		t.Fatalf("UpsertReleaseTrain: %v", err)
	}
	if err := stores[0].SetReleaseTrainHoldRunID(ctx, rpRepo, run.RunID); err != nil {
		t.Fatalf("SetReleaseTrainHoldRunID: %v", err)
	}
	if got, err := stores[1].GetReleaseTrainHoldRunID(ctx, rpRepo); err != nil || got != run.RunID {
		t.Fatalf("hold_run_id on the other connection = %q, %v; want %s", got, err, run.RunID)
	}
	if err := stores[1].ClearReleaseTrainHoldRunID(ctx, rpRepo); err != nil {
		t.Fatalf("ClearReleaseTrainHoldRunID: %v", err)
	}
	if got, err := stores[0].GetReleaseTrainHoldRunID(ctx, rpRepo); err != nil || got != "" {
		t.Fatalf("hold_run_id after clearing = %q, %v; want empty", got, err)
	}

	if err := stores[1].DeleteRepo(ctx, rpRepo); err != nil {
		t.Fatalf("DeleteRepo %s: %v", rpRepo, err)
	}
	plans, perr := stores[0].ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: rpRepo})
	quals, qerr := stores[0].ListReleaseQualifications(ctx, hubstore.ReleaseQualificationFilter{HubRepoID: rpRepo})
	promos, prerr := stores[0].ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{HubRepoID: rpRepo})
	if err := errors.Join(perr, qerr, prerr); err != nil || len(plans)+len(quals)+len(promos) != 0 {
		t.Fatalf("after DeleteRepo(%s): %d plans, %d quals, %d promos (%v); want 0 (ON DELETE CASCADE)", rpRepo, len(plans), len(quals), len(promos), err)
	}
	if _, err := stores[0].GetReleaseRun(ctx, run.RunID); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("release run after DeleteRepo(%s) = %v; want ErrNotFound (ON DELETE CASCADE)", rpRepo, err)
	}
	if _, err := stores[0].GetReleaseStep(ctx, step.StepID); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("release step after DeleteRepo(%s) = %v; want ErrNotFound (ON DELETE CASCADE)", rpRepo, err)
	}
	if kept, err := stores[0].ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: rpOther}); err != nil || len(kept) != 1 {
		t.Fatalf("other repo release plans after DeleteRepo = %+v, %v; want 1 kept", kept, err)
	}
}
