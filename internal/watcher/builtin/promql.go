package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// PromQLPlugin queries a Prometheus or Mimir instant-query endpoint and
// evaluates threshold conditions (including predict_linear capacity-runway
// forecasts) as a ProbePlugin.
type PromQLPlugin struct {
	client *http.Client
}

var (
	_ watcher.MetricQueryPlugin = (*PromQLPlugin)(nil)
	_ watcher.ProbePlugin       = (*PromQLPlugin)(nil)
)

// NewPromQLPlugin constructs a PromQLPlugin using client (or a default HTTP
// client if nil).
func NewPromQLPlugin(client *http.Client) *PromQLPlugin {
	if client == nil {
		client = defaultHTTPClient()
	}
	return &PromQLPlugin{client: client}
}

// Name implements watcher.Plugin.
func (p *PromQLPlugin) Name() string { return "promql" }

type promAPIResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType,omitempty"`
	Error     string `json:"error,omitempty"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type promVectorSample struct {
	Metric map[string]string `json:"metric"`
	Value  []json.RawMessage `json:"value"`
}

// QueryMetrics implements watcher.MetricQueryPlugin.
func (p *PromQLPlugin) QueryMetrics(ctx context.Context, req watcher.MetricQueryRequest) (watcher.MetricQueryResult, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	if endpoint == "" {
		endpoint = strings.TrimRight(paramString(req.Params, "endpoint"), "/")
	}
	if endpoint == "" {
		return watcher.MetricQueryResult{}, errors.New("promql: endpoint is required")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = paramString(req.Params, "query")
	}
	if query == "" {
		return watcher.MetricQueryResult{}, errors.New("promql: query is required")
	}

	secret, err := resolveSecret(ctx, req.Secrets, paramString(req.Params, "secret_ref"))
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: %w", err)
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets, secret)

	qURL := endpoint
	if !strings.HasSuffix(qURL, "/api/v1/query") {
		qURL += "/api/v1/query"
	}
	u, err := url.Parse(qURL)
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: invalid endpoint: %s", watcher.ScrubError(err, secrets...))
	}
	qs := u.Query()
	qs.Set("query", query)
	if !req.Time.IsZero() {
		qs.Set("time", strconv.FormatFloat(float64(req.Time.UnixNano())/1e9, 'f', -1, 64))
	}
	u.RawQuery = qs.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: build request: %s", watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Accept", "application/json")
	applyAuthHeader(httpReq, paramString(req.Params, "auth_header"), paramString(req.Params, "auth_scheme"), secret)

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: request failed: %s", watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()

	body, bodyTrunc, err := readBodyCapped(resp.Body, maxHTTPBodyBytes)
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: read response: %s", watcher.ScrubError(err, secrets...))
	}
	if resp.StatusCode != http.StatusOK {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: HTTP %d: %s", resp.StatusCode, watcher.ScrubSummary(string(body), secrets...))
	}

	var apiResp promAPIResponse
	if err := json.Unmarshal(body, &apiResp); err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: decode response: %w", err)
	}
	if apiResp.Status != "success" {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: query error (%s): %s", apiResp.ErrorType, watcher.ScrubSummary(apiResp.Error, secrets...))
	}

	samples, err := parsePromSamples(apiResp.Data.ResultType, apiResp.Data.Result)
	if err != nil {
		return watcher.MetricQueryResult{}, fmt.Errorf("promql: %w", err)
	}
	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"query":        query,
		"result_type":  apiResp.Data.ResultType,
		"sample_count": len(samples),
		"samples":      samples,
	}, secrets...)
	return watcher.MetricQueryResult{
		Samples:      samples,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("promql returned %d sample(s)", len(samples)), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc || bodyTrunc,
	}, nil
}

// Probe implements watcher.ProbePlugin by running a PromQL instant query and
// comparing sample values against threshold using operator (lt|lte|gt|gte|eq|ne).
func (p *PromQLPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	query := paramString(req.Params, "query")
	op := strings.ToLower(paramString(req.Params, "operator"))
	threshold, hasThreshold, err := paramFloat(req.Params, "threshold")
	if err != nil {
		return watcher.ProbeResult{}, fmt.Errorf("promql probe: %w", err)
	}
	if !hasThreshold {
		return watcher.ProbeResult{}, errors.New("promql probe: threshold is required")
	}
	if !isValidPromOp(op) {
		return watcher.ProbeResult{}, fmt.Errorf("promql probe: unsupported operator %q", op)
	}

	mqRes, err := p.QueryMetrics(ctx, watcher.MetricQueryRequest{
		Endpoint: req.Endpoint,
		Query:    query,
		Params:   req.Params,
		Secrets:  req.Secrets,
	})
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	secrets := watcher.KnownSecretsFrom(req.Secrets)

	failOnEmpty := paramBool(req.Params, "fail_on_empty", false)
	if len(mqRes.Samples) == 0 {
		st := watcher.StatusOK
		msg := "promql returned 0 samples"
		if failOnEmpty {
			st = watcher.StatusFailing
			msg = "promql returned 0 samples (fail_on_empty=true)"
		}
		return watcher.ProbeResult{
			Status:       st,
			Summary:      watcher.ScrubSummary(msg, secrets...),
			EvidenceJSON: mqRes.EvidenceJSON,
			Truncated:    mqRes.Truncated,
			Duration:     time.Since(start),
		}, nil
	}

	var breaches []watcher.MetricSample
	for _, s := range mqRes.Samples {
		if comparePromOp(s.Value, op, threshold) {
			breaches = append(breaches, s)
		}
	}

	if len(breaches) > 0 {
		ev, trunc := watcher.ScrubEvidence(map[string]any{
			"query":     query,
			"operator":  op,
			"threshold": threshold,
			"breaches":  breaches,
		}, secrets...)
		return watcher.ProbeResult{
			Status:          watcher.StatusFailing,
			Summary:         watcher.ScrubSummary(fmt.Sprintf("promql threshold breached: value %g %s %g (%d series)", breaches[0].Value, op, threshold, len(breaches)), secrets...),
			FingerprintHint: fmt.Sprintf("promql-%s-%g", op, threshold),
			EvidenceJSON:    ev,
			Truncated:       trunc || mqRes.Truncated,
			Duration:        time.Since(start),
		}, nil
	}

	ev, trunc := watcher.ScrubEvidence(map[string]any{
		"query":     query,
		"operator":  op,
		"threshold": threshold,
		"value":     mqRes.Samples[0].Value,
		"samples":   len(mqRes.Samples),
	}, secrets...)
	return watcher.ProbeResult{
		Status:       watcher.StatusOK,
		Summary:      watcher.ScrubSummary(fmt.Sprintf("promql OK: value %g (condition %s %g not met)", mqRes.Samples[0].Value, op, threshold), secrets...),
		EvidenceJSON: ev,
		Truncated:    trunc || mqRes.Truncated,
		Duration:     time.Since(start),
	}, nil
}

func parsePromSamples(resultType string, raw json.RawMessage) ([]watcher.MetricSample, error) {
	switch resultType {
	case "vector":
		var vec []promVectorSample
		if err := json.Unmarshal(raw, &vec); err != nil {
			return nil, fmt.Errorf("decode vector result: %w", err)
		}
		out := make([]watcher.MetricSample, 0, len(vec))
		for _, item := range vec {
			ts, val, err := parsePromPair(item.Value)
			if err != nil {
				return nil, err
			}
			out = append(out, watcher.MetricSample{
				Labels:    item.Metric,
				Value:     val,
				Timestamp: ts,
			})
		}
		return out, nil
	case "scalar":
		var pair []json.RawMessage
		if err := json.Unmarshal(raw, &pair); err != nil {
			return nil, fmt.Errorf("decode scalar result: %w", err)
		}
		ts, val, err := parsePromPair(pair)
		if err != nil {
			return nil, err
		}
		return []watcher.MetricSample{{Value: val, Timestamp: ts}}, nil
	default:
		return nil, fmt.Errorf("unsupported resultType %q", resultType)
	}
}

func parsePromPair(pair []json.RawMessage) (time.Time, float64, error) {
	if len(pair) != 2 {
		return time.Time{}, 0, errors.New("invalid sample [timestamp, value] tuple")
	}
	var tsSec float64
	if err := json.Unmarshal(pair[0], &tsSec); err != nil {
		return time.Time{}, 0, fmt.Errorf("decode sample timestamp: %w", err)
	}
	var valStr string
	if err := json.Unmarshal(pair[1], &valStr); err != nil {
		return time.Time{}, 0, fmt.Errorf("decode sample value: %w", err)
	}
	val, err := strconv.ParseFloat(valStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return time.Time{}, 0, fmt.Errorf("invalid float sample value %q", valStr)
	}
	sec, frac := math.Modf(tsSec)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), val, nil
}

func isValidPromOp(op string) bool {
	switch op {
	case "lt", "lte", "gt", "gte", "eq", "ne":
		return true
	default:
		return false
	}
}

func comparePromOp(v float64, op string, threshold float64) bool {
	switch op {
	case "lt":
		return v < threshold
	case "lte":
		return v <= threshold
	case "gt":
		return v > threshold
	case "gte":
		return v >= threshold
	case "eq":
		return v == threshold
	case "ne":
		return v != threshold
	default:
		return false
	}
}
