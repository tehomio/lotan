package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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
	// AlertsWakeMCPPoll: a transport "mcp" source is due; Go does not speak
	// MCP, so the LLM polls it on the flow's cadence.
	AlertsWakeMCPPoll = "alerts-mcp-poll"
	// AlertsWakeSourceDown: a source failed several polls in a row.
	AlertsWakeSourceDown = "alert-source-unavailable"
)

const (
	alertsStateV = 1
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

// AlertsPoller polls one feed source from since; PollAlertsFeed is the default.
type AlertsPoller func(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error)

// AlertsFlow is the deterministic Alert Watch: it polls http and command
// feeds, keeps watermarks, comments occurrences and resolutions on open beads
// in Go, and wakes the LLM only for a brand-new firing alert (and for the
// legacy mcp transport, which Go cannot read).
type AlertsFlow struct {
	// Home is the user's home directory, under which alerts-state.json lives.
	// Empty means os.UserHomeDir.
	Home string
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

	mu sync.Mutex
}

// Name implements Flow.
func (a *AlertsFlow) Name() string { return AlertsFlowName }

// Enabled implements Flow.
func (a *AlertsFlow) Enabled(cfg config.Supervisor) bool { return cfg.Alerts.Enabled }

// Interval implements Flow: the configured poll cadence.
func (a *AlertsFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.Alerts.PollIntervalSeconds) * time.Second
}

// Tick implements Flow. It polls every enabled source once and returns only
// the exceptions that need the LLM; a quiet tick returns nil, nil.
func (a *AlertsFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	home := a.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, errors.New("supervisorflows: alerts state path: no home directory")
		}
		home = h
	}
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
	names := make([]string, 0, len(cfg.Sources))
	for name, src := range cfg.Sources {
		if src.Enabled {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	var (
		wakes []WakeException
		errs  []error
	)
	for _, name := range names {
		src := cfg.Sources[name]
		ss := st.source(name)
		if src.Transport == "mcp" {
			if w, ok := a.mcpWake(env, name, src, ss, now); ok {
				wakes = append(wakes, w)
			}
			continue
		}
		w, err := a.pollSource(ctx, env, home, name, src, ss, now)
		wakes = append(wakes, w...)
		if err != nil {
			logf(env, "alerts: source %s: %v", name, err)
			errs = append(errs, fmt.Errorf("source %s: %w", name, err))
		}
	}
	// A source configured out of existence takes its watermark with it.
	for name := range st.Sources {
		if s, ok := cfg.Sources[name]; !ok || !s.Enabled {
			delete(st.Sources, name)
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

// mcpWake emits the scheduled alerts-mcp-poll wake when the source's cadence
// has elapsed. The wake's dedup key carries the poll time so the registry
// never suppresses a due poll.
func (a *AlertsFlow) mcpWake(env Env, name string, src config.AlertSource, ss *alertsSourceState, now time.Time) (WakeException, bool) {
	interval := time.Duration(env.Config.Alerts.PollIntervalSeconds) * time.Second
	if last, ok := parseTime(ss.LastPolledAt); ok && now.Sub(last) < interval-interval/10 {
		return WakeException{}, false
	}
	ss.LastPolledAt = now.Format(time.RFC3339)
	mode, maxPrio := effectiveDrain(env.Config.Alerts, src)
	facts := map[string]any{
		"source":                name,
		"provider":              src.Provider,
		"server":                src.Server,
		"poll_interval_seconds": env.Config.Alerts.PollIntervalSeconds,
		"lookback_hours":        env.Config.Alerts.LookbackHours,
		"drain_mode":            mode,
		"never_unattended":      []string(env.Guardrails.NeverUnattended),
		"state_lock":            alertsLockName,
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
		Repo:     env.RepoRoot,
		Target:   name,
		Summary:  "Alert source " + name + " uses the mcp transport; poll it per the alerts skill",
		Facts:    facts,
		DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeMCPPoll, name, ss.LastPolledAt}, "|"),
	}, true
}

// pollSource polls one http or command source and applies every message in
// it. It advances the watermark only when every message was handled.
func (a *AlertsFlow) pollSource(ctx context.Context, env Env, home, name string, src config.AlertSource, ss *alertsSourceState, now time.Time) ([]WakeException, error) {
	poll := a.Poll
	if poll == nil {
		client := a.feedClient(home)
		poll = func(ctx context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
			return client.Poll(ctx, name, src, since)
		}
	}
	lookback := time.Duration(env.Config.Alerts.LookbackHours) * time.Hour
	since := ss.Cursor
	if since == "" {
		since = now.Add(-lookback).Format(time.RFC3339)
	}
	feed, err := poll(ctx, src, since)
	if err != nil {
		ss.Failures++
		if ss.Failures == alertsSourceDownAfter {
			return []WakeException{{
				Kind:     AlertsWakeSourceDown,
				Severity: WakeEscalate,
				Repo:     env.RepoRoot,
				Target:   name,
				Summary:  fmt.Sprintf("Alert source %s failed %d polls in a row", name, ss.Failures),
				Facts:    map[string]any{"source": name, "transport": src.Transport, "error": Scrub(err.Error(), alertsFieldBytes)},
				DedupKey: strings.Join([]string{AlertsFlowName, AlertsWakeSourceDown, name}, "|"),
			}}, err
		}
		return nil, err
	}
	ss.Failures = 0
	ss.LastPolledAt = now.Format(time.RFC3339)

	run := &alertsRun{flow: a, env: env, name: name, src: src, ss: ss, now: now, feed: feed, beads: map[string][]AlertBead{}}
	var errs []error
	for _, m := range feed.Messages {
		if err := run.apply(ctx, m); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 && feed.Cursor != "" {
		ss.Cursor = feed.Cursor
	}
	ss.prune(now, lookback)
	return run.wakes, errors.Join(errs...)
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
// comment or wake. A message handled once is never handled again.
func (r *alertsRun) apply(ctx context.Context, m AlertsFeedMessage) error {
	fp := alertFingerprint(r.name, m, r.channelName(m))
	key := alertKey(r.name, fp)
	id := m.ID
	if id == "" {
		id = strings.Join([]string{key, m.Timestamp, m.State}, "|")
	}
	if _, done := r.ss.Processed[id]; done {
		return nil
	}
	channel := r.channelName(m)
	if !channelWanted(r.src, channel) {
		r.ss.markProcessed(id, r.now)
		return nil
	}
	repo := targetRepo(r.src, channel, r.env.RepoRoot)
	if repo == "" {
		logf(r.env, "alerts: source %s: no target repo for channel %q; skipping", r.name, channel)
		r.ss.markProcessed(id, r.now)
		return nil
	}

	var bead *AlertBead
	if r.flow.Beads != nil {
		open, ok := r.beads[repo]
		if !ok {
			var err error
			open, err = r.flow.Beads.OpenAlertBeads(ctx, repo, r.name)
			if err != nil {
				return fmt.Errorf("listing open alert beads in %s: %w", repo, err)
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
				return fmt.Errorf("commenting resolution on %s: %w", bead.ID, err)
			}
		}
		delete(r.ss.Alerts, key)
		r.ss.markProcessed(id, r.now)
		return nil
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
				return fmt.Errorf("commenting occurrence on %s: %w", bead.ID, err)
			}
			as.LastCommentAt = r.now.Format(time.RFC3339)
			as.Pending = 0
		}
	case !as.Woken:
		as.Woken = true
		r.wakes = append(r.wakes, r.newAlertWake(m, channel, repo, fp, key, as.FirstSeen))
	}
	r.ss.markProcessed(id, r.now)
	return nil
}

// newAlertWake builds the one-shot wake for a brand-new firing alert. The
// drain policy is decided here, in Go: never_unattended forces bead-only, and
// the LLM is told the effective mode rather than asked to work it out.
func (r *alertsRun) newAlertWake(m AlertsFeedMessage, channel, repo, fp, key, firstSeen string) WakeException {
	mode, maxPrio := effectiveDrain(r.env.Config.Alerts, r.src)
	admit := mode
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
		"never_unattended": []string(r.env.Guardrails.NeverUnattended),
	}
	if maxPrio != nil {
		facts["max_drain_priority"] = *maxPrio
	}
	if r.src.ParentEpic != "" {
		facts["parent_epic"] = r.src.ParentEpic
	}
	if tok := neverUnattendedHit(r.env.Guardrails.NeverUnattended, channel, m.Title, m.Body); tok != "" {
		admit = config.AlertDrainBeadOnly
		facts["never_unattended_hit"] = tok
	}
	facts["admit"] = admit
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

// alertFingerprint is the stable dedup key of a message: its Fingerprint, else
// the normalized source, channel and title.
func alertFingerprint(source string, m AlertsFeedMessage, channel string) string {
	if m.Fingerprint != "" {
		return m.Fingerprint
	}
	return strings.Join([]string{source, normalizeAlertText(channel), normalizeAlertText(m.Title)}, "|")
}

// alertKey is the short hash a bead's alert-fp:<key> label carries.
func alertKey(source, fingerprint string) string {
	sum := sha256.Sum256([]byte(source + "\x00" + fingerprint))
	return hex.EncodeToString(sum[:])[:12]
}

func normalizeAlertText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// matchAlertBead finds the open bead that covers the alert: one labelled
// alert-fp:<key>, one naming the feed's own fingerprint or the key, or one
// whose title or description carries the alert's title.
func matchAlertBead(open []AlertBead, key string, m AlertsFeedMessage, fp string) *AlertBead {
	title := normalizeAlertText(m.Title)
	for i := range open {
		b := &open[i]
		if slices.Contains(b.Labels, alertBeadLabelPrefix+key) {
			return b
		}
		text := normalizeAlertText(b.Title + "\n" + b.Description)
		switch {
		case strings.Contains(text, key):
			return b
		case m.Fingerprint != "" && strings.Contains(text, normalizeAlertText(fp)):
			return b
		case title != "" && strings.Contains(text, title):
			return b
		}
	}
	return nil
}

func alertResolved(m AlertsFeedMessage) bool {
	return strings.EqualFold(strings.TrimSpace(m.State), "resolved")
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
	extra, err := unmarshalWithExtra(data, (*alertsSourceStateFields)(ss), "cursor", "last_polled_at", "failures", "processed", "alerts")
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
