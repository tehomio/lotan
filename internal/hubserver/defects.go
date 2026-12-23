package hubserver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// The escaped-defect HTTP APIs: the webhook ingest, the defect, soak and
// retro reads and writes, the storm resume, and the runtime rollback. Every
// route is reached only by an admin or a supervisor whose token scope allows
// the repository (requireAuth/supervisorAdmitted, re-checked by actionRepo),
// except the ingest, which also admits the per-source webhook secret, and
// the resume, which only an admin may call. A route whose backend is not
// configured answers 501 (no defects flow) or 503 (no deploy executor).

// Audit action names of the defect routes.
const (
	actionDefectIngest = "defect.ingest"
	actionDefectRetro  = "defect.retro"
	actionDefectResume = "defect.resume"
	actionDeployRoll   = "deploy.rollback"
)

// Bounds of the defect routes.
const (
	defaultDefectLimit = 100
	maxDefectLimit     = 500
	defectEventLimit   = 50
	retroScanLimit     = 500
	// maxSiblingBeads caps the sibling defect beads one retro files, besides
	// the repository's open-defect cap.
	maxSiblingBeads = 5
	// rolloutActor is the principal name server-side post-deploy holds and
	// soak writes carry.
	rolloutActor = ActorHubServer
)

// DefectWebhookHandler authenticates and ingests the defect webhooks of
// POST /api/v1/defects/ingest/{source}.
type DefectWebhookHandler interface {
	// Authenticate reports whether token is source's webhook secret, in
	// constant time; an unknown or disabled source is (false, nil).
	Authenticate(ctx context.Context, source, token string) (bool, error)
	// AllowsSupervisor reports whether a supervisor scoped by allowsRepo may
	// post to source; an unknown or disabled source is (false, nil).
	AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error)
	// Mapper is the source's vendor mapper; false for an unknown or disabled
	// source.
	Mapper(source string) (defects.SourceKind, bool)
	// IngestDefectEvents records the sanitized events of one delivery.
	IngestDefectEvents(ctx context.Context, source string, events []defects.Event) (DefectIngestSummary, error)
}

// DefectIngestSummary is the outcome of one defect webhook delivery.
type DefectIngestSummary struct {
	// HubRepoID is the repository the source feeds.
	HubRepoID string
	Items     []DefectIngestItem
	// Wakes counts the supervisor wakes the delivery raised.
	Wakes int
}

// DefectIngestItem is one recorded event.
type DefectIngestItem struct {
	DefectID    string
	Fingerprint string
	Status      string
	BeadID      string
	// Correlated is set when the event collapsed onto an active soak.
	Correlated bool
}

// DefectsStatus is a repository's circuit-breaker state.
type DefectsStatus struct {
	StormPaused   bool
	StormPausedAt time.Time
	Halted        bool
	HaltReason    string
	AutoDrains    int
	// MaxOpenDefects is the repository's open-defect cap.
	MaxOpenDefects int
}

// DefectsBackend is the server's escaped-defect flow, as the HTTP routes see
// it; the supervisor host implements it. A nil backend answers 501.
type DefectsBackend interface {
	// Status reports hubRepoID's breaker state.
	Status(ctx context.Context, hubRepoID string) (DefectsStatus, error)
	// Resume clears hubRepoID's storm pause and failed-rollback halt.
	Resume(ctx context.Context, hubRepoID string) error
	// DeployRegression reports a failed post-deploy verification or a
	// rollback of soak to the flow, which files its forward-fix bead and, for
	// a failed rollback, escalates and halts.
	DeployRegression(ctx context.Context, hubRepoID string, soak hubstore.DeploySoak, reason string) error
}

// PostDeployer is the optional Deployer capability of running a deploy
// adapter's verify_command and rollback_command; *hubdeploy.Executor
// implements it.
type PostDeployer interface {
	ExecuteVerify(ctx context.Context, req hubdeploy.Request) (hubdeploy.Result, error)
	ExecuteRollback(ctx context.Context, req hubdeploy.Request) (hubdeploy.RollbackResult, error)
	AdapterConfig(name string) (hubdeploy.DeployAdapterConfig, bool)
}

var _ PostDeployer = (*hubdeploy.Executor)(nil)

// ---- shared post-deploy verify, soak and rollback ----

// PostDeployStore is the store a post-deploy run reads and writes.
type PostDeployStore interface {
	UpsertDeploySoak(ctx context.Context, s hubstore.DeploySoak) error
	LastHealthyDeploySoak(ctx context.Context, hubRepoID string) (hubstore.DeploySoak, bool, error)
	GetReleaseTrain(ctx context.Context, hubRepoID string) (hubstore.ReleaseTrain, error)
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
}

// PostDeploy is one repository's post-deploy runner: the single
// implementation of verify, soak and auto-rollback shared by the deploy
// route (handleDeploy) and the server's deploy flow runner.
type PostDeploy struct {
	Exec  PostDeployer
	Store PostDeployStore
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// OnHold, when set, is told the repository's release-train holds changed.
	OnHold func(hubRepoID string)
	// Lock, when set, serializes setHolds against other per-repository
	// release-state writers (e.g. Server.lockReleaseState). Left nil when
	// Rollback may be invoked from a caller that already holds that lock.
	Lock func(hubRepoID string) func()
	// Audit, when set, records hub-initiated hold audit rows (e.g. via
	// Server.audit with WithHubActor). When nil, setHolds falls back to
	// Store.AppendAudit if Store implements it.
	Audit func(ctx context.Context, ev AuditEvent) error
	// NoSoakWatch records a verified deploy healthy at once instead of
	// opening a soak window: set when no defects flow is hosted to promote
	// or breach it.
	NoSoakWatch bool
}

func (p PostDeploy) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// PostDeployRequest names the deploy that just succeeded.
type PostDeployRequest struct {
	Adapter   string
	HubRepoID string
	// Bead is the deploy bead, when there is one.
	Bead string
	// DeploySHA is the commit now live; PreviousSHA the one it replaced.
	// An unset PreviousSHA falls back to the last healthy soak's commit.
	DeploySHA   string
	PreviousSHA string
}

// PostDeployResult is the outcome of Run.
type PostDeployResult struct {
	// Configured is false when the adapter declares neither a verify_command
	// nor a soak_window: nothing ran and nothing was recorded.
	Configured bool
	// Soak is the persisted soak window.
	Soak hubstore.DeploySoak
	// Verify is the smoke check's result; nil when none ran.
	Verify *hubdeploy.Result
	// VerifyFailed is set when the smoke check failed (the deploy was rolled
	// back, or could not be).
	VerifyFailed bool
	// Rollback is the rollback's result; nil when none ran.
	Rollback *hubdeploy.RollbackResult
	// RolledBack is set when the rollback restored and verified the previous
	// commit; RollbackFailed when it did not.
	RolledBack     bool
	RollbackFailed bool
	// Reason says why a rollback ran.
	Reason string
}

// Run verifies a deploy that succeeded and opens its soak window. A failed
// smoke check rolls the runtime back to the previous commit with the
// adapter's rollback_command (re-verifying it) and sets deploy_hold and
// release_hold; Lotan never reverts main. A non-nil error is a store failure;
// the result still says what ran.
func (p PostDeploy) Run(ctx context.Context, req PostDeployRequest) (PostDeployResult, error) {
	cfg, ok := p.Exec.AdapterConfig(req.Adapter)
	if !ok || (len(cfg.VerifyCommand) == 0 && cfg.SoakWindow == 0) {
		return PostDeployResult{}, nil
	}
	res := PostDeployResult{Configured: true}
	started := p.now()
	previous := req.PreviousSHA
	if previous == "" {
		last, found, err := p.Store.LastHealthyDeploySoak(ctx, req.HubRepoID)
		if err != nil {
			return res, fmt.Errorf("reading the last healthy deploy: %w", err)
		}
		if found && last.DeploySHA != req.DeploySHA {
			previous = last.DeploySHA
		}
	}
	soak := hubstore.DeploySoak{
		SoakID: "soak-" + randomHex(8), HubRepoID: req.HubRepoID, Adapter: req.Adapter, DeployBeadID: req.Bead,
		DeploySHA: req.DeploySHA, PreviousSHA: previous, Status: string(defects.SoakVerifying),
		ErrorThreshold: cfg.SoakErrorThreshold, StartedAt: started, SoakEndsAt: started.Add(cfg.SoakWindow),
	}
	res.Soak = soak
	if err := p.Store.UpsertDeploySoak(ctx, soak); err != nil {
		return res, fmt.Errorf("recording the deploy soak: %w", err)
	}
	hreq := hubdeploy.Request{
		Adapter: req.Adapter, HubRepoID: req.HubRepoID, Bead: req.Bead, DeploySHA: req.DeploySHA, PreviousDeploySHA: previous,
	}
	if len(cfg.VerifyCommand) > 0 {
		vres, err := p.Exec.ExecuteVerify(ctx, hreq)
		res.Verify = &vres
		if err != nil {
			res.VerifyFailed = true
			res.Reason = "post-deploy verify_command failed: " + describeVerify(vres, err)
		}
	}
	if !res.VerifyFailed {
		done := p.now()
		if cfg.SoakWindow > 0 && !p.NoSoakWatch {
			soak.Status, soak.StartedAt, soak.SoakEndsAt = string(defects.SoakSoaking), done, done.Add(cfg.SoakWindow)
		} else {
			soak.Status, soak.CompletedAt, soak.SoakEndsAt = string(defects.SoakHealthy), &done, done
		}
		soak.DetailJSON = soakDetail(res.Verify, nil)
		res.Soak = soak
		if err := p.Store.UpsertDeploySoak(ctx, soak); err != nil {
			return res, fmt.Errorf("recording the deploy soak: %w", err)
		}
		return res, nil
	}
	// The rollback and its bookkeeping outlive a caller that went away: a
	// half-rolled-back runtime is worse than a slow response.
	rctx := context.WithoutCancel(ctx)
	soak, rr, err := p.Rollback(rctx, soak, res.Reason)
	res.Soak, res.Rollback = soak, rr
	res.RolledBack = soak.Status == string(defects.SoakRolledBack)
	res.RollbackFailed = soak.Status == string(defects.SoakRollbackFailed)
	return res, err
}

// Rollback rolls soak's deploy back to soak.PreviousSHA with the adapter's
// rollback_command and re-verifies it, then records the soak rolled_back (or
// rollback_failed when the command or the re-verification failed) and sets
// deploy_hold and release_hold, which stay set either way. The returned soak
// is the persisted one; a non-nil error is a store failure.
func (p PostDeploy) Rollback(ctx context.Context, soak hubstore.DeploySoak, reason string) (hubstore.DeploySoak, *hubdeploy.RollbackResult, error) {
	rr, err := p.Exec.ExecuteRollback(ctx, hubdeploy.Request{
		Adapter: soak.Adapter, HubRepoID: soak.HubRepoID, Bead: soak.DeployBeadID,
		DeploySHA: soak.DeploySHA, PreviousDeploySHA: soak.PreviousSHA,
	})
	outcome := defects.RollbackOutcome{CommandOK: rr.RolledBack, VerifyRan: rr.Verify != nil, VerifyOK: rr.VerifyPassed}
	if err != nil {
		outcome = defects.RollbackOutcome{}
		reason = strings.TrimSpace(reason + "; rollback did not run: " + err.Error())
	}
	verdict := defects.FailedRollbackBreaker(outcome)
	done := p.now()
	soak.Status, soak.CompletedAt, soak.RollbackReason = string(verdict.SoakStatus), &done, bound(reason, maxActionReasonBytes)
	soak.DetailJSON = soakDetail(nil, &rr)
	holdReason := fmt.Sprintf("deploy %s was rolled back to %s: %s", shortSHA(soak.DeploySHA), shortSHA(soak.PreviousSHA), reason)
	if verdict.Failed {
		holdReason = fmt.Sprintf("rollback of deploy %s failed: %s", shortSHA(soak.DeploySHA), reason)
	}
	var errs []error
	if err := p.Store.UpsertDeploySoak(ctx, soak); err != nil {
		errs = append(errs, fmt.Errorf("recording the rolled-back soak: %w", err))
	}
	if err := p.setHolds(ctx, soak.HubRepoID, holdReason, done); err != nil {
		errs = append(errs, fmt.Errorf("setting the release holds: %w", err))
	}
	return soak, &rr, errors.Join(errs...)
}

// setHolds sets deploy_hold and release_hold on hubRepoID's release train.
func (p PostDeploy) setHolds(ctx context.Context, hubRepoID, reason string, at time.Time) error {
	if p.Lock != nil {
		unlock := p.Lock(hubRepoID)
		defer unlock()
	}
	rt, err := p.Store.GetReleaseTrain(ctx, hubRepoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		rt, err = hubstore.ReleaseTrain{HubRepoID: hubRepoID, Mode: hubstore.ModePatchOnly}, nil
	}
	if err != nil {
		return err
	}
	rt.DeployHold, rt.ReleaseHold = true, true
	rt.HoldReason, rt.UpdatedBy, rt.UpdatedAt = bound(reason, maxActionReasonBytes), rolloutActor, at
	if err := p.Store.UpsertReleaseTrain(ctx, rt); err != nil {
		return err
	}
	p.auditHold(ctx, hubRepoID, rt.HoldReason, at)
	if p.OnHold != nil {
		p.OnHold(hubRepoID)
	}
	return nil
}

// auditHold records a hub-initiated release_train.hold audit row best-effort
// under the reserved hub actor name, never empty or "unauthenticated".
func (p PostDeploy) auditHold(ctx context.Context, hubRepoID, reason string, at time.Time) {
	ev := AuditEvent{
		Repo:    hubRepoID,
		Action:  actionReleaseTrainHold,
		Target:  hubRepoID,
		Outcome: AuditOK,
		Reason:  reason,
		Detail:  map[string]any{"deployHold": true, "releaseHold": true},
	}
	if p.Audit != nil {
		_ = p.Audit(ctx, ev)
		return
	}
	auditor, ok := p.Store.(interface {
		AppendAudit(context.Context, hubstore.AuditEntry) (hubstore.AuditEntry, error)
	})
	if !ok {
		return
	}
	detail, _ := json.Marshal(ev.Detail)
	_, _ = auditor.AppendAudit(ctx, hubstore.AuditEntry{
		At:         at,
		ActorRole:  "system",
		ActorName:  rolloutActor,
		HubRepoID:  hubRepoID,
		Action:     ev.Action,
		Target:     ev.Target,
		Outcome:    ev.Outcome,
		Reason:     redact.Secrets(ev.Reason),
		DetailJSON: string(detail),
	})
}

// describeVerify is a short, output-free description of a failed verify.
func describeVerify(res hubdeploy.Result, err error) string {
	switch {
	case res.TimedOut:
		return "timed out"
	case res.ExitCode != 0:
		return "exited " + strconv.Itoa(res.ExitCode)
	}
	return err.Error()
}

// soakDetail is the soak's detail_json: exit codes and durations only, never
// command output.
func soakDetail(verify *hubdeploy.Result, rollback *hubdeploy.RollbackResult) string {
	detail := map[string]any{}
	phase := func(r hubdeploy.Result) map[string]any {
		return map[string]any{"exitCode": r.ExitCode, "timedOut": r.TimedOut, "durationMs": r.Duration.Milliseconds()}
	}
	if verify != nil {
		detail["verify"] = phase(*verify)
	}
	if rollback != nil {
		rb := map[string]any{"command": phase(rollback.Rollback), "rolledBack": rollback.RolledBack, "verifyPassed": rollback.VerifyPassed}
		if rollback.Verify != nil {
			rb["verify"] = phase(*rollback.Verify)
		}
		detail["rollback"] = rb
	}
	b, err := json.Marshal(detail)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func shortSHA(sha string) string {
	if sha == "" {
		return "(unknown)"
	}
	return sha[:min(len(sha), 12)]
}

func bound(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}

// regressionTimeout bounds telling the defects flow of a rollback or failed
// deploy once the runtime changed, after the caller's context may be gone.
const regressionTimeout = 30 * time.Second

// postDeploy builds the route's post-deploy runner, or nil when the deploy
// executor cannot verify or roll back.
func (s *Server) postDeploy() *PostDeploy {
	pd, ok := s.opts.Deployer.(PostDeployer)
	if !ok || s.opts.Store == nil {
		return nil
	}
	return &PostDeploy{
		Exec: pd, Store: s.opts.Store, Now: s.auth.now,
		// Without the defects flow nothing promotes a soak, so a verified
		// deploy is recorded healthy at once.
		NoSoakWatch: s.opts.Defects == nil,
		OnHold:      func(hubRepoID string) { s.publish(ChangeReleaseTrain, hubRepoID) },
		Lock:        s.lockReleaseState,
		Audit: func(ctx context.Context, ev AuditEvent) error {
			return s.audit(WithHubActor(ctx, ActorHubServer), ev)
		},
	}
}

// postDeployView is the post-deploy outcome a deploy response carries.
type postDeployView struct {
	SoakID         string `json:"soakId"`
	Status         string `json:"status"`
	DeploySHA      string `json:"deploySha,omitempty"`
	PreviousSHA    string `json:"previousSha,omitempty"`
	VerifyFailed   bool   `json:"verifyFailed"`
	RolledBack     bool   `json:"rolledBack"`
	RollbackFailed bool   `json:"rollbackFailed"`
	Reason         string `json:"reason,omitempty"`
}

func newPostDeployView(r PostDeployResult) *postDeployView {
	if !r.Configured {
		return nil
	}
	return &postDeployView{
		SoakID: r.Soak.SoakID, Status: r.Soak.Status, DeploySHA: r.Soak.DeploySHA, PreviousSHA: r.Soak.PreviousSHA,
		VerifyFailed: r.VerifyFailed, RolledBack: r.RolledBack, RollbackFailed: r.RollbackFailed, Reason: r.Reason,
	}
}

// ---- views ----

type defectOriginView struct {
	Epic       string `json:"epic"`
	Bead       string `json:"bead"`
	Commit     string `json:"commit"`
	Confidence string `json:"confidence"`
}

type defectView struct {
	DefectID        string           `json:"defectId"`
	HubRepoID       string           `json:"hubRepoId"`
	Fingerprint     string           `json:"fingerprint"`
	SourceKind      string           `json:"sourceKind"`
	Service         string           `json:"service"`
	Severity        string           `json:"severity"`
	Status          string           `json:"status"`
	Title           string           `json:"title"`
	BeadID          string           `json:"beadId"`
	SoakID          string           `json:"soakId"`
	DeploySHA       string           `json:"deploySha"`
	FixPRNumber     int              `json:"fixPrNumber"`
	FixDeploySHA    string           `json:"fixDeploySha"`
	FixAttempts     int              `json:"fixAttempts"`
	RecurrenceCount int              `json:"recurrenceCount"`
	OccurrenceCount int              `json:"occurrenceCount"`
	Origin          defectOriginView `json:"origin"`
	EscapeClass     string           `json:"escapeClass"`
	FirstSeenAt     string           `json:"firstSeenAt"`
	LastSeenAt      string           `json:"lastSeenAt"`
	ResolvedAt      string           `json:"resolvedAt,omitempty"`
	Evidence        json.RawMessage  `json:"evidence"`
}

func newDefectView(d hubstore.Defect) defectView {
	v := defectView{
		DefectID: d.DefectID, HubRepoID: d.HubRepoID, Fingerprint: d.Fingerprint, SourceKind: d.SourceKind,
		Service: d.Service, Severity: d.Severity, Status: d.Status, Title: d.Title, BeadID: d.BeadID, SoakID: d.SoakID,
		DeploySHA: d.DeploySHA, FixPRNumber: d.FixPRNumber, FixDeploySHA: d.FixDeploySHA, FixAttempts: d.FixAttempts,
		RecurrenceCount: d.RecurrenceCount, OccurrenceCount: d.OccurrenceCount,
		Origin:      defectOriginView{Epic: d.OriginEpic, Bead: d.OriginBead, Commit: d.OriginCommit, Confidence: d.OriginConfidence},
		EscapeClass: d.EscapeClass, FirstSeenAt: formatTime(d.FirstSeenAt), LastSeenAt: formatTime(d.LastSeenAt),
		Evidence: rawJSON(d.EvidenceJSON),
	}
	if d.ResolvedAt != nil {
		v.ResolvedAt = formatTime(*d.ResolvedAt)
	}
	return v
}

type defectEventView struct {
	EventID     string          `json:"eventId"`
	Source      string          `json:"source"`
	SourceKind  string          `json:"sourceKind"`
	Fingerprint string          `json:"fingerprint"`
	DeploySHA   string          `json:"deploySha"`
	SoakID      string          `json:"soakId"`
	Severity    string          `json:"severity"`
	OccurredAt  string          `json:"occurredAt"`
	IngestedAt  string          `json:"ingestedAt"`
	Payload     json.RawMessage `json:"payload"`
}

type defectRetroView struct {
	RetroID       string          `json:"retroId"`
	DefectID      string          `json:"defectId"`
	OriginEpic    string          `json:"originEpic"`
	EscapeStage   string          `json:"escapeStage"`
	EscapeClass   string          `json:"escapeClass"`
	Summary       string          `json:"summary"`
	SiblingsFound int             `json:"siblingsFound"`
	SiblingsFiled int             `json:"siblingsFiled"`
	Tier2Eligible bool            `json:"tier2Eligible"`
	Tier2BeadID   string          `json:"tier2BeadId"`
	CreatedAt     string          `json:"createdAt"`
	Report        json.RawMessage `json:"report"`
}

func newDefectRetroView(r hubstore.DefectRetro) defectRetroView {
	return defectRetroView{
		RetroID: r.RetroID, DefectID: r.DefectID, OriginEpic: r.OriginEpic, EscapeStage: r.EscapeStage,
		EscapeClass: r.EscapeClass, Summary: r.Summary, SiblingsFound: r.SiblingsFound, SiblingsFiled: r.SiblingsFiled,
		Tier2Eligible: r.Tier2Eligible, Tier2BeadID: r.Tier2BeadID, CreatedAt: formatTime(r.CreatedAt),
		Report: rawJSON(r.ReportJSON),
	}
}

type soakView struct {
	SoakID         string          `json:"soakId"`
	HubRepoID      string          `json:"hubRepoId"`
	Adapter        string          `json:"adapter"`
	DeployBeadID   string          `json:"deployBeadId"`
	DeploySHA      string          `json:"deploySha"`
	PreviousSHA    string          `json:"previousSha"`
	Status         string          `json:"status"`
	ErrorCount     int             `json:"errorCount"`
	ErrorThreshold int             `json:"errorThreshold"`
	StartedAt      string          `json:"startedAt"`
	SoakEndsAt     string          `json:"soakEndsAt"`
	CompletedAt    string          `json:"completedAt,omitempty"`
	RollbackReason string          `json:"rollbackReason"`
	Detail         json.RawMessage `json:"detail"`
}

func newSoakView(d hubstore.DeploySoak) soakView {
	v := soakView{
		SoakID: d.SoakID, HubRepoID: d.HubRepoID, Adapter: d.Adapter, DeployBeadID: d.DeployBeadID, DeploySHA: d.DeploySHA,
		PreviousSHA: d.PreviousSHA, Status: d.Status, ErrorCount: d.ErrorCount, ErrorThreshold: d.ErrorThreshold,
		StartedAt: formatTime(d.StartedAt), SoakEndsAt: formatTime(d.SoakEndsAt), RollbackReason: d.RollbackReason,
		Detail: rawJSON(d.DetailJSON),
	}
	if d.CompletedAt != nil {
		v.CompletedAt = formatTime(*d.CompletedAt)
	}
	return v
}

type defectsStatusView struct {
	StormPaused    bool   `json:"stormPaused"`
	StormPausedAt  string `json:"stormPausedAt,omitempty"`
	Halted         bool   `json:"halted"`
	HaltReason     string `json:"haltReason,omitempty"`
	AutoDrains     int    `json:"autoDrains"`
	MaxOpenDefects int    `json:"maxOpenDefects"`
}

func newDefectsStatusView(s DefectsStatus) defectsStatusView {
	return defectsStatusView{
		StormPaused: s.StormPaused, StormPausedAt: formatTime(s.StormPausedAt), Halted: s.Halted, HaltReason: s.HaltReason,
		AutoDrains: s.AutoDrains, MaxOpenDefects: s.MaxOpenDefects,
	}
}

// ---- helpers ----

// defectsOr501 returns the defect backend, or writes a 501 when the hub does
// not run the defects flow.
func (s *Server) defectsOr501(w http.ResponseWriter) DefectsBackend {
	if s.opts.Defects == nil {
		writeError(w, http.StatusNotImplemented, "not-implemented", "the defects flow is not enabled on this hub")
		return nil
	}
	return s.opts.Defects
}

// auditDefectIngest records a defect.ingest row in hub_action_audit. Best
// effort, like auditAlertWebhook.
func (s *Server) auditDefectIngest(r *http.Request, source, outcome, reason string, detail any) {
	if s.opts.Store == nil {
		return
	}
	ev := AuditEvent{Action: actionDefectIngest, Target: source, Outcome: outcome, Reason: reason, Detail: detail}
	if m, ok := detail.(map[string]any); ok {
		ev.Repo, _ = m["hubRepoId"].(string)
	}
	if err := s.audit(r.Context(), ev); err != nil {
		s.log.Warn("audit of defect ingest failed", "source", source, "outcome", outcome, "err", err)
	}
}

// listLimit reads ?limit= (1..maxDefectLimit), defaulting to def.
func listLimit(r *http.Request, def int) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxDefectLimit {
		return 0, false
	}
	return n, true
}

// ---- ingest ----

// handleDefectIngest serves POST /api/v1/defects/ingest/{source}: the
// source's mapper normalizes, redacts and fingerprints the delivery, and the
// defects flow records every event.
func (s *Server) handleDefectIngest(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, defects.MaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.auditDefectIngest(r, source, AuditFailed, "request body over 1 MiB", nil)
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return
		}
		s.auditDefectIngest(r, source, AuditFailed, "request body read error", nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	kind, ok := s.opts.DefectWebhooks.Mapper(source)
	if !ok {
		s.auditDefectIngest(r, source, AuditFailed, "unknown defect source", nil)
		writeError(w, http.StatusNotFound, "unknown-source", "no such defect webhook: "+source)
		return
	}
	events, err := defects.NormalizeWebhook(kind, body, defects.NormalizeOptions{
		Source: source, DeliveryID: randomHex(8), Now: s.auth.now().UTC(),
	})
	if err != nil {
		s.auditDefectIngest(r, source, AuditFailed, err.Error(), nil)
		if errors.Is(err, defects.ErrBodyTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return
		}
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	sum := DefectIngestSummary{}
	if len(events) > 0 {
		if sum, err = s.opts.DefectWebhooks.IngestDefectEvents(r.Context(), source, events); err != nil {
			s.log.Warn("defect ingest failed", "source", source, "err", err)
			s.auditDefectIngest(r, source, AuditFailed, err.Error(), map[string]any{"received": len(events), "hubRepoId": sum.HubRepoID})
			writeError(w, http.StatusInternalServerError, "internal", "defect ingest failed")
			return
		}
	}
	s.auditDefectIngest(r, source, AuditOK, "", map[string]any{
		"hubRepoId": sum.HubRepoID, "received": len(events), "recorded": len(sum.Items), "wakes": sum.Wakes,
	})
	if sum.HubRepoID != "" {
		s.publish(ChangeDefects, sum.HubRepoID)
	}
	type item struct {
		DefectID    string `json:"defectId"`
		Fingerprint string `json:"fingerprint"`
		Status      string `json:"status"`
		BeadID      string `json:"beadId"`
		Correlated  bool   `json:"correlated"`
	}
	items := make([]item, 0, len(sum.Items))
	correlated := 0
	for _, it := range sum.Items {
		items = append(items, item(it))
		if it.Correlated {
			correlated++
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Source     string `json:"source"`
		HubRepoID  string `json:"hubRepoId"`
		Received   int    `json:"received"`
		Recorded   int    `json:"recorded"`
		Correlated int    `json:"correlated"`
		Wakes      int    `json:"wakes"`
		Defects    []item `json:"defects"`
	}{source, sum.HubRepoID, len(events), len(sum.Items), correlated, sum.Wakes, items})
}

// ---- reads ----

// handleDefectList serves GET /api/v1/repos/{repoId}/defects?status=&originEpic=&limit=.
func (s *Server) handleDefectList(w http.ResponseWriter, r *http.Request) {
	backend := s.defectsOr501(w)
	if backend == nil {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDefectList)
	if !ok {
		return
	}
	limit, ok := listLimit(r, defaultDefectLimit)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be an integer in 1..%d", maxDefectLimit))
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	if status != "" && !validDefectStatus(status) {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("unknown defect status %q", status))
		return
	}
	list, err := st.ListDefects(r.Context(), hubstore.DefectFilter{
		HubRepoID: repo.HubRepoID, Status: status, OriginEpic: q.Get("originEpic"), Limit: limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	state, err := backend.Status(r.Context(), repo.HubRepoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := struct {
		HubRepoID string            `json:"hubRepoId"`
		Status    defectsStatusView `json:"status"`
		Defects   []defectView      `json:"defects"`
	}{repo.HubRepoID, newDefectsStatusView(state), make([]defectView, 0, len(list))}
	for _, d := range list {
		out.Defects = append(out.Defects, newDefectView(d))
	}
	writeJSON(w, http.StatusOK, out)
}

// actionDefectList names the read routes in a denied audit row.
const actionDefectList = "defect.read"

func validDefectStatus(s string) bool {
	switch defects.DefectStatus(s) {
	case defects.DefectOpen, defects.DefectRemediating, defects.DefectFixed, defects.DefectSoaking,
		defects.DefectResolved, defects.DefectUnreproducible, defects.DefectOscillating, defects.DefectSuppressed:
		return true
	}
	return false
}

// handleDefectGet serves GET /api/v1/repos/{repoId}/defects/{defectId}: the
// defect with its recent events and escape retros.
func (s *Server) handleDefectGet(w http.ResponseWriter, r *http.Request) {
	if s.defectsOr501(w) == nil {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDefectList)
	if !ok {
		return
	}
	d, ok := s.defectOr404(w, r, st, repo)
	if !ok {
		return
	}
	events, err := st.ListDefectEvents(r.Context(), d.DefectID, defectEventLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	retros, err := defectRetros(r.Context(), st, repo.HubRepoID, d.DefectID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := struct {
		Defect defectView        `json:"defect"`
		Events []defectEventView `json:"events"`
		Retros []defectRetroView `json:"retros"`
	}{newDefectView(d), make([]defectEventView, 0, len(events)), make([]defectRetroView, 0, len(retros))}
	for _, e := range events {
		out.Events = append(out.Events, defectEventView{
			EventID: e.EventID, Source: e.Source, SourceKind: e.SourceKind, Fingerprint: e.Fingerprint, DeploySHA: e.DeploySHA,
			SoakID: e.SoakID, Severity: e.Severity, OccurredAt: formatTime(e.OccurredAt), IngestedAt: formatTime(e.IngestedAt),
			Payload: rawJSON(e.PayloadJSON),
		})
	}
	for _, rt := range retros {
		out.Retros = append(out.Retros, newDefectRetroView(rt))
	}
	writeJSON(w, http.StatusOK, out)
}

// defectOr404 loads {defectId}, which must belong to repo; another
// repository's defect is indistinguishable from a missing one.
func (s *Server) defectOr404(w http.ResponseWriter, r *http.Request, st hubstore.Store, repo hubstore.Repo) (hubstore.Defect, bool) {
	d, err := st.GetDefect(r.Context(), r.PathValue("defectId"))
	switch {
	case errors.Is(err, hubstore.ErrNotFound) || (err == nil && d.HubRepoID != repo.HubRepoID):
		writeError(w, http.StatusNotFound, "defect-not-found", "no such defect: "+r.PathValue("defectId"))
		return hubstore.Defect{}, false
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return hubstore.Defect{}, false
	}
	return d, true
}

// defectRetros lists defectID's retros, newest first.
func defectRetros(ctx context.Context, st hubstore.Store, hubRepoID, defectID string) ([]hubstore.DefectRetro, error) {
	all, err := st.ListDefectRetros(ctx, hubRepoID, "", retroScanLimit)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(rt hubstore.DefectRetro) bool { return rt.DefectID != defectID }), nil
}

// handleSoakList serves GET /api/v1/repos/{repoId}/soaks?limit=.
func (s *Server) handleSoakList(w http.ResponseWriter, r *http.Request) {
	if s.defectsOr501(w) == nil {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDefectList)
	if !ok {
		return
	}
	limit, ok := listLimit(r, defaultDefectLimit)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("limit must be an integer in 1..%d", maxDefectLimit))
		return
	}
	list, err := st.ListDeploySoaks(r.Context(), repo.HubRepoID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := struct {
		HubRepoID string     `json:"hubRepoId"`
		Soaks     []soakView `json:"soaks"`
	}{repo.HubRepoID, make([]soakView, 0, len(list))}
	for _, sk := range list {
		out.Soaks = append(out.Soaks, newSoakView(sk))
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- resume ----

// handleDefectResume serves POST /api/v1/repos/{repoId}/defects/resume (human
// only): clear the repository's storm pause and failed-rollback halt.
func (s *Server) handleDefectResume(w http.ResponseWriter, r *http.Request) {
	if !s.requireHuman(w, r) {
		return
	}
	backend := s.defectsOr501(w)
	if backend == nil {
		return
	}
	_, repo, ok := s.actionRepo(w, r, actionDefectResume)
	if !ok {
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDefectResume, Target: repo.HubRepoID}
	if err := backend.Resume(r.Context(), repo.HubRepoID); err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", "resume: "+err.Error())
		return
	}
	s.publish(ChangeDefects, repo.HubRepoID)
	state, err := backend.Status(r.Context(), repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.succeed(w, r, ev, http.StatusOK, struct {
		HubRepoID string            `json:"hubRepoId"`
		Status    defectsStatusView `json:"status"`
	}{repo.HubRepoID, newDefectsStatusView(state)})
}

// ---- retro ----

// retroResponse is the outcome of a POST /retro.
type retroResponse struct {
	RetroID       string   `json:"retroId"`
	DefectID      string   `json:"defectId"`
	SiblingsFound int      `json:"siblingsFound"`
	SiblingsFiled int      `json:"siblingsFiled"`
	SiblingBeads  []string `json:"siblingBeads"`
	Tier2Eligible bool     `json:"tier2Eligible"`
	Tier2Reason   string   `json:"tier2Reason,omitempty"`
	Tier2BeadID   string   `json:"tier2BeadId,omitempty"`
}

// handleDefectRetro serves POST /api/v1/repos/{repoId}/defects/{defectId}/retro:
// persist the read-only escape retro (lotan.defect.retro/v1), file its
// confirmed latent siblings as deduplicated caused-by defect beads within the
// repository's cap, and, when the escape is Tier-2 eligible, open the one
// human-gated guardrail bead (gate:ready-pr, guardrail:tier2), never merged.
func (s *Server) handleDefectRetro(w http.ResponseWriter, r *http.Request) {
	backend := s.defectsOr501(w)
	if backend == nil {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDefectRetro)
	if !ok {
		return
	}
	d, ok := s.defectOr404(w, r, st, repo)
	if !ok {
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDefectRetro, Target: d.DefectID}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, defects.MaxRetroBytes+1))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", fmt.Sprintf("retro body over %d bytes", defects.MaxRetroBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}
	retro, err := defects.ParseRetro(body)
	switch {
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	case retro.DefectID != d.DefectID || retro.HubRepoID != repo.HubRepoID:
		writeError(w, http.StatusBadRequest, "bad-request", "the retro names another defect or repository")
		return
	}

	retroID := "retro-" + d.DefectID
	prior, err := st.ListDefectRetros(r.Context(), repo.HubRepoID, "", retroScanLimit)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	var (
		previous hubstore.DefectRetro
		escapes  []defects.EscapeRecord
	)
	for _, p := range prior {
		if p.RetroID == retroID {
			previous = p
			continue
		}
		escapes = append(escapes, defects.EscapeRecord{DefectID: p.DefectID, EscapeClass: p.EscapeClass, OriginEpic: p.OriginEpic})
	}
	originEpic, _ := retroOriginIDs(d, retro)
	decision := defects.Tier2Eligibility(defects.GuardrailInput{
		Current: defects.EscapeRecord{
			DefectID: d.DefectID, Severity: defects.Severity(d.Severity),
			EscapeClass: cmp.Or(retro.EscapeClass, d.EscapeClass), OriginEpic: originEpic,
		},
		Prior: escapes,
	})
	retro.Tier2Eligible, retro.Tier2TriggerReason = decision.Eligible, decision.Reason

	row := hubstore.DefectRetro{
		RetroID: retroID, DefectID: d.DefectID, HubRepoID: repo.HubRepoID, OriginEpic: originEpic,
		EscapeStage: string(retro.EscapeStage), EscapeClass: cmp.Or(retro.EscapeClass, d.EscapeClass),
		Summary: retro.RootCauseSummary, SiblingsFound: len(retro.SiblingFindings), Tier2Eligible: decision.Eligible,
		Tier2BeadID: previous.Tier2BeadID, SiblingsFiled: previous.SiblingsFiled, CreatedAt: s.auth.now().UTC(),
	}
	var (
		siblings []string
		bw       BeadWriter
	)
	needTracker := len(retro.SiblingFindings) > 0 || (decision.Eligible && row.Tier2BeadID == "")
	if needTracker {
		if bw = s.beadWriterOr503(w, repo); bw == nil {
			return
		}
	}
	if len(retro.SiblingFindings) > 0 {
		state, serr := backend.Status(r.Context(), repo.HubRepoID)
		if serr != nil {
			s.fail(w, r, ev, http.StatusInternalServerError, "internal", serr.Error())
			return
		}
		var ferr error
		siblings, ferr = s.fileSiblingDefects(r.Context(), st, bw, repo, d, &retro, state.MaxOpenDefects)
		row.SiblingsFiled = max(row.SiblingsFiled, len(siblings))
		if ferr != nil {
			s.log.Warn("retro sibling filing failed", "defect", d.DefectID, "err", ferr)
		}
	}
	if origin, ok := confirmedOrigin(d, retro); ok {
		s.backfillDefectOrigin(r.Context(), st, repo, bw, d, origin)
	}
	if decision.Eligible && row.Tier2BeadID == "" {
		proposals := defects.SelectGuardrails(retro.GuardrailProposals, decision)
		if hasTier2(proposals) {
			id, terr := fileTier2Bead(bw, d, retro, proposals)
			if terr != nil {
				s.log.Warn("retro tier-2 guardrail bead failed", "defect", d.DefectID, "err", terr)
			}
			row.Tier2BeadID = id
		}
	}
	// The stored report carries only the proposals the server's own Tier-2
	// decision allows.
	retro.GuardrailProposals = defects.SelectGuardrails(retro.GuardrailProposals, decision)
	report, err := json.Marshal(retro)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	row.ReportJSON = string(report)
	if err := st.UpsertDefectRetro(r.Context(), row); err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", "persisting the retro: "+err.Error())
		return
	}
	s.publish(ChangeDefects, repo.HubRepoID)
	ev.Detail = map[string]any{
		"retroId": retroID, "siblingsFound": row.SiblingsFound, "siblingsFiled": len(siblings),
		"tier2Eligible": decision.Eligible, "tier2Bead": row.Tier2BeadID,
	}
	s.succeed(w, r, ev, http.StatusOK, retroResponse{
		RetroID: retroID, DefectID: d.DefectID, SiblingsFound: row.SiblingsFound, SiblingsFiled: row.SiblingsFiled,
		SiblingBeads: orEmpty(siblings), Tier2Eligible: decision.Eligible, Tier2Reason: decision.Reason, Tier2BeadID: row.Tier2BeadID,
	})
}

// retroOriginIDs is the origin epic and bead d's retro settles on: none when
// the retro corrects the origin to legacy-unattributed (so a stale correlated
// epic does not survive the correction), else the retro's pair when it names
// either, else the defect's correlated pair.
func retroOriginIDs(d hubstore.Defect, retro defects.Retro) (epic, bead string) {
	switch {
	case retro.OriginConfidence == defects.ConfidenceLegacy:
		return "", ""
	case retro.OriginEpic != "" || retro.OriginBead != "":
		return retro.OriginEpic, retro.OriginBead
	default:
		return d.OriginEpic, d.OriginBead
	}
}

// confirmedOrigin is the origin d's retro confirms: retroOriginIDs' epic and
// bead, its commit or the defect's, at the retro's confidence. ok is false
// when that is not a valid lotan.defect.origin/v1.
func confirmedOrigin(d hubstore.Defect, retro defects.Retro) (defects.Origin, bool) {
	epic, bead := retroOriginIDs(d, retro)
	o := defects.Origin{
		Schema: defects.OriginSchema, OriginEpic: epic, OriginBead: bead,
		OriginCommit: cmp.Or(retro.OriginCommit, d.OriginCommit), OriginConfidence: retro.OriginConfidence,
	}
	if o.Validate() != nil {
		return defects.Origin{}, false
	}
	return o, true
}

// backfillDefectOrigin records the retro's confirmed origin on the defect
// row (hub_defects.origin_*) and on its primary forward-fix bead: the
// non-blocking caused-by edge to the originating epic (or bead), the
// metadata.defect_origin key, and the legacy-unattributed label only for the
// legacy fallback. Every failure is logged; the retro itself still lands.
func (s *Server) backfillDefectOrigin(ctx context.Context, st hubstore.Store, repo hubstore.Repo, bw BeadWriter, d hubstore.Defect, o defects.Origin) {
	// Re-read the row so a flow update since the handler loaded it survives.
	cur, err := st.GetDefect(ctx, d.DefectID)
	if err != nil {
		s.log.Warn("retro origin backfill: reading the defect failed", "defect", d.DefectID, "err", err)
		return
	}
	if cur.OriginEpic != o.OriginEpic || cur.OriginBead != o.OriginBead || cur.OriginCommit != o.OriginCommit || cur.OriginConfidence != string(o.OriginConfidence) {
		cur.OriginEpic, cur.OriginBead, cur.OriginCommit = o.OriginEpic, o.OriginBead, o.OriginCommit
		cur.OriginConfidence = string(o.OriginConfidence)
		if _, err := st.UpsertDefect(ctx, cur); err != nil {
			s.log.Warn("retro origin backfill: saving the defect failed", "defect", d.DefectID, "err", err)
		}
	}
	beadID := cur.BeadID
	if !beads.ValidID(beadID) {
		return
	}
	if bw == nil {
		if bw, err = s.beadWriter(repo); err != nil {
			s.log.Warn("retro origin backfill: no tracker for the primary defect bead", "defect", d.DefectID, "err", err)
			return
		}
	}
	if err := annotateDefectOrigin(bw, beadID, o); err != nil {
		s.log.Warn("retro origin backfill: updating the primary defect bead failed", "defect", d.DefectID, "bead", beadID, "err", err)
	}
}

// annotateDefectOrigin links beadID caused-by its origin and records
// metadata.defect_origin, keeping the legacy-unattributed label in step.
func annotateDefectOrigin(bw BeadWriter, beadID string, o defects.Origin) error {
	var errs []error
	for _, target := range supervisorflows.OriginCausedBy(o) {
		if target == beadID {
			continue
		}
		if err := bw.AddDep(beadID, target, beads.CausedByDependency); err != nil {
			errs = append(errs, fmt.Errorf("caused-by %s: %w", target, err))
		}
	}
	rec, err := bw.Show(beadID)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	meta, err := beads.MergeMetadataJSON(rec.Metadata, defects.OriginMetadataKey, o)
	if err == nil {
		err = bw.SetMetadata(beadID, meta)
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("metadata: %w", err))
	}
	legacy := o.OriginConfidence == defects.ConfidenceLegacy
	switch has := slices.Contains(rec.Labels, defects.LabelLegacyUnattributed); {
	case legacy && !has:
		err = bw.AddLabel(beadID, defects.LabelLegacyUnattributed)
	case !legacy && has:
		err = bw.RemoveLabel(beadID, defects.LabelLegacyUnattributed)
	default:
		err = nil
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("label: %w", err))
	}
	return errors.Join(errs...)
}

func hasTier2(proposals []defects.GuardrailProposal) bool {
	return slices.ContainsFunc(proposals, func(p defects.GuardrailProposal) bool { return p.Tier == defects.Tier2 })
}

// siblingFingerprint is a sibling finding's defect key: its own when the
// retro names one, else a stable hash of where it is.
func siblingFingerprint(epic string, f defects.SiblingFinding) string {
	if f.Fingerprint != "" {
		return f.Fingerprint
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{"sibling", epic, f.File, f.Symbol, strconv.Itoa(f.Line)}, "\x00")))
	return hex.EncodeToString(sum[:])[:16]
}

// fileSiblingDefects files each sibling finding that has no bead as a
// deduplicated defect bead linked caused-by to the origin epic, until the
// retro cap or the repository's open-defect cap is reached. A finding whose
// fingerprint already names a defect is not filed again. It records each
// filed bead on its finding and returns the filed bead ids.
func (s *Server) fileSiblingDefects(ctx context.Context, st hubstore.Store, bw BeadWriter, repo hubstore.Repo, d hubstore.Defect, retro *defects.Retro, maxOpen int) ([]string, error) {
	open, err := st.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: repo.HubRepoID, Status: string(defects.DefectOpen)})
	if err != nil {
		return nil, err
	}
	rem, err := st.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: repo.HubRepoID, Status: string(defects.DefectRemediating)})
	if err != nil {
		return nil, err
	}
	if maxOpen <= 0 {
		maxOpen = defects.DefaultMaxOpenDefects
	}
	budget := min(maxSiblingBeads, max(0, maxOpen-len(open)-len(rem)))
	epic, bead := retroOriginIDs(d, *retro)
	origin := defects.Origin{
		Schema: defects.OriginSchema, OriginEpic: epic, OriginBead: bead,
		OriginCommit: cmp.Or(retro.OriginCommit, d.OriginCommit), OriginConfidence: retro.OriginConfidence,
	}
	var (
		filed []string
		errs  []error
	)
	for i := range retro.SiblingFindings {
		f := &retro.SiblingFindings[i]
		if f.BeadID != "" {
			continue
		}
		fp := siblingFingerprint(epic, *f)
		if existing, gerr := st.GetDefectByFingerprint(ctx, repo.HubRepoID, fp); gerr == nil {
			f.BeadID = existing.BeadID
			continue
		} else if !errors.Is(gerr, hubstore.ErrNotFound) {
			errs = append(errs, gerr)
			continue
		}
		if len(filed) >= budget {
			break
		}
		meta := map[string]any{"fingerprint": fp, "hub_repo_id": repo.HubRepoID, "sibling_of": d.DefectID}
		labels := []string{defects.LabelDefect, defects.LabelReproRequired, defects.FingerprintLabel(fp)}
		var causedBy []string
		if origin.Validate() == nil {
			meta[defects.OriginMetadataKey] = origin
			labels = append(labels, origin.Labels()...)
			causedBy = supervisorflows.OriginCausedBy(origin)
		}
		rawMeta, merr := json.Marshal(meta)
		if merr != nil {
			errs = append(errs, merr)
			continue
		}
		prio := 2
		rec, cerr := bw.Create(doltbeads.CreateBeadRequest{
			Title:       bound("defect: latent sibling of "+d.Title+": "+f.Summary, maxTitleBytes),
			Description: siblingDescription(d, *f),
			IssueType:   "bug", Priority: &prio, Labels: labels, CausedBy: causedBy, Metadata: rawMeta,
		})
		if cerr != nil {
			errs = append(errs, cerr)
			continue
		}
		now := s.auth.now().UTC()
		if _, uerr := st.UpsertDefect(ctx, hubstore.Defect{
			DefectID: supervisorflows.DefectID(repo.HubRepoID, fp), HubRepoID: repo.HubRepoID, Fingerprint: fp, SourceKind: string(defects.SourceQAProbe),
			Service: d.Service, Severity: string(defects.SeverityP2), Status: string(defects.DefectRemediating),
			Title: bound(f.Summary, defects.MaxTitleBytes), BeadID: rec.ID, OccurrenceCount: 1,
			OriginEpic: epic, OriginBead: origin.OriginBead, OriginCommit: origin.OriginCommit,
			OriginConfidence: string(cmp.Or(origin.OriginConfidence, defects.ConfidenceCorrelated)), EscapeClass: d.EscapeClass,
			FirstSeenAt: now, LastSeenAt: now,
		}); uerr != nil {
			errs = append(errs, uerr)
		}
		f.BeadID = rec.ID
		filed = append(filed, rec.ID)
	}
	return filed, errors.Join(errs...)
}

func siblingDescription(d hubstore.Defect, f defects.SiblingFinding) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Latent sibling of escaped defect %s found by its escape retro.\n\n", d.DefectID)
	fmt.Fprintf(&b, "Location: %s", f.File)
	if f.Line > 0 {
		fmt.Fprintf(&b, ":%d", f.Line)
	}
	if f.Symbol != "" {
		fmt.Fprintf(&b, " (%s)", f.Symbol)
	}
	fmt.Fprintf(&b, "\n\n%s\n\nReproduce first (defect:repro-required): no speculative patches.\n", f.Summary)
	return b.String()
}

// fileTier2Bead opens the human-gated Tier-2 guardrail bead: a task labelled
// gate:ready-pr and guardrail:tier2, linked caused-by to the origin epic. It
// is never merged automatically.
func fileTier2Bead(bw BeadWriter, d hubstore.Defect, retro defects.Retro, proposals []defects.GuardrailProposal) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "Factory guardrail proposals for escaped defect %s (%s).\n", d.DefectID, retro.Tier2TriggerReason)
	for _, p := range proposals {
		if p.Tier != defects.Tier2 {
			continue
		}
		fmt.Fprintf(&b, "\n- [%s] %s: %s", p.Kind, p.TargetPath, p.Rationale)
	}
	if defects.RequiresSkillEval(proposals) {
		b.WriteString("\n\n`lotan skill eval` must pass before this PR is opened.")
	}
	b.WriteString("\n\nHuman-gated: open as a Draft or Ready PR; Lotan never merges it.\n")
	labels := []string{defects.LabelGateReadyPR, defects.LabelGuardrailTier2}
	var causedBy []string
	if epic := cmp.Or(retro.OriginEpic, d.OriginEpic); beads.ValidID(epic) {
		causedBy = []string{epic}
	}
	prio := 2
	rec, err := bw.Create(doltbeads.CreateBeadRequest{
		Title:       bound("guardrail: "+d.Title, maxTitleBytes),
		Description: b.String(), IssueType: "task", Priority: &prio, Labels: labels, CausedBy: causedBy,
	})
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// ---- rollback ----

type rollbackRequest struct {
	// SoakID names the deploy soak to roll back; empty selects the
	// repository's newest soak that is not already rolled back.
	SoakID string `json:"soakId"`
	// PreviousSHA supplies the target commit when the soak recorded none.
	PreviousSHA string `json:"previousSha"`
	Reason      string `json:"reason"`
}

// handleRollback serves POST /api/v1/repos/{repoId}/rollback: roll the
// repository's runtime back to a soak's previous commit with the trusted
// adapter's rollback_command, set deploy_hold and release_hold, and hand the
// forward fix to the defects flow. It never reverts main.
func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	backend := s.defectsOr501(w)
	if backend == nil {
		return
	}
	st, repo, ok := s.actionRepo(w, r, actionDeployRoll)
	if !ok {
		return
	}
	var body rollbackRequest
	if !decodeJSON(w, r, &body) {
		return
	}
	body.SoakID, body.Reason = strings.TrimSpace(body.SoakID), strings.TrimSpace(body.Reason)
	body.PreviousSHA = strings.TrimSpace(body.PreviousSHA)
	if len(body.Reason) > maxActionReasonBytes {
		writeError(w, http.StatusBadRequest, "bad-request", fmt.Sprintf("reason over %d bytes", maxActionReasonBytes))
		return
	}
	pd := s.postDeploy()
	if pd == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no deploy executor with rollback support is configured on this hub")
		return
	}
	ev := AuditEvent{Repo: repo.HubRepoID, Action: actionDeployRoll, Reason: body.Reason}
	soak, found, err := s.rollbackTarget(r.Context(), st, repo, body)
	switch {
	case err != nil:
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	case !found:
		s.deny(w, r, ev, http.StatusNotFound, "soak-not-found", "no deploy soak to roll back")
		return
	}
	ev.Target = soak.SoakID
	detail := map[string]any{"adapter": soak.Adapter, "deploySha": soak.DeploySHA, "previousSha": soak.PreviousSHA}
	if body.PreviousSHA != "" {
		detail["callerPreviousSha"] = body.PreviousSHA
	}
	ev.Detail = detail
	// A manual rollback changes what is deployed, so it is a release action
	// like deploy: refused for a supervisor token while an admin owns the
	// release, a warning for a non-owner admin. The hub's own rollback of a
	// failed soak (PostDeploy.Rollback) is not gated.
	own, ok := s.checkReleaseOwner(w, r, st, repo, &ev, func(hubstore.ReleaseOwner) (bool, error) {
		return true, nil
	})
	if !ok {
		return
	}
	if soak.Status == string(defects.SoakRolledBack) {
		s.deny(w, r, ev, http.StatusConflict, "already-rolled-back", "soak "+soak.SoakID+" is already rolled back")
		return
	}
	if soak.PreviousSHA == "" && body.PreviousSHA != "" {
		soak.PreviousSHA = body.PreviousSHA
		detail["previousSha"] = soak.PreviousSHA
	}
	if body.PreviousSHA != "" && !s.checkCallerPreviousSHA(w, r, repo, ev, body.PreviousSHA) {
		return
	}
	// Refuse what the executor would refuse before any state changes: a
	// refused rollback ran nothing, so it must not flip a healthy soak to
	// rollback_failed, set holds or halt the repository.
	if soak.PreviousSHA == "" {
		s.deny(w, r, ev, http.StatusConflict, "no-rollback-target", "the soak recorded no previous commit; supply previousSha")
		return
	}
	cfg, known := pd.Exec.AdapterConfig(soak.Adapter)
	switch {
	case !known:
		s.deny(w, r, ev, http.StatusConflict, "unknown-adapter", fmt.Sprintf("deploy adapter %q is not configured on this hub", soak.Adapter))
		return
	case len(cfg.RollbackCommand) == 0:
		s.deny(w, r, ev, http.StatusConflict, "no-rollback-command", fmt.Sprintf("deploy adapter %q declares no rollback_command", soak.Adapter))
		return
	}
	reason := "operator rollback"
	if body.Reason != "" {
		reason += ": " + body.Reason
	}
	rolled, rr, err := pd.Rollback(r.Context(), soak, reason)
	s.publish(ChangeDefects, repo.HubRepoID)
	if err != nil {
		s.fail(w, r, ev, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(r.Context()), regressionTimeout)
	defer dcancel()
	if derr := backend.DeployRegression(dctx, repo.HubRepoID, rolled, reason); derr != nil {
		s.log.Warn("defects flow was not told of the rollback", "soak", rolled.SoakID, "err", derr)
	}
	out := soakRollbackBody{Soak: newSoakView(rolled), Rollback: newDeployResponse(rr.Rollback, ""), Warnings: own.warnings}
	applyOwnerConflictDetail(&ev, own)
	if rr.Verify != nil {
		v := newDeployResponse(*rr.Verify, "")
		out.Verify = &v
	}
	if rolled.Status == string(defects.SoakRollbackFailed) {
		ev.Outcome, ev.Reason = AuditFailed, "rollback failed: "+rolled.RollbackReason
		s.auditBestEffort(r, ev)
		writeJSON(w, http.StatusBadGateway, struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			soakRollbackBody
		}{"rollback-failed", "the rollback did not leave a verified runtime; holds stay set", out})
		return
	}
	s.touchOwnerIfNeeded(r.Context(), st, repo.HubRepoID, own)
	s.succeed(w, r, ev, http.StatusOK, out)
}

// soakRollbackBody is a rollback response, embedded in the failure body.
type soakRollbackBody struct {
	Soak     soakView        `json:"soak"`
	Rollback deployResponse  `json:"rollback"`
	Verify   *deployResponse `json:"verify,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
}

// rollbackTarget finds the soak to roll back.
func (s *Server) rollbackTarget(ctx context.Context, st hubstore.Store, repo hubstore.Repo, body rollbackRequest) (hubstore.DeploySoak, bool, error) {
	if body.SoakID != "" {
		sk, err := st.GetDeploySoak(ctx, body.SoakID)
		if errors.Is(err, hubstore.ErrNotFound) || (err == nil && sk.HubRepoID != repo.HubRepoID) {
			return hubstore.DeploySoak{}, false, nil
		}
		return sk, err == nil, err
	}
	list, err := st.ListDeploySoaks(ctx, repo.HubRepoID, 20)
	if err != nil {
		return hubstore.DeploySoak{}, false, err
	}
	for _, sk := range list {
		if sk.Status != string(defects.SoakRolledBack) {
			return sk, true, nil
		}
	}
	return hubstore.DeploySoak{}, false, nil
}
