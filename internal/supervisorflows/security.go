package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// SecurityFlowName is the flow's registry name and its wake Flow field.
const SecurityFlowName = "security"

// SecurityRotateApprovalKind is the hub_approvals kind of the card that asks
// an admin to run one credential rotation rule. SecurityFlow creates it; the
// Hub executes the rotation server-side when the card is approved.
const SecurityRotateApprovalKind = "security-rotate"

// Wake kinds the security flow emits.
const (
	// SecurityWakeSecretLeak: an open secret leak awaits containment
	// (urgent; re-emitted every tick until contained or fixed).
	SecurityWakeSecretLeak = "security-secret-leak"
	// SecurityWakeCVEApproval: a gated fix PR awaits a security-cve-merge
	// decision (re-emitted every tick while the card is current).
	SecurityWakeCVEApproval = security.SecurityCVEApprovalWake
	// SecurityWakeCVENeedsHuman: a security-cve bead was filed needs-human
	// because the fix touches a never_unattended area; it is not drained.
	SecurityWakeCVENeedsHuman = "security-cve-needs-human"
	// SecurityWakeCVEUnfiled: a CVE needs a bead but no bead filer is wired
	// (re-emitted every tick).
	SecurityWakeCVEUnfiled = "security-cve-unfiled"
	// SecurityWakeRotateApproval: a security-rotate card awaits an admin.
	SecurityWakeRotateApproval = "security-rotate-approval"
	// SecurityWakeRotationFailed: an automatic rotation or its verification
	// failed (urgent only when it puts something at risk: rotationFailureRisk).
	SecurityWakeRotationFailed = "security-rotation-failed"
	// SecurityWakeAuditDue: a periodic AppSec audit bead was filed.
	SecurityWakeAuditDue = "security-audit-due"
)

// Labels of the beads the security flow files and finds.
const (
	SecurityCVELabel        = security.CVEBeadLabel
	SecuritySecretLeakLabel = "security-secret-leak"
	SecurityAuditLabel      = "security-audit"
)

// Finding sources of the GitHub alert poll.
const (
	SecuritySourceDependabot     = security.SourceDependabot
	SecuritySourceSecretScanning = security.SourceSecretScanning
)

// securityLifecyclePath is the committed lifecycle file whose
// [security_trigger] scopes the periodic audit.
const securityLifecyclePath = ".agents/lifecycle.toml"

// maxAuditPathsListed bounds the matched paths an audit bead names.
const maxAuditPathsListed = 50

// staleRunningRotationAge is how long a running rotation row may sit without
// completing before a subsequent tick marks it failed (e.g. after a hub
// restart mid-rotation) so scheduled rotations resume. It exceeds the default
// two-stage adapter timeout (2 * 10m).
const staleRunningRotationAge = 30 * time.Minute

// SecurityStore is the slice of hubstore.SecurityStore the flow uses. The Hub
// passes its store; a standalone supervisor passes
// hubstore.OpenSecuritySQLite under the repository's home directory.
type SecurityStore interface {
	UpsertSecurityFinding(ctx context.Context, f hubstore.SecurityFinding) (hubstore.SecurityFinding, error)
	GetSecurityFindingByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (hubstore.SecurityFinding, error)
	ListSecurityFindings(ctx context.Context, f hubstore.SecurityFindingFilter) ([]hubstore.SecurityFinding, error)
	MarkMissingSourceFindingsFixed(ctx context.Context, hubRepoID, kind, source string, present []string, now time.Time) (int64, error)
	UpsertSecurityRotation(ctx context.Context, r hubstore.SecurityRotation) (hubstore.SecurityRotation, error)
	ListSecurityRotations(ctx context.Context, f hubstore.SecurityRotationFilter) ([]hubstore.SecurityRotation, error)
	UpsertSecurityAudit(ctx context.Context, a hubstore.SecurityAudit) (hubstore.SecurityAudit, error)
	LastSecurityAudit(ctx context.Context, hubRepoID string) (hubstore.SecurityAudit, error)
}

// SecurityBead is one unfinished bead as the flow reads it for dedup.
type SecurityBead struct {
	ID     string
	Title  string
	Labels []string
}

// SecurityBeads is the bead capability the flow needs: list the unfinished
// beads that carry a security label, and file one. The flow never shells out
// to bd and never drains a needs-human bead.
type SecurityBeads interface {
	// OpenSecurityBeads lists beads in open, in_progress or blocked status
	// that carry security-cve, security-secret-leak or security-audit.
	OpenSecurityBeads(ctx context.Context, repoRoot string) ([]SecurityBead, error)
	// FileSecurityBead creates the bead and returns its id.
	FileSecurityBead(ctx context.Context, repoRoot string, spec FixBeadSpec) (string, error)
}

// SecurityApprovalCard is an approval card SecurityFlow asks its approval
// store to ensure: a security-cve-merge or a security-rotate card. Details is
// the pinned JSON payload (security.SecurityCVEMergeApprovalDetails or
// SecurityRotateApprovalDetails).
type SecurityApprovalCard struct {
	ID        string
	Kind      string
	Repo      string
	TargetRef string
	Summary   string
	Details   string
}

// SecurityApprovals manages the flow's own hub_approvals cards. When
// SecurityFlow.Approvals is nil the flow emits wakes only.
type SecurityApprovals interface {
	// EnsureCard creates a pending card if no card with card.ID exists yet;
	// an existing card in any state is a no-op.
	EnsureCard(ctx context.Context, card SecurityApprovalCard) error
	// WithdrawStale withdraws the pending cards of kind for repo whose ID is
	// not in keepIDs. The flow calls it only for security-cve-merge, so it
	// never touches RenovateFlow's renovate-merge cards.
	WithdrawStale(ctx context.Context, repo, kind string, keepIDs map[string]bool) error
}

// SecurityRotationRule is one trusted rotation rule as the flow sees it. The
// Hub maps its --supervisor-config [security.rotation.rules.<name>] onto it;
// a repository can never declare one.
type SecurityRotationRule struct {
	// Name is the rule's key.
	Name string
	// Backend is the hub_security_rotations backend (vault_kv_v2,
	// vault_approle, vault_lease_revoke or adapter).
	Backend string
	// TargetRef names what rotates (never a credential).
	TargetRef string
	// AutoRotate runs the rule without an approval card.
	AutoRotate bool
	// Cooldown blocks a repeat run; zero is one hour.
	Cooldown time.Duration
	// RotateInterval is the preventive rotation period; zero is no schedule.
	RotateInterval time.Duration
	// SecretTypes are the secret types or rule ids of a leak this rule
	// contains (case-insensitive). Paths are path.Match globs of the leaked
	// file. A leak matches when either list matches; a rule with neither
	// never matches a leak.
	SecretTypes []string
	Paths       []string
}

// SecurityRotationRequest is one rotation the flow asks the rotator to run.
type SecurityRotationRequest struct {
	Rule      SecurityRotationRule
	RepoRoot  string
	HubRepoID string
	// Trigger is security.RotationTriggerSecretLeak or
	// security.RotationTriggerScheduled.
	Trigger    string
	FindingID  string
	RotationID string
	// LastRun is when the rule last ran (zero when never).
	LastRun time.Time
}

// SecurityRotationOutcome is what the rotator reports.
type SecurityRotationOutcome struct {
	// Status is a hub_security_rotations status: succeeded, failed or
	// cooldown_blocked.
	Status string
	// Rotated reports that the credential changed, even when a later step
	// (propagation, verification) failed.
	Rotated      bool
	VerifyPassed *bool
	// Error is a scrubbed, secret-free failure message.
	Error string
}

// SecurityRotator runs an auto_rotate rule server-side (hubrotate). A
// standalone supervisor has none: rotation executes only on lotan-server.
type SecurityRotator interface {
	Rotate(ctx context.Context, req SecurityRotationRequest) (SecurityRotationOutcome, error)
}

// SecurityMirror reads a repository's default branch without a checkout or
// hook execution (a bare mirror on the Hub, git plumbing standalone).
type SecurityMirror interface {
	// ReadHeadFile returns relPath at the default branch head and that head's
	// commit. An absent file is an error wrapping os.ErrNotExist (with the
	// head still returned when known).
	ReadHeadFile(ctx context.Context, repoRoot, relPath string) (data []byte, headSHA string, err error)
	// ListHeadFiles lists the repo-relative file paths at headSHA.
	ListHeadFiles(ctx context.Context, repoRoot, headSHA string) ([]string, error)
}

// SecurityRotateApprovalDetails is the pinned JSON payload of a
// security-rotate card: the rule and rotation record an approval runs.
type SecurityRotateApprovalDetails struct {
	Repo       string `json:"repo"`
	HubRepoID  string `json:"hub_repo_id"`
	Rule       string `json:"rule"`
	RotationID string `json:"rotation_id"`
	Trigger    string `json:"trigger"`
	Backend    string `json:"backend"`
	TargetRef  string `json:"target_ref,omitempty"`
	FindingID  string `json:"finding_id,omitempty"`
	SecretType string `json:"secret_type,omitempty"`
	FilePath   string `json:"file_path,omitempty"`
}

// ParseSecurityRotateApprovalDetails decodes and validates a security-rotate
// card payload, failing closed on any missing pinned field.
func ParseSecurityRotateApprovalDetails(raw string) (SecurityRotateApprovalDetails, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return SecurityRotateApprovalDetails{}, errors.New("security-rotate details must be a JSON object")
	}
	var d SecurityRotateApprovalDetails
	if err := json.Unmarshal([]byte(trimmed), &d); err != nil {
		return SecurityRotateApprovalDetails{}, errors.New("invalid security-rotate details")
	}
	switch {
	case strings.TrimSpace(d.HubRepoID) == "":
		return d, errors.New("security-rotate details missing hub_repo_id")
	case strings.TrimSpace(d.Rule) == "":
		return d, errors.New("security-rotate details missing rule")
	case strings.TrimSpace(d.RotationID) == "":
		return d, errors.New("security-rotate details missing rotation_id")
	case d.Trigger != security.RotationTriggerSecretLeak && d.Trigger != security.RotationTriggerScheduled:
		return d, errors.New("security-rotate details has invalid trigger")
	}
	return d, nil
}

// SecurityRotateCardID is the deterministic approval_id of the card for one
// rotation record.
func SecurityRotateCardID(rotationID string) string {
	return "security-rotate-" + shortHash(rotationID)
}

// SecurityTarget is one repository the flow watches.
type SecurityTarget struct {
	// RepoRoot is the forge and tracker scope (a checkout standalone, the
	// hub repo id on the Hub).
	RepoRoot string
	// HubRepoID keys the security store; "" means RepoRoot.
	HubRepoID string
	// Security is the repo's effective policy; a target that is not Enabled
	// is skipped.
	Security config.SupervisorSecurity
	// Guardrails is the repo's [guardrails] table.
	Guardrails config.Guardrails
	// Forge lists and merges PRs and, when it implements
	// supervisorforge.SecurityAlertClient, lists GitHub alerts. It may be nil
	// when PollGitHub is false (webhook-only): CVEs then skip PR correlation.
	Forge supervisorforge.Client
	// Store persists findings, rotations and audits; nil means
	// SecurityFlow.Store.
	Store SecurityStore
	// ClientID names the loop a CVE bead is admitted on.
	ClientID string
	// Rules are the trusted rotation rules for this repository.
	Rules []SecurityRotationRule
	// ReleaseOwnerHeld is true when an admin currently owns the repository's
	// release: the flow then fast-tracks none of ReleaseOwnerPRs nor a
	// Release Please PR (as RenovateTarget).
	ReleaseOwnerHeld bool
	// ReleaseOwnerPRs are the pull request numbers the admin owner lists.
	ReleaseOwnerPRs []int
	// ReleaseOwnerHoldAll is true when the owner record could not be read:
	// the flow fails closed and fast-tracks nothing for this repository.
	ReleaseOwnerHoldAll bool
	// TrainMode and ReleaseHold are the repository's release train, when the
	// hub manages one. When TrainMode is empty and ReleaseHold is false, no
	// release train is configured and merges are allowed.
	TrainMode   string
	ReleaseHold bool
}

// releaseOwnerBlocksMerge reports whether pr must not be fast-tracked while an
// admin holds the repository's release ownership.
func (t SecurityTarget) releaseOwnerBlocksMerge(pr security.PullRequest) bool {
	owner := renovateOwnerState{held: t.ReleaseOwnerHeld, prs: t.ReleaseOwnerPRs, holdAll: t.ReleaseOwnerHoldAll}
	return owner.blocksMerge(supervisorforge.PRSummary{Number: pr.Number, HeadRef: pr.HeadRef})
}

// SecurityFlow is the deterministic security control plane: it polls GitHub
// Dependabot and Secret Scanning alerts into the zero-echo security store,
// triages open high+ CVEs against Renovate/Dependabot fix PRs, contains secret
// leaks with a P0 needs-human bead and the matching rotation, runs preventive
// rotation schedules and files the periodic AppSec audit bead. Only the
// exceptions reach the LLM.
type SecurityFlow struct {
	// Store is the store of the single env repository when Targets is nil,
	// and the default for targets without their own.
	Store SecurityStore
	// Beads lists and files security beads; nil degrades filing to wakes.
	Beads SecurityBeads
	// Approvals ensures and withdraws security-cve-merge and security-rotate
	// cards; nil emits wakes only.
	Approvals SecurityApprovals
	// Rotator runs auto_rotate rules; nil never rotates (standalone).
	Rotator SecurityRotator
	// Mirror reads the default branch for the periodic audit; nil skips it.
	Mirror SecurityMirror
	// ClientID names the loop a CVE bead is admitted on when a target names
	// none.
	ClientID string
	// Targets lists the repositories of a tick. When nil the flow watches
	// env.RepoRoot with env.Config.Security, env.Guardrails, env.Forge and
	// Store.
	Targets func(ctx context.Context) ([]SecurityTarget, error)
}

// Name implements Flow.
func (s *SecurityFlow) Name() string { return SecurityFlowName }

// Enabled implements Flow.
func (s *SecurityFlow) Enabled(cfg config.Supervisor) bool { return cfg.Security.Enabled }

// Interval implements Flow: the configured poll cadence.
func (s *SecurityFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.Security.PollIntervalMinutes) * time.Minute
}

// LevelKinds implements LevelFlow: the kinds re-emitted every tick while
// their condition holds.
func (s *SecurityFlow) LevelKinds() []string {
	return []string{SecurityWakeSecretLeak, SecurityWakeCVEApproval, SecurityWakeCVEUnfiled}
}

// Tick implements Flow.
func (s *SecurityFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	targets, err := s.targets(ctx, env)
	if err != nil {
		return nil, err
	}
	if env.Now.IsZero() {
		env.Now = time.Now()
	}
	var (
		wakes []WakeException
		errs  []error
	)
	for _, t := range targets {
		if !t.Security.Enabled {
			// Nobody looked: its open leak card must not close for that.
			env.unobserved(t.RepoRoot)
			continue
		}
		w, err := s.tickTarget(ctx, env, t)
		wakes = append(wakes, w...)
		if err != nil {
			env.unobserved(t.RepoRoot)
			logf(env, "security: %s: %v", t.RepoRoot, err)
			errs = append(errs, fmt.Errorf("repo %s: %w", t.RepoRoot, err))
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

func (s *SecurityFlow) targets(ctx context.Context, env Env) ([]SecurityTarget, error) {
	var ts []SecurityTarget
	if s.Targets == nil {
		if env.Forge == nil && env.Config.Security.PollGitHub {
			return nil, errors.New("supervisorflows: security polling GitHub needs a forge client")
		}
		if env.RepoRoot == "" {
			return nil, errors.New("supervisorflows: security needs a repo root")
		}
		ts = []SecurityTarget{{
			RepoRoot: env.RepoRoot, Security: env.Config.Security, Guardrails: env.Guardrails,
			Forge: env.Forge, ClientID: s.ClientID,
		}}
	} else {
		var err error
		if ts, err = s.Targets(ctx); err != nil {
			return nil, fmt.Errorf("supervisorflows: security targets: %w", err)
		}
	}
	for i := range ts {
		t := &ts[i]
		if !t.Security.Enabled {
			continue
		}
		if t.Store == nil {
			t.Store = s.Store
		}
		if t.HubRepoID == "" {
			t.HubRepoID = t.RepoRoot
		}
		if t.ClientID == "" {
			t.ClientID = s.ClientID
		}
		if t.RepoRoot == "" || t.Store == nil {
			return nil, errors.New("supervisorflows: a security target needs a repo root and a store")
		}
		if t.Forge == nil && t.Security.PollGitHub {
			return nil, errors.New("supervisorflows: a security target polling GitHub needs a forge client")
		}
	}
	return ts, nil
}

// securityTick is one target's tick.
type securityTick struct {
	flow  *SecurityFlow
	env   Env
	t     SecurityTarget
	beads []SecurityBead
	// beadsLoaded is true once beads were listed successfully.
	beadsLoaded bool
	wakes       []WakeException
}

func (s *SecurityFlow) tickTarget(ctx context.Context, env Env, t SecurityTarget) ([]WakeException, error) {
	env.RepoRoot = t.RepoRoot
	env.Forge = t.Forge
	env.Guardrails = t.Guardrails
	env.Config.Security = t.Security
	k := &securityTick{flow: s, env: env, t: t}
	var errs []error
	if t.Security.PollGitHub {
		if err := k.poll(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if s.Beads != nil {
		b, err := s.Beads.OpenSecurityBeads(ctx, t.RepoRoot)
		if err != nil {
			// Without the open beads nothing can be deduplicated, so nothing
			// is filed this tick.
			errs = append(errs, fmt.Errorf("listing security beads: %w", err))
		} else {
			k.beads, k.beadsLoaded = b, true
		}
	}
	for _, step := range []func(context.Context) error{k.triageCVEs, k.containLeaks, k.scheduledRotations, k.audit} {
		if err := step(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return k.wakes, errors.Join(errs...)
}

// ---- 1. GitHub alert poll ---------------------------------------------------

// poll reads Dependabot and Secret Scanning alerts, upserts each as a
// scrubbed finding and marks the source's vanished findings fixed. A
// repository whose alerts are unavailable (403/404) is skipped silently.
func (k *securityTick) poll(ctx context.Context) error {
	client, ok := k.t.Forge.(supervisorforge.SecurityAlertClient)
	if !ok {
		return nil
	}
	var errs []error
	deps, err := client.ListDependabotAlerts(ctx, k.t.RepoRoot)
	switch {
	case errors.Is(err, supervisorforge.ErrSecurityAlertsUnavailable):
	case err != nil:
		errs = append(errs, fmt.Errorf("dependabot alerts: %w", err))
	default:
		findings := make([]security.Finding, 0, len(deps))
		for _, a := range deps {
			findings = append(findings, dependabotFinding(k.t.HubRepoID, a))
		}
		if err := k.ingest(ctx, security.KindCVE, SecuritySourceDependabot, findings); err != nil {
			errs = append(errs, err)
		}
	}
	secrets, err := client.ListSecretScanningAlerts(ctx, k.t.RepoRoot)
	switch {
	case errors.Is(err, supervisorforge.ErrSecurityAlertsUnavailable):
	case err != nil:
		errs = append(errs, fmt.Errorf("secret scanning alerts: %w", err))
	default:
		findings := make([]security.Finding, 0, len(secrets))
		for _, a := range secrets {
			findings = append(findings, secretScanningFinding(k.t.HubRepoID, a))
		}
		if err := k.ingest(ctx, security.KindSecretLeak, SecuritySourceSecretScanning, findings); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ingest finalizes and upserts one complete poll of a source, then resolves
// what the source no longer reports. A finding that fails the zero-echo check
// is dropped (and logged without its content); the reconcile still treats its
// fingerprint as present so it is not marked fixed by mistake.
func (k *securityTick) ingest(ctx context.Context, kind security.Kind, source string, findings []security.Finding) error {
	present := make([]string, 0, len(findings))
	var errs []error
	for _, raw := range findings {
		f, err := finalizeFinding(raw)
		if err != nil {
			logf(k.env, "security: dropping a %s finding: %v", source, err)
			if fp := security.Fingerprint(security.ScrubFinding(raw)); fp != "" {
				present = append(present, fp)
			}
			continue
		}
		present = append(present, f.Fingerprint)
		row := storeFinding(k.t.HubRepoID, f, k.env.Now)
		if _, err := k.t.Store.UpsertSecurityFinding(ctx, row); err != nil {
			errs = append(errs, fmt.Errorf("storing a %s finding: %w", source, err))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if _, err := k.t.Store.MarkMissingSourceFindingsFixed(ctx, k.t.HubRepoID, string(kind), source, present, k.env.Now); err != nil {
		return fmt.Errorf("resolving %s findings: %w", source, err)
	}
	return nil
}

// finalizeFinding scrubs, fingerprints, validates and asserts f clean.
func finalizeFinding(f security.Finding) (security.Finding, error) {
	if f.Status == "" {
		f.Status = security.StatusOpen
	}
	f = security.ScrubFinding(f)
	f.Fingerprint = security.Fingerprint(f)
	if err := f.Validate(); err != nil {
		return security.Finding{}, err
	}
	if err := security.AssertFindingClean(f); err != nil {
		return security.Finding{}, err
	}
	return f, nil
}

func dependabotFinding(repo string, a supervisorforge.DependabotAlert) security.Finding {
	title := a.Title
	if strings.TrimSpace(title) == "" {
		title = "Dependabot alert #" + strconv.Itoa(a.Number)
	}
	return security.Finding{
		Repo: repo, Kind: security.KindCVE, Source: SecuritySourceDependabot,
		ExternalID: "dependabot:" + strconv.Itoa(a.Number), Severity: githubSeverity(a.Severity),
		Title: title, AdvisoryID: a.AdvisoryID, PackageName: a.PackageName, Ecosystem: a.Ecosystem,
		FixedVersion: a.FixedVersion, FilePath: a.ManifestPath,
	}
}

func secretScanningFinding(repo string, a supervisorforge.SecretScanningAlert) security.Finding {
	name := a.SecretTypeDisplayName
	if strings.TrimSpace(name) == "" {
		name = a.SecretType
	}
	f := security.Finding{
		Repo: repo, Kind: security.KindSecretLeak, Source: SecuritySourceSecretScanning,
		ExternalID: "secret-scanning:" + strconv.Itoa(a.Number), Severity: security.SeverityCritical,
		Title: "Leaked " + name, SecretType: a.SecretType,
	}
	for _, l := range a.Locations {
		if l.Path == "" {
			continue
		}
		f.FilePath, f.LineNumber, f.CommitSHA = l.Path, l.StartLine, l.CommitSHA
		break
	}
	return f
}

// githubSeverity maps a GitHub advisory severity onto the finding enum.
func githubSeverity(s string) security.Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "critical":
		return security.SeverityCritical
	case "high":
		return security.SeverityHigh
	case "medium", "moderate":
		return security.SeverityMedium
	case "low":
		return security.SeverityLow
	}
	return security.SeverityInfo
}

func storeFinding(hubRepoID string, f security.Finding, now time.Time) hubstore.SecurityFinding {
	return hubstore.SecurityFinding{
		HubRepoID: hubRepoID, Fingerprint: f.Fingerprint, Kind: string(f.Kind), Source: f.Source,
		ExternalID: f.ExternalID, Severity: string(f.Severity), Status: string(f.Status), Title: f.Title,
		AdvisoryID: f.AdvisoryID, PackageName: f.PackageName, Ecosystem: f.Ecosystem,
		InstalledVersion: f.InstalledVersion, FixedVersion: f.FixedVersion, FilePath: f.FilePath,
		LineNumber: f.LineNumber, CommitSHA: f.CommitSHA, RuleID: f.RuleID, SecretType: f.SecretType,
		FirstSeenAt: now, LastSeenAt: now,
	}
}

func modelFinding(row hubstore.SecurityFinding) security.Finding {
	return security.Finding{
		Repo: row.HubRepoID, Fingerprint: row.Fingerprint, Kind: security.Kind(row.Kind), Source: row.Source,
		ExternalID: row.ExternalID, Severity: security.Severity(row.Severity), Status: security.Status(row.Status),
		Title: row.Title, AdvisoryID: row.AdvisoryID, PackageName: row.PackageName, Ecosystem: row.Ecosystem,
		InstalledVersion: row.InstalledVersion, FixedVersion: row.FixedVersion, FilePath: row.FilePath,
		LineNumber: row.LineNumber, CommitSHA: row.CommitSHA, RuleID: row.RuleID, SecretType: row.SecretType,
	}
}

// activeFindings lists the repo's findings of kind in open, triaged or
// pr_linked status, most severe and then oldest first, so they get a capped
// bead first.
func (k *securityTick) activeFindings(ctx context.Context, kind security.Kind) ([]hubstore.SecurityFinding, error) {
	rows, err := k.t.Store.ListSecurityFindings(ctx, hubstore.SecurityFindingFilter{HubRepoID: k.t.HubRepoID, Kind: string(kind)})
	if err != nil {
		return nil, fmt.Errorf("listing %s findings: %w", kind, err)
	}
	var out []hubstore.SecurityFinding
	for _, r := range rows {
		switch security.Status(r.Status) {
		case security.StatusOpen, security.StatusTriaged, security.StatusPRLinked:
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b hubstore.SecurityFinding) int {
		if c := security.Severity(b.Severity).Rank() - security.Severity(a.Severity).Rank(); c != 0 {
			return c
		}
		if c := a.FirstSeenAt.Compare(b.FirstSeenAt); c != 0 {
			return c
		}
		return strings.Compare(a.Fingerprint, b.Fingerprint)
	})
	return out, nil
}

// update persists a triage change of row without refreshing its sighting.
func (k *securityTick) update(ctx context.Context, row hubstore.SecurityFinding, status security.Status, beadID string, pr int, rotationID string) error {
	if row.Status == string(status) && (beadID == "" || beadID == row.BeadID) &&
		(pr == 0 || pr == row.PRNumber) && (rotationID == "" || rotationID == row.RotationID) {
		return nil
	}
	row.Status, row.BeadID, row.PRNumber, row.RotationID = string(status), beadID, pr, rotationID
	if _, err := k.t.Store.UpsertSecurityFinding(ctx, row); err != nil {
		return fmt.Errorf("updating finding %s: %w", row.Fingerprint, err)
	}
	return nil
}

// ---- beads --------------------------------------------------------------------

func (k *securityTick) beadWithLabel(label string) (SecurityBead, bool) {
	for _, b := range k.beads {
		if slices.Contains(b.Labels, label) {
			return b, true
		}
	}
	return SecurityBead{}, false
}

func (k *securityTick) countBeads(label string) int {
	n := 0
	for _, b := range k.beads {
		if slices.Contains(b.Labels, label) {
			n++
		}
	}
	return n
}

func (k *securityTick) fileBead(ctx context.Context, spec FixBeadSpec) (string, error) {
	id, err := k.flow.Beads.FileSecurityBead(ctx, k.t.RepoRoot, spec)
	if err != nil {
		return "", err
	}
	k.beads = append(k.beads, SecurityBead{ID: id, Title: spec.Title, Labels: slices.Clone(spec.Labels)})
	return id, nil
}

func (k *securityTick) wake(kind string, sev WakeSeverity, target, summary string, facts map[string]any) {
	if facts == nil {
		facts = map[string]any{}
	}
	k.wakes = append(k.wakes, WakeException{
		Flow: SecurityFlowName, Kind: kind, Severity: sev, Repo: k.t.RepoRoot, Target: target,
		Summary: summary, Facts: facts,
		DedupKey: strings.Join([]string{SecurityFlowName, k.t.RepoRoot, kind, target}, "|"),
	})
}

// ---- 2. CVE triage --------------------------------------------------------------

// triageCVEs runs every active high+ CVE through security.Triage against the
// open dependency-bot PRs: fast-track, approval card, await, bead or defer.
func (k *securityTick) triageCVEs(ctx context.Context) error {
	sec := k.t.Security
	floor := security.Severity(sec.MinSeverity)
	rows, err := k.activeFindings(ctx, security.KindCVE)
	if err != nil {
		return err
	}
	var due []hubstore.SecurityFinding
	for _, r := range rows {
		if security.Severity(r.Severity).AtLeast(floor) {
			due = append(due, r)
		}
	}
	if len(due) == 0 {
		k.withdrawStaleCVECards(ctx, map[string]bool{})
		return nil
	}
	prs, err := k.dependencyPRs(ctx)
	if err != nil {
		return fmt.Errorf("listing dependency PRs: %w", err)
	}
	policy := security.Policy{MinSeverity: floor, MaxOpenBeads: sec.MaxOpenBeads, MergeMethod: sec.MergeMethod}
	keep := map[string]bool{}
	// merged holds the fix PRs fast-tracked this tick: several CVEs can
	// correlate to one PR, which must be merged once.
	merged := map[int]bool{}
	var errs []error
	for _, row := range due {
		if err := k.triageCVE(ctx, row, prs, policy, keep, merged); err != nil {
			errs = append(errs, err)
		}
	}
	k.withdrawStaleCVECards(ctx, keep)
	return errors.Join(errs...)
}

func (k *securityTick) triageCVE(ctx context.Context, row hubstore.SecurityFinding, prs []security.PullRequest, policy security.Policy, keep map[string]bool, merged map[int]bool) error {
	f := modelFinding(row)
	fp := row.Fingerprint
	if row.Status == string(security.StatusPRLinked) && row.PRNumber > 0 &&
		!slices.ContainsFunc(prs, func(pr security.PullRequest) bool { return pr.Number == row.PRNumber }) {
		// The linked fix PR merged or closed. Give the alert one poll to
		// resolve before re-triaging, so a just-merged fix files no bead.
		return k.update(ctx, row, security.StatusTriaged, "", 0, "")
	}
	var hits []string
	if row.FilePath != "" {
		if why := sensitivePath(row.FilePath, k.t.Guardrails.NeverUnattended); why != "" {
			hits = append(hits, why)
		}
	}
	// A finding filed once stays deduplicated against its bead, open or
	// closed: closing the bead without fixing the alert does not re-file it.
	_, exists := k.beadWithLabel(security.FingerprintLabel(fp))
	exists = exists || row.BeadID != ""
	d := security.Triage(f, prs, policy, security.Context{
		OpenCVEBeads: k.countBeads(SecurityCVELabel), BeadExists: exists, NeverUnattendedHits: hits,
	})
	switch d.Action {
	case security.ActionFastTrack:
		if merged[d.PRNumber] {
			return k.update(ctx, row, security.StatusPRLinked, "", d.PRNumber, "")
		}
		if i := slices.IndexFunc(prs, func(pr security.PullRequest) bool { return pr.Number == d.PRNumber }); i >= 0 && k.t.releaseOwnerBlocksMerge(prs[i]) {
			logf(k.env, "security: not fast-tracking PR #%d for %s: an admin owns the release", d.PRNumber, fp)
			return nil
		}
		if err := k.t.Forge.MergePR(ctx, k.t.RepoRoot, d.PRNumber, d.HeadSHA, supervisorforge.MergeMethod(d.MergeMethod)); err != nil {
			return fmt.Errorf("fast-tracking PR #%d for %s: %w", d.PRNumber, fp, err)
		}
		merged[d.PRNumber] = true
		logf(k.env, "security: merged fix PR #%d at %s for %s", d.PRNumber, d.HeadSHA, fp)
		return k.update(ctx, row, security.StatusPRLinked, "", d.PRNumber, "")
	case security.ActionApprovalCard:
		id := security.SecurityCVEMergeCardID(k.t.RepoRoot, d.PRNumber, d.HeadSHA)
		keep[id] = true
		if k.cveCardStatus(ctx, id) == hubstore.ApprovalRejected {
			return k.update(ctx, row, security.StatusPRLinked, "", d.PRNumber, "")
		}
		k.ensureCVECard(ctx, id, *d.Approval)
		target := "#" + strconv.Itoa(d.PRNumber)
		k.wake(SecurityWakeCVEApproval, WakeApproval, target,
			fmt.Sprintf("Fix PR #%d for %s %s needs a merge approval (%s)", d.PRNumber, row.Severity, firstOf(row.AdvisoryID, fp), d.Reason),
			map[string]any{"fingerprint": fp, "head_sha": d.HeadSHA, "gate": d.Approval.Gate, "approval_id": id})
		k.wakes[len(k.wakes)-1].DedupKey += "|" + d.HeadSHA
		return k.update(ctx, row, security.StatusPRLinked, "", d.PRNumber, "")
	case security.ActionAwaitPR:
		return k.update(ctx, row, security.StatusPRLinked, "", d.PRNumber, "")
	case security.ActionFileBead:
		return k.fileCVEBead(ctx, row, *d.Bead)
	}
	return nil
}

func (k *securityTick) fileCVEBead(ctx context.Context, row hubstore.SecurityFinding, b security.BeadSpec) error {
	fp := row.Fingerprint
	if k.flow.Beads == nil {
		k.wake(SecurityWakeCVEUnfiled, WakeEscalate, fp,
			fmt.Sprintf("%s %s has no healthy fix PR and no security bead filer is configured", row.Severity, firstOf(row.AdvisoryID, fp)),
			map[string]any{"fingerprint": fp, "package": row.PackageName})
		return nil
	}
	if !k.beadsLoaded {
		return nil
	}
	id, err := k.fileBead(ctx, FixBeadSpec{Title: b.Title, Description: b.Description, Labels: b.Labels, Type: b.Type, Priority: b.Priority})
	if err != nil {
		return fmt.Errorf("filing the security-cve bead for %s: %w", fp, err)
	}
	if b.NeedsHuman {
		k.wake(SecurityWakeCVENeedsHuman, WakeEscalate, id,
			fmt.Sprintf("Filed needs-human security-cve bead %s: the fix touches a never_unattended area", id),
			map[string]any{"fingerprint": fp, "bead": id})
	} else if k.env.Relay != nil && b.DrainMode == security.DrainModeAuto {
		reason := scrubReason("security: " + firstOf(row.AdvisoryID, fp) + " in " + firstOf(row.PackageName, "dependency"))
		if err := k.env.Relay.DrainAdd(ctx, k.t.ClientID, id, reason); err != nil {
			logf(k.env, "security: admitting %s: %v", id, err)
		}
	}
	return k.update(ctx, row, security.StatusTriaged, id, 0, "")
}

// dependencyPRs lists the open Renovate/Dependabot PRs as correlation input.
// Without a forge (webhook-only mode) there is nothing to correlate, so CVEs
// fall through to deduplicated beads.
func (k *securityTick) dependencyPRs(ctx context.Context) ([]security.PullRequest, error) {
	if k.t.Forge == nil {
		return nil, nil
	}
	open, err := k.t.Forge.ListOpenPRs(ctx, k.t.RepoRoot, nil, nil)
	if err != nil {
		return nil, err
	}
	var out []security.PullRequest
	for _, pr := range open {
		if !security.IsDependencyBot(pr.Author) {
			continue
		}
		var hits []string
		if tok := NeverUnattendedLabelToken(pr.Labels, UnattendedGuardedLabels); tok != "" {
			hits = append(hits, "label "+tok)
		}
		files, err := k.t.Forge.PRFiles(ctx, k.t.RepoRoot, pr.Number)
		if err != nil {
			return nil, err
		}
		if why, _ := guardrailHit(pr, files, k.t.Guardrails); why != "" {
			hits = append(hits, why)
		}
		major, _ := classifyMajor(pr)
		ci := security.CIPending
		switch pr.ChecksState {
		case "SUCCESS", "":
			ci = security.CISuccess
		case "FAILURE":
			ci = security.CIFailure
		}
		trainAllowed := !k.t.ReleaseHold
		if trainAllowed && k.t.TrainMode != "" {
			class := releasetrain.ClassifyPR(releasetrain.PRInput{
				Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels,
			})
			trainAllowed, _ = releasetrain.AllowsMerge(releasetrain.Mode(k.t.TrainMode), k.t.ReleaseHold, class)
		}
		out = append(out, security.PullRequest{
			Number: pr.Number, HeadSHA: pr.HeadSHA, Title: pr.Title, Body: pr.Body, HeadRef: pr.HeadRef,
			Author: pr.Author, URL: pr.URL, Draft: pr.Draft, CI: ci,
			Mergeable:     pr.Mergeable == "MERGEABLE" && pr.MergeStateStatus == "CLEAN",
			Conflicting:   pr.Mergeable == "CONFLICTING",
			Major:         major,
			GuardrailHits: hits, ReleaseTrainAllowed: trainAllowed,
		})
	}
	return out, nil
}

type securityApprovalStatusReader interface {
	CardStatus(ctx context.Context, id string) (string, error)
}

type securityApprovalReader interface {
	GetApproval(ctx context.Context, approvalID string) (hubstore.Approval, error)
}

type securityApprovalStateReader interface {
	CardState(ctx context.Context, id string) (status string, resolvedAt time.Time, err error)
}

func (k *securityTick) canInspectApprovalCards() bool {
	if _, ok := k.t.Store.(securityApprovalReader); ok {
		return true
	}
	if _, ok := k.flow.Approvals.(securityApprovalStateReader); ok {
		return true
	}
	if _, ok := k.flow.Approvals.(securityApprovalStatusReader); ok {
		return true
	}
	return false
}

func (k *securityTick) approvalCardState(ctx context.Context, id string) (string, time.Time, error) {
	if id == "" {
		return "", time.Time{}, nil
	}
	if sr, ok := k.t.Store.(securityApprovalReader); ok {
		a, err := sr.GetApproval(ctx, id)
		if err == nil {
			var resolved time.Time
			if a.ResolvedAt != nil {
				resolved = *a.ResolvedAt
			}
			return a.Status, resolved, nil
		}
		if !errors.Is(err, hubstore.ErrApprovalNotFound) && !errors.Is(err, hubstore.ErrNotFound) {
			return "", time.Time{}, err
		}
	}
	if r, ok := k.flow.Approvals.(securityApprovalStateReader); ok {
		return r.CardState(ctx, id)
	}
	if r, ok := k.flow.Approvals.(securityApprovalStatusReader); ok {
		status, err := r.CardStatus(ctx, id)
		return status, time.Time{}, err
	}
	return "", time.Time{}, nil
}

func (k *securityTick) cveCardStatus(ctx context.Context, id string) string {
	status, _, err := k.approvalCardState(ctx, id)
	if err != nil {
		logf(k.env, "security: reading approval card %s: %v", id, err)
		return ""
	}
	return status
}

func (k *securityTick) ensureCVECard(ctx context.Context, id string, d security.SecurityCVEMergeApprovalDetails) {
	if k.flow.Approvals == nil {
		return
	}
	d.Repo = k.t.RepoRoot
	raw, err := d.JSON()
	if err != nil {
		logf(k.env, "security: encoding approval card %s: %v", id, err)
		return
	}
	card := SecurityApprovalCard{
		ID: id, Kind: security.SecurityCVEMergeApprovalKind, Repo: k.t.RepoRoot,
		TargetRef: "#" + strconv.Itoa(d.PRNumber),
		Summary: Scrub(fmt.Sprintf("Merge fix PR #%d for %s %s (%s): %s", d.PRNumber, d.Severity,
			firstOf(d.AdvisoryID, d.Fingerprint), d.Gate, d.Title), 240),
		Details: raw,
	}
	if err := k.flow.Approvals.EnsureCard(ctx, card); err != nil {
		logf(k.env, "security: ensuring approval card %s: %v", id, err)
	}
}

func (k *securityTick) withdrawStaleCVECards(ctx context.Context, keep map[string]bool) {
	if k.flow.Approvals == nil {
		return
	}
	if err := k.flow.Approvals.WithdrawStale(ctx, k.t.RepoRoot, security.SecurityCVEMergeApprovalKind, keep); err != nil {
		logf(k.env, "security: withdrawing stale security-cve-merge cards: %v", err)
	}
}

// ---- 3. secret-leak containment ------------------------------------------------

// containLeaks files one P0 needs-human security-secret-leak bead per active
// leak (never drained, no deploy hold), triggers the matching rotation rule
// once, and wakes urgently on every tick until the leak is contained or
// fixed. Nothing it emits carries more than the leak's coordinates.
func (k *securityTick) containLeaks(ctx context.Context) error {
	rows, err := k.activeFindings(ctx, security.KindSecretLeak)
	if err != nil {
		return err
	}
	var errs []error
	for _, row := range rows {
		if err := k.containLeak(ctx, row); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (k *securityTick) containLeak(ctx context.Context, row hubstore.SecurityFinding) error {
	fp := row.Fingerprint
	beadID := row.BeadID
	if b, ok := k.beadWithLabel(security.FingerprintLabel(fp)); ok {
		beadID = b.ID
	} else if beadID == "" && k.flow.Beads != nil && k.beadsLoaded {
		id, err := k.fileBead(ctx, leakBeadSpec(row))
		if err != nil {
			return fmt.Errorf("filing the secret-leak bead for %s: %w", fp, err)
		}
		beadID = id
	}
	status := security.StatusTriaged
	if beadID == "" {
		status = security.Status(row.Status)
	}
	rotationID := row.RotationID
	if rotationID == "" {
		if rule, ok := matchLeakRule(k.t.Rules, row); ok {
			id, contained, err := k.rotate(ctx, rule, security.RotationTriggerSecretLeak, row)
			if err != nil {
				return err
			}
			rotationID = id
			if contained {
				status = security.StatusContained
			}
		}
	}
	if err := k.update(ctx, row, status, beadID, 0, rotationID); err != nil {
		return err
	}
	if status == security.StatusContained {
		return nil
	}
	secretType := security.NormalizeSecretType(row.SecretType) // a legacy raw row never echoes
	facts := map[string]any{
		"fingerprint": fp, "secret_type": secretType, "file_path": row.FilePath,
		"line": row.LineNumber, "commit": row.CommitSHA, "priority": 0, "urgent": true,
		FactAtRisk: []string{AtRiskSecurity},
		FactImpact: fmt.Sprintf("The leaked %s credential stays usable by anyone who saw it until it is revoked", firstOf(secretType, "secret")),
	}
	if beadID != "" {
		facts["bead"] = beadID
	}
	if rotationID != "" {
		facts["rotation_id"] = rotationID
	}
	k.wake(SecurityWakeSecretLeak, WakeEscalate, fp,
		fmt.Sprintf("URGENT: leaked %s credential at %s; revoke or rotate it now (needs-human)", firstOf(secretType, "secret"), leakLocation(row)),
		facts)
	return nil
}

func leakLocation(row hubstore.SecurityFinding) string {
	if row.FilePath == "" {
		return "an unknown location"
	}
	if row.LineNumber > 0 {
		return row.FilePath + ":" + strconv.Itoa(row.LineNumber)
	}
	return row.FilePath
}

func leakBeadSpec(row hubstore.SecurityFinding) FixBeadSpec {
	// A legacy row may hold a raw producer type; only the vocabulary name
	// reaches bead text.
	kind := firstOf(security.NormalizeSecretType(row.SecretType), "secret")
	lines := []string{
		"Security finding " + row.Fingerprint + " (" + row.Severity + "): a " + kind + " credential leaked.",
		"Location: " + leakLocation(row),
	}
	if row.CommitSHA != "" {
		lines = append(lines, "Commit: "+row.CommitSHA)
	}
	lines = append(lines, "Source: "+row.Source,
		"Lotan itself never rewrites git history or sets deploy_hold. Human steps, in order:",
		"1. Rotate or revoke the credential at its issuer, then verify nothing still uses the old value.",
		"2. If the value must leave git history, purge it (git filter-repo or BFG) with a coordinated force-push, then resolve the scanner alert.",
		"3. Audit the issuer's access logs for the exposure window, from the leaking commit until revocation.",
		"The secret value is never recorded here.")
	return FixBeadSpec{
		Title:       security.ScrubLine("Contain leaked "+kind+" credential in "+firstOf(row.FilePath, "repository"), security.MaxTitleBytes),
		Description: security.ScrubText(strings.Join(lines, "\n"), 4*security.MaxFieldBytes),
		Labels:      []string{SecuritySecretLeakLabel, security.FingerprintLabel(row.Fingerprint), security.NeedsHumanLabel},
		Type:        "bug",
		Priority:    0,
	}
}

// matchLeakRule finds the first rule (by name) whose secret types or path
// globs match the leak. A secret_types entry matches the leak's rule id
// verbatim (case-insensitive), or its secret type when both normalise to the
// same vocabulary name; an entry outside the vocabulary normalises to
// "generic", which never matches by type, so it matches only a rule id.
func matchLeakRule(rules []SecurityRotationRule, row hubstore.SecurityFinding) (SecurityRotationRule, bool) {
	sorted := slices.Clone(rules)
	slices.SortFunc(sorted, func(a, b SecurityRotationRule) int { return strings.Compare(a.Name, b.Name) })
	for _, r := range sorted {
		for _, t := range r.SecretTypes {
			if t == "" {
				continue
			}
			if row.RuleID != "" && strings.EqualFold(t, row.RuleID) {
				return r, true
			}
			if n := security.NormalizeSecretType(t); n != "" && n != security.SecretTypeGeneric && n == security.NormalizeSecretType(row.SecretType) {
				return r, true
			}
		}
		if row.FilePath == "" {
			continue
		}
		for _, g := range r.Paths {
			if ok, _ := path.Match(g, row.FilePath); ok {
				return r, true
			}
		}
	}
	return SecurityRotationRule{}, false
}

// ---- 4. rotations ------------------------------------------------------------------

// rotate runs rule for trigger: an auto_rotate rule runs at once unless its
// cooldown has not elapsed (the breaker records cooldown_blocked), any other
// rule gets a pending_approval record and a security-rotate card. It returns
// the rotation id and whether the rotation succeeded.
func (k *securityTick) rotate(ctx context.Context, rule SecurityRotationRule, trigger string, leak hubstore.SecurityFinding) (string, bool, error) {
	history, err := k.t.Store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: k.t.HubRepoID, RuleName: rule.Name})
	if err != nil {
		return "", false, fmt.Errorf("listing rotations of %s: %w", rule.Name, err)
	}
	gated := !rule.AutoRotate || k.flow.Rotator == nil
	// A leak rotates once per finding. A gated schedule gets one card per
	// cycle (a rejected card is not re-raised until a rotation succeeds, while
	// a failed or cooldown-blocked approved rotation can be retried with a
	// fresh card after rotation_cooldown elapses from the last executed run);
	// an automatic scheduled run gets a fresh record per attempt.
	key := leak.FindingID
	if trigger == security.RotationTriggerScheduled {
		since := lastSucceeded(history)
		if gated {
			if hasRejectedScheduledSince(history, since) {
				return "", false, nil
			}
			cooldown := rule.Cooldown
			if cooldown <= 0 {
				cooldown = time.Hour
			}
			if lastRun := lastRan(history); !lastRun.IsZero() && k.env.Now.Sub(lastRun) < cooldown &&
				hasRetryableScheduledSince(history, since) {
				return "", false, nil
			}
		}
		key = "since:" + since.UTC().Format(time.RFC3339Nano)
		if !gated {
			key += "|at:" + k.env.Now.UTC().Format(time.RFC3339Nano)
		} else if latest, ok := latestRetryableScheduledSince(history, since); ok {
			key += "|after:" + latest.RotationID
		}
	}
	rotationID := "rot-" + shortHash(k.t.HubRepoID+"\x00"+rule.Name+"\x00"+trigger+"\x00"+key)
	existingRow := func(id string) (hubstore.SecurityRotation, bool) {
		for _, r := range history {
			if r.RotationID == id {
				return r, true
			}
		}
		return hubstore.SecurityRotation{}, false
	}
	needFreshID := false
	if gated {
		if existing, ok := existingRow(rotationID); ok {
			if trigger != security.RotationTriggerScheduled ||
				existing.Status == security.RotationPendingApproval ||
				existing.Status == security.RotationRunning ||
				existing.Status == security.RotationRejected {
				return rotationID, false, nil
			}
			needFreshID = true
		}
	}
	rec := hubstore.SecurityRotation{
		RotationID: rotationID, HubRepoID: k.t.HubRepoID, RuleName: rule.Name, TriggerKind: trigger,
		FindingID: leak.FindingID, Backend: rule.Backend, TargetRef: rule.TargetRef,
		Actor: "supervisor:" + SecurityFlowName, StartedAt: k.env.Now,
	}
	if gated {
		if k.flow.Approvals == nil {
			return "", false, nil
		}
		cardID := SecurityRotateCardID(rotationID)
		if !needFreshID {
			if status, _, serr := k.approvalCardState(ctx, cardID); serr == nil {
				switch status {
				case hubstore.ApprovalRejected:
					return rotationID, false, nil
				case hubstore.ApprovalApproved, hubstore.ApprovalWithdrawn:
					needFreshID = true
					logf(k.env, "security: rotation card %s for %s already %s; deriving fresh rotation id", cardID, rule.Name, status)
				}
			}
		} else {
			logf(k.env, "security: rotation id %s for %s collides with terminal row; deriving fresh rotation id", rotationID, rule.Name)
		}
		if needFreshID {
			// Avoid silently wedging on a colliding terminal row or card ID:
			// derive a fresh rotation/card ID bound to the current tick.
			for attempt := 0; ; attempt++ {
				candKey := key + "|at:" + k.env.Now.UTC().Format(time.RFC3339Nano)
				if attempt > 0 {
					candKey += "|" + strconv.Itoa(attempt)
				}
				candRot := "rot-" + shortHash(k.t.HubRepoID+"\x00"+rule.Name+"\x00"+trigger+"\x00"+candKey)
				if _, exists := existingRow(candRot); exists {
					continue
				}
				candCard := SecurityRotateCardID(candRot)
				st, _, cerr := k.approvalCardState(ctx, candCard)
				if cerr != nil || st == "" || st == hubstore.ApprovalPending {
					rotationID = candRot
					cardID = candCard
					break
				}
			}
		}
		rec.RotationID = rotationID
		rec.Status = security.RotationPendingApproval
		rec.ApprovalID = cardID
		if _, err := k.t.Store.UpsertSecurityRotation(ctx, rec); err != nil {
			return "", false, fmt.Errorf("recording rotation %s: %w", rotationID, err)
		}
		details := SecurityRotateApprovalDetails{
			Repo: k.t.RepoRoot, HubRepoID: k.t.HubRepoID, Rule: rule.Name, RotationID: rotationID,
			Trigger: trigger, Backend: rule.Backend, TargetRef: rule.TargetRef, FindingID: leak.FindingID,
			SecretType: leak.SecretType, FilePath: leak.FilePath,
		}
		raw, _ := json.Marshal(details)
		card := SecurityApprovalCard{
			ID: rec.ApprovalID, Kind: SecurityRotateApprovalKind, Repo: k.t.RepoRoot, TargetRef: rule.Name,
			Summary: Scrub(fmt.Sprintf("Rotate %s (%s, %s)", rule.Name, rule.Backend, trigger), 240), Details: string(raw),
		}
		if err := k.flow.Approvals.EnsureCard(ctx, card); err != nil {
			return "", false, fmt.Errorf("ensuring approval card %s: %w", card.ID, err)
		}
		k.wake(SecurityWakeRotateApproval, WakeApproval, rule.Name,
			fmt.Sprintf("Credential rotation %s (%s) awaits an admin approval", rule.Name, trigger),
			map[string]any{"rotation_id": rotationID, "approval_id": card.ID, "trigger": trigger})
		return rotationID, false, nil
	}
	lastRun := lastRan(history)
	cooldown := rule.Cooldown
	if cooldown <= 0 {
		cooldown = time.Hour
	}
	if !lastRun.IsZero() && k.env.Now.Sub(lastRun) < cooldown {
		rec.Status = security.RotationCooldownBlocked
		done := k.env.Now
		rec.CompletedAt = &done
		if _, err := k.t.Store.UpsertSecurityRotation(ctx, rec); err != nil {
			return "", false, fmt.Errorf("recording rotation %s: %w", rotationID, err)
		}
		return rotationID, false, nil
	}
	rec.Status = security.RotationRunning
	if _, err := k.t.Store.UpsertSecurityRotation(ctx, rec); err != nil {
		return "", false, fmt.Errorf("recording rotation %s: %w", rotationID, err)
	}
	out, rerr := k.flow.Rotator.Rotate(ctx, SecurityRotationRequest{
		Rule: rule, RepoRoot: k.t.RepoRoot, HubRepoID: k.t.HubRepoID, Trigger: trigger,
		FindingID: leak.FindingID, RotationID: rotationID, LastRun: lastRun,
	})
	if out.Status == "" {
		out.Status = security.RotationSucceeded
		if rerr != nil {
			out.Status = security.RotationFailed
		}
	}
	if rerr != nil && out.Error == "" {
		out.Error = rerr.Error()
	}
	done := k.env.Now
	rec.Status, rec.VerifyPassed, rec.CompletedAt = out.Status, out.VerifyPassed, &done
	rec.ErrorMessage = security.ScrubText(out.Error, security.MaxFieldBytes)
	if _, err := k.t.Store.UpsertSecurityRotation(ctx, rec); err != nil {
		return "", false, fmt.Errorf("recording rotation %s: %w", rotationID, err)
	}
	if out.Status == security.RotationFailed {
		facts := map[string]any{"rotation_id": rotationID, "trigger": trigger}
		summary := fmt.Sprintf("automatic rotation %s (%s) failed; needs-human", rule.Name, trigger)
		if atRisk, impact := rotationFailureRisk(trigger, out); len(atRisk) > 0 {
			facts["urgent"], facts["priority"] = true, 0
			facts[FactAtRisk], facts[FactImpact] = atRisk, impact
			summary = "URGENT: " + summary
		}
		k.wake(SecurityWakeRotationFailed, WakeEscalate, rule.Name, summary, facts)
	}
	return rotationID, out.Status == security.RotationSucceeded, nil
}

// rotationFailureRisk is what a failed rotation puts at risk, and why: security
// when a leak triggered it (the leaked credential may still work), production
// when the credential changed but was not verified (its users may be locked
// out). It is empty when a scheduled rotation failed with the old credential
// still in use or the new one verified: real, but not urgent.
func rotationFailureRisk(trigger string, out SecurityRotationOutcome) (atRisk []string, impact string) {
	var why []string
	if trigger == security.RotationTriggerSecretLeak {
		atRisk = append(atRisk, AtRiskSecurity)
		why = append(why, "the leaked credential may still be valid")
	}
	if out.Rotated && (out.VerifyPassed == nil || !*out.VerifyPassed) {
		atRisk = append(atRisk, AtRiskProduction)
		why = append(why, "the new credential is not verified, so its users may be locked out")
	}
	return atRisk, strings.Join(why, "; ")
}

// scheduledRotations runs every rule whose rotate_interval has elapsed since
// its last successful rotation, unless one is already pending or running.
func (k *securityTick) scheduledRotations(ctx context.Context) error {
	if k.flow.Rotator == nil && k.flow.Approvals == nil {
		return nil
	}
	var errs []error
	for _, rule := range k.t.Rules {
		if rule.RotateInterval <= 0 {
			continue
		}
		history, err := k.t.Store.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{HubRepoID: k.t.HubRepoID, RuleName: rule.Name})
		if err != nil {
			errs = append(errs, fmt.Errorf("listing rotations of %s: %w", rule.Name, err))
			continue
		}
		if err := k.expireStaleRotations(ctx, rule.Name, history); err != nil {
			errs = append(errs, err)
		}
		if slices.ContainsFunc(history, func(r hubstore.SecurityRotation) bool {
			return r.Status == security.RotationPendingApproval || r.Status == security.RotationRunning
		}) {
			continue
		}
		if last := lastSucceeded(history); !last.IsZero() && k.env.Now.Sub(last) < rule.RotateInterval {
			continue
		}
		if !rule.AutoRotate || k.flow.Rotator == nil {
			if _, _, err := k.rotate(ctx, rule, security.RotationTriggerScheduled, hubstore.SecurityFinding{}); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		// The cooldown breaker: a scheduled run never fires inside the
		// cooldown of the rule's last run; it waits for a later tick.
		cooldown := rule.Cooldown
		if cooldown <= 0 {
			cooldown = time.Hour
		}
		if last := lastRan(history); !last.IsZero() && k.env.Now.Sub(last) < cooldown {
			continue
		}
		if _, _, err := k.rotate(ctx, rule, security.RotationTriggerScheduled, hubstore.SecurityFinding{}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// expireStaleRotations recovers non-terminal rotation rows left behind by a
// hub restart or disconnect: running rows older than staleRunningRotationAge
// are marked failed, and pending_approval rows whose approval card was already
// decided (rejected, withdrawn, or approved for at least staleRunningRotationAge
// without completing) or is missing after staleRunningRotationAge are
// reconciled so scheduledRotations can resume.
func (k *securityTick) expireStaleRotations(ctx context.Context, ruleName string, history []hubstore.SecurityRotation) error {
	var errs []error
	for i := range history {
		switch history[i].Status {
		case security.RotationRunning:
			if history[i].StartedAt.IsZero() || k.env.Now.Sub(history[i].StartedAt) < staleRunningRotationAge {
				continue
			}
			rec := history[i]
			done := k.env.Now
			rec.Status = security.RotationFailed
			rec.CompletedAt = &done
			if rec.ErrorMessage == "" {
				rec.ErrorMessage = "rotation interrupted before completion (stale running state recovered)"
			}
			saved, err := k.t.Store.UpsertSecurityRotation(ctx, rec)
			if err != nil {
				errs = append(errs, fmt.Errorf("recovering stale rotation %s of %s: %w", rec.RotationID, ruleName, err))
				continue
			}
			history[i] = saved
			logf(k.env, "security: marked stale running rotation %s for %s failed after %s", rec.RotationID, ruleName, k.env.Now.Sub(rec.StartedAt).Round(time.Second))
		case security.RotationPendingApproval:
			cardID := history[i].ApprovalID
			if cardID == "" {
				cardID = SecurityRotateCardID(history[i].RotationID)
			}
			cardStatus, resolvedAt, err := k.approvalCardState(ctx, cardID)
			if err != nil {
				logf(k.env, "security: reading approval card %s for %s: %v", cardID, ruleName, err)
				continue
			}
			rec := history[i]
			done := k.env.Now
			switch cardStatus {
			case hubstore.ApprovalRejected:
				if !resolvedAt.IsZero() {
					done = resolvedAt
				}
				rec.Status = security.RotationRejected
				rec.CompletedAt = &done
			case hubstore.ApprovalWithdrawn:
				if !resolvedAt.IsZero() {
					done = resolvedAt
				}
				rec.Status = security.RotationFailed
				rec.CompletedAt = &done
				if rec.ErrorMessage == "" {
					rec.ErrorMessage = "approval card withdrawn"
				}
			case hubstore.ApprovalApproved:
				ref := resolvedAt
				if ref.IsZero() {
					ref = rec.StartedAt
				}
				if ref.IsZero() || k.env.Now.Sub(ref) < staleRunningRotationAge {
					continue
				}
				rec.Status = security.RotationFailed
				rec.CompletedAt = &done
				if rec.ErrorMessage == "" {
					rec.ErrorMessage = "approved rotation interrupted before completion (stale pending_approval state recovered)"
				}
			case "":
				if !k.canInspectApprovalCards() {
					continue
				}
				if rec.StartedAt.IsZero() || k.env.Now.Sub(rec.StartedAt) < staleRunningRotationAge {
					continue
				}
				rec.Status = security.RotationFailed
				rec.CompletedAt = &done
				if rec.ErrorMessage == "" {
					rec.ErrorMessage = "approval card missing (stale pending_approval state recovered)"
				}
			default:
				continue
			}
			saved, err := k.t.Store.UpsertSecurityRotation(ctx, rec)
			if err != nil {
				errs = append(errs, fmt.Errorf("recovering pending_approval rotation %s of %s: %w", rec.RotationID, ruleName, err))
				continue
			}
			history[i] = saved
			logf(k.env, "security: reconciled pending_approval rotation %s for %s to %s (card %s %s)", rec.RotationID, ruleName, rec.Status, cardID, firstOf(cardStatus, "missing"))
		}
	}
	return errors.Join(errs...)
}

func hasRejectedScheduledSince(history []hubstore.SecurityRotation, since time.Time) bool {
	for _, r := range history {
		if r.TriggerKind == security.RotationTriggerScheduled && r.Status == security.RotationRejected &&
			(since.IsZero() || r.StartedAt.After(since)) {
			return true
		}
	}
	return false
}

func hasRetryableScheduledSince(history []hubstore.SecurityRotation, since time.Time) bool {
	for _, r := range history {
		if r.TriggerKind != security.RotationTriggerScheduled {
			continue
		}
		if r.Status != security.RotationCooldownBlocked &&
			(r.Status != security.RotationFailed || rotationNeverExecuted(r)) {
			continue
		}
		if since.IsZero() || r.StartedAt.After(since) {
			return true
		}
	}
	return false
}

func latestRetryableScheduledSince(history []hubstore.SecurityRotation, since time.Time) (hubstore.SecurityRotation, bool) {
	var latest hubstore.SecurityRotation
	found := false
	for _, r := range history {
		if r.TriggerKind != security.RotationTriggerScheduled ||
			(r.Status != security.RotationFailed && r.Status != security.RotationCooldownBlocked) ||
			(!since.IsZero() && !r.StartedAt.After(since)) {
			continue
		}
		if !found || rotationAfter(r, latest) {
			latest = r
			found = true
		}
	}
	return latest, found
}

func rotationAfter(a, b hubstore.SecurityRotation) bool {
	if !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.After(b.StartedAt)
	}
	var ac, bc time.Time
	if a.CompletedAt != nil {
		ac = *a.CompletedAt
	}
	if b.CompletedAt != nil {
		bc = *b.CompletedAt
	}
	if !ac.Equal(bc) {
		return ac.After(bc)
	}
	return a.RotationID > b.RotationID
}

// rotationNeverExecuted reports whether a failed rotation row was recovered
// from pending_approval without ever executing (withdrawn or missing card).
func rotationNeverExecuted(r hubstore.SecurityRotation) bool {
	if r.Status != security.RotationFailed {
		return false
	}
	return r.ErrorMessage == "approval card withdrawn" ||
		r.ErrorMessage == "approval card missing (stale pending_approval state recovered)"
}

// lastSucceeded is when the most recent succeeded rotation started.
func lastSucceeded(history []hubstore.SecurityRotation) time.Time {
	var t time.Time
	for _, r := range history {
		if r.Status == security.RotationSucceeded && r.StartedAt.After(t) {
			t = r.StartedAt
		}
	}
	return t
}

// lastRan is when the rule last actually ran (running, succeeded, or a failed
// attempt that actually executed).
func lastRan(history []hubstore.SecurityRotation) time.Time {
	var t time.Time
	for _, r := range history {
		switch r.Status {
		case security.RotationRunning, security.RotationSucceeded:
			if r.StartedAt.After(t) {
				t = r.StartedAt
			}
		case security.RotationFailed:
			if !rotationNeverExecuted(r) && r.StartedAt.After(t) {
				t = r.StartedAt
			}
		}
	}
	return t
}

// ---- 5. periodic AppSec audit -------------------------------------------------------

// audit files one deduped P2 security-audit bead per interval over the
// default branch's [security_trigger] paths, read from the mirror without a
// checkout. An empty or unmatched trigger records a skipped audit and files
// nothing.
func (k *securityTick) audit(ctx context.Context) error {
	sec := k.t.Security
	if !sec.AuditEnabled || k.flow.Mirror == nil {
		return nil
	}
	if _, open := k.beadWithLabel(SecurityAuditLabel); open {
		return nil
	}
	last, err := k.t.Store.LastSecurityAudit(ctx, k.t.HubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		return fmt.Errorf("reading the last audit: %w", err)
	case k.env.Now.Sub(last.StartedAt) < time.Duration(sec.AuditIntervalDays)*24*time.Hour:
		return nil
	}
	data, head, err := k.flow.Mirror.ReadHeadFile(ctx, k.t.RepoRoot, securityLifecyclePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", securityLifecyclePath, err)
	}
	trigger, err := lifecycleconfig.ParseSecurityTriggerFromTOML(data)
	if err != nil {
		return k.recordAudit(ctx, head, "failed", "", 0, "unreadable [security_trigger]")
	}
	if len(trigger) == 0 {
		return k.recordAudit(ctx, head, "skipped", "", 0, "empty [security_trigger]")
	}
	files, err := k.flow.Mirror.ListHeadFiles(ctx, k.t.RepoRoot, head)
	if err != nil {
		return fmt.Errorf("listing files at %s: %w", headLabel(head), err)
	}
	var matched []string
	for _, f := range files {
		if lifecycleconfig.MatchSecurityTrigger(trigger, f) {
			matched = append(matched, f)
		}
	}
	slices.Sort(matched)
	if len(matched) == 0 {
		return k.recordAudit(ctx, head, "skipped", "", 0, "no path matches [security_trigger]")
	}
	beadID := ""
	if k.flow.Beads != nil {
		if !k.beadsLoaded {
			return nil
		}
		id, err := k.fileBead(ctx, auditBeadSpec(head, matched))
		if err != nil {
			return fmt.Errorf("filing the security-audit bead: %w", err)
		}
		beadID = id
	}
	if err := k.recordAudit(ctx, head, "scheduled", beadID, len(matched), "periodic review-appsec audit"); err != nil {
		return err
	}
	target := firstOf(beadID, headLabel(head))
	k.wake(SecurityWakeAuditDue, WakeActionable, target,
		fmt.Sprintf("Periodic AppSec audit due over %d security-sensitive paths at %s", len(matched), headLabel(head)),
		map[string]any{"bead": beadID, "head_sha": head, "matched_paths": len(matched)})
	return nil
}

func (k *securityTick) recordAudit(ctx context.Context, head, status, beadID string, matched int, summary string) error {
	a := hubstore.SecurityAudit{
		AuditID:   "audit-" + shortHash(k.t.HubRepoID+"\x00"+head+"\x00"+k.env.Now.UTC().Format(time.RFC3339Nano)),
		HubRepoID: k.t.HubRepoID, HeadSHA: head, TriggerKind: "scheduled", BeadID: beadID, Status: status,
		MatchedPathsCount: matched, StartedAt: k.env.Now, Summary: summary,
	}
	if status != "scheduled" {
		done := k.env.Now
		a.CompletedAt = &done
	}
	if _, err := k.t.Store.UpsertSecurityAudit(ctx, a); err != nil {
		return fmt.Errorf("recording the audit: %w", err)
	}
	return nil
}

func auditBeadSpec(head string, matched []string) FixBeadSpec {
	lines := []string{
		fmt.Sprintf("Periodic AppSec audit of the default branch at %s.", head),
		"Run the lotan-appsec-audit skill with the read-only review-appsec persona over the paths [security_trigger] matches; file one bead per confirmed finding.",
		fmt.Sprintf("Matched paths (%d):", len(matched)),
	}
	for i, p := range matched {
		if i == maxAuditPathsListed {
			lines = append(lines, fmt.Sprintf("... and %d more", len(matched)-i))
			break
		}
		lines = append(lines, "- "+p)
	}
	return FixBeadSpec{
		Title:       "AppSec audit of " + strconv.Itoa(len(matched)) + " security-sensitive paths at " + headLabel(head),
		Description: security.ScrubText(strings.Join(lines, "\n"), 8*security.MaxFieldBytes),
		Labels:      []string{SecurityAuditLabel},
		Type:        "task",
		Priority:    2,
	}
}

// ---- helpers -----------------------------------------------------------------------

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func headLabel(sha string) string { return firstOf(shortSHA(sha), "HEAD") }

func firstOf(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
