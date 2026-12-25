package hubserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/security"
)

const (
	actionSecurityIngest = "security.ingest"
	actionSecurityRotate = "security.rotate"
	actionSecurityAudit  = "security.audit"
)

// SecurityIngestOutcome summarizes one SecurityWebhookHandler.Ingest call.
type SecurityIngestOutcome struct {
	Received   int
	Stored     int
	FindingIDs []string
}

// SecurityWebhookHandler authenticates, authorizes, and ingests push security
// scanner reports delivered to POST /api/v1/security/ingest/{source}.
type SecurityWebhookHandler interface {
	// Authenticate reports whether token matches the configured webhook secret
	// for source (in constant time). An unknown or disabled source returns
	// (false, nil).
	Authenticate(ctx context.Context, source, token string) (bool, error)
	// AllowsSupervisor reports whether a supervisor whose repository scope is
	// checked by allowsRepo may post findings to source.
	AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error)
	// AllowsRepo reports whether a webhook credential for source may push
	// findings to repo.
	AllowsRepo(ctx context.Context, source string, repo hubstore.Repo) bool
	// Format returns the default scanner report format configured for source,
	// or "" when unset.
	Format(source string) string
	// Ingest persists scrubbed findings and runs security triage for hubRepoID.
	Ingest(ctx context.Context, hubRepoID, source string, findings []security.Finding) (SecurityIngestOutcome, error)
}

// SecurityRotator executes server-side credential rotations; *hubrotate.Executor
// implements it.
type SecurityRotator interface {
	Execute(ctx context.Context, req hubrotate.Request) (hubrotate.Result, error)
	// AllowsRepo reports whether rule may be executed for a repository
	// identified by any of repoRefs (hub_repo_id, owner/repo).
	AllowsRepo(rule string, repoRefs ...string) bool
}

var _ SecurityRotator = (*hubrotate.Executor)(nil)

// SecurityAuditor runs an on-demand AppSec audit for one repository.
type SecurityAuditor interface {
	TriggerAudit(ctx context.Context, repo hubstore.Repo) (hubstore.SecurityAudit, error)
}

// ---- JSON views ------------------------------------------------------------

type securityFindingView struct {
	FindingID        string          `json:"findingId"`
	HubRepoID        string          `json:"hubRepoId"`
	Fingerprint      string          `json:"fingerprint"`
	Kind             string          `json:"kind"`
	Source           string          `json:"source"`
	ExternalID       string          `json:"externalId,omitempty"`
	Severity         string          `json:"severity"`
	Status           string          `json:"status"`
	Title            string          `json:"title"`
	AdvisoryID       string          `json:"advisoryId,omitempty"`
	PackageName      string          `json:"packageName,omitempty"`
	Ecosystem        string          `json:"ecosystem,omitempty"`
	InstalledVersion string          `json:"installedVersion,omitempty"`
	FixedVersion     string          `json:"fixedVersion,omitempty"`
	FilePath         string          `json:"filePath,omitempty"`
	LineNumber       int             `json:"lineNumber,omitempty"`
	CommitSHA        string          `json:"commitSha,omitempty"`
	RuleID           string          `json:"ruleId,omitempty"`
	SecretType       string          `json:"secretType,omitempty"`
	BeadID           string          `json:"beadId,omitempty"`
	PRNumber         int             `json:"prNumber,omitempty"`
	RotationID       string          `json:"rotationId,omitempty"`
	OccurrenceCount  int             `json:"occurrenceCount"`
	FirstSeenAt      string          `json:"firstSeenAt"`
	LastSeenAt       string          `json:"lastSeenAt"`
	ResolvedAt       string          `json:"resolvedAt,omitempty"`
	Detail           json.RawMessage `json:"detail,omitempty"`
}

func newSecurityFindingView(f hubstore.SecurityFinding) securityFindingView {
	v := securityFindingView{
		FindingID:        f.FindingID,
		HubRepoID:        f.HubRepoID,
		Fingerprint:      f.Fingerprint,
		Kind:             f.Kind,
		Source:           f.Source,
		ExternalID:       f.ExternalID,
		Severity:         f.Severity,
		Status:           f.Status,
		Title:            f.Title,
		AdvisoryID:       f.AdvisoryID,
		PackageName:      f.PackageName,
		Ecosystem:        f.Ecosystem,
		InstalledVersion: f.InstalledVersion,
		FixedVersion:     f.FixedVersion,
		FilePath:         f.FilePath,
		LineNumber:       f.LineNumber,
		CommitSHA:        f.CommitSHA,
		RuleID:           f.RuleID,
		SecretType:       f.SecretType,
		BeadID:           f.BeadID,
		PRNumber:         f.PRNumber,
		RotationID:       f.RotationID,
		OccurrenceCount:  f.OccurrenceCount,
		FirstSeenAt:      formatTime(f.FirstSeenAt),
		LastSeenAt:       formatTime(f.LastSeenAt),
		ResolvedAt:       formatOptTime(f.ResolvedAt),
	}
	// No finding shows text near a match unless its tool is known not to be a
	// secret scanner; this also covers rows stored before that rule existed.
	if detail := security.ScrubDetailJSON(f.Kind, f.Source, f.RuleID, f.DetailJSON); len(detail) > 0 {
		if b, err := json.Marshal(detail); err == nil {
			v.Detail = b
		}
	}
	return v
}

type securityRotationView struct {
	RotationID   string `json:"rotationId"`
	HubRepoID    string `json:"hubRepoId"`
	RuleName     string `json:"ruleName"`
	TriggerKind  string `json:"triggerKind"`
	FindingID    string `json:"findingId,omitempty"`
	ApprovalID   string `json:"approvalId,omitempty"`
	Backend      string `json:"backend"`
	TargetRef    string `json:"targetRef,omitempty"`
	Status       string `json:"status"`
	VerifyPassed *bool  `json:"verifyPassed,omitempty"`
	Actor        string `json:"actor,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	StartedAt    string `json:"startedAt"`
	CompletedAt  string `json:"completedAt,omitempty"`
}

func newSecurityRotationView(r hubstore.SecurityRotation) securityRotationView {
	return securityRotationView{
		RotationID:   r.RotationID,
		HubRepoID:    r.HubRepoID,
		RuleName:     r.RuleName,
		TriggerKind:  r.TriggerKind,
		FindingID:    r.FindingID,
		ApprovalID:   r.ApprovalID,
		Backend:      r.Backend,
		TargetRef:    r.TargetRef,
		Status:       r.Status,
		VerifyPassed: r.VerifyPassed,
		Actor:        r.Actor,
		ErrorMessage: security.ScrubText(r.ErrorMessage, security.MaxFieldBytes),
		StartedAt:    formatTime(r.StartedAt),
		CompletedAt:  formatOptTime(r.CompletedAt),
	}
}

type securityAuditView struct {
	AuditID           string `json:"auditId"`
	HubRepoID         string `json:"hubRepoId"`
	HeadSHA           string `json:"headSha,omitempty"`
	TriggerKind       string `json:"triggerKind"`
	BeadID            string `json:"beadId,omitempty"`
	Status            string `json:"status"`
	MatchedPathsCount int    `json:"matchedPathsCount"`
	FindingsCount     int    `json:"findingsCount"`
	StartedAt         string `json:"startedAt"`
	CompletedAt       string `json:"completedAt,omitempty"`
	Summary           string `json:"summary,omitempty"`
}

func newSecurityAuditView(a hubstore.SecurityAudit) securityAuditView {
	return securityAuditView{
		AuditID:           a.AuditID,
		HubRepoID:         a.HubRepoID,
		HeadSHA:           a.HeadSHA,
		TriggerKind:       a.TriggerKind,
		BeadID:            a.BeadID,
		Status:            a.Status,
		MatchedPathsCount: a.MatchedPathsCount,
		FindingsCount:     a.FindingsCount,
		StartedAt:         formatTime(a.StartedAt),
		CompletedAt:       formatOptTime(a.CompletedAt),
		Summary:           security.ScrubLine(a.Summary, security.MaxFieldBytes),
	}
}

func formatOptTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return formatTime(*t)
}

type securitySummaryResponse struct {
	HubRepoID        string              `json:"hubRepoId"`
	OpenTotal        int                 `json:"openTotal"`
	OpenSecretLeaks  int                 `json:"openSecretLeaks"`
	BySeverity       map[string]int      `json:"bySeverity"`
	ByKind           map[string]int      `json:"byKind"`
	ByStatus         map[string]int      `json:"byStatus"`
	PendingRotations int                 `json:"pendingRotations"`
	LastAudit        *securityAuditView  `json:"lastAudit,omitempty"`
	Audits           []securityAuditView `json:"audits"`
}

// ---- Route 1: POST /api/v1/security/ingest/{source} ------------------------

// handleSecurityIngest serves POST /api/v1/security/ingest/{source}.
func (s *Server) handleSecurityIngest(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.PathValue("source"))
	if err := security.ValidateSource(source); err != nil {
		s.auditSecurityIngest(r, "", security.SafeIdentifier(source, 128), AuditFailed, "invalid ingest source", nil)
		writeError(w, http.StatusBadRequest, "bad-request", "invalid ingest source name")
		return
	}
	p, _ := PrincipalFrom(r.Context())
	if p.Role != RoleAdmin && security.IsReservedPollSource(source) {
		msg := fmt.Sprintf("ingest source %q is reserved for server-side GitHub alert polling", source)
		s.auditSecurityIngest(r, "", source, AuditDenied, msg, nil)
		writeError(w, http.StatusForbidden, "reserved-source", msg)
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, security.MaxIngestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.auditSecurityIngest(r, "", source, AuditFailed, "request body exceeds 4 MiB", nil)
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body exceeds 4 MiB")
			return
		}
		s.auditSecurityIngest(r, "", source, AuditFailed, "request body read error", nil)
		writeError(w, http.StatusBadRequest, "bad-request", "failed to read request body")
		return
	}

	q := r.URL.Query()
	repoParam := strings.TrimSpace(q.Get("hub_repo_id"))
	// Until the repository resolves, the caller's text is not a server value:
	// audit rows carry it only through SafeIdentifier.
	repoParamRef := security.SafeIdentifier(repoParam, 128)
	commitSHA := strings.TrimSpace(q.Get("commit_sha"))
	format := strings.TrimSpace(q.Get("format"))
	if p.Role == RoleWebhook {
		configuredFormat := s.defaultSecurityFormat(source)
		if format != "" && !strings.EqualFold(format, configuredFormat) {
			msg := fmt.Sprintf("format %q does not match configured webhook format %q", auditFormat(format), configuredFormat)
			s.auditSecurityIngest(r, repoParamRef, source, AuditDenied, msg, map[string]any{"format": auditFormat(format)})
			writeError(w, http.StatusBadRequest, "format-mismatch", msg)
			return
		}
		format = configuredFormat
	} else if format == "" {
		format = s.defaultSecurityFormat(source)
	}

	findings, err := security.Parse(format, body, security.ParseOptions{
		Repo:      repoParam,
		CommitSHA: commitSHA,
		// The path source classifies too: a report posted under a secret
		// scanner's source is a leak whatever its tool calls itself.
		Source: source,
	})
	if err != nil {
		safeErr := security.ScrubLine(err.Error(), 256)
		s.auditSecurityIngest(r, repoParamRef, source, AuditFailed, safeErr, map[string]any{"format": auditFormat(format)})
		switch {
		case errors.Is(err, security.ErrTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", safeErr)
		case errors.Is(err, security.ErrTooManyFindings):
			writeError(w, http.StatusBadRequest, "too-many-findings", safeErr)
		case errors.Is(err, security.ErrUnknownSource):
			writeError(w, http.StatusBadRequest, "unknown-format", safeErr)
		case errors.Is(err, security.ErrRawSecret):
			writeError(w, http.StatusBadRequest, "secret-echo-blocked", safeErr)
		default:
			writeError(w, http.StatusBadRequest, "bad-request", safeErr)
		}
		return
	}
	if len(findings) > security.MaxFindingsPerBatch {
		msg := fmt.Sprintf("batch has %d findings; limit is %d", len(findings), security.MaxFindingsPerBatch)
		s.auditSecurityIngest(r, repoParamRef, source, AuditFailed, msg, map[string]any{"format": auditFormat(format), "received": len(findings)})
		writeError(w, http.StatusBadRequest, "too-many-findings", msg)
		return
	}

	repoRef := repoParam
	if repoRef == "" {
		for _, f := range findings {
			if strings.TrimSpace(f.Repo) != "" {
				repoRef = strings.TrimSpace(f.Repo)
				break
			}
		}
	}
	if repoRef == "" {
		s.auditSecurityIngest(r, "", source, AuditFailed, "hub_repo_id is required", nil)
		writeError(w, http.StatusBadRequest, "bad-request", "hub_repo_id is required")
		return
	}

	repoRefSafe := security.SafeIdentifier(repoRef, 128)
	// denyRepo takes the audit repo value: the resolved repo's own ID, or the
	// caller's text through SafeIdentifier when the repo did not resolve.
	denyRepo := func(auditRepo string) {
		text := func(repoText string) string {
			if p.Role == RoleWebhook {
				return fmt.Sprintf("webhook %q is not authorized for repository %q", source, repoText)
			}
			return fmt.Sprintf("token is not authorized for repository %q", repoText)
		}
		s.auditSecurityIngest(r, auditRepo, source, AuditDenied, text(auditRepo), nil)
		// The answer echoes the caller's own reference, never the resolved
		// ID, so an unauthorized and an unknown repo stay indistinguishable.
		writeError(w, http.StatusForbidden, "forbidden", text(repoRefSafe))
	}

	// An all-repository admin is the only caller told a repository is
	// unknown; a repository-scoped admin token is held to its repositories
	// like a supervisor token (#740).
	allRepoAdmin := p.Role == RoleAdmin && p.AllowsRepo("")
	repo, err := resolveSecurityRepo(r.Context(), st, repoRef)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		if !allRepoAdmin {
			// Indistinguishable from an unauthorized repo: no existence oracle
			// (matches supervisorRepoAllowed).
			denyRepo(repoRefSafe)
			return
		}
		s.auditSecurityIngest(r, repoRefSafe, source, AuditDenied, "no such repository", nil)
		writeError(w, http.StatusNotFound, "repo-not-found", "no such repository: "+repoRefSafe)
		return
	case err != nil:
		s.auditSecurityIngest(r, repoRefSafe, source, AuditFailed, "repository lookup failed", nil)
		writeError(w, http.StatusInternalServerError, "internal", "repository lookup failed")
		return
	}

	// Enforce per-repo authorization for RoleSupervisor and RoleWebhook principals.
	switch p.Role {
	case RoleAdmin, RoleSupervisor:
		if !p.AllowsRepo(repo.RepoName) {
			denyRepo(repo.HubRepoID)
			return
		}
	case RoleWebhook:
		if s.opts.SecurityWebhooks != nil && !s.opts.SecurityWebhooks.AllowsRepo(r.Context(), source, repo) {
			denyRepo(repo.HubRepoID)
			return
		}
	}

	for i := range findings {
		findings[i].Repo = repo.HubRepoID
		if p.Role != RoleAdmin {
			// Ingest is report-only and source-bound for non-admin principals
			// (RoleWebhook, RoleSupervisor): force Status to open and bind
			// Source to the path {source} segment so neither the hosted-flow
			// path nor storeSecurityFindingsDirect can dismiss an existing
			// finding or relabel it onto a poll-owned source.
			findings[i].Status = security.StatusOpen
			findings[i].Source = source
		} else if findings[i].Source == "" || (format == security.SourceGeneric && findings[i].Source == security.SourceGeneric) {
			findings[i].Source = source
		}
	}

	var outcome SecurityIngestOutcome
	if s.opts.SecurityWebhooks != nil {
		outcome, err = s.opts.SecurityWebhooks.Ingest(r.Context(), repo.HubRepoID, source, findings)
	} else {
		outcome, err = s.storeSecurityFindingsDirect(r.Context(), st, repo.HubRepoID, findings, p.Role == RoleAdmin)
	}
	if err != nil {
		safeErr := security.ScrubLine(err.Error(), 256)
		if errors.Is(err, hubstore.ErrSecretEchoBlocked) || errors.Is(err, security.ErrRawSecret) {
			s.auditSecurityIngest(r, repo.HubRepoID, source, AuditFailed, "secret echo blocked", map[string]any{"format": auditFormat(format), "received": len(findings)})
			writeError(w, http.StatusBadRequest, "secret-echo-blocked", "finding rejected: suspected raw credential")
			return
		}
		s.log.Warn("security ingest failed", "repo", repo.HubRepoID, "source", source, "err", safeErr)
		s.auditSecurityIngest(r, repo.HubRepoID, source, AuditFailed, safeErr, map[string]any{"format": auditFormat(format), "received": len(findings)})
		writeError(w, http.StatusInternalServerError, "internal", "security ingest failed")
		return
	}

	s.publish(ChangeSecurity, repo.HubRepoID)
	s.auditSecurityIngest(r, repo.HubRepoID, source, AuditOK, "", map[string]any{
		"source":   source,
		"format":   auditFormat(format),
		"received": outcome.Received,
		"stored":   outcome.Stored,
	})
	writeJSON(w, http.StatusOK, struct {
		HubRepoID  string   `json:"hubRepoId"`
		Source     string   `json:"source"`
		Received   int      `json:"received"`
		Stored     int      `json:"stored"`
		FindingIDs []string `json:"findingIds"`
	}{
		HubRepoID:  repo.HubRepoID,
		Source:     source,
		Received:   outcome.Received,
		Stored:     outcome.Stored,
		FindingIDs: outcome.FindingIDs,
	})
}

// auditFormat is the ingest format as recorded in the audit log and error
// text: the caller's format query value only when it is a known format, so
// arbitrary caller text never reaches hub_action_audit.
func auditFormat(format string) string {
	switch format {
	case security.SourceGeneric, security.SourceGovulncheck, security.SourceTrivy, security.SourceGitleaks, security.SourceSARIF:
		return format
	}
	return "unknown"
}

func (s *Server) defaultSecurityFormat(source string) string {
	if s.opts.SecurityWebhooks != nil {
		if f := s.opts.SecurityWebhooks.Format(source); f != "" {
			return f
		}
	}
	switch source {
	case security.SourceGeneric, security.SourceGovulncheck, security.SourceTrivy, security.SourceGitleaks, security.SourceSARIF:
		return source
	default:
		return security.SourceGeneric
	}
}

func resolveSecurityRepo(ctx context.Context, st hubstore.Store, ref string) (hubstore.Repo, error) {
	repo, err := st.GetRepo(ctx, ref)
	if err == nil {
		return repo, nil
	}
	if !errors.Is(err, hubstore.ErrNotFound) {
		return hubstore.Repo{}, err
	}
	repos, err := st.ListRepos(ctx)
	if err != nil {
		return hubstore.Repo{}, err
	}
	for _, r := range repos {
		if strings.EqualFold(r.RepoName, ref) {
			return r, nil
		}
	}
	return hubstore.Repo{}, hubstore.ErrNotFound
}

// SecurityFindingUpsertStore is the minimal hubstore.SecurityStore slice used
// by UpsertIngestedSecurityFinding.
type SecurityFindingUpsertStore interface {
	GetSecurityFindingByFingerprint(ctx context.Context, hubRepoID, fingerprint string) (hubstore.SecurityFinding, error)
	UpsertSecurityFinding(ctx context.Context, f hubstore.SecurityFinding) (hubstore.SecurityFinding, error)
}

// UpsertIngestedSecurityFinding scrubs, fingerprints, validates, asserts
// zero-echo, and upserts one ingested finding into st. If a finding with the
// same (hubRepoID, fingerprint) already exists under a different source, the
// stored source is preserved so push ingest cannot relabel an existing row
// (for example onto a poll-owned source). For non-admin callers (allowOverride
// == false), the stored severity and title are also preserved on cross-source
// collisions so another scanner cannot downgrade a finding below MinSeverity.
func UpsertIngestedSecurityFinding(ctx context.Context, st SecurityFindingUpsertStore, hubRepoID string, f security.Finding, now time.Time, allowOverride bool) (hubstore.SecurityFinding, error) {
	f = security.ScrubFinding(f)
	if f.Status == "" {
		f.Status = security.StatusOpen
	}
	f.Fingerprint = security.Fingerprint(f)
	if err := f.Validate(); err != nil {
		return hubstore.SecurityFinding{}, err
	}
	if err := security.AssertFindingClean(f); err != nil {
		return hubstore.SecurityFinding{}, err
	}
	detailJSON := "{}"
	if len(f.Detail) > 0 { // ScrubFinding already emptied it where it may not persist
		if b, err := json.Marshal(f.Detail); err == nil {
			detailJSON = string(b)
		}
	}
	row := hubstore.SecurityFinding{
		HubRepoID:        hubRepoID,
		Fingerprint:      f.Fingerprint,
		Kind:             string(f.Kind),
		Source:           f.Source,
		ExternalID:       f.ExternalID,
		Severity:         string(f.Severity),
		Status:           string(f.Status),
		Title:            f.Title,
		AdvisoryID:       f.AdvisoryID,
		PackageName:      f.PackageName,
		Ecosystem:        f.Ecosystem,
		InstalledVersion: f.InstalledVersion,
		FixedVersion:     f.FixedVersion,
		FilePath:         f.FilePath,
		LineNumber:       f.LineNumber,
		CommitSHA:        f.CommitSHA,
		RuleID:           f.RuleID,
		SecretType:       f.SecretType,
		FirstSeenAt:      now,
		LastSeenAt:       now,
		DetailJSON:       detailJSON,
	}
	existing, err := st.GetSecurityFindingByFingerprint(ctx, hubRepoID, row.Fingerprint)
	switch {
	case err == nil:
		if existing.Source != "" && existing.Source != row.Source {
			row.Source = existing.Source
			if !allowOverride {
				row.Severity = existing.Severity
				row.Title = existing.Title
			}
		}
	case !errors.Is(err, hubstore.ErrNotFound):
		return hubstore.SecurityFinding{}, err
	}
	return st.UpsertSecurityFinding(ctx, row)
}

func (s *Server) storeSecurityFindingsDirect(ctx context.Context, st hubstore.Store, hubRepoID string, findings []security.Finding, isAdmin bool) (SecurityIngestOutcome, error) {
	now := s.auth.now().UTC()
	out := SecurityIngestOutcome{
		Received:   len(findings),
		FindingIDs: make([]string, 0, len(findings)),
	}
	for _, f := range findings {
		saved, err := UpsertIngestedSecurityFinding(ctx, st, hubRepoID, f, now, isAdmin)
		if err != nil {
			return out, err
		}
		out.Stored++
		out.FindingIDs = append(out.FindingIDs, saved.FindingID)
	}
	return out, nil
}

func (s *Server) auditSecurityIngest(r *http.Request, hubRepoID, source, outcome, reason string, detail any) {
	if s.opts.Store == nil {
		return
	}
	err := s.audit(r.Context(), AuditEvent{
		Repo:    hubRepoID,
		Action:  actionSecurityIngest,
		Target:  security.ScrubLine(source, 128),
		Outcome: outcome,
		Reason:  security.ScrubLine(reason, 256),
		Detail:  detail,
	})
	if err != nil {
		s.log.Warn("audit of security ingest failed", "source", source, "outcome", outcome, "err", err)
	}
}

// securityReadRepo resolves {repoId} for the security read routes and checks
// it against the token's repository scope for every role
// (principalAllowsHubRepo), on top of the middleware gates. A store error
// answers 500 without its text.
func (s *Server) securityReadRepo(w http.ResponseWriter, r *http.Request) (hubstore.Store, hubstore.Repo, bool) {
	st := s.tokenStore(w)
	if st == nil {
		return nil, hubstore.Repo{}, false
	}
	repo, err := st.GetRepo(r.Context(), r.PathValue("repoId"))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "repo-not-found", "no such hub repository: "+security.SafeIdentifier(r.PathValue("repoId"), 128))
		return nil, hubstore.Repo{}, false
	case err != nil:
		s.log.Error("security read failed", "op", "get repo", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "repository lookup failed")
		return nil, hubstore.Repo{}, false
	}
	switch allowed, aerr := principalAllowsHubRepo(r, st, repo.HubRepoID); {
	case aerr != nil:
		s.log.Error("security read failed", "op", "repo scope", "err", aerr)
		writeError(w, http.StatusInternalServerError, "internal", "repository lookup failed")
		return nil, hubstore.Repo{}, false
	case !allowed:
		writeError(w, http.StatusForbidden, "forbidden", fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID))
		return nil, hubstore.Repo{}, false
	}
	return st, repo, true
}

// securityActionRepo is securityReadRepo for the audited mutation routes: a
// token outside the repository is refused 403 and audited denied.
func (s *Server) securityActionRepo(w http.ResponseWriter, r *http.Request, action string) (hubstore.Store, hubstore.Repo, bool) {
	st := s.tokenStore(w)
	if st == nil {
		return nil, hubstore.Repo{}, false
	}
	repo, err := st.GetRepo(r.Context(), r.PathValue("repoId"))
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "repo-not-found", "no such hub repository: "+security.SafeIdentifier(r.PathValue("repoId"), 128))
		return nil, hubstore.Repo{}, false
	case err != nil:
		s.log.Error("security action failed", "action", action, "op", "get repo", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "repository lookup failed")
		return nil, hubstore.Repo{}, false
	}
	if p, has := PrincipalFrom(r.Context()); !has || !p.AllowsRepo(repo.RepoName) {
		msg := fmt.Sprintf("token is not authorized for repository %q", repo.HubRepoID)
		s.deny(w, r, AuditEvent{Repo: repo.HubRepoID, Action: action}, http.StatusForbidden, "forbidden", msg)
		return nil, hubstore.Repo{}, false
	}
	return st, repo, true
}

// ---- Route 2: GET /api/v1/repos/{repoId}/security/summary ------------------

func (s *Server) handleSecuritySummary(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.securityReadRepo(w, r)
	if !ok {
		return
	}
	findings, err := st.ListSecurityFindings(r.Context(), hubstore.SecurityFindingFilter{HubRepoID: repo.HubRepoID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to list security findings")
		return
	}
	rotations, err := st.ListSecurityRotations(r.Context(), hubstore.SecurityRotationFilter{HubRepoID: repo.HubRepoID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to list security rotations")
		return
	}
	audits, err := st.ListSecurityAudits(r.Context(), repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to list security audits")
		return
	}

	resp := securitySummaryResponse{
		HubRepoID:  repo.HubRepoID,
		BySeverity: map[string]int{},
		ByKind:     map[string]int{},
		ByStatus:   map[string]int{},
		Audits:     make([]securityAuditView, 0, len(audits)),
	}
	for _, f := range findings {
		resp.ByStatus[f.Status]++
		switch security.Status(f.Status) {
		case security.StatusOpen, security.StatusTriaged, security.StatusPRLinked:
			resp.OpenTotal++
			resp.BySeverity[f.Severity]++
			resp.ByKind[f.Kind]++
			if f.Kind == string(security.KindSecretLeak) {
				resp.OpenSecretLeaks++
			}
		}
	}
	for _, rot := range rotations {
		if rot.Status == security.RotationPendingApproval || rot.Status == security.RotationRunning {
			resp.PendingRotations++
		}
	}
	for i, a := range audits {
		v := newSecurityAuditView(a)
		resp.Audits = append(resp.Audits, v)
		if i == 0 {
			cp := v
			resp.LastAudit = &cp
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- Route 3: GET /api/v1/repos/{repoId}/security/findings -----------------

func (s *Server) handleSecurityFindings(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.securityReadRepo(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	kind := strings.TrimSpace(q.Get("kind"))
	if kind != "" && !security.Kind(kind).Valid() {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid kind filter")
		return
	}
	severity := strings.TrimSpace(q.Get("severity"))
	if severity != "" && !security.Severity(severity).Valid() {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid severity filter")
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !security.Status(status).Valid() {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid status filter")
		return
	}
	source := strings.TrimSpace(q.Get("source"))

	rows, err := st.ListSecurityFindings(r.Context(), hubstore.SecurityFindingFilter{
		HubRepoID: repo.HubRepoID,
		Kind:      kind,
		Severity:  severity,
		Status:    status,
		Source:    source,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to list security findings")
		return
	}
	out := struct {
		HubRepoID string                `json:"hubRepoId"`
		Findings  []securityFindingView `json:"findings"`
	}{
		HubRepoID: repo.HubRepoID,
		Findings:  make([]securityFindingView, 0, len(rows)),
	}
	for _, f := range rows {
		out.Findings = append(out.Findings, newSecurityFindingView(f))
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- Route 4: GET /api/v1/repos/{repoId}/security/findings/{findingId} -----

func (s *Server) handleSecurityFindingGet(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.securityReadRepo(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.PathValue("findingId"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "findingId is required")
		return
	}
	row, err := st.GetSecurityFinding(r.Context(), repo.HubRepoID, id)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		writeError(w, http.StatusNotFound, "finding-not-found", "no such security finding: "+security.SafeIdentifier(id, 128))
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", "failed to load security finding")
		return
	}
	writeJSON(w, http.StatusOK, newSecurityFindingView(row))
}

// ---- Route 5: GET /api/v1/repos/{repoId}/security/rotations ----------------

var validRotationStatuses = []string{
	security.RotationPendingApproval,
	security.RotationRunning,
	security.RotationSucceeded,
	security.RotationFailed,
	security.RotationRejected,
	security.RotationCooldownBlocked,
}

func (s *Server) handleSecurityRotations(w http.ResponseWriter, r *http.Request) {
	st, repo, ok := s.securityReadRepo(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	rule := strings.TrimSpace(q.Get("rule"))
	status := strings.TrimSpace(q.Get("status"))
	if status != "" && !slices.Contains(validRotationStatuses, status) {
		writeError(w, http.StatusBadRequest, "bad-request", "invalid rotation status filter")
		return
	}
	rows, err := st.ListSecurityRotations(r.Context(), hubstore.SecurityRotationFilter{
		HubRepoID: repo.HubRepoID,
		RuleName:  rule,
		Status:    status,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to list security rotations")
		return
	}
	out := struct {
		HubRepoID string                 `json:"hubRepoId"`
		Rotations []securityRotationView `json:"rotations"`
	}{
		HubRepoID: repo.HubRepoID,
		Rotations: make([]securityRotationView, 0, len(rows)),
	}
	for _, rot := range rows {
		out.Rotations = append(out.Rotations, newSecurityRotationView(rot))
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- Route 6: POST /api/v1/repos/{repoId}/security/rotate ------------------

type securityRotateRequest struct {
	Rule             string `json:"rule"`
	Force            bool   `json:"force"`
	FindingID        string `json:"findingId"`
	LeaseID          string `json:"leaseId"`
	PreviousAccessor string `json:"previousAccessor"`
}

// handleSecurityRotate serves POST /api/v1/repos/{repoId}/security/rotate.
// Strictly human-only (RoleAdmin): RoleSupervisor is refused 403 by both
// humanOnlyRoute and requireHuman.
func (s *Server) handleSecurityRotate(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	st, repo, ok := s.securityActionRepo(w, r, actionSecurityRotate)
	if !ok {
		return
	}
	var body securityRotateRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.Rule = strings.TrimSpace(body.Rule)
	body.FindingID = strings.TrimSpace(body.FindingID)
	body.LeaseID = strings.TrimSpace(body.LeaseID)
	body.PreviousAccessor = strings.TrimSpace(body.PreviousAccessor)
	if body.Rule == "" {
		writeError(w, http.StatusBadRequest, "bad-request", "rule is required")
		return
	}
	if s.opts.SecurityRotator == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no security rotation executor is configured on this hub")
		return
	}
	// Until Execute proves the rule is configured, body.Rule is caller text:
	// AllowsRepo answers true for an unknown rule and ErrUnknownRule quotes it,
	// so every audit value and message carries ruleRef instead. The finding ID
	// is always recorded through SafeIdentifier.
	ruleRef := security.SafeIdentifier(body.Rule, 128)
	findingRef := security.SafeIdentifier(body.FindingID, 128)
	newEvent := func(rule, findingID string, extra map[string]any) AuditEvent {
		detail := map[string]any{
			"rule":      rule,
			"trigger":   security.RotationTriggerManual,
			"force":     body.Force,
			"findingId": findingID,
		}
		maps.Copy(detail, extra)
		return AuditEvent{Repo: repo.HubRepoID, Action: actionSecurityRotate, Target: rule, Detail: detail}
	}
	if !s.opts.SecurityRotator.AllowsRepo(body.Rule, repo.HubRepoID, repo.RepoName) {
		msg := fmt.Sprintf("rotation rule %q is not authorized for repository %q", ruleRef, repo.HubRepoID)
		s.deny(w, r, newEvent(ruleRef, findingRef, nil), http.StatusForbidden, "forbidden", msg)
		return
	}

	// A finding ID links the rotation to a finding only when the repo has it.
	recFindingID := ""
	if body.FindingID != "" {
		switch _, ferr := st.GetSecurityFinding(r.Context(), repo.HubRepoID, body.FindingID); {
		case ferr == nil:
			recFindingID = body.FindingID
		case !errors.Is(ferr, hubstore.ErrNotFound):
			s.log.Warn("read security finding for rotation failed", "repo", repo.HubRepoID, "err", security.ScrubLine(ferr.Error(), 256))
			s.fail(w, r, newEvent(ruleRef, findingRef, nil), http.StatusInternalServerError, "internal", "failed to read finding")
			return
		}
	}

	now := s.auth.now().UTC()
	lastRun, err := lastRotationRun(r.Context(), st, repo.HubRepoID, body.Rule)
	if err != nil {
		s.fail(w, r, newEvent(ruleRef, findingRef, nil), http.StatusInternalServerError, "internal", "failed to read rotation history")
		return
	}

	sum := sha256.Sum256([]byte(repo.HubRepoID + "\x00" + body.Rule + "\x00manual\x00" + now.Format(time.RFC3339Nano) + "\x00" + randomHex(4)))
	rotID := "rot-" + hex.EncodeToString(sum[:8])
	ev := newEvent(ruleRef, findingRef, map[string]any{"rotationId": rotID})

	execCtx, execCancel := detachedRotationCtx(r, securityRotateExecTimeout)
	defer execCancel()
	res, rerr := s.opts.SecurityRotator.Execute(execCtx, hubrotate.Request{
		Rule:             body.Rule,
		HubRepoID:        repo.HubRepoID,
		Trigger:          security.RotationTriggerManual,
		FindingID:        body.FindingID,
		LeaseID:          body.LeaseID,
		PreviousAccessor: body.PreviousAccessor,
		LastRun:          lastRun,
		Force:            body.Force,
		Approval:         hubrotate.ApprovalApproved,
	})
	finCtx, finCancel := detachedRotationCtx(r, securityRotateFinalizeTimeout)
	defer finCancel()
	fr := r.WithContext(finCtx)
	// A refusal quotes the rule it was given; mask the caller's text in it.
	refusal := func() string {
		return security.ScrubLine(strings.ReplaceAll(rerr.Error(), body.Rule, ruleRef), 256)
	}
	switch {
	case errors.Is(rerr, hubrotate.ErrUnknownRule):
		s.deny(w, fr, ev, http.StatusNotFound, "unknown-rule", "unknown rotation rule "+ruleRef)
		return
	case errors.Is(rerr, hubrotate.ErrUnknownAdapter):
		s.deny(w, fr, ev, http.StatusNotFound, "unknown-rule", refusal())
		return
	case errors.Is(rerr, hubrotate.ErrInvalidRequest):
		s.deny(w, fr, ev, http.StatusBadRequest, "bad-request", refusal())
		return
	case errors.Is(rerr, hubrotate.ErrApprovalRequired):
		s.deny(w, fr, ev, http.StatusConflict, "approval-required", refusal())
		return
	}
	// Execute resolved the rule, so body.Rule is a configured name.
	configured := security.ScrubLine(body.Rule, 128)
	ev.Target = configured
	if detail, ok := ev.Detail.(map[string]any); ok {
		detail["rule"] = configured
	}

	backend := string(res.Backend)
	if backend == "" {
		backend = security.RotationBackendAdapter
	}
	done := s.auth.now().UTC()
	rec := hubstore.SecurityRotation{
		RotationID:   rotID,
		HubRepoID:    repo.HubRepoID,
		RuleName:     body.Rule,
		TriggerKind:  security.RotationTriggerManual,
		FindingID:    recFindingID,
		Backend:      backend,
		Status:       rotationStatusFromResult(res, rerr),
		VerifyPassed: res.VerifyPassed,
		Actor:        actor(r),
		StartedAt:    now,
		CompletedAt:  &done,
	}
	if rerr != nil {
		rec.ErrorMessage = security.ScrubText(rerr.Error(), security.MaxFieldBytes)
	}
	if saved, uerr := st.UpsertSecurityRotation(finCtx, rec); uerr == nil {
		rec = saved
	} else {
		s.log.Warn("persist manual security rotation failed", "repo", repo.HubRepoID, "rule", body.Rule, "err", uerr)
	}
	s.publish(ChangeSecurity, repo.HubRepoID)

	if errors.Is(rerr, hubrotate.ErrRotationCooldown) {
		s.deny(w, fr, ev, http.StatusConflict, "rotation-cooldown", security.ScrubLine(rerr.Error(), 256))
		return
	}
	if rerr != nil {
		safeErr := security.ScrubLine(rerr.Error(), 256)
		ev.Outcome, ev.Reason = AuditFailed, safeErr
		s.auditBestEffort(fr, ev)
		writeJSON(w, http.StatusBadGateway, struct {
			Error    string               `json:"error"`
			Message  string               `json:"message"`
			Rotation securityRotationView `json:"rotation"`
		}{"rotation-failed", safeErr, newSecurityRotationView(rec)})
		return
	}
	s.succeed(w, fr, ev, http.StatusOK, newSecurityRotationView(rec))
}

const (
	// securityRotateExecTimeout bounds a detached security rotation Execute
	// call (up to two hubrotate.DefaultTimeout command stages plus margin).
	securityRotateExecTimeout = 2*hubrotate.DefaultTimeout + time.Minute
	// securityRotateFinalizeTimeout bounds the post-Execute rotation and audit
	// persistence, which must outlive both the HTTP request and Execute.
	securityRotateFinalizeTimeout = 30 * time.Second
)

// detachedRotationCtx returns a context carrying r's values (principal) but
// not its cancellation, bounded by timeout.
func detachedRotationCtx(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
}

func lastRotationRun(ctx context.Context, st hubstore.Store, hubRepoID, ruleName string) (time.Time, error) {
	rows, err := st.ListSecurityRotations(ctx, hubstore.SecurityRotationFilter{
		HubRepoID: hubRepoID,
		RuleName:  ruleName,
	})
	if err != nil {
		return time.Time{}, err
	}
	var last time.Time
	for _, r := range rows {
		switch r.Status {
		case security.RotationRunning, security.RotationSucceeded:
			if r.StartedAt.After(last) {
				last = r.StartedAt
			}
		case security.RotationFailed:
			if !rotationNeverExecuted(r) && r.StartedAt.After(last) {
				last = r.StartedAt
			}
		}
	}
	return last, nil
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

func rotationStatusFromResult(res hubrotate.Result, err error) string {
	if res.Status != "" {
		return string(res.Status)
	}
	switch {
	case err == nil:
		return security.RotationSucceeded
	case errors.Is(err, hubrotate.ErrRotationCooldown):
		return security.RotationCooldownBlocked
	default:
		return security.RotationFailed
	}
}

// ---- Route 7: POST /api/v1/repos/{repoId}/security/audit -------------------

func (s *Server) handleSecurityAudit(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.securityActionRepo(w, r, actionSecurityAudit)
	if !ok {
		return
	}
	if s.opts.SecurityAuditor == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no security auditor is configured on this hub")
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionSecurityAudit, Target: repo.HubRepoID}
	audit, err := s.opts.SecurityAuditor.TriggerAudit(r.Context(), repo)
	if err != nil {
		// The audit trail keeps the scrubbed cause; the answer names none,
		// since it may carry store error text.
		safeErr := security.ScrubLine(err.Error(), 256)
		s.log.Warn("security audit failed", "repo", repo.HubRepoID, "err", safeErr)
		ev.Outcome, ev.Reason = AuditFailed, safeErr
		s.auditBestEffort(r, ev)
		writeError(w, http.StatusBadGateway, "audit-error", "security audit failed")
		return
	}
	ev.Target = audit.AuditID
	ev.Detail = map[string]any{
		"auditId":      audit.AuditID,
		"status":       audit.Status,
		"beadId":       audit.BeadID,
		"matchedPaths": audit.MatchedPathsCount,
	}
	s.publish(ChangeSecurity, repo.HubRepoID)
	s.succeed(w, r, ev, http.StatusOK, newSecurityAuditView(audit))
}
