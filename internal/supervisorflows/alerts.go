package supervisorflows

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// AlertsFlowName is the flow's registry name and its wake Flow field.
const AlertsFlowName = "alerts"

// Wake kinds the Alert Watch flow emits.
const (
	// AlertsWakeNewAlert: a firing alert no open bead covers and the flow has
	// not woken the LLM about; the LLM diagnoses it and files the bead.
	AlertsWakeNewAlert = "new-alert"
	// AlertsWakeRecurringNoise: a firing alert with an open bead reached the
	// recurring-noise threshold after its cooldown; the LLM re-triages and
	// escalates it.
	AlertsWakeRecurringNoise = "alert-recurring-noise"
	// AlertsWakeResolvedRecheck: a tracked alert resolved while its linked bead
	// carries needs-human; the flow posts a resolution note and wakes the LLM to
	// recheck and close the bead if recovered, without auto-closing it.
	AlertsWakeResolvedRecheck = "alert-resolved-recheck"
	// AlertsWakeMCPPoll: a transport "mcp" source is due; Go does not speak
	// MCP, so the LLM polls it on the flow's cadence.
	AlertsWakeMCPPoll = "alerts-mcp-poll"
	// AlertsWakeSourceDown: a source failed several polls in a row, has a stale
	// MCP watermark, has no resolvable target repository, or is reported
	// unavailable by the supervisor LLM after its MCP poll failed. Flow and
	// LLM share this kind so they deduplicate into one open escalation per
	// source+reason. When the alerts really cannot be read (AlertsReasonBlind) it is
	// sev1: nothing else would report an incident.
	AlertsWakeSourceDown = "alert-source-unavailable"
	// AlertsHubDedupPrefix prefixes alert-source-unavailable DedupKeys emitted
	// by a hub-hosted AlertsFlow (StateStore != nil), so hub-side level pruning
	// resolves only escalations the hub's own AlertsFlow emitted and never
	// closes escalations emitted by a local supervisor's AlertsFlow or CLI. The
	// "alerts@hub|" origin marker sits outside the local "alerts|..." key
	// grammar, so no local source name (including "hub") can collide with it.
	AlertsHubDedupPrefix = AlertsFlowName + "@hub|" + AlertsWakeSourceDown + "|"
)

// Standard reasons carried in Target "<source>|<reason>" and Facts["reason"]
// for unavailable or unroutable alert sources.
const (
	AlertsReasonPollFailed       = "poll-failed"
	AlertsReasonStaleWatermark   = "stale-watermark"
	AlertsReasonNoTargetRepo     = "no-target-repo"
	AlertsReasonMCPServerMissing = "mcp-server-missing"
)

const (
	alertsStateV = 1
	// alertsPollKeyPrefix and alertsWebhookKeyPrefix partition poll state from
	// webhook state in AlertsStateStore (and guard webhook keys from poll pruning).
	alertsPollKeyPrefix    = "poll:"
	alertsWebhookKeyPrefix = "webhook:"
	// alertsStateName and alertsLockName live in the supervisor directory.
	alertsLockName = "alerts-state.lock"
	// alertsCommentEvery rate-limits occurrence comments on one bead.
	alertsCommentEvery = 15 * time.Minute
	// alertsSourceDownAfter is the consecutive poll failures that wake the
	// LLM once.
	alertsSourceDownAfter = 3
	// alertsLockWait bounds the wait for the state lock.
	alertsLockWait = 5 * time.Second
	// alertsMaxStateBytes bounds the state file read.
	alertsMaxStateBytes = 4 << 20
	// alertBeadLabelPrefix prefixes the per-alert label a bead carries so the
	// flow can find it again.
	alertBeadLabelPrefix = "alert-fp:"
	// alertsFieldBytes caps untrusted text stored in state or a comment.
	alertsFieldBytes = 256
	// alertsMaxUnroutableChannels caps tracked unroutable channel names per source.
	alertsMaxUnroutableChannels = 32
)

// AlertBead is one open bead as the flow reads it for dedup.
type AlertBead struct {
	ID          string
	Title       string
	Description string
	Priority    int
	Labels      []string
}

// AlertBeads is the bead capability the flow needs and nothing else; it never
// shells out to bd itself, and it never creates beads (the LLM does).
type AlertBeads interface {
	// OpenAlertBeads lists beads in open, in_progress or blocked status that
	// carry the source:<source> label in the repository at repo.
	OpenAlertBeads(ctx context.Context, repo, source string) ([]AlertBead, error)
	// CommentBead appends a comment to bead id in the repository at repo.
	CommentBead(ctx context.Context, repo, id, text string) error
}

// AlertBeadCloser is optionally implemented by AlertBeads backends that can
// auto-close auto-filed alert beads (excluding needs-human beads) when their
// alert resolves.
type AlertBeadCloser interface {
	// CloseBead closes bead id in the repository at repo with reason.
	CloseBead(ctx context.Context, repo, id, reason string) error
}

// AlertsPoller polls one feed source from since; PollAlertsFeed is the default.
type AlertsPoller func(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error)

// AlertsStateStore persists per-source alert watch state (cursors, processed
// message IDs, open alert episodes) keyed by stateKey (for example
// "poll:<name>" or "webhook:<name>"). When AlertsFlow.StateStore is nil, the
// flow uses the local alerts-state.json file and flock.
type AlertsStateStore interface {
	// LoadSource returns the stored JSON state for stateKey, or (nil, false, nil)
	// when no state exists for stateKey yet.
	LoadSource(ctx context.Context, stateKey string) (raw []byte, ok bool, err error)
	// SaveSource persists raw JSON state for stateKey with schemaVersion at now.
	SaveSource(ctx context.Context, stateKey string, schemaVersion int, raw []byte, now time.Time) error
	// ListSources returns all stored state keys.
	ListSources(ctx context.Context) ([]string, error)
	// DeleteSource removes stateKey; deleting an absent key is a no-op.
	DeleteSource(ctx context.Context, stateKey string) error
}

// AlertsIngestResult summarizes one batch of alert messages ingested by
// AlertsFlow.IngestMessages.
type AlertsIngestResult struct {
	// Received is the number of messages supplied to IngestMessages.
	Received int
	// Processed is the number of messages newly handled without error,
	// including excluded channels and dropped unroutable-channel alerts.
	Processed int
	// Wakes are the WakeExceptions emitted for this batch.
	Wakes []WakeException
	// Cleared lists the causes the batch reported gone (Env.Clear): an alert
	// resolved in the batch, or one quiet past the quiet window (marked
	// QuietCleared). It is sorted and without repeats; nil when none. The
	// caller closes the open escalations whose Cause is listed
	// (ClosesOnClear: a quiet clear closes no sev1).
	Cleared []string
}

// AlertsFlow is the deterministic Alert Watch: it polls http and command
// feeds, keeps watermarks, comments occurrences and resolutions on open beads
// in Go, and wakes the LLM only for a brand-new firing alert (and for the
// legacy mcp transport, which Go cannot read).
type AlertsFlow struct {
	// Home is the user's home directory, under which alerts-state.json lives.
	// Empty means os.UserHomeDir when StateStore is nil.
	Home string
	// StateStore persists per-source state keyed by stateKey ("poll:<name>" or
	// "webhook:<name>"). When nil, the flow uses local alerts-state.json + flock.
	StateStore AlertsStateStore
	// Beads lists and comments beads; nil means no dedup and no comments, so
	// each new alert wakes the LLM once.
	Beads AlertBeads
	// Poll overrides polling entirely; it is the test seam. When nil the
	// flow polls through FeedClient.
	Poll AlertsPoller
	// FeedClient polls http and command sources, including OIDC ones, and
	// caches one token provider per source. When nil and Poll is nil it
	// defaults to &AlertsFeedClient{Home: home}.
	FeedClient *AlertsFeedClient
	// GuardrailsForRepo, when non-nil, returns per-repository guardrails whose
	// NeverUnattended tokens apply alongside env.Guardrails.NeverUnattended.
	GuardrailsForRepo func(repo string) config.Guardrails
	// WebhookSource, when non-nil, returns the current AlertSource routing
	// config for a push webhook name (and false when disabled or removed).
	// Tick uses it to reconcile stored webhook:* unroutable-channel state and
	// keep no-target-repo level wakes emitted until routing is fixed.
	WebhookSource func(name string) (config.AlertSource, bool)

	mu       sync.Mutex
	localMu  sync.Mutex
	keyMu    sync.Mutex
	keyLocks map[string]*sync.Mutex
}

// Name implements Flow.
func (a *AlertsFlow) Name() string { return AlertsFlowName }

// Enabled implements Flow.
func (a *AlertsFlow) Enabled(cfg config.Supervisor) bool { return cfg.Alerts.Enabled }

// Interval implements Flow: the configured poll cadence.
func (a *AlertsFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.Alerts.PollIntervalSeconds) * time.Second
}

// LevelKinds implements LevelFlow: alert-source-unavailable is re-emitted on
// every tick while the source remains unavailable, so the runner or hub closes
// its escalation automatically once the source recovers.
func (*AlertsFlow) LevelKinds() []string { return []string{AlertsWakeSourceDown} }

var _ LevelFlow = (*AlertsFlow)(nil)

// Tick implements Flow. It polls every enabled source once and returns only
// the exceptions that need the LLM; a quiet tick returns nil, nil.
func (a *AlertsFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if a.StateStore != nil {
		return a.tickStore(ctx, env, now)
	}
	return a.tickLocal(ctx, env, now)
}

func (a *AlertsFlow) tickStore(ctx context.Context, env Env, now time.Time) ([]WakeException, error) {
	cfg := env.Config.Alerts
	names := enabledAlertSources(cfg.Sources)

	var (
		wakes []WakeException
		errs  []error
	)
	for _, name := range names {
		src := cfg.Sources[name]
		stateKey := alertsPollKeyPrefix + name
		w, err := a.tickStoreSource(ctx, env, name, stateKey, src, now)
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "alerts: source %s: %v", name, err)
			errs = append(errs, fmt.Errorf("source %s: %w", name, err))
		}
	}

	// Reconcile stored webhook:* unroutable-channel state so hub level pruning
	// never closes an open webhook no-target-repo escalation while routing is
	// still missing, and prune disabled poll:* keys (webhook:* state is never
	// pruned by Tick).
	keys, err := a.StateStore.ListSources(ctx)
	if err != nil {
		logf(env, "alerts: listing stored sources: %v", err)
		env.unobserved("")
		errs = append(errs, fmt.Errorf("listing stored sources: %w", err))
	} else {
		slices.Sort(keys)
		for _, k := range keys {
			if strings.HasPrefix(k, alertsWebhookKeyPrefix) {
				w, werr := a.tickStoreWebhook(ctx, env, k, now)
				wakes = append(wakes, w...)
				if werr != nil {
					logf(env, "alerts: webhook %s: %v", k, werr)
					env.unobserved("")
					errs = append(errs, fmt.Errorf("webhook %s: %w", k, werr))
				}
				continue
			}
			if !strings.HasPrefix(k, alertsPollKeyPrefix) {
				continue
			}
			name := strings.TrimPrefix(k, alertsPollKeyPrefix)
			if s, ok := cfg.Sources[name]; !ok || !s.Enabled {
				unlock := a.lockKey(k)
				derr := a.StateStore.DeleteSource(ctx, k)
				unlock()
				if derr != nil {
					logf(env, "alerts: pruning source %s: %v", k, derr)
					errs = append(errs, fmt.Errorf("pruning source %s: %w", k, derr))
				}
			}
		}
	}

	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

func (a *AlertsFlow) tickStoreSource(ctx context.Context, env Env, name, stateKey string, src config.AlertSource, now time.Time) ([]WakeException, error) {
	unlock := a.lockKey(stateKey)
	defer unlock()

	ss, err := loadAlertSourceState(ctx, a.StateStore, stateKey, env)
	if err != nil {
		env.unobserved("")
		return nil, err
	}
	before, _ := json.Marshal(ss)

	var (
		wakes   []WakeException
		pollErr error
	)
	if src.Transport == "mcp" {
		wakes = a.tickMCPSource(env, name, src, ss, now)
	} else {
		wakes, pollErr = a.pollSource(ctx, env, a.Home, name, src, ss, now)
	}

	after, _ := json.Marshal(ss)
	if string(before) != string(after) {
		if err := saveAlertSourceState(ctx, a.StateStore, stateKey, ss, now); err != nil {
			env.unobserved("")
			return nil, err
		}
	}
	return wakes, pollErr
}

func (a *AlertsFlow) tickStoreWebhook(ctx context.Context, env Env, stateKey string, now time.Time) ([]WakeException, error) {
	name := strings.TrimPrefix(stateKey, alertsWebhookKeyPrefix)
	unlock := a.lockKey(stateKey)
	defer unlock()

	ss, err := loadAlertSourceState(ctx, a.StateStore, stateKey, env)
	if err != nil {
		return nil, err
	}
	before, _ := json.Marshal(ss)
	// Webhook alerts are pushed, never polled, so a quiet alert is the only
	// way a non-critical one ends without a resolve message.
	ss.expireQuiet(env, name, now)
	if !ss.hasUnroutable() {
		after, _ := json.Marshal(ss)
		if string(before) != string(after) {
			if err := saveAlertSourceState(ctx, a.StateStore, stateKey, ss, now); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	src, ok := a.lookupWebhookSource(env, name)
	if !ok {
		ss.UnroutableChannels = nil
		ss.UnroutableOverflow = 0
	} else {
		ss.reconcileUnroutableChannels(src, env.RepoRoot)
	}
	after, _ := json.Marshal(ss)
	if string(before) != string(after) {
		if err := saveAlertSourceState(ctx, a.StateStore, stateKey, ss, now); err != nil {
			return nil, err
		}
	}
	if !ss.hasUnroutable() {
		return nil, nil
	}
	return []WakeException{a.unroutableChannelsWake(env.RepoRoot, name, src, ss)}, nil
}

func (a *AlertsFlow) lookupWebhookSource(env Env, name string) (config.AlertSource, bool) {
	if a.WebhookSource != nil {
		return a.WebhookSource(name)
	}
	if s, ok := env.Config.Alerts.Sources[name]; ok && s.Enabled {
		return s, true
	}
	return config.AlertSource{}, false
}

func (a *AlertsFlow) tickLocal(ctx context.Context, env Env, now time.Time) ([]WakeException, error) {
	home, err := a.localHome()
	if err != nil {
		return nil, err
	}
	a.localMu.Lock()
	defer a.localMu.Unlock()

	statePath := config.SupervisorAlertsStatePath(home)
	lock, err := lockAlertsState(filepath.Dir(statePath))
	if err != nil {
		return nil, err
	}
	defer lock.release()

	st, err := loadAlertsState(statePath, now, env)
	if err != nil {
		return nil, err
	}
	before, _ := json.Marshal(st)

	cfg := env.Config.Alerts
	names := enabledAlertSources(cfg.Sources)

	var (
		wakes []WakeException
		errs  []error
	)
	for _, name := range names {
		src := cfg.Sources[name]
		ss := st.source(name)
		if src.Transport == "mcp" {
			wakes = append(wakes, a.tickMCPSource(env, name, src, ss, now)...)
			continue
		}
		w, err := a.pollSource(ctx, env, home, name, src, ss, now)
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "alerts: source %s: %v", name, err)
			errs = append(errs, fmt.Errorf("source %s: %w", name, err))
		}
	}
	// A poll source configured out of existence takes its watermark with it;
	// webhook:* keys are never pruned by Tick, and any stored unroutable
	// webhook channels keep their no-target-repo escalation open until fixed.
	var webhookKeys []string
	for key := range st.Sources {
		if strings.HasPrefix(key, alertsWebhookKeyPrefix) {
			webhookKeys = append(webhookKeys, key)
			continue
		}
		name := strings.TrimPrefix(key, alertsPollKeyPrefix)
		if s, ok := cfg.Sources[name]; !ok || !s.Enabled {
			delete(st.Sources, key)
		}
	}
	slices.Sort(webhookKeys)
	for _, key := range webhookKeys {
		ss := st.Sources[key]
		if ss == nil {
			continue
		}
		name := strings.TrimPrefix(key, alertsWebhookKeyPrefix)
		ss.expireQuiet(env, name, now)
		if !ss.hasUnroutable() {
			continue
		}
		src, ok := a.lookupWebhookSource(env, name)
		if !ok {
			ss.UnroutableChannels = nil
			ss.UnroutableOverflow = 0
			continue
		}
		ss.reconcileUnroutableChannels(src, env.RepoRoot)
		if ss.hasUnroutable() {
			wakes = append(wakes, a.unroutableChannelsWake(env.RepoRoot, name, src, ss))
		}
	}

	after, _ := json.Marshal(st)
	if string(before) != string(after) {
		st.UpdatedAt = now.Format(time.RFC3339)
		if err := lock.save(statePath, st); err != nil {
			return nil, err
		}
	}
	if len(wakes) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return wakes, nil
}

// IngestMessages runs one batch of alert messages (for example from a push
// webhook) through the exact same filter, route, dedup, comment,
// recurring-noise re-wake, and wake pipeline as Tick, persisting state under
// stateKey.
func (a *AlertsFlow) IngestMessages(ctx context.Context, env Env, sourceName, stateKey string, src config.AlertSource, msgs []AlertsFeedMessage) (AlertsIngestResult, error) {
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	if stateKey == "" {
		if a.StateStore != nil {
			stateKey = alertsPollKeyPrefix + sourceName
		} else {
			stateKey = sourceName
		}
	}
	lookback := alertsLookback(env.Config.Alerts)

	// Collect the causes this batch clears for the result, and still tell the
	// caller's own Clear.
	var cleared []string
	outerClear := env.Clear
	env.Clear = func(cause string) {
		if cause != "" && !slices.Contains(cleared, cause) {
			cleared = append(cleared, cause)
		}
		if outerClear != nil {
			outerClear(cause)
		}
	}
	finish := func(res AlertsIngestResult) AlertsIngestResult {
		slices.Sort(cleared)
		res.Cleared = slices.Clone(cleared)
		return res
	}

	if a.StateStore != nil {
		unlock := a.lockKey(stateKey)
		defer unlock()

		ss, err := loadAlertSourceState(ctx, a.StateStore, stateKey, env)
		if err != nil {
			return AlertsIngestResult{Received: len(msgs)}, err
		}
		before, _ := json.Marshal(ss)
		res, applyErr := a.applyMessages(ctx, env, sourceName, src, ss, now, AlertsFeed{Messages: msgs})
		ss.expireQuiet(env, sourceName, now)
		res = finish(res)
		ss.prune(now, lookback)
		after, _ := json.Marshal(ss)
		if string(before) != string(after) {
			if err := saveAlertSourceState(ctx, a.StateStore, stateKey, ss, now); err != nil {
				return res, err
			}
		}
		return res, applyErr
	}

	home, err := a.localHome()
	if err != nil {
		return AlertsIngestResult{Received: len(msgs)}, err
	}
	a.localMu.Lock()
	defer a.localMu.Unlock()

	statePath := config.SupervisorAlertsStatePath(home)
	lock, err := lockAlertsState(filepath.Dir(statePath))
	if err != nil {
		return AlertsIngestResult{Received: len(msgs)}, err
	}
	defer lock.release()

	st, err := loadAlertsState(statePath, now, env)
	if err != nil {
		return AlertsIngestResult{Received: len(msgs)}, err
	}
	before, _ := json.Marshal(st)
	ss := st.source(stateKey)
	res, applyErr := a.applyMessages(ctx, env, sourceName, src, ss, now, AlertsFeed{Messages: msgs})
	ss.expireQuiet(env, sourceName, now)
	res = finish(res)
	ss.prune(now, lookback)
	after, _ := json.Marshal(st)
	if string(before) != string(after) {
		st.UpdatedAt = now.Format(time.RFC3339)
		if err := lock.save(statePath, st); err != nil {
			return res, err
		}
	}
	return res, applyErr
}

func (a *AlertsFlow) localHome() (string, error) {
	if a.Home != "" {
		return a.Home, nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("supervisorflows: alerts state path: no home directory")
	}
	return h, nil
}

func (a *AlertsFlow) lockKey(stateKey string) func() {
	a.keyMu.Lock()
	if a.keyLocks == nil {
		a.keyLocks = map[string]*sync.Mutex{}
	}
	m := a.keyLocks[stateKey]
	if m == nil {
		m = &sync.Mutex{}
		a.keyLocks[stateKey] = m
	}
	a.keyMu.Unlock()
	m.Lock()
	return m.Unlock
}

func enabledAlertSources(sources map[string]config.AlertSource) []string {
	names := make([]string, 0, len(sources))
	for name, src := range sources {
		if src.Enabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func alertsLookback(cfg config.SupervisorAlerts) time.Duration {
	hours := cfg.LookbackHours
	if hours <= 0 {
		hours = config.DefaultSupervisorAlerts().LookbackHours
	}
	return time.Duration(hours) * time.Hour
}

// feedClient returns FeedClient, creating the default on first use so its
// per-source token providers persist across ticks.
func (a *AlertsFlow) feedClient(home string) *AlertsFeedClient {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.FeedClient == nil {
		a.FeedClient = &AlertsFeedClient{Home: home}
	}
	return a.FeedClient
}

// sourceHasNoTargetRepo reports whether src has no target_repo, no non-empty
// channel_repos entry, and no supervisor RepoRoot fallback.
func sourceHasNoTargetRepo(src config.AlertSource, repoRoot string) bool {
	if strings.TrimSpace(src.TargetRepo) != "" || strings.TrimSpace(repoRoot) != "" {
		return false
	}
	for _, repo := range src.ChannelRepos {
		if strings.TrimSpace(repo) != "" {
			return false
		}
	}
	return true
}

func (a *AlertsFlow) sourceUnavailableWake(repo, name, reason, summary string, facts map[string]any) WakeException {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["source"] = name
	facts["reason"] = reason
	if AlertsReasonBlind(reason) {
		// Alerts that cannot be read hide every other incident: nothing else
		// would report a sev1, so this one is.
		facts[FactAtRisk] = []string{AtRiskProduction}
		facts[FactImpact] = "Alerts from source " + name + " cannot be read: a new incident would go unreported"
	}
	dedupKey := strings.Join([]string{AlertsFlowName, AlertsWakeSourceDown, name, reason}, "|")
	if a.StateStore != nil {
		dedupKey = AlertsHubDedupPrefix + name + "|" + reason
	}
	return WakeException{
		Kind:     AlertsWakeSourceDown,
		Severity: WakeEscalate,
		Repo:     repo,
		Target:   name + "|" + reason,
		Summary:  summary,
		Facts:    facts,
		DedupKey: dedupKey,
	}
}

// AlertsReasonBlind reports whether an alert-source-unavailable reason means the
// source's alerts really cannot be read (a poll failed, or the supervisor's MCP
// poll never advanced the watermark), as opposed to a configuration gap such
// as no target repository.
func AlertsReasonBlind(reason string) bool {
	switch reason {
	case AlertsReasonPollFailed, AlertsReasonStaleWatermark, AlertsReasonMCPServerMissing:
		return true
	}
	return false
}

// mcpWatermarkSignature returns a canonical digest of the supervisor-owned MCP
// watermark fields (channels, last_acked_at, cursor), or "" when no watermark
// has been recorded yet.
func mcpWatermarkSignature(ss *alertsSourceState) string {
	payload := map[string]any{}
	if ss.Cursor != "" {
		payload["cursor"] = ss.Cursor
	}
	for _, key := range []string{"channels", "last_acked_at"} {
		raw, ok := ss.Extra[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil || v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			if strings.TrimSpace(tv) == "" {
				continue
			}
		case map[string]any:
			if len(tv) == 0 {
				continue
			}
		}
		payload[key] = v
	}
	if len(payload) == 0 {
		return ""
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:8])
}

// tickMCPSource checks target-repo routability, tracks whether the supervisor
// advanced the MCP source's watermark since the last alerts-mcp-poll wake on
// the local path (StateStore == nil, where alerts-state.json is shared as the
// ack channel), and emits the scheduled alerts-mcp-poll wake plus any
// alert-source-unavailable level wake when the source has no target repo or
// its watermark stays stale for alertsSourceDownAfter poll intervals.
func (a *AlertsFlow) tickMCPSource(env Env, name string, src config.AlertSource, ss *alertsSourceState, now time.Time) []WakeException {
	if sourceHasNoTargetRepo(src, env.RepoRoot) {
		ss.MCPWakePending = false
		ss.MCPUnackedPolls = 0
		ss.LastAckWatermark = mcpWatermarkSignature(ss)
		return []WakeException{a.sourceUnavailableWake(
			env.RepoRoot, name, AlertsReasonNoTargetRepo,
			fmt.Sprintf("Alert source %s has no target_repo or channel_repos configured", name),
			map[string]any{"transport": src.Transport, "server": src.Server},
		)}
	}

	// Hub-hosted AlertsFlow (StateStore != nil) has no supervisor-to-hub ack
	// channel writing hub_flow_state, so stale-watermark tracking applies only
	// to local alerts-state.json mode. A watermark that stops advancing is how
	// a failed MCP poll shows, whatever [supervisor.runtime.mcp_servers] says:
	// a harness (agy) may get the server from its own configuration.
	trackStale := a.StateStore == nil
	curWM := ""
	if trackStale {
		curWM = mcpWatermarkSignature(ss)
		if curWM != "" && curWM != ss.LastAckWatermark {
			ss.MCPWakePending = false
			ss.MCPUnackedPolls = 0
			ss.LastAckWatermark = curWM
		}
	}

	var wakes []WakeException
	interval := time.Duration(env.Config.Alerts.PollIntervalSeconds) * time.Second
	last, hasLast := parseTime(ss.LastPolledAt)
	if !hasLast || now.Sub(last) >= interval-interval/10 {
		if trackStale {
			if !hasLast {
				ss.LastAckWatermark = curWM
				ss.MCPUnackedPolls = 0
			} else if ss.MCPWakePending {
				ss.MCPUnackedPolls++
			}
		}
		wakes = append(wakes, a.buildMCPWake(env, name, src, ss, now, trackStale))
	}

	if trackStale && ss.MCPUnackedPolls >= alertsSourceDownAfter {
		wakes = append(wakes, a.sourceUnavailableWake(
			env.RepoRoot, name, AlertsReasonStaleWatermark,
			fmt.Sprintf("Alert source %s watermark has not advanced for %d poll intervals", name, ss.MCPUnackedPolls),
			map[string]any{
				"transport":      src.Transport,
				"server":         src.Server,
				"unacked_polls":  ss.MCPUnackedPolls,
				"last_polled_at": ss.LastPolledAt,
			},
		))
	}
	return wakes
}

// buildMCPWake builds the scheduled alerts-mcp-poll wake and, when trackStale
// is true, marks a poll wake pending until the supervisor advances the
// source's watermark. The wake's dedup key carries the poll time so the
// registry never suppresses a due poll.
func (a *AlertsFlow) buildMCPWake(env Env, name string, src config.AlertSource, ss *alertsSourceState, now time.Time, trackStale bool) WakeException {
	ss.LastPolledAt = now.Format(time.RFC3339)
	if trackStale {
		ss.MCPWakePending = true
	}
	mode, maxPrio := effectiveDrain(env.Config.Alerts, src)
	repo := targetRepo(src, "", env.RepoRoot)
	neverUnattended := a.neverUnattendedForRepo(env, repo)
	facts := map[string]any{
		"source":                name,
		"provider":              src.Provider,
		"server":                src.Server,
		"poll_interval_seconds": env.Config.Alerts.PollIntervalSeconds,
		"lookback_hours":        env.Config.Alerts.LookbackHours,
		"drain_mode":            mode,
		"never_unattended":      neverUnattended,
		"state_lock":            alertsLockName,
	}
	if a.StateStore == nil {
		if home, err := a.localHome(); err == nil {
			facts["state_file"] = config.SupervisorAlertsStatePath(home)
		}
	}
	if src.TargetRepo != "" {
		facts["target_repo"] = src.TargetRepo
	}
	if len(src.ChannelRepos) > 0 {
		facts["channel_repos"] = maps.Clone(src.ChannelRepos)
	}
	if maxPrio != nil {
		facts["max_drain_priority"] = *maxPrio
	}
	if src.ParentEpic != "" {
		facts["parent_epic"] = src.ParentEpic
	}
	return WakeException{
		Kind:     AlertsWakeMCPPoll,
		Severity: WakeActionable,
		Repo:     repo,
		Target:   name,
		Summary:  "Alert source " + name + " uses the mcp transport; poll it per the alerts skill",
		Facts:    facts,
		DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeMCPPoll, name, ss.LastPolledAt}, "|"),
	}
}

// pollSource polls one http or command source and applies every message in
// it. It advances the watermark when all messages were applied without error.
func (a *AlertsFlow) pollSource(ctx context.Context, env Env, home, name string, src config.AlertSource, ss *alertsSourceState, now time.Time) ([]WakeException, error) {
	if sourceHasNoTargetRepo(src, env.RepoRoot) {
		ss.Failures = 0
		ss.UnroutableChannels = nil
		ss.UnroutableOverflow = 0
		return []WakeException{a.sourceUnavailableWake(
			env.RepoRoot, name, AlertsReasonNoTargetRepo,
			fmt.Sprintf("Alert source %s has no target_repo or channel_repos configured", name),
			map[string]any{"transport": src.Transport},
		)}, nil
	}
	poll := a.Poll
	if poll == nil {
		client := a.feedClient(home)
		poll = func(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
			return client.Poll(ctx, name, src, since)
		}
	}
	lookback := alertsLookback(env.Config.Alerts)
	since := ss.Cursor
	if since == "" {
		since = now.Add(-lookback).Format(time.RFC3339)
	}
	feed, err := poll(ctx, src, since)
	if err != nil {
		ss.Failures++
		var wakes []WakeException
		if ss.Failures >= alertsSourceDownAfter {
			wakes = append(wakes, a.sourceUnavailableWake(
				env.RepoRoot, name, AlertsReasonPollFailed,
				fmt.Sprintf("Alert source %s failed %d polls in a row", name, ss.Failures),
				map[string]any{"transport": src.Transport, "error": Scrub(err.Error(), alertsFieldBytes), "failures": ss.Failures},
			))
		}
		ss.reconcileUnroutableChannels(src, env.RepoRoot)
		if ss.hasUnroutable() {
			wakes = append(wakes, a.unroutableChannelsWake(env.RepoRoot, name, src, ss))
		}
		return wakes, err
	}
	ss.Failures = 0
	ss.LastPolledAt = now.Format(time.RFC3339)

	res, applyErr := a.applyMessages(ctx, env, name, src, ss, now, feed)
	if applyErr == nil && feed.Cursor != "" {
		ss.Cursor = feed.Cursor
	}
	// Only a successful poll observed the source, so only then is silence
	// evidence that a non-critical alert is over.
	ss.expireQuiet(env, name, now)
	ss.prune(now, lookback)
	return res.Wakes, applyErr
}

func (a *AlertsFlow) applyMessages(ctx context.Context, env Env, name string, src config.AlertSource, ss *alertsSourceState, now time.Time, feed AlertsFeed) (AlertsIngestResult, error) {
	run := &alertsRun{flow: a, env: env, name: name, src: src, ss: ss, now: now, feed: feed, beads: map[string][]AlertBead{}}
	var errs []error
	processed := 0
	for _, m := range feed.Messages {
		didProcess, err := run.apply(ctx, m)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if didProcess {
			processed++
		}
	}
	ss.reconcileUnroutableChannels(src, env.RepoRoot)
	if ss.hasUnroutable() {
		run.wakes = append(run.wakes, a.unroutableChannelsWake(env.RepoRoot, name, src, ss))
	}
	return AlertsIngestResult{
		Received:  len(feed.Messages),
		Processed: processed,
		Wakes:     run.wakes,
	}, errors.Join(errs...)
}

func (a *AlertsFlow) unroutableChannelsWake(repo, name string, src config.AlertSource, ss *alertsSourceState) WakeException {
	keys := make([]string, 0, len(ss.UnroutableChannels))
	for ch := range ss.UnroutableChannels {
		keys = append(keys, ch)
	}
	slices.Sort(keys)

	totalDropped := ss.UnroutableOverflow
	display := make([]string, 0, len(keys))
	details := make([]map[string]any, 0, len(keys))
	for _, ch := range keys {
		entry := ss.UnroutableChannels[ch]
		if entry == nil {
			continue
		}
		disp := ch
		if disp == "" {
			disp = "(unnamed)"
		}
		display = append(display, disp)
		totalDropped += entry.Dropped
		d := map[string]any{
			"channel": disp,
			"dropped": entry.Dropped,
		}
		if entry.LastAlertName != "" {
			d["last_alert_name"] = entry.LastAlertName
		}
		if entry.LastAlertID != "" {
			d["last_alert_id"] = entry.LastAlertID
		}
		details = append(details, d)
	}

	var summary string
	switch {
	case len(display) == 1 && ss.UnroutableOverflow == 0:
		summary = fmt.Sprintf("Alert source %s: %d alert(s) dropped in channel %s: no target repo", name, totalDropped, display[0])
	case len(display) > 1 && ss.UnroutableOverflow == 0:
		summary = fmt.Sprintf("Alert source %s: %d alert(s) dropped in channels %s: no target repo", name, totalDropped, strings.Join(display, ", "))
	case len(display) > 0 && ss.UnroutableOverflow > 0:
		summary = fmt.Sprintf("Alert source %s: %d alert(s) dropped in channels %s (+%d overflow alert(s) in unlisted channels): no target repo", name, totalDropped, strings.Join(display, ", "), ss.UnroutableOverflow)
	default:
		summary = fmt.Sprintf("Alert source %s: %d overflow alert(s) dropped in unlisted channels: no target repo", name, ss.UnroutableOverflow)
	}

	facts := map[string]any{
		"transport":     src.Transport,
		"channels":      display,
		"dropped_count": totalDropped,
	}
	if len(details) > 0 {
		facts["unroutable_channels"] = details
	}
	if ss.UnroutableOverflow > 0 {
		facts["overflow_dropped"] = ss.UnroutableOverflow
	}
	return a.sourceUnavailableWake(repo, name, AlertsReasonNoTargetRepo, summary, facts)
}

func (a *AlertsFlow) neverUnattendedForRepo(env Env, repo string) []string {
	if a.GuardrailsForRepo == nil || repo == "" {
		return []string(env.Guardrails.NeverUnattended)
	}
	return unionTokens(env.Guardrails.NeverUnattended, a.GuardrailsForRepo(repo).NeverUnattended)
}

// unionTokens returns the case-insensitively deduplicated union of a and b,
// preserving order and skipping empty entries.
func unionTokens(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, tok := range list {
			if tok == "" {
				continue
			}
			key := strings.ToLower(tok)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, tok)
		}
	}
	return out
}

// alertsRun is one source's poll being applied.
type alertsRun struct {
	flow  *AlertsFlow
	env   Env
	name  string
	src   config.AlertSource
	ss    *alertsSourceState
	now   time.Time
	feed  AlertsFeed
	beads map[string][]AlertBead // open beads by target repo, fetched once
	wakes []WakeException
}

// apply handles one message: filter, route, dedup against open beads, then
// comment or wake. A message handled once is never handled again. It reports
// whether the message was newly processed.
func (r *alertsRun) apply(ctx context.Context, m AlertsFeedMessage) (bool, error) {
	fp := alertFingerprint(r.name, m, r.channelName(m))
	key := alertKey(r.name, fp)
	id := m.ID
	if id == "" {
		id = strings.Join([]string{key, m.Timestamp, m.State}, "|")
	}
	if _, done := r.ss.Processed[id]; done {
		return false, nil
	}
	channel := r.channelName(m)
	if !channelWanted(r.src, channel) {
		r.ss.markProcessed(id, r.now)
		return true, nil
	}
	repo := targetRepo(r.src, channel, r.env.RepoRoot)
	if repo == "" {
		logf(r.env, "alerts: source %s: no target repo for channel %q; dropping alert and escalating", r.name, channel)
		r.ss.recordUnroutable(channel, m.Title, id, r.now)
		r.ss.markProcessed(id, r.now)
		return true, nil
	}

	var bead *AlertBead
	if r.flow.Beads != nil {
		open, ok := r.beads[repo]
		if !ok {
			var err error
			open, err = r.flow.Beads.OpenAlertBeads(ctx, repo, r.name)
			if err != nil {
				return false, fmt.Errorf("listing open alert beads in %s: %w", repo, err)
			}
			r.beads[repo] = open
		}
		bead = matchAlertBead(open, key, m, fp)
	}

	at := alertTime(m, r.now)
	as := r.ss.alert(key)
	as.Name = Scrub(m.Title, alertsFieldBytes)
	as.Channel = Scrub(channel, alertsFieldBytes)
	as.Repo = repo
	as.LastSeen = at.Format(time.RFC3339)
	if as.FirstSeen == "" {
		as.FirstSeen = as.LastSeen
	}

	if alertResolved(m) {
		if bead != nil {
			text := fmt.Sprintf("[alert-watch] Resolved: %s (channel %s, %s).%s",
				Scrub(m.Title, alertsFieldBytes), Scrub(channel, alertsFieldBytes), as.LastSeen, alertURL(m))
			if err := r.flow.Beads.CommentBead(ctx, repo, bead.ID, text); err != nil {
				return false, fmt.Errorf("commenting resolution on %s: %w", bead.ID, err)
			}
			switch {
			case isNeedsHumanAlertBead(bead.Labels):
				r.wakes = append(r.wakes, r.resolvedRecheckWake(m, channel, repo, fp, key, bead, as))
			case isAutoFiledAlertBead(bead, key):
				if closer, ok := r.flow.Beads.(AlertBeadCloser); ok {
					reason := fmt.Sprintf("[alert-watch] alert resolved: %s (%s)", Scrub(m.Title, alertsFieldBytes), as.LastSeen)
					if err := closer.CloseBead(ctx, repo, bead.ID, reason); err != nil {
						return false, fmt.Errorf("closing resolved alert bead %s: %w", bead.ID, err)
					}
					r.dropOpenBead(repo, bead.ID)
				}
			}
		}
		delete(r.ss.Alerts, key)
		r.env.ClearCause(alertCause(r.name, key))
		r.ss.markProcessed(id, r.now)
		return true, nil
	}
	// A firing alert whose severity rank rose under the same key is worse:
	// it wakes again (so an answered escalation of it reopens with what
	// changed) whatever the branch below would otherwise do.
	prevSeverity := as.AlertSeverity
	worsened := false
	if sev := normWord(m.Severity); sev != "" {
		worsened = prevSeverity != "" && alertRank(sev) > alertRank(prevSeverity)
		as.AlertSeverity = sev
	}

	as.Pending++
	switch {
	case bead != nil:
		// A known alert; if its bead later closes, a recurrence is new.
		as.Woken = false
		if last, ok := parseTime(as.LastCommentAt); !ok || r.now.Sub(last) >= alertsCommentEvery {
			text := fmt.Sprintf("[alert-watch] Still firing: %s (channel %s, %s). %d occurrence(s) since the last note.%s",
				Scrub(m.Title, alertsFieldBytes), Scrub(channel, alertsFieldBytes), as.LastSeen, as.Pending, alertURL(m))
			if err := r.flow.Beads.CommentBead(ctx, repo, bead.ID, text); err != nil {
				as.Pending--
				return false, fmt.Errorf("commenting occurrence on %s: %w", bead.ID, err)
			}
			as.LastCommentAt = r.now.Format(time.RFC3339)
			as.Pending = 0
		}
		as.TotalOccurrences++
		as.OccurrencesSinceWake++
		if threshold := r.env.Config.Alerts.NoiseRewakeOccurrences; threshold > 0 && as.OccurrencesSinceWake >= threshold {
			cooldownMins := r.env.Config.Alerts.NoiseRewakeCooldownMinutes
			if cooldownMins <= 0 {
				cooldownMins = config.DefaultSupervisorAlerts().NoiseRewakeCooldownMinutes
			}
			cooldown := time.Duration(cooldownMins) * time.Minute
			if lastWake, ok := parseTime(as.LastWakeAt); !ok || r.now.Sub(lastWake) >= cooldown {
				r.wakes = append(r.wakes, r.recurringNoiseWake(m, channel, repo, fp, key, bead, as))
				as.OccurrencesSinceWake = 0
				as.LastWakeAt = r.now.Format(time.RFC3339)
				worsened = false // this wake already carries the worse severity
			}
		}
		if worsened {
			w := r.recurringNoiseWake(m, channel, repo, fp, key, bead, as)
			markWorsened(&w, prevSeverity, as.AlertSeverity)
			r.wakes = append(r.wakes, w)
			as.OccurrencesSinceWake = 0
			as.LastWakeAt = r.now.Format(time.RFC3339)
		}
	case !as.Woken:
		as.Woken = true
		as.TotalOccurrences++
		as.OccurrencesSinceWake = 0
		as.LastWakeAt = r.now.Format(time.RFC3339)
		r.wakes = append(r.wakes, r.newAlertWake(m, channel, repo, fp, key, as.FirstSeen))
	case worsened:
		as.TotalOccurrences++
		as.LastWakeAt = r.now.Format(time.RFC3339)
		w := r.newAlertWake(m, channel, repo, fp, key, as.FirstSeen)
		markWorsened(&w, prevSeverity, as.AlertSeverity)
		r.wakes = append(r.wakes, w)
	default:
		as.TotalOccurrences++
	}
	r.ss.markProcessed(id, r.now)
	return true, nil
}

// markWorsened turns w into the wake of an alert whose severity rose from
// prev to next under the same key: it says so, records the previous severity
// and gets a dedup key of its own, so the registry does not suppress it as a
// repeat of the episode's first wake.
func markWorsened(w *WakeException, prev, next string) {
	w.Summary = fmt.Sprintf("Alert severity rose %s->%s: %s", prev, next, w.Summary)
	w.Facts["previous_alert_severity"] = prev
	w.DedupKey += "|worse:" + next
}

// newAlertWake builds the one-shot wake for a brand-new firing alert. The
// drain policy is decided here, in Go: never_unattended forces bead-only, and
// the LLM is told the effective mode rather than asked to work it out.
func (r *alertsRun) newAlertWake(m AlertsFeedMessage, channel, repo, fp, key, firstSeen string) WakeException {
	mode, maxPrio := effectiveDrain(r.env.Config.Alerts, r.src)
	admit := mode
	neverUnattended := r.flow.neverUnattendedForRepo(r.env, repo)
	facts := map[string]any{
		"source":           r.name,
		"provider":         r.src.Provider,
		"channel":          channel,
		"channel_id":       m.ChannelID,
		"message_id":       m.ID,
		"timestamp":        m.Timestamp,
		"fingerprint":      fp,
		"bead_label":       alertBeadLabelPrefix + key,
		"alert_severity":   m.Severity,
		"alert_state":      m.State,
		"title":            m.Title,
		"body":             m.Body,
		"url":              m.URL,
		"drain_mode":       mode,
		"never_unattended": neverUnattended,
	}
	if maxPrio != nil {
		facts["max_drain_priority"] = *maxPrio
	}
	if r.src.ParentEpic != "" {
		facts["parent_epic"] = r.src.ParentEpic
	}
	if tok := neverUnattendedHit(neverUnattended, channel, m.Title, m.Body); tok != "" {
		admit = config.AlertDrainBeadOnly
		facts["never_unattended_hit"] = tok
	}
	facts["admit"] = admit
	r.addSeverityFacts(facts, m, key)
	return WakeException{
		Kind:     AlertsWakeNewAlert,
		Severity: WakeActionable,
		Repo:     repo,
		Target:   key,
		Summary:  fmt.Sprintf("New alert on %s/%s: %s", r.name, channel, m.Title),
		Facts:    facts,
		// FirstSeen discriminates episodes: a flapping alert resolves and
		// re-fires under the same key, and its second wake must not be
		// suppressed as a repeat of the first.
		DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeNewAlert, r.name, key, firstSeen}, "|"),
	}
}

// recurringNoiseWake builds the escalation wake when an alert with an open
// bead keeps firing past NoiseRewakeOccurrences and its cooldown.
func (r *alertsRun) recurringNoiseWake(m AlertsFeedMessage, channel, repo, fp, key string, bead *AlertBead, as *alertState) WakeException {
	nowStr := r.now.Format(time.RFC3339)
	facts := map[string]any{
		"source":                 r.name,
		"provider":               r.src.Provider,
		"channel":                channel,
		"channel_id":             m.ChannelID,
		"message_id":             m.ID,
		"timestamp":              m.Timestamp,
		"fingerprint":            fp,
		"bead":                   bead.ID,
		"bead_label":             alertBeadLabelPrefix + key,
		"alert_severity":         m.Severity,
		"alert_state":            m.State,
		"title":                  m.Title,
		"body":                   m.Body,
		"url":                    m.URL,
		"occurrences_since_wake": as.OccurrencesSinceWake,
		"total_occurrences":      as.TotalOccurrences,
		"first_seen":             as.FirstSeen,
		"last_seen":              as.LastSeen,
	}
	if as.LastWakeAt != "" {
		facts["last_wake_at"] = as.LastWakeAt
	}
	if r.src.ParentEpic != "" {
		facts["parent_epic"] = r.src.ParentEpic
	}
	r.addSeverityFacts(facts, m, key)
	return WakeException{
		Kind:     AlertsWakeRecurringNoise,
		Severity: WakeEscalate,
		Repo:     repo,
		Target:   bead.ID,
		Summary:  fmt.Sprintf("Alert %s on %s/%s fired %d times on open bead %s", m.Title, r.name, channel, as.OccurrencesSinceWake, bead.ID),
		Facts:    facts,
		DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeRecurringNoise, r.name, bead.ID, key, nowStr}, "|"),
	}
}

// resolvedRecheckWake builds the actionable wake asking the supervisor to
// recheck a needs-human bead whose tracked alert just resolved, so recovered
// hardware or manual faults do not linger open without ever auto-closing a
// needs-human bead. Setting FactAlertState to "resolved" keeps Classify at
// sev3 so the wake never opens a new escalation.
func (r *alertsRun) resolvedRecheckWake(m AlertsFeedMessage, channel, repo, fp, key string, bead *AlertBead, as *alertState) WakeException {
	facts := map[string]any{
		FactSource:        r.name,
		"provider":        r.src.Provider,
		"channel":         channel,
		"channel_id":      m.ChannelID,
		"message_id":      m.ID,
		"timestamp":       m.Timestamp,
		"fingerprint":     fp,
		FactBead:          bead.ID,
		"bead_label":      alertBeadLabelPrefix + key,
		FactAlertSeverity: m.Severity,
		FactAlertState:    "resolved",
		FactCause:         alertCause(r.name, key),
		FactAlertKey:      key,
		"title":           m.Title,
		"body":            m.Body,
		"url":             m.URL,
		"resolved_at":     as.LastSeen,
	}
	return WakeException{
		Kind:     AlertsWakeResolvedRecheck,
		Severity: WakeActionable,
		Repo:     repo,
		Target:   bead.ID,
		Summary:  fmt.Sprintf("Alert %s on %s/%s resolved on needs-human bead %s; recheck and close if recovered", m.Title, r.name, channel, bead.ID),
		Facts:    facts,
		DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeResolvedRecheck, r.name, bead.ID, key, as.LastSeen}, "|"),
	}
}

// dropOpenBead removes id from the per-run open-bead cache after auto-closing
// it so a later firing alert in the same batch does not match the closed bead.
func (r *alertsRun) dropOpenBead(repo, id string) {
	open := r.beads[repo]
	for i := range open {
		if open[i].ID == id {
			r.beads[repo] = slices.Delete(open, i, i+1)
			return
		}
	}
}

func isNeedsHumanAlertBead(labels []string) bool {
	return NeverUnattendedLabelToken(labels, []string{"needs-human"}) != ""
}

func isAutoFiledAlertBead(b *AlertBead, key string) bool {
	if b == nil || key == "" {
		return false
	}
	return slices.Contains(b.Labels, alertBeadLabelPrefix+key)
}

// addSeverityFacts stamps the facts Classify, Subject and Cause read: the
// alert's cause and key, and what a storage or backup fault puts at risk. It
// is fact-driven: a failing disk or pool, scrub errors, or a stale or failed
// backup names redundancy and data whatever severity word the alert carries
// (missing and unknown words included), so it is a sev1; any other paging
// alert is left to Classify's default (production).
func (r *alertsRun) addSeverityFacts(facts map[string]any, m AlertsFeedMessage, key string) {
	addAlertSeverityFacts(facts, r.name, m, key)
}

func addAlertSeverityFacts(facts map[string]any, source string, m AlertsFeedMessage, key string) {
	facts[FactCause] = alertCause(source, key)
	facts[FactAlertKey] = key
	// The alert's own words judge it, never its channel's name: any "error"
	// alert in a channel such as alerts-backup is no storage fault.
	if storageFault(alertPages(m.Severity), m.Title, m.Body) {
		facts[FactAtRisk] = []string{AtRiskRedundancy, AtRiskData}
		facts[FactImpact] = "Storage or backup fault (pool, disk, scrub or backup): redundancy or data may be at risk: " + Scrub(m.Title, alertsFieldBytes)
	}
}

// AlertSev1Wake is the wake a firing push alert m of source raises when its
// facts (AlertsFlow's: severity word, state, storage or backup fault) classify
// sev1, for a host that hands the alert to another flow (the defects flow)
// instead of AlertsFlow: a critical alert must still reach the operator. Its
// cause and subject are the ones AlertsFlow gives the alert, and repo is the
// alert's repository. ok is false for a resolved or non-sev1 alert.
func AlertSev1Wake(source string, m AlertsFeedMessage, repo string) (w WakeException, ok bool) {
	if alertResolved(m) {
		return WakeException{}, false
	}
	channel := cmp.Or(m.ChannelName, m.ChannelID)
	key := alertKey(source, alertFingerprint(source, m, channel))
	facts := map[string]any{
		"source": source, "channel": channel, "message_id": m.ID, "timestamp": m.Timestamp,
		"title": m.Title, "body": m.Body, "url": m.URL,
		FactAlertSeverity: m.Severity, FactAlertState: m.State,
	}
	addAlertSeverityFacts(facts, source, m, key)
	if sev, _, _ := Classify(AlertsFlowName, AlertsWakeNewAlert, WakeEscalate, facts); sev != Sev1 {
		return WakeException{}, false
	}
	return WakeException{
		Kind: AlertsWakeNewAlert, Severity: WakeEscalate, Repo: repo, Target: key,
		Summary:  fmt.Sprintf("Sev1 alert on %s/%s: %s", source, channel, m.Title),
		Facts:    facts,
		DedupKey: strings.Join([]string{AlertsFlowName, "sev1-alert", source, key}, "|"),
	}, true
}

// AlertResolvedCause is the cause a resolved push alert m of source clears
// (the one AlertSev1Wake and AlertsFlow give it); ok is false when m is not
// resolved.
func AlertResolvedCause(source string, m AlertsFeedMessage) (cause string, ok bool) {
	if !alertResolved(m) {
		return "", false
	}
	channel := cmp.Or(m.ChannelName, m.ChannelID)
	return alertCause(source, alertKey(source, alertFingerprint(source, m, channel))), true
}

// AlertIncidentFingerprint is the hub_incidents fingerprint of push alert m
// of source: "alert:<source>|<key>", with the key AlertsFlow gives the alert,
// so every repeat and the resolve of one alert fold onto one incident.
func AlertIncidentFingerprint(source string, m AlertsFeedMessage) string {
	channel := cmp.Or(m.ChannelName, m.ChannelID)
	return alertCause(source, alertKey(source, alertFingerprint(source, m, channel)))
}

// AlertResolved reports whether push alert m reports a resolution.
func AlertResolved(m AlertsFeedMessage) bool { return alertResolved(m) }

// AlertIncidentSeverity maps an alert's severity word onto the incident
// ledger's ladder: a paging word (or a storage or backup fault) is sev1, an
// error-class word sev2, a warning sev3, anything else info.
func AlertIncidentSeverity(m AlertsFeedMessage) string {
	if storageFault(alertPages(m.Severity), m.Title, m.Body) {
		return "sev1"
	}
	switch alertRank(m.Severity) {
	case 4:
		return "sev1"
	case 3:
		return "sev2"
	case 2:
		return "sev3"
	}
	return "info"
}

// alertCause is the Cause an alert's wakes carry and the flow clears.
func alertCause(source, key string) string { return "alert:" + source + "|" + key }

// alertPages reports whether an alert severity word means "page someone"; the
// same words Classify turns into sev1.
func alertPages(severity string) bool {
	return slices.Contains(sev1AlertSeverities, normWord(severity))
}

// storageFaultRE and storageCapacityRE tell a pool or disk integrity fault
// from a capacity warning, which risks neither redundancy nor data. Any alert
// whatever its severity word is a fault when it names storage or backups
// (storageThingRE) and something wrong with them (storageWrongRE): a failing
// disk, an unhealthy pool, scrub errors, a stale, too old, missed or failed
// backup or verification, or one that did not run. A named fault
// wins over capacity words ("datastore 81% full"). Else a paging alert is a
// fault on any storageFaultRE word unless it speaks of capacity. Alert names
// such as ProxmoxSMARTSelfTestFailed or pbs_backup_stale are split into words
// first.
var (
	storageFaultRE    = regexp.MustCompile(`(?i)\b(pools?|zpool|vdevs?|disks?|drives?|scsi\d*|sata|nvme|smart|raid\w*|degraded|resilver\w*|faulted|unavail\w*|checksum)\b`)
	storageThingRE    = regexp.MustCompile(`(?i)\b(pools?|zpool|vdevs?|disks?|drives?|scsi\d*|sata|nvme|smart|raid\w*|sectors?|scrub\w*|resilver\w*|backups?|pbs)\b`)
	storageWrongRE    = regexp.MustCompile(`(?i)\b(errors?|fail\w*|degraded|faulted|unavail\w*|offline|removed|checksum|corrupt\w*|reallocated|uncorrectable|stale|missing|overdue|unhealthy|too\s+old|(?:did\s+)?not\s+run|didn'?t\s+run|missed)\b`)
	storageCapacityRE = regexp.MustCompile(`(?i)\b(space|usage|capacity|inodes?|quota)\b|\d\s*%`)
	camelBoundaryRE   = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	acronymBoundaryRE = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
)

func storageFault(pages bool, texts ...string) bool {
	text := strings.ReplaceAll(strings.Join(texts, "\n"), "_", " ")
	text = acronymBoundaryRE.ReplaceAllString(camelBoundaryRE.ReplaceAllString(text, "$1 $2"), "$1 $2")
	if storageThingRE.MatchString(text) && storageWrongRE.MatchString(text) {
		return true
	}
	return pages && !storageCapacityRE.MatchString(text) && storageFaultRE.MatchString(text)
}

func (r *alertsRun) channelName(m AlertsFeedMessage) string {
	if m.ChannelName != "" {
		return m.ChannelName
	}
	for _, c := range r.feed.Channels {
		if c.ID == m.ChannelID && c.Name != "" {
			return c.Name
		}
	}
	return m.ChannelID
}

// effectiveDrain is the drain mode and priority ceiling of a source: its own
// setting when set, else the top-level one.
func effectiveDrain(top config.SupervisorAlerts, src config.AlertSource) (string, *int) {
	mode := src.DrainMode
	if mode == "" {
		mode = top.DrainMode
	}
	if mode == "" {
		mode = config.AlertDrainAuto
	}
	prio := src.MaxDrainPriority
	if prio == nil {
		prio = top.MaxDrainPriority
	}
	return mode, prio
}

// neverUnattendedHit returns the first never_unattended token that appears as
// a word in the alert text, or "".
func neverUnattendedHit(tokens []string, texts ...string) string {
	words := map[string]bool{}
	for _, t := range texts {
		for _, w := range strings.FieldsFunc(strings.ToLower(t), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_'
		}) {
			words[w] = true
		}
	}
	for _, tok := range tokens {
		if tok != "" && words[strings.ToLower(tok)] {
			return tok
		}
	}
	return ""
}

// channelWanted applies channel_patterns (empty matches all) and
// exclude_channels, both path.Match globs.
func channelWanted(src config.AlertSource, channel string) bool {
	if globAny(src.ExcludeChannels, channel) {
		return false
	}
	return len(src.ChannelPatterns) == 0 || globAny(src.ChannelPatterns, channel)
}

func globAny(globs []string, name string) bool {
	for _, g := range globs {
		if ok, err := path.Match(g, name); err == nil && ok {
			return true
		}
	}
	return false
}

// targetRepo maps a channel to its repository: the first channel_repos glob
// in sorted order that matches, else target_repo, else the supervisor's own
// repo.
func targetRepo(src config.AlertSource, channel, fallback string) string {
	globs := make([]string, 0, len(src.ChannelRepos))
	for g := range src.ChannelRepos {
		globs = append(globs, g)
	}
	slices.Sort(globs)
	for _, g := range globs {
		if ok, err := path.Match(g, channel); err == nil && ok {
			return src.ChannelRepos[g]
		}
	}
	if src.TargetRepo != "" {
		return src.TargetRepo
	}
	return fallback
}

// AlertRoute maps a push alert to its target repository ref the way AlertsFlow
// does: the channel (name, else id) must pass the source's channel filters,
// and ok is false for a filtered channel or one with no repository.
func AlertRoute(src config.AlertSource, m AlertsFeedMessage) (repo string, ok bool) {
	channel := cmp.Or(m.ChannelName, m.ChannelID)
	if !channelWanted(src, channel) {
		return "", false
	}
	repo = targetRepo(src, channel, "")
	return repo, repo != ""
}

// AlertBeadMatch finds, among open, the bead AlertsFlow would have matched to
// message m of source: one labelled alert-fp:<key>, one naming the feed's own
// fingerprint or the key, or one carrying the alert's title. The defects flow
// adopts such a bead rather than filing a duplicate.
func AlertBeadMatch(open []AlertBead, source string, m AlertsFeedMessage) *AlertBead {
	fp := alertFingerprint(source, m, cmp.Or(m.ChannelName, m.ChannelID))
	return matchAlertBead(open, alertKey(source, fp), m, fp)
}

var (
	alertStatePrefixRE    = regexp.MustCompile(`(?i)^\s*\[(?:resolved|firing(?::\d+)?)\]\s*`)
	alertResolvedPrefixRE = regexp.MustCompile(`(?i)^\s*\[resolved\]\s*`)
)

func stripAlertStatePrefix(s string) string {
	return alertStatePrefixRE.ReplaceAllString(s, "")
}

// alertFingerprint is the stable dedup key of a message: its Fingerprint, else
// the normalized source, channel and title (with any leading [FIRING]/[RESOLVED]
// prefix stripped so firing and resolved messages share one key).
func alertFingerprint(source string, m AlertsFeedMessage, channel string) string {
	if m.Fingerprint != "" {
		return m.Fingerprint
	}
	return strings.Join([]string{source, normalizeAlertText(channel), normalizeAlertText(stripAlertStatePrefix(m.Title))}, "|")
}

// alertKey is the short hash a bead's alert-fp:<key> label carries.
func alertKey(source, fingerprint string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + fingerprint))
	return hex.EncodeToString(sum[:])[:12]
}

func normalizeAlertText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func hasAlertFPLabel(labels []string) bool {
	for _, l := range labels {
		if strings.HasPrefix(l, alertBeadLabelPrefix) {
			return true
		}
	}
	return false
}

// matchAlertBead finds the open bead that covers the alert in strict priority
// order: first an exact alert-fp:<key> label, then an explicit key or feed
// fingerprint mention in title/description, then a title match on beads not
// already stamped with a different alert-fp: label. When a leading
// [FIRING]/[RESOLVED] prefix was stripped, the stripped title matches only an
// exact normalized bead title so short alert names never substring-match
// unrelated bead text.
func matchAlertBead(open []AlertBead, key string, m AlertsFeedMessage, fp string) *AlertBead {
	wantLabel := alertBeadLabelPrefix + key
	for i := range open {
		if slices.Contains(open[i].Labels, wantLabel) {
			return &open[i]
		}
	}
	normFP := ""
	if m.Fingerprint != "" {
		normFP = normalizeAlertText(fp)
	}
	for i := range open {
		b := &open[i]
		text := normalizeAlertText(b.Title + "\n" + b.Description)
		if strings.Contains(text, key) || (normFP != "" && strings.Contains(text, normFP)) {
			return b
		}
	}
	rawTitle := normalizeAlertText(m.Title)
	if rawTitle != "" {
		for i := range open {
			b := &open[i]
			if hasAlertFPLabel(b.Labels) {
				continue
			}
			text := normalizeAlertText(b.Title + "\n" + b.Description)
			if strings.Contains(text, rawTitle) {
				return b
			}
		}
	}
	strippedTitle := normalizeAlertText(stripAlertStatePrefix(m.Title))
	if strippedTitle != "" && strippedTitle != rawTitle {
		for i := range open {
			b := &open[i]
			if hasAlertFPLabel(b.Labels) {
				continue
			}
			if normalizeAlertText(stripAlertStatePrefix(b.Title)) == strippedTitle {
				return b
			}
		}
	}
	return nil
}

func alertResolved(m AlertsFeedMessage) bool {
	if strings.EqualFold(strings.TrimSpace(m.State), "resolved") {
		return true
	}
	// Chat/webhook relays sometimes omit state and prefix the title with [RESOLVED].
	if strings.TrimSpace(m.State) == "" && alertResolvedPrefixRE.MatchString(m.Title) {
		return true
	}
	return false
}

func alertURL(m AlertsFeedMessage) string {
	if m.URL == "" {
		return ""
	}
	return " " + Scrub(m.URL, alertsFieldBytes)
}

func alertTime(m AlertsFeedMessage, fallback time.Time) time.Time {
	if t, ok := parseTime(m.Timestamp); ok {
		return t
	}
	return fallback
}

func parseTime(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// alertsState is alerts-state.json: private to the supervisor, 0600. It holds
// watermarks and dedup bookkeeping, never a credential.
//
// The file is shared with the alerts skill, which keeps its mcp watermarks
// under sources.<source>.channels. Keys Go does not own are kept in Extra and
// written back verbatim, so a Go rewrite never drops them.
type alertsState struct {
	SchemaVersion int                           `json:"schema_version"`
	UpdatedAt     string                        `json:"updated_at"`
	Sources       map[string]*alertsSourceState `json:"sources"`
	Extra         map[string]json.RawMessage    `json:"-"`
}

type alertsSourceState struct {
	// Cursor is the feed's opaque watermark, the next poll's since.
	Cursor       string `json:"cursor,omitempty"`
	LastPolledAt string `json:"last_polled_at,omitempty"`
	// Failures counts consecutive failed polls.
	Failures int `json:"failures,omitempty"`
	// MCPWakePending is true after alerts-mcp-poll is emitted until the
	// supervisor advances the source's watermark.
	MCPWakePending bool `json:"mcp_wake_pending,omitempty"`
	// MCPUnackedPolls counts consecutive alerts-mcp-poll intervals elapsed
	// without the supervisor advancing the source's watermark.
	MCPUnackedPolls int `json:"mcp_unacked_polls,omitempty"`
	// LastAckWatermark is the last observed digest of supervisor-owned MCP
	// watermark state (channels / last_acked_at / cursor).
	LastAckWatermark string `json:"last_ack_watermark,omitempty"`
	// UnroutableChannels records wanted channels whose alerts were dropped
	// because no channel_repos entry, target_repo, or repo fallback matched,
	// keyed by scrubbed channel name (capped at alertsMaxUnroutableChannels).
	UnroutableChannels map[string]*unroutableChannelState `json:"unroutable_channels,omitempty"`
	// UnroutableOverflow counts alerts dropped on additional unroutable
	// channels beyond alertsMaxUnroutableChannels so the escalation stays open
	// and reports the overflow until a catch-all route or exclude covers them.
	UnroutableOverflow int `json:"unroutable_overflow,omitempty"`
	// Processed maps a handled message id to when, so a poll whose watermark
	// did not advance never repeats a comment or a wake.
	Processed map[string]string `json:"processed,omitempty"`
	// Alerts is keyed by alertKey.
	Alerts map[string]*alertState `json:"alerts,omitempty"`
	// Extra holds keys owned by the skill (channels) or a newer writer.
	Extra map[string]json.RawMessage `json:"-"`
}

type (
	alertsStateFields       alertsState
	alertsSourceStateFields alertsSourceState
)

func (s alertsState) MarshalJSON() ([]byte, error) {
	return marshalWithExtra(alertsStateFields(s), s.Extra)
}

func (s *alertsState) UnmarshalJSON(data []byte) error {
	extra, err := unmarshalWithExtra(data, (*alertsStateFields)(s), "schema_version", "updated_at", "sources")
	s.Extra = extra
	return err
}

func (ss alertsSourceState) MarshalJSON() ([]byte, error) {
	return marshalWithExtra(alertsSourceStateFields(ss), ss.Extra)
}

func (ss *alertsSourceState) UnmarshalJSON(data []byte) error {
	extra, err := unmarshalWithExtra(data, (*alertsSourceStateFields)(ss),
		"cursor", "last_polled_at", "failures", "mcp_wake_pending", "mcp_unacked_polls", "last_ack_watermark", "unroutable_channels", "unroutable_overflow", "processed", "alerts")
	ss.Extra = extra
	return err
}

// marshalWithExtra encodes v (a type without custom marshalling) and merges
// the preserved keys in; keys Go owns always win.
func marshalWithExtra(v any, extra map[string]json.RawMessage) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(extra) == 0 {
		return raw, err
	}
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	for k, val := range extra {
		if _, owned := m[k]; !owned {
			m[k] = val
		}
	}
	return json.Marshal(m)
}

// unmarshalWithExtra decodes data into v (a type without custom
// unmarshalling) and returns every key outside known.
func unmarshalWithExtra(data []byte, v any, known ...string) (map[string]json.RawMessage, error) {
	if err := json.Unmarshal(data, v); err != nil {
		return nil, err
	}
	all := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for _, k := range known {
		delete(all, k)
	}
	if len(all) == 0 {
		return nil, nil
	}
	return all, nil
}

type unroutableChannelState struct {
	Dropped       int    `json:"dropped"`
	LastAlertName string `json:"last_alert_name,omitempty"`
	LastAlertID   string `json:"last_alert_id,omitempty"`
	LastSeen      string `json:"last_seen,omitempty"`
}

type alertState struct {
	Name          string `json:"name"`
	Channel       string `json:"channel"`
	Repo          string `json:"repo"`
	FirstSeen     string `json:"first_seen"`
	LastSeen      string `json:"last_seen"`
	LastCommentAt string `json:"last_comment_at,omitempty"`
	// Pending counts occurrences not yet reported in a comment.
	Pending int `json:"pending,omitempty"`
	// Woken is true once the LLM was told of the alert and no bead has since
	// been seen for it.
	Woken bool `json:"woken,omitempty"`
	// OccurrencesSinceWake counts firing deliveries on an open bead since the
	// last wake (new-alert or alert-recurring-noise).
	OccurrencesSinceWake int `json:"occurrences_since_wake,omitempty"`
	// LastWakeAt is the RFC3339 UTC timestamp of the last wake for this alert.
	LastWakeAt string `json:"last_wake_at,omitempty"`
	// TotalOccurrences counts firing deliveries in this episode.
	TotalOccurrences int `json:"total_occurrences,omitempty"`
	// AlertSeverity is the provider's severity word of the latest firing
	// message, lower-cased. A quiet alert that pages never clears on its own.
	AlertSeverity string `json:"alert_severity,omitempty"`
}

func (s *alertsState) source(name string) *alertsSourceState {
	if s.Sources == nil {
		s.Sources = map[string]*alertsSourceState{}
	}
	ss := s.Sources[name]
	if ss == nil {
		ss = &alertsSourceState{}
		s.Sources[name] = ss
	}
	return ss
}

func (ss *alertsSourceState) alert(key string) *alertState {
	if ss.Alerts == nil {
		ss.Alerts = map[string]*alertState{}
	}
	a := ss.Alerts[key]
	if a == nil {
		a = &alertState{}
		ss.Alerts[key] = a
	}
	return a
}

func (ss *alertsSourceState) markProcessed(id string, now time.Time) {
	if ss.Processed == nil {
		ss.Processed = map[string]string{}
	}
	ss.Processed[id] = now.Format(time.RFC3339)
}

func (ss *alertsSourceState) recordUnroutable(channel, alertName, alertID string, now time.Time) {
	ch := Scrub(channel, alertsFieldBytes)
	name := Scrub(alertName, alertsFieldBytes)
	id := Scrub(alertID, alertsFieldBytes)
	ts := now.Format(time.RFC3339)
	if ss.UnroutableChannels == nil {
		ss.UnroutableChannels = map[string]*unroutableChannelState{}
	}
	if entry, ok := ss.UnroutableChannels[ch]; ok {
		entry.Dropped++
		if name != "" {
			entry.LastAlertName = name
		}
		if id != "" {
			entry.LastAlertID = id
		}
		entry.LastSeen = ts
		return
	}
	if len(ss.UnroutableChannels) >= alertsMaxUnroutableChannels {
		ss.UnroutableOverflow++
		return
	}
	ss.UnroutableChannels[ch] = &unroutableChannelState{
		Dropped:       1,
		LastAlertName: name,
		LastAlertID:   id,
		LastSeen:      ts,
	}
}

func (ss *alertsSourceState) hasUnroutable() bool {
	return len(ss.UnroutableChannels) > 0 || ss.UnroutableOverflow > 0
}

// reconcileUnroutableChannels removes tracked channels that are now excluded or
// routed under src and repoRoot, and clears overflow once config routes or
// excludes every wanted channel.
func (ss *alertsSourceState) reconcileUnroutableChannels(src config.AlertSource, repoRoot string) {
	for ch := range ss.UnroutableChannels {
		if !channelWanted(src, ch) || targetRepo(src, ch, repoRoot) != "" {
			delete(ss.UnroutableChannels, ch)
		}
	}
	if len(ss.UnroutableChannels) == 0 {
		ss.UnroutableChannels = nil
	}
	if ss.UnroutableOverflow > 0 && allWantedChannelsCovered(src, repoRoot) {
		ss.UnroutableOverflow = 0
	}
}

// allWantedChannelsCovered reports whether every channel accepted by
// channelWanted(src, ch) is guaranteed to have a target repo or be excluded.
func allWantedChannelsCovered(src config.AlertSource, repoRoot string) bool {
	if strings.TrimSpace(src.TargetRepo) != "" || strings.TrimSpace(repoRoot) != "" ||
		strings.TrimSpace(src.ChannelRepos["*"]) != "" || slices.Contains(src.ExcludeChannels, "*") {
		return true
	}
	if len(src.ChannelPatterns) == 0 {
		return false
	}
	for _, p := range src.ChannelPatterns {
		if globAny(src.ExcludeChannels, p) {
			continue
		}
		if strings.TrimSpace(src.ChannelRepos[p]) == "" {
			return false
		}
	}
	return true
}

// expireQuiet reports the cause gone, and forgets the alert, for every
// non-critical alert with no firing message for the quiet window
// (supervisor.alerts.quiet_clear_minutes; an unset value keeps the default). An
// alert whose severity pages never clears this way: it closes only on an
// explicit resolve or when its bead closes. Nor does an alert with no stored
// severity (state written before alert_severity existed, or a provider that
// sends none): it may be critical, so only resolve, bead close or the lookback
// prune forgets it. source is the alert source's name.
func (ss *alertsSourceState) expireQuiet(env Env, source string, now time.Time) {
	if len(ss.Alerts) == 0 {
		return
	}
	mins := env.Config.Alerts.QuietClearMinutes
	if mins <= 0 {
		mins = config.DefaultQuietClearMinutes
	}
	window := time.Duration(mins) * time.Minute
	for _, key := range slices.Sorted(maps.Keys(ss.Alerts)) {
		a := ss.Alerts[key]
		last, ok := parseTime(a.LastSeen)
		if !ok || a.AlertSeverity == "" || alertPages(a.AlertSeverity) {
			continue
		}
		// A late-delivered message carries an old timestamp; a wake just sent
		// for it counts as activity, so a fresh episode is never cleared in the
		// run that raised it.
		if woke, ok := parseTime(a.LastWakeAt); ok && woke.After(last) {
			last = woke
		}
		if now.Sub(last) < window {
			continue
		}
		// Silence is not a fix: a quiet clear closes no sev1 (QuietCleared).
		env.ClearCause(QuietCleared(alertCause(source, key)))
		delete(ss.Alerts, key)
	}
}

// prune drops handled-message ids and silent alerts older than lookback.
func (ss *alertsSourceState) prune(now time.Time, lookback time.Duration) {
	for id, at := range ss.Processed {
		if t, ok := parseTime(at); !ok || now.Sub(t) > lookback {
			delete(ss.Processed, id)
		}
	}
	for key, a := range ss.Alerts {
		if t, ok := parseTime(a.LastSeen); !ok || now.Sub(t) > lookback {
			delete(ss.Alerts, key)
		}
	}
}

// alertsLock is the exclusive flock on alerts-state.lock plus the private
// directory handle atomic writes go through.
type alertsLock struct {
	dir  *os.File
	lock *os.File
}

func (l *alertsLock) release() {
	_ = unix.Flock(int(l.lock.Fd()), unix.LOCK_UN)
	_ = l.lock.Close()
	_ = l.dir.Close()
}

func lockAlertsState(dirPath string) (*alertsLock, error) {
	dir, err := fspath.OpenPrivateDir(dirPath, true)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: alerts state directory: %w", err)
	}
	lock, err := fspath.CreatePrivateRegular(filepath.Join(dirPath, alertsLockName))
	if err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("supervisorflows: alerts state lock: %w", err)
	}
	deadline := time.Now().Add(alertsLockWait)
	for {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &alertsLock{dir: dir, lock: lock}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) || time.Now().After(deadline) {
			_ = lock.Close()
			_ = dir.Close()
			return nil, errors.New("supervisorflows: locking alerts state failed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// save atomically replaces the state file, 0600.
func (l *alertsLock) save(p string, st *alertsState) error {
	st.SchemaVersion = alertsStateV
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	o := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(l.dir.Fd()), filepath.Base(p), append(raw, '\n'), o); err != nil {
		return errors.New("supervisorflows: writing alerts state failed")
	}
	return nil
}

// loadAlertsState reads the state file. An absent file starts clean; a
// corrupt one is moved aside and the flow starts clean, with a warning (the
// lookback window and bead dedup stop duplicates).
func loadAlertsState(p string, now time.Time, env Env) (*alertsState, error) {
	clean := &alertsState{SchemaVersion: alertsStateV}
	f, err := fspath.OpenPrivateRegular(p)
	if errors.Is(err, fs.ErrNotExist) {
		return clean, nil
	}
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: reading alerts state: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, alertsMaxStateBytes))
	_ = f.Close()
	if err != nil {
		return nil, errors.New("supervisorflows: reading alerts state failed")
	}
	st := &alertsState{}
	if err := json.Unmarshal(raw, st); err != nil || st.SchemaVersion != alertsStateV {
		aside := p + ".corrupt-" + now.Format("20060102T150405Z")
		_ = os.Rename(p, aside)
		logf(env, "alerts: state %s was corrupt; moved to %s and starting clean", p, aside)
		return clean, nil
	}
	return st, nil
}

func loadAlertSourceState(ctx context.Context, store AlertsStateStore, stateKey string, env Env) (*alertsSourceState, error) {
	raw, ok, err := store.LoadSource(ctx, stateKey)
	if err != nil {
		return nil, fmt.Errorf("supervisorflows: loading alerts state %s: %w", stateKey, err)
	}
	if !ok || len(raw) == 0 {
		return &alertsSourceState{}, nil
	}
	ss := &alertsSourceState{}
	if err := json.Unmarshal(raw, ss); err != nil {
		logf(env, "alerts: stored state %s was corrupt; starting clean", stateKey)
		return &alertsSourceState{}, nil
	}
	return ss, nil
}

func saveAlertSourceState(ctx context.Context, store AlertsStateStore, stateKey string, ss *alertsSourceState, now time.Time) error {
	raw, err := json.Marshal(ss)
	if err != nil {
		return err
	}
	if err := store.SaveSource(ctx, stateKey, alertsStateV, raw, now); err != nil {
		return fmt.Errorf("supervisorflows: saving alerts state %s: %w", stateKey, err)
	}
	return nil
}
