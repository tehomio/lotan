package watcher

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

const (
	// DefaultStandaloneRepoID is the hub_repo_id written to local SQLite
	// incident tables when no repo is specified. Migration v15 has no foreign
	// key to hub_repos, so hub_repos is never seeded in standalone mode.
	DefaultStandaloneRepoID = "standalone"

	// RunReportSchema is the versioned JSON schema emitted by `lotan watcher run`.
	RunReportSchema = "lotan.watcher.run/v1"

	defaultStandaloneInterval = 5 * time.Minute
	defaultStandaloneTimeout  = 45 * time.Second
)

// StandaloneConfig holds the validated runtime configuration for StandaloneEngine.
type StandaloneConfig struct {
	HubRepoID            string
	DefaultCheckInterval time.Duration
	JobTimeout           time.Duration
	SilenceProvider      string
	Topology             StandaloneTopologyConfig
	QuietHours           StandaloneQuietHoursConfig
	Providers            map[string]StandaloneProviderConfig
	Checks               map[string]StandaloneCheckConfig
	Remediations         map[string]StandaloneRemediationConfig
	Notifiers            map[string]StandaloneNotifierConfig
}

// StandaloneTopologyConfig configures blast-radius service dependency grouping.
type StandaloneTopologyConfig struct {
	StormWindow time.Duration
	Services    map[string][]string // service -> depends_on
}

// StandaloneQuietHoursConfig configures notification quiet hours.
type StandaloneQuietHoursConfig struct {
	Enabled          bool
	Timezone         string
	Start            string // HH:MM
	End              string // HH:MM
	BypassSeverities []Severity
	MorningDigest    bool
}

// StandaloneProviderConfig is a configured provider entry.
type StandaloneProviderConfig struct {
	Plugin    string
	Endpoint  string
	SecretRef string
	TagPrefix string
	Timeout   time.Duration
	Params    map[string]any
}

// StandaloneCheckConfig is one patrol check definition.
type StandaloneCheckConfig struct {
	Enabled          bool
	Repo             string
	Service          string
	Plugin           string
	Provider         string
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold int
	Severity         Severity
	RunbookRef       string
	Remediation      string
	Params           map[string]any
}

// StandaloneRemediationConfig is one Tier 1 playbook definition.
type StandaloneRemediationConfig struct {
	Enabled                bool
	Repo                   string
	Plugin                 string
	Provider               string
	Action                 string
	RequireApproval        bool
	Cooldown               time.Duration
	BackoffMultiplier      int
	MaxAttemptsPerWindow   int
	AttemptWindow          time.Duration
	CircuitBreakerDuration time.Duration
	Timeout                time.Duration
	RunbookRef             string
	FixedParams            map[string]any
	AllowedParams          ParamSchema
}

// StandaloneNotifierConfig is one outbound notifier definition.
type StandaloneNotifierConfig struct {
	Enabled        bool
	Plugin         string
	WebhookURLFile string
	WebhookURLEnv  string
	Endpoint       string
	SecretFile     string
	SecretEnv      string
	HMACSecretFile string
	HMACSecretEnv  string
	HMACHeader     string
	Events         []string
	MinSeverity    Severity
	RepeatInterval time.Duration
	Timeout        time.Duration
}

// StandaloneCheckReport summarizes one check executed in a patrol cycle.
type StandaloneCheckReport struct {
	CheckName           string `json:"check_name"`
	Plugin              string `json:"plugin"`
	Status              string `json:"status"`
	Severity            string `json:"severity,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	SuppressedBy        string `json:"suppressed_by,omitempty"`
	IncidentID          string `json:"incident_id,omitempty"`
	ActionID            string `json:"action_id,omitempty"`
	ActionStatus        string `json:"action_status,omitempty"`
	DurationMS          int64  `json:"duration_ms"`
	Summary             string `json:"summary"`
}

// StandaloneRunReport is the lotan.watcher.run/v1 JSON document emitted by RunOnce.
type StandaloneRunReport struct {
	Schema           string                  `json:"schema"`
	Mode             string                  `json:"mode"`
	HubRepoID        string                  `json:"hub_repo_id"`
	RanAt            string                  `json:"ran_at"`
	ChecksRun        int                     `json:"checks_run"`
	IncidentsOpened  int                     `json:"incidents_opened"`
	IncidentsUpdated int                     `json:"incidents_updated"`
	Resolved         int                     `json:"resolved"`
	PendingApprovals int                     `json:"pending_approvals"`
	Checks           []StandaloneCheckReport `json:"checks"`
}

// LocalDecisionResult describes the outcome of deciding a local pending
// remediation approval in hub_incident_actions.
type LocalDecisionResult struct {
	Action   hubstore.IncidentAction
	Incident hubstore.Incident
	Executed bool
}

// StandaloneEngine executes watcher patrol checks, silences, topology grouping,
// Tier 1 remediations (with local pending_approval rows in hub_incident_actions),
// and notifications over a local SQLite hubstore without lotan-server.
type StandaloneEngine struct {
	store   hubstore.Store
	reg     *Registry
	secrets SecretResolver
	cfg     StandaloneConfig
	now     func() time.Time
}

// StandaloneEngineOptions configures NewStandaloneEngine.
type StandaloneEngineOptions struct {
	Store   hubstore.Store
	Reg     *Registry
	Secrets SecretResolver
	Config  StandaloneConfig
	Now     func() time.Time
}

// NewStandaloneEngine validates opts and builds a StandaloneEngine.
func NewStandaloneEngine(opts StandaloneEngineOptions) (*StandaloneEngine, error) {
	if opts.Store == nil {
		return nil, errors.New("watcher: standalone store is required")
	}
	if opts.Reg == nil {
		return nil, errors.New("watcher: standalone plugin registry is required")
	}
	cfg := opts.Config
	if strings.TrimSpace(cfg.HubRepoID) == "" {
		cfg.HubRepoID = DefaultStandaloneRepoID
	}
	if cfg.DefaultCheckInterval <= 0 {
		cfg.DefaultCheckInterval = defaultStandaloneInterval
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = defaultStandaloneTimeout
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &StandaloneEngine{
		store:   opts.Store,
		reg:     opts.Reg,
		secrets: opts.Secrets,
		cfg:     cfg,
		now:     now,
	}, nil
}

// RunOnce executes one full patrol cycle over all enabled checks and returns a
// lotan.watcher.run/v1 report.
func (e *StandaloneEngine) RunOnce(ctx context.Context) (StandaloneRunReport, error) {
	now := e.now().UTC()
	report := StandaloneRunReport{
		Schema:    RunReportSchema,
		Mode:      "standalone",
		HubRepoID: e.cfg.HubRepoID,
		RanAt:     now.Format(time.RFC3339),
		Checks:    []StandaloneCheckReport{},
	}

	_, _ = e.store.ReconcileExpiredActions(ctx, e.cfg.HubRepoID, now)
	e.flushNotifications(ctx, now)
	e.runApprovedActions(ctx, now)

	names := make([]string, 0, len(e.cfg.Checks))
	for name, chk := range e.cfg.Checks {
		if chk.Enabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	for _, name := range names {
		chkReport, opened, updated, resolved, pending, err := e.runCheck(ctx, name, e.cfg.Checks[name], now)
		if err != nil {
			return report, err
		}
		report.Checks = append(report.Checks, chkReport)
		report.ChecksRun++
		if opened {
			report.IncidentsOpened++
		}
		if updated {
			report.IncidentsUpdated++
		}
		if resolved {
			report.Resolved++
		}
		if pending {
			report.PendingApprovals++
		}
	}
	return report, nil
}

// RunCheckOnce executes one named check immediately.
func (e *StandaloneEngine) RunCheckOnce(ctx context.Context, checkName string) (StandaloneCheckReport, error) {
	chk, ok := e.cfg.Checks[checkName]
	if !ok {
		return StandaloneCheckReport{}, fmt.Errorf("watcher: unknown check %q", checkName)
	}
	now := e.now().UTC()
	rep, _, _, _, _, err := e.runCheck(ctx, checkName, chk, now)
	return rep, err
}

// RunLoop executes RunOnce immediately and then on each interval tick until ctx
// is canceled.
func (e *StandaloneEngine) RunLoop(ctx context.Context, interval time.Duration, onCycle func(StandaloneRunReport)) error {
	if interval <= 0 {
		interval = e.cfg.DefaultCheckInterval
	}
	if interval <= 0 {
		interval = defaultStandaloneInterval
	}
	rep, err := e.RunOnce(ctx)
	if err != nil {
		return err
	}
	if onCycle != nil {
		onCycle(rep)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			rep, err := e.RunOnce(ctx)
			if err != nil {
				return err
			}
			if onCycle != nil {
				onCycle(rep)
			}
		}
	}
}

func (e *StandaloneEngine) runCheck(
	ctx context.Context,
	name string,
	chk StandaloneCheckConfig,
	now time.Time,
) (rep StandaloneCheckReport, opened, updated, resolved, pendingApproval bool, err error) {
	started := time.Now()
	repoID := e.repoIDFor(chk.Repo)
	pluginName, endpoint, secretRef := e.resolvePlugin(chk.Plugin, chk.Provider)

	p, ok := e.reg.Probe(pluginName)
	if !ok {
		return StandaloneCheckReport{}, false, false, false, false,
			fmt.Errorf("watcher: check %q: probe plugin %q is not registered", name, pluginName)
	}

	timeout := chk.Timeout
	if timeout <= 0 {
		timeout = e.cfg.JobTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	params := cloneMap(chk.Params)
	if secretRef != "" {
		if _, exists := params["secret_ref"]; !exists {
			params["secret_ref"] = secretRef
		}
	}

	probeRes, probeErr := p.Probe(pctx, ProbeRequest{
		Target:   chk.Service,
		Endpoint: endpoint,
		Params:   params,
		Secrets:  e.secrets,
	})

	secrets := KnownSecretsFrom(e.secrets)
	status := string(probeRes.Status)
	summary := probeRes.Summary
	evJSON := probeRes.EvidenceJSON
	if evJSON == "" && len(probeRes.Evidence) > 0 {
		if b, mErr := json.Marshal(probeRes.Evidence); mErr == nil {
			evJSON = string(b)
		}
	}
	if probeRes.FingerprintHint != "" {
		var evMap map[string]any
		if evJSON == "" {
			evMap = make(map[string]any, 1)
		} else if json.Unmarshal([]byte(evJSON), &evMap) != nil {
			evMap = nil
		}
		if evMap != nil {
			if _, exists := evMap["fingerprint_hint"]; !exists {
				evMap["fingerprint_hint"] = probeRes.FingerprintHint
				if b, mErr := json.Marshal(evMap); mErr == nil {
					evJSON = string(b)
				}
			}
		}
	}
	if probeErr != nil {
		status = errStatus(pctx, probeErr)
		summary = probeErr.Error()
	}
	if status == "" {
		status = string(StatusOK)
	}
	sev := chk.Severity
	if sev == "" {
		sev = probeRes.Severity
	}
	if sev == "" {
		sev = SeveritySev3
	}
	if status != string(StatusOK) {
		sev = ClassifySeverity(sev, []string{name, chk.Service, summary, probeRes.FingerprintHint}, probeRes.Evidence, evJSON)
	}
	summary = ScrubSummary(summary, secrets...)
	evJSON, _ = ScrubEvidence(evJSON, secrets...)
	durMS := time.Since(started).Milliseconds()

	suppressedBy := ""
	if status != string(StatusOK) && e.cfg.SilenceProvider != "" {
		if sil, sErr := e.checkSilence(pctx, chk.Service, name); sErr == nil && sil.Silenced {
			status = string(StatusSuppressed)
			suppressedBy = ScrubSummary(sil.Reason, secrets...)
		}
	}

	prev, hasPrev, _ := e.store.LatestIncidentCheck(ctx, repoID, name)
	consecutive := 0
	if status != string(StatusOK) && status != string(StatusSuppressed) {
		if hasPrev {
			consecutive = prev.ConsecutiveFailures + 1
		} else {
			consecutive = 1
		}
	}

	fp := "check:" + name
	checkRow := hubstore.IncidentCheck{
		CheckRunID:          newWatcherID("chk"),
		HubRepoID:           repoID,
		CheckName:           name,
		Plugin:              pluginName,
		Status:              normalizeCheckStatus(status),
		Severity:            string(sev),
		ConsecutiveFailures: consecutive,
		SuppressedBy:        suppressedBy,
		DurationMS:          durMS,
		Summary:             summary,
		EvidenceJSON:        evJSON,
		CheckedAt:           now,
	}

	rep = StandaloneCheckReport{
		CheckName:           name,
		Plugin:              pluginName,
		Status:              checkRow.Status,
		Severity:            checkRow.Severity,
		ConsecutiveFailures: consecutive,
		SuppressedBy:        suppressedBy,
		DurationMS:          durMS,
		Summary:             summary,
	}

	if checkRow.Status == string(StatusSuppressed) {
		if inc, gErr := e.store.GetIncidentByFingerprint(ctx, repoID, fp); gErr == nil {
			checkRow.IncidentID = inc.IncidentID
			rep.IncidentID = inc.IncidentID
			why := "check suppressed"
			if suppressedBy != "" {
				why = "check suppressed: " + suppressedBy
			}
			e.withdrawPendingActions(ctx, inc, why, now)
		}
		if aErr := e.store.AppendIncidentCheck(ctx, checkRow); aErr != nil {
			return rep, false, false, false, false, aErr
		}
		return rep, false, false, false, false, nil
	}

	if checkRow.Status == string(StatusOK) {
		if inc, gErr := e.store.GetIncidentByFingerprint(ctx, repoID, fp); gErr == nil {
			if isActiveIncident(inc) {
				if resInc, rErr := e.store.ResolveIncident(ctx, inc.IncidentID, "watcher-standalone", "check recovered", now); rErr == nil {
					resolved = true
					inc = resInc
					checkRow.IncidentID = resInc.IncidentID
					rep.IncidentID = resInc.IncidentID
					e.notify(ctx, repoID, "incident_resolved", Severity(resInc.Severity), resInc, "", now)
				}
			}
			e.withdrawPendingActions(ctx, inc, "incident resolved: check recovered", now)
		}
		if aErr := e.store.AppendIncidentCheck(ctx, checkRow); aErr != nil {
			return rep, false, false, false, false, aErr
		}
		return rep, false, false, resolved, false, nil
	}

	threshold := chk.FailureThreshold
	if threshold <= 0 {
		threshold = 1
	}
	if consecutive < threshold {
		if aErr := e.store.AppendIncidentCheck(ctx, checkRow); aErr != nil {
			return rep, false, false, false, false, aErr
		}
		return rep, false, false, false, false, nil
	}

	up, uErr := e.store.UpsertIncident(ctx, hubstore.Incident{
		IncidentID:   newWatcherID("inc"),
		HubRepoID:    repoID,
		Fingerprint:  fp,
		Source:       "watcher:" + name,
		SourceKind:   "probe",
		Service:      chk.Service,
		CheckName:    name,
		Severity:     string(sev),
		Status:       "open",
		Title:        fmt.Sprintf("%s check failing (%s)", name, chk.Service),
		Summary:      summary,
		RunbookRef:   chk.RunbookRef,
		FirstSeenAt:  now,
		LastSeenAt:   now,
		UpdatedAt:    now,
		EvidenceJSON: evJSON,
	})
	if uErr != nil {
		return rep, false, false, false, false, uErr
	}
	inc := up.Incident
	checkRow.IncidentID = inc.IncidentID
	rep.IncidentID = inc.IncidentID
	if aErr := e.store.AppendIncidentCheck(ctx, checkRow); aErr != nil {
		return rep, false, false, false, false, aErr
	}

	if up.Created || up.Reopened {
		opened = true
	} else {
		updated = true
	}

	// Blast-radius topology correlation.
	childSuppressed := e.correlateTopology(ctx, repoID, &inc, now)
	if !childSuppressed && (up.Created || up.Reopened) {
		e.notify(ctx, repoID, "incident_opened", Severity(inc.Severity), inc, "", now)
	}

	// Tier 1 remediation evaluation.
	// Only open incidents may trigger a new remediation; awaiting_approval and
	// remediating incidents may still surface their in-flight action in the run
	// report, while escalated/suppressed incidents stay hands-off until a new
	// episode resolves and reopens the incident.
	if !childSuppressed && chk.Remediation != "" && (inc.Status == "open" || inc.Status == "awaiting_approval" || inc.Status == "remediating") {
		if remCfg, ok := e.cfg.Remediations[chk.Remediation]; ok && remCfg.Enabled {
			actID, actStatus, isPending := e.evaluateRemediation(ctx, repoID, inc, chk.Remediation, remCfg, now)
			rep.ActionID = actID
			rep.ActionStatus = actStatus
			pendingApproval = isPending
		}
	}

	return rep, opened, updated, resolved, pendingApproval, nil
}

func (e *StandaloneEngine) evaluateRemediation(
	ctx context.Context,
	repoID string,
	inc hubstore.Incident,
	remName string,
	rem StandaloneRemediationConfig,
	now time.Time,
) (actionID, actionStatus string, pendingApproval bool) {
	if inc.CircuitOpenUntil != nil && now.Before(*inc.CircuitOpenUntil) {
		return "", "circuit_open", false
	}
	// Avoid opening duplicate pending or in-flight actions for this incident.
	existing, _ := e.store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{
		HubRepoID:  repoID,
		IncidentID: inc.IncidentID,
		Limit:      20,
	})
	for _, a := range existing {
		if a.Playbook == remName && (a.Status == "pending_approval" || a.Status == "approved" || a.Status == "dispatched") {
			return a.ActionID, a.Status, a.Status == "pending_approval"
		}
	}
	if inc.Status != "open" {
		return "", "", false
	}

	targetRef := inc.Service
	if targetRef == "" {
		targetRef = inc.CheckName
	}

	attemptWindow := rem.AttemptWindow
	if attemptWindow <= 0 {
		attemptWindow = 6 * time.Hour
	}
	maxAttempts := rem.MaxAttemptsPerWindow
	if maxAttempts <= 0 {
		maxAttempts = 2
	}
	attempts, _ := e.store.CountIncidentActionsSince(ctx, repoID, remName, targetRef, now.Add(-attemptWindow))
	if attempts >= maxAttempts {
		cbDur := rem.CircuitBreakerDuration
		if cbDur <= 0 {
			cbDur = 12 * time.Hour
		}
		_ = e.store.TripIncidentCircuit(ctx, inc.IncidentID, now.Add(cbDur), "watcher-standalone",
			fmt.Sprintf("remediation %q reached %d attempts in %s", remName, attempts, attemptWindow), now)
		inc.Status = "escalated"
		inc.UpdatedAt = now
		_ = e.store.UpdateIncident(ctx, inc)
		e.notify(ctx, repoID, "incident_escalated", Severity(inc.Severity), inc, "", now)
		return "", "circuit_open", false
	}

	if latest, hasLatest, _ := e.store.LatestIncidentAction(ctx, repoID, remName, targetRef); hasLatest {
		cooldown := rem.Cooldown
		if cooldown <= 0 {
			cooldown = 30 * time.Minute
		}
		mult := max(rem.BackoffMultiplier, 1)
		fails, _ := e.store.ConsecutiveIncidentActionFailures(ctx, repoID, remName, targetRef)
		effCooldown := cooldown
		for i := 0; i < fails && i < 6; i++ {
			effCooldown *= time.Duration(mult)
		}
		if now.Sub(latest.StartedAt) < effCooldown {
			return "", "cooldown_blocked", false
		}
	}

	validatedParams, vErr := rem.AllowedParams.Validate(nil)
	if vErr != nil {
		// Required dynamic params not supplied in automated patrol — skip without panicking.
		return "", "refused", false
	}
	paramsBytes, _ := json.Marshal(validatedParams)
	pluginName, _, _ := e.resolvePlugin(rem.Plugin, rem.Provider)

	if rem.RequireApproval {
		act := hubstore.IncidentAction{
			ActionID:   newWatcherID("act"),
			IncidentID: inc.IncidentID,
			HubRepoID:  repoID,
			Playbook:   remName,
			Plugin:     pluginName,
			TargetRef:  targetRef,
			Tier:       1,
			Status:     "pending_approval",
			ParamsJSON: string(paramsBytes),
			ResultJSON: "{}",
			StartedAt:  now,
		}
		if err := e.store.UpsertIncidentAction(ctx, act); err != nil {
			return "", "", false
		}
		inc.Status = "awaiting_approval"
		inc.ApprovalID = act.ActionID
		inc.UpdatedAt = now
		_ = e.store.UpdateIncident(ctx, inc)
		_ = e.store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
			EventID:    newWatcherID("evt"),
			IncidentID: inc.IncidentID,
			HubRepoID:  repoID,
			Kind:       "approval_requested",
			Actor:      "watcher-standalone",
			Summary:    fmt.Sprintf("local approval requested for playbook %q (%s)", remName, act.ActionID),
			DetailJSON: "{}",
			OccurredAt: now,
		})
		e.notify(ctx, repoID, "approval_pending", Severity(inc.Severity), inc, act.ActionID, now)
		return act.ActionID, act.Status, true
	}

	// Unattended opt-in (require_approval = false): persist as approved so
	// executeRemediationAction enforces the single approved->dispatched CAS.
	act := hubstore.IncidentAction{
		ActionID:   newWatcherID("act"),
		IncidentID: inc.IncidentID,
		HubRepoID:  repoID,
		Playbook:   remName,
		Plugin:     pluginName,
		TargetRef:  targetRef,
		Tier:       1,
		Status:     "approved",
		Actor:      "watcher-standalone",
		ParamsJSON: string(paramsBytes),
		ResultJSON: "{}",
		StartedAt:  now,
	}
	if err := e.store.UpsertIncidentAction(ctx, act); err != nil {
		return "", "", false
	}
	_, _ = e.executeRemediationAction(ctx, &act, &inc, rem, validatedParams, now)
	return act.ActionID, act.Status, false
}

func (e *StandaloneEngine) runApprovedActions(ctx context.Context, now time.Time) {
	approved, err := e.store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{
		Status: "approved",
		Limit:  50,
	})
	if err != nil {
		return
	}
	for _, act := range approved {
		inc, gErr := e.store.GetIncident(ctx, act.IncidentID)
		if gErr != nil {
			continue
		}
		if !isActiveIncident(inc) {
			_, _ = e.suppressInactiveApprovedAction(ctx, &act, inc, now)
			continue
		}
		rem, ok := e.cfg.Remediations[act.Playbook]
		if !ok || !rem.Enabled {
			continue
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(act.ParamsJSON), &params)
		_, _ = e.executeRemediationAction(ctx, &act, &inc, rem, params, now)
	}
}

func (e *StandaloneEngine) suppressInactiveApprovedAction(
	ctx context.Context,
	act *hubstore.IncidentAction,
	inc hubstore.Incident,
	now time.Time,
) (bool, error) {
	suppressed := *act
	suppressed.Status = "suppressed"
	suppressed.ErrorMessage = ScrubSummary(fmt.Sprintf("incident %q is %q, not active", inc.IncidentID, inc.Status))
	suppressed.CompletedAt = &now
	claimed, err := e.store.TransitionIncidentAction(ctx, "approved", suppressed)
	if err != nil {
		return false, err
	}
	if claimed {
		*act = suppressed
	}
	return claimed, nil
}

func (e *StandaloneEngine) executeRemediationAction(
	ctx context.Context,
	act *hubstore.IncidentAction,
	inc *hubstore.Incident,
	rem StandaloneRemediationConfig,
	params map[string]any,
	now time.Time,
) (bool, error) {
	incidentID := inc.IncidentID
	if incidentID == "" {
		incidentID = act.IncidentID
	}
	curInc, gErr := e.store.GetIncident(ctx, incidentID)
	if gErr != nil {
		return false, gErr
	}
	*inc = curInc
	if !isActiveIncident(curInc) {
		_, err := e.suppressInactiveApprovedAction(ctx, act, curInc, now)
		return false, err
	}

	dispatched := *act
	dispatched.Status = "dispatched"
	claimed, err := e.store.TransitionIncidentAction(ctx, "approved", dispatched)
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}
	*act = dispatched

	pluginName, _, secretRef := e.resolvePlugin(rem.Plugin, rem.Provider)
	p, ok := e.reg.Remediation(pluginName)
	if !ok {
		act.Status = "failed"
		act.ErrorMessage = fmt.Sprintf("remediation plugin %q not registered", pluginName)
		act.CompletedAt = &now
		_ = e.store.UpsertIncidentAction(ctx, *act)
		return true, nil
	}
	validated, vErr := rem.AllowedParams.Validate(params)
	if vErr != nil {
		act.Status = "failed"
		act.ErrorMessage = vErr.Error()
		act.CompletedAt = &now
		_ = e.store.UpsertIncidentAction(ctx, *act)
		return true, nil
	}
	fixed := cloneMap(rem.FixedParams)
	if secretRef != "" {
		if _, exists := fixed["secret_ref"]; !exists {
			fixed["secret_ref"] = secretRef
		}
	}
	timeout := rem.Timeout
	if timeout <= 0 {
		timeout = e.cfg.JobTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := RemediationRequest{
		Action:        rem.Action,
		Target:        act.TargetRef,
		IncidentID:    inc.IncidentID,
		ApprovalID:    act.ActionID,
		FixedParams:   fixed,
		Params:        validated,
		AllowedParams: rem.AllowedParams,
		Secrets:       e.secrets,
	}

	secrets := KnownSecretsFrom(e.secrets)
	pre, preErr := p.PreCheck(rctx, req)
	preOK := preErr == nil && pre.Passed
	act.PreCheckOK = &preOK
	if !preOK {
		act.Status = "failed"
		if preErr != nil {
			act.ErrorMessage = ScrubError(preErr, secrets...)
		} else {
			act.ErrorMessage = ScrubSummary(pre.Summary, secrets...)
		}
		act.ResultJSON, _ = ScrubEvidence(stepEvidenceJSON(pre), secrets...)
		act.CompletedAt = &now
		_ = e.store.UpsertIncidentAction(ctx, *act)
		e.onRemediationFailed(ctx, inc, act, now)
		return true, nil
	}

	execRes, execErr := p.Execute(rctx, req)
	if execErr != nil || !execRes.Passed {
		act.Status = "failed"
		if execErr != nil {
			act.ErrorMessage = ScrubError(execErr, secrets...)
		} else {
			act.ErrorMessage = ScrubSummary(execRes.Summary, secrets...)
		}
		act.ResultJSON, _ = ScrubEvidence(stepEvidenceJSON(execRes), secrets...)
		act.CompletedAt = &now
		_ = e.store.UpsertIncidentAction(ctx, *act)
		e.onRemediationFailed(ctx, inc, act, now)
		return true, nil
	}

	post, postErr := p.PostVerify(rctx, req)
	postOK := postErr == nil && post.Passed
	act.PostVerifyOK = &postOK
	act.ResultJSON, _ = ScrubEvidence(stepEvidenceJSON(post), secrets...)
	act.CompletedAt = &now
	if postOK {
		act.Status = "succeeded"
		_ = e.store.UpsertIncidentAction(ctx, *act)
		_ = e.store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
			EventID:    newWatcherID("evt"),
			IncidentID: inc.IncidentID,
			HubRepoID:  inc.HubRepoID,
			Kind:       "remediation_succeeded",
			Actor:      act.Actor,
			Summary:    fmt.Sprintf("remediation %q succeeded", act.Playbook),
			DetailJSON: "{}",
			OccurredAt: now,
		})
		if resInc, rErr := e.store.ResolveIncident(ctx, inc.IncidentID, "watcher-standalone", "resolved by remediation "+act.Playbook, now); rErr == nil {
			*inc = resInc
		}
		e.notify(ctx, inc.HubRepoID, "incident_resolved", Severity(inc.Severity), *inc, "", now)
		return true, nil
	}

	act.Status = "failed"
	if postErr != nil {
		act.ErrorMessage = ScrubError(postErr, secrets...)
	} else {
		act.ErrorMessage = ScrubSummary(post.Summary, secrets...)
	}
	_ = e.store.UpsertIncidentAction(ctx, *act)
	e.onRemediationFailed(ctx, inc, act, now)
	return true, nil
}

func (e *StandaloneEngine) onRemediationFailed(ctx context.Context, inc *hubstore.Incident, act *hubstore.IncidentAction, now time.Time) {
	inc.RemediationAttempts++
	inc.Status = "escalated"
	inc.ApprovalID = ""
	inc.UpdatedAt = now
	_ = e.store.UpdateIncident(ctx, *inc)
	_ = e.store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
		EventID:    newWatcherID("evt"),
		IncidentID: inc.IncidentID,
		HubRepoID:  inc.HubRepoID,
		Kind:       "remediation_failed",
		Actor:      act.Actor,
		Summary:    fmt.Sprintf("remediation %q failed: %s", act.Playbook, act.ErrorMessage),
		DetailJSON: "{}",
		OccurredAt: now,
	})
	e.notify(ctx, inc.HubRepoID, "incident_escalated", Severity(inc.Severity), *inc, "", now)
}

// DecideLocalAction approves or rejects a pending local remediation action in
// hub_incident_actions (without touching hub_approvals or hub_repos).
// id may be either an action_id or an incident_id with a pending_approval action.
// When approve is true and engine is non-nil (with matching playbook config),
// the remediation executes immediately.
func DecideLocalAction(
	ctx context.Context,
	store hubstore.Store,
	engine *StandaloneEngine,
	id string,
	approve bool,
	actor, note string,
	now time.Time,
) (LocalDecisionResult, error) {
	if store == nil {
		return LocalDecisionResult{}, errors.New("watcher: store is required")
	}
	if strings.TrimSpace(id) == "" {
		return LocalDecisionResult{}, errors.New("watcher: action or incident id is required")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "operator"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	act, err := findPendingLocalAction(ctx, store, id)
	if err != nil {
		return LocalDecisionResult{}, err
	}
	inc, err := store.GetIncident(ctx, act.IncidentID)
	if err != nil {
		return LocalDecisionResult{}, err
	}
	if !isActiveIncident(inc) {
		return LocalDecisionResult{}, fmt.Errorf("watcher: incident %q is %q, not active", inc.IncidentID, inc.Status)
	}

	note = ScrubSummary(note)
	if !approve {
		act.Status = "rejected"
		act.Actor = actor
		act.ErrorMessage = note
		act.CompletedAt = &now
		claimed, err := store.TransitionIncidentAction(ctx, "pending_approval", act)
		if err != nil {
			return LocalDecisionResult{}, err
		}
		if !claimed {
			return LocalDecisionResult{}, fmt.Errorf("watcher: action %q is no longer pending_approval", act.ActionID)
		}
		inc.Status = "escalated"
		inc.ApprovalID = ""
		inc.UpdatedAt = now
		updated, err := store.UpdateActiveIncident(ctx, inc)
		if err != nil {
			return LocalDecisionResult{}, err
		}
		if !updated {
			if cur, gErr := store.GetIncident(ctx, inc.IncidentID); gErr == nil {
				inc = cur
			}
		}
		_ = store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
			EventID:    newWatcherID("evt"),
			IncidentID: inc.IncidentID,
			HubRepoID:  inc.HubRepoID,
			Kind:       "approval_decided",
			Actor:      actor,
			Summary:    fmt.Sprintf("local remediation %q rejected", act.Playbook),
			DetailJSON: "{}",
			OccurredAt: now,
		})
		_ = store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
			EventID:    newWatcherID("evt"),
			IncidentID: inc.IncidentID,
			HubRepoID:  inc.HubRepoID,
			Kind:       "escalated",
			Actor:      actor,
			Summary:    "escalated after local approval rejection",
			DetailJSON: "{}",
			OccurredAt: now,
		})
		return LocalDecisionResult{Action: act, Incident: inc, Executed: false}, nil
	}

	act.Status = "approved"
	act.Actor = actor
	claimed, err := store.TransitionIncidentAction(ctx, "pending_approval", act)
	if err != nil {
		return LocalDecisionResult{}, err
	}
	if !claimed {
		return LocalDecisionResult{}, fmt.Errorf("watcher: action %q is no longer pending_approval", act.ActionID)
	}
	inc.Status = "remediating"
	inc.UpdatedAt = now
	updated, err := store.UpdateActiveIncident(ctx, inc)
	if err != nil {
		return LocalDecisionResult{}, err
	}
	if !updated {
		reason := fmt.Sprintf("incident %q is no longer active", inc.IncidentID)
		if cur, gErr := store.GetIncident(ctx, inc.IncidentID); gErr == nil {
			reason = fmt.Sprintf("incident %q is %q, not active", cur.IncidentID, cur.Status)
		}
		suppressed := act
		suppressed.Status = "suppressed"
		suppressed.ErrorMessage = ScrubSummary(reason)
		suppressed.CompletedAt = &now
		_, _ = store.TransitionIncidentAction(ctx, "approved", suppressed)
		return LocalDecisionResult{}, fmt.Errorf("watcher: %s", reason)
	}
	_ = store.AppendIncidentEvent(ctx, hubstore.IncidentEvent{
		EventID:    newWatcherID("evt"),
		IncidentID: inc.IncidentID,
		HubRepoID:  inc.HubRepoID,
		Kind:       "approval_decided",
		Actor:      actor,
		Summary:    fmt.Sprintf("local remediation %q approved", act.Playbook),
		DetailJSON: "{}",
		OccurredAt: now,
	})

	executed := false
	if engine != nil {
		if rem, ok := engine.cfg.Remediations[act.Playbook]; ok && rem.Enabled {
			var params map[string]any
			_ = json.Unmarshal([]byte(act.ParamsJSON), &params)
			claimedDispatch, execErr := engine.executeRemediationAction(ctx, &act, &inc, rem, params, now)
			if execErr != nil {
				return LocalDecisionResult{}, execErr
			}
			executed = claimedDispatch
		}
	}
	return LocalDecisionResult{Action: act, Incident: inc, Executed: executed}, nil
}

func isActiveIncident(inc hubstore.Incident) bool {
	return inc.IncidentID != "" && inc.Status != "resolved" && inc.Status != "suppressed"
}

// withdrawPendingActions suppresses any pending_approval or approved (not yet
// dispatched) local Tier 1 actions for inc via CAS and clears
// awaiting_approval/remediating/ApprovalID on the incident row.
func (e *StandaloneEngine) withdrawPendingActions(ctx context.Context, inc hubstore.Incident, why string, now time.Time) {
	reason := ScrubSummary(why)
	withdrawn := 0
	for _, status := range []string{"pending_approval", "approved"} {
		acts, err := e.store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{
			IncidentID: inc.IncidentID,
			Status:     status,
		})
		if err != nil {
			continue
		}
		for _, a := range acts {
			a.Status = "suppressed"
			a.ErrorMessage = reason
			a.CompletedAt = &now
			if ok, tErr := e.store.TransitionIncidentAction(ctx, status, a); tErr == nil && ok {
				withdrawn++
			}
		}
	}
	if withdrawn == 0 {
		return
	}
	if cur, gErr := e.store.GetIncident(ctx, inc.IncidentID); gErr == nil {
		changed := false
		if cur.Status == "awaiting_approval" || cur.Status == "remediating" {
			cur.Status = "open"
			changed = true
		}
		if cur.ApprovalID != "" {
			cur.ApprovalID = ""
			changed = true
		}
		if changed {
			cur.UpdatedAt = now
			if isActiveIncident(cur) {
				_, _ = e.store.UpdateActiveIncident(ctx, cur)
			} else {
				_ = e.store.UpdateIncident(ctx, cur)
			}
		}
	}
}

func findPendingLocalAction(ctx context.Context, store hubstore.Store, id string) (hubstore.IncidentAction, error) {
	if act, err := store.GetIncidentAction(ctx, id); err == nil {
		if act.Status != "pending_approval" {
			return hubstore.IncidentAction{}, fmt.Errorf("watcher: action %q is %q, not pending_approval", id, act.Status)
		}
		return act, nil
	}
	actions, err := store.ListIncidentActions(ctx, hubstore.IncidentActionFilter{
		IncidentID: id,
		Status:     "pending_approval",
		Limit:      1,
	})
	if err != nil {
		return hubstore.IncidentAction{}, err
	}
	if len(actions) == 0 {
		return hubstore.IncidentAction{}, fmt.Errorf("watcher: no pending_approval action found for %q", id)
	}
	return actions[0], nil
}

func (e *StandaloneEngine) checkSilence(ctx context.Context, service, checkName string) (SilenceResult, error) {
	prov, ok := e.cfg.Providers[e.cfg.SilenceProvider]
	if !ok {
		return SilenceResult{}, fmt.Errorf("unknown silence provider %q", e.cfg.SilenceProvider)
	}
	pluginName := prov.Plugin
	if _, exists := e.reg.Silence(e.cfg.SilenceProvider); exists {
		pluginName = e.cfg.SilenceProvider
	}
	p, ok := e.reg.Silence(pluginName)
	if !ok {
		return SilenceResult{}, fmt.Errorf("silence plugin %q not registered", pluginName)
	}
	params := cloneMap(prov.Params)
	if prov.SecretRef != "" {
		params["secret_ref"] = prov.SecretRef
	}
	labels := map[string]string{}
	if service != "" {
		labels["service"] = service
	}
	if checkName != "" {
		labels["check"] = checkName
	}
	return p.CheckSilence(ctx, SilenceQueryRequest{
		Endpoint:  prov.Endpoint,
		Labels:    labels,
		TagPrefix: prov.TagPrefix,
		Params:    params,
		Secrets:   e.secrets,
	})
}

func (e *StandaloneEngine) correlateTopology(ctx context.Context, repoID string, inc *hubstore.Incident, now time.Time) bool {
	if inc.ParentIncidentID != "" {
		return true
	}
	deps := transitiveDeps(e.cfg.Topology.Services, inc.Service)
	if len(deps) == 0 {
		return false
	}
	active, err := e.store.ListIncidents(ctx, hubstore.IncidentFilter{
		HubRepoID:  repoID,
		ActiveOnly: true,
		RootsOnly:  true,
		Limit:      200,
	})
	if err != nil {
		return false
	}
	for _, root := range active {
		if root.IncidentID == inc.IncidentID {
			continue
		}
		if slices.Contains(deps, root.Service) {
			if lErr := e.store.LinkIncidentParent(ctx, inc.IncidentID, root.IncidentID, "watcher-standalone",
				fmt.Sprintf("correlated under root outage %s (%s)", root.Service, root.IncidentID), now); lErr == nil {
				inc.ParentIncidentID = root.IncidentID
				return true
			}
		}
	}
	return false
}

func transitiveDeps(graph map[string][]string, service string) []string {
	if len(graph) == 0 || service == "" {
		return nil
	}
	seen := map[string]bool{}
	queue := slices.Clone(graph[service])
	var out []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] || cur == service {
			continue
		}
		seen[cur] = true
		out = append(out, cur)
		queue = append(queue, graph[cur]...)
	}
	return out
}

func (e *StandaloneEngine) notify(ctx context.Context, repoID, eventKind string, sev Severity, inc hubstore.Incident, approvalID string, now time.Time) {
	if len(e.cfg.Notifiers) == 0 {
		return
	}
	inQuiet, quietEnd := e.inQuietHours(now, sev)
	names := slices.Sorted(maps.Keys(e.cfg.Notifiers))
	for _, name := range names {
		ncfg := e.cfg.Notifiers[name]
		if !ncfg.Enabled {
			continue
		}
		if len(ncfg.Events) > 0 && !slices.Contains(ncfg.Events, eventKind) {
			continue
		}
		if !severityAtLeast(sev, ncfg.MinSeverity) {
			continue
		}
		ev := NotificationEvent{
			EventKind:  eventKind,
			Severity:   sev,
			Repo:       repoID,
			IncidentID: inc.IncidentID,
			ApprovalID: approvalID,
			Service:    inc.Service,
			Title:      inc.Title,
			Summary:    inc.Summary,
			RunbookRef: inc.RunbookRef,
			DedupKey:   fmt.Sprintf("%s:%s:%s", eventKind, inc.IncidentID, approvalID),
			OccurredAt: now,
		}
		payload, _ := json.Marshal(ev)
		status := hubstore.NotificationPending
		var holdUntil *time.Time
		if inQuiet {
			status = hubstore.NotificationHeldQuiet
			holdUntil = &quietEnd
		}
		repeat := ncfg.RepeatInterval
		if repeat <= 0 {
			repeat = 4 * time.Hour
		}
		row, inserted, err := e.store.EnqueueNotification(ctx, hubstore.NotificationLog{
			NotificationID: newWatcherID("ntf"),
			HubRepoID:      repoID,
			Notifier:       name,
			EventKind:      eventKind,
			DedupKey:       ev.DedupKey,
			Severity:       string(sev),
			Status:         status,
			PayloadJSON:    string(payload),
			HoldUntil:      holdUntil,
			CreatedAt:      now,
		}, repeat)
		if err != nil || !inserted || inQuiet {
			continue
		}
		e.deliverNotification(ctx, ncfg, row, ev, now)
	}
}

func (e *StandaloneEngine) flushNotifications(ctx context.Context, now time.Time) {
	flushed, err := e.store.FlushHeldNotifications(ctx, now)
	if err != nil {
		return
	}
	for _, row := range flushed {
		ncfg, ok := e.cfg.Notifiers[row.Notifier]
		if !ok || !ncfg.Enabled {
			continue
		}
		var ev NotificationEvent
		if err := json.Unmarshal([]byte(row.PayloadJSON), &ev); err != nil {
			continue
		}
		e.deliverNotification(ctx, ncfg, row, ev, now)
	}
}

func (e *StandaloneEngine) deliverNotification(ctx context.Context, ncfg StandaloneNotifierConfig, row hubstore.NotificationLog, ev NotificationEvent, now time.Time) {
	p, ok := e.reg.Notifier(ncfg.Plugin)
	if !ok {
		_ = e.store.RecordNotificationAttempt(ctx, row.NotificationID, hubstore.NotificationFailed, "notifier plugin not registered", now)
		return
	}
	params := map[string]any{}
	if ncfg.WebhookURLFile != "" {
		params["webhook_url_file"] = ncfg.WebhookURLFile
	}
	if ncfg.WebhookURLEnv != "" {
		params["webhook_url_env"] = ncfg.WebhookURLEnv
	}
	if ncfg.Endpoint != "" {
		params["endpoint"] = ncfg.Endpoint
	}
	if ncfg.HMACSecretFile != "" {
		params["hmac_secret_file"] = ncfg.HMACSecretFile
	}
	if ncfg.HMACSecretEnv != "" {
		params["hmac_secret_env"] = ncfg.HMACSecretEnv
	}
	if ncfg.HMACHeader != "" {
		params["hmac_header"] = ncfg.HMACHeader
	}
	timeout := ncfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	nctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := p.Notify(nctx, NotifyRequest{Event: ev, Params: params, Secrets: e.secrets})
	if err != nil {
		_ = e.store.RecordNotificationAttempt(ctx, row.NotificationID, hubstore.NotificationFailed, ScrubError(err, KnownSecretsFrom(e.secrets)...), now)
		return
	}
	_ = e.store.RecordNotificationAttempt(ctx, row.NotificationID, hubstore.NotificationSent, "", now)
}

func (e *StandaloneEngine) inQuietHours(now time.Time, sev Severity) (bool, time.Time) {
	qh := e.cfg.QuietHours
	if !qh.Enabled || qh.Start == "" || qh.End == "" {
		return false, time.Time{}
	}
	if slices.Contains(qh.BypassSeverities, sev) {
		return false, time.Time{}
	}
	loc, err := time.LoadLocation(qh.Timezone)
	if err != nil {
		loc = time.UTC
	}
	local := now.In(loc)
	startMin, ok1 := parseHHMM(qh.Start)
	endMin, ok2 := parseHHMM(qh.End)
	if !ok1 || !ok2 {
		return false, time.Time{}
	}
	curMin := local.Hour()*60 + local.Minute()
	inWindow := false
	if startMin < endMin {
		inWindow = curMin >= startMin && curMin < endMin
	} else {
		inWindow = curMin >= startMin || curMin < endMin
	}
	if !inWindow {
		return false, time.Time{}
	}
	endLocal := time.Date(local.Year(), local.Month(), local.Day(), endMin/60, endMin%60, 0, 0, loc)
	if !endLocal.After(local) {
		endLocal = endLocal.Add(24 * time.Hour)
	}
	return true, endLocal.UTC()
}

func parseHHMM(s string) (int, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return 0, false
	}
	var h, m int
	if _, err := fmt.Sscanf(parts[0], "%d", &h); err != nil || h < 0 || h > 23 {
		return 0, false
	}
	if _, err := fmt.Sscanf(parts[1], "%d", &m); err != nil || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func severityAtLeast(sev, minSev Severity) bool {
	if minSev == "" {
		return true
	}
	rank := map[Severity]int{
		SeverityInfo: 1,
		SeveritySev3: 2,
		SeveritySev2: 3,
		SeveritySev1: 4,
	}
	return rank[sev] >= rank[minSev]
}

func (e *StandaloneEngine) repoIDFor(checkRepo string) string {
	if strings.TrimSpace(checkRepo) != "" {
		return strings.TrimSpace(checkRepo)
	}
	return e.cfg.HubRepoID
}

func (e *StandaloneEngine) resolvePlugin(pluginName, providerName string) (resolvedPlugin, endpoint, secretRef string) {
	resolvedPlugin = strings.TrimSpace(pluginName)
	if providerName != "" {
		if prov, ok := e.cfg.Providers[providerName]; ok {
			endpoint = prov.Endpoint
			secretRef = prov.SecretRef
			if resolvedPlugin == "" {
				resolvedPlugin = prov.Plugin
			}
			// If an external provider is registered under its provider name, prefer it.
			if _, exists := e.reg.Probe(providerName); exists {
				resolvedPlugin = providerName
			} else if _, exists := e.reg.Remediation(providerName); exists {
				resolvedPlugin = providerName
			}
		}
	}
	return resolvedPlugin, endpoint, secretRef
}

func normalizeCheckStatus(s string) string {
	switch s {
	case string(StatusOK), string(StatusDegraded), string(StatusFailing),
		string(StatusSuppressed), string(StatusError), string(StatusTimeout):
		return s
	default:
		return string(StatusError)
	}
}

func newWatcherID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}
