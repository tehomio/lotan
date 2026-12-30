package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/watcher"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// watchEnv is the incident engine over a real hub store: a WatchDispatcher
// with fake runner streams, a NotifierHub with one recording notifier, Tier 2
// beads in a fake Dolt tracker, and a Host routing approvals and wakes, all
// on one injected clock.
type watchEnv struct {
	t       *testing.T
	ctx     context.Context
	st      hubstore.Store
	clock   *fakeClock
	d       *hubsupervisor.WatchDispatcher
	c       *hubsupervisor.WatcherCoordinator
	host    *hubsupervisor.Host
	notes   *fakeNotifier
	tracker *fakeDoltTracker
	sink    *fakeSink
	// approvals is the coordinator's OnApprovalsChange hook, bound late.
	approvals *fakeApprovalsHook
}

var watchStart = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func newWatchEnv(t *testing.T, s hubsupervisor.WatcherSettings, quiet hubsupervisor.QuietHours) *watchEnv {
	t.Helper()
	return newWatchEnvOver(t, nil, s, quiet)
}

// newWatchEnvOver is newWatchEnv over the hub store wrapped by wrap (nil
// keeps the bare store), e.g. in a hubserver.NotifyStore.
func newWatchEnvOver(t *testing.T, wrap func(hubstore.Store) hubstore.Store, s hubsupervisor.WatcherSettings, quiet hubsupervisor.QuietHours) *watchEnv {
	t.Helper()
	st := newStore(t)
	if wrap != nil {
		st = wrap(st)
	}
	clock := &fakeClock{now: watchStart}
	d := hubsupervisor.NewWatchDispatcher(hubsupervisor.WatchDispatcherOptions{Now: clock.Now})
	notes := &fakeNotifier{name: "ops"}
	reg := watcher.NewRegistry()
	if err := reg.Register(notes); err != nil {
		t.Fatal(err)
	}
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes:     map[string]hubsupervisor.NotifierRoute{"ops": {Enabled: true, Plugin: "ops", RepeatInterval: time.Hour}},
		QuietHours: quiet, Plugins: reg, Store: st, Now: clock.Now,
	})
	tracker := newFakeDoltTracker("r1")
	approvals := &fakeApprovalsHook{}
	c, err := hubsupervisor.NewWatcherCoordinator(hubsupervisor.WatcherCoordinatorOptions{
		Settings: s, Store: st, Dispatcher: d, Notifier: nh, Now: clock.Now, OnApprovalsChange: approvals.changed,
		Beads: &hubsupervisor.DoltIncidentBeads{Repos: st, Trackers: func(hubstore.Repo) (hubsupervisor.IncidentBeadTracker, error) { return tracker, nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	host := newHost(t, hubsupervisor.Options{Incidents: c, Sink: sink, Now: clock.Now})
	return &watchEnv{t: t, ctx: context.Background(), st: st, clock: clock, d: d, c: c, host: host, notes: notes, tracker: tracker, sink: sink, approvals: approvals}
}

func (e *watchEnv) tick() {
	e.t.Helper()
	if err := e.c.Tick(e.ctx); err != nil {
		e.t.Fatalf("Tick: %v", err)
	}
}

// lastJob is the newest job of kind sent to r whose spec names check (any
// check when empty).
func (e *watchEnv) lastJob(r *fakeWatchRunner, kind, check string) *hubpb.WatchJob {
	e.t.Helper()
	jobs := r.jobs(kind)
	for i := len(jobs) - 1; i >= 0; i-- {
		spec, err := watcher.DecodeJobSpec(jobs[i].GetSpecJson())
		if err != nil {
			e.t.Fatalf("job spec: %v", err)
		}
		if check == "" || spec.Check == check {
			return jobs[i]
		}
	}
	e.t.Fatalf("no %s job for %q sent to %s", kind, check, r.clientID)
	return nil
}

func (e *watchEnv) report(r *fakeWatchRunner, job *hubpb.WatchJob, res *hubpb.WatchJobResult) {
	res.JobId, res.Attempt = job.GetJobId(), job.GetAttempt()
	e.d.JobResult(e.ctx, r.clientID, r.session, res)
}

// probe dispatches the due checks and reports status for check.
func (e *watchEnv) probe(r *fakeWatchRunner, check, status string, res *hubpb.WatchJobResult) {
	e.t.Helper()
	e.tick()
	if res == nil {
		res = &hubpb.WatchJobResult{}
	}
	res.Status = status
	e.report(r, e.lastJob(r, watcher.JobKindProbe, check), res)
}

func (e *watchEnv) incident(fp string) hubstore.Incident {
	e.t.Helper()
	in, err := e.st.GetIncidentByFingerprint(e.ctx, repoID, fp)
	if err != nil {
		e.t.Fatalf("incident %s: %v", fp, err)
	}
	return in
}

func (e *watchEnv) events(incidentID, kind string) []hubstore.IncidentEvent {
	e.t.Helper()
	all, err := e.st.ListIncidentEvents(e.ctx, incidentID, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []hubstore.IncidentEvent
	for _, ev := range all {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func (e *watchEnv) cards() []hubstore.Approval {
	e.t.Helper()
	cards, err := e.st.ListApprovals(e.ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.IncidentRemediateKind})
	if err != nil {
		e.t.Fatal(err)
	}
	return cards
}

func (e *watchEnv) decide(card hubstore.Approval, status, by string) {
	e.t.Helper()
	if err := e.st.ResolveApproval(e.ctx, hubstore.ApprovalDecision{ApprovalID: card.ApprovalID, Status: status, DecidedBy: by, Now: e.clock.Now()}); err != nil {
		e.t.Fatal(err)
	}
	decided, err := e.st.GetApproval(e.ctx, card.ApprovalID)
	if err != nil {
		e.t.Fatal(err)
	}
	e.host.ApprovalDecided(e.ctx, decided)
}

var inCluster = []string{"in-cluster"}

func watchCheck(service string) hubsupervisor.WatchCheck {
	return hubsupervisor.WatchCheck{
		Enabled: true, Repo: repoID, Service: service, Plugin: "http", RunnerTags: inCluster,
		Interval: time.Minute, FailureThreshold: 1, Severity: "sev3",
	}
}

func syncPlaybook() hubsupervisor.WatchRemediation {
	return hubsupervisor.WatchRemediation{
		Enabled: true, Repo: repoID, Plugin: "http", Action: "arr_command", RunnerTags: inCluster,
		Cooldown: 30 * time.Minute, BackoffMultiplier: 2, MaxAttemptsPerWindow: 2, AttemptWindow: 6 * time.Hour,
		CircuitBreakerDuration: 12 * time.Hour,
		AllowedParams:          watcher.ParamSchema{"download_id": {Type: watcher.ParamTypeString, Required: true, Pattern: "^[a-f0-9]{16}$"}},
	}
}

const goodParams = `{"remediation_params":{"download_id":"0123456789abcdef"}}`

func TestWatchJobsMatchRunnerAndTimeOutWithoutBlindRetry(t *testing.T) {
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, Checks: map[string]hubsupervisor.WatchCheck{"api": watchCheck("api")}}, hubsupervisor.QuietHours{})
	e.tick() // no runner yet: the check stays due instead of waiting an interval
	foreign := attachWatchRunner(e.d, "run-foreign", "other/repo", inCluster, []string{"http"})
	untagged := attachWatchRunner(e.d, "run-lan", repoID, []string{"lan"}, []string{"http"})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})

	e.tick()
	if len(foreign.jobs("")) != 0 || len(untagged.jobs("")) != 0 {
		t.Fatal("a job went to a runner of another repository or without the check's runner tags")
	}
	job := e.lastJob(r, watcher.JobKindProbe, "api")
	if job.GetHubRepoId() != repoID || job.GetPlugin() != "http" || job.GetDeadlineAt() == "" {
		t.Fatalf("job = %v; want a deadline-bound http probe of %s", job, repoID)
	}

	// No result: the deadline aborts the job; nothing is re-sent before the
	// check's next interval.
	e.clock.Advance(46 * time.Second)
	e.tick()
	if a := r.aborts(); len(a) != 1 || a[0].GetJobId() != job.GetJobId() {
		t.Fatalf("aborts = %v; want the timed-out job aborted", a)
	}
	latest, ok, err := e.st.LatestIncidentCheck(e.ctx, repoID, "api")
	if err != nil || !ok || latest.Status != "timeout" {
		t.Fatalf("latest check = %+v %v %v; want a timeout row", latest, ok, err)
	}
	if n := len(r.jobs(watcher.JobKindProbe)); n != 1 {
		t.Fatalf("probe jobs = %d; want no immediate retry", n)
	}
	// A late result for the aborted job is dropped.
	e.report(r, job, &hubpb.WatchJobResult{Status: "failing"})
	if in, err := e.st.GetIncidentByFingerprint(e.ctx, repoID, "check:api"); err == nil {
		t.Fatalf("a late result opened incident %+v", in)
	}
	// A job the runner holds that the hub does not know is aborted.
	e.d.RunnerCapacity(e.ctx, r.clientID, r.session, &hubpb.WatchRunnerCapacity{FreeSlots: 1, ActiveJobIds: []string{"from-before-restart"}})
	if a := r.aborts(); len(a) != 2 || a[1].GetJobId() != "from-before-restart" {
		t.Fatalf("aborts = %v; want the unknown job aborted", a)
	}
}

func TestRestartReconcilesExpiredRemediationToAbortedAndEscalates(t *testing.T) {
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()}}, hubsupervisor.QuietHours{})
	up, err := e.st.UpsertIncident(e.ctx, hubstore.Incident{HubRepoID: repoID, Fingerprint: "check:api", Source: "api", SourceKind: "probe",
		Severity: "sev2", Status: "remediating", Title: "api failing", LastSeenAt: watchStart.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	deadline := watchStart.Add(-time.Minute)
	if err := e.st.UpsertIncidentAction(e.ctx, hubstore.IncidentAction{ActionID: "a1", IncidentID: up.Incident.IncidentID, HubRepoID: repoID,
		Playbook: "sync", Plugin: "http", TargetRef: "api", Tier: 1, Status: "dispatched", JobID: "old-job", StartedAt: watchStart.Add(-10 * time.Minute),
		DeadlineAt: &deadline}); err != nil {
		t.Fatal(err)
	}
	// The hub restarted: the fresh coordinator never saw the job.
	e.tick()
	act, err := e.st.GetIncidentAction(e.ctx, "a1")
	if err != nil || act.Status != "aborted" {
		t.Fatalf("action = %+v, %v; want aborted", act, err)
	}
	in := e.incident("check:api")
	if in.Status != "escalated" || in.BeadID == "" || in.CircuitOpenUntil == nil {
		t.Fatalf("incident = %+v; want escalated to a bead with its circuit open", in)
	}
	e.tick()
	if open, _ := e.tracker.Unfinished(); len(open) != 1 {
		t.Fatalf("beads = %v; want exactly one", open)
	}
}

func TestTier1PlaybookOpensOneCardAndDispatchesOnlyAfterApproval(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk}, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})

	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
	e.clock.Advance(time.Minute)
	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})

	in := e.incident("check:prowlarr")
	cards := e.cards()
	if in.Status != "awaiting_approval" || len(cards) != 1 || in.ApprovalID != cards[0].ApprovalID {
		t.Fatalf("incident %s with cards %v; want awaiting_approval on exactly one card", in.Status, cards)
	}
	if want := in.IncidentID + ":sync:1"; cards[0].TargetRef != want {
		t.Fatalf("card target_ref = %q; want %q", cards[0].TargetRef, want)
	}
	if len(r.jobs(watcher.JobKindRemediate)) != 0 {
		t.Fatal("a remediation ran before approval")
	}
	if got := e.notes.got(hubsupervisor.NotifyApprovalPending); len(got) != 1 || got[0].ApprovalID != cards[0].ApprovalID {
		t.Fatalf("approval_pending notifications = %v; want one for the card", got)
	}

	// The decision event is lost (a full Host queue or a restart): the next
	// Tick reconciles the decided card, and a late event changes nothing.
	if err := e.st.ResolveApproval(e.ctx, hubstore.ApprovalDecision{ApprovalID: cards[0].ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "oidc:admin", Now: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	e.tick()
	e.tick()
	if n := len(r.jobs(watcher.JobKindRemediate)); n != 1 {
		t.Fatalf("remediate jobs after the reconciling ticks = %d; want one", n)
	}
	decided, err := e.st.GetApproval(e.ctx, cards[0].ApprovalID)
	if err != nil {
		t.Fatal(err)
	}
	e.host.ApprovalDecided(e.ctx, decided)
	jobs := r.jobs(watcher.JobKindRemediate)
	if len(jobs) != 1 || jobs[0].GetApprovalId() != cards[0].ApprovalID {
		t.Fatalf("remediate jobs = %v; want one carrying the approval", jobs)
	}
	spec, _ := watcher.DecodeJobSpec(jobs[0].GetSpecJson())
	if spec.Action != "arr_command" || spec.Params["download_id"] != "0123456789abcdef" || spec.AllowedParams["download_id"].Pattern == "" {
		t.Fatalf("remediate spec = %+v; want the action, validated params and the allowlist", spec)
	}
	e.report(r, jobs[0], &hubpb.WatchJobResult{Status: "ok", PreCheckPassed: true, PostVerifyPassed: true})

	in = e.incident("check:prowlarr")
	acts, _ := e.st.ListIncidentActions(e.ctx, hubstore.IncidentActionFilter{IncidentID: in.IncidentID})
	if in.Status != "resolved" || len(acts) != 1 || acts[0].Status != "succeeded" || acts[0].Actor != "oidc:admin" {
		t.Fatalf("incident %s, actions %+v; want resolved by one succeeded action", in.Status, acts)
	}
	audit, _ := e.st.ListAudit(e.ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditIncidentRemediate})
	if len(audit) != 1 || audit[0].Outcome != hubstore.AuditOK {
		t.Fatalf("audit = %+v; want the dispatch audited", audit)
	}
	if len(e.notes.got(hubsupervisor.NotifyIncidentResolved)) != 1 {
		t.Fatal("want one incident_resolved notification")
	}
}

func TestRejectedCardEscalatesToOneTier2BeadWithoutDispatch(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk}, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})

	e.decide(e.cards()[0], hubstore.ApprovalRejected, "operator-1")
	e.host.ApprovalDecided(e.ctx, e.cards()[0]) // a repeated decision is harmless

	if n := len(r.jobs(watcher.JobKindRemediate)); n != 0 {
		t.Fatalf("remediate jobs = %d; want none after a rejection", n)
	}
	in := e.incident("check:prowlarr")
	acts, _ := e.st.ListIncidentActions(e.ctx, hubstore.IncidentActionFilter{IncidentID: in.IncidentID})
	open, _ := e.tracker.Unfinished()
	if in.Status != "escalated" || len(acts) != 1 || acts[0].Status != "rejected" || len(open) != 1 || open[0].ID != in.BeadID {
		t.Fatalf("incident %+v, actions %+v, beads %v; want escalated to one bead with a rejected action", in, acts, open)
	}
	if got := e.notes.got(hubsupervisor.NotifyIncidentEscalated); len(got) != 1 {
		t.Fatalf("incident_escalated notifications = %v; want one", got)
	}
	if !slices.ContainsFunc(e.sink.got(), func(w *hubpb.SupervisorWake) bool { return w.GetKind() == hubsupervisor.WakeIncidentEscalated }) {
		t.Fatal("want an incident-escalated supervisor wake")
	}
}

func TestOptInPlaybookRunsUnattendedAndFailureTripsTheCircuit(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	pb := syncPlaybook()
	pb.Unattended = true
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk}, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": pb}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})

	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
	if len(e.cards()) != 0 {
		t.Fatal("an opted-in playbook opened an approval card")
	}
	jobs := r.jobs(watcher.JobKindRemediate)
	if len(jobs) != 1 || jobs[0].GetApprovalId() != "" {
		t.Fatalf("remediate jobs = %v; want one unattended dispatch", jobs)
	}
	e.report(r, jobs[0], &hubpb.WatchJobResult{Status: "failing", PreCheckPassed: true, PostVerifyPassed: false})

	in := e.incident("check:prowlarr")
	if in.Status != "escalated" || in.CircuitOpenUntil == nil || !in.CircuitOpenUntil.Equal(watchStart.Add(12*time.Hour)) || in.BeadID == "" {
		t.Fatalf("incident = %+v; want escalated with a 12h circuit and a bead", in)
	}
	// Recovery and a new failure inside the breaker: no further Tier 1, the
	// same single bead.
	e.clock.Advance(time.Minute)
	e.probe(r, "prowlarr", "ok", nil)
	e.clock.Advance(time.Hour)
	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
	if n := len(r.jobs(watcher.JobKindRemediate)); n != 1 {
		t.Fatalf("remediate jobs = %d; want the open circuit to block a second", n)
	}
	if open, _ := e.tracker.Unfinished(); len(open) != 1 {
		t.Fatalf("beads = %v; want one", open)
	}
	// The open circuit is recorded and escalates the reopened episode.
	in = e.incident("check:prowlarr")
	acts, _ := e.st.ListIncidentActions(e.ctx, hubstore.IncidentActionFilter{IncidentID: in.IncidentID, Status: "circuit_open"})
	if in.Status != "escalated" || len(acts) != 1 || len(e.events(in.IncidentID, "escalated")) != 2 {
		t.Fatalf("incident %s, circuit_open actions %v; want the reopened episode escalated with the circuit recorded", in.Status, acts)
	}
}

func TestUnlistedRemediationParamsAreRefusedBeforeAnyCard(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk}, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: `{"remediation_params":{"download_id":"x; rm -rf /","extra":1}}`})

	if len(e.cards()) != 0 || len(r.jobs(watcher.JobKindRemediate)) != 0 {
		t.Fatal("malformed parameters reached a card or a job")
	}
	audit, _ := e.st.ListAudit(e.ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: hubsupervisor.AuditIncidentRemediate})
	if len(audit) != 1 || audit[0].Outcome != hubstore.AuditDenied {
		t.Fatalf("audit = %+v; want one denied entry", audit)
	}
}

func TestBlastRadiusGroupsTheStormUnderTheRootIncident(t *testing.T) {
	sonarr := watchCheck("sonarr")
	sonarr.Remediation = "sync"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks:       map[string]hubsupervisor.WatchCheck{"sonarr": sonarr, "postgres": watchCheck("postgres"), "prowlarr": watchCheck("prowlarr")},
		Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()},
		Topology: hubsupervisor.WatcherTopology{StormWindow: 5 * time.Minute, Services: map[string][]string{
			"sonarr": {"prowlarr", "postgres"}, "prowlarr": {"postgres"},
		}},
	}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})

	// A child fails first and opens its card; its root fails within the
	// storm window and adopts it; a second child then fails under the root.
	e.probe(r, "sonarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
	e.clock.Advance(time.Minute)
	e.probe(r, "postgres", "failing", nil)
	e.clock.Advance(time.Minute)
	e.probe(r, "prowlarr", "failing", nil)

	root := e.incident("check:postgres")
	for _, fp := range []string{"check:sonarr", "check:prowlarr"} {
		if in := e.incident(fp); in.ParentIncidentID != root.IncidentID || len(e.events(in.IncidentID, "correlated")) != 1 {
			t.Fatalf("%s parent = %q; want root %s with a correlated event", fp, in.ParentIncidentID, root.IncidentID)
		}
	}
	cards := e.cards()
	if len(cards) != 1 || cards[0].Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("cards = %+v; want the adopted child's card withdrawn", cards)
	}
	if opened := e.notes.got(hubsupervisor.NotifyIncidentOpened); len(opened) != 2 || opened[1].IncidentID != root.IncidentID {
		t.Fatalf("incident_opened = %v; want the first child and the root only", opened)
	}

	// The root resolves: the children are unlinked and re-evaluated.
	e.clock.Advance(time.Minute)
	e.probe(r, "postgres", "ok", nil)
	if in := e.incident("check:prowlarr"); in.ParentIncidentID != "" {
		t.Fatalf("child parent after root resolved = %q; want unlinked", in.ParentIncidentID)
	}
	e.probe(r, "prowlarr", "failing", nil)
	if opened := e.notes.got(hubsupervisor.NotifyIncidentOpened); len(opened) != 3 {
		t.Fatalf("incident_opened = %d; want the re-evaluated child to notify", len(opened))
	}
}

func TestNewRootIncidentCorrelatesHubAndProviderChanges(t *testing.T) {
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, ChangeLookback: time.Hour, ChangeProviders: []string{"k8s_cluster"},
		Providers: map[string]hubsupervisor.WatchProvider{"k8s_cluster": {Plugin: "k8s", RunnerTags: inCluster}},
		Checks:    map[string]hubsupervisor.WatchCheck{"api": watchCheck("api")}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http", "k8s"})
	for _, a := range []hubstore.AuditEntry{
		{At: watchStart.Add(-20 * time.Minute), Action: "deploy.exec", Target: "api@abc123", Outcome: hubstore.AuditOK, HubRepoID: repoID},
		{At: watchStart.Add(-3 * time.Hour), Action: "pr.merge", Target: "#9", Outcome: hubstore.AuditOK, HubRepoID: repoID},
	} {
		if _, err := e.st.AppendAudit(e.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	e.probe(r, "api", "failing", nil)
	change := e.lastJob(r, watcher.JobKindChangeQuery, "")
	ev, _ := json.Marshal(watcher.ChangeQueryResult{Changes: []watcher.ChangeRecord{{
		Kind: "HelmRelease", Namespace: "media", Name: "api", Revision: "v2", Summary: "lastAppliedRevision changed", Timestamp: watchStart.Add(-5 * time.Minute),
	}}})
	e.report(r, change, &hubpb.WatchJobResult{Status: "ok", EvidenceJson: string(ev)})

	in := e.incident("check:api")
	var evidence struct {
		Changes []hubsupervisor.RecentChange `json:"recent_changes"`
	}
	if err := json.Unmarshal([]byte(in.EvidenceJSON), &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence.Changes) != 2 || evidence.Changes[0].Source != "k8s_cluster" || evidence.Changes[1].Kind != "deploy.exec" {
		t.Fatalf("recent_changes = %+v; want the provider change and the in-window deploy only", evidence.Changes)
	}
	if n := len(e.events(in.IncidentID, "change_correlated")); n != 2 {
		t.Fatalf("change_correlated events = %d; want one per source", n)
	}
	if opened := e.notes.got(hubsupervisor.NotifyIncidentOpened); len(opened) != 1 || opened[0].Fields["recent_changes"] != "1" {
		t.Fatalf("incident_opened = %v; want the hub change count in the notification", opened)
	}
}

func TestResolvedSev1AndRecurringIncidentsFileOnePostmortemBead(t *testing.T) {
	db, cache := watchCheck("db"), watchCheck("cache")
	db.Severity = "sev1"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"db": db, "cache": cache},
		Postmortem: hubsupervisor.WatcherPostmortem{Enabled: true, OnSeverities: []string{"sev1"}, RecurrenceThreshold: 2,
			RecurrenceWindow: 336 * time.Hour, AutoFileBead: true, BeadLabels: []string{"postmortem", "toil-reduction"}},
	}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	cycle := func(check string) {
		e.probe(r, check, "failing", nil)
		e.clock.Advance(time.Minute)
		e.probe(r, check, "ok", nil)
		e.clock.Advance(time.Minute)
	}

	cycle("db")
	cycle("db")
	in := e.incident("check:db")
	open, _ := e.tracker.Unfinished()
	if len(open) != 1 || in.PostmortemBeadID != open[0].ID || !slices.Contains(open[0].Labels, "toil-reduction") {
		t.Fatalf("beads %v, incident postmortem bead %q; want one labelled postmortem bead", open, in.PostmortemBeadID)
	}
	if n := len(e.events(in.IncidentID, "postmortem_requested")); n != 2 {
		t.Fatalf("postmortem_requested = %d; want one per resolution", n)
	}
	if n := len(e.notes.got(hubsupervisor.NotifyPostmortemDue)); n != 1 {
		t.Fatalf("postmortem_due notifications = %d; want one for the one bead", n)
	}
	if !slices.ContainsFunc(e.sink.got(), func(w *hubpb.SupervisorWake) bool { return w.GetKind() == hubsupervisor.WakeIncidentPostmortem }) {
		t.Fatal("want a postmortem wake")
	}

	// A sev3 files only once it recurs up to the threshold.
	cycle("cache")
	if open, _ := e.tracker.Unfinished(); len(open) != 1 {
		t.Fatalf("beads after one sev3 resolution = %d; want still one", len(open))
	}
	cycle("cache")
	if open, _ := e.tracker.Unfinished(); len(open) != 2 || e.incident("check:cache").PostmortemBeadID == "" {
		t.Fatalf("beads after the sev3 recurred = %d; want a second postmortem bead", len(open))
	}
}

func TestSelfMonitorOpensRunnerOfflineAndStaleCheckIncidents(t *testing.T) {
	chk := watchCheck("api")
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, Checks: map[string]hubsupervisor.WatchCheck{"api": chk},
		SelfMonitor: hubsupervisor.WatcherSelfMonitor{Enabled: true, RunnerOfflineAfter: 5 * time.Minute, CheckStaleMultiplier: 3}},
		hubsupervisor.QuietHours{Enabled: true, Start: "00:00", End: "23:59", BypassSeverities: []string{"sev1"}})
	e.tick()
	e.clock.Advance(6 * time.Minute)
	e.tick()
	offline := e.incident("self:runner-offline:in-cluster")
	if offline.SourceKind != "self" || offline.Severity != "sev1" || offline.Status != "open" {
		t.Fatalf("offline incident = %+v; want an open sev1 self incident", offline)
	}
	if got := e.notes.got(hubsupervisor.NotifyIncidentOpened); len(got) != 1 || got[0].Severity != watcher.SeveritySev1 {
		t.Fatalf("pages = %v; want the sev1 delivered despite quiet hours", got)
	}

	// A runner reconnects but the check never reports: the offline incident
	// resolves and a stale-check sev2 opens.
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	e.tick()
	if in := e.incident("self:runner-offline:in-cluster"); in.Status != "resolved" {
		t.Fatalf("offline incident = %s; want resolved on reconnect", in.Status)
	}
	// Interval by interval, every probe times out: a synthesized timeout is
	// no result, so the stale sev2 opens and never falsely resolves.
	for i := range 4 {
		e.clock.Advance(46 * time.Second) // the probe times out
		e.tick()
		if in, err := e.st.GetIncidentByFingerprint(e.ctx, repoID, "self:check-stale:api"); err != nil || in.Status != "open" {
			t.Fatalf("interval %d: stale incident = %+v, %v; want open while every probe times out", i, in, err)
		}
		e.clock.Advance(14 * time.Second) // the next interval dispatches again
		e.tick()
	}
	if n := len(r.jobs(watcher.JobKindProbe)); n < 4 {
		t.Fatalf("probe jobs = %d; want one per interval", n)
	}
	stale := e.incident("self:check-stale:api")
	if stale.Severity != "sev2" || stale.Status != "open" || stale.ResolvedCount != 0 {
		t.Fatalf("stale incident = %+v; want an open sev2 never resolved by a timeout", stale)
	}
	e.report(r, e.lastJob(r, watcher.JobKindProbe, "api"), &hubpb.WatchJobResult{Status: "ok"})
	e.tick()
	if in := e.incident("self:check-stale:api"); in.Status != "resolved" {
		t.Fatalf("stale incident = %s; want resolved once the check reports", in.Status)
	}

	// A connected runner that drops counts from the drop, not from startup.
	r.detach()
	e.clock.Advance(time.Second)
	e.tick()
	if in := e.incident("self:runner-offline:in-cluster"); in.Status != "resolved" {
		t.Fatalf("offline incident %s one second after the runner dropped; want runner_offline_after to elapse first", in.Status)
	}
	e.clock.Advance(5 * time.Minute)
	e.tick()
	if in := e.incident("self:runner-offline:in-cluster"); in.Status != "open" {
		t.Fatalf("offline incident = %s; want reopened after runner_offline_after", in.Status)
	}
}

func TestMaintenanceSilenceSuppressesIncidentCardAndAlerts(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, SilenceProvider: "am",
		Providers:    map[string]hubsupervisor.WatchProvider{"am": {Plugin: "alertmanager", Endpoint: "http://am/api/v2/silences", TagPrefix: "[tevel-maint:"}},
		Checks:       map[string]hubsupervisor.WatchCheck{"prowlarr": chk},
		Remediations: map[string]hubsupervisor.WatchRemediation{"sync": syncPlaybook()}}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	e.tick()
	job := e.lastJob(r, watcher.JobKindProbe, "prowlarr")
	spec, _ := watcher.DecodeJobSpec(job.GetSpecJson())
	if spec.Silence == nil || spec.Silence.TagPrefix != "[tevel-maint:" || spec.Silence.Labels["service"] != "prowlarr" {
		t.Fatalf("probe spec silence = %+v; want the maintenance silence query", spec.Silence)
	}
	e.report(r, job, &hubpb.WatchJobResult{Status: "failing", Silenced: true, SilenceReason: "[tevel-maint: arr upgrade]", EvidenceJson: goodParams})

	latest, _, _ := e.st.LatestIncidentCheck(e.ctx, repoID, "prowlarr")
	if latest.Status != "suppressed" || latest.SuppressedBy != "[tevel-maint: arr upgrade]" {
		t.Fatalf("check = %+v; want suppressed by the silence", latest)
	}
	if _, err := e.st.GetIncidentByFingerprint(e.ctx, repoID, "check:prowlarr"); err == nil {
		t.Fatal("a silenced failure opened an incident")
	}
	if len(e.cards()) != 0 || len(r.jobs(watcher.JobKindRemediate)) != 0 || len(e.notes.got("")) != 0 {
		t.Fatal("a silenced failure produced a card, a remediation or a notification")
	}
}

func TestNotifierHubHoldsQuietHoursAndPagesSev1(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	clock := &fakeClock{now: time.Date(2026, 12, 20, 1, 0, 0, 0, la)} // inside 23:00-07:00
	ops, chat := &fakeNotifier{name: "ops"}, &fakeNotifier{name: "chat"}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	_ = reg.Register(chat)
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: map[string]hubsupervisor.NotifierRoute{
			"ops":  {Enabled: true, Plugin: "ops", RepeatInterval: 4 * time.Hour},
			"chat": {Enabled: true, Plugin: "chat", MinSeverity: "sev2", Events: []string{hubsupervisor.NotifyIncidentOpened}, Repos: []string{"other/repo"}},
		},
		QuietHours: hubsupervisor.QuietHours{Enabled: true, Location: la, Start: "23:00", End: "07:00", MorningDigest: true},
		Plugins:    reg, Store: st, Now: clock.Now,
	})
	notify := func(sev, title string) []hubstore.NotificationLog {
		t.Helper()
		rows, err := nh.Notify(ctx, hubsupervisor.NotifyEvent{Kind: hubsupervisor.NotifyIncidentOpened, Severity: sev, HubRepoID: repoID, RepoName: repoID, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	held := notify("sev3", "queue stalled")
	notify("sev1", "database down")
	notify("sev1", "database down") // a repeat inside repeat_interval

	wantHold := time.Date(2026, 12, 20, 7, 0, 0, 0, la)
	if len(held) != 1 || held[0].Status != hubstore.NotificationHeldQuiet || !held[0].HoldUntil.Equal(wantHold) {
		t.Fatalf("sev3 row = %+v; want held_quiet until 07:00 local", held)
	}
	if got := ops.got(""); len(got) != 1 || got[0].Severity != watcher.SeveritySev1 {
		t.Fatalf("delivered = %v; want only the sev1, once", got)
	}
	if len(chat.got("")) != 0 {
		t.Fatal("a notifier scoped to another repository received the event")
	}

	clock.Advance(5 * time.Hour) // 06:00, still quiet
	if err := nh.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if len(ops.got("")) != 1 {
		t.Fatal("a held notification flushed inside the quiet window")
	}
	clock.Advance(time.Hour + time.Minute)
	if err := nh.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	digest := ops.got(hubsupervisor.NotifyDigest)
	if len(digest) != 1 || !strings.Contains(digest[0].Summary, "queue stalled") {
		t.Fatalf("digest = %v; want the held sev3 in the morning digest", digest)
	}
	rows, _ := st.ListNotifications(ctx, hubstore.NotificationFilter{Status: hubstore.NotificationSent})
	if len(rows) != 2 {
		t.Fatalf("sent rows = %d; want the sev1 and the flushed sev3", len(rows))
	}
	// The night DST starts, the window still ends at 07:00 local.
	q := hubsupervisor.QuietHours{Enabled: true, Location: la, Start: "23:00", End: "07:00"}
	if until, ok := q.QuietUntil(time.Date(2026, 3, 7, 23, 30, 0, 0, la)); !ok || !until.Equal(time.Date(2026, 3, 8, 7, 0, 0, 0, la)) {
		t.Fatalf("quiet until %v (%v); want 07:00 PDT on the DST night", until.In(la), ok)
	}
}

func TestNotifierHubRoutesNeedsDecisionEscalationsMostSevereFirst(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ops := &fakeNotifier{name: "ops"}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes:  map[string]hubsupervisor.NotifierRoute{"ops": {Enabled: true, Plugin: "ops", Events: []string{hubsupervisor.NotifyNeedsDecision}, RepeatInterval: time.Hour}},
		Plugins: reg, Store: st, Now: func() time.Time { return watchStart },
	})
	escs := []*hubpb.SupervisorEscalation{
		{Id: "e1", DedupKey: "k1", Repo: repoID, Severity: "sev3", Disposition: "needs_decision", Summary: "minor"},
		{Id: "e2", DedupKey: "k2", Repo: repoID, Severity: "sev1", Disposition: "needs_decision", Summary: "page"},
		{Id: "e3", DedupKey: "k3", Repo: repoID, Severity: "sev1", Disposition: "parked", Summary: "parked"},
	}
	for range 2 {
		if err := nh.NotifyEscalations(ctx, escs); err != nil {
			t.Fatal(err)
		}
	}
	got := ops.got(hubsupervisor.NotifyNeedsDecision)
	if len(got) != 2 || got[0].Summary != "page" || got[1].Summary != "minor" {
		t.Fatalf("needs_decision notifications = %v; want page then minor, each once", got)
	}
}

func TestAlertWebhookRecordsTheIncidentAndDefectsFilesOneBead(t *testing.T) {
	a := newAlertBeadHostWith(t, func(st hubstore.Store, now func() time.Time) *hubsupervisor.WatcherCoordinator {
		c, err := hubsupervisor.NewWatcherCoordinator(hubsupervisor.WatcherCoordinatorOptions{Store: st, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		return c
	})
	ctx := context.Background()
	fire := func(id, state string) {
		t.Helper()
		if _, err := a.host.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
			ID: id, ChannelName: "grafana", Timestamp: a.now.Format(time.RFC3339), State: state, Severity: "critical",
			Title: "VaultPermissionDeniedBurst: too many denials",
			Body:  "labels: alertname=VaultPermissionDeniedBurst, service=vault, severity=critical",
		}}); err != nil {
			t.Fatalf("IngestAlertWebhook: %v", err)
		}
	}
	fire("wh:1:0", "firing")
	fire("wh:2:0", "firing")

	incs, err := a.st.ListIncidents(ctx, hubstore.IncidentFilter{HubRepoID: repoID})
	if err != nil || len(incs) != 1 || incs[0].SourceKind != "webhook" || incs[0].OccurrenceCount != 2 || incs[0].Severity != "sev1" || incs[0].Service != "vault" {
		t.Fatalf("incidents = %+v, %v; want one sev1 vault webhook incident seen twice", incs, err)
	}
	open, _ := a.tracker.Unfinished()
	if len(open) != 1 || !slices.Contains(open[0].Labels, defects.LabelReproRequired) {
		t.Fatalf("beads = %+v; want exactly one defect bead (no AlertsFlow duplicate)", open)
	}
	if states, _ := a.st.ListFlowStates(ctx, supervisorflows.AlertsFlowName); len(states) != 0 {
		t.Fatalf("alerts flow state = %v; want the claimed alerts kept off AlertsFlow's new-alert path", states)
	}
	fire("wh:3:0", "resolved")
	if in, _ := a.st.GetIncident(ctx, incs[0].IncidentID); in.Status != "resolved" {
		t.Fatalf("incident after resolve = %s; want resolved", in.Status)
	}
}

func TestHeldTier1ResumesOnceItsHoldExpiresAndBackoffNeverOverflows(t *testing.T) {
	chk := watchCheck("prowlarr")
	chk.Remediation = "sync"
	pb := syncPlaybook()
	pb.Unattended, pb.CircuitBreakerDuration, pb.MaxAttemptsPerWindow = true, 0, 0
	setup := func(t *testing.T) (*watchEnv, *fakeWatchRunner) {
		e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
			Checks: map[string]hubsupervisor.WatchCheck{"prowlarr": chk}, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": pb}}, hubsupervisor.QuietHours{})
		return e, attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	}
	failing := &hubpb.WatchJobResult{EvidenceJson: goodParams}

	t.Run("cooldown expiry", func(t *testing.T) {
		e, r := setup(t)
		e.probe(r, "prowlarr", "failing", failing)
		e.report(r, e.lastJob(r, watcher.JobKindRemediate, ""), &hubpb.WatchJobResult{Status: "ok", PreCheckPassed: true, PostVerifyPassed: true})
		e.clock.Advance(time.Minute)
		e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams}) // reopens inside the 30m cooldown
		if n := len(r.jobs(watcher.JobKindRemediate)); n != 1 || e.incident("check:prowlarr").Status != "open" {
			t.Fatalf("remediate jobs = %d; want the cooldown to hold Tier 1 on an open incident", n)
		}
		e.clock.Advance(30 * time.Minute)
		e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
		if n := len(r.jobs(watcher.JobKindRemediate)); n != 2 {
			t.Fatalf("remediate jobs = %d; want Tier 1 to resume once the cooldown expired", n)
		}
	})

	t.Run("silence expiry", func(t *testing.T) {
		e, r := setup(t)
		e.probe(r, "prowlarr", "failing", failing)
		e.report(r, e.lastJob(r, watcher.JobKindRemediate, ""), &hubpb.WatchJobResult{Status: "suppressed", Silenced: true, SilenceReason: "maint"})
		e.clock.Advance(time.Minute)
		e.probe(r, "prowlarr", "failing", &hubpb.WatchJobResult{EvidenceJson: goodParams})
		if n := len(r.jobs(watcher.JobKindRemediate)); n != 2 {
			t.Fatalf("remediate jobs = %d; want Tier 1 to resume after the silenced attempt", n)
		}
	})

	t.Run("long failure streak", func(t *testing.T) {
		e, r := setup(t)
		up, err := e.st.UpsertIncident(e.ctx, hubstore.Incident{HubRepoID: repoID, Fingerprint: "check:prowlarr", Source: "prowlarr", SourceKind: "probe",
			Service: "prowlarr", CheckName: "prowlarr", Severity: "sev3", Title: "prowlarr failing", LastSeenAt: watchStart.Add(-2 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.ResolveIncident(e.ctx, up.Incident.IncidentID, "test", "ok", watchStart.Add(-90*time.Minute)); err != nil {
			t.Fatal(err)
		}
		for i := range 40 { // 30m * 2^40 overflows int64 nanoseconds
			if err := e.st.UpsertIncidentAction(e.ctx, hubstore.IncidentAction{ActionID: "f" + strconv.Itoa(i), IncidentID: up.Incident.IncidentID, HubRepoID: repoID,
				Playbook: "sync", Plugin: "http", TargetRef: "prowlarr", Tier: 1, Status: "failed", StartedAt: watchStart.Add(-time.Hour - time.Duration(i)*time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}
		e.probe(r, "prowlarr", "failing", failing)
		blocked, _ := e.st.ListIncidentActions(e.ctx, hubstore.IncidentActionFilter{IncidentID: up.Incident.IncidentID, Status: "cooldown_blocked"})
		if n := len(r.jobs(watcher.JobKindRemediate)); n != 0 || len(blocked) != 1 {
			t.Fatalf("remediate jobs = %d, cooldown_blocked = %d; want the backed-off cooldown to hold", n, len(blocked))
		}
	})
}

func TestApprovedCardForMissingOrDisabledPlaybookOrWatcherFailsClosed(t *testing.T) {
	disabled := syncPlaybook()
	disabled.Enabled = false
	// "gone" (no such playbook) and "sync" (a disabled one) run under an
	// enabled watcher so the playbook guards, not the watcher guard, refuse;
	// "live" is an enabled playbook under `[watcher] enabled = false`.
	enabled := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, Remediations: map[string]hubsupervisor.WatchRemediation{"sync": disabled}}, hubsupervisor.QuietHours{})
	off := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: false, Remediations: map[string]hubsupervisor.WatchRemediation{"live": syncPlaybook()}}, hubsupervisor.QuietHours{})
	runners := []*fakeWatchRunner{attachWatchRunner(enabled.d, "run-1", repoID, inCluster, []string{"http"}), attachWatchRunner(off.d, "run-1", repoID, inCluster, []string{"http"})}
	for _, c := range []struct {
		playbook string
		e        *watchEnv
	}{{"gone", enabled}, {"sync", enabled}, {"live", off}} {
		playbook, e := c.playbook, c.e
		up, err := e.st.UpsertIncident(e.ctx, hubstore.Incident{HubRepoID: repoID, Fingerprint: "check:" + playbook, Source: playbook, SourceKind: "probe",
			CheckName: playbook, Severity: "sev2", Title: playbook + " failing", LastSeenAt: watchStart})
		if err != nil {
			t.Fatal(err)
		}
		card, err := e.st.PutApproval(e.ctx, hubstore.Approval{HubRepoID: repoID, Kind: hubsupervisor.IncidentRemediateKind,
			TargetRef: up.Incident.IncidentID + ":" + playbook + ":1", Summary: "run " + playbook, CreatedAt: watchStart})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.st.UpsertIncidentAction(e.ctx, hubstore.IncidentAction{ActionID: "a-" + playbook, IncidentID: up.Incident.IncidentID, HubRepoID: repoID,
			Playbook: playbook, Plugin: "http", TargetRef: playbook, Tier: 1, Status: "pending_approval", ApprovalID: card.ApprovalID, StartedAt: watchStart}); err != nil {
			t.Fatal(err)
		}
		e.decide(card, hubstore.ApprovalApproved, "oidc:admin")

		act, _ := e.st.GetIncidentAction(e.ctx, "a-"+playbook)
		if in := e.incident("check:" + playbook); act.Status != "failed" || in.Status != "escalated" || in.BeadID == "" {
			t.Fatalf("%s: action %s, incident %+v; want the action failed and the incident escalated to a bead", playbook, act.Status, in)
		}
	}
	for _, r := range runners {
		if n := len(r.jobs(watcher.JobKindRemediate)); n != 0 {
			t.Fatalf("remediate jobs = %d; want none for a missing or disabled playbook or watcher", n)
		}
	}
}

func TestBlastRadiusAdoptsReopenedChildAndReparentsGrandchildren(t *testing.T) {
	db := watchCheck("db")
	db.Severity = "sev1"
	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true,
		Checks: map[string]hubsupervisor.WatchCheck{"db": db, "api": watchCheck("api"), "web": watchCheck("web")},
		Topology: hubsupervisor.WatcherTopology{StormWindow: 5 * time.Minute, Services: map[string][]string{
			"web": {"api"}, "api": {"db"},
		}},
		Postmortem: hubsupervisor.WatcherPostmortem{Enabled: true, OnSeverities: []string{"sev1"}, AutoFileBead: true},
	}, hubsupervisor.QuietHours{})
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})

	// web's first episode is long gone; it reopens just before api fails.
	e.probe(r, "web", "failing", nil)
	e.clock.Advance(time.Minute)
	e.probe(r, "web", "ok", nil)
	e.clock.Advance(10 * time.Minute)
	e.probe(r, "web", "failing", nil)
	e.clock.Advance(time.Minute)
	e.probe(r, "api", "failing", nil)
	api := e.incident("check:api")
	if web := e.incident("check:web"); web.ParentIncidentID != api.IncidentID {
		t.Fatalf("reopened web parent = %q; want adopted under api %s", web.ParentIncidentID, api.IncidentID)
	}

	// db fails and adopts api (and with it web); api recovers first.
	e.clock.Advance(time.Minute)
	e.probe(r, "db", "failing", nil)
	root := e.incident("check:db")
	e.clock.Advance(time.Minute)
	e.probe(r, "api", "ok", nil)
	if web := e.incident("check:web"); web.ParentIncidentID != root.IncidentID {
		t.Fatalf("web parent after api resolved = %q; want re-parented under the open root %s", web.ParentIncidentID, root.IncidentID)
	}

	e.clock.Advance(time.Minute)
	e.probe(r, "db", "ok", nil)
	open, _ := e.tracker.Unfinished()
	if len(open) != 1 || !strings.Contains(open[0].Description, "blast radius 2 child incident(s)") {
		t.Fatalf("postmortem beads = %+v; want one counting the two children", open)
	}
	if web := e.incident("check:web"); web.ParentIncidentID != "" {
		t.Fatalf("web parent after the root resolved = %q; want unlinked", web.ParentIncidentID)
	}
}

func TestNotifierHubScrubsEveryEventFieldBeforePersistingOrDelivering(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ops := &fakeNotifier{name: "ops"}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes:  map[string]hubsupervisor.NotifierRoute{"ops": {Enabled: true, Plugin: "ops"}},
		Plugins: reg, Store: st, Now: func() time.Time { return watchStart },
	})
	const secret = "s3cr3tvalue42"
	if _, err := nh.Notify(ctx, hubsupervisor.NotifyEvent{Kind: hubsupervisor.NotifyIncidentOpened, Severity: "sev2", HubRepoID: repoID, Title: "t",
		URL: "https://admin:" + secret + "@grafana/d", RunbookRef: "runbook?token=" + secret, DedupKey: "k|password=" + secret,
		Fields: map[string]string{"api_key=" + secret: "Bearer " + secret},
	}); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ListNotifications(ctx, hubstore.NotificationFilter{})
	delivered, _ := json.Marshal(ops.got(""))
	if len(rows) != 1 || strings.Contains(rows[0].PayloadJSON+rows[0].DedupKey, secret) || strings.Contains(string(delivered), secret) {
		t.Fatalf("rows %+v, delivered %s; want the secret scrubbed everywhere", rows, delivered)
	}
}

// openGauge collects lotan.incident.open by (repo, severity, state).
func openGauge(t *testing.T, r *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			g, ok := m.Data.(metricdata.Gauge[int64])
			if m.Name != telemetry.MetricIncidentOpen || !ok {
				continue
			}
			for _, dp := range g.DataPoints {
				repo, _ := dp.Attributes.Value(telemetry.AttrIncidentRepo)
				sev, _ := dp.Attributes.Value(telemetry.AttrIncidentSeverity)
				state, _ := dp.Attributes.Value(telemetry.AttrIncidentState)
				out[repo.AsString()+"|"+sev.AsString()+"|"+state.AsString()] = dp.Value
			}
		}
	}
	return out
}

func TestOpenIncidentGaugeReturnsToZeroWhenItsLastIncidentResolves(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(ctx) })
	clock := &fakeClock{now: watchStart}
	c, err := hubsupervisor.NewWatcherCoordinator(hubsupervisor.WatcherCoordinatorOptions{
		Store: newStore(t), Now: clock.Now, Metrics: telemetry.NewIncidentRecorder(mp.Meter("test"), nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	alert := hubsupervisor.AlertObservation{HubRepoID: repoID, Source: "am", Fingerprint: "fp-1", Service: "api", Severity: "sev2", Title: "api down"}
	if _, err := c.RecordAlert(ctx, alert); err != nil {
		t.Fatal(err)
	}
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	key := repoID + "|sev2|open"
	if got := openGauge(t, reader); got[key] != 1 {
		t.Fatalf("open gauge = %v; want %s = 1", got, key)
	}
	alert.Resolved = true
	if _, err := c.RecordAlert(ctx, alert); err != nil {
		t.Fatal(err)
	}
	if err := c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := openGauge(t, reader); got[key] != 0 {
		t.Fatalf("open gauge = %v; want %s back to 0 once its last incident resolved", got, key)
	}
}

func TestWatcherOperatorSeamsReturnTheirFailures(t *testing.T) {
	ctx := context.Background()
	chk := watchCheck("api")
	c, err := hubsupervisor.NewWatcherCoordinator(hubsupervisor.WatcherCoordinatorOptions{
		Settings: hubsupervisor.WatcherSettings{Enabled: true, Checks: map[string]hubsupervisor.WatchCheck{"api": chk}},
		Store:    resolveFailingStore{newStore(t)}, Now: (&fakeClock{now: watchStart}).Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := c.RecordAlert(ctx, hubsupervisor.AlertObservation{HubRepoID: repoID, Source: "am", Fingerprint: "fp-1", Severity: "sev3", Title: "down"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResolveIncident(ctx, ch.Incident.IncidentID, "operator-1", ""); !errors.Is(err, errResolveDown) {
		t.Fatalf("ResolveIncident = %v; want the store failure", err)
	}
	if err := c.RunCheck(ctx, "api"); !errors.Is(err, hubsupervisor.ErrNoWatchRunner) {
		t.Fatalf("RunCheck without a dispatcher = %v; want ErrNoWatchRunner", err)
	}

	e := newWatchEnv(t, hubsupervisor.WatcherSettings{Enabled: true, Checks: map[string]hubsupervisor.WatchCheck{"api": chk}}, hubsupervisor.QuietHours{})
	if err := e.c.RunCheck(e.ctx, "api"); !errors.Is(err, hubsupervisor.ErrNoWatchRunner) {
		t.Fatalf("RunCheck without a runner = %v; want ErrNoWatchRunner", err)
	}
	e.tick() // Tick still treats a missing runner as "stays due"
	r := attachWatchRunner(e.d, "run-1", repoID, inCluster, []string{"http"})
	if err := e.c.RunCheck(e.ctx, "api"); err != nil {
		t.Fatalf("RunCheck = %v; want the job dispatched", err)
	}
	if err := e.c.RunCheck(e.ctx, "api"); !errors.Is(err, hubsupervisor.ErrCheckInFlight) {
		t.Fatalf("RunCheck while in flight = %v; want ErrCheckInFlight", err)
	}
	if n := len(r.jobs(watcher.JobKindProbe)); n != 1 {
		t.Fatalf("probe jobs = %d; want one", n)
	}
}

func TestNotifierHubNotifyApprovalAsyncSeverityAndDedup(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ns := hubserver.NewNotifyStore(st)
	ops := &fakeNotifier{name: "ops"}
	pager := &fakeNotifier{name: "pager"}
	reg := watcher.NewRegistry()
	for _, n := range []*fakeNotifier{ops, pager} {
		_ = reg.Register(n)
	}
	clock := &fakeClock{now: watchStart}
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: map[string]hubsupervisor.NotifierRoute{
			"ops":   {Enabled: true, Plugin: "ops", Events: []string{hubsupervisor.NotifyApprovalPending}, MinSeverity: "sev3", Repos: []string{repoID}, RepeatInterval: time.Hour},
			"pager": {Enabled: true, Plugin: "pager", Events: []string{hubsupervisor.NotifyApprovalPending}, MinSeverity: "sev1", Repos: []string{repoID}, RepeatInterval: time.Hour},
		},
		Plugins: reg, Store: st, Now: clock.Now,
	})
	ns.OnApprovalCreated(func(c context.Context, a hubstore.Approval) {
		nh.NotifyApprovalAsync(c, a, func(dctx context.Context) string {
			if repo, err := ns.GetRepo(dctx, a.HubRepoID); err == nil {
				return repo.RepoName
			}
			return ""
		})
	})

	// (a) A deploy card with no detail severity defaults to sev2: the sev3 route
	// receives it, while the sev1 route does not.
	deployCard, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-deploy-1", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-42",
		Summary: "Deploy k8s for main", CreatedAt: clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait after deploy card: %v", err)
	}
	// Re-notifying the same approval_id within repeat_interval deduplicates by approval_pending|<id>.
	nh.NotifyApprovalAsync(ctx, deployCard, nil)
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait after repeat NotifyApprovalAsync: %v", err)
	}

	wantDeployDedup := hubsupervisor.NotifyApprovalPending + "|" + deployCard.ApprovalID
	gotOps := ops.got(hubsupervisor.NotifyApprovalPending)
	if len(gotOps) != 1 || gotOps[0].ApprovalID != deployCard.ApprovalID || gotOps[0].Severity != "sev2" || gotOps[0].DedupKey != wantDeployDedup {
		t.Fatalf("ops approval_pending = %+v; want 1 sev2 event for %s with dedup %q", gotOps, deployCard.ApprovalID, wantDeployDedup)
	}
	if got := pager.got(hubsupervisor.NotifyApprovalPending); len(got) != 0 {
		t.Fatalf("pager (min_severity=sev1) received default-sev2 deploy card: %+v", got)
	}

	// (b) A card with details severity "critical" maps to sev1 and reaches the sev1 route.
	secCard, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-sec-1", HubRepoID: repoID, Kind: "security-cve-merge", TargetRef: "#99",
		Summary: "Merge critical CVE fix", DetailsJSON: `{"severity":"critical"}`, CreatedAt: clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait after critical card: %v", err)
	}

	wantSecDedup := hubsupervisor.NotifyApprovalPending + "|" + secCard.ApprovalID
	gotPager := pager.got(hubsupervisor.NotifyApprovalPending)
	if len(gotPager) != 1 || gotPager[0].ApprovalID != secCard.ApprovalID || gotPager[0].Severity != "sev1" || gotPager[0].DedupKey != wantSecDedup {
		t.Fatalf("pager approval_pending = %+v; want 1 sev1 event for %s with dedup %q", gotPager, secCard.ApprovalID, wantSecDedup)
	}
	gotOps = ops.got(hubsupervisor.NotifyApprovalPending)
	if len(gotOps) != 2 || gotOps[1].ApprovalID != secCard.ApprovalID || gotOps[1].Severity != "sev1" || gotOps[1].DedupKey != wantSecDedup {
		t.Fatalf("ops approval_pending = %+v; want 2 events ending with sev1 %s", gotOps, secCard.ApprovalID)
	}

	// (c) Stored rows: one sent row per matching route and approval_id with DedupKey "approval_pending|<id>".
	rows, err := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	type routeKey struct{ notifier, dedupKey string }
	counts := map[routeKey]int{}
	for _, r := range rows {
		if r.EventKind != hubsupervisor.NotifyApprovalPending {
			continue
		}
		if r.Status != hubstore.NotificationSent {
			t.Fatalf("row %s (%s) status = %q; want sent", r.Notifier, r.DedupKey, r.Status)
		}
		counts[routeKey{r.Notifier, r.DedupKey}]++
	}
	wantCounts := map[routeKey]int{
		{"ops", wantDeployDedup}: 1,
		{"ops", wantSecDedup}:    1,
		{"pager", wantSecDedup}:  1,
	}
	if len(counts) != len(wantCounts) {
		t.Fatalf("stored approval_pending rows = %+v; want %+v", counts, wantCounts)
	}
	for k, want := range wantCounts {
		if counts[k] != want {
			t.Fatalf("stored approval_pending count for %+v = %d; want %d", k, counts[k], want)
		}
	}
}

func TestNotifierHubNotifyApprovalAsyncDoesNotBlockPutApproval(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ns := hubserver.NewNotifyStore(st)
	started := make(chan string, 4)
	release := make(chan struct{})
	ops := &fakeNotifier{
		name: "ops",
		onNotify: func(dctx context.Context, req watcher.NotifyRequest) {
			started <- req.Event.ApprovalID
			select {
			case <-release:
			case <-dctx.Done():
			}
		},
	}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	clock := &fakeClock{now: watchStart}
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: map[string]hubsupervisor.NotifierRoute{
			"ops": {Enabled: true, Plugin: "ops", Events: []string{hubsupervisor.NotifyApprovalPending}, MinSeverity: "sev3", Repos: []string{repoID}, RepeatInterval: time.Hour},
		},
		Plugins: reg, Store: st, Now: clock.Now,
	})
	ns.OnApprovalCreated(func(c context.Context, a hubstore.Approval) {
		if a.Kind == hubsupervisor.IncidentRemediateKind {
			return
		}
		nh.NotifyApprovalAsync(c, a, func(dctx context.Context) string {
			if repo, err := ns.GetRepo(dctx, a.HubRepoID); err == nil {
				return repo.RepoName
			}
			return ""
		})
	})

	// PutApproval must return without waiting for the blocked webhook delivery.
	if _, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-async-1", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-1",
		Summary: "Deploy 1", CreatedAt: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		if id != "ap-async-1" {
			t.Fatalf("first started delivery = %q; want ap-async-1", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async delivery of ap-async-1 to start")
	}
	// A second PutApproval while the first delivery is blocked must also return immediately.
	if _, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-async-2", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-2",
		Summary: "Deploy 2", CreatedAt: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// Wait must respect context cancellation when delivery is still blocked.
	cctx, cancelWait := context.WithCancel(ctx)
	cancelWait()
	if err := nh.Wait(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Wait(canceled) = %v; want context.Canceled", err)
	}
	close(release)
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	rows, err := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	gotByKey := map[string]hubstore.NotificationLog{}
	for _, r := range rows {
		if r.EventKind == hubsupervisor.NotifyApprovalPending {
			gotByKey[r.DedupKey] = r
		}
	}
	for _, id := range []string{"ap-async-1", "ap-async-2"} {
		row, ok := gotByKey[hubsupervisor.NotifyApprovalPending+"|"+id]
		if !ok || row.Status != hubstore.NotificationSent {
			t.Fatalf("notification for %s = %+v (ok=%v); want sent", id, row, ok)
		}
	}
}

func TestNotifierHubNotifyApprovalAsyncSurvivesCallerCtxCancel(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ns := hubserver.NewNotifyStore(st)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once
	ops := &fakeNotifier{
		name: "ops",
		onNotify: func(dctx context.Context, req watcher.NotifyRequest) {
			if req.Event.ApprovalID == "ap-cancel-1" {
				firstOnce.Do(func() { close(firstStarted) })
				select {
				case <-releaseFirst:
				case <-dctx.Done():
				}
			}
		},
	}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	clock := &fakeClock{now: watchStart}
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: map[string]hubsupervisor.NotifierRoute{
			"ops": {Enabled: true, Plugin: "ops", Events: []string{hubsupervisor.NotifyApprovalPending}, MinSeverity: "sev3", Repos: []string{repoID}, RepeatInterval: time.Hour},
		},
		Plugins: reg, Store: st, Now: clock.Now,
	})
	ns.OnApprovalCreated(func(c context.Context, a hubstore.Approval) {
		if a.Kind == hubsupervisor.IncidentRemediateKind {
			return
		}
		nh.NotifyApprovalAsync(c, a, func(dctx context.Context) string {
			if repo, err := ns.GetRepo(dctx, a.HubRepoID); err == nil {
				return repo.RepoName
			}
			return ""
		})
	})

	// First card blocks the delivery worker so the second card is queued behind it.
	if _, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-cancel-1", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-1",
		Summary: "Slow deploy card", CreatedAt: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ap-cancel-1 delivery to start")
	}

	// Second card's caller context is canceled immediately after PutApproval succeeds,
	// before the worker can enqueue or deliver its notification.
	reqCtx, cancelReq := context.WithCancel(ctx)
	if _, err := ns.PutApproval(reqCtx, hubstore.Approval{
		ApprovalID: "ap-cancel-2", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-2",
		Summary: "Short-lived caller ctx card", CreatedAt: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	cancelReq()

	close(releaseFirst)
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	rows, err := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, r := range rows {
		if r.EventKind == hubsupervisor.NotifyApprovalPending && r.DedupKey == hubsupervisor.NotifyApprovalPending+"|ap-cancel-2" {
			count++
			if r.Status != hubstore.NotificationSent {
				t.Fatalf("ap-cancel-2 notification status = %q; want sent (err=%q)", r.Status, r.LastError)
			}
		}
	}
	if count != 1 {
		t.Fatalf("ap-cancel-2 approval_pending notification rows = %d; want 1", count)
	}
}

func TestNotifierHubNotifyApprovalAsyncPersistsWhileFlushHoldsLock(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	ns := hubserver.NewNotifyStore(st)
	flushStarted := make(chan struct{})
	releaseFlush := make(chan struct{})
	var flushOnce sync.Once
	ops := &fakeNotifier{
		name: "ops",
		onNotify: func(dctx context.Context, req watcher.NotifyRequest) {
			if req.Event.EventKind == hubsupervisor.NotifyIncidentOpened {
				flushOnce.Do(func() { close(flushStarted) })
				select {
				case <-releaseFlush:
				case <-dctx.Done():
				}
			}
		},
	}
	reg := watcher.NewRegistry()
	_ = reg.Register(ops)
	clock := &fakeClock{now: watchStart}
	nh := hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: map[string]hubsupervisor.NotifierRoute{
			"ops": {
				Enabled:        true,
				Plugin:         "ops",
				Events:         []string{hubsupervisor.NotifyIncidentOpened, hubsupervisor.NotifyApprovalPending},
				MinSeverity:    "sev3",
				Repos:          []string{repoID},
				RepeatInterval: time.Hour,
				Timeout:        5 * time.Second,
			},
		},
		Plugins: reg, Store: st, Now: clock.Now,
	})
	ns.OnApprovalCreated(func(c context.Context, a hubstore.Approval) {
		if a.Kind == hubsupervisor.IncidentRemediateKind {
			return
		}
		nh.NotifyApprovalAsync(c, a, func(dctx context.Context) string {
			if repo, err := ns.GetRepo(dctx, a.HubRepoID); err == nil {
				return repo.RepoName
			}
			return ""
		})
	})

	// Seed a pending incident_opened row so Flush acquires and holds n.mu while delivering it.
	if _, _, err := st.EnqueueNotification(ctx, hubstore.NotificationLog{
		HubRepoID: repoID, Notifier: "ops", EventKind: hubsupervisor.NotifyIncidentOpened,
		DedupKey: "inc-backlog-1", Severity: "sev2", Status: hubstore.NotificationPending,
		PayloadJSON: `{"kind":"incident_opened","severity":"sev2","hub_repo_id":"` + repoID + `","title":"backlog"}`,
		CreatedAt:   clock.Now(),
	}, time.Hour); err != nil {
		t.Fatal(err)
	}

	flushErr := make(chan error, 1)
	go func() { flushErr <- nh.Flush(ctx) }()
	select {
	case <-flushStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Flush to acquire delivery lock")
	}

	// PutApproval while Flush holds n.mu must persist the approval_pending row immediately.
	if _, err := ns.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ap-flush-lock", HubRepoID: repoID, Kind: "deploy", TargetRef: "bd-9",
		Summary: "Deploy behind flush lock", CreatedAt: clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	var foundPending bool
	for _, r := range rows {
		if r.EventKind == hubsupervisor.NotifyApprovalPending && r.DedupKey == hubsupervisor.NotifyApprovalPending+"|ap-flush-lock" {
			if r.Status != hubstore.NotificationPending {
				t.Fatalf("approval_pending status while Flush holds lock = %q; want pending", r.Status)
			}
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatal("approval_pending row was not persisted immediately while Flush held delivery lock")
	}

	close(releaseFlush)
	if err := <-flushErr; err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if err := nh.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	rows, err = st.ListNotifications(ctx, hubstore.NotificationFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	var sentCount int
	for _, r := range rows {
		if r.EventKind == hubsupervisor.NotifyApprovalPending && r.DedupKey == hubsupervisor.NotifyApprovalPending+"|ap-flush-lock" {
			sentCount++
			if r.Status != hubstore.NotificationSent || r.Attempts != 1 {
				t.Fatalf("approval_pending row after Flush + Wait = %+v; want status=sent attempts=1", r)
			}
		}
	}
	if sentCount != 1 {
		t.Fatalf("approval_pending rows = %d; want 1", sentCount)
	}
	if got := ops.got(hubsupervisor.NotifyApprovalPending); len(got) != 1 || got[0].ApprovalID != "ap-flush-lock" {
		t.Fatalf("delivered approval_pending events = %+v; want exactly 1 for ap-flush-lock", got)
	}
}

func TestWatcherResolveReconcilesLinkedBead(t *testing.T) {
	setup := func(t *testing.T) (*watchEnv, hubstore.Incident) {
		t.Helper()
		s := hubsupervisor.WatcherSettings{
			Enabled: true,
			Checks: map[string]hubsupervisor.WatchCheck{
				"disk-health": {Enabled: true, Repo: repoID, Service: "storage", Plugin: "http", Severity: "sev1", Remediation: "restart-disk"},
			},
			Remediations: map[string]hubsupervisor.WatchRemediation{
				"restart-disk": {Enabled: true, Plugin: "http", Action: "restart", Unattended: true},
			},
		}
		e := newWatchEnv(t, s, hubsupervisor.QuietHours{})
		runner := attachWatchRunner(e.d, "w1", repoID, nil, []string{"http"})
		t.Cleanup(runner.detach)

		// Failing probe opens incident; remediation fails -> escalates to Tier 2 and files linked bead.
		e.probe(runner, "disk-health", "failing", &hubpb.WatchJobResult{Severity: "sev1", Summary: "disk sdh unhealthy"})
		e.report(runner, e.lastJob(runner, watcher.JobKindRemediate, ""), &hubpb.WatchJobResult{Status: "error", Error: "restart failed"})

		inc := e.incident("check:disk-health")
		if inc.BeadID == "" {
			t.Fatalf("escalated incident = %+v; want linked BeadID", inc)
		}
		return e, inc
	}

	t.Run("auto-closes auto-filed non-needs-human Tier 2 bead on resolution", func(t *testing.T) {
		e, inc := setup(t)
		if _, err := e.c.ResolveIncident(e.ctx, inc.IncidentID, "watcher", "check recovered"); err != nil {
			t.Fatalf("ResolveIncident: %v", err)
		}
		rec, err := e.tracker.Show(inc.BeadID)
		if err != nil {
			t.Fatalf("Show(%s): %v", inc.BeadID, err)
		}
		if rec.Status != "closed" {
			t.Fatalf("bead %s status = %q, want closed", inc.BeadID, rec.Status)
		}
		if comments := e.tracker.comments[inc.BeadID]; len(comments) == 0 || !strings.Contains(comments[len(comments)-1], "resolved") {
			t.Fatalf("comments on %s = %q, want resolution note", inc.BeadID, comments)
		}
		if evs := e.events(inc.IncidentID, "comment"); !slices.ContainsFunc(evs, func(ev hubstore.IncidentEvent) bool { return strings.Contains(ev.Summary, "auto-closed") }) {
			t.Fatalf("comment events = %+v, want auto-closed event", evs)
		}
	})

	t.Run("needs-human Tier 2 bead stays open with resolution note and recheck wake", func(t *testing.T) {
		e, inc := setup(t)
		if err := e.tracker.AddLabel(inc.BeadID, "needs-human"); err != nil {
			t.Fatalf("AddLabel: %v", err)
		}
		if _, err := e.c.ResolveIncident(e.ctx, inc.IncidentID, "watcher", "check recovered"); err != nil {
			t.Fatalf("ResolveIncident: %v", err)
		}
		rec, err := e.tracker.Show(inc.BeadID)
		if err != nil {
			t.Fatalf("Show(%s): %v", inc.BeadID, err)
		}
		if rec.Status == "closed" {
			t.Fatalf("needs-human bead %s was auto-closed", inc.BeadID)
		}
		if comments := e.tracker.comments[inc.BeadID]; len(comments) == 0 || !strings.Contains(comments[len(comments)-1], "resolved") {
			t.Fatalf("comments on %s = %q, want resolution note", inc.BeadID, comments)
		}
		var found *hubpb.SupervisorWake
		for _, w := range e.sink.got() {
			if w.GetKind() == hubsupervisor.WakeIncidentResolvedRecheck && w.GetTarget() == inc.BeadID {
				found = w
			}
		}
		if found == nil || !strings.Contains(found.GetDetailsJson(), `"severity":"actionable"`) {
			t.Fatalf("wakes = %+v, want actionable %s wake for %s", e.sink.got(), hubsupervisor.WakeIncidentResolvedRecheck, inc.BeadID)
		}
	})

	t.Run("human-filed bead without incident-fp marker stays open with resolution note", func(t *testing.T) {
		e, inc := setup(t)
		human, err := e.tracker.Create(doltbeads.CreateBeadRequest{
			Title:  "Track disk sdh replacement with vendor (ops)",
			Labels: []string{"incident", "source:watcher"},
		})
		if err != nil {
			t.Fatalf("Create human bead: %v", err)
		}
		inc.BeadID = human.ID
		if err := e.st.UpdateIncident(e.ctx, inc); err != nil {
			t.Fatalf("UpdateIncident: %v", err)
		}
		if _, err := e.c.ResolveIncident(e.ctx, inc.IncidentID, "watcher", "check recovered"); err != nil {
			t.Fatalf("ResolveIncident: %v", err)
		}
		rec, err := e.tracker.Show(human.ID)
		if err != nil {
			t.Fatalf("Show(%s): %v", human.ID, err)
		}
		if rec.Status == "closed" {
			t.Fatalf("human-filed bead %s was auto-closed", human.ID)
		}
		if comments := e.tracker.comments[human.ID]; len(comments) == 0 || !strings.Contains(comments[len(comments)-1], "resolved") {
			t.Fatalf("comments on %s = %q, want resolution note", human.ID, comments)
		}
	})
}
