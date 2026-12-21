package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	// actionAlertWebhook is the hub_action_audit action name for push alert
	// webhook deliveries.
	actionAlertWebhook = "alert.webhook"

	// maxWebhookAlerts caps the number of alerts accepted in a single webhook
	// delivery.
	maxWebhookAlerts = 200
)

// AlertWebhookHandler authenticates, authorizes, and ingests push alert
// webhooks delivered to POST /api/v1/alerts/webhook/{source}.
type AlertWebhookHandler interface {
	// Authenticate reports whether token matches the configured webhook secret
	// for source (in constant time). An unknown or disabled source returns
	// (false, nil).
	Authenticate(ctx context.Context, source, token string) (bool, error)
	// AllowsSupervisor reports whether a supervisor whose repository scope is
	// checked by allowsRepo may post alerts to source. An unknown or disabled
	// source returns (false, nil).
	AllowsSupervisor(ctx context.Context, source string, allowsRepo func(string) bool) (bool, error)
	// Ingest delivers normalized alert messages for source into AlertsFlow.
	Ingest(ctx context.Context, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error)
}

// grafanaWebhookPayload is the subset of the Grafana Unified Alerting and
// Prometheus Alertmanager webhook JSON contract mapped into AlertsFeedMessage.
type grafanaWebhookPayload struct {
	Receiver          string               `json:"receiver"`
	Status            string               `json:"status"`
	Alerts            []grafanaAlertObject `json:"alerts"`
	GroupLabels       map[string]string    `json:"groupLabels"`
	CommonLabels      map[string]string    `json:"commonLabels"`
	CommonAnnotations map[string]string    `json:"commonAnnotations"`
	ExternalURL       string               `json:"externalURL"`
	Title             string               `json:"title"`
	Message           string               `json:"message"`
}

type grafanaAlertObject struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
	SilenceURL   string            `json:"silenceURL"`
	DashboardURL string            `json:"dashboardURL"`
	PanelURL     string            `json:"panelURL"`
	ValueString  string            `json:"valueString"`
}

// handleAlertWebhook handles POST /api/v1/alerts/webhook/{source}.
func (s *Server) handleAlertWebhook(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("source")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.auditAlertWebhook(r, source, AuditFailed, "request body over 1 MiB", nil)
			writeError(w, http.StatusRequestEntityTooLarge, "too-large", "request body over 1 MiB")
			return
		}
		s.auditAlertWebhook(r, source, AuditFailed, "request body read error", nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}

	now := s.auth.now().UTC()
	msgs, err := parseGrafanaWebhook(body, source, randomHex(8), now)
	if err != nil {
		s.auditAlertWebhook(r, source, AuditFailed, err.Error(), nil)
		writeError(w, http.StatusBadRequest, "bad-request", err.Error())
		return
	}

	res, err := s.opts.AlertWebhooks.Ingest(r.Context(), source, msgs)
	if err != nil {
		s.log.Warn("alert webhook ingest failed", "source", source, "err", err)
		s.auditAlertWebhook(r, source, AuditFailed, err.Error(), map[string]any{"received": len(msgs)})
		writeError(w, http.StatusInternalServerError, "internal", "alert webhook ingest failed")
		return
	}

	detail := map[string]any{
		"received":  res.Received,
		"processed": res.Processed,
		"wakes":     len(res.Wakes),
	}
	s.auditAlertWebhook(r, source, AuditOK, "", detail)
	writeJSON(w, http.StatusOK, struct {
		Source    string `json:"source"`
		Received  int    `json:"received"`
		Processed int    `json:"processed"`
		Wakes     int    `json:"wakes"`
	}{
		Source:    source,
		Received:  res.Received,
		Processed: res.Processed,
		Wakes:     len(res.Wakes),
	})
}

// parseGrafanaWebhook parses a Grafana Unified Alerting or Alertmanager JSON
// payload into normalized AlertsFeedMessages. Every alert receives a unique
// per-delivery ID ("wh:" + deliveryID + ":" + i) and Timestamp = now so repeat
// firing deliveries are not dropped by AlertsFlow's Processed set and count
// toward recurring-noise thresholds.
func parseGrafanaWebhook(body []byte, source, deliveryID string, now time.Time) ([]supervisorflows.AlertsFeedMessage, error) {
	var payload grafanaWebhookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid JSON body: %w", err)
	}
	if payload.Alerts == nil {
		return nil, errors.New("missing alerts array")
	}
	if len(payload.Alerts) > maxWebhookAlerts {
		return nil, fmt.Errorf("too many alerts: %d exceeds limit of %d", len(payload.Alerts), maxWebhookAlerts)
	}

	ts := now.UTC().Format(time.RFC3339)
	topStatus := strings.ToLower(strings.TrimSpace(payload.Status))
	msgs := make([]supervisorflows.AlertsFeedMessage, 0, len(payload.Alerts))
	for i, a := range payload.Alerts {
		state := strings.ToLower(strings.TrimSpace(a.Status))
		if state == "" {
			state = topStatus
		}
		if state != "firing" && state != "resolved" {
			return nil, fmt.Errorf("alerts[%d]: invalid status %q (want firing or resolved)", i, state)
		}

		channel := firstNonEmpty(a.Labels["channel"], payload.CommonLabels["channel"])
		severity := firstNonEmpty(a.Labels["severity"], payload.CommonLabels["severity"])
		title := grafanaAlertTitle(a, payload, source)
		bodyText := grafanaAlertBody(a, payload)
		url := firstNonEmpty(a.GeneratorURL, a.PanelURL, a.DashboardURL, a.SilenceURL, payload.ExternalURL)

		msgs = append(msgs, supervisorflows.AlertsFeedMessage{
			ID:          "wh:" + deliveryID + ":" + strconv.Itoa(i),
			ChannelID:   channel,
			ChannelName: channel,
			Timestamp:   ts,
			Fingerprint: strings.TrimSpace(a.Fingerprint),
			Severity:    severity,
			State:       state,
			Title:       title,
			Body:        bodyText,
			URL:         url,
		})
	}
	return msgs, nil
}

func grafanaAlertTitle(a grafanaAlertObject, p grafanaWebhookPayload, source string) string {
	alertname := firstNonEmpty(a.Labels["alertname"], p.CommonLabels["alertname"])
	summary := firstNonEmpty(a.Annotations["summary"], p.CommonAnnotations["summary"])
	switch {
	case alertname != "" && summary != "":
		if strings.Contains(summary, alertname) {
			return summary
		}
		return alertname + ": " + summary
	case summary != "":
		return summary
	case alertname != "":
		return alertname
	default:
		return firstNonEmpty(p.Title, a.Fingerprint, source)
	}
}

func grafanaAlertBody(a grafanaAlertObject, p grafanaWebhookPayload) string {
	var parts []string
	if desc := firstNonEmpty(a.Annotations["description"], p.CommonAnnotations["description"]); desc != "" {
		parts = append(parts, desc)
	}
	if v := strings.TrimSpace(a.ValueString); v != "" {
		parts = append(parts, "values: "+v)
	}
	if s := strings.TrimSpace(a.StartsAt); s != "" && !isZeroRFC3339(s) {
		parts = append(parts, "startsAt: "+s)
	}
	if e := strings.TrimSpace(a.EndsAt); e != "" && !isZeroRFC3339(e) {
		parts = append(parts, "endsAt: "+e)
	}
	if kv := formatSortedPairs(a.Labels, nil); kv != "" {
		parts = append(parts, "labels: "+kv)
	}
	if kv := formatSortedPairs(a.Annotations, map[string]bool{"summary": true, "description": true}); kv != "" {
		parts = append(parts, "annotations: "+kv)
	}
	return strings.Join(parts, "\n")
}

func isZeroRFC3339(s string) bool {
	t, err := time.Parse(time.RFC3339, s)
	return err == nil && t.IsZero()
}

func formatSortedPairs(m map[string]string, skip map[string]bool) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if skip[k] || strings.TrimSpace(v) == "" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+strings.TrimSpace(m[k]))
	}
	return strings.Join(pairs, ", ")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// auditAlertWebhook records an alert.webhook row in hub_action_audit. Best
// effort: when no Store is configured or the write fails, it logs and returns
// without masking the HTTP response.
func (s *Server) auditAlertWebhook(r *http.Request, source, outcome, reason string, detail any) {
	if s.opts.Store == nil {
		return
	}
	err := s.audit(r.Context(), AuditEvent{
		Action:  actionAlertWebhook,
		Target:  source,
		Outcome: outcome,
		Reason:  reason,
		Detail:  detail,
	})
	if err != nil {
		s.log.Warn("audit of alert webhook failed", "source", source, "outcome", outcome, "err", err)
	}
}
