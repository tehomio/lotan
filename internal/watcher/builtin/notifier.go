package builtin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

const defaultNotifierTimeout = 10 * time.Second

// DiscordNotifier implements watcher.NotifierPlugin for Discord webhooks using
// an SSRF-guarded HTTP client by default.
type DiscordNotifier struct {
	client *http.Client
}

var _ watcher.NotifierPlugin = (*DiscordNotifier)(nil)

// NewDiscordNotifier builds a DiscordNotifier. When client is nil, an
// SSRF-guarded HTTP client (watcher.NewSSRFGuardedHTTPClient) is used.
func NewDiscordNotifier(client *http.Client) *DiscordNotifier {
	if client == nil {
		client = watcher.NewSSRFGuardedHTTPClient(defaultNotifierTimeout)
	}
	return &DiscordNotifier{client: client}
}

// Name implements watcher.Plugin.
func (n *DiscordNotifier) Name() string { return "discord" }

// Notify implements watcher.NotifierPlugin.
func (n *DiscordNotifier) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	webhookURL, secrets, err := resolveWebhookURL(ctx, req)
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("discord notifier: %w", err)
	}

	title := watcher.ScrubSummary(req.Event.Title, secrets...)
	desc := watcher.ScrubSummary(req.Event.Summary, secrets...)
	embed := map[string]any{
		"title":       title,
		"description": desc,
		"color":       discordSeverityColor(req.Event.Severity),
	}
	if !req.Event.OccurredAt.IsZero() {
		embed["timestamp"] = req.Event.OccurredAt.UTC().Format(time.RFC3339)
	}
	if fields := buildEmbedFields(req.Event, secrets); len(fields) > 0 {
		embed["fields"] = fields
	}
	payload := map[string]any{
		"content": watcher.ScrubSummary(fmt.Sprintf("[%s] %s", strings.ToUpper(string(req.Event.Severity)), title), secrets...),
		"embeds":  []any{embed},
	}

	return postNotifierPayload(ctx, n.client, "discord", webhookURL, payload, "", "", secrets)
}

// SlackNotifier implements watcher.NotifierPlugin for Slack incoming webhooks
// using an SSRF-guarded HTTP client by default.
type SlackNotifier struct {
	client *http.Client
}

var _ watcher.NotifierPlugin = (*SlackNotifier)(nil)

// NewSlackNotifier builds a SlackNotifier. When client is nil, an SSRF-guarded
// HTTP client is used.
func NewSlackNotifier(client *http.Client) *SlackNotifier {
	if client == nil {
		client = watcher.NewSSRFGuardedHTTPClient(defaultNotifierTimeout)
	}
	return &SlackNotifier{client: client}
}

// Name implements watcher.Plugin.
func (n *SlackNotifier) Name() string { return "slack" }

// Notify implements watcher.NotifierPlugin.
func (n *SlackNotifier) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	webhookURL, secrets, err := resolveWebhookURL(ctx, req)
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("slack notifier: %w", err)
	}

	title := watcher.ScrubSummary(req.Event.Title, secrets...)
	desc := watcher.ScrubSummary(req.Event.Summary, secrets...)
	attachment := map[string]any{
		"color": slackSeverityColor(req.Event.Severity),
		"title": title,
		"text":  desc,
	}
	if fields := buildSlackFields(req.Event, secrets); len(fields) > 0 {
		attachment["fields"] = fields
	}
	payload := map[string]any{
		"text":        watcher.ScrubSummary(fmt.Sprintf("[%s] %s", strings.ToUpper(string(req.Event.Severity)), title), secrets...),
		"attachments": []any{attachment},
	}

	return postNotifierPayload(ctx, n.client, "slack", webhookURL, payload, "", "", secrets)
}

// WebhookNotifier implements watcher.NotifierPlugin for generic JSON webhooks
// with optional HMAC-SHA256 request signing and an SSRF-guarded HTTP client by
// default.
type WebhookNotifier struct {
	client *http.Client
}

var _ watcher.NotifierPlugin = (*WebhookNotifier)(nil)

// NewWebhookNotifier builds a WebhookNotifier. When client is nil, an
// SSRF-guarded HTTP client is used.
func NewWebhookNotifier(client *http.Client) *WebhookNotifier {
	if client == nil {
		client = watcher.NewSSRFGuardedHTTPClient(defaultNotifierTimeout)
	}
	return &WebhookNotifier{client: client}
}

// Name implements watcher.Plugin.
func (n *WebhookNotifier) Name() string { return "webhook" }

// Notify implements watcher.NotifierPlugin.
func (n *WebhookNotifier) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	webhookURL, secrets, err := resolveWebhookURL(ctx, req)
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("webhook notifier: %w", err)
	}

	hmacSecret, err := resolveOptionalSecret(ctx, req, "hmac_secret_ref", "hmac_secret_file", "hmac_secret_env")
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("webhook notifier: %w", err)
	}
	if hmacSecret != "" {
		secrets = append(secrets, hmacSecret)
	}
	hmacHeader := paramString(req.Params, "hmac_header")
	if hmacHeader == "" {
		hmacHeader = "X-Lotan-Signature-256"
	}

	scrubbedEvent := req.Event
	scrubbedEvent.Title = watcher.ScrubSummary(req.Event.Title, secrets...)
	scrubbedEvent.Summary = watcher.ScrubSummary(req.Event.Summary, secrets...)
	if len(req.Event.Fields) > 0 {
		scrubbedEvent.Fields = make(map[string]string, len(req.Event.Fields))
		for k, v := range req.Event.Fields {
			scrubbedEvent.Fields[watcher.ScrubText(k, secrets...)] = watcher.ScrubText(v, secrets...)
		}
	}

	return postNotifierPayload(ctx, n.client, "webhook", webhookURL, scrubbedEvent, hmacHeader, hmacSecret, secrets)
}

func postNotifierPayload(ctx context.Context, client *http.Client, kind, webhookURL string, payload any, hmacHeader, hmacSecret string, secrets []string) (watcher.NotifyResult, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("%s notifier: marshal payload: %w", kind, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return watcher.NotifyResult{}, fmt.Errorf("%s notifier: build request: %s", kind, watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "lotan-watcher")
	if hmacSecret != "" {
		mac := hmac.New(sha256.New, []byte(hmacSecret))
		mac.Write(bodyBytes)
		httpReq.Header.Set(hmacHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		if errors.Is(err, watcher.ErrSSRFBlocked) {
			return watcher.NotifyResult{
				Delivered: false,
				Summary:   "blocked by SSRF guard",
			}, fmt.Errorf("%s notifier: %w", kind, watcher.ErrSSRFBlocked)
		}
		return watcher.NotifyResult{
			Delivered: false,
			Summary:   watcher.ScrubSummary(fmt.Sprintf("%s delivery failed: %v", kind, err), secrets...),
		}, fmt.Errorf("%s notifier: %s", kind, watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _, _ := readBodyCapped(resp.Body, 4096)
	delivered := resp.StatusCode >= 200 && resp.StatusCode < 300
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"notifier":    kind,
		"status_code": resp.StatusCode,
		"delivered":   delivered,
		"response":    string(respBody),
	}, secrets...)
	if !delivered {
		return watcher.NotifyResult{
			Delivered:    false,
			StatusCode:   resp.StatusCode,
			Summary:      watcher.ScrubSummary(fmt.Sprintf("%s webhook returned HTTP %d", kind, resp.StatusCode), secrets...),
			EvidenceJSON: ev,
			Truncated:    trunc,
		}, fmt.Errorf("%s notifier: HTTP %d", kind, resp.StatusCode)
	}
	return watcher.NotifyResult{
		Delivered:    true,
		StatusCode:   resp.StatusCode,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("%s notification delivered (HTTP %d)", kind, resp.StatusCode), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc,
	}, nil
}

func resolveWebhookURL(ctx context.Context, req watcher.NotifyRequest) (string, []string, error) {
	secrets := watcher.KnownSecretsFrom(req.Secrets)
	val, err := resolveOptionalSecret(ctx, req, "secret_ref", "webhook_url_file", "webhook_url_env")
	if err != nil {
		return "", secrets, err
	}
	if val == "" {
		val = paramString(req.Params, "webhook_url")
	}
	if val == "" {
		val = paramString(req.Params, "url")
	}
	if val == "" {
		return "", secrets, errors.New("webhook_url, webhook_url_file, webhook_url_env, or secret_ref is required")
	}
	secrets = append(secrets, val)
	return val, secrets, nil
}

func resolveOptionalSecret(ctx context.Context, req watcher.NotifyRequest, refKey, fileKey, envKey string) (string, error) {
	ref := paramString(req.Params, refKey)
	file := paramString(req.Params, fileKey)
	env := paramString(req.Params, envKey)
	setCount := 0
	if ref != "" {
		setCount++
	}
	if file != "" {
		setCount++
	}
	if env != "" {
		setCount++
	}
	if setCount > 1 {
		return "", fmt.Errorf("conflicting secret sources (%s/%s/%s)", refKey, fileKey, envKey)
	}
	switch {
	case ref != "":
		return resolveSecret(ctx, req.Secrets, ref)
	case file != "":
		return watcher.ResolveFile(ctx, file)
	case env != "":
		return watcher.ResolveEnv(ctx, env)
	default:
		return "", nil
	}
}

func discordSeverityColor(sev watcher.Severity) int {
	switch sev {
	case watcher.SeveritySev1:
		return 0xD93025 // red
	case watcher.SeveritySev2:
		return 0xF29900 // orange
	case watcher.SeveritySev3:
		return 0xFABB05 // yellow
	default:
		return 0x1A73E8 // blue
	}
}

func slackSeverityColor(sev watcher.Severity) string {
	switch sev {
	case watcher.SeveritySev1:
		return "danger"
	case watcher.SeveritySev2:
		return "warning"
	default:
		return "#1A73E8"
	}
}

func buildEmbedFields(ev watcher.NotificationEvent, secrets []string) []map[string]any {
	var fields []map[string]any
	add := func(name, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		fields = append(fields, map[string]any{
			"name":   name,
			"value":  watcher.ScrubText(val, secrets...),
			"inline": true,
		})
	}
	add("Event", ev.EventKind)
	add("Repo", ev.Repo)
	add("Service", ev.Service)
	add("Incident", ev.IncidentID)
	add("Approval", ev.ApprovalID)
	add("Runbook", ev.RunbookRef)
	keys := make([]string, 0, len(ev.Fields))
	for k := range ev.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k, ev.Fields[k])
	}
	return fields
}

func buildSlackFields(ev watcher.NotificationEvent, secrets []string) []map[string]any {
	raw := buildEmbedFields(ev, secrets)
	out := make([]map[string]any, 0, len(raw))
	for _, f := range raw {
		out = append(out, map[string]any{
			"title": f["name"],
			"value": f["value"],
			"short": true,
		})
	}
	return out
}
