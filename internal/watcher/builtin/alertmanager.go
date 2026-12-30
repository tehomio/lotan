package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// AlertmanagerPlugin implements SilencePlugin against an Alertmanager or
// Grafana Alertmanager /api/v2/silences endpoint.
type AlertmanagerPlugin struct {
	client *http.Client
}

var _ watcher.SilencePlugin = (*AlertmanagerPlugin)(nil)

// NewAlertmanagerPlugin constructs an AlertmanagerPlugin using client (or a
// default HTTP client if nil).
func NewAlertmanagerPlugin(client *http.Client) *AlertmanagerPlugin {
	if client == nil {
		client = defaultHTTPClient()
	}
	return &AlertmanagerPlugin{client: client}
}

// Name implements watcher.Plugin.
func (p *AlertmanagerPlugin) Name() string { return "alertmanager" }

type amSilence struct {
	ID        string    `json:"id"`
	Comment   string    `json:"comment"`
	CreatedBy string    `json:"createdBy"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	Status    struct {
		State string `json:"state"`
	} `json:"status"`
	Matchers []amMatcher `json:"matchers"`
}

type amMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual *bool  `json:"isEqual,omitempty"`
}

// CheckSilence implements watcher.SilencePlugin.
func (p *AlertmanagerPlugin) CheckSilence(ctx context.Context, req watcher.SilenceQueryRequest) (watcher.SilenceResult, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	if endpoint == "" {
		endpoint = strings.TrimRight(paramString(req.Params, "endpoint"), "/")
	}
	if endpoint == "" {
		return watcher.SilenceResult{}, errors.New("alertmanager: endpoint is required")
	}
	if !strings.HasSuffix(endpoint, "/silences") {
		endpoint += "/api/v2/silences"
	}

	tagPrefix := strings.TrimSpace(req.TagPrefix)
	if tagPrefix == "" {
		tagPrefix = paramString(req.Params, "tag_prefix")
	}

	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.Params, "secret_ref"))
	if err != nil {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: build request: %s", watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Accept", "application/json")
	applyAuthHeader(httpReq, paramString(req.Params, "auth_header"), paramString(req.Params, "auth_scheme"), secret)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: request failed: %s", watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()

	body, bodyTrunc, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: read response: %s", watcher.ScrubError(err, secrets...))
	}
	if resp.StatusCode != http.StatusOK {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: HTTP %d: %s", resp.StatusCode, watcher.ScrubSummary(string(body), secrets...))
	}

	var silences []amSilence
	if err := json.Unmarshal(body, &silences); err != nil {
		return watcher.SilenceResult{}, fmt.Errorf("alertmanager: decode silences: %w", err)
	}

	var matches []watcher.SilenceMatch
	for _, s := range silences {
		if !strings.EqualFold(s.Status.State, "active") {
			continue
		}
		if tagPrefix != "" && !strings.HasPrefix(strings.TrimSpace(s.Comment), tagPrefix) {
			continue
		}
		if len(req.Labels) > 0 && !matchAlertmanagerLabels(s.Matchers, req.Labels) {
			continue
		}
		mm := make(map[string]string, len(s.Matchers))
		for _, m := range s.Matchers {
			mm[m.Name] = m.Value
		}
		matches = append(matches, watcher.SilenceMatch{
			ID:        s.ID,
			Comment:   watcher.ScrubText(s.Comment, secrets...),
			CreatedBy: watcher.ScrubText(s.CreatedBy, secrets...),
			StartsAt:  s.StartsAt.UTC(),
			EndsAt:    s.EndsAt.UTC(),
			Matchers:  mm,
		})
	}

	silenced := len(matches) > 0
	reason := ""
	summary := "no active matching silences"
	if silenced {
		reason = watcher.ScrubSummary(fmt.Sprintf("%s (%s)", matches[0].Comment, matches[0].ID), secrets...)
		summary = watcher.ScrubSummary(fmt.Sprintf("suppressed by %d active silence(s): %s", len(matches), matches[0].Comment), secrets...)
	}
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"silenced": silenced,
		"matches":  matches,
	}, secrets...)
	return watcher.SilenceResult{
		Silenced:     silenced,
		Reason:       reason,
		Matches:      matches,
		Summary:      summary,
		EvidenceJSON: ev,
		Truncated:    trunc || bodyTrunc,
	}, nil
}

func matchAlertmanagerLabels(matchers []amMatcher, labels map[string]string) bool {
	for _, m := range matchers {
		val := labels[m.Name]
		isEqual := true
		if m.IsEqual != nil {
			isEqual = *m.IsEqual
		}
		var matched bool
		if m.IsRegex {
			re, err := regexp.Compile("^(?:" + m.Value + ")$")
			if err != nil {
				return false
			}
			matched = re.MatchString(val)
		} else {
			matched = val == m.Value
		}
		if isEqual && !matched {
			return false
		}
		if !isEqual && matched {
			return false
		}
	}
	return true
}
