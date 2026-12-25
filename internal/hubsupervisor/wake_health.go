package hubsupervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// Wake-health flow, wake kinds, outcomes, and defaults.
const (
	// WakeHealthFlowName is the hub_flow_state flow_name and wake flow for
	// supervisor wake-health and alert-watermark escalations.
	WakeHealthFlowName = "wake-health"

	// WakeSupervisorWakeSkipped is emitted when consecutive skipped, degraded,
	// or dropped wake outcomes for the same (flow, target) reach the configured
	// threshold.
	WakeSupervisorWakeSkipped = "supervisor-wake-skipped"

	// WakeAlertWatermarkStale is emitted once per stale window when an enabled
	// alert source's watermark stops advancing beyond WatermarkStaleAfter.
	WakeAlertWatermarkStale = "alert-watermark-stale"

	// Wake outcomes matching SupervisorAck.outcome plus hub-side "dropped".
	WakeOutcomeOK       = "ok"
	WakeOutcomeSkipped  = "skipped"
	WakeOutcomeDegraded = "degraded"
	WakeOutcomeDropped  = "dropped"

	// DefaultWakeSkipEscalationThreshold is the default number of consecutive
	// skipped, degraded, or dropped wakes before escalating.
	DefaultWakeSkipEscalationThreshold = 3
	// MinWakeSkipEscalationThreshold and MaxWakeSkipEscalationThreshold bound
	// configurable wake_skip_escalation_threshold values.
	MinWakeSkipEscalationThreshold = 1
	MaxWakeSkipEscalationThreshold = 20

	// DefaultWatermarkStaleAfter is the floor for alert watermark staleness
	// detection: max(3*poll_interval, DefaultWatermarkStaleAfter).
	DefaultWatermarkStaleAfter = 30 * time.Minute

	// DefaultWakeHealthInterval is how often Host checks alert watermarks.
	DefaultWakeHealthInterval = time.Minute

	wakeHealthSchemaVersion = 1
	wakeSkipKeyPrefix       = "skip:"
	watermarkKeyPrefix      = "watermark:"
	alertPollKeyPrefix      = "poll:"
)

// WakeOutcomeEvent reports one supervisor wake delivery outcome to
// WakeHealthTracker.
type WakeOutcomeEvent struct {
	Flow         string
	Target       string
	Repo         string
	SupervisorID string
	// Outcome is "" / "ok", "skipped", "degraded", or "dropped".
	Outcome string
	Reason  string
}

// WakeHealthTracker tracks consecutive supervisor wake skips/degradations per
// (flow, target) and alert-source watermark staleness in hub_flow_state under
// flow_name = "wake-health".
//
// Escalations use supervisorflows fact keys (FactCause, FactConditionRank,
// FactAtRisk, FactImpact) so supervisorflows.Classify/Subject/Cause/Worse and
// StaleReconciler.PruneCleared handle severity, worsening, and cause-gone
// auto-close without duplicating escalation state.
type WakeHealthTracker struct {
	Store FlowStateStore
	// Audit records wake-health escalations in hub_action_audit; nil skips.
	Audit interface {
		AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
	}
	// OnChange, when set, notifies listeners (e.g. SSE supervisors channel)
	// when a wake-health escalation opens or clears.
	OnChange func()
	// SkipThreshold is the consecutive non-ok wake count that triggers
	// supervisor-wake-skipped; <= 0 uses DefaultWakeSkipEscalationThreshold.
	SkipThreshold int
	// WatermarkStaleAfter overrides the default staleness window
	// max(3*poll_interval, DefaultWatermarkStaleAfter) when > 0.
	WatermarkStaleAfter time.Duration
	Actor               string
	Now                 func() time.Time

	mu sync.Mutex
}

type wakeSkipState struct {
	Flow             string    `json:"flow"`
	Target           string    `json:"target"`
	ConsecutiveSkips int       `json:"consecutive_skips"`
	LastOutcome      string    `json:"last_outcome,omitempty"`
	LastReason       string    `json:"last_reason,omitempty"`
	Escalated        bool      `json:"escalated,omitempty"`
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

type watermarkHealthState struct {
	LastSignature  string    `json:"last_signature,omitempty"`
	LastAdvancedAt time.Time `json:"last_advanced_at,omitempty"`
	StaleEscalated bool      `json:"stale_escalated,omitempty"`
	EscalatedAt    time.Time `json:"escalated_at,omitempty"`
}

// NormalizeWakeOutcome maps a SupervisorAck outcome (or hub-side "dropped") to
// its canonical value. Empty is treated as "ok" for backwards compatibility
// with older supervisor runtimes.
func NormalizeWakeOutcome(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", WakeOutcomeOK:
		return WakeOutcomeOK
	case WakeOutcomeSkipped:
		return WakeOutcomeSkipped
	case WakeOutcomeDegraded:
		return WakeOutcomeDegraded
	case WakeOutcomeDropped:
		return WakeOutcomeDropped
	default:
		return WakeOutcomeDegraded
	}
}

// EffectiveWatermarkStaleAfter returns configured when > 0, or else
// max(3*pollInterval, DefaultWatermarkStaleAfter).
func EffectiveWatermarkStaleAfter(configured, pollInterval time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	return max(3*pollInterval, DefaultWatermarkStaleAfter)
}

// WakeSkipCause returns the supervisorflows.FactCause for a
// supervisor-wake-skipped escalation on (flow, target).
func WakeSkipCause(flow, target string) string {
	return "wake-skip:" + wakeSkipTarget(flow, target)
}

// AlertWatermarkCause returns the supervisorflows.FactCause for an
// alert-watermark-stale escalation on source.
func AlertWatermarkCause(source string) string {
	return "alert-watermark:" + strings.TrimSpace(source)
}

func wakeSkipTarget(flow, target string) string {
	flow = strings.TrimSpace(flow)
	target = strings.TrimSpace(target)
	if flow == "" {
		return target
	}
	if target == "" {
		return flow
	}
	return flow + "|" + target
}

func wakeSkipStateKey(flow, target string) string {
	return wakeSkipKeyPrefix + wakeSkipTarget(flow, target)
}

func (t *WakeHealthTracker) now() time.Time {
	if t != nil && t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

func (t *WakeHealthTracker) actor() string {
	if t != nil && t.Actor != "" {
		return t.Actor
	}
	return DefaultActor
}

func (t *WakeHealthTracker) skipThreshold() int {
	if t == nil || t.SkipThreshold <= 0 {
		return DefaultWakeSkipEscalationThreshold
	}
	return t.SkipThreshold
}

func (t *WakeHealthTracker) notify() {
	if t != nil && t.OnChange != nil {
		t.OnChange()
	}
}

// RecordWakeOutcome updates consecutive wake skip/degraded/dropped state for
// (ev.Flow, ev.Target). When consecutive non-ok outcomes reach SkipThreshold,
// it returns a normalized supervisor-wake-skipped WakeException. When a
// subsequent "ok" outcome arrives, it resets the counter and, if an escalation
// was active, returns its cause string for StaleReconciler.PruneCleared.
func (t *WakeHealthTracker) RecordWakeOutcome(ctx context.Context, ev WakeOutcomeEvent) (*supervisorflows.WakeException, string, error) {
	if t == nil {
		return nil, "", nil
	}
	if t.Store == nil {
		return nil, "", errors.New("hubsupervisor: wake health tracker requires a flow state store")
	}
	flow := strings.TrimSpace(ev.Flow)
	target := strings.TrimSpace(ev.Target)
	// Never escalate wake-health wakes recursively.
	if flow == WakeHealthFlowName || (flow == "" && target == "") {
		return nil, "", nil
	}
	outcome := NormalizeWakeOutcome(ev.Outcome)
	key := wakeSkipStateKey(flow, target)
	now := t.now()

	t.mu.Lock()
	defer t.mu.Unlock()

	fs, err := t.Store.GetFlowState(ctx, WakeHealthFlowName, key)
	found := true
	if errors.Is(err, hubstore.ErrNotFound) {
		found = false
		err = nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: load wake-health state %s: %w", key, err)
	}

	var st wakeSkipState
	if found && strings.TrimSpace(fs.StateJSON) != "" {
		_ = json.Unmarshal([]byte(fs.StateJSON), &st)
	}

	if outcome == WakeOutcomeOK {
		if !found || (st.ConsecutiveSkips == 0 && !st.Escalated) {
			return nil, "", nil
		}
		wasEscalated := st.Escalated
		if err := t.Store.DeleteFlowState(ctx, WakeHealthFlowName, key); err != nil {
			return nil, "", fmt.Errorf("hubsupervisor: reset wake-health state %s: %w", key, err)
		}
		if wasEscalated {
			t.notify()
			return nil, WakeSkipCause(flow, target), nil
		}
		return nil, "", nil
	}

	reason := supervisorflows.Scrub(ev.Reason, 256)
	st.Flow = flow
	st.Target = target
	st.ConsecutiveSkips++
	st.LastOutcome = outcome
	st.LastReason = reason
	st.UpdatedAt = now

	threshold := t.skipThreshold()
	escalate := st.ConsecutiveSkips >= threshold
	if escalate {
		st.Escalated = true
	}

	raw, err := json.Marshal(st)
	if err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: marshal wake-health state %s: %w", key, err)
	}
	if err := t.Store.PutFlowState(ctx, hubstore.FlowState{
		FlowName:      WakeHealthFlowName,
		StateKey:      key,
		SchemaVersion: wakeHealthSchemaVersion,
		StateJSON:     string(raw),
		UpdatedAt:     now,
	}); err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: save wake-health state %s: %w", key, err)
	}
	if !escalate {
		return nil, "", nil
	}

	wakeTarget := wakeSkipTarget(flow, target)
	cause := WakeSkipCause(flow, target)
	summary := fmt.Sprintf("supervisor %s %d consecutive %s wakes for %s", outcome, st.ConsecutiveSkips, flow, target)
	if reason != "" {
		summary += ": " + reason
	}
	facts := map[string]any{
		"flow":                            flow,
		"target":                          target,
		"consecutive_skips":               st.ConsecutiveSkips,
		"threshold":                       threshold,
		"outcome":                         outcome,
		"reason":                          reason,
		supervisorflows.FactCause:         cause,
		supervisorflows.FactConditionRank: st.ConsecutiveSkips,
		supervisorflows.FactAtRisk:        []string{supervisorflows.AtRiskProduction},
		supervisorflows.FactImpact:        fmt.Sprintf("Supervisor has not acted on %d consecutive %s wakes for %s", st.ConsecutiveSkips, flow, target),
	}
	if ev.SupervisorID != "" {
		facts["supervisor_id"] = ev.SupervisorID
	}
	w := supervisorflows.WakeException{
		Flow:     WakeHealthFlowName,
		Kind:     WakeSupervisorWakeSkipped,
		Severity: supervisorflows.WakeEscalate,
		Repo:     strings.TrimSpace(ev.Repo),
		Target:   wakeTarget,
		Summary:  supervisorflows.Scrub(summary, 400),
		Facts:    facts,
		DedupKey: strings.Join([]string{WakeHealthFlowName, WakeSupervisorWakeSkipped, flow, target}, "|"),
	}.Normalize(WakeHealthFlowName, now)

	t.audit(ctx, ev.Repo, "supervisor.wake_skipped", wakeTarget, map[string]any{
		"flow": flow, "target": target, "supervisorId": ev.SupervisorID,
		"outcome": outcome, "reason": reason, "consecutiveSkips": st.ConsecutiveSkips, "threshold": threshold,
	})
	t.notify()
	return &w, "", nil
}

// CheckAlertWatermarks inspects stored alert-source watermarks in
// hub_flow_state (flow_name = "alerts") for every enabled source in sources.
// If an enabled source's watermark has not advanced for staleAfter, it emits
// one alert-watermark-stale escalation for that stale window; once the
// watermark advances again, it returns the source's cause string in cleared so
// StaleReconciler.PruneCleared auto-closes the escalation.
func (t *WakeHealthTracker) CheckAlertWatermarks(
	ctx context.Context,
	sources map[string]config.AlertSource,
	pollInterval time.Duration,
) ([]supervisorflows.WakeException, []string, error) {
	if t == nil || len(sources) == 0 {
		return nil, nil, nil
	}
	if t.Store == nil {
		return nil, nil, errors.New("hubsupervisor: wake health tracker requires a flow state store")
	}

	names := make([]string, 0, len(sources))
	for name, src := range sources {
		if src.Enabled {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil, nil
	}
	slices.Sort(names)

	staleAfter := EffectiveWatermarkStaleAfter(t.WatermarkStaleAfter, pollInterval)
	now := t.now()

	t.mu.Lock()
	defer t.mu.Unlock()

	var (
		wakes   []supervisorflows.WakeException
		cleared []string
		errs    []error
	)
	for _, name := range names {
		src := sources[name]
		w, c, err := t.checkOneAlertWatermark(ctx, name, src, staleAfter, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if w != nil {
			wakes = append(wakes, *w)
		}
		if c != "" {
			cleared = append(cleared, c)
		}
	}
	return wakes, cleared, errors.Join(errs...)
}

func (t *WakeHealthTracker) checkOneAlertWatermark(
	ctx context.Context,
	name string,
	src config.AlertSource,
	staleAfter time.Duration,
	now time.Time,
) (*supervisorflows.WakeException, string, error) {
	alertRow, err := t.Store.GetFlowState(ctx, supervisorflows.AlertsFlowName, alertPollKeyPrefix+name)
	foundAlert := true
	if errors.Is(err, hubstore.ErrNotFound) {
		foundAlert = false
		err = nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: read alerts state for %s: %w", name, err)
	}

	curSig, explicitAdvance := parseAlertWatermark(alertRow.StateJSON, src.Transport)

	key := watermarkKeyPrefix + name
	healthRow, err := t.Store.GetFlowState(ctx, WakeHealthFlowName, key)
	foundHealth := true
	if errors.Is(err, hubstore.ErrNotFound) {
		foundHealth = false
		err = nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: read watermark health state for %s: %w", name, err)
	}

	var st watermarkHealthState
	if foundHealth && strings.TrimSpace(healthRow.StateJSON) != "" {
		_ = json.Unmarshal([]byte(healthRow.StateJSON), &st)
	}

	var clearedCause string
	if !foundHealth || st.LastAdvancedAt.IsZero() {
		st.LastSignature = curSig
		switch {
		case !explicitAdvance.IsZero():
			st.LastAdvancedAt = explicitAdvance.UTC()
		case foundAlert && !alertRow.UpdatedAt.IsZero():
			st.LastAdvancedAt = alertRow.UpdatedAt.UTC()
		default:
			st.LastAdvancedAt = now
		}
	} else {
		advanced := (curSig != "" && curSig != st.LastSignature) ||
			(!explicitAdvance.IsZero() && explicitAdvance.After(st.LastAdvancedAt))
		if advanced {
			st.LastSignature = curSig
			st.LastAdvancedAt = now
			if !explicitAdvance.IsZero() && explicitAdvance.After(st.LastAdvancedAt) {
				st.LastAdvancedAt = explicitAdvance.UTC()
			}
			if st.StaleEscalated {
				st.StaleEscalated = false
				st.EscalatedAt = time.Time{}
				clearedCause = AlertWatermarkCause(name)
			}
		}
	}

	var wake *supervisorflows.WakeException
	if clearedCause == "" {
		if staleFor := now.Sub(st.LastAdvancedAt); staleFor >= staleAfter && !st.StaleEscalated {
			st.StaleEscalated = true
			st.EscalatedAt = now
			cause := AlertWatermarkCause(name)
			repo := alertSourcePrimaryRepo(src)
			w := supervisorflows.WakeException{
				Flow:     WakeHealthFlowName,
				Kind:     WakeAlertWatermarkStale,
				Severity: supervisorflows.WakeEscalate,
				Repo:     repo,
				Target:   name,
				Summary: supervisorflows.Scrub(
					fmt.Sprintf("alert source %s watermark has not advanced for %s", name, staleFor.Truncate(time.Minute)),
					400,
				),
				Facts: map[string]any{
					supervisorflows.FactSource: name,
					supervisorflows.FactCause:  cause,
					supervisorflows.FactAtRisk: []string{supervisorflows.AtRiskProduction},
					supervisorflows.FactImpact: fmt.Sprintf("Alert source %s watermark is stale; new incidents may go unreported", name),
					"transport":                src.Transport,
					"last_advanced_at":         st.LastAdvancedAt.UTC().Format(time.RFC3339),
					"stale_seconds":            int(staleFor / time.Second),
					"stale_after_seconds":      int(staleAfter / time.Second),
				},
				DedupKey: strings.Join([]string{WakeHealthFlowName, WakeAlertWatermarkStale, name}, "|"),
			}.Normalize(WakeHealthFlowName, now)
			wake = &w
		}
	}

	raw, err := json.Marshal(st)
	if err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: marshal watermark health state for %s: %w", name, err)
	}
	if err := t.Store.PutFlowState(ctx, hubstore.FlowState{
		FlowName:      WakeHealthFlowName,
		StateKey:      key,
		SchemaVersion: wakeHealthSchemaVersion,
		StateJSON:     string(raw),
		UpdatedAt:     now,
	}); err != nil {
		return nil, "", fmt.Errorf("hubsupervisor: save watermark health state for %s: %w", name, err)
	}

	if wake != nil {
		t.audit(ctx, wake.Repo, "supervisor.watermark_stale", name, map[string]any{
			"source": name, "transport": src.Transport,
			"lastAdvancedAt":    st.LastAdvancedAt.UTC().Format(time.RFC3339),
			"staleAfterSeconds": int(staleAfter / time.Second),
		})
		t.notify()
	} else if clearedCause != "" {
		t.notify()
	}
	return wake, clearedCause, nil
}

// parseAlertWatermark extracts a canonical digest of the watermark fields in
// an alerts-state JSON payload and the latest explicit watermark timestamp.
// For mcp sources, only supervisor-owned watermark fields (cursor, channels,
// last_acked_at) count because AlertsFlow updates last_polled_at whenever it
// emits an alerts-mcp-poll wake. For http/command sources, a successful poll
// (failures == 0) advances last_polled_at as well as cursor.
func parseAlertWatermark(stateJSON, transport string) (sig string, advanceAt time.Time) {
	if strings.TrimSpace(stateJSON) == "" {
		return "", time.Time{}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stateJSON), &fields); err != nil || len(fields) == 0 {
		return "", time.Time{}
	}
	var failures int
	if raw, ok := fields["failures"]; ok {
		_ = json.Unmarshal(raw, &failures)
	}

	payload := map[string]any{}
	addNonEmpty := func(key string) {
		raw, ok := fields[key]
		if !ok || len(raw) == 0 {
			return
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil || v == nil {
			return
		}
		switch tv := v.(type) {
		case string:
			if strings.TrimSpace(tv) == "" {
				return
			}
		case map[string]any:
			if len(tv) == 0 {
				return
			}
		}
		payload[key] = v
	}

	addNonEmpty("cursor")
	addNonEmpty("channels")
	addNonEmpty("last_acked_at")

	if raw, ok := fields["last_acked_at"]; ok {
		var ts string
		if json.Unmarshal(raw, &ts) == nil {
			if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(ts)); err == nil {
				advanceAt = parsed.UTC()
			}
		}
	}

	if !strings.EqualFold(strings.TrimSpace(transport), "mcp") && failures == 0 {
		addNonEmpty("last_polled_at")
		if raw, ok := fields["last_polled_at"]; ok {
			var ts string
			if json.Unmarshal(raw, &ts) == nil {
				if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(ts)); err == nil && parsed.After(advanceAt) {
					advanceAt = parsed.UTC()
				}
			}
		}
	}

	if len(payload) == 0 {
		return "", advanceAt
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return "", advanceAt
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:8]), advanceAt
}

func alertSourcePrimaryRepo(src config.AlertSource) string {
	if r := strings.TrimSpace(src.TargetRepo); r != "" {
		return r
	}
	if len(src.ChannelRepos) == 0 {
		return ""
	}
	keys := make([]string, 0, len(src.ChannelRepos))
	for k := range src.ChannelRepos {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if r := strings.TrimSpace(src.ChannelRepos[k]); r != "" {
			return r
		}
	}
	return ""
}

func (t *WakeHealthTracker) audit(ctx context.Context, hubRepoID, action, target string, detail map[string]any) {
	if t == nil || t.Audit == nil {
		return
	}
	raw, _ := json.Marshal(detail)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, _ = t.Audit.AppendAudit(actx, hubstore.AuditEntry{
		At:         t.now(),
		ActorRole:  hubstore.RoleSupervisor,
		ActorName:  t.actor(),
		HubRepoID:  strings.TrimSpace(hubRepoID),
		Action:     action,
		Target:     target,
		Outcome:    hubstore.AuditOK,
		DetailJSON: string(raw),
	})
}
