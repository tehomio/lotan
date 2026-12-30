package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func newIncident(repo, fp string, at time.Time) Incident {
	return Incident{
		HubRepoID: repo, Fingerprint: fp, Source: "prometheus", SourceKind: "probe", Service: "prowlarr",
		CheckName: "http-health", Severity: "sev2", Title: "prowlarr down", Summary: "503", EvidenceJSON: `{"code":503}`,
		FirstSeenAt: at, LastSeenAt: at, UpdatedAt: at,
	}
}

func mustUpsertIncident(t *testing.T, s Store, in Incident) IncidentUpsert {
	t.Helper()
	up, err := s.UpsertIncident(context.Background(), in)
	if err != nil {
		t.Fatalf("UpsertIncident(%s): %v", in.Fingerprint, err)
	}
	return up
}

func incidentEventKinds(t *testing.T, s Store, id string) []string {
	t.Helper()
	evs, err := s.ListIncidentEvents(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for i := len(evs) - 1; i >= 0; i-- { // oldest first
		kinds = append(kinds, evs[i].Kind)
	}
	return kinds
}

// TestMigrateV14ToV15AddsIncidentLedger upgrades a store left at v14 and uses
// the ledger without seeding hub_repos (a standalone watcher has no hub_repos
// row), also after a reopen.
func TestMigrateV14ToV15AddsIncidentLedger(t *testing.T) {
	ctx := context.Background()
	cfg := Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")}
	if err := MigrateTo(ctx, cfg, 14); err != nil {
		t.Fatal(err)
	}
	db, err := openSQLite(ctx, cfg.DSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `SELECT 1 FROM hub_incidents`); err == nil {
		t.Fatal("v14 store already has hub_incidents")
	}
	_ = db.Close()

	for i := range 2 {
		s, err := Open(ctx, cfg)
		if err != nil {
			t.Fatalf("open #%d: %v", i, err)
		}
		if !slices.Contains(SchemaVersions(), 15) {
			t.Fatalf("SchemaVersions() = %v, want v15", SchemaVersions())
		}
		up, err := s.UpsertIncident(ctx, newIncident("standalone", "fp", t0))
		if err != nil || (i == 0) != up.Created {
			t.Fatalf("open #%d: upsert = %+v, %v", i, up, err)
		}
		_ = s.Close()
	}
}

func testIncidentUpsertReopen(t *testing.T, s Store) {
	ctx := context.Background()
	up := mustUpsertIncident(t, s, newIncident("o/r", "fp-a", t0))
	if !up.Created || up.Reopened || up.Incident.IncidentID == "" || up.Incident.Status != "open" || up.Incident.OccurrenceCount != 1 {
		t.Fatalf("first upsert = %+v", up)
	}
	id := up.Incident.IncidentID

	// Workflow state set by the engine must survive later observations.
	in := up.Incident
	in.Diagnosis, in.BeadID, in.Status, in.UpdatedAt = "disk full", "b-1", "triaging", t0.Add(time.Second)
	if err := s.UpdateIncident(ctx, in); err != nil {
		t.Fatal(err)
	}

	// A restart re-observing the same fingerprint folds into one row.
	obs := newIncident("o/r", "fp-a", t0.Add(time.Minute))
	obs.IncidentID, obs.Title, obs.Summary, obs.EvidenceJSON, obs.Severity = "ignored-id", "", "", "", ""
	up = mustUpsertIncident(t, s, obs)
	got := up.Incident
	if up.Created || up.Reopened || got.IncidentID != id || got.OccurrenceCount != 2 || got.Status != "triaging" ||
		got.Diagnosis != "disk full" || got.BeadID != "b-1" || got.Title != "prowlarr down" || got.Severity != "sev2" ||
		got.EvidenceJSON != `{"code":503}` || !got.FirstSeenAt.Equal(t0) || !got.LastSeenAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("recurrence = %+v", up)
	}
	if all, err := s.ListIncidents(ctx, IncidentFilter{HubRepoID: "o/r"}); err != nil || len(all) != 1 {
		t.Fatalf("ListIncidents = %d rows, %v; want 1", len(all), err)
	}
	// Severity escalations on a fresh observation are taken.
	esc := newIncident("o/r", "fp-a", t0.Add(2*time.Minute))
	esc.Severity = "sev1"
	if up = mustUpsertIncident(t, s, esc); up.Incident.Severity != "sev1" || up.Incident.OccurrenceCount != 3 {
		t.Fatalf("escalation = %+v", up.Incident)
	}

	// Resolving counts once; repeating is a no-op.
	res, err := s.ResolveIncident(ctx, id, "op", "fixed", t0.Add(3*time.Minute))
	if err != nil || res.Status != "resolved" || res.ResolvedCount != 1 || res.ResolvedAt == nil || !res.ResolvedAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("ResolveIncident = %+v, %v", res, err)
	}
	if res, err = s.ResolveIncident(ctx, id, "op", "again", t0.Add(4*time.Minute)); err != nil || res.ResolvedCount != 1 {
		t.Fatalf("second ResolveIncident = %+v, %v", res, err)
	}
	if _, err := s.ResolveIncident(ctx, "missing", "op", "", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveIncident(missing) = %v, want ErrNotFound", err)
	}
	// UpdateActiveIncident must refuse to overwrite a resolved incident.
	stale := res
	stale.Status = "remediating"
	stale.UpdatedAt = t0.Add(4*time.Minute + time.Second)
	if ok, err := s.UpdateActiveIncident(ctx, stale); err != nil || ok {
		t.Fatalf("UpdateActiveIncident(resolved) = (%v, %v), want (false, nil)", ok, err)
	}
	if cur, err := s.GetIncident(ctx, id); err != nil || cur.Status != "resolved" {
		t.Fatalf("incident after stale UpdateActiveIncident = %+v, %v; want resolved", cur, err)
	}

	// A resolved incident reopens under the same id instead of duplicating.
	up = mustUpsertIncident(t, s, newIncident("o/r", "fp-a", t0.Add(5*time.Minute)))
	if up.Created || !up.Reopened || up.Incident.IncidentID != id || up.Incident.Status != "open" ||
		up.Incident.OccurrenceCount != 4 || up.Incident.ResolvedAt != nil || up.Incident.ResolvedCount != 1 {
		t.Fatalf("reopen = %+v", up)
	}
	want := []string{"detected", "recurred", "recurred", "resolved", "reopened"}
	if kinds := incidentEventKinds(t, s, id); !slices.Equal(kinds, want) {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	byFP, err := s.GetIncidentByFingerprint(ctx, "o/r", "fp-a")
	if err != nil || byFP.IncidentID != id {
		t.Fatalf("GetIncidentByFingerprint = %+v, %v", byFP, err)
	}
	if _, err := s.GetIncident(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetIncident(missing) = %v, want ErrNotFound", err)
	}
	// The same fingerprint in another repo is a distinct incident.
	if other := mustUpsertIncident(t, s, newIncident("o/other", "fp-a", t0)); !other.Created || other.Incident.IncidentID == id {
		t.Fatalf("other repo upsert = %+v", other)
	}
}

func testIncidentParentChild(t *testing.T, s Store) {
	ctx := context.Background()
	root := mustUpsertIncident(t, s, newIncident("o/r", "root", t0)).Incident
	c1 := mustUpsertIncident(t, s, newIncident("o/r", "c1", t0.Add(time.Minute))).Incident
	c2 := mustUpsertIncident(t, s, newIncident("o/r", "c2", t0.Add(2*time.Minute))).Incident
	foreign := mustUpsertIncident(t, s, newIncident("o/other", "f", t0)).Incident

	for _, c := range []Incident{c1, c2} {
		if err := s.LinkIncidentParent(ctx, c.IncidentID, root.IncidentID, "coordinator", "depends on root", t0.Add(3*time.Minute)); err != nil {
			t.Fatalf("link %s: %v", c.Fingerprint, err)
		}
	}
	// Re-linking is idempotent: one correlated event, not two.
	if err := s.LinkIncidentParent(ctx, c1.IncidentID, root.IncidentID, "coordinator", "again", t0.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if kinds := incidentEventKinds(t, s, c1.IncidentID); !slices.Equal(kinds, []string{"detected", "correlated"}) {
		t.Fatalf("child events = %v", kinds)
	}

	kids, err := s.ListChildIncidents(ctx, root.IncidentID)
	if err != nil || len(kids) != 2 {
		t.Fatalf("ListChildIncidents = %d, %v; want 2", len(kids), err)
	}
	if got, _ := s.GetIncident(ctx, c1.IncidentID); got.ParentIncidentID != root.IncidentID {
		t.Fatalf("child parent = %q, want %q", got.ParentIncidentID, root.IncidentID)
	}
	roots, err := s.ListIncidents(ctx, IncidentFilter{HubRepoID: "o/r", RootsOnly: true})
	if err != nil || len(roots) != 1 || roots[0].IncidentID != root.IncidentID {
		t.Fatalf("RootsOnly = %+v, %v", roots, err)
	}
	recent, err := s.ListIncidents(ctx, IncidentFilter{HubRepoID: "o/r", FirstSeenSince: t0.Add(time.Minute)})
	if err != nil || len(recent) != 2 {
		t.Fatalf("FirstSeenSince = %d rows, %v; want 2 children", len(recent), err)
	}

	// Invalid links: self, cross-repo, missing parent, cycle.
	for name, link := range map[string][2]string{
		"self":    {root.IncidentID, root.IncidentID},
		"foreign": {c1.IncidentID, foreign.IncidentID},
		"missing": {c1.IncidentID, "nope"},
		"cycle":   {root.IncidentID, c1.IncidentID},
	} {
		if err := s.LinkIncidentParent(ctx, link[0], link[1], "x", "", t0); !errors.Is(err, ErrIncidentLink) {
			t.Fatalf("%s link = %v, want ErrIncidentLink", name, err)
		}
	}

	// Resolving the root leaves children linked for re-evaluation; unlinking clears one.
	if _, err := s.ResolveIncident(ctx, root.IncidentID, "op", "", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	active, err := s.ListIncidents(ctx, IncidentFilter{HubRepoID: "o/r", ActiveOnly: true})
	if err != nil || len(active) != 2 {
		t.Fatalf("ActiveOnly = %d rows, %v; want the 2 children", len(active), err)
	}
	if err := s.UnlinkIncidentParent(ctx, c1.IncidentID, "coordinator", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if kids, _ = s.ListChildIncidents(ctx, root.IncidentID); len(kids) != 1 || kids[0].IncidentID != c2.IncidentID {
		t.Fatalf("children after unlink = %+v", kids)
	}
}

func testIncidentRecurrenceWindow(t *testing.T, s Store) {
	ctx := context.Background()
	flap := mustUpsertIncident(t, s, newIncident("o/r", "flap", t0)).Incident
	once := mustUpsertIncident(t, s, newIncident("o/r", "once", t0)).Incident
	// flap resolves four times, the first outside the window; once resolves once.
	for i := range 4 {
		at := t0.Add(time.Duration(i) * 24 * time.Hour)
		if i > 0 {
			mustUpsertIncident(t, s, newIncident("o/r", "flap", at.Add(-time.Hour)))
		}
		if _, err := s.ResolveIncident(ctx, flap.IncidentID, "sys", "", at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ResolveIncident(ctx, once.IncidentID, "sys", "", t0.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	since := t0.Add(24 * time.Hour) // window starts at the second resolution (inclusive)
	if n, err := s.CountIncidentEventsSince(ctx, flap.IncidentID, []string{"resolved"}, since); err != nil || n != 3 {
		t.Fatalf("resolutions in window = %d, %v; want 3", n, err)
	}
	if n, err := s.CountIncidentEventsSince(ctx, flap.IncidentID, []string{"resolved", "reopened"}, since); err != nil || n != 5 {
		t.Fatalf("resolutions+reopens in window = %d, %v; want 5", n, err)
	}
	if n, err := s.CountIncidentEventsSince(ctx, flap.IncidentID, nil, since); err != nil || n != 0 {
		t.Fatalf("no kinds = %d, %v; want 0", n, err)
	}
	rec, err := s.ListRecurringIncidents(ctx, "o/r", since, 3)
	if err != nil || len(rec) != 1 || rec[0].Incident.IncidentID != flap.IncidentID || rec[0].Resolutions != 3 {
		t.Fatalf("ListRecurringIncidents(3) = %+v, %v", rec, err)
	}
	if rec, err = s.ListRecurringIncidents(ctx, "o/r", since, 1); err != nil || len(rec) != 2 || rec[0].Resolutions < rec[1].Resolutions {
		t.Fatalf("ListRecurringIncidents(1) = %+v, %v; want both, most resolved first", rec, err)
	}
	if got, _ := s.GetIncident(ctx, flap.IncidentID); got.ResolvedCount != 4 {
		t.Fatalf("resolved_count = %d, want 4", got.ResolvedCount)
	}
	// Postmortem bookkeeping lives on the incident.
	got, _ := s.GetIncident(ctx, flap.IncidentID)
	got.PostmortemBeadID, got.UpdatedAt = "pm-1", t0.Add(100*time.Hour)
	if err := s.UpdateIncident(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetIncident(ctx, flap.IncidentID); got.PostmortemBeadID != "pm-1" || got.ResolvedCount != 4 {
		t.Fatalf("after update = %+v", got)
	}
}

func testIncidentActionQueries(t *testing.T, s Store) {
	ctx := context.Background()
	inc := mustUpsertIncident(t, s, newIncident("o/r", "fp", t0)).Incident
	act := func(id, status string, at time.Time) IncidentAction {
		return IncidentAction{
			ActionID: id, IncidentID: inc.IncidentID, HubRepoID: "o/r", Playbook: "restart", Plugin: "k8s",
			TargetRef: "deploy/prowlarr", Tier: 1, Status: status, StartedAt: at,
		}
	}
	for _, a := range []IncidentAction{
		act("a1", "failed", t0),
		act("a2", "failed", t0.Add(10*time.Minute)),
		act("a3", "cooldown_blocked", t0.Add(20*time.Minute)), // not an attempt
		act("a4", "succeeded", t0.Add(30*time.Minute)),
		act("a5", "failed", t0.Add(40*time.Minute)),
		act("a6", "aborted", t0.Add(50*time.Minute)),
		// Newest row and inside the queried window, yet not an attempt: it must
		// not count, become the latest attempt, or break the failure streak.
		act("a7", "cooldown_blocked", t0.Add(52*time.Minute)),
	} {
		if err := s.UpsertIncidentAction(ctx, a); err != nil {
			t.Fatalf("UpsertIncidentAction(%s): %v", a.ActionID, err)
		}
	}
	other := act("b1", "failed", t0.Add(55*time.Minute))
	other.Playbook = "flush-dns"
	if err := s.UpsertIncidentAction(ctx, other); err != nil {
		t.Fatal(err)
	}

	// Rolling attempt window.
	if n, err := s.CountIncidentActionsSince(ctx, "o/r", "restart", "deploy/prowlarr", t0.Add(30*time.Minute)); err != nil || n != 3 {
		t.Fatalf("attempts in window = %d, %v; want 3 (a4,a5,a6)", n, err)
	}
	if n, err := s.CountIncidentActionsSince(ctx, "o/r", "restart", "deploy/prowlarr", t0.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("attempts after last = %d, %v; want 0", n, err)
	}
	// Cooldown reads the newest attempt; backoff reads the failure streak.
	last, ok, err := s.LatestIncidentAction(ctx, "o/r", "restart", "deploy/prowlarr")
	if err != nil || !ok || last.ActionID != "a6" {
		t.Fatalf("LatestIncidentAction = %+v, %v, %v; want a6", last, ok, err)
	}
	if _, ok, err := s.LatestIncidentAction(ctx, "o/r", "restart", "other"); err != nil || ok {
		t.Fatalf("LatestIncidentAction(other target) ok=%v err=%v", ok, err)
	}
	if n, err := s.ConsecutiveIncidentActionFailures(ctx, "o/r", "restart", "deploy/prowlarr"); err != nil || n != 2 {
		t.Fatalf("failure streak = %d, %v; want 2 (a5,a6 since success a4)", n, err)
	}

	// Circuit breaker.
	until := t0.Add(2 * time.Hour)
	if err := s.TripIncidentCircuit(ctx, inc.IncidentID, until, "engine", "3 failures", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	open, err := s.ListCircuitOpenIncidents(ctx, "o/r", t0.Add(90*time.Minute))
	if err != nil || len(open) != 1 || open[0].CircuitOpenUntil == nil || !open[0].CircuitOpenUntil.Equal(until) {
		t.Fatalf("circuit open = %+v, %v", open, err)
	}
	if open, err = s.ListCircuitOpenIncidents(ctx, "", until); err != nil || len(open) != 0 {
		t.Fatalf("circuit at expiry = %+v, %v; want closed", open, err)
	}
	if kinds := incidentEventKinds(t, s, inc.IncidentID); !slices.Contains(kinds, "circuit_tripped") {
		t.Fatalf("events = %v, want circuit_tripped", kinds)
	}

	// Approvals: lookup by approval id, pending rows by status, tri-state flags.
	pend := act("p1", "pending_approval", t0.Add(2*time.Hour))
	pend.ApprovalID, pend.ParamsJSON = "appr-1", `{"replicas":1}`
	yes := true
	pend.PreCheckOK = &yes
	if err := s.UpsertIncidentAction(ctx, pend); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetIncidentActionByApproval(ctx, "appr-1")
	if err != nil || got.ActionID != "p1" || got.PreCheckOK == nil || !*got.PreCheckOK || got.PostVerifyOK != nil || got.ParamsJSON != `{"replicas":1}` {
		t.Fatalf("GetIncidentActionByApproval = %+v, %v", got, err)
	}
	if _, err := s.GetIncidentActionByApproval(ctx, "none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing approval = %v, want ErrNotFound", err)
	}
	pending, err := s.ListIncidentActions(ctx, IncidentActionFilter{HubRepoID: "o/r", Status: "pending_approval"})
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending actions = %+v, %v", pending, err)
	}
	pend.Status, pend.Actor = "rejected", "admin"
	if ok, err := s.TransitionIncidentAction(ctx, "pending_approval", pend); err != nil || !ok {
		t.Fatalf("TransitionIncidentAction(pending_approval->rejected) = (%v, %v), want (true, nil)", ok, err)
	}
	if got, _ = s.GetIncidentAction(ctx, "p1"); got.Status != "rejected" || got.Actor != "admin" {
		t.Fatalf("after reject = %+v", got)
	}
	// Stale expected status must not overwrite the winner; missing action_id returns false.
	stale := pend
	stale.Status, stale.Actor = "approved", "late-caller"
	if ok, err := s.TransitionIncidentAction(ctx, "pending_approval", stale); err != nil || ok {
		t.Fatalf("stale TransitionIncidentAction = (%v, %v), want (false, nil)", ok, err)
	}
	if got, _ = s.GetIncidentAction(ctx, "p1"); got.Status != "rejected" || got.Actor != "admin" {
		t.Fatalf("stale CAS mutated row: %+v", got)
	}
	missing := stale
	missing.ActionID = "missing"
	if ok, err := s.TransitionIncidentAction(ctx, "pending_approval", missing); err != nil || ok {
		t.Fatalf("missing TransitionIncidentAction = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := s.GetIncidentAction(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetIncidentAction(missing) = %v", err)
	}

	// Restart reconciliation: dispatched past its deadline aborts without retry.
	late, fresh, noDeadline := act("d1", "dispatched", t0.Add(3*time.Hour)), act("d2", "dispatched", t0.Add(3*time.Hour)), act("d3", "dispatched", t0.Add(3*time.Hour))
	dl, dl2 := t0.Add(4*time.Hour), t0.Add(6*time.Hour)
	late.DeadlineAt, fresh.DeadlineAt = &dl, &dl2
	for _, a := range []IncidentAction{late, fresh, noDeadline} {
		if err := s.UpsertIncidentAction(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	now := t0.Add(5 * time.Hour)
	aborted, err := s.ReconcileExpiredActions(ctx, "o/r", now)
	if err != nil || len(aborted) != 1 || aborted[0].ActionID != "d1" || aborted[0].Status != "aborted" {
		t.Fatalf("ReconcileExpiredActions = %+v, %v", aborted, err)
	}
	if got, _ = s.GetIncidentAction(ctx, "d1"); got.Status != "aborted" || got.CompletedAt == nil || got.ErrorMessage == "" {
		t.Fatalf("d1 = %+v", got)
	}
	for _, id := range []string{"d2", "d3"} {
		if got, _ = s.GetIncidentAction(ctx, id); got.Status != "dispatched" {
			t.Fatalf("%s = %q, want untouched dispatched", id, got.Status)
		}
	}
	if again, err := s.ReconcileExpiredActions(ctx, "", now); err != nil || len(again) != 0 {
		t.Fatalf("second reconcile = %+v, %v; want nothing", again, err)
	}
	if kinds := incidentEventKinds(t, s, inc.IncidentID); !slices.Contains(kinds, "remediation_failed") {
		t.Fatalf("events = %v, want remediation_failed", kinds)
	}
}

func testIncidentChecks(t *testing.T, s Store) {
	ctx := context.Background()
	for i, c := range []IncidentCheck{
		{CheckName: "http", Status: "ok", CheckedAt: t0},
		{CheckName: "http", Status: "failing", Severity: "sev2", ConsecutiveFailures: 2, CheckedAt: t0.Add(time.Minute)},
		{CheckName: "dns", Status: "suppressed", SuppressedBy: "tevel-maint:x", CheckedAt: t0},
	} {
		c.HubRepoID, c.Plugin = "o/r", "http"
		if err := s.AppendIncidentCheck(ctx, c); err != nil {
			t.Fatalf("AppendIncidentCheck #%d: %v", i, err)
		}
	}
	last, ok, err := s.LatestIncidentCheck(ctx, "o/r", "http")
	if err != nil || !ok || last.Status != "failing" || last.ConsecutiveFailures != 2 || last.EvidenceJSON != "{}" {
		t.Fatalf("LatestIncidentCheck = %+v, %v, %v", last, ok, err)
	}
	if _, ok, _ := s.LatestIncidentCheck(ctx, "o/r", "nope"); ok {
		t.Fatal("LatestIncidentCheck(nope) found a row")
	}
	latest, err := s.LatestIncidentChecks(ctx, "o/r")
	if err != nil || len(latest) != 2 || latest[0].CheckName != "dns" || latest[0].Severity != "info" || latest[1].Status != "failing" {
		t.Fatalf("LatestIncidentChecks = %+v, %v", latest, err)
	}
	if runs, err := s.ListIncidentChecks(ctx, "o/r", "http", 0); err != nil || len(runs) != 2 || runs[0].Status != "failing" {
		t.Fatalf("ListIncidentChecks = %+v, %v", runs, err)
	}
	if err := s.AppendIncidentCheck(ctx, IncidentCheck{
		HubRepoID: "o/other", CheckName: "http", Plugin: "http", Status: "ok", CheckedAt: t0.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("AppendIncidentCheck other repo: %v", err)
	}
	allLatest, err := s.LatestIncidentChecks(ctx, "")
	if err != nil || len(allLatest) != 3 || allLatest[0].HubRepoID != "o/other" || allLatest[1].HubRepoID != "o/r" || allLatest[2].HubRepoID != "o/r" {
		t.Fatalf("LatestIncidentChecks(\"\") = %+v, %v", allLatest, err)
	}
	allHTTP, err := s.ListIncidentChecks(ctx, "", "http", 0)
	if err != nil || len(allHTTP) != 3 || allHTTP[0].HubRepoID != "o/other" {
		t.Fatalf("ListIncidentChecks(\"\", \"http\") = %+v, %v", allHTTP, err)
	}
}

func testNotificationQueue(t *testing.T, s Store) {
	ctx := context.Background()
	mk := func(key, status string, at time.Time) NotificationLog {
		return NotificationLog{
			HubRepoID: "o/r", Notifier: "discord", EventKind: "incident_opened", DedupKey: key,
			Severity: "sev3", Status: status, CreatedAt: at,
		}
	}
	first, created, err := s.EnqueueNotification(ctx, mk("inc-1:opened", "", t0), time.Hour)
	if err != nil || !created || first.Status != "pending" || first.PayloadJSON != "{}" {
		t.Fatalf("first enqueue = %+v, %v, %v", first, created, err)
	}
	// Same key inside the window dedups; another notifier or key does not.
	dup, created, err := s.EnqueueNotification(ctx, mk("inc-1:opened", "", t0.Add(30*time.Minute)), time.Hour)
	if err != nil || created || dup.NotificationID != first.NotificationID {
		t.Fatalf("dup enqueue = %+v, %v, %v", dup, created, err)
	}
	slack := mk("inc-1:opened", "", t0.Add(time.Minute))
	slack.Notifier = "slack"
	if _, created, err = s.EnqueueNotification(ctx, slack, time.Hour); err != nil || !created {
		t.Fatalf("other notifier enqueue created=%v err=%v", created, err)
	}
	// Outside the repeat interval it is delivered again.
	if _, created, err = s.EnqueueNotification(ctx, mk("inc-1:opened", "", t0.Add(2*time.Hour)), time.Hour); err != nil || !created {
		t.Fatalf("after window created=%v err=%v", created, err)
	}
	// A failed delivery does not block a retry notification.
	failing, _, err := s.EnqueueNotification(ctx, mk("inc-2:opened", "", t0), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordNotificationAttempt(ctx, failing.NotificationID, "failed", "503", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, created, err = s.EnqueueNotification(ctx, mk("inc-2:opened", "", t0.Add(2*time.Minute)), time.Hour); err != nil || !created {
		t.Fatalf("retry after failure created=%v err=%v", created, err)
	}
	if err := s.RecordNotificationAttempt(ctx, "missing", "sent", "", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RecordNotificationAttempt(missing) = %v", err)
	}

	// Quiet hours: held rows need a hold_until, stay held until it passes, then flush.
	if _, _, err := s.EnqueueNotification(ctx, mk("held-0", "held_quiet", t0), 0); err == nil {
		t.Fatal("held_quiet without hold_until was accepted")
	}
	windowEnd := t0.Add(8 * time.Hour)
	early := windowEnd.Add(-time.Hour)
	h1, h2 := mk("held-1", "held_quiet", t0), mk("held-2", "held_quiet", t0.Add(time.Minute))
	h1.HoldUntil, h2.HoldUntil = &windowEnd, &early
	for _, h := range []NotificationLog{h1, h2} {
		if _, created, err := s.EnqueueNotification(ctx, h, 0); err != nil || !created {
			t.Fatalf("enqueue held created=%v err=%v", created, err)
		}
	}
	if flushed, err := s.FlushHeldNotifications(ctx, early.Add(-time.Second)); err != nil || len(flushed) != 0 {
		t.Fatalf("flush inside window = %+v, %v; want none", flushed, err)
	}
	flushed, err := s.FlushHeldNotifications(ctx, early)
	if err != nil || len(flushed) != 1 || flushed[0].DedupKey != "held-2" || flushed[0].Status != "pending" {
		t.Fatalf("flush at hold_until = %+v, %v; want held-2 only", flushed, err)
	}
	held, err := s.ListNotifications(ctx, NotificationFilter{Status: "held_quiet"})
	if err != nil || len(held) != 1 || held[0].DedupKey != "held-1" {
		t.Fatalf("still held = %+v, %v", held, err)
	}
	if flushed, err = s.FlushHeldNotifications(ctx, windowEnd.Add(time.Minute)); err != nil || len(flushed) != 1 || flushed[0].DedupKey != "held-1" {
		t.Fatalf("flush after window = %+v, %v", flushed, err)
	}
	if flushed, err = s.FlushHeldNotifications(ctx, windowEnd.Add(time.Hour)); err != nil || len(flushed) != 0 {
		t.Fatalf("second flush = %+v, %v; want none", flushed, err)
	}
	// Delivered rows leave the pending queue, oldest first.
	queue, err := s.ListNotifications(ctx, NotificationFilter{Notifier: "discord", Status: "pending", OldestFirst: true})
	if err != nil || len(queue) < 3 || queue[0].CreatedAt.After(queue[1].CreatedAt) {
		t.Fatalf("pending queue = %+v, %v", queue, err)
	}
	sentAt := t0.Add(9 * time.Hour)
	if err := s.RecordNotificationAttempt(ctx, queue[0].NotificationID, "sent", "", sentAt); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNotification(ctx, queue[0].NotificationID)
	if err != nil || got.Status != "sent" || got.Attempts != 1 || got.SentAt == nil || !got.SentAt.Equal(sentAt) {
		t.Fatalf("after send = %+v, %v", got, err)
	}
	if _, err := s.GetNotification(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetNotification(missing) = %v", err)
	}
}

func testPruneIncidents(t *testing.T, s Store) {
	ctx := context.Background()
	now := t0.Add(200 * 24 * time.Hour)
	old := now.Add(-100 * 24 * time.Hour)
	recent := now.Add(-10 * 24 * time.Hour)

	oldResolved := mustUpsertIncident(t, s, newIncident("o/r", "old-resolved", old)).Incident
	oldSuppressed := mustUpsertIncident(t, s, newIncident("o/r", "old-suppressed", old)).Incident
	oldOpen := mustUpsertIncident(t, s, newIncident("o/r", "old-open", old)).Incident
	recentResolved := mustUpsertIncident(t, s, newIncident("o/r", "recent-resolved", recent)).Incident
	if _, err := s.ResolveIncident(ctx, oldResolved.IncidentID, "sys", "", old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResolveIncident(ctx, recentResolved.IncidentID, "sys", "", recent); err != nil {
		t.Fatal(err)
	}
	oldSuppressed.Status, oldSuppressed.UpdatedAt = "suppressed", old
	if err := s.UpdateIncident(ctx, oldSuppressed); err != nil {
		t.Fatal(err)
	}
	if err := s.LinkIncidentParent(ctx, oldOpen.IncidentID, oldResolved.IncidentID, "x", "", old); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertIncidentAction(ctx, IncidentAction{
		ActionID: "act", IncidentID: oldResolved.IncidentID, HubRepoID: "o/r", Playbook: "p", Plugin: "k8s", Tier: 1, Status: "succeeded", StartedAt: old,
	}); err != nil {
		t.Fatal(err)
	}

	// Checks: the newest run of each check survives however old.
	for _, c := range []IncidentCheck{
		{CheckRunID: "h-old1", CheckName: "http", CheckedAt: now.Add(-40 * 24 * time.Hour)},
		{CheckRunID: "h-old2", CheckName: "http", CheckedAt: now.Add(-30 * 24 * time.Hour)},
		{CheckRunID: "h-new", CheckName: "http", CheckedAt: now.Add(-time.Hour)},
		{CheckRunID: "d-old1", CheckName: "dns", CheckedAt: now.Add(-60 * 24 * time.Hour)},
		{CheckRunID: "d-old2", CheckName: "dns", CheckedAt: now.Add(-50 * 24 * time.Hour)},
		{CheckRunID: "d-mid", CheckName: "dns", CheckedAt: now.Add(-5 * 24 * time.Hour)},
		{CheckRunID: "g-only", CheckName: "gone", CheckedAt: now.Add(-90 * 24 * time.Hour)},
	} {
		c.HubRepoID, c.Plugin, c.Status = "o/r", "http", "ok"
		if err := s.AppendIncidentCheck(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	// Notifications: only terminal rows past 30d go.
	for i, n := range []NotificationLog{
		{DedupKey: "sent-old", Status: "sent", CreatedAt: now.Add(-40 * 24 * time.Hour)},
		{DedupKey: "failed-old", Status: "failed", CreatedAt: now.Add(-40 * 24 * time.Hour)},
		{DedupKey: "sent-new", Status: "sent", CreatedAt: now.Add(-24 * time.Hour)},
		{DedupKey: "pending-old", Status: "pending", CreatedAt: now.Add(-40 * 24 * time.Hour)},
	} {
		n.Notifier, n.EventKind, n.Severity = "discord", "digest", "info"
		if _, _, err := s.EnqueueNotification(ctx, n, 0); err != nil {
			t.Fatalf("enqueue #%d: %v", i, err)
		}
	}

	res, err := s.PruneIncidents(ctx, now, IncidentRetention{})
	if err != nil {
		t.Fatal(err)
	}
	if res != (IncidentPruneResult{Incidents: 2, Checks: 4, Notifications: 2}) {
		t.Fatalf("PruneIncidents = %+v, want 2 incidents, 4 checks, 2 notifications", res)
	}
	for _, gone := range []string{oldResolved.IncidentID, oldSuppressed.IncidentID} {
		if _, err := s.GetIncident(ctx, gone); !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetIncident(%s) = %v, want pruned", gone, err)
		}
	}
	if evs, _ := s.ListIncidentEvents(ctx, oldResolved.IncidentID, 0); len(evs) != 0 {
		t.Fatalf("events of pruned incident survive: %+v", evs)
	}
	if acts, _ := s.ListIncidentActions(ctx, IncidentActionFilter{IncidentID: oldResolved.IncidentID}); len(acts) != 0 {
		t.Fatalf("actions of pruned incident survive: %+v", acts)
	}
	if got, err := s.GetIncident(ctx, oldOpen.IncidentID); err != nil || got.ParentIncidentID != "" {
		t.Fatalf("old open incident = %+v, %v; want kept with its dangling parent link cleared", got, err)
	}
	if _, err := s.GetIncident(ctx, recentResolved.IncidentID); err != nil {
		t.Fatalf("recent resolved pruned: %v", err)
	}
	var left []string
	runs, err := s.ListIncidentChecks(ctx, "o/r", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range runs {
		left = append(left, c.CheckRunID)
	}
	slices.Sort(left)
	if want := []string{"d-mid", "g-only", "h-new"}; !slices.Equal(left, want) {
		t.Fatalf("check runs left = %v, want %v", left, want)
	}
	var keys []string
	notes, err := s.ListNotifications(ctx, NotificationFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notes {
		keys = append(keys, n.DedupKey)
	}
	slices.Sort(keys)
	if want := []string{"pending-old", "sent-new"}; !slices.Equal(keys, want) {
		t.Fatalf("notifications left = %v, want %v", keys, want)
	}
}

func testIncidentRepoDelete(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")
	mustRepo(t, s, "o/keep")
	for _, repo := range []string{"o/r", "o/keep"} {
		inc := mustUpsertIncident(t, s, newIncident(repo, "fp", t0)).Incident
		if err := s.UpsertIncidentAction(ctx, IncidentAction{
			ActionID: "act-" + repo, IncidentID: inc.IncidentID, HubRepoID: repo, Playbook: "p", Plugin: "k8s", Tier: 1, Status: "dispatched", StartedAt: t0,
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendIncidentCheck(ctx, IncidentCheck{HubRepoID: repo, CheckName: "http", Plugin: "http", Status: "ok", CheckedAt: t0}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.EnqueueNotification(ctx, NotificationLog{
			HubRepoID: repo, Notifier: "discord", EventKind: "incident_opened", DedupKey: "k-" + repo, Severity: "sev2", CreatedAt: t0,
		}, 0); err != nil {
			t.Fatal(err)
		}
	}
	// Capture incident IDs before the delete so the post-delete counts query
	// the deleted repo's rows directly rather than whatever incidents survive.
	ids := map[string]string{}
	for _, repo := range []string{"o/r", "o/keep"} {
		in, err := s.ListIncidents(ctx, IncidentFilter{HubRepoID: repo})
		if err != nil || len(in) != 1 {
			t.Fatalf("ListIncidents(%s) = %+v, %v; want 1", repo, in, err)
		}
		ids[repo] = in[0].IncidentID
	}
	if err := s.DeleteRepo(ctx, "o/r"); err != nil {
		t.Fatal(err)
	}
	counts := func(repo, incidentID string) (inc, ev, act, chk, note int) {
		in, _ := s.ListIncidents(ctx, IncidentFilter{HubRepoID: repo})
		inc = len(in)
		e, _ := s.ListIncidentEvents(ctx, incidentID, 0)
		ev = len(e)
		a, _ := s.ListIncidentActions(ctx, IncidentActionFilter{IncidentID: incidentID})
		c, _ := s.ListIncidentChecks(ctx, repo, "", 0)
		n, _ := s.ListNotifications(ctx, NotificationFilter{HubRepoID: repo})
		return inc, ev, len(a), len(c), len(n)
	}
	if inc, ev, act, chk, note := counts("o/r", ids["o/r"]); inc+ev+act+chk+note != 0 {
		t.Fatalf("deleted repo left incidents=%d events=%d actions=%d checks=%d notifications=%d", inc, ev, act, chk, note)
	}
	if inc, ev, act, chk, note := counts("o/keep", ids["o/keep"]); inc != 1 || ev != 1 || act != 1 || chk != 1 || note != 1 {
		t.Fatalf("other repo lost rows: incidents=%d events=%d actions=%d checks=%d notifications=%d", inc, ev, act, chk, note)
	}
}
