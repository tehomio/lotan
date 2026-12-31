package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const defectSecret1, defectSecret2 = "first-secret-0123456789abcdef0123", "second-secret-0123456789abcdef012"

func TestDefectWebhookRegistryReadsRotatedSymlinkedSecretsAndScopesSupervisors(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "secret")
	point := func(content string) {
		target := filepath.Join(dir, "data-"+content[:5])
		if err := os.WriteFile(target, []byte(content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(link)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	point(defectSecret1)
	reg := &hubsupervisor.DefectWebhookRegistry{Repos: st, Webhooks: map[string]hubsupervisor.DefectWebhookConfig{
		"sentry": {Enabled: true, Mapper: defects.SourceSentry, SecretFile: link, TargetRepo: repoID},
		"off":    {Enabled: false, Mapper: defects.SourceSentry, SecretFile: link, TargetRepo: repoID},
	}}
	auth := func(source, token string) bool {
		t.Helper()
		ok, err := reg.Authenticate(ctx, source, token)
		if err != nil {
			t.Fatalf("Authenticate(%s): %v", source, err)
		}
		return ok
	}
	if !auth("sentry", defectSecret1) || auth("sentry", defectSecret2) || auth("sentry", "") || auth("off", defectSecret1) || auth("nope", defectSecret1) {
		t.Fatal("the symlinked secret must authenticate its own enabled source only")
	}
	// A rotated mount takes effect on the next call, with no restart.
	point(defectSecret2)
	if auth("sentry", defectSecret1) || !auth("sentry", defectSecret2) {
		t.Fatal("after the symlink rotated, only the new secret may authenticate")
	}
	if kind, ok := reg.Mapper("sentry"); !ok || kind != defects.SourceSentry {
		t.Fatalf("Mapper(sentry) = %v %v", kind, ok)
	}

	inScope := func(name string) bool { return name == repoID }
	if ok, err := reg.AllowsSupervisor(ctx, "sentry", inScope); err != nil || !ok {
		t.Fatalf("in-scope supervisor = %v, %v; want allowed", ok, err)
	}
	if ok, _ := reg.AllowsSupervisor(ctx, "sentry", func(string) bool { return false }); ok {
		t.Fatal("an out-of-scope supervisor must be refused")
	}
	if ok, _ := reg.AllowsSupervisor(ctx, "off", inScope); ok {
		t.Fatal("a disabled source must refuse every supervisor")
	}
}

// alertBeadHost is a Host hosting DefectsFlow over a real hub store and a
// fake Dolt tracker, with one Grafana alert webhook for repoID and an
// AlertsFlow that must stay untouched.
type alertBeadHost struct {
	host    *hubsupervisor.Host
	st      hubstore.Store
	tracker *fakeDoltTracker
	now     time.Time
	sink    *fakeSink
	relay   *fakeEscalations
}

func newAlertBeadHost(t *testing.T, existing ...beads.Record) *alertBeadHost {
	t.Helper()
	return newAlertBeadHostWith(t, nil, existing...)
}

// newAlertBeadHostWith is newAlertBeadHost with the incident engine incidents
// builds over the host's store hosted too (none when nil).
func newAlertBeadHostWith(t *testing.T, incidents func(hubstore.Store, func() time.Time) *hubsupervisor.WatcherCoordinator, existing ...beads.Record) *alertBeadHost {
	t.Helper()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1", existing...)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	policy := config.DefaultSupervisorDefects()
	policy.DrainMode = config.AlertDrainBeadOnly
	adapter := &hubsupervisor.HubDefectsAdapter{
		Repos:    st,
		Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
		Policy:   policy,
		Webhooks: &hubsupervisor.DefectWebhookRegistry{Repos: st, Webhooks: map[string]hubsupervisor.DefectWebhookConfig{
			"sentry": {Enabled: true, Mapper: defects.SourceSentry, SecretEnv: "UNUSED", TargetRepo: repoID},
		}},
	}
	cfg := config.DefaultSupervisor()
	cfg.Alerts.Enabled, cfg.Defects.Enabled = true, true
	cfg.Defects.DrainMode = config.AlertDrainBeadOnly
	sink, relay := &fakeSink{}, newFakeEscalations("sup-1")
	var coord *hubsupervisor.WatcherCoordinator
	if incidents != nil {
		coord = incidents(st, func() time.Time { return now })
	}
	h := newHost(t, hubsupervisor.Options{
		Incidents: coord,
		Config:    cfg,
		Flows: []supervisorflows.Flow{
			&supervisorflows.AlertsFlow{StateStore: &hubsupervisor.HubAlertsStateStore{Store: st}},
			&supervisorflows.DefectsFlow{Store: st, Beads: adapter, Targets: adapter.Targets},
		},
		Webhooks: &hubsupervisor.WebhookRegistry{Repos: st, Webhooks: map[string]hubsupervisor.WebhookConfig{
			"grafana": {Source: config.AlertSource{Enabled: true, Provider: "custom", TargetRepo: repoID}, SecretEnv: "UNUSED"},
		}},
		Defects: adapter,
		Sink:    sink,
		Stale:   &hubsupervisor.StaleReconciler{Escalations: relay},
		Now:     func() time.Time { return now },
	})
	return &alertBeadHost{host: h, st: st, tracker: tracker, now: now, sink: sink, relay: relay}
}

func (a *alertBeadHost) fire(t *testing.T, id string) supervisorflows.AlertsIngestResult {
	t.Helper()
	res, err := a.host.IngestAlertWebhook(context.Background(), "grafana", []supervisorflows.AlertsFeedMessage{{
		ID: id, ChannelName: "grafana", Timestamp: a.now.Format(time.RFC3339), State: "firing", Severity: "critical",
		Title: "VaultPermissionDeniedBurst: too many denials",
		Body:  "labels: alertname=VaultPermissionDeniedBurst, service=vault, severity=critical",
	}})
	if err != nil {
		t.Fatalf("IngestAlertWebhook: %v", err)
	}
	return res
}

// TestDefectManagedCriticalAlertStillRaisesASev1 pins that with the defects
// flow hosted, a critical webhook alert, which the defects flow files and
// drains, still wakes the supervisor with a sev1 about the alert, and its
// resolve closes that card; a warning that is no fault raises none.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this sev1 alert behavior unchanged; new behavior pinned elsewhere)
func TestDefectManagedCriticalAlertStillRaisesASev1(t *testing.T) {
	ctx := context.Background()
	a := newAlertBeadHost(t)
	a.fire(t, "wh:1:0")
	var sev1 []*hubpb.SupervisorWake
	for _, w := range a.sink.got() {
		if sev, _, _ := wakeClass(t, w); sev == supervisorflows.Sev1 && w.GetFlow() == supervisorflows.AlertsFlowName {
			sev1 = append(sev1, w)
		}
	}
	if len(sev1) != 1 {
		t.Fatalf("wakes = %v, want one sev1 alerts wake for the critical alert", a.sink.got())
	}
	var e supervisorflows.WakeException
	if err := json.Unmarshal([]byte(sev1[0].GetDetailsJson()), &e); err != nil {
		t.Fatal(err)
	}
	cause := supervisorflows.Cause(e.Flow, e.Kind, e.Repo, e.Target, e.Facts)
	a.relay.sups["sup-1"] = []*hubpb.SupervisorEscalation{{Id: "e-alert", Flow: supervisorflows.AlertsFlowName, Kind: e.Kind, Repo: repoID, Cause: cause, Severity: "sev1"}}

	before := len(a.sink.got())
	if _, err := a.host.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
		ID: "wh:3:0", ChannelName: "grafana", Timestamp: a.now.Format(time.RFC3339), State: "firing", Severity: "warning",
		Title: "API p99 latency high",
	}}); err != nil {
		t.Fatal(err)
	}
	for _, w := range a.sink.got()[before:] {
		if sev, _, _ := wakeClass(t, w); sev == supervisorflows.Sev1 {
			t.Fatalf("a plain warning raised sev1 wake %v", w)
		}
	}

	if _, err := a.host.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
		ID: "wh:4:0", ChannelName: "grafana", Timestamp: a.now.Format(time.RFC3339), State: "resolved", Severity: "critical",
		Title: "VaultPermissionDeniedBurst: too many denials",
		Body:  "labels: alertname=VaultPermissionDeniedBurst, service=vault, severity=critical",
	}}); err != nil {
		t.Fatal(err)
	}
	if got := a.relay.state("sup-1"); len(got) != 0 {
		t.Fatalf("escalations after the resolve = %v, want the alert's card closed", got)
	}
}

func TestAlertWebhookGoesToDefectsFlowAndFilesOneBeadPerFingerprint(t *testing.T) {
	a := newAlertBeadHost(t)
	res := a.fire(t, "wh:1:0")
	if res.Received != 1 || res.Processed != 1 {
		t.Fatalf("ingest result = %+v, want one processed message", res)
	}
	a.fire(t, "wh:2:0") // an Alertmanager repeat of the same alert

	// AlertsFlow never saw the batch: no state, so no brand-new-alert wake.
	if states, err := a.st.ListFlowStates(context.Background(), supervisorflows.AlertsFlowName); err != nil || len(states) != 0 {
		t.Fatalf("alerts flow state = %v, %v; want none for a defect-managed repo", states, err)
	}
	open, _ := a.tracker.Unfinished()
	if len(open) != 1 || !slices.Contains(open[0].Labels, defects.LabelReproRequired) {
		t.Fatalf("beads = %+v, want exactly one repro-required defect bead for the repeated alert", open)
	}
	list, err := a.st.ListDefects(context.Background(), hubstore.DefectFilter{HubRepoID: repoID})
	if err != nil || len(list) != 1 || list[0].BeadID != open[0].ID || list[0].Service != "vault" || list[0].OccurrenceCount != 2 {
		t.Fatalf("defects = %+v, %v; want one vault defect seen twice, filed on %s", list, err, open[0].ID)
	}
}

func TestAlertWebhookAdoptsTheExistingAlertBeadInsteadOfFilingADuplicate(t *testing.T) {
	existing := beads.Record{
		ID: "r1-alert", Title: "VaultPermissionDeniedBurst: too many denials", Status: beads.StatusOpen,
		Labels: []string{"source:grafana"},
	}
	a := newAlertBeadHost(t, existing)
	a.fire(t, "wh:1:0")
	a.fire(t, "wh:2:0")

	open, _ := a.tracker.Unfinished()
	if len(open) != 1 {
		t.Fatalf("beads = %+v, want only the existing alert bead (zero duplicates)", open)
	}
	list, err := a.st.ListDefects(context.Background(), hubstore.DefectFilter{HubRepoID: repoID})
	if err != nil || len(list) != 1 || list[0].BeadID != "r1-alert" {
		t.Fatalf("defects = %+v, %v; want the defect tied to r1-alert", list, err)
	}
	if rec, _ := a.tracker.Show("r1-alert"); !slices.Contains(rec.Labels, defects.FingerprintLabel(list[0].Fingerprint)) {
		t.Fatalf("labels of r1-alert = %v, want the defect-fp label that makes the adoption durable", rec.Labels)
	}
}

func TestDeployRunnerRollsBackAFailedSmokeCheckAndHandsTheRegressionToDefects(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
			t.Fatal(err)
		}
		return p
	}
	rolled := filepath.Join(dir, "rolled")
	exec := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {
		Command:         []string{script("deploy.sh", "echo shipped")},
		VerifyCommand:   []string{script("verify.sh", `[ "$LOTAN_DEPLOY_SHA" = "good-old" ]`)},
		RollbackCommand: []string{script("rollback.sh", `echo "$LOTAN_ROLLBACK_TARGET_SHA" > `+rolled)},
		RequireApproval: true,
	}}}
	// The deploy ships the commit the card was published at; the last healthy
	// soak is the commit to fall back to.
	if err := st.UpsertDeploySoak(ctx, hubstore.DeploySoak{
		SoakID: "soak-old", HubRepoID: repoID, Adapter: "k8s", DeploySHA: "good-old", Status: "healthy",
		StartedAt: time.Now().Add(-time.Hour), SoakEndsAt: time.Now().Add(-time.Hour), ErrorThreshold: 1,
	}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultSupervisor()
	cfg.Deploy.Enabled, cfg.Deploy.RequireApproval = true, true
	approvals := &hubsupervisor.Approvals{Store: st}
	tracker := &fakeBeads{}
	sink := &fakeSink{}
	var regressions []hubstore.DeploySoak
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.DeployFlow{
			Source: &supervisorflows.FakeDeploySource{
				List:   []supervisorflows.DeployBead{{ClientID: repoID, Repo: repoID, Bead: "d1", Title: "Deploy API", Unblocked: true}},
				Commit: "bad-new",
			},
			Approvals: approvals,
		}},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     sink,
		Deploy: &hubsupervisor.DeployRunner{
			Executor: exec, Approvals: approvals, Trains: st, Audit: st,
			Adapter:    func(string, string) string { return "k8s" },
			Beads:      func(string) (hubsupervisor.DeployBeads, error) { return tracker, nil },
			PostDeploy: &hubserver.PostDeploy{Exec: exec, Store: st},
			OnRegression: func(_ context.Context, _ string, soak hubstore.DeploySoak, _ string) {
				regressions = append(regressions, soak)
			},
		},
		Tick: time.Hour,
	})
	if err := h.RunFlow(ctx, supervisorflows.DeployFlowName); err != nil {
		t.Fatal(err)
	}
	cards, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Kind: "deploy", Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("pending cards = %v, %v; want 1", cards, err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: cards[0].ApprovalID, Status: hubstore.ApprovalApproved, DecidedBy: "alice", Now: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h.ApprovalDecided(ctx, cards[0])

	if got, err := os.ReadFile(rolled); err != nil || strings.TrimSpace(string(got)) != "good-old" {
		t.Fatalf("rollback target = %q, %v; want good-old", got, err)
	}
	if closed := tracker.closedList(); len(closed) != 0 {
		t.Fatalf("closed beads = %v, want the rolled-back deploy bead left open", closed)
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil || !rt.DeployHold || !rt.ReleaseHold {
		t.Fatalf("release train = %+v, %v; want deploy_hold and release_hold", rt, err)
	}
	if len(regressions) != 1 || regressions[0].Status != string(defects.SoakRolledBack) || regressions[0].DeploySHA != "bad-new" {
		t.Fatalf("regressions handed to defects = %+v, want one rolled_back soak at bad-new", regressions)
	}
	var failed bool
	for _, w := range sink.got() {
		failed = failed || (w.GetKind() == hubsupervisor.WakeDeployFailed && strings.Contains(w.GetSummary(), "rolled back"))
	}
	if !failed {
		t.Fatalf("wakes = %v, want a deploy-failed wake naming the rollback", sink.got())
	}
}

func TestDefectsRollbackReportsARollbackWhosePostVerifyErroredAsFailed(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	dir := t.TempDir()
	rollback := filepath.Join(dir, "rollback.sh")
	if err := os.WriteFile(rollback, []byte("#!/bin/sh\ntrue\n"), 0o700); err != nil { //nolint:gosec // test adapter must be executable
		t.Fatal(err)
	}
	// The rollback command runs, then the post-rollback verify cannot start (a
	// missing executable), so it errors before it produces a Result:
	// RolledBack with no Verify and FailedRollback set.
	exec := &hubdeploy.Executor{Adapters: map[string]hubdeploy.DeployAdapterConfig{"k8s": {
		Command:         []string{rollback},
		VerifyCommand:   []string{filepath.Join(dir, "missing-verify")},
		RollbackCommand: []string{rollback},
	}}}
	a := &hubsupervisor.HubDefectsAdapter{PostDeploy: &hubserver.PostDeploy{Exec: exec, Store: st}}
	soak := hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: repoID, Adapter: "k8s", DeploySHA: "bad-new", PreviousSHA: "good-old",
		Status: "soaking", StartedAt: time.Now(), SoakEndsAt: time.Now(), ErrorThreshold: 1,
	}
	out, err := a.Rollbacker().RollbackSoak(ctx, supervisorflows.DefectsTarget{RepoID: repoID}, soak, "breach")
	if err != nil {
		t.Fatal(err)
	}
	if verdict := defects.FailedRollbackBreaker(out); !verdict.Failed || !verdict.HaltRepo {
		t.Fatalf("outcome %+v gives verdict %+v, want a failed rollback that halts the repo", out, verdict)
	}
}

// TestDeployRegressionReportedTwiceForOneSoakRecordsBothEvents: a failed
// auto-rollback and the operator's rollback of the same soak (even within one
// instant) each get their own event, collapsed onto one defect, instead of
// tripping the event_id uniqueness.
func TestDeployRegressionReportedTwiceForOneSoakRecordsBothEvents(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	policy := config.DefaultSupervisorDefects()
	policy.DrainMode = config.AlertDrainBeadOnly
	adapter := &hubsupervisor.HubDefectsAdapter{
		Repos:    st,
		Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return newFakeDoltTracker("r1"), nil },
		Policy:   policy,
	}
	cfg := config.DefaultSupervisor()
	cfg.Defects.Enabled, cfg.Defects.DrainMode = true, config.AlertDrainBeadOnly
	now := time.Now().UTC()
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Config:  cfg,
		Flows:   []supervisorflows.Flow{&supervisorflows.DefectsFlow{Store: st, Beads: adapter, Origins: adapter, Targets: adapter.Targets}},
		Defects: adapter,
		Sink:    sink,
		Now:     func() time.Time { return now },
	})
	soak := hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: repoID, Adapter: "k8s", DeploySHA: shaA, PreviousSHA: "good-old",
		Status: string(defects.SoakRollbackFailed), StartedAt: now, SoakEndsAt: now, ErrorThreshold: 1,
	}
	if err := st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}
	if err := h.DeployRegression(ctx, repoID, soak, "auto-rollback failed"); err != nil {
		t.Fatal(err)
	}
	// A rollback that left no verified runtime puts production at risk: sev1.
	rollbackFailed := 0
	for _, w := range sink.got() {
		if w.GetKind() != defects.WakeRollbackFailed {
			continue
		}
		rollbackFailed++
		if sev, _, impact := wakeClass(t, w); sev != supervisorflows.Sev1 || impact == "" {
			t.Fatalf("rollback-failed wake classifies %s %q, want a sev1 with an impact", sev, impact)
		}
	}
	if rollbackFailed != 1 {
		t.Fatalf("wakes = %v, want one %s", sink.got(), defects.WakeRollbackFailed)
	}
	soak.Status = string(defects.SoakRolledBack)
	if err := h.DeployRegression(ctx, repoID, soak, "auto-rollback failed"); err != nil {
		t.Fatalf("operator rollback of the same soak: %v", err)
	}
	list, err := st.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: repoID})
	if err != nil || len(list) != 1 {
		t.Fatalf("defects = %+v, %v; want both reports collapsed onto one defect", list, err)
	}
	evs, err := st.ListDefectEvents(ctx, list[0].DefectID, 10)
	if err != nil || len(evs) != 2 || evs[0].EventID == evs[1].EventID {
		t.Fatalf("defect events = %+v, %v; want two events with distinct ids", evs, err)
	}
}

// TestDeployRegressionBeadIsAttributedToTheDeployedEpicOrFallsBack: a deploy
// regression handed to the hosted defects flow files its forward-fix bead in
// the Dolt tracker linked caused-by to the epic its deploy bead (or the
// approval attestation naming its commit) belongs to, with
// metadata.defect_origin; a deploy that maps to no epic falls back to
// origin_commit plus legacy-unattributed.
func TestDeployRegressionBeadIsAttributedToTheDeployedEpicOrFallsBack(t *testing.T) {
	attestation, _ := json.Marshal(map[string]any{supervisorflows.DeployAttestationMetadataKey: map[string]any{
		"schema": supervisorflows.DeployAttestationSchema, "verdict": "approved", "scope": map[string]any{"commit": shaB},
	}})
	for _, c := range []struct {
		name, bead, sha string
		wantEpic        string
	}{
		{name: "the soak's deploy bead", bead: "r1-deploy", sha: shaA, wantEpic: "r1-epic"},
		{name: "a deploy attestation naming the commit", sha: shaB, wantEpic: "r1-epic"},
		{name: "no epic falls back to the commit", sha: "cccccccccccccccccccccccccccccccccccccccc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st := newStore(t)
			tracker := newFakeDoltTracker("r1",
				beads.Record{ID: "r1-epic", Title: "Checkout revamp", IssueType: "epic"},
				beads.Record{ID: "r1-deploy", Title: "Deploy checkout", IssueType: "task", Parent: "r1-epic", Labels: []string{"deploy"}},
				beads.Record{ID: "r1-deploy2", Title: "Deploy checkout again", IssueType: "task", Parent: "r1-epic", Labels: []string{"deploy"},
					Status: beads.StatusClosed, Metadata: attestation},
			)
			policy := config.DefaultSupervisorDefects()
			policy.DrainMode = config.AlertDrainBeadOnly
			adapter := &hubsupervisor.HubDefectsAdapter{
				Repos:    st,
				Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
				Policy:   policy,
			}
			cfg := config.DefaultSupervisor()
			cfg.Defects.Enabled, cfg.Defects.DrainMode = true, config.AlertDrainBeadOnly
			h := newHost(t, hubsupervisor.Options{
				Config:  cfg,
				Flows:   []supervisorflows.Flow{&supervisorflows.DefectsFlow{Store: st, Beads: adapter, Origins: adapter, Targets: adapter.Targets}},
				Defects: adapter,
				Sink:    &fakeSink{},
			})
			now := time.Now().UTC()
			done := now
			soak := hubstore.DeploySoak{
				SoakID: "soak-1", HubRepoID: repoID, Adapter: "k8s", DeployBeadID: c.bead, DeploySHA: c.sha, PreviousSHA: "good-old",
				Status: string(defects.SoakRolledBack), StartedAt: now, SoakEndsAt: now, CompletedAt: &done, ErrorThreshold: 1,
			}
			if err := st.UpsertDeploySoak(ctx, soak); err != nil {
				t.Fatal(err)
			}
			if err := h.DeployRegression(ctx, repoID, soak, "post-deploy verify_command failed"); err != nil {
				t.Fatal(err)
			}
			list, err := st.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: repoID})
			if err != nil || len(list) != 1 || list[0].BeadID == "" {
				t.Fatalf("defects = %+v, %v; want one deploy regression with a forward-fix bead", list, err)
			}
			bead, err := tracker.Show(list[0].BeadID)
			if err != nil {
				t.Fatal(err)
			}
			var causedBy []string
			for _, d := range bead.Dependencies {
				if d.Type == beads.CausedByDependency {
					causedBy = append(causedBy, d.DependsOnID)
				}
			}
			var meta struct {
				Origin defects.Origin `json:"defect_origin"`
			}
			if err := json.Unmarshal(bead.Metadata, &meta); err != nil {
				t.Fatalf("bead metadata %s: %v", bead.Metadata, err)
			}
			legacy := slices.Contains(bead.Labels, defects.LabelLegacyUnattributed)
			if c.wantEpic != "" {
				if !slices.Equal(causedBy, []string{c.wantEpic}) || legacy || meta.Origin.OriginEpic != c.wantEpic ||
					meta.Origin.OriginCommit != c.sha || meta.Origin.OriginConfidence != defects.ConfidenceCorrelated {
					t.Fatalf("bead caused-by %v, labels %v, origin %+v; want caused-by %s correlated at %s", causedBy, bead.Labels, meta.Origin, c.wantEpic, c.sha)
				}
				return
			}
			if len(causedBy) != 0 || !legacy || meta.Origin.OriginEpic != "" ||
				meta.Origin.OriginCommit != c.sha || meta.Origin.OriginConfidence != defects.ConfidenceLegacy {
				t.Fatalf("bead caused-by %v, labels %v, origin %+v; want the legacy-unattributed fallback on %s", causedBy, bead.Labels, meta.Origin, c.sha)
			}
		})
	}
}
