package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

const (
	defaultLokiLimit = 100
	maxLokiLimit     = 1000
)

// LokiPlugin implements LogQueryPlugin against a Loki HTTP API
// (/loki/api/v1/query_range) with bounded line and byte caps.
type LokiPlugin struct {
	client *http.Client
}

var _ watcher.LogQueryPlugin = (*LokiPlugin)(nil)

// NewLokiPlugin constructs a LokiPlugin using client (or a default HTTP client
// if nil).
func NewLokiPlugin(client *http.Client) *LokiPlugin {
	if client == nil {
		client = defaultHTTPClient()
	}
	return &LokiPlugin{client: client}
}

// Name implements watcher.Plugin.
func (p *LokiPlugin) Name() string { return "loki" }

type lokiRangeResponse struct {
	Status string `json:"status"`
	Data   struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Stream map[string]string `json:"stream"`
			Values [][]string        `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

// QueryLogs implements watcher.LogQueryPlugin.
func (p *LokiPlugin) QueryLogs(ctx context.Context, req watcher.LogQueryRequest) (watcher.LogQueryResult, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	if endpoint == "" {
		endpoint = strings.TrimRight(paramString(req.Params, "endpoint"), "/")
	}
	if endpoint == "" {
		return watcher.LogQueryResult{}, errors.New("loki: endpoint is required")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = paramString(req.Params, "query")
	}
	if query == "" {
		return watcher.LogQueryResult{}, errors.New("loki: query is required")
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultLokiLimit
	}
	if limit > maxLokiLimit {
		limit = maxLokiLimit
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 || maxBytes > watcher.MaxEvidenceBytes {
		maxBytes = watcher.MaxEvidenceBytes
	}

	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.Params, "secret_ref"))
	if err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	qURL := endpoint
	if !strings.HasSuffix(qURL, "/loki/api/v1/query_range") {
		qURL += "/loki/api/v1/query_range"
	}
	u, err := url.Parse(qURL)
	if err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: invalid endpoint: %s", watcher.ScrubError(err, secrets...))
	}
	qs := u.Query()
	qs.Set("query", query)
	qs.Set("limit", strconv.Itoa(limit))
	qs.Set("direction", "backward")
	if !req.Start.IsZero() {
		qs.Set("start", strconv.FormatInt(req.Start.UnixNano(), 10))
	}
	if !req.End.IsZero() {
		qs.Set("end", strconv.FormatInt(req.End.UnixNano(), 10))
	}
	u.RawQuery = qs.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: build request: %s", watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Accept", "application/json")
	applyAuthHeader(httpReq, paramString(req.Params, "auth_header"), paramString(req.Params, "auth_scheme"), secret)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: request failed: %s", watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()

	body, bodyTrunc, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: read response: %s", watcher.ScrubError(err, secrets...))
	}
	if resp.StatusCode != http.StatusOK {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: HTTP %d: %s", resp.StatusCode, watcher.ScrubSummary(string(body), secrets...))
	}

	var apiResp lokiRangeResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: decode response: %w", err)
	}
	if apiResp.Status != "success" {
		return watcher.LogQueryResult{}, fmt.Errorf("loki: unexpected status %q", apiResp.Status)
	}

	var entries []watcher.LogEntry
	totalBytes := 0
	truncated := bodyTrunc

	for _, stream := range apiResp.Data.Result {
		for _, pair := range stream.Values {
			if len(pair) < 2 {
				continue
			}
			if len(entries) >= limit {
				truncated = true
				break
			}
			var ts time.Time
			if ns, parseErr := strconv.ParseInt(pair[0], 10, 64); parseErr == nil {
				ts = time.Unix(0, ns).UTC()
			}
			line := watcher.ScrubText(pair[1], secrets...)
			if totalBytes+len(line) > maxBytes {
				remaining := maxBytes - totalBytes
				if remaining > 0 {
					line = watcher.TruncateUTF8(line, remaining)
					entries = append(entries, watcher.LogEntry{
						Timestamp: ts,
						Line:      line,
						Labels:    stream.Stream,
					})
				}
				truncated = true
				break
			}
			totalBytes += len(line)
			entries = append(entries, watcher.LogEntry{
				Timestamp: ts,
				Line:      line,
				Labels:    stream.Stream,
			})
		}
		if truncated {
			break
		}
	}

	ev, evTrunc := watcher.ScrubEvidence(map[string]any{
		"query":     query,
		"count":     len(entries),
		"truncated": truncated,
		"entries":   entries,
	}, secrets...)
	return watcher.LogQueryResult{
		Entries:      entries,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("loki returned %d log line(s)", len(entries)), secrets...),
		EvidenceJSON: ev,
		Truncated:    truncated || evTrunc,
	}, nil
}
