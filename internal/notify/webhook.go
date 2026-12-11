package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// payload is the shachar.notify/v1 document.
type payload struct {
	Schema      string `json:"schema"`
	Kind        string `json:"kind"`
	Repo        string `json:"repo,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	BeadID      string `json:"bead_id,omitempty"`
	ExternalRef string `json:"external_ref,omitempty"`
	Title       string `json:"title"`
	Summary     string `json:"summary,omitempty"`
	URL         string `json:"url,omitempty"`
	Timestamp   string `json:"timestamp"`
}

func newPayload(e Event) payload {
	return payload{
		Schema: Schema, Kind: e.Kind, Repo: e.Repo, RunID: e.RunID, BeadID: e.BeadID,
		ExternalRef: e.ExternalRef, Title: e.Title, Summary: e.Summary, URL: e.URL,
		Timestamp: e.Timestamp.UTC().Format(time.RFC3339),
	}
}

func (d *Dispatcher) command(ctx context.Context, event Event) error {
	body, err := json.Marshal(newPayload(event))
	if err != nil {
		return err
	}
	return d.run(ctx, append([]string(nil), d.cfg.Command...), append(body, '\n'))
}

// webhookURL resolves the destination: the environment variable when it names
// a non-empty value (preferred, so the secret stays out of config files), else
// the configured URL.
func (d *Dispatcher) webhookURL() string {
	if d.cfg.WebhookURLEnv != "" {
		if v := strings.TrimSpace(d.getenv(d.cfg.WebhookURLEnv)); v != "" {
			return v
		}
	}
	return d.cfg.WebhookURL
}

// allowedWebhookURL accepts https, or http to a loopback host, with no user info.
func allowedWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	return false
}

func (d *Dispatcher) webhook(ctx context.Context, event Event) error {
	target := d.webhookURL()
	if target == "" {
		return deliveryError("no URL")
	}
	if !allowedWebhookURL(target) {
		return deliveryError("URL must be https or loopback http")
	}
	body, err := d.webhookBody(event)
	if err != nil {
		return deliveryError("could not encode")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return deliveryError("bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		// err is an *url.Error holding the URL; reason() never prints it.
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return deliveryError(fmt.Sprintf("HTTP status %d", resp.StatusCode))
	}
	return nil
}

func (d *Dispatcher) webhookBody(e Event) ([]byte, error) {
	switch d.cfg.WebhookFormat {
	case "slack":
		return json.Marshal(map[string]string{"text": slackText(e)})
	case "teams":
		card := map[string]any{
			"@type":    "MessageCard",
			"@context": "https://schema.org/extensions",
			"summary":  e.Title,
			"title":    e.Title,
			"text":     plainText(e),
		}
		return json.Marshal(card)
	}
	return json.Marshal(newPayload(e))
}

func plainText(e Event) string {
	parts := []string{}
	for _, p := range []string{e.Summary, e.URL} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "\n")
}

var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// slackText escapes the characters Slack treats as control syntax, so event
// text cannot forge mentions or links.
func slackText(e Event) string {
	text := "*" + slackEscaper.Replace(e.Title) + "*"
	if e.Summary != "" {
		text += "\n" + slackEscaper.Replace(e.Summary)
	}
	if e.URL != "" {
		text += "\n" + slackEscaper.Replace(e.URL)
	}
	return text
}
