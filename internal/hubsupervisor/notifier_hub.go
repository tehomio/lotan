package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/watcher"
)

// The hub's outbound notification plane: every incident lifecycle event,
// newly created pending approval card, postmortem and needs-decision
// escalation goes through NotifierHub, which routes it to the configured
// [notifiers.*], deduplicates it in hub_notification_log within each
// notifier's repeat_interval, holds non-bypass severities through quiet
// hours and flushes them (as a morning digest) once the window ends.

// Notification event kinds (hub_notification_log.event_kind).
const (
	NotifyIncidentOpened    = "incident_opened"
	NotifyIncidentResolved  = "incident_resolved"
	NotifyIncidentEscalated = "incident_escalated"
	NotifyApprovalPending   = "approval_pending"
	NotifyNeedsDecision     = "escalation_needs_decision"
	NotifyPostmortemDue     = "postmortem_due"
	NotifyDigest            = "digest"
)

// DefaultNotifierTimeout bounds one delivery whose route sets none.
const DefaultNotifierTimeout = 10 * time.Second

// approvalEnqueueTimeout bounds the synchronous DB writes (repo lookup +
// hub_notification_log enqueue) performed on a detached context in
// NotifyApprovalAsync.
const approvalEnqueueTimeout = 5 * time.Second

// NotifierRoute is one [notifiers.<name>] entry.
type NotifierRoute struct {
	Enabled bool
	// Plugin is the NotifierPlugin name in the registry (discord, slack,
	// webhook or an external-http plugin's name).
	Plugin string
	// Params are the plugin's parameters: webhook_url_file / webhook_url_env
	// / secret_ref, hmac_*; never a secret value.
	Params map[string]any
	// Events are the event kinds delivered; empty means all.
	Events []string
	// MinSeverity is the lowest severity delivered; empty means info.
	MinSeverity string
	// Repos are the owner/repo names (or hub repo ids) delivered; empty means
	// all. An event without a repository always matches.
	Repos          []string
	RepeatInterval time.Duration
	Timeout        time.Duration
}

// QuietHours is the [watcher.quiet_hours] window: notifications whose
// severity is neither sev1 nor in BypassSeverities are held until it ends.
type QuietHours struct {
	Enabled  bool
	Location *time.Location
	// Start and End are "HH:MM" in Location; a window may cross midnight.
	Start, End       string
	BypassSeverities []string
	// MorningDigest delivers the held notifications of each notifier as one
	// digest once the window ends.
	MorningDigest bool
}

// NotificationStore is the hub_notification_log part of the hub store.
type NotificationStore interface {
	EnqueueNotification(ctx context.Context, n hubstore.NotificationLog, dedupWindow time.Duration) (hubstore.NotificationLog, bool, error)
	GetNotification(ctx context.Context, notificationID string) (hubstore.NotificationLog, error)
	ListNotifications(ctx context.Context, f hubstore.NotificationFilter) ([]hubstore.NotificationLog, error)
	FlushHeldNotifications(ctx context.Context, now time.Time) ([]hubstore.NotificationLog, error)
	RecordNotificationAttempt(ctx context.Context, notificationID, status, lastError string, now time.Time) error
}

// NotifierHubOptions configures a NotifierHub.
type NotifierHubOptions struct {
	Routes     map[string]NotifierRoute
	QuietHours QuietHours
	// Plugins resolves each route's NotifierPlugin.
	Plugins *watcher.Registry
	// Secrets resolves secret_ref route params on the hub.
	Secrets watcher.SecretResolver
	Store   NotificationStore
	Metrics *telemetry.IncidentRecorder
	Now     func() time.Time
	Log     *slog.Logger
}

// NotifyEvent is one event to route.
type NotifyEvent struct {
	Kind       string            `json:"kind"`
	Severity   string            `json:"severity"`
	HubRepoID  string            `json:"hub_repo_id,omitempty"`
	RepoName   string            `json:"repo_name,omitempty"`
	IncidentID string            `json:"incident_id,omitempty"`
	ApprovalID string            `json:"approval_id,omitempty"`
	Service    string            `json:"service,omitempty"`
	Title      string            `json:"title"`
	Summary    string            `json:"summary,omitempty"`
	RunbookRef string            `json:"runbook_ref,omitempty"`
	URL        string            `json:"url,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	// DedupKey collapses repeats per notifier within its repeat_interval;
	// empty means kind|incident|approval|title.
	DedupKey   string    `json:"dedup_key"`
	OccurredAt time.Time `json:"occurred_at"`
}

type pendingDelivery struct {
	ctx            context.Context
	notificationID string
}

// NotifierHub routes, deduplicates, holds and delivers notifications.
type NotifierHub struct {
	o NotifierHubOptions
	// mu serializes delivery so a flush never re-sends a row Notify or the
	// async approval worker is sending.
	mu sync.Mutex

	queueMu      sync.Mutex
	queue        []pendingDelivery
	queueRunning bool
	queueDone    chan struct{}
}

// NewNotifierHub builds a NotifierHub.
func NewNotifierHub(o NotifierHubOptions) *NotifierHub {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.QuietHours.Location == nil {
		o.QuietHours.Location = time.UTC
	}
	return &NotifierHub{o: o}
}

// severityRank orders the incident severities; unknown is below info.
func severityRank(s string) int {
	switch s {
	case "sev1":
		return 4
	case "sev2":
		return 3
	case "sev3":
		return 2
	case "info":
		return 1
	}
	return 0
}

func normSeverity(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if severityRank(s) == 0 {
		return "info"
	}
	return s
}

func (n *NotifierHub) routeMatches(rt NotifierRoute, ev NotifyEvent) bool {
	if !rt.Enabled {
		return false
	}
	if len(rt.Events) > 0 && !slices.Contains(rt.Events, ev.Kind) {
		return false
	}
	if severityRank(ev.Severity) < severityRank(normSeverity(cmp.Or(rt.MinSeverity, "info"))) {
		return false
	}
	if len(rt.Repos) == 0 || (ev.HubRepoID == "" && ev.RepoName == "") {
		return true
	}
	return slices.ContainsFunc(rt.Repos, func(r string) bool {
		return strings.EqualFold(r, ev.RepoName) || r == ev.HubRepoID
	})
}

// clockMinutes parses "HH:MM".
func clockMinutes(s string) (int, bool) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

// QuietUntil reports whether now falls in the quiet window and, if so, when
// the window ends.
func (q QuietHours) QuietUntil(now time.Time) (time.Time, bool) {
	if !q.Enabled {
		return time.Time{}, false
	}
	start, ok1 := clockMinutes(q.Start)
	end, ok2 := clockMinutes(q.End)
	if !ok1 || !ok2 || start == end {
		return time.Time{}, false
	}
	loc := q.Location
	if loc == nil {
		loc = time.UTC
	}
	local := now.In(loc)
	m := local.Hour()*60 + local.Minute()
	in := (start < end && m >= start && m < end) || (start > end && (m >= start || m < end))
	if !in {
		return time.Time{}, false
	}
	// Wall-clock construction keeps the end at HH:MM local across DST.
	until := time.Date(local.Year(), local.Month(), local.Day(), end/60, end%60, 0, 0, loc)
	if !until.After(local) {
		until = time.Date(local.Year(), local.Month(), local.Day()+1, end/60, end%60, 0, 0, loc)
	}
	return until.UTC(), true
}

// scrubEvent scrubs every free-text field of ev before it is persisted in
// hub_notification_log or delivered.
func scrubEvent(ev NotifyEvent) NotifyEvent {
	ev.Title = watcher.ScrubSummary(ev.Title)
	ev.Summary = watcher.ScrubSummary(ev.Summary)
	ev.Service = watcher.ScrubSummary(ev.Service)
	ev.RunbookRef = watcher.ScrubSummary(ev.RunbookRef)
	ev.URL = watcher.ScrubSummary(ev.URL)
	ev.DedupKey = watcher.ScrubSummary(ev.DedupKey)
	if len(ev.Fields) > 0 {
		fields := make(map[string]string, len(ev.Fields))
		for k, v := range ev.Fields {
			fields[watcher.ScrubSummary(k)] = watcher.ScrubSummary(v)
		}
		ev.Fields = fields
	}
	return ev
}

// enqueue persists one hub_notification_log row per matching route without
// acquiring n.mu (dedup is atomic inside EnqueueNotification). It returns the
// normalized event, all newly created rows (pending or held_quiet), and any
// per-route store errors.
func (n *NotifierHub) enqueue(ctx context.Context, ev NotifyEvent) (NotifyEvent, []hubstore.NotificationLog, error) {
	if n == nil || n.o.Store == nil {
		return ev, nil, nil
	}
	now := n.o.Now().UTC()
	ev.Severity = normSeverity(ev.Severity)
	ev = scrubEvent(ev)
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	}
	if ev.DedupKey == "" {
		ev.DedupKey = strings.Join([]string{ev.Kind, ev.IncidentID, ev.ApprovalID, ev.Title}, "|")
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return ev, nil, err
	}
	holdUntil, quiet := n.o.QuietHours.QuietUntil(now)
	if quiet && (ev.Severity == "sev1" || slices.Contains(n.o.QuietHours.BypassSeverities, ev.Severity)) {
		quiet = false
	}
	names := make([]string, 0, len(n.o.Routes))
	for name := range n.o.Routes {
		names = append(names, name)
	}
	slices.Sort(names)
	var (
		out  []hubstore.NotificationLog
		errs []error
	)
	for _, name := range names {
		rt := n.o.Routes[name]
		if !n.routeMatches(rt, ev) {
			continue
		}
		row := hubstore.NotificationLog{
			HubRepoID: ev.HubRepoID, Notifier: name, EventKind: ev.Kind, DedupKey: ev.DedupKey, Severity: ev.Severity,
			Status: hubstore.NotificationPending, PayloadJSON: string(payload), CreatedAt: now,
		}
		if quiet {
			row.Status, row.HoldUntil = hubstore.NotificationHeldQuiet, &holdUntil
		}
		stored, created, err := n.o.Store.EnqueueNotification(ctx, row, rt.RepeatInterval)
		if err != nil {
			errs = append(errs, fmt.Errorf("notifier %s: %w", name, err))
			continue
		}
		if !created {
			continue
		}
		if quiet {
			n.o.Metrics.RecordNotification(ctx, ev.HubRepoID, name, hubstore.NotificationHeldQuiet)
		}
		out = append(out, stored)
	}
	return ev, out, errors.Join(errs...)
}

// deliverIfPendingLocked re-reads notificationID under n.mu and delivers it
// only if it is still pending with zero attempts, preventing double delivery
// when Flush and Notify or the async worker race on the same row.
func (n *NotifierHub) deliverIfPendingLocked(ctx context.Context, notificationID string, fallback *NotifyEvent) (hubstore.NotificationLog, bool) {
	cur, err := n.o.Store.GetNotification(ctx, notificationID)
	if err != nil {
		if ctx.Err() == nil {
			n.o.Log.Warn("notifier: loading pending notification failed", "notification_id", notificationID, "err", err)
		}
		return hubstore.NotificationLog{}, false
	}
	if cur.Status != hubstore.NotificationPending || cur.Attempts > 0 {
		return cur, false
	}
	rt, ok := n.o.Routes[cur.Notifier]
	if !ok || !rt.Enabled {
		now := n.o.Now().UTC()
		_ = n.o.Store.RecordNotificationAttempt(ctx, cur.NotificationID, hubstore.NotificationSuppressed, "notifier no longer configured", now)
		cur.Status, cur.LastError, cur.Attempts = hubstore.NotificationSuppressed, "notifier no longer configured", cur.Attempts+1
		return cur, false
	}
	ev := eventOf(cur)
	if fallback != nil {
		ev = *fallback
	}
	return n.deliverLocked(ctx, cur.Notifier, rt, cur, ev), true
}

// Notify routes ev to every matching notifier: a repeat of the same dedup key
// inside a notifier's repeat_interval is skipped, a non-bypass severity during
// quiet hours is held (status held_quiet until the window ends), and anything
// else is delivered now. It returns the rows it created.
func (n *NotifierHub) Notify(ctx context.Context, ev NotifyEvent) ([]hubstore.NotificationLog, error) {
	ev, rows, err := n.enqueue(ctx, ev)
	hasPending := false
	for _, row := range rows {
		if row.Status == hubstore.NotificationPending {
			hasPending = true
			break
		}
	}
	if !hasPending {
		return rows, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for i, row := range rows {
		if row.Status != hubstore.NotificationPending {
			continue
		}
		if updated, _ := n.deliverIfPendingLocked(ctx, row.NotificationID, &ev); updated.NotificationID != "" {
			rows[i] = updated
		}
	}
	return rows, err
}

// deliverLocked sends one stored row and records the attempt.
func (n *NotifierHub) deliverLocked(ctx context.Context, name string, rt NotifierRoute, row hubstore.NotificationLog, ev NotifyEvent) hubstore.NotificationLog {
	status, lastErr := hubstore.NotificationSent, ""
	var (
		plugin watcher.NotifierPlugin
		ok     bool
	)
	if n.o.Plugins != nil {
		plugin, ok = n.o.Plugins.Notifier(rt.Plugin)
	}
	if !ok {
		status, lastErr = hubstore.NotificationFailed, fmt.Sprintf("notifier plugin %q is not registered", rt.Plugin)
	} else {
		timeout := cmp.Or(rt.Timeout, DefaultNotifierTimeout)
		dctx, cancel := context.WithTimeout(ctx, timeout)
		res, err := plugin.Notify(dctx, watcher.NotifyRequest{Event: watcher.NotificationEvent{
			EventKind: ev.Kind, Severity: watcher.Severity(ev.Severity), Repo: cmp.Or(ev.RepoName, ev.HubRepoID),
			IncidentID: ev.IncidentID, ApprovalID: ev.ApprovalID, Service: ev.Service, Title: ev.Title, Summary: ev.Summary,
			RunbookRef: ev.RunbookRef, DedupKey: ev.DedupKey, URL: ev.URL, Fields: ev.Fields, OccurredAt: ev.OccurredAt,
		}, Params: rt.Params, Secrets: n.o.Secrets})
		cancel()
		switch {
		case err != nil:
			status, lastErr = hubstore.NotificationFailed, watcher.ScrubError(err)
		case !res.Delivered:
			status, lastErr = hubstore.NotificationFailed, watcher.ScrubSummary(cmp.Or(res.Summary, "not delivered"))
		}
	}
	now := n.o.Now().UTC()
	if err := n.o.Store.RecordNotificationAttempt(ctx, row.NotificationID, status, lastErr, now); err != nil {
		n.o.Log.Warn("notifier: recording a delivery attempt failed", "notifier", name, "err", err)
	}
	if status == hubstore.NotificationFailed {
		n.o.Log.Warn("notifier: delivery failed", "notifier", name, "event", ev.Kind, "err", lastErr)
	}
	n.o.Metrics.RecordNotification(ctx, ev.HubRepoID, name, status)
	row.Status, row.LastError, row.Attempts = status, lastErr, row.Attempts+1
	if status == hubstore.NotificationSent {
		row.SentAt = &now
	}
	return row
}

// Flush releases the held notifications whose quiet window ended and
// delivers them (one digest per notifier when MorningDigest is set), then
// delivers any row left pending by a restart mid-delivery.
func (n *NotifierHub) Flush(ctx context.Context) error {
	if n == nil || n.o.Store == nil {
		return nil
	}
	now := n.o.Now().UTC()
	n.mu.Lock()
	defer n.mu.Unlock()
	held, err := n.o.Store.FlushHeldNotifications(ctx, now)
	if err != nil {
		return err
	}
	pending, err := n.o.Store.ListNotifications(ctx, hubstore.NotificationFilter{Status: hubstore.NotificationPending, OldestFirst: true})
	if err != nil {
		return err
	}
	byNotifier := map[string][]hubstore.NotificationLog{}
	for _, row := range pending {
		if row.Attempts > 0 {
			continue
		}
		byNotifier[row.Notifier] = append(byNotifier[row.Notifier], row)
	}
	wasHeld := map[string]bool{}
	for _, row := range held {
		wasHeld[row.NotificationID] = true
	}
	names := make([]string, 0, len(byNotifier))
	for name := range byNotifier {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		rt, ok := n.o.Routes[name]
		rows := byNotifier[name]
		if !ok || !rt.Enabled {
			for _, row := range rows {
				_ = n.o.Store.RecordNotificationAttempt(ctx, row.NotificationID, hubstore.NotificationSuppressed, "notifier no longer configured", now)
			}
			continue
		}
		var digest []hubstore.NotificationLog
		for _, row := range rows {
			if n.o.QuietHours.MorningDigest && wasHeld[row.NotificationID] {
				digest = append(digest, row)
				continue
			}
			n.deliverLocked(ctx, name, rt, row, eventOf(row))
		}
		if len(digest) > 0 {
			n.deliverDigestLocked(ctx, name, rt, digest)
		}
	}
	return nil
}

// eventOf rebuilds a stored row's event.
func eventOf(row hubstore.NotificationLog) NotifyEvent {
	var ev NotifyEvent
	if err := json.Unmarshal([]byte(row.PayloadJSON), &ev); err != nil || ev.Kind == "" {
		ev = NotifyEvent{Kind: row.EventKind, Title: row.EventKind, DedupKey: row.DedupKey}
	}
	ev.Severity = cmp.Or(ev.Severity, row.Severity)
	ev.HubRepoID = cmp.Or(ev.HubRepoID, row.HubRepoID)
	return ev
}

// deliverDigestLocked sends the held rows of one notifier as one digest and
// records each row with the digest's outcome.
func (n *NotifierHub) deliverDigestLocked(ctx context.Context, name string, rt NotifierRoute, rows []hubstore.NotificationLog) {
	var lines []string
	worst := "info"
	for _, row := range rows {
		ev := eventOf(row)
		if severityRank(ev.Severity) > severityRank(worst) {
			worst = ev.Severity
		}
		lines = append(lines, fmt.Sprintf("[%s] %s: %s", ev.Severity, ev.Kind, ev.Title))
	}
	digest := NotifyEvent{
		Kind: NotifyDigest, Severity: worst, Title: fmt.Sprintf("Quiet-hours digest: %d held notification(s)", len(rows)),
		Summary: watcher.ScrubSummary(strings.Join(lines, "\n")), OccurredAt: n.o.Now().UTC(),
	}
	sent := n.deliverLocked(ctx, name, rt, rows[0], digest)
	for _, row := range rows[1:] {
		if err := n.o.Store.RecordNotificationAttempt(ctx, row.NotificationID, sent.Status, sent.LastError, n.o.Now().UTC()); err != nil {
			n.o.Log.Warn("notifier: recording a digest attempt failed", "notifier", name, "err", err)
		}
	}
}

// NotifyEscalations routes the thin supervisors' needs_decision escalations,
// most severe first, as escalation_needs_decision notifications, one per
// escalation dedup key within each notifier's repeat_interval. Escalations of
// any other disposition are skipped.
func (n *NotifierHub) NotifyEscalations(ctx context.Context, escs []*hubpb.SupervisorEscalation) error {
	var open []*hubpb.SupervisorEscalation
	for _, e := range escs {
		if d := e.GetDisposition(); d == "" || d == "needs_decision" {
			open = append(open, e)
		}
	}
	slices.SortStableFunc(open, func(a, b *hubpb.SupervisorEscalation) int {
		return cmp.Compare(severityRank(normSeverity(b.GetSeverity())), severityRank(normSeverity(a.GetSeverity())))
	})
	var errs []error
	for _, e := range open {
		_, err := n.Notify(ctx, NotifyEvent{
			Kind: NotifyNeedsDecision, Severity: cmp.Or(e.GetSeverity(), "sev2"), HubRepoID: e.GetRepo(), RepoName: e.GetRepo(),
			Title: cmp.Or(e.GetSubject(), e.GetSummary(), e.GetKind()), Summary: e.GetSummary(),
			Fields:   map[string]string{"flow": e.GetFlow(), "kind": e.GetKind(), "target": e.GetTarget()},
			DedupKey: "needs_decision|" + cmp.Or(e.GetDedupKey(), e.GetId()),
		})
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// approvalSeverity maps an optional card detail severity (watcher sev* or
// security critical/high/medium/low) to a watcher severity; empty or unknown
// defaults to sev2, matching NotifyEscalations.
func approvalSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "sev1", "critical":
		return "sev1"
	case "sev2", "high":
		return "sev2"
	case "sev3", "medium":
		return "sev3"
	case "info", "low":
		return "info"
	default:
		return "sev2"
	}
}

func approvalEvent(a hubstore.Approval, repoName string) NotifyEvent {
	fields := map[string]string{"kind": a.Kind}
	if a.TargetRef != "" {
		fields["target"] = a.TargetRef
	}
	var det struct {
		Severity   string `json:"severity"`
		IncidentID string `json:"incident_id"`
		Service    string `json:"service"`
		RunbookRef string `json:"runbook_ref"`
	}
	_ = json.Unmarshal([]byte(a.DetailsJSON), &det)
	return NotifyEvent{
		Kind:       NotifyApprovalPending,
		Severity:   approvalSeverity(det.Severity),
		HubRepoID:  a.HubRepoID,
		RepoName:   repoName,
		IncidentID: det.IncidentID,
		ApprovalID: a.ApprovalID,
		Service:    det.Service,
		Title:      cmp.Or(a.Summary, a.Kind),
		RunbookRef: det.RunbookRef,
		Fields:     fields,
		DedupKey:   NotifyApprovalPending + "|" + a.ApprovalID,
		OccurredAt: a.CreatedAt,
	}
}

// NotifyApproval routes a newly created pending hub_approvals card as an
// approval_pending notification, deduplicated per approval_id within each
// matching notifier's repeat_interval.
func (n *NotifierHub) NotifyApproval(ctx context.Context, a hubstore.Approval, repoName string) ([]hubstore.NotificationLog, error) {
	if n == nil || a.ApprovalID == "" || (a.Status != "" && a.Status != hubstore.ApprovalPending) {
		return nil, nil
	}
	return n.Notify(ctx, approvalEvent(a, repoName))
}

// NotifyApprovalAsync durably persists the approval_pending notification rows
// synchronously (without acquiring n.mu, on a detached context with a short
// bounded timeout so caller cancellation or a long Flush cannot drop them),
// then delivers any freshly-enqueued pending rows asynchronously off the
// caller's request path. resolveRepo, if non-nil, is called on the detached
// enqueue context to resolve the repository name. Call Wait during shutdown
// to drain queued deliveries within a bounded context.
func (n *NotifierHub) NotifyApprovalAsync(ctx context.Context, a hubstore.Approval, resolveRepo func(context.Context) string) {
	if n == nil || n.o.Store == nil || a.ApprovalID == "" || (a.Status != "" && a.Status != hubstore.ApprovalPending) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	base := context.WithoutCancel(ctx)
	ectx, cancel := context.WithTimeout(base, approvalEnqueueTimeout)
	defer cancel()
	repoName := ""
	if resolveRepo != nil {
		repoName = resolveRepo(ectx)
	}
	_, rows, err := n.enqueue(ectx, approvalEvent(a, repoName))
	if err != nil {
		n.o.Log.Warn("approval_pending notification enqueue failed", "approval_id", a.ApprovalID, "kind", a.Kind, "err", err)
	}
	var items []pendingDelivery
	for _, row := range rows {
		if row.Status == hubstore.NotificationPending {
			items = append(items, pendingDelivery{ctx: base, notificationID: row.NotificationID})
		}
	}
	if len(items) == 0 {
		return
	}
	n.queueMu.Lock()
	n.queue = append(n.queue, items...)
	if !n.queueRunning {
		n.queueRunning = true
		n.queueDone = make(chan struct{})
		go n.drainApprovalQueue(n.queueDone)
	}
	n.queueMu.Unlock()
}

func (n *NotifierHub) drainApprovalQueue(done chan struct{}) {
	for {
		n.queueMu.Lock()
		if len(n.queue) == 0 {
			n.queueRunning = false
			close(done)
			n.queueMu.Unlock()
			return
		}
		item := n.queue[0]
		n.queue[0] = pendingDelivery{}
		n.queue = n.queue[1:]
		if len(n.queue) == 0 {
			n.queue = nil
		}
		n.queueMu.Unlock()

		n.mu.Lock()
		n.deliverIfPendingLocked(item.ctx, item.notificationID, nil)
		n.mu.Unlock()
	}
}

// Wait blocks until all queued asynchronous deliveries started via
// NotifyApprovalAsync have finished or ctx is canceled. If ctx ends early,
// undelivered rows remain pending in hub_notification_log for Flush after
// restart.
func (n *NotifierHub) Wait(ctx context.Context) error {
	if n == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		n.queueMu.Lock()
		done := n.queueDone
		running := n.queueRunning
		n.queueMu.Unlock()
		if !running {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
