package hubcmd

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubdispatch"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/watcher"
	"github.com/tehomio/lotan/internal/watcher/builtin"
	"github.com/tehomio/lotan/internal/watcher/extplugin"
)

// The incident engine wiring: the trusted [watcher] and [notifiers.*] config
// becomes the WatcherCoordinator's settings and the NotifierHub's routes, the
// coordinator is bound to the WatchDispatcher the HubService hands runners'
// jobs to, and the ledger's retention applies to the daily prune.

// escalationNotifyInterval is how often the open needs-decision escalations
// of the supervisors are offered to the notifiers (each is delivered once per
// notifier repeat_interval).
const escalationNotifyInterval = 30 * time.Second

// notifierShutdownTimeout bounds how long serve waits for in-flight
// asynchronous approval_pending deliveries during shutdown; any undelivered
// rows remain pending in hub_notification_log for Flush after restart.
const notifierShutdownTimeout = 10 * time.Second

// incidentRetention is the retention of the daily PruneIncidents.
func (c SupervisorConfig) incidentRetention() hubstore.IncidentRetention {
	day := 24 * time.Hour
	w := c.Watcher
	return hubstore.IncidentRetention{
		Incidents:     time.Duration(w.IncidentRetentionDays) * day,
		Checks:        time.Duration(w.CheckRetentionDays) * day,
		Notifications: time.Duration(w.NotificationRetentionDays) * day,
	}
}

func severityStrings(in []watcher.Severity) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, string(s))
	}
	return out
}

// watcherSettings converts the validated [watcher] table to the coordinator's
// settings. A remediation is unattended only on an explicit
// require_approval = false.
func (c SupervisorConfig) watcherSettings() hubsupervisor.WatcherSettings {
	w := c.Watcher
	s := hubsupervisor.WatcherSettings{
		Enabled: w.Enabled, DefaultCheckInterval: w.DefaultCheckInterval, JobTimeout: w.JobTimeout, ChangeLookback: w.ChangeLookback,
		ChangeProviders: slices.Clone(w.ChangeProviders), SilenceProvider: w.SilenceProvider,
		SelfMonitor: hubsupervisor.WatcherSelfMonitor{
			Enabled: w.SelfMonitor.Enabled, RunnerOfflineAfter: w.SelfMonitor.RunnerOfflineAfter, CheckStaleMultiplier: w.SelfMonitor.CheckStaleMultiplier,
		},
		Postmortem: hubsupervisor.WatcherPostmortem{
			Enabled: w.Postmortem.Enabled, OnSeverities: severityStrings(w.Postmortem.OnSeverities), RecurrenceThreshold: w.Postmortem.RecurrenceThreshold,
			RecurrenceWindow: w.Postmortem.RecurrenceWindow, AutoFileBead: w.Postmortem.AutoFileBead, BeadLabels: slices.Clone(w.Postmortem.BeadLabels),
		},
		Topology:     hubsupervisor.WatcherTopology{StormWindow: w.Topology.StormWindow, Services: map[string][]string{}},
		Providers:    map[string]hubsupervisor.WatchProvider{},
		Checks:       map[string]hubsupervisor.WatchCheck{},
		Remediations: map[string]hubsupervisor.WatchRemediation{},
	}
	for name, svc := range w.Topology.Services {
		s.Topology.Services[name] = slices.Clone(svc.DependsOn)
	}
	for name, p := range w.Providers {
		s.Providers[name] = hubsupervisor.WatchProvider{
			Plugin: p.Plugin, RunnerTags: slices.Clone(p.RunnerTags), Endpoint: p.Endpoint, SecretRef: p.SecretRef,
			TagPrefix: p.TagPrefix, Timeout: p.Timeout, Params: maps.Clone(p.Params),
		}
	}
	for name, chk := range w.Checks {
		s.Checks[name] = hubsupervisor.WatchCheck{
			Enabled: chk.Enabled, Repo: chk.Repo, Service: chk.Service, Plugin: chk.Plugin, Provider: chk.Provider,
			RunnerTags: slices.Clone(chk.RunnerTags), Interval: chk.Interval, Timeout: chk.Timeout, FailureThreshold: chk.FailureThreshold,
			Severity: string(chk.Severity), RunbookRef: chk.RunbookRef, Remediation: chk.Remediation, Params: maps.Clone(chk.Params),
		}
	}
	for name, r := range w.Remediations {
		s.Remediations[name] = hubsupervisor.WatchRemediation{
			Enabled: r.Enabled, Repo: r.Repo, Plugin: r.Plugin, Provider: r.Provider, Action: r.Action,
			RunnerTags: slices.Clone(r.RunnerTags), Unattended: !r.RequireApproval, Cooldown: r.Cooldown,
			BackoffMultiplier: r.BackoffMultiplier, MaxAttemptsPerWindow: r.MaxAttemptsPerWindow, AttemptWindow: r.AttemptWindow,
			CircuitBreakerDuration: r.CircuitBreakerDuration, Timeout: r.Timeout, RunbookRef: r.RunbookRef,
			FixedParams: maps.Clone(r.FixedParams), AllowedParams: maps.Clone(r.AllowedParams),
		}
	}
	return s
}

// notifierHub builds the hub's NotifierHub from [notifiers.*] and
// [watcher.quiet_hours]. The compiled-in discord, slack and webhook plugins
// and one SSRF-guarded external-http plugin per external notifier are
// registered; secrets are read from their files or environment variables on
// every delivery.
func notifierHTTPClient(allowAddr string) *http.Client {
	if allowAddr == "" {
		return nil
	}
	c := watcher.NewSSRFGuardedHTTPClient(10 * time.Second)
	tr := c.Transport.(*http.Transport)
	ssrfDial := tr.DialContext
	baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == allowAddr {
			return baseDialer.DialContext(ctx, network, addr)
		}
		return ssrfDial(ctx, network, addr)
	}
	return c
}

func (c SupervisorConfig) notifierHub(store hubstore.Store, metrics *telemetry.IncidentRecorder, allowAddr string, log *slog.Logger) (*hubsupervisor.NotifierHub, error) {
	reg := watcher.NewRegistry()
	hc := notifierHTTPClient(allowAddr)
	for _, p := range []watcher.Plugin{builtin.NewDiscordNotifier(hc), builtin.NewSlackNotifier(hc), builtin.NewWebhookNotifier(hc)} {
		if err := reg.Register(p); err != nil {
			return nil, err
		}
	}
	routes := map[string]hubsupervisor.NotifierRoute{}
	for _, name := range slices.Sorted(maps.Keys(c.Notifiers)) {
		n := c.Notifiers[name]
		plugin, params := n.Plugin, map[string]any{}
		for k, v := range map[string]string{
			"webhook_url_file": n.WebhookURLFile, "webhook_url_env": n.WebhookURLEnv,
			"hmac_secret_file": n.HMACSecretFile, "hmac_secret_env": n.HMACSecretEnv, "hmac_header": n.HMACHeader,
		} {
			if v != "" {
				params[k] = v
			}
		}
		if n.Plugin == "external-http" {
			plugin = "external-http:" + name
			if n.Enabled {
				ext, err := extplugin.NewHTTPPlugin(extplugin.HTTPConfig{
					Name: plugin, Endpoint: n.Endpoint, SecretFile: n.SecretFile, SecretEnv: n.SecretEnv, SSRFGuard: true, Timeout: n.Timeout,
				})
				if err != nil {
					return nil, fmt.Errorf("notifiers.%s: %w", name, err)
				}
				if err := reg.Register(ext); err != nil {
					return nil, fmt.Errorf("notifiers.%s: %w", name, err)
				}
			}
		}
		routes[name] = hubsupervisor.NotifierRoute{
			Enabled: n.Enabled, Plugin: plugin, Params: params, Events: slices.Clone(n.Events), MinSeverity: string(n.MinSeverity),
			Repos: slices.Clone(n.Repos), RepeatInterval: n.RepeatInterval, Timeout: n.Timeout,
		}
	}
	secrets, err := watcher.NewSecretResolver(nil)
	if err != nil {
		return nil, err
	}
	qh := c.Watcher.QuietHours
	loc := time.UTC
	if qh.Timezone != "" {
		if loc, err = time.LoadLocation(qh.Timezone); err != nil {
			return nil, fmt.Errorf("watcher.quiet_hours.timezone: %w", err)
		}
	}
	return hubsupervisor.NewNotifierHub(hubsupervisor.NotifierHubOptions{
		Routes: routes,
		QuietHours: hubsupervisor.QuietHours{
			Enabled: qh.Enabled, Location: loc, Start: qh.Start, End: qh.End,
			BypassSeverities: severityStrings(qh.BypassSeverities), MorningDigest: qh.MorningDigest,
		},
		Plugins: reg, Secrets: secrets, Store: store, Metrics: metrics, Log: log,
	}), nil
}

// incidentBeadTracker opens a repository's tracker for filing the incident
// engine's Tier 2 and postmortem beads.
func incidentBeadTracker(trackers hubdispatch.TrackerFunc) func(hubstore.Repo) (hubsupervisor.IncidentBeadTracker, error) {
	if trackers == nil {
		return nil
	}
	return func(repo hubstore.Repo) (hubsupervisor.IncidentBeadTracker, error) {
		cli, err := trackers(repo)
		if err != nil {
			return nil, err
		}
		t, ok := cli.(hubsupervisor.IncidentBeadTracker)
		if !ok {
			return nil, fmt.Errorf("tracker for %s does not support filing incident beads", repo.HubRepoID)
		}
		return t, nil
	}
}

// incidentEngine builds the WatcherCoordinator (and, through it, the
// NotifierHub) for the hub: patrol checks and Tier 1 jobs go through
// dispatcher, state lives in store (the NotifyStore, so every write publishes
// an `incidents` SSE event and every newly created non-incident approval card
// emits an `approval_pending` notification), Tier 2 and postmortem beads are
// filed through trackers. onApprovals publishes the `approvals` SSE event of
// an incident card the engine opens or withdraws.
func (c SupervisorConfig) incidentEngine(store hubstore.Store, dispatcher *hubsupervisor.WatchDispatcher, trackers hubdispatch.TrackerFunc, metrics *telemetry.IncidentRecorder, onApprovals func(hubRepoID string), seam options, log *slog.Logger) (*hubsupervisor.WatcherCoordinator, error) {
	notifier, err := c.notifierHub(store, metrics, seam.notifierAllowAddr, log)
	if err != nil {
		return nil, err
	}
	if ns, ok := store.(*hubserver.NotifyStore); ok {
		ns.OnApprovalCreated(func(ctx context.Context, a hubstore.Approval) {
			// Incident-remediate cards are notified by WatcherCoordinator.requestApproval
			// with full incident context (incident_id, service, check, recent_changes).
			if a.Kind == hubsupervisor.IncidentRemediateKind {
				return
			}
			notifier.NotifyApprovalAsync(ctx, a, func(dctx context.Context) string {
				if repo, err := store.GetRepo(dctx, a.HubRepoID); err == nil {
					return repo.RepoName
				}
				return ""
			})
		})
	}
	o := hubsupervisor.WatcherCoordinatorOptions{
		Settings: c.watcherSettings(), Store: store, Notifier: notifier, Metrics: metrics, OnApprovalsChange: onApprovals, Tick: seam.watcherTickInterval, Log: log,
	}
	if dispatcher != nil {
		o.Dispatcher = dispatcher
	}
	if open := incidentBeadTracker(trackers); open != nil {
		o.Beads = &hubsupervisor.DoltIncidentBeads{Repos: store, Trackers: open}
	}
	return hubsupervisor.NewWatcherCoordinator(o)
}

// runEscalationNotifier offers the supervisors' open needs-decision
// escalations to the notifiers every interval until ctx ends. Delivery is
// deduplicated per escalation within each notifier's repeat_interval.
func runEscalationNotifier(ctx context.Context, notifier *hubsupervisor.NotifierHub, srv *hubserver.Server, interval time.Duration, log *slog.Logger) {
	if notifier == nil || srv == nil {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		for _, sup := range srv.OpenEscalations() {
			if err := notifier.NotifyEscalations(ctx, sup.Escalations); err != nil && ctx.Err() == nil {
				log.Warn("needs-decision escalation notification failed", "supervisor", strings.TrimSpace(sup.SupervisorID), "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
