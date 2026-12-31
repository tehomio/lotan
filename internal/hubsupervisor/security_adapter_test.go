package hubsupervisor_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

func TestSecurityWebhookRegistrySymlinkRotationAndRepoScope(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "secret-v1")
	v2 := filepath.Join(dir, "secret-v2")
	link := filepath.Join(dir, "secret")
	if err := os.WriteFile(v1, []byte("token-v1-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("token-v2-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}

	reg := &hubsupervisor.SecurityWebhookRegistry{
		Webhooks: map[string]hubsupervisor.SecurityWebhookConfig{
			"gitleaks": {
				Enabled:    true,
				Format:     security.SourceGitleaks,
				SecretFile: link,
				Repos:      []string{"tehomio/lotan"},
			},
			"disabled": {
				Enabled:    false,
				SecretFile: link,
			},
		},
	}

	ctx := context.Background()
	if ok, err := reg.Authenticate(ctx, "gitleaks", "token-v1-secret"); err != nil || !ok {
		t.Fatalf("Authenticate v1 = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "gitleaks", "wrong"); err != nil || ok {
		t.Fatalf("Authenticate wrong = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "disabled", "token-v1-secret"); err != nil || ok {
		t.Fatalf("Authenticate disabled = (%v, %v), want (false, nil)", ok, err)
	}

	// Atomically swap symlink target -> new secret takes effect live.
	tmpLink := filepath.Join(dir, "secret.next")
	if err := os.Symlink(v2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, link); err != nil {
		t.Fatal(err)
	}
	if ok, err := reg.Authenticate(ctx, "gitleaks", "token-v1-secret"); err != nil || ok {
		t.Fatalf("Authenticate old v1 after rotation = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := reg.Authenticate(ctx, "gitleaks", "token-v2-secret"); err != nil || !ok {
		t.Fatalf("Authenticate v2 after rotation = (%v, %v), want (true, nil)", ok, err)
	}

	if !reg.AllowsRepo(ctx, "gitleaks", hubstore.Repo{HubRepoID: "r1", RepoName: "tehomio/lotan"}) {
		t.Fatal("AllowsRepo should match RepoName")
	}
	if reg.AllowsRepo(ctx, "gitleaks", hubstore.Repo{HubRepoID: "r2", RepoName: "tehomio/other"}) {
		t.Fatal("AllowsRepo should reject unlisted repo")
	}
}

func TestSecurityWebhookRegistryAllowsSupervisor(t *testing.T) {
	ctx := context.Background()
	reg := &hubsupervisor.SecurityWebhookRegistry{
		Webhooks: map[string]hubsupervisor.SecurityWebhookConfig{
			"gitleaks": {
				Enabled: true,
				Format:  security.SourceGitleaks,
				Repos:   []string{"tehomio/lotan"},
			},
			"multi": {
				Enabled: true,
				Format:  security.SourceGitleaks,
				Repos:   []string{"tehomio/lotan", "tehomio/other"},
			},
			"unrestricted": {
				Enabled: true,
				Format:  security.SourceGeneric,
			},
		},
	}

	cases := []struct {
		name       string
		source     string
		allowsRepo func(string) bool
		want       bool
	}{
		{
			name:       "allowed matching repo",
			source:     "gitleaks",
			allowsRepo: func(r string) bool { return r == "tehomio/lotan" },
			want:       true,
		},
		{
			name:       "refused wrong repo",
			source:     "gitleaks",
			allowsRepo: func(r string) bool { return r == "tehomio/other" },
			want:       false,
		},
		{
			name:       "refused partial multi-repo allowlist",
			source:     "multi",
			allowsRepo: func(r string) bool { return r == "tehomio/lotan" },
			want:       false,
		},
		{
			name:       "wildcard supervisor allowed",
			source:     "gitleaks",
			allowsRepo: func(r string) bool { return r == "" },
			want:       true,
		},
		{
			name:       "empty allowlist allows repo-scoped supervisor",
			source:     "unrestricted",
			allowsRepo: func(r string) bool { return r == "tehomio/other" },
			want:       true,
		},
		{
			name:       "nil predicate refused",
			source:     "gitleaks",
			allowsRepo: nil,
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := reg.AllowsSupervisor(ctx, tc.source, tc.allowsRepo)
			if err != nil || ok != tc.want {
				t.Fatalf("AllowsSupervisor(%q) = (%v, %v), want (%v, nil)", tc.source, ok, err, tc.want)
			}
		})
	}
}

func TestHubSecurityAdapterApprovalsDoNotTouchRenovateCards(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	// Seed a RenovateFlow card alongside two security-cve-merge cards.
	if _, err := st.PutApproval(ctx, hubstore.Approval{
		ApprovalID: "ren-1", HubRepoID: repoID, Kind: supervisorflows.RenovateMergeApprovalKind,
		TargetRef: "#10", Summary: "Renovate PR #10", DetailsJSON: "{}", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var changed []string
	adapter := &hubsupervisor.HubSecurityAdapter{
		Store: st,
		Now:   func() time.Time { return now },
		OnApprovalsChange: func(id string) {
			changed = append(changed, id)
		},
	}

	if err := adapter.EnsureCard(ctx, supervisorflows.SecurityApprovalCard{
		ID: "sec-cve-keep", Kind: security.SecurityCVEMergeApprovalKind, Repo: repoID,
		TargetRef: "#11", Summary: "Keep", Details: "{}",
	}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.EnsureCard(ctx, supervisorflows.SecurityApprovalCard{
		ID: "sec-cve-stale", Kind: security.SecurityCVEMergeApprovalKind, Repo: repoID,
		TargetRef: "#12", Summary: "Stale", Details: "{}",
	}); err != nil {
		t.Fatal(err)
	}

	if err := adapter.WithdrawStale(ctx, repoID, security.SecurityCVEMergeApprovalKind, map[string]bool{"sec-cve-keep": true}); err != nil {
		t.Fatal(err)
	}

	ren, err := st.GetApproval(ctx, "ren-1")
	if err != nil || ren.Status != hubstore.ApprovalPending {
		t.Fatalf("renovate card touched: %+v, %v", ren, err)
	}
	keep, err := st.GetApproval(ctx, "sec-cve-keep")
	if err != nil || keep.Status != hubstore.ApprovalPending {
		t.Fatalf("kept security card = %+v, %v; want pending", keep, err)
	}
	stale, err := st.GetApproval(ctx, "sec-cve-stale")
	if err != nil || stale.Status != hubstore.ApprovalWithdrawn {
		t.Fatalf("stale security card = %+v, %v; want withdrawn", stale, err)
	}
	if len(changed) == 0 {
		t.Fatal("expected OnApprovalsChange notifications")
	}
}

func TestHostIngestSecurityFindingsPersistsAndTriagesImmediately(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	secCfg := config.DefaultSupervisorSecurity()
	secCfg.Enabled = true
	secCfg.PollGitHub = false

	adapter := &hubsupervisor.HubSecurityAdapter{
		Store:  st,
		Config: secCfg,
		Now:    func() time.Time { return now },
	}
	sf := &supervisorflows.SecurityFlow{
		Store:     st,
		Approvals: adapter,
		Targets:   adapter.Targets,
	}
	supCfg := config.DefaultSupervisor()
	supCfg.Security = secCfg
	sink := &fakeSink{}
	host := newHost(t, hubsupervisor.Options{
		Config: supCfg,
		Flows:  []supervisorflows.Flow{sf},
		Sink:   sink,
		Now:    func() time.Time { return now },
	})

	// Enforces MaxFindingsPerBatch.
	tooMany := make([]security.Finding, security.MaxFindingsPerBatch+1)
	if _, err := host.IngestSecurityFindings(ctx, repoID, "gitleaks", tooMany); !errors.Is(err, security.ErrTooManyFindings) {
		t.Fatalf("IngestSecurityFindings(>500) err = %v, want ErrTooManyFindings", err)
	}

	res, err := host.IngestSecurityFindings(ctx, repoID, "gitleaks", []security.Finding{
		{
			Kind:       security.KindSecretLeak,
			Source:     "gitleaks",
			Severity:   security.SeverityCritical,
			Title:      "Leaked GitHub token",
			SecretType: "github-pat",
			FilePath:   "secrets.env",
			LineNumber: 5,
		},
	})
	if err != nil {
		t.Fatalf("IngestSecurityFindings: %v", err)
	}
	if res.Stored != 1 || len(res.FindingIDs) != 1 {
		t.Fatalf("result = %+v, want Stored=1", res)
	}

	// SecurityFlow ran immediately and emitted urgent security-secret-leak wake.
	wakes := sink.got()
	foundWake := false
	for _, w := range wakes {
		if w.GetFlow() == supervisorflows.SecurityFlowName && w.GetKind() == supervisorflows.SecurityWakeSecretLeak {
			foundWake = true
		}
	}
	if !foundWake {
		t.Fatalf("expected security-secret-leak wake after ingest, got %+v", wakes)
	}

	// Verify Rotate adapter maps hubrotate outcomes cleanly.
	var secNotified bool
	adapter.OnSecurityChange = func(string) { secNotified = true }
	adapter.Rotator = fakeRotateExec{err: hubrotate.ErrRotationCooldown}
	out, err := adapter.Rotate(ctx, supervisorflows.SecurityRotationRequest{
		Rule:      supervisorflows.SecurityRotationRule{Name: "r1", Backend: security.RotationBackendAdapter},
		HubRepoID: repoID,
		Trigger:   security.RotationTriggerScheduled,
	})
	if err != nil || out.Status != security.RotationCooldownBlocked {
		t.Fatalf("Rotate cooldown = (%+v, %v), want cooldown_blocked", out, err)
	}
	if !secNotified {
		t.Fatal("expected OnSecurityChange callback after Rotate")
	}

	// A rotation that changed the credential but failed says so, which is
	// what makes its security-rotation-failed wake a sev1.
	adapter.Rotator = fakeRotateExec{res: hubrotate.Result{Status: hubrotate.StatusFailed, Rotated: true}, err: errors.New("propagation exited 1")}
	out, err = adapter.Rotate(ctx, supervisorflows.SecurityRotationRequest{
		Rule: supervisorflows.SecurityRotationRule{Name: "r1", Backend: security.RotationBackendVaultKVv2}, HubRepoID: repoID,
		Trigger: security.RotationTriggerScheduled,
	})
	if err != nil || out.Status != security.RotationFailed || !out.Rotated || out.VerifyPassed != nil {
		t.Fatalf("Rotate failure after the change = (%+v, %v), want failed, rotated and unverified", out, err)
	}
}

func TestHostIngestBlocksPollSourceRelabelingAcrossPoll(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	secCfg := config.DefaultSupervisorSecurity()
	secCfg.Enabled = true
	secCfg.PollGitHub = true

	// Fake forge reports zero Dependabot and zero Secret Scanning alerts.
	forge := &supervisorforge.FakeClient{}
	adapter := &hubsupervisor.HubSecurityAdapter{
		Store:  st,
		Forge:  forge,
		Config: secCfg,
		Now:    func() time.Time { return now },
	}
	sf := &supervisorflows.SecurityFlow{
		Store:     st,
		Approvals: adapter,
		Targets:   adapter.Targets,
	}
	supCfg := config.DefaultSupervisor()
	supCfg.Security = secCfg
	host := newHost(t, hubsupervisor.Options{
		Config: supCfg,
		Flows:  []supervisorflows.Flow{sf},
		Forge:  forge,
		Sink:   &fakeSink{},
		Now:    func() time.Time { return now },
	})

	// Seed an open gitleaks finding via initial ingest.
	origTitle := "Secret detected: github-pat"
	res, err := host.IngestSecurityFindings(ctx, repoID, security.SourceGitleaks, []security.Finding{
		{
			Kind:       security.KindSecretLeak,
			Source:     security.SourceGitleaks,
			Severity:   security.SeverityCritical,
			Title:      origTitle,
			SecretType: "github-pat",
			FilePath:   "secrets.env",
			LineNumber: 5,
		},
	})
	if err != nil || res.Stored != 1 {
		t.Fatalf("initial ingest = (%+v, %v), want Stored=1", res, err)
	}

	// Attempt to relabel the open gitleaks finding to github-secret-scanning and
	// downgrade its severity/title. IngestSecurityFindings immediately runs
	// SecurityFlow -> poll() -> MarkMissingSourceFindingsFixed with GitHub
	// reporting nothing.
	if _, err := host.IngestSecurityFindings(ctx, repoID, security.SourceGeneric, []security.Finding{
		{
			Kind:       security.KindSecretLeak,
			Source:     security.SourceSecretScanning,
			Severity:   security.SeverityLow,
			Title:      "Downgraded title",
			SecretType: "github-pat",
			FilePath:   "secrets.env",
			LineNumber: 5,
		},
	}); err != nil {
		t.Fatalf("relabel ingest: %v", err)
	}

	rows, err := st.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListSecurityFindings: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("findings count = %d, want 1", len(rows))
	}
	if rows[0].Source != security.SourceGitleaks {
		t.Fatalf("finding source = %q, want %q", rows[0].Source, security.SourceGitleaks)
	}
	if rows[0].Status != string(security.StatusOpen) {
		t.Fatalf("finding status = %q, want open (must not be marked fixed by empty GitHub poll)", rows[0].Status)
	}
	if rows[0].Severity != string(security.SeverityCritical) {
		t.Fatalf("finding severity = %q, want critical", rows[0].Severity)
	}
	if rows[0].Title != origTitle {
		t.Fatalf("finding title = %q, want %q", rows[0].Title, origTitle)
	}
}

// leakListFailStore fails the listing of security findings while err is set.
type leakListFailStore struct {
	supervisorflows.SecurityStore
	err error
}

func (s *leakListFailStore) ListSecurityFindings(ctx context.Context, f hubstore.SecurityFindingFilter) ([]hubstore.SecurityFinding, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.SecurityStore.ListSecurityFindings(ctx, f)
}

// TestSecurityRunKeepsTheLeakCardOfARepoItCouldNotCheck pins that a run that
// succeeds because of another repository's wake does not close the open
// security-secret-leak escalation of a repository whose tick failed or whose
// security is disabled; a run that checked it and found no active leak does.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Zero-echo secret-leak containment
func TestSecurityRunKeepsTheLeakCardOfARepoItCouldNotCheck(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	const otherRepo = "r2"
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: otherRepo, RepoName: otherRepo}); err != nil {
		t.Fatal(err)
	}
	if _, err := hubserver.UpsertIngestedSecurityFinding(ctx, st, otherRepo, security.Finding{
		Repo: otherRepo, Kind: security.KindSecretLeak, Source: security.SourceGitleaks, Severity: security.SeverityCritical,
		Title: "Leaked GitHub token", SecretType: "github-pat", FilePath: "secrets.env", LineNumber: 5,
	}, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	failing := &leakListFailStore{SecurityStore: st}
	cfg := config.DefaultSupervisor()
	cfg.Security.Enabled, cfg.Security.PollGitHub = true, false
	checked := cfg.Security
	flow := &supervisorflows.SecurityFlow{Targets: func(context.Context) ([]supervisorflows.SecurityTarget, error) {
		return []supervisorflows.SecurityTarget{
			{RepoRoot: repoID, Security: checked, Store: failing},
			{RepoRoot: otherRepo, Security: cfg.Security, Store: st},
		}, nil
	}}
	relay := newFakeEscalations("sup-1", &hubpb.SupervisorEscalation{
		Id: "e-leak", Flow: supervisorflows.SecurityFlowName, Kind: supervisorflows.SecurityWakeSecretLeak, Repo: repoID,
		Target: "fp-1", DedupKey: "security|" + repoID + "|security-secret-leak|fp-1", Severity: string(supervisorflows.Sev1),
	})
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows:  []supervisorflows.Flow{flow},
		Sink:   &fakeSink{},
		Stale:  &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay},
	})
	run := func() int {
		t.Helper()
		if err := h.RunFlow(ctx, supervisorflows.SecurityFlowName); err != nil {
			t.Fatal(err)
		}
		return len(relay.state("sup-1"))
	}

	failing.err = errors.New("store down")
	if n := run(); n != 1 {
		t.Fatal("a run whose tick of the repository failed closed its leak card")
	}
	failing.err = nil
	checked.Enabled = false
	if n := run(); n != 1 {
		t.Fatal("a run with security disabled for the repository closed its leak card")
	}
	checked.Enabled = true
	if n := run(); n != 0 {
		t.Fatal("a run that found no active leak left the card open")
	}
}

func TestHubSecurityAdapterWiresReleaseTrainAndCardStatus(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: repoID}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: repoID, Mode: hubstore.ModePatchOnly, ReleaseHold: true, HoldReason: "freeze", UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	adapter := &hubsupervisor.HubSecurityAdapter{Store: st}
	targets, err := adapter.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].TrainMode != hubstore.ModePatchOnly || !targets[0].ReleaseHold {
		t.Fatalf("Targets = %+v, want TrainMode=%q ReleaseHold=true", targets, hubstore.ModePatchOnly)
	}

	if got, err := adapter.CardStatus(ctx, "missing-card"); err != nil || got != "" {
		t.Fatalf("CardStatus(missing) = %q, %v; want empty, nil", got, err)
	}
	card := supervisorflows.SecurityApprovalCard{
		ID: "sec-cve-card-1", Kind: security.SecurityCVEMergeApprovalKind,
		Repo: repoID, TargetRef: "#10", Summary: "Merge fix PR #10", Details: `{"pr":10}`,
	}
	if err := adapter.EnsureCard(ctx, card); err != nil {
		t.Fatal(err)
	}
	if err := st.ResolveApproval(ctx, hubstore.ApprovalDecision{
		ApprovalID: card.ID, Status: hubstore.ApprovalRejected, DecidedBy: "admin", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := adapter.CardStatus(ctx, card.ID); err != nil || got != hubstore.ApprovalRejected {
		t.Fatalf("CardStatus(rejected) = %q, %v; want %q, nil", got, err, hubstore.ApprovalRejected)
	}
}
