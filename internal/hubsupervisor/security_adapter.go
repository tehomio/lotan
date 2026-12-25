package hubsupervisor

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	// maxAuditPathsListed caps the paths listed in a manual audit bead.
	maxAuditPathsListed = 50
	// securityLifecyclePath is the committed lifecycle file read from the bare mirror.
	securityLifecyclePath = ".agents/lifecycle.toml"
	// maxSecurityTriggerBytes caps the lifecycle TOML read from a bare mirror (64 KiB).
	maxSecurityTriggerBytes = 64 << 10
)

// ServerForge implements supervisorforge.SecurityAlertClient by delegating to
// the underlying per-repo forge client when it supports security alerts.
var _ supervisorforge.SecurityAlertClient = ServerForge{}

// ListDependabotAlerts implements supervisorforge.SecurityAlertClient.
func (s ServerForge) ListDependabotAlerts(ctx context.Context, hubRepoID string) (out []supervisorforge.DependabotAlert, err error) {
	err = s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		ac, ok := f.(supervisorforge.SecurityAlertClient)
		if !ok {
			return supervisorforge.ErrSecurityAlertsUnavailable
		}
		out, err = ac.ListDependabotAlerts(ctx, root)
		return err
	})
	return out, err
}

// ListSecretScanningAlerts implements supervisorforge.SecurityAlertClient.
func (s ServerForge) ListSecretScanningAlerts(ctx context.Context, hubRepoID string) (out []supervisorforge.SecretScanningAlert, err error) {
	err = s.with(ctx, hubRepoID, func(f supervisorforge.Client, root string) error {
		ac, ok := f.(supervisorforge.SecurityAlertClient)
		if !ok {
			return supervisorforge.ErrSecurityAlertsUnavailable
		}
		out, err = ac.ListSecretScanningAlerts(ctx, root)
		return err
	})
	return out, err
}

// SecurityAdapterStore is the hubstore.Store slice used by HubSecurityAdapter.
type SecurityAdapterStore interface {
	RepoStore
	ApprovalStore
	hubstore.SecurityStore
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

var _ SecurityAdapterStore = hubstore.Store(nil)

// SecurityExecutor is the slice of *hubrotate.Executor used by HubSecurityAdapter.
type SecurityExecutor interface {
	Execute(ctx context.Context, req hubrotate.Request) (hubrotate.Result, error)
}

var _ SecurityExecutor = (*hubrotate.Executor)(nil)

// SecurityRepoOverride holds optional per-repository security and guardrail
// overrides from --supervisor-config ([repos."owner/repo".security]).
type SecurityRepoOverride struct {
	Enabled           *bool
	PollGitHub        *bool
	MinSeverity       string
	MaxOpenBeads      *int
	MergeMethod       string
	AuditEnabled      *bool
	AuditIntervalDays *int
	Guardrails        config.Guardrails
}

// HubSecurityAdapter adapts lotan-server's store, Dolt trackers, bare mirrors,
// approvals, and trusted rotation executor to supervisorflows.SecurityFlow and
// the Hub's manual security audit route.
type HubSecurityAdapter struct {
	Store    SecurityAdapterStore
	Trackers func(repo hubstore.Repo) (FixBeadTracker, error)
	Mirrors  *hubcloseout.Mirrors
	// Forge may be nil in webhook-only mode (PollGitHub == false).
	Forge      supervisorforge.Client
	Rotator    SecurityExecutor
	Config     config.SupervisorSecurity
	Guardrails config.Guardrails
	Override   func(repo hubstore.Repo) *SecurityRepoOverride
	Rules      func(repo hubstore.Repo) []supervisorflows.SecurityRotationRule
	// OnApprovalsChange publishes ChangeApprovals SSE updates.
	OnApprovalsChange func(hubRepoID string)
	// OnSecurityChange publishes ChangeSecurity SSE updates.
	OnSecurityChange func(hubRepoID string)
	// Actor is decided_by / audit actor for server actions; "" is DefaultActor.
	Actor string
	// Now stamps timestamps; nil is time.Now.
	Now func() time.Time
	Log *slog.Logger
}

var (
	_ supervisorflows.SecurityBeads     = (*HubSecurityAdapter)(nil)
	_ supervisorflows.SecurityApprovals = (*HubSecurityAdapter)(nil)
	_ supervisorflows.SecurityRotator   = (*HubSecurityAdapter)(nil)
	_ supervisorflows.SecurityMirror    = (*HubSecurityAdapter)(nil)
)

func (a *HubSecurityAdapter) actor() string {
	if a.Actor != "" {
		return a.Actor
	}
	return DefaultActor
}

func (a *HubSecurityAdapter) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *HubSecurityAdapter) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

func (a *HubSecurityAdapter) notifyApprovals(hubRepoID string) {
	if a.OnApprovalsChange != nil && hubRepoID != "" {
		a.OnApprovalsChange(hubRepoID)
	}
}

func (a *HubSecurityAdapter) notifySecurity(hubRepoID string) {
	if a.OnSecurityChange != nil && hubRepoID != "" {
		a.OnSecurityChange(hubRepoID)
	}
}

// Targets lists all registered hub repositories as SecurityTargets, merging
// top-level [security] config with optional per-repo overrides and rotation rules.
func (a *HubSecurityAdapter) Targets(ctx context.Context) ([]supervisorflows.SecurityTarget, error) {
	if a.Store == nil {
		return nil, errors.New("security adapter: store is not configured")
	}
	repos, err := a.Store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]supervisorflows.SecurityTarget, 0, len(repos))
	for _, repo := range repos {
		cfg := a.Config
		guard := config.Guardrails{
			NeverUnattended: slices.Clone(a.Guardrails.NeverUnattended),
		}
		if a.Override != nil {
			if ov := a.Override(repo); ov != nil {
				if ov.Enabled != nil {
					cfg.Enabled = *ov.Enabled
				}
				if ov.PollGitHub != nil {
					cfg.PollGitHub = *ov.PollGitHub
				}
				if ov.MinSeverity != "" {
					cfg.MinSeverity = ov.MinSeverity
				}
				if ov.MaxOpenBeads != nil {
					cfg.MaxOpenBeads = *ov.MaxOpenBeads
				}
				if ov.MergeMethod != "" {
					cfg.MergeMethod = ov.MergeMethod
				}
				if ov.AuditEnabled != nil {
					cfg.AuditEnabled = *ov.AuditEnabled
				}
				if ov.AuditIntervalDays != nil {
					cfg.AuditIntervalDays = *ov.AuditIntervalDays
				}
				for _, tok := range ov.Guardrails.NeverUnattended {
					if tok != "" && !slices.Contains(guard.NeverUnattended, tok) {
						guard.NeverUnattended = append(guard.NeverUnattended, tok)
					}
				}
			}
		}
		var rules []supervisorflows.SecurityRotationRule
		if a.Rules != nil {
			rules = a.Rules(repo)
		}
		out = append(out, supervisorflows.SecurityTarget{
			RepoRoot:   repo.HubRepoID,
			HubRepoID:  repo.HubRepoID,
			Security:   cfg,
			Guardrails: guard,
			Forge:      a.Forge,
			Store:      a.Store,
			ClientID:   hubClientPrefix + repo.HubRepoID,
			Rules:      rules,
		})
		a.applyReleaseOwner(ctx, repo.HubRepoID, &out[len(out)-1])
		a.applyReleaseTrain(ctx, repo.HubRepoID, &out[len(out)-1])
	}
	return out, nil
}

// applyReleaseTrain records the repository's release train mode and hold on
// target. An unreadable record fails closed by setting ReleaseHold.
func (a *HubSecurityAdapter) applyReleaseTrain(ctx context.Context, hubRepoID string, target *supervisorflows.SecurityTarget) {
	trains, ok := a.Store.(ReleaseTrainReader)
	if !ok {
		return
	}
	rt, err := releaseTrain(ctx, trains, hubRepoID)
	if err != nil {
		target.ReleaseHold = true
		return
	}
	target.TrainMode = rt.Mode
	target.ReleaseHold = rt.ReleaseHold
}

// applyReleaseOwner records the repository's release owner state on target,
// as ServerRenovateTargets does: an admin owner holds its listed and Release
// Please PRs, and an unreadable record holds every fast-track merge.
func (a *HubSecurityAdapter) applyReleaseOwner(ctx context.Context, hubRepoID string, target *supervisorflows.SecurityTarget) {
	owners, ok := a.Store.(ReleaseOwnerReader)
	if !ok {
		return
	}
	owner, err := owners.GetReleaseOwner(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		target.ReleaseOwnerHoldAll = true
	case owner.OwnerRole == hubserver.RoleAdmin:
		target.ReleaseOwnerHeld = true
		target.ReleaseOwnerPRs = slices.Clone(owner.PRs)
	}
}

// OpenSecurityBeads implements supervisorflows.SecurityBeads.
func (a *HubSecurityAdapter) OpenSecurityBeads(ctx context.Context, repoRef string) ([]supervisorflows.SecurityBead, error) {
	if a.Trackers == nil {
		return nil, errors.New("security beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, a.Store, repoRef)
	if err != nil {
		return nil, fmt.Errorf("security beads: %w", err)
	}
	cli, err := a.Trackers(repo)
	if err != nil {
		return nil, fmt.Errorf("security beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	records, err := cli.Unfinished()
	if err != nil {
		return nil, fmt.Errorf("security beads: %w", err)
	}
	out := make([]supervisorflows.SecurityBead, 0)
	for _, r := range records {
		if hasSecurityLabel(r.Labels) {
			out = append(out, supervisorflows.SecurityBead{
				ID:     r.ID,
				Title:  r.Title,
				Labels: slices.Clone(r.Labels),
			})
		}
	}
	return out, nil
}

func hasSecurityLabel(labels []string) bool {
	for _, l := range labels {
		switch l {
		case supervisorflows.SecurityCVELabel, supervisorflows.SecuritySecretLeakLabel, supervisorflows.SecurityAuditLabel:
			return true
		}
	}
	return false
}

// FileSecurityBead implements supervisorflows.SecurityBeads, enforcing zero
// secret echo before creating the bead in Dolt.
func (a *HubSecurityAdapter) FileSecurityBead(ctx context.Context, repoRef string, spec supervisorflows.FixBeadSpec) (string, error) {
	title := security.ScrubLine(strings.TrimSpace(spec.Title), security.MaxTitleBytes)
	if title == "" {
		return "", errors.New("security beads: a security bead needs a title")
	}
	desc := security.ScrubText(spec.Description, 8*security.MaxFieldBytes)
	if security.AssertNoRawSecret(title) != nil || security.AssertNoRawSecret(desc) != nil {
		return "", security.ErrRawSecret
	}
	if a.Trackers == nil {
		return "", errors.New("security beads: no tracker opener configured")
	}
	repo, err := resolveRepo(ctx, a.Store, repoRef)
	if err != nil {
		return "", fmt.Errorf("security beads: %w", err)
	}
	cli, err := a.Trackers(repo)
	if err != nil {
		return "", fmt.Errorf("security beads: opening tracker for %s: %w", repo.HubRepoID, err)
	}
	labels := make([]string, 0, len(spec.Labels))
	for _, l := range spec.Labels {
		clean := security.ScrubLine(l, 128)
		if clean != "" {
			if security.AssertNoRawSecret(clean) != nil {
				return "", security.ErrRawSecret
			}
			labels = append(labels, clean)
		}
	}
	prio := spec.Priority
	rec, err := cli.Create(doltbeads.CreateBeadRequest{
		Title:       title,
		Description: desc,
		IssueType:   spec.Type,
		Priority:    &prio,
		Labels:      labels,
	})
	if err != nil {
		return "", fmt.Errorf("security beads: creating bead: %s", security.ScrubText(err.Error(), 256))
	}
	return rec.ID, nil
}

// CardStatus returns the current status of approval card id, or "" when no
// such card exists.
func (a *HubSecurityAdapter) CardStatus(ctx context.Context, id string) (string, error) {
	if a.Store == nil {
		return "", errors.New("security approvals: store is not configured")
	}
	card, err := a.Store.GetApproval(ctx, id)
	if errors.Is(err, hubstore.ErrApprovalNotFound) || errors.Is(err, hubstore.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return card.Status, nil
}

// EnsureCard implements supervisorflows.SecurityApprovals.
func (a *HubSecurityAdapter) EnsureCard(ctx context.Context, card supervisorflows.SecurityApprovalCard) error {
	if a.Store == nil {
		return errors.New("security approvals: store is not configured")
	}
	if strings.TrimSpace(card.ID) == "" || strings.TrimSpace(card.Repo) == "" || strings.TrimSpace(card.Kind) == "" {
		return errors.New("security approvals: card id, repo and kind are required")
	}
	if security.AssertNoRawSecret(card.Summary) != nil || security.AssertNoRawSecret(card.Details) != nil {
		return security.ErrRawSecret
	}
	_, err := a.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID:  card.ID,
		HubRepoID:   card.Repo,
		Kind:        card.Kind,
		TargetRef:   card.TargetRef,
		Summary:     card.Summary,
		DetailsJSON: card.Details,
		CreatedAt:   a.now(),
	})
	if errors.Is(err, hubstore.ErrApprovalExists) {
		return nil
	}
	if err == nil {
		a.notifyApprovals(card.Repo)
	}
	return err
}

// WithdrawStale implements supervisorflows.SecurityApprovals, withdrawing only
// pending cards of kind for repo whose ID is not in keepIDs (never touching
// other flows' cards such as renovate-merge).
func (a *HubSecurityAdapter) WithdrawStale(ctx context.Context, repo, kind string, keepIDs map[string]bool) error {
	if a.Store == nil {
		return errors.New("security approvals: store is not configured")
	}
	if kind == "" {
		return errors.New("security approvals: kind is required")
	}
	pending, err := a.Store.ListApprovals(ctx, hubstore.ApprovalFilter{
		HubRepoID: repo,
		Status:    hubstore.ApprovalPending,
		Kind:      kind,
	})
	if err != nil {
		return err
	}
	changed := false
	for _, row := range pending {
		if keepIDs[row.ApprovalID] {
			continue
		}
		err := a.Store.WithdrawApproval(ctx, row.ApprovalID, a.actor(), "PR closed, merged or head moved", a.now())
		if errors.Is(err, hubstore.ErrApprovalNotPending) {
			continue
		}
		if err != nil {
			return err
		}
		changed = true
	}
	if changed {
		a.notifyApprovals(repo)
	}
	return nil
}

// Rotate implements supervisorflows.SecurityRotator for auto_rotate rules.
func (a *HubSecurityAdapter) Rotate(ctx context.Context, req supervisorflows.SecurityRotationRequest) (supervisorflows.SecurityRotationOutcome, error) {
	if a.Rotator == nil {
		return supervisorflows.SecurityRotationOutcome{
			Status: security.RotationFailed,
			Error:  "security rotation executor is not configured",
		}, nil
	}
	res, err := a.Rotator.Execute(ctx, hubrotate.Request{
		Rule:      req.Rule.Name,
		HubRepoID: req.HubRepoID,
		Trigger:   req.Trigger,
		FindingID: req.FindingID,
		LastRun:   req.LastRun,
		Approval:  hubrotate.ApprovalNone,
	})
	out := supervisorflows.SecurityRotationOutcome{
		Status:       string(res.Status),
		Rotated:      res.Rotated,
		VerifyPassed: res.VerifyPassed,
	}
	switch {
	case err == nil:
		if out.Status == "" {
			out.Status = security.RotationSucceeded
		}
	case errors.Is(err, hubrotate.ErrRotationCooldown):
		out.Status = security.RotationCooldownBlocked
		out.Error = security.ScrubText(err.Error(), security.MaxFieldBytes)
	default:
		if out.Status == "" {
			out.Status = security.RotationFailed
		}
		out.Error = security.ScrubText(err.Error(), security.MaxFieldBytes)
	}
	a.auditRotation(ctx, req, out)
	a.notifySecurity(req.HubRepoID)
	return out, nil
}

func (a *HubSecurityAdapter) auditRotation(ctx context.Context, req supervisorflows.SecurityRotationRequest, out supervisorflows.SecurityRotationOutcome) {
	if a.Store == nil {
		return
	}
	outcome := "ok"
	switch out.Status {
	case security.RotationCooldownBlocked:
		outcome = "denied"
	case security.RotationFailed:
		outcome = "failed"
	}
	detail, _ := json.Marshal(map[string]any{
		"rule":       req.Rule.Name,
		"trigger":    req.Trigger,
		"rotationId": req.RotationID,
		"findingId":  req.FindingID,
		"status":     out.Status,
	})
	_, err := a.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At:         a.now(),
		ActorRole:  "system",
		ActorName:  a.actor(),
		HubRepoID:  req.HubRepoID,
		Action:     "security.rotate",
		Target:     req.Rule.Name,
		Outcome:    outcome,
		Reason:     security.ScrubLine(out.Error, 256),
		DetailJSON: string(detail),
	})
	if err != nil {
		a.log().Warn("security rotation audit failed", "repo", req.HubRepoID, "rule", req.Rule.Name, "err", err)
	}
}

// ReadHeadFile implements supervisorflows.SecurityMirror by reading relPath
// from the repository's bare mirror default branch without a checkout.
func (a *HubSecurityAdapter) ReadHeadFile(ctx context.Context, repoRef, relPath string) ([]byte, string, error) {
	if a.Mirrors == nil {
		return nil, "", errors.New("security mirror: mirrors are not configured")
	}
	repo, err := resolveRepo(ctx, a.Store, repoRef)
	if err != nil {
		return nil, "", fmt.Errorf("security mirror: %w", err)
	}
	var (
		data    []byte
		headSHA string
		readErr error
	)
	err = a.Mirrors.WithContext(ctx, repo, func(dir string, runner process.Runner) error {
		ref := "HEAD"
		if b := strings.TrimSpace(repo.DefaultBranch); b != "" {
			ref = "refs/heads/" + b
		}
		res, rerr := runner.Run([]string{"git", "-C", dir, "rev-parse", "--verify", ref}, process.Options{})
		if rerr != nil && ref != "HEAD" {
			res, rerr = runner.Run([]string{"git", "-C", dir, "rev-parse", "--verify", "HEAD"}, process.Options{})
		}
		if rerr != nil {
			return fmt.Errorf("resolving default branch head: %w", rerr)
		}
		headSHA = strings.TrimSpace(res.Stdout)
		show, serr := runner.Run([]string{"git", "-C", dir, "cat-file", "-p", headSHA + ":" + relPath}, process.Options{})
		if serr != nil {
			readErr = os.ErrNotExist
			return nil
		}
		if len(show.Stdout) > maxSecurityTriggerBytes {
			return fmt.Errorf("%s exceeds %d bytes", relPath, maxSecurityTriggerBytes)
		}
		data = []byte(show.Stdout)
		return nil
	})
	if err != nil {
		return nil, headSHA, err
	}
	return data, headSHA, readErr
}

// ListHeadFiles implements supervisorflows.SecurityMirror by listing all files
// in the bare mirror tree at headSHA without a checkout.
func (a *HubSecurityAdapter) ListHeadFiles(ctx context.Context, repoRef, headSHA string) ([]string, error) {
	if a.Mirrors == nil {
		return nil, errors.New("security mirror: mirrors are not configured")
	}
	if strings.TrimSpace(headSHA) == "" {
		headSHA = "HEAD"
	}
	repo, err := resolveRepo(ctx, a.Store, repoRef)
	if err != nil {
		return nil, fmt.Errorf("security mirror: %w", err)
	}
	var files []string
	err = a.Mirrors.WithContext(ctx, repo, func(dir string, runner process.Runner) error {
		res, rerr := runner.Run([]string{"git", "-C", dir, "ls-tree", "-r", "--name-only", headSHA}, process.Options{})
		if rerr != nil {
			return fmt.Errorf("listing files at %s: %w", headSHA, rerr)
		}
		for line := range strings.SplitSeq(res.Stdout, "\n") {
			p := strings.TrimSpace(line)
			if p != "" {
				files = append(files, p)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// TriggerAudit executes an on-demand manual AppSec audit for repo: reads
// [security_trigger] from the bare mirror without checkout, matches paths,
// files a deduped P2 security-audit bead when matched, and persists a
// hub_security_audits row with trigger_kind="manual".
func (a *HubSecurityAdapter) TriggerAudit(ctx context.Context, repo hubstore.Repo) (hubstore.SecurityAudit, error) {
	if a.Store == nil {
		return hubstore.SecurityAudit{}, errors.New("security audit: store is not configured")
	}
	now := a.now().UTC()
	data, head, err := a.ReadHeadFile(ctx, repo.HubRepoID, securityLifecyclePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return hubstore.SecurityAudit{}, fmt.Errorf("reading %s: %w", securityLifecyclePath, err)
	}
	record := func(status, beadID string, matched int, summary string) (hubstore.SecurityAudit, error) {
		sum := sha256.Sum256([]byte(repo.HubRepoID + "\x00" + head + "\x00manual\x00" + now.Format(time.RFC3339Nano)))
		row := hubstore.SecurityAudit{
			AuditID:           "audit-" + hex.EncodeToString(sum[:8]),
			HubRepoID:         repo.HubRepoID,
			HeadSHA:           head,
			TriggerKind:       "manual",
			BeadID:            beadID,
			Status:            status,
			MatchedPathsCount: matched,
			StartedAt:         now,
			Summary:           security.ScrubLine(summary, security.MaxFieldBytes),
		}
		if status != "scheduled" {
			done := now
			row.CompletedAt = &done
		}
		saved, uerr := a.Store.UpsertSecurityAudit(ctx, row)
		if uerr != nil {
			return hubstore.SecurityAudit{}, uerr
		}
		a.notifySecurity(repo.HubRepoID)
		return saved, nil
	}

	trigger, err := lifecycleconfig.ParseSecurityTriggerFromTOML(data)
	if err != nil {
		return record("failed", "", 0, "unreadable [security_trigger]")
	}
	if len(trigger) == 0 {
		return record("skipped", "", 0, "empty [security_trigger]")
	}
	files, err := a.ListHeadFiles(ctx, repo.HubRepoID, head)
	if err != nil {
		return hubstore.SecurityAudit{}, err
	}
	var matched []string
	for _, f := range files {
		if lifecycleconfig.MatchSecurityTrigger(trigger, f) {
			matched = append(matched, f)
		}
	}
	slices.Sort(matched)
	if len(matched) == 0 {
		return record("skipped", "", 0, "no path matches [security_trigger]")
	}
	beadID := ""
	if a.Trackers != nil {
		open, berr := a.OpenSecurityBeads(ctx, repo.HubRepoID)
		if berr != nil {
			return hubstore.SecurityAudit{}, berr
		}
		for _, b := range open {
			if slices.Contains(b.Labels, supervisorflows.SecurityAuditLabel) {
				beadID = b.ID
				break
			}
		}
		if beadID == "" {
			beadID, berr = a.FileSecurityBead(ctx, repo.HubRepoID, manualAuditBeadSpec(head, matched))
			if berr != nil {
				return hubstore.SecurityAudit{}, berr
			}
		}
	}
	return record("scheduled", beadID, len(matched), "manual review-appsec audit")
}

func manualAuditBeadSpec(head string, matched []string) supervisorflows.FixBeadSpec {
	short := head
	if len(short) > 12 {
		short = short[:12]
	}
	if short == "" {
		short = "HEAD"
	}
	lines := []string{
		fmt.Sprintf("Manual AppSec audit of the default branch at %s.", head),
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
	return supervisorflows.FixBeadSpec{
		Title:       "AppSec audit of " + strconv.Itoa(len(matched)) + " security-sensitive paths at " + short,
		Description: security.ScrubText(strings.Join(lines, "\n"), 8*security.MaxFieldBytes),
		Labels:      []string{supervisorflows.SecurityAuditLabel},
		Type:        "task",
		Priority:    2,
	}
}

// ---- SecurityWebhookRegistry ------------------------------------------------

// SecurityWebhookConfig configures one named push security-ingest webhook in
// SecurityWebhookRegistry ([security.ingest.webhooks.<source>]).
type SecurityWebhookConfig struct {
	Enabled bool
	// Format is the default scanner report format (generic, govulncheck, trivy,
	// gitleaks, sarif). Empty defaults to the source name when it is a known
	// format, otherwise generic.
	Format string
	// SecretFile and SecretEnv are mutually exclusive secret sources read on
	// every Authenticate call so symlinked Kubernetes secret rotations apply
	// live without restart.
	SecretFile string
	SecretEnv  string
	// Repos optionally restricts which hub_repo_id / owner/repo repositories
	// this webhook credential may push findings to. Empty allows any registered
	// hub repository.
	Repos []string
}

// SecurityWebhookRegistry authenticates per-source push security webhook tokens
// in constant time (with symlink-friendly secret files) and checks repository
// authorization.
type SecurityWebhookRegistry struct {
	Repos    RepoStore
	Webhooks map[string]SecurityWebhookConfig
	// LookupEnv and ReadFile are optional test seams; nil uses os.LookupEnv
	// and symlink-following capped os.Open + io.LimitReader.
	LookupEnv func(string) (string, bool)
	ReadFile  func(string) ([]byte, error)
}

func (r *SecurityWebhookRegistry) entry(source string) (SecurityWebhookConfig, bool) {
	if r == nil || source == "" {
		return SecurityWebhookConfig{}, false
	}
	cfg, ok := r.Webhooks[source]
	if !ok || !cfg.Enabled {
		return SecurityWebhookConfig{}, false
	}
	return cfg, true
}

// Has reports whether source is a configured, enabled security webhook.
func (r *SecurityWebhookRegistry) Has(source string) bool {
	_, ok := r.entry(source)
	return ok
}

// Format returns the default report format configured for source, or "" when unset.
func (r *SecurityWebhookRegistry) Format(source string) string {
	cfg, ok := r.entry(source)
	if !ok {
		return ""
	}
	return cfg.Format
}

// Authenticate checks token against source's configured secret in constant
// time. Secret files are opened through symlinks on every call so rotated
// mounts take effect live; errors never echo secret values.
func (r *SecurityWebhookRegistry) Authenticate(_ context.Context, source, token string) (bool, error) {
	cfg, ok := r.entry(source)
	if !ok {
		return false, nil
	}
	expected, err := r.loadSecret(source, cfg)
	if err != nil {
		return false, err
	}
	if token == "" {
		return false, nil
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1, nil
}

// AllowsRepo reports whether the webhook source may push findings to repo.
func (r *SecurityWebhookRegistry) AllowsRepo(_ context.Context, source string, repo hubstore.Repo) bool {
	cfg, ok := r.entry(source)
	if !ok {
		return false
	}
	if len(cfg.Repos) == 0 {
		return true
	}
	for _, ref := range cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(ref), repo.HubRepoID) ||
			(repo.RepoName != "" && strings.EqualFold(strings.TrimSpace(ref), repo.RepoName)) {
			return true
		}
	}
	return false
}

// AllowsSupervisor reports whether a RoleSupervisor principal whose repo-scope
// predicate is allowsRepo may push to source. When source has a repo allowlist,
// every repo in it must be authorized; when empty, the handler checks the
// target repository directly.
func (r *SecurityWebhookRegistry) AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error) {
	if allowsRepo == nil {
		return false, nil
	}
	if allowsRepo("") {
		return true, nil
	}
	cfg, ok := r.entry(source)
	if !ok || len(cfg.Repos) == 0 {
		return true, nil
	}
	for _, ref := range cfg.Repos {
		if r.Repos != nil {
			repo, err := resolveRepo(ctx, r.Repos, ref)
			if err == nil {
				if !allowsRepo(repo.RepoName) {
					return false, nil
				}
				continue
			}
			if !errors.Is(err, hubstore.ErrNotFound) {
				return false, err
			}
		}
		if !allowsRepo(ref) {
			return false, nil
		}
	}
	return true, nil
}

func (r *SecurityWebhookRegistry) loadSecret(source string, cfg SecurityWebhookConfig) (string, error) {
	switch {
	case cfg.SecretFile != "" && cfg.SecretEnv != "":
		return "", fmt.Errorf("security webhook %q: secret_file and secret_env are mutually exclusive", source)
	case cfg.SecretFile != "":
		read := r.ReadFile
		if read == nil {
			read = readCappedSecretFile
		}
		raw, err := read(cfg.SecretFile)
		if err != nil {
			return "", fmt.Errorf("security webhook %q: reading secret_file: %w", source, err)
		}
		if len(raw) > maxWebhookSecretBytes {
			return "", fmt.Errorf("security webhook %q: secret_file exceeds %d bytes", source, maxWebhookSecretBytes)
		}
		return validateSecret(fmt.Sprintf("security webhook %q", source), "secret_file", string(raw))
	case cfg.SecretEnv != "":
		lookup := r.LookupEnv
		if lookup == nil {
			lookup = os.LookupEnv
		}
		raw, ok := lookup(cfg.SecretEnv)
		if !ok {
			return "", fmt.Errorf("security webhook %q: secret_env %s is unset", source, cfg.SecretEnv)
		}
		return validateSecret(fmt.Sprintf("security webhook %q", source), "secret_env", raw)
	default:
		return "", fmt.Errorf("security webhook %q: no secret_file or secret_env configured", source)
	}
}

// SecurityIngestResult summarizes one Host.IngestSecurityFindings batch.
type SecurityIngestResult struct {
	Received   int
	Stored     int
	FindingIDs []string
}
