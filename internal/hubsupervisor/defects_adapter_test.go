package hubsupervisor_test

import (
	"context"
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
}

func newAlertBeadHost(t *testing.T, existing ...beads.Record) *alertBeadHost {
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
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{
			&supervisorflows.AlertsFlow{StateStore: &hubsupervisor.HubAlertsStateStore{Store: st}},
			&supervisorflows.DefectsFlow{Store: st, Beads: adapter, Targets: adapter.Targets},
		},
		Webhooks: &hubsupervisor.WebhookRegistry{Repos: st, Webhooks: map[string]hubsupervisor.WebhookConfig{
			"grafana": {Source: config.AlertSource{Enabled: true, Provider: "custom", TargetRepo: repoID}, SecretEnv: "UNUSED"},
		}},
		Defects: adapter,
		Sink:    &fakeSink{},
		Now:     func() time.Time { return now },
	})
	return &alertBeadHost{host: h, st: st, tracker: tracker, now: now}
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
