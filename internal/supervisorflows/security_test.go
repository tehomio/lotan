package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const secRepo = "/repo"

// secWorld is one repository under SecurityFlow: a real SQLite security
// store, a fake forge and the in-memory side-effect fakes.
type secWorld struct {
	t         *testing.T
	flow      *SecurityFlow
	store     hubstore.SecurityStore
	forge     *supervisorforge.FakeClient
	beads     *FakeSecurityBeads
	approvals *FakeSecurityApprovals
	relay     *fakeRelay
	cfg       config.Supervisor
	rules     []SecurityRotationRule
	// owner is the target's release-owner state.
	owner       renovateOwnerState
	trainMode   string
	releaseHold bool
	now         time.Time
}

func newSecWorld(t *testing.T) *secWorld {
	t.Helper()
	st, err := hubstore.OpenSecuritySQLite(context.Background(), t.TempDir()+"/security.sqlite")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	w := &secWorld{
		t: t, store: st, forge: supervisorforge.NewFakeClient(), beads: &FakeSecurityBeads{},
		approvals: &FakeSecurityApprovals{}, relay: &fakeRelay{}, now: testNow,
	}
	w.cfg.Security = config.DefaultSupervisorSecurity()
	w.cfg.Security.Enabled = true
	w.flow = &SecurityFlow{Beads: w.beads, Approvals: w.approvals, ClientID: "loop-1"}
	w.flow.Targets = func(context.Context) ([]SecurityTarget, error) {
		return []SecurityTarget{{
			RepoRoot: secRepo, HubRepoID: "acme/app", Security: w.cfg.Security, Guardrails: config.DefaultGuardrails(),
			Forge: w.forge, Store: w.store, Rules: w.rules,
			ReleaseOwnerHeld: w.owner.held, ReleaseOwnerPRs: w.owner.prs, ReleaseOwnerHoldAll: w.owner.holdAll,
			TrainMode: w.trainMode, ReleaseHold: w.releaseHold,
		}}, nil
	}
	return w
}

func (w *secWorld) tick() []WakeException {
	w.t.Helper()
	wakes, err := w.flow.Tick(context.Background(), Env{Config: w.cfg, Now: w.now, Relay: w.relay})
	if err != nil {
		w.t.Fatalf("Tick: %v", err)
	}
	return wakes
}

func (w *secWorld) findings(kind security.Kind) []hubstore.SecurityFinding {
	w.t.Helper()
	rows, err := w.store.ListSecurityFindings(context.Background(), hubstore.SecurityFindingFilter{HubRepoID: "acme/app", Kind: string(kind)})
	if err != nil {
		w.t.Fatal(err)
	}
	return rows
}

func cveAlert(n int, sev, pkg, fixed, manifest string) supervisorforge.DependabotAlert {
	return supervisorforge.DependabotAlert{
		Number: n, State: "open", AdvisoryID: fmt.Sprintf("CVE-2026-%04d", 1000+n), Severity: sev,
		PackageName: pkg, Ecosystem: "go", FixedVersion: fixed, ManifestPath: manifest,
		Title: "vulnerability in " + pkg,
	}
}

// renovateFix is a clean, green Renovate PR bumping pkg to version.
func renovateFix(n int, sha, pkg, version string) supervisorforge.PRSummary {
	return supervisorforge.PRSummary{
		Number: n, HeadRef: "renovate/" + pkg, HeadSHA: sha, Author: "renovate[bot]",
		Title:     "chore(deps): update dependency " + pkg + " to " + version,
		Body:      "| " + pkg + " | `1.2.0` -> `" + version + "` |",
		Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
	}
}

func TestSecurityFlowSkipsUnavailableAlertsSilently(t *testing.T) {
	w := newSecWorld(t)
	w.forge.SecurityAlertsErr = fmt.Errorf("gh: HTTP 403: %w", supervisorforge.ErrSecurityAlertsUnavailable)
	if wakes := w.tick(); len(wakes) != 0 {
		t.Fatalf("wakes = %v, want none for a repo without GHAS", wakeKinds(wakes))
	}
	if n := len(w.findings(security.KindCVE)) + len(w.findings(security.KindSecretLeak)); n != 0 || len(w.beads.FiledSpecs()) != 0 {
		t.Fatalf("findings %d, beads %d; want none", n, len(w.beads.FiledSpecs()))
	}
}

func TestSecurityFlowStoresMediumCVEWithoutBeadOrWake(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "moderate", "left-pad", "1.3.0", "go.mod")}
	if wakes := w.tick(); len(wakes) != 0 {
		t.Fatalf("wakes = %v, want none below the floor", wakeKinds(wakes))
	}
	rows := w.findings(security.KindCVE)
	if len(rows) != 1 || rows[0].Severity != "medium" || rows[0].Status != "open" || rows[0].Source != SecuritySourceDependabot {
		t.Fatalf("findings = %+v", rows)
	}
	if len(w.beads.FiledSpecs()) != 0 || len(w.forge.Merges) != 0 {
		t.Fatal("a medium CVE filed a bead or merged a PR")
	}

	// The alert resolves upstream: the finding is reconciled to fixed.
	w.forge.DependabotAlerts = nil
	w.tick()
	if rows := w.findings(security.KindCVE); rows[0].Status != "fixed" || rows[0].ResolvedAt == nil {
		t.Fatalf("resolved alert = %+v, want fixed", rows[0])
	}
}

func TestSecurityFlowFastTracksGreenFixPRWithoutBead(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "high", "left-pad", "1.3.0", "go.mod")}
	w.forge.PRs = []supervisorforge.PRSummary{renovateFix(7, "abc1234", "left-pad", "1.3.0")}
	if wakes := w.tick(); len(wakes) != 0 {
		t.Fatalf("wakes = %v, want none for a fast-track", wakeKinds(wakes))
	}
	if len(w.forge.Merges) != 1 || w.forge.Merges[0] != (supervisorforge.FakeMerge{Number: 7, HeadSHA: "abc1234", Method: supervisorforge.MergeSquash}) {
		t.Fatalf("merges = %+v, want PR #7 pinned to its head", w.forge.Merges)
	}
	if rows := w.findings(security.KindCVE); rows[0].Status != "pr_linked" || rows[0].PRNumber != 7 {
		t.Fatalf("finding = %+v, want pr_linked to #7", rows[0])
	}
	// The next poll still sees the alert open: one tick of grace, no bead.
	w.tick()
	if got := w.beads.FiledSpecs(); len(got) != 0 {
		t.Fatalf("filed %+v after a fast-track, want no duplicate bead", got)
	}
}

func TestSecurityFlowDoesNotFastTrackWhileAnAdminOwnsTheRelease(t *testing.T) {
	for name, owner := range map[string]renovateOwnerState{
		"owner lists the PR":      {held: true, prs: []int{7}},
		"owner record unreadable": {holdAll: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newSecWorld(t)
			w.owner = owner
			w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "high", "left-pad", "1.3.0", "go.mod")}
			w.forge.PRs = []supervisorforge.PRSummary{renovateFix(7, "abc1234", "left-pad", "1.3.0")}
			w.tick()
			if len(w.forge.Merges) != 0 {
				t.Fatalf("merges = %+v, want none while the release is owned", w.forge.Merges)
			}
			// Ownership returns to the supervisor: the next tick fast-tracks.
			w.owner = renovateOwnerState{}
			w.tick()
			if len(w.forge.Merges) != 1 || w.forge.Merges[0].Number != 7 {
				t.Fatalf("merges = %+v, want PR #7 once the owner returns", w.forge.Merges)
			}
		})
	}
}

func TestSecurityFlowMergesSharedFixPROnceForSeveralCVEs(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{
		cveAlert(1, "high", "left-pad", "1.3.0", "go.mod"),
		cveAlert(2, "critical", "left-pad", "1.3.0", "go.mod"),
	}
	w.forge.PRs = []supervisorforge.PRSummary{renovateFix(7, "abc1234", "left-pad", "1.3.0")}
	w.tick()
	if len(w.forge.Merges) != 1 {
		t.Fatalf("merges = %+v, want PR #7 merged once", w.forge.Merges)
	}
	for _, r := range w.findings(security.KindCVE) {
		if r.Status != "pr_linked" || r.PRNumber != 7 {
			t.Fatalf("finding = %+v, want pr_linked to #7", r)
		}
	}
	w.tick()
	if got := w.beads.FiledSpecs(); len(got) != 0 {
		t.Fatalf("filed %+v, want no bead for CVEs sharing a merged fix PR", got)
	}
}

func TestSecurityFlowWebhookOnlyTargetWithoutForgeFilesBead(t *testing.T) {
	w := newSecWorld(t)
	w.cfg.Security.PollGitHub = false
	w.flow.Targets = func(context.Context) ([]SecurityTarget, error) {
		return []SecurityTarget{{RepoRoot: secRepo, HubRepoID: "acme/app", Security: w.cfg.Security, Store: w.store}}, nil
	}
	f, err := finalizeFinding(dependabotFinding("acme/app", cveAlert(1, "high", "left-pad", "1.3.0", "go.mod")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.UpsertSecurityFinding(context.Background(), storeFinding("acme/app", f, w.now)); err != nil {
		t.Fatal(err)
	}
	w.tick()
	w.tick()
	filed := w.beads.FiledSpecs()
	if len(filed) != 1 || filed[0].Priority != 1 || !slices.Contains(filed[0].Labels, SecurityCVELabel) {
		t.Fatalf("filed = %+v, want one deduped P1 security-cve bead", filed)
	}
}

func TestSecurityFlowGatedFixPRGetsCardAndStaleCardIsWithdrawn(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "critical", "left-pad", "2.0.0", "go.mod")}
	pr := renovateFix(9, "1111111", "left-pad", "2.0.0") // 1.2.0 -> 2.0.0 is a major bump
	w.forge.PRs = []supervisorforge.PRSummary{pr}
	wakes := w.tick()
	if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeCVEApproval}) || wakes[0].Severity != WakeApproval {
		t.Fatalf("wakes = %v, want one security-cve-approval", wakeKinds(wakes))
	}
	first := security.SecurityCVEMergeCardID(secRepo, 9, "1111111")
	card, ok := w.approvals.Pending()[first]
	if !ok || card.Kind != security.SecurityCVEMergeApprovalKind {
		t.Fatalf("pending cards = %+v, want %s", w.approvals.Pending(), first)
	}
	d, err := security.ParseSecurityCVEMergeApprovalDetails(card.Details)
	if err != nil || d.HeadSHA != "1111111" || d.Gate != security.GateMajor {
		t.Fatalf("details = %+v, %v", d, err)
	}
	if len(w.forge.Merges) != 0 || len(w.beads.FiledSpecs()) != 0 {
		t.Fatal("a gated PR was merged or a bead filed")
	}

	// Renovate pushes a new head: the old card is withdrawn, a new one pinned.
	w.forge.PRs[0].HeadSHA = "2222222"
	w.tick()
	if !w.approvals.Withdrawn(first) {
		t.Error("the stale card was not withdrawn")
	}
	if _, ok := w.approvals.Pending()[security.SecurityCVEMergeCardID(secRepo, 9, "2222222")]; !ok {
		t.Errorf("pending = %+v, want a card for the new head", w.approvals.Pending())
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#High/Critical CVE correlation with Renovate PRs
// A guardrail label on the fix PR, in either half of a dimension:value label
// too, asks a person instead of fast-tracking the merge.
func TestSecurityFlowDoesNotFastTrackAGuardrailLabelledFixPR(t *testing.T) {
	for _, tc := range []struct {
		label string
		gated bool
	}{{"needs-human", true}, {"needs-human:review", true}, {"review:needs-human", true}, {"needs-spec", true}, {"dependencies", false}} {
		t.Run(tc.label, func(t *testing.T) {
			w := newSecWorld(t)
			w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "high", "left-pad", "1.3.0", "go.mod")}
			pr := renovateFix(7, "abc1234", "left-pad", "1.3.0")
			pr.Labels = []string{tc.label}
			w.forge.PRs = []supervisorforge.PRSummary{pr}
			w.tick()
			_, card := w.approvals.Pending()[security.SecurityCVEMergeCardID(secRepo, 7, "abc1234")]
			if merged := len(w.forge.Merges) > 0; merged == tc.gated || card != tc.gated {
				t.Fatalf("merged = %v, approval card = %v; want gated = %v", merged, card, tc.gated)
			}
		})
	}
}

func TestSecurityFlowFilesDedupedCappedCVEBeads(t *testing.T) {
	w := newSecWorld(t)
	w.cfg.Security.MaxOpenBeads = 2
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{
		cveAlert(1, "high", "a", "1.0.1", "go.mod"),
		cveAlert(2, "high", "b", "1.0.1", "go.mod"),
		cveAlert(3, "critical", "c", "1.0.1", "go.mod"),
	}
	if wakes := w.tick(); len(wakes) != 0 {
		t.Fatalf("wakes = %v, want none for auto-drained beads", wakeKinds(wakes))
	}
	filed := w.beads.FiledSpecs()
	if len(filed) != 2 {
		t.Fatalf("filed %d beads, want 2 (max_open_beads)", len(filed))
	}
	for _, b := range filed {
		if b.Priority != 1 || !slices.Contains(b.Labels, SecurityCVELabel) || slices.Contains(b.Labels, "needs-human") {
			t.Errorf("bead = %+v, want an auto-drained P1 security-cve bead", b)
		}
	}
	if !slices.Equal(w.relay.drained, []string{"sec-1", "sec-2"}) {
		t.Errorf("drained = %v, want both beads admitted", w.relay.drained)
	}
	w.tick()
	if n := len(w.beads.FiledSpecs()); n != 2 {
		t.Fatalf("filed %d beads after a repeat tick, want no duplicates", n)
	}
	if !strings.Contains(filed[0].Title, "CVE-2026-1003") {
		t.Errorf("first bead = %q, want the critical CVE filed first", filed[0].Title)
	}
	w.beads.Close("sec-1")
	w.tick()
	got := w.beads.FiledSpecs()
	if len(got) != 3 || got[2].Title == got[0].Title || got[2].Title == got[1].Title {
		t.Fatalf("filed = %+v, want the capped CVE filed once a slot frees, and no re-file of the closed one", got)
	}
}

func TestSecurityFlowNeverUnattendedCVEBeadNeedsHumanAndIsNotDrained(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "high", "a", "1.0.1", "secrets/go.mod")}
	wakes := w.tick()
	filed := w.beads.FiledSpecs()
	if len(filed) != 1 || !slices.Contains(filed[0].Labels, "needs-human") {
		t.Fatalf("filed = %+v, want a needs-human bead", filed)
	}
	if len(w.relay.drained) != 0 {
		t.Fatalf("drained = %v, want nothing", w.relay.drained)
	}
	if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeCVENeedsHuman}) {
		t.Fatalf("wakes = %v", wakeKinds(wakes))
	}
}

func TestSecurityFlowContainsSecretLeakWithZeroEcho(t *testing.T) {
	const raw = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	w := newSecWorld(t)
	w.forge.SecretScanningAlerts = []supervisorforge.SecretScanningAlert{{
		Number: 4, State: "open", SecretType: "github_personal_access_token",
		SecretTypeDisplayName: "GitHub token " + raw,
		Locations:             []supervisorforge.SecretLocation{{Type: "commit", Path: "config/app.env", StartLine: 3, CommitSHA: "deadbeef"}},
	}}
	wakes := w.tick()
	if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeSecretLeak}) || wakes[0].Severity != WakeEscalate {
		t.Fatalf("wakes = %v, want one urgent security-secret-leak", wakeKinds(wakes))
	}
	filed := w.beads.FiledSpecs()
	if len(filed) != 1 || filed[0].Priority != 0 || !slices.Contains(filed[0].Labels, SecuritySecretLeakLabel) ||
		!slices.Contains(filed[0].Labels, "needs-human") {
		t.Fatalf("filed = %+v, want one P0 needs-human security-secret-leak bead", filed)
	}
	if len(w.relay.drained) != 0 {
		t.Fatalf("drained = %v; a secret leak is never auto-drained", w.relay.drained)
	}
	for _, step := range []string{"Rotate or revoke", "git filter-repo", "issuer's access logs"} {
		if !strings.Contains(filed[0].Description, step) {
			t.Fatalf("leak bead lacks human step %q:\n%s", step, filed[0].Description)
		}
	}
	rows := w.findings(security.KindSecretLeak)
	if len(rows) != 1 || rows[0].Status != "triaged" || rows[0].BeadID != "sec-1" {
		t.Fatalf("finding = %+v", rows)
	}
	everything := fmt.Sprintf("%+v %+v %+v", rows, filed, wakes)
	if strings.Contains(everything, raw) {
		t.Fatal("the raw secret was echoed into the store, a bead or a wake")
	}
	// The leak stays open: the urgent wake is re-emitted, the bead is not.
	if wakes := w.tick(); len(wakes) != 1 || len(w.beads.FiledSpecs()) != 1 {
		t.Fatalf("repeat tick: wakes %v, beads %d", wakeKinds(wakes), len(w.beads.FiledSpecs()))
	}
	// Closing the bead while the leak is still active does not re-file it.
	w.beads.Close("sec-1")
	if wakes := w.tick(); len(wakes) != 1 || len(w.beads.FiledSpecs()) != 1 {
		t.Fatalf("after close: wakes %v, beads %d", wakeKinds(wakes), len(w.beads.FiledSpecs()))
	}
}

func TestSecurityFlowLeakTriggersMatchedRotation(t *testing.T) {
	leak := []supervisorforge.SecretScanningAlert{{
		Number: 5, State: "open", SecretType: "vault_token",
		Locations: []supervisorforge.SecretLocation{{Path: "deploy/vault.env", StartLine: 1}},
	}}
	t.Run("auto_rotate contains the leak", func(t *testing.T) {
		w := newSecWorld(t)
		rot := &FakeSecurityRotator{Outcome: SecurityRotationOutcome{Status: security.RotationSucceeded}}
		w.flow.Rotator = rot
		w.rules = []SecurityRotationRule{{Name: "kv-app", Backend: "vault_kv_v2", AutoRotate: true, SecretTypes: []string{"vault_token"}}}
		w.forge.SecretScanningAlerts = leak
		if wakes := w.tick(); len(wakes) != 0 {
			t.Fatalf("wakes = %v, want none once contained", wakeKinds(wakes))
		}
		if reqs := rot.Requests(); len(reqs) != 1 || reqs[0].Rule.Name != "kv-app" || reqs[0].Trigger != security.RotationTriggerSecretLeak {
			t.Fatalf("rotations = %+v", reqs)
		}
		if rows := w.findings(security.KindSecretLeak); rows[0].Status != "contained" || rows[0].RotationID == "" {
			t.Fatalf("finding = %+v, want contained with its rotation linked", rows[0])
		}
		w.tick()
		if n := len(rot.Requests()); n != 1 {
			t.Fatalf("rotated %d times, want once per leak", n)
		}
	})
	t.Run("approval-gated rule raises a security-rotate card", func(t *testing.T) {
		w := newSecWorld(t)
		w.flow.Rotator = &FakeSecurityRotator{}
		w.rules = []SecurityRotationRule{{Name: "eso", Backend: "adapter", Paths: []string{"deploy/*"}}}
		w.forge.SecretScanningAlerts = leak
		wakes := w.tick()
		if !slices.Contains(wakeKinds(wakes), SecurityWakeRotateApproval) || !slices.Contains(wakeKinds(wakes), SecurityWakeSecretLeak) {
			t.Fatalf("wakes = %v", wakeKinds(wakes))
		}
		var card SecurityApprovalCard
		for _, c := range w.approvals.Pending() {
			card = c
		}
		d, err := ParseSecurityRotateApprovalDetails(card.Details)
		if card.Kind != SecurityRotateApprovalKind || err != nil || d.Rule != "eso" || d.HubRepoID != "acme/app" {
			t.Fatalf("card = %+v, details %+v, %v", card, d, err)
		}
		rs, _ := w.store.ListSecurityRotations(context.Background(), hubstore.SecurityRotationFilter{HubRepoID: "acme/app"})
		if len(rs) != 1 || rs[0].Status != security.RotationPendingApproval || rs[0].ApprovalID != card.ID {
			t.Fatalf("rotations = %+v", rs)
		}
	})
}

func TestSecurityFlowScheduledRotationHonoursIntervalAndCooldown(t *testing.T) {
	w := newSecWorld(t)
	w.cfg.Security.PollGitHub = false
	rot := &FakeSecurityRotator{Outcome: SecurityRotationOutcome{Status: security.RotationSucceeded}}
	w.flow.Rotator = rot
	w.rules = []SecurityRotationRule{{Name: "approle", Backend: "vault_approle", AutoRotate: true, RotateInterval: 24 * time.Hour, Cooldown: 2 * time.Hour}}
	w.tick()
	w.now = w.now.Add(time.Hour)
	w.tick()
	if n := len(rot.Requests()); n != 1 {
		t.Fatalf("rotations = %d, want 1 inside the interval", n)
	}
	w.now = w.now.Add(24 * time.Hour)
	rot.Outcome = SecurityRotationOutcome{Status: security.RotationFailed, Error: "verify exited 1"}
	wakes := w.tick()
	if n := len(rot.Requests()); n != 2 {
		t.Fatalf("rotations = %d, want a second run once the interval elapsed", n)
	}
	if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeRotationFailed}) {
		t.Fatalf("wakes = %v, want security-rotation-failed", wakeKinds(wakes))
	}
	// The failed run still arms the cooldown breaker.
	w.now = w.now.Add(time.Hour)
	w.tick()
	if n := len(rot.Requests()); n != 2 {
		t.Fatalf("rotations = %d, want the cooldown to block a retry", n)
	}
}

// TestSecurityWakesClassifyBySeverity runs the flow into each of its wake kinds
// and classifies the wake: a leaked secret, and a rotation that leaves an
// exposed or unusable credential, reach the person; everything else is the
// supervisor's digest.
func TestSecurityWakesClassifyBySeverity(t *testing.T) {
	leak := []supervisorforge.SecretScanningAlert{{
		Number: 5, State: "open", SecretType: "vault_token",
		Locations: []supervisorforge.SecretLocation{{Path: "deploy/vault.env", StartLine: 1}},
	}}
	rule := SecurityRotationRule{Name: "kv-app", Backend: "vault_kv_v2", AutoRotate: true, SecretTypes: []string{"vault_token"}}
	scheduled := SecurityRotationRule{Name: "kv-app", Backend: "vault_kv_v2", AutoRotate: true, RotateInterval: 24 * time.Hour}
	no, yes := false, true
	failed := func(rotated bool, verify *bool) *FakeSecurityRotator {
		return &FakeSecurityRotator{Outcome: SecurityRotationOutcome{Status: security.RotationFailed, Rotated: rotated, VerifyPassed: verify}}
	}
	for _, tc := range []struct {
		name  string
		setup func(w *secWorld)
		kind  string
		want  Severity
		risk  []string
	}{
		{"secret leak", func(w *secWorld) { w.forge.SecretScanningAlerts = leak },
			SecurityWakeSecretLeak, Sev1, []string{AtRiskSecurity}},
		{"secret leak without a bead filer", func(w *secWorld) { w.forge.SecretScanningAlerts, w.flow.Beads = leak, nil },
			SecurityWakeSecretLeak, Sev1, []string{AtRiskSecurity}},
		{"leak rotation failed", func(w *secWorld) {
			w.forge.SecretScanningAlerts, w.flow.Rotator, w.rules = leak, failed(false, nil), []SecurityRotationRule{rule}
		}, SecurityWakeRotationFailed, Sev1, []string{AtRiskSecurity}},
		{"leak rotation unverified", func(w *secWorld) {
			w.forge.SecretScanningAlerts, w.flow.Rotator, w.rules = leak, failed(true, &no), []SecurityRotationRule{rule}
		}, SecurityWakeRotationFailed, Sev1, []string{AtRiskProduction, AtRiskSecurity}},
		{"scheduled rotation changed nothing", func(w *secWorld) {
			w.flow.Rotator, w.rules = failed(false, nil), []SecurityRotationRule{scheduled}
		}, SecurityWakeRotationFailed, Sev2, nil},
		{"scheduled rotation failed verification", func(w *secWorld) {
			w.flow.Rotator, w.rules = failed(true, &no), []SecurityRotationRule{scheduled}
		}, SecurityWakeRotationFailed, Sev1, []string{AtRiskProduction}},
		{"scheduled rotation was not propagated", func(w *secWorld) {
			w.flow.Rotator, w.rules = failed(true, nil), []SecurityRotationRule{scheduled}
		}, SecurityWakeRotationFailed, Sev1, []string{AtRiskProduction}},
		{"scheduled rotation verified, cleanup failed", func(w *secWorld) {
			w.flow.Rotator, w.rules = failed(true, &yes), []SecurityRotationRule{scheduled}
		}, SecurityWakeRotationFailed, Sev2, nil},
		{"rotation approval", func(w *secWorld) {
			w.flow.Rotator, w.rules = &FakeSecurityRotator{}, []SecurityRotationRule{{Name: "eso", Backend: "adapter", RotateInterval: 24 * time.Hour}}
		}, SecurityWakeRotateApproval, Sev2, nil},
		{"CVE merge approval", func(w *secWorld) {
			w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "critical", "left-pad", "2.0.0", "go.mod")}
			w.forge.PRs = []supervisorforge.PRSummary{renovateFix(9, "1111111", "left-pad", "2.0.0")}
		}, SecurityWakeCVEApproval, Sev2, nil},
		{"CVE needs a human", func(w *secWorld) {
			w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "critical", "a", "1.0.1", "secrets/go.mod")}
		}, SecurityWakeCVENeedsHuman, Sev2, nil},
		{"CVE without a bead filer", func(w *secWorld) {
			w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "critical", "a", "1.0.1", "go.mod")}
			w.flow.Beads = nil
		}, SecurityWakeCVEUnfiled, Sev2, nil},
		{"audit due", func(w *secWorld) {
			w.cfg.Security.AuditEnabled = true
			w.flow.Mirror = &FakeSecurityMirror{Head: "c0ffee", Files: map[string]string{
				".agents/lifecycle.toml": "[security_trigger]\nprefixes = [\"internal/auth/\"]\n", "internal/auth/token.go": "",
			}}
		}, SecurityWakeAuditDue, Sev2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSecWorld(t)
			tc.setup(w)
			wakes := w.tick()
			i := slices.IndexFunc(wakes, func(e WakeException) bool { return e.Kind == tc.kind })
			if i < 0 {
				t.Fatalf("wakes = %v, want %s", wakeKinds(wakes), tc.kind)
			}
			e := wakes[i]
			sev, risk, impact := Classify(e.Flow, e.Kind, e.Severity, e.Facts)
			if sev != tc.want || !slices.Equal(risk, tc.risk) || (impact != "") != (tc.want == Sev1) {
				t.Fatalf("Classify = %s %v %q, want %s %v and an impact only for a sev1", sev, risk, impact, tc.want, tc.risk)
			}
		})
	}
}

func TestSecurityFlowPeriodicAudit(t *testing.T) {
	t.Run("empty trigger records a skipped audit", func(t *testing.T) {
		w := newSecWorld(t)
		w.cfg.Security.PollGitHub, w.cfg.Security.AuditEnabled = false, true
		w.flow.Mirror = &FakeSecurityMirror{Head: "c0ffee", Files: map[string]string{".agents/lifecycle.toml": "[security_trigger]\n"}}
		if wakes := w.tick(); len(wakes) != 0 || len(w.beads.FiledSpecs()) != 0 {
			t.Fatalf("wakes %v, beads %d; want none", wakeKinds(wakes), len(w.beads.FiledSpecs()))
		}
		a, err := w.store.LastSecurityAudit(context.Background(), "acme/app")
		if err != nil || a.Status != "skipped" {
			t.Fatalf("audit = %+v, %v; want skipped", a, err)
		}
	})
	t.Run("matched paths file one P2 audit bead per interval", func(t *testing.T) {
		w := newSecWorld(t)
		w.cfg.Security.PollGitHub, w.cfg.Security.AuditEnabled = false, true
		w.flow.Mirror = &FakeSecurityMirror{Head: "c0ffee", Files: map[string]string{
			".agents/lifecycle.toml": "[security_trigger]\nprefixes = [\"internal/auth/\"]\n",
			"internal/auth/token.go": "", "README.md": "",
		}}
		wakes := w.tick()
		filed := w.beads.FiledSpecs()
		if len(filed) != 1 || filed[0].Priority != 2 || !slices.Contains(filed[0].Labels, SecurityAuditLabel) ||
			!strings.Contains(filed[0].Description, "internal/auth/token.go") || strings.Contains(filed[0].Description, "README.md") {
			t.Fatalf("filed = %+v", filed)
		}
		if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeAuditDue}) {
			t.Fatalf("wakes = %v", wakeKinds(wakes))
		}
		a, err := w.store.LastSecurityAudit(context.Background(), "acme/app")
		if err != nil || a.Status != "scheduled" || a.BeadID != "sec-1" || a.MatchedPathsCount != 1 {
			t.Fatalf("audit = %+v, %v", a, err)
		}
		w.beads.Close("sec-1")
		w.now = w.now.Add(24 * time.Hour)
		w.tick()
		if n := len(w.beads.FiledSpecs()); n != 1 {
			t.Fatalf("filed %d audit beads inside the interval, want 1", n)
		}
		w.now = w.now.Add(7 * 24 * time.Hour)
		w.tick()
		if n := len(w.beads.FiledSpecs()); n != 2 {
			t.Fatalf("filed %d audit beads after the interval, want 2", n)
		}
	})
}

func TestSecurityFlowRequiresAStore(t *testing.T) {
	f := &SecurityFlow{}
	_, err := f.Tick(context.Background(), Env{Config: config.Supervisor{Security: config.SupervisorSecurity{Enabled: true}},
		Forge: supervisorforge.NewFakeClient(), RepoRoot: secRepo})
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("Tick without a store = %v, want a refusal", err)
	}
}

func TestSecurityFlowContainsSARIFSecretScannerResultWithZeroEcho(t *testing.T) {
	shopify := "shpat_" + strings.Repeat("a1b2c3d4", 4)
	report := fmt.Sprintf(`{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"gitleaks","rules":[
	  {"id":"shopify-access-token","shortDescription":{"text":"Shopify access token"}}]}},"results":[
	  {"message":{"text":"shopify-access-token has detected secret for file src/shop.js."},"ruleId":"shopify-access-token",
	   "locations":[{"physicalLocation":{"artifactLocation":{"uri":"src/shop.js"},"region":{"startLine":3,"snippet":{"text":"t = '%s'"}}}}]}]}]}`, shopify)
	parsed, err := security.Parse(security.SourceSARIF, []byte(report), security.ParseOptions{Repo: "acme/app", CommitSHA: "deadbeef"})
	if err != nil || len(parsed) != 1 {
		t.Fatalf("Parse = %+v, %v", parsed, err)
	}
	w := newSecWorld(t)
	if _, err := w.store.UpsertSecurityFinding(context.Background(), storeFinding("acme/app", parsed[0], w.now)); err != nil {
		t.Fatal(err)
	}
	wakes := w.tick()
	if !slices.Equal(wakeKinds(wakes), []string{SecurityWakeSecretLeak}) || wakes[0].Severity != WakeEscalate {
		t.Fatalf("wakes = %v, want one urgent security-secret-leak", wakeKinds(wakes))
	}
	filed := w.beads.FiledSpecs()
	if len(filed) != 1 || filed[0].Priority != 0 || !slices.Contains(filed[0].Labels, SecuritySecretLeakLabel) {
		t.Fatalf("filed = %+v, want one P0 security-secret-leak bead", filed)
	}
	if everything := fmt.Sprintf("%+v %+v %+v", w.findings(security.KindSecretLeak), filed, wakes); strings.Contains(everything, shopify) {
		t.Fatal("the raw token was echoed into the store, a bead or a wake")
	}
}

func TestSecurityFlowLeakOfUnknownTypeSaysGeneric(t *testing.T) {
	const rawType = "hunter2-Xk9!mQ2$vL7#pR4@zW"
	w := newSecWorld(t)
	// A raw producer type arrives through the forge, and a legacy row stored
	// before normalisation already holds one; neither reaches a bead or wake.
	w.forge.SecretScanningAlerts = []supervisorforge.SecretScanningAlert{{Number: 9, State: "open", SecretType: rawType}}
	if _, err := w.store.UpsertSecurityFinding(context.Background(), hubstore.SecurityFinding{
		HubRepoID: "acme/app", Fingerprint: "0123456789abcdef", Kind: string(security.KindSecretLeak), Source: "ci",
		Severity: "critical", Status: "open", Title: "Secret detected", FilePath: "a.env",
		SecretType: rawType, FirstSeenAt: w.now, LastSeenAt: w.now,
	}); err != nil {
		t.Fatal(err)
	}
	wakes := w.tick()
	filed := w.beads.FiledSpecs()
	if len(filed) != 2 || len(wakes) != 2 {
		t.Fatalf("filed %+v, wakes %v; want two P0 beads and two leak wakes", filed, wakeKinds(wakes))
	}
	for i := range filed {
		if filed[i].Priority != 0 || wakes[i].Kind != SecurityWakeSecretLeak ||
			!strings.Contains(filed[i].Title, "generic") || !strings.Contains(wakes[i].Summary, "generic") {
			t.Fatalf("bead %+v, wake %+v; want a P0 leak naming the type generic", filed[i], wakes[i])
		}
	}
	text := fmt.Sprintf("%+v %+v", filed, wakes)
	for _, row := range w.findings(security.KindSecretLeak) {
		if row.Fingerprint != "0123456789abcdef" { // the forge-ingested row is stored normalised
			text += fmt.Sprintf(" %+v", row)
		}
	}
	for i := 0; i+6 <= len(rawType); i++ {
		if strings.Contains(text, rawType[i:i+6]) {
			t.Fatalf("the raw secret type was echoed: %q", rawType[i:i+6])
		}
	}
}

func TestSecurityFlowRotationRuleMatchesByVocabularyOrRuleID(t *testing.T) {
	ghLeak := []supervisorforge.SecretScanningAlert{{Number: 4, State: "open", SecretType: "github_personal_access_token"}}
	unknownLeak := []supervisorforge.SecretScanningAlert{{Number: 6, State: "open", SecretType: "slack_incoming_webhook_url_x"}}
	for _, tc := range []struct {
		name   string
		types  []string
		alerts []supervisorforge.SecretScanningAlert
		ruleID string // a CI-ingested leak row with this rule id instead
		want   bool
	}{
		{name: "canonical type", types: []string{"github-pat"}, alerts: ghLeak, want: true},
		{name: "unknown entry never matches generic", types: []string{"slack_incoming_webhook_url_x"}, alerts: unknownLeak},
		{name: "generic entry never matches generic", types: []string{"generic"}, alerts: unknownLeak},
		{name: "unknown entry matches its rule id", types: []string{"slack_incoming_webhook_url_x"}, ruleID: "slack_incoming_webhook_url_x", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSecWorld(t)
			rot := &FakeSecurityRotator{Outcome: SecurityRotationOutcome{Status: security.RotationSucceeded}}
			w.flow.Rotator = rot
			w.rules = []SecurityRotationRule{{Name: "r", Backend: "vault_kv_v2", AutoRotate: true, SecretTypes: tc.types}}
			w.forge.SecretScanningAlerts = tc.alerts
			if tc.ruleID != "" {
				if _, err := w.store.UpsertSecurityFinding(context.Background(), hubstore.SecurityFinding{
					HubRepoID: "acme/app", Fingerprint: "0123456789abcdef", Kind: string(security.KindSecretLeak), Source: "ci",
					Severity: "critical", Status: "open", Title: "Secret detected", FilePath: "a.env", RuleID: tc.ruleID,
					SecretType: security.SecretTypeGeneric, FirstSeenAt: w.now, LastSeenAt: w.now,
				}); err != nil {
					t.Fatal(err)
				}
			}
			w.tick()
			if got := len(rot.Requests()) == 1; got != tc.want {
				t.Fatalf("rotated = %v, want %v (%+v)", got, tc.want, w.findings(security.KindSecretLeak))
			}
		})
	}
}

func TestSecurityFlowRecoversStaleRunningRotationAndResumesSchedule(t *testing.T) {
	w := newSecWorld(t)
	rot := &FakeSecurityRotator{}
	w.flow.Rotator = rot
	w.rules = []SecurityRotationRule{{
		Name: "db-pass", Backend: security.RotationBackendAdapter,
		AutoRotate: true, Cooldown: time.Hour, RotateInterval: 24 * time.Hour,
	}}
	// Seed a running rotation left behind 10m ago (still fresh: must not be expired yet).
	started := w.now.Add(-10 * time.Minute)
	if _, err := w.store.UpsertSecurityRotation(context.Background(), hubstore.SecurityRotation{
		RotationID: "rot-crashed", HubRepoID: "acme/app", RuleName: "db-pass",
		TriggerKind: security.RotationTriggerScheduled, Backend: security.RotationBackendAdapter,
		Status: security.RotationRunning, StartedAt: started,
	}); err != nil {
		t.Fatal(err)
	}

	w.tick()
	if len(rot.Requests()) != 0 {
		t.Fatalf("fresh running rotation did not block schedule: %+v", rot.Requests())
	}

	// Advance past both staleRunningRotationAge (30m) and Cooldown (1h).
	w.now = w.now.Add(2 * time.Hour)
	w.tick()

	stale, err := w.store.GetSecurityRotation(context.Background(), "acme/app", "rot-crashed")
	if err != nil {
		t.Fatal(err)
	}
	if stale.Status != security.RotationFailed || stale.CompletedAt == nil || stale.ErrorMessage == "" {
		t.Fatalf("stale running row = %+v, want failed with CompletedAt and ErrorMessage", stale)
	}
	if len(rot.Requests()) != 1 {
		t.Fatalf("rotator requests after stale recovery = %d, want 1", len(rot.Requests()))
	}
}

func TestSecurityFlowSurfacesReleaseHoldAsApprovalCard(t *testing.T) {
	w := newSecWorld(t)
	w.releaseHold = true
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(1, "high", "github.com/foo/bar", "1.2.1", "go.mod")}
	pr := renovateFix(42, "sha-hold", "github.com/foo/bar", "1.2.1")
	w.forge.PRs = []supervisorforge.PRSummary{pr}
	w.forge.Files[42] = []string{"go.mod"}

	wakes := w.tick()
	if len(w.forge.Merges) != 0 {
		t.Fatalf("fast-tracked PR under release hold: %+v", w.forge.Merges)
	}
	cardID := security.SecurityCVEMergeCardID(secRepo, 42, "sha-hold")
	card, ok := w.approvals.Pending()[cardID]
	if !ok {
		t.Fatalf("missing release-train approval card %s; pending = %+v", cardID, w.approvals.Pending())
	}
	d, err := security.ParseSecurityCVEMergeApprovalDetails(card.Details)
	if err != nil || d.Gate != security.GateReleaseTrain {
		t.Fatalf("approval card details = %+v, %v; want gate %q", d, err, security.GateReleaseTrain)
	}
	if !slices.ContainsFunc(wakes, func(wk WakeException) bool { return wk.Kind == SecurityWakeCVEApproval }) {
		t.Fatalf("wakes = %+v, want %s", wakes, SecurityWakeCVEApproval)
	}
}

func TestSecurityFlowDoesNotReAskAfterRejectedCVECard(t *testing.T) {
	w := newSecWorld(t)
	w.forge.DependabotAlerts = []supervisorforge.DependabotAlert{cveAlert(2, "high", "github.com/foo/bar", "2.0.0", "go.mod")}
	pr := renovateFix(55, "sha-v1", "github.com/foo/bar", "2.0.0")
	pr.Title = "chore(deps): update dependency github.com/foo/bar to v2.0.0 (major)"
	w.forge.PRs = []supervisorforge.PRSummary{pr}
	w.forge.Files[55] = []string{"go.mod"}

	wakes := w.tick()
	cardID := security.SecurityCVEMergeCardID(secRepo, 55, "sha-v1")
	if _, ok := w.approvals.Pending()[cardID]; !ok {
		t.Fatalf("tick 1 did not create card %s", cardID)
	}
	if !slices.ContainsFunc(wakes, func(wk WakeException) bool { return wk.Kind == SecurityWakeCVEApproval }) {
		t.Fatalf("tick 1 wakes = %+v, want %s", wakes, SecurityWakeCVEApproval)
	}

	// Operator rejects the card: subsequent ticks on the same HeadSHA must not re-ask.
	w.approvals.Reject(cardID)
	wakes = w.tick()
	if slices.ContainsFunc(wakes, func(wk WakeException) bool { return wk.Kind == SecurityWakeCVEApproval }) {
		t.Fatalf("tick after rejection re-emitted approval wake: %+v", wakes)
	}
	if len(w.approvals.Pending()) != 0 {
		t.Fatalf("tick after rejection reopened card: %+v", w.approvals.Pending())
	}

	// A new commit on the PR opens a fresh card and wakes again.
	w.forge.PRs[0].HeadSHA = "sha-v2"
	wakes = w.tick()
	newCardID := security.SecurityCVEMergeCardID(secRepo, 55, "sha-v2")
	if _, ok := w.approvals.Pending()[newCardID]; !ok {
		t.Fatalf("new HeadSHA did not open fresh card %s", newCardID)
	}
	if !slices.ContainsFunc(wakes, func(wk WakeException) bool { return wk.Kind == SecurityWakeCVEApproval }) {
		t.Fatalf("new HeadSHA wakes = %+v, want %s", wakes, SecurityWakeCVEApproval)
	}
}

func TestSecurityFlowPrunePreservesScheduleAnchorAndAvoidsCardCollision(t *testing.T) {
	ctx := context.Background()

	t.Run("long_interval_survives_prune", func(t *testing.T) {
		w := newSecWorld(t)
		rot := &FakeSecurityRotator{Outcome: SecurityRotationOutcome{Status: security.RotationSucceeded}}
		w.flow.Rotator = rot
		w.rules = []SecurityRotationRule{{
			Name: "long-key", Backend: security.RotationBackendAdapter,
			AutoRotate: true, RotateInterval: 180 * 24 * time.Hour,
		}}

		// Initial rotation succeeds at t0.
		w.tick()
		if len(rot.Requests()) != 1 {
			t.Fatalf("initial rotations = %d, want 1", len(rot.Requests()))
		}

		// Day 100: prune with 90d retention (older than t0), then tick.
		// The latest succeeded row must survive so the 180d rule does not rotate early.
		w.now = w.now.Add(100 * 24 * time.Hour)
		if _, err := w.store.PruneSecurityRecords(ctx, w.now.Add(-90*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		w.tick()
		if len(rot.Requests()) != 1 {
			t.Fatalf("rotations at day 100 after prune = %d, want 1 (must not rotate early)", len(rot.Requests()))
		}

		// Day 181: interval elapsed, schedule rotates again.
		w.now = w.now.Add(81 * 24 * time.Hour)
		w.tick()
		if len(rot.Requests()) != 2 {
			t.Fatalf("rotations at day 181 = %d, want 2", len(rot.Requests()))
		}
	})

	t.Run("colliding_approved_card_derives_fresh_card", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 30 * 24 * time.Hour,
		}}
		// Raise the initial scheduled card, approve it, mark its rotation failed,
		// then prune past 90d so the failed row is gone while the approved card remains.
		w.tick()
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("initial rotations = %+v, %v", rows, err)
		}
		orig := rows[0]
		w.approvals.Approve(orig.ApprovalID, w.now)
		done := w.now
		orig.Status, orig.CompletedAt = security.RotationFailed, &done
		if _, err := w.store.UpsertSecurityRotation(ctx, orig); err != nil {
			t.Fatal(err)
		}

		w.now = w.now.Add(100 * 24 * time.Hour)
		if _, err := w.store.PruneSecurityRecords(ctx, w.now.Add(-90*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		rows, err = w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 0 {
			t.Fatalf("rotations after prune = %+v, %v; want 0", rows, err)
		}

		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after collision = %+v, want 1 fresh approvable card", w.approvals.Pending())
		}
		for id := range w.approvals.Pending() {
			if id == orig.ApprovalID {
				t.Fatalf("reused colliding card ID %s", id)
			}
		}
	})

	t.Run("prune_of_older_failed_retries_does_not_wedge_gated_schedule", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 24 * time.Hour, Cooldown: time.Hour,
		}}

		// Day 0: first scheduled card fails.
		w.tick()
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("day 0 rotations = %+v, %v", rows, err)
		}
		r0 := rows[0]
		w.approvals.Approve(r0.ApprovalID, w.now)
		done0 := w.now
		r0.Status, r0.CompletedAt = security.RotationFailed, &done0
		if _, err := w.store.UpsertSecurityRotation(ctx, r0); err != nil {
			t.Fatal(err)
		}

		// Day 45: retry card fails.
		w.now = w.now.Add(45 * 24 * time.Hour)
		w.tick()
		rows, err = w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 2 {
			t.Fatalf("day 45 rotations = %+v, %v", rows, err)
		}
		var r1 hubstore.SecurityRotation
		for _, r := range rows {
			if r.Status == security.RotationPendingApproval {
				r1 = r
			}
		}
		w.approvals.Approve(r1.ApprovalID, w.now)
		done1 := w.now
		r1.Status, r1.CompletedAt = security.RotationFailed, &done1
		if _, err := w.store.UpsertSecurityRotation(ctx, r1); err != nil {
			t.Fatal(err)
		}

		// Day 100: 90-day prune deletes r0 while r1 survives; day 101 tick must
		// still raise one fresh card instead of colliding with r1.
		w.now = w.now.Add(55 * 24 * time.Hour)
		if _, err := w.store.PruneSecurityRecords(ctx, w.now.Add(-90*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		w.now = w.now.Add(24 * time.Hour)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after prune = %+v, want 1 fresh card", w.approvals.Pending())
		}
		for id := range w.approvals.Pending() {
			if id == r0.ApprovalID || id == r1.ApprovalID {
				t.Fatalf("reused prior card ID %s after prune", id)
			}
		}
	})
}

func TestSecurityFlowRecoversDecidedPendingApprovalRotations(t *testing.T) {
	ctx := context.Background()

	t.Run("approved_card_without_execution_recovers_after_stale_age", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 24 * time.Hour,
		}}

		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("initial pending cards = %d, want 1", len(w.approvals.Pending()))
		}
		var firstCardID string
		for id := range w.approvals.Pending() {
			firstCardID = id
		}

		// Operator approves card, then hub restarts before Execute finishes:
		// card is approved, rotation row stays pending_approval.
		w.approvals.Approve(firstCardID, w.now)

		// Inside staleRunningRotationAge (10m < 30m): do not expire yet.
		w.now = w.now.Add(10 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards inside stale window = %d, want 0", len(w.approvals.Pending()))
		}

		// Past staleRunningRotationAge (35m >= 30m, still inside default 1h cooldown):
		// recover row as failed and hold the retry card until cooldown elapses.
		w.now = w.now.Add(25 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards inside cooldown after stale recovery = %d, want 0", len(w.approvals.Pending()))
		}

		// Past cooldown (65m >= 1h): open one fresh pending approval card.
		w.now = w.now.Add(30 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after stale recovery and cooldown = %d, want 1 fresh card", len(w.approvals.Pending()))
		}
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil {
			t.Fatal(err)
		}
		var failedCount, pendingCount int
		for _, r := range rows {
			switch r.Status {
			case security.RotationFailed:
				failedCount++
			case security.RotationPendingApproval:
				pendingCount++
			}
		}
		if failedCount != 1 || pendingCount != 1 {
			t.Fatalf("rotation rows after recovery = %+v, want 1 failed + 1 pending_approval", rows)
		}
	})

	t.Run("rejected_card_reconciles_row_without_reraising", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 24 * time.Hour,
		}}

		w.tick()
		var firstCardID string
		for id := range w.approvals.Pending() {
			firstCardID = id
		}
		// Card rejected without row update (e.g. crash/disconnect).
		w.approvals.Reject(firstCardID)

		w.now = w.now.Add(time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards after rejected reconciliation = %d, want 0", len(w.approvals.Pending()))
		}
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Status != security.RotationRejected {
			t.Fatalf("rotation rows after rejected reconciliation = %+v, want 1 rejected", rows)
		}
	})
}

func TestSecurityFlowRetriesCooldownBlockedScheduledRotation(t *testing.T) {
	ctx := context.Background()

	t.Run("retry_after_failed_and_cooldown_blocked", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 24 * time.Hour, Cooldown: time.Hour,
		}}

		// Cycle #1: initial card raised, approved, and execution fails.
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("initial pending cards = %d, want 1", len(w.approvals.Pending()))
		}
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("initial rotations = %+v, %v", rows, err)
		}
		first := rows[0]
		w.approvals.Approve(first.ApprovalID, w.now)
		done := w.now
		first.Status, first.CompletedAt = security.RotationFailed, &done
		if _, err := w.store.UpsertSecurityRotation(ctx, first); err != nil {
			t.Fatal(err)
		}

		// Inside cooldown (+5m < 1h) after plain failed attempt: hold retry card.
		w.now = w.now.Add(5 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards inside cooldown after failure = %+v, want 0", w.approvals.Pending())
		}

		// Past cooldown (+65m >= 1h): raises retry card #2.
		w.now = w.now.Add(time.Hour)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after failure cooldown = %d, want 1", len(w.approvals.Pending()))
		}
		rows, err = w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil || len(rows) != 2 {
			t.Fatalf("rotations after failure = %+v, %v", rows, err)
		}
		var second hubstore.SecurityRotation
		for _, r := range rows {
			if r.Status == security.RotationPendingApproval {
				second = r
			}
		}
		// Another run starts a new cooldown window, so approving card #2 stores cooldown_blocked.
		manualDone := w.now
		if _, err := w.store.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
			RotationID: "rot-manual-between", HubRepoID: "acme/app", RuleName: "db-pass",
			TriggerKind: security.RotationTriggerManual, Backend: security.RotationBackendAdapter,
			Status: security.RotationFailed, StartedAt: w.now, CompletedAt: &manualDone,
		}); err != nil {
			t.Fatal(err)
		}
		w.approvals.Approve(second.ApprovalID, w.now)
		done2 := w.now
		second.Status, second.CompletedAt = security.RotationCooldownBlocked, &done2
		if _, err := w.store.UpsertSecurityRotation(ctx, second); err != nil {
			t.Fatal(err)
		}

		// Still inside cooldown (+30m < 1h): wait for cooldown before re-carding.
		w.now = w.now.Add(25 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards inside cooldown = %+v, want 0", w.approvals.Pending())
		}

		// Past cooldown (+2h >= 1h): raises one fresh retry card, no storm on repeat ticks.
		w.now = w.now.Add(90 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after cooldown = %+v, want 1 fresh card", w.approvals.Pending())
		}
		var thirdCardID string
		for id := range w.approvals.Pending() {
			thirdCardID = id
		}
		if thirdCardID == first.ApprovalID || thirdCardID == second.ApprovalID {
			t.Fatalf("reused prior card ID %s", thirdCardID)
		}
		w.now = w.now.Add(time.Hour)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards on repeat tick = %+v, want 1 (no storm)", w.approvals.Pending())
		}
	})

	t.Run("manual_failure_then_scheduled_cooldown_blocked", func(t *testing.T) {
		w := newSecWorld(t)
		w.rules = []SecurityRotationRule{{
			Name: "db-pass", Backend: security.RotationBackendAdapter,
			RotateInterval: 24 * time.Hour, Cooldown: time.Hour,
		}}

		// A manual rotation fails at t0, starting the cooldown window.
		done := w.now
		if _, err := w.store.UpsertSecurityRotation(ctx, hubstore.SecurityRotation{
			RotationID: "rot-manual-fail", HubRepoID: "acme/app", RuleName: "db-pass",
			TriggerKind: security.RotationTriggerManual, Backend: security.RotationBackendAdapter,
			Status: security.RotationFailed, StartedAt: w.now, CompletedAt: &done,
		}); err != nil {
			t.Fatal(err)
		}

		// Scheduled card is raised and approved inside cooldown -> cooldown_blocked.
		w.tick()
		rows, err := w.store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: "acme/app", RuleName: "db-pass"})
		if err != nil {
			t.Fatal(err)
		}
		var sched hubstore.SecurityRotation
		for _, r := range rows {
			if r.TriggerKind == security.RotationTriggerScheduled {
				sched = r
			}
		}
		w.now = w.now.Add(5 * time.Minute)
		w.approvals.Approve(sched.ApprovalID, w.now)
		done2 := w.now
		sched.Status, sched.StartedAt, sched.CompletedAt = security.RotationCooldownBlocked, w.now, &done2
		if _, err := w.store.UpsertSecurityRotation(ctx, sched); err != nil {
			t.Fatal(err)
		}

		// Still inside cooldown: 0 pending cards.
		w.now = w.now.Add(25 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 0 {
			t.Fatalf("pending cards inside cooldown = %+v, want 0", w.approvals.Pending())
		}

		// Past cooldown: fresh scheduled card raised.
		w.now = w.now.Add(90 * time.Minute)
		w.tick()
		if len(w.approvals.Pending()) != 1 {
			t.Fatalf("pending cards after cooldown = %+v, want 1", w.approvals.Pending())
		}
	})
}

func TestSecurityFlowRecoversPendingApprovalWithMissingCard(t *testing.T) {
	ctx := context.Background()
	w := newSecWorld(t)
	w.rules = []SecurityRotationRule{{
		Name: "db-pass", Backend: security.RotationBackendAdapter,
		RotateInterval: 24 * time.Hour,
	}}

	// EnsureCard fails after UpsertSecurityRotation, leaving a pending_approval row with no card.
	w.approvals.EnsureErr = errors.New("approval store unavailable")
	if _, err := w.flow.Tick(ctx, Env{Config: w.cfg, Now: w.now, Relay: w.relay}); err == nil {
		t.Fatal("Tick() = nil, want EnsureCard error")
	}
	w.approvals.EnsureErr = nil
	if len(w.approvals.Pending()) != 0 {
		t.Fatalf("pending cards after EnsureCard failure = %d, want 0", len(w.approvals.Pending()))
	}

	// Inside staleRunningRotationAge (10m < 30m): do not expire yet.
	w.now = w.now.Add(10 * time.Minute)
	w.tick()
	if len(w.approvals.Pending()) != 0 {
		t.Fatalf("pending cards inside stale age = %d, want 0", len(w.approvals.Pending()))
	}

	// Past staleRunningRotationAge (35m >= 30m, still inside default 1h cooldown):
	// recover row as failed without starting cooldown and raise one fresh card immediately.
	w.now = w.now.Add(25 * time.Minute)
	w.tick()
	if len(w.approvals.Pending()) != 1 {
		t.Fatalf("pending cards after missing-card recovery = %d, want 1", len(w.approvals.Pending()))
	}

	// Repeat tick does not storm cards.
	w.now = w.now.Add(5 * time.Minute)
	w.tick()
	if len(w.approvals.Pending()) != 1 {
		t.Fatalf("pending cards on repeat tick = %d, want 1", len(w.approvals.Pending()))
	}
}
