package extplugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// HTTPConfig configures an external-http watcher plugin adapter.
type HTTPConfig struct {
	Name       string
	Endpoint   string
	SecretFile string
	SecretEnv  string
	SecretRef  string
	SSRFGuard  bool
	Timeout    time.Duration
	HTTPClient *http.Client
}

// HTTPPlugin implements all seven watcher plugin interfaces by posting
// lotan.watcher.plugin.req/v1 to <Endpoint>/v1/lotan-watcher/<capability> and
// decoding lotan.watcher.plugin.resp/v1 (<= 64 KiB, DisallowUnknownFields).
type HTTPPlugin struct {
	name       string
	endpoint   string
	secretFile string
	secretEnv  string
	secretRef  string
	client     *http.Client
}

var (
	_ watcher.ProbePlugin       = (*HTTPPlugin)(nil)
	_ watcher.LogQueryPlugin    = (*HTTPPlugin)(nil)
	_ watcher.MetricQueryPlugin = (*HTTPPlugin)(nil)
	_ watcher.SilencePlugin     = (*HTTPPlugin)(nil)
	_ watcher.ChangeProvider    = (*HTTPPlugin)(nil)
	_ watcher.RemediationPlugin = (*HTTPPlugin)(nil)
	_ watcher.NotifierPlugin    = (*HTTPPlugin)(nil)
	_ watcher.RunnerOnlyPlugin  = (*HTTPPlugin)(nil)
)

// NewHTTPPlugin validates cfg and constructs an external-http plugin adapter.
func NewHTTPPlugin(cfg HTTPConfig) (*HTTPPlugin, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "external-http"
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("extplugin/http: endpoint is required")
	}
	setCount := 0
	if strings.TrimSpace(cfg.SecretFile) != "" {
		setCount++
	}
	if strings.TrimSpace(cfg.SecretEnv) != "" {
		setCount++
	}
	if strings.TrimSpace(cfg.SecretRef) != "" {
		setCount++
	}
	if setCount > 1 {
		return nil, errors.New("extplugin/http: set at most one of secret_file, secret_env, or secret_ref")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	hc := cfg.HTTPClient
	if hc == nil {
		if cfg.SSRFGuard {
			hc = watcher.NewSSRFGuardedHTTPClient(timeout)
		} else {
			hc = &http.Client{Timeout: timeout}
		}
	}
	return &HTTPPlugin{
		name:       name,
		endpoint:   endpoint,
		secretFile: strings.TrimSpace(cfg.SecretFile),
		secretEnv:  strings.TrimSpace(cfg.SecretEnv),
		secretRef:  strings.TrimSpace(cfg.SecretRef),
		client:     hc,
	}, nil
}

// Name implements watcher.Plugin.
func (p *HTTPPlugin) Name() string { return p.name }

// RunnerOnly implements watcher.RunnerOnlyPlugin. external-http is permitted on
// both hub (e.g. SSRF-guarded notifiers) and runners.
func (p *HTTPPlugin) RunnerOnly() bool { return false }

func (p *HTTPPlugin) resolveAuth(ctx context.Context, resolver watcher.SecretResolver) (string, []string, error) {
	secrets := watcher.KnownSecretsFrom(resolver)
	var tok string
	var err error
	switch {
	case p.secretFile != "":
		tok, err = watcher.ResolveFile(ctx, p.secretFile)
	case p.secretEnv != "":
		tok, err = watcher.ResolveEnv(ctx, p.secretEnv)
	case p.secretRef != "":
		if resolver == nil {
			return "", secrets, fmt.Errorf("extplugin/http: secret_ref %q requires a SecretResolver", p.secretRef)
		}
		tok, err = resolver.Resolve(ctx, p.secretRef)
	}
	if err != nil {
		return "", secrets, fmt.Errorf("extplugin/http: resolve auth: %w", err)
	}
	if tok != "" {
		secrets = append(secrets, tok)
	}
	return tok, secrets, nil
}

func (p *HTTPPlugin) call(ctx context.Context, capability string, req PluginRequest, resolver watcher.SecretResolver) (PluginResponse, int, []string, error) {
	req.Capability = capability
	body, err := encodeRequest(req)
	if err != nil {
		return PluginResponse{}, 0, nil, err
	}
	tok, secrets, err := p.resolveAuth(ctx, resolver)
	if err != nil {
		return PluginResponse{}, 0, secrets, err
	}

	targetURL := fmt.Sprintf("%s/v1/lotan-watcher/%s", p.endpoint, capability)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return PluginResponse{}, 0, secrets, fmt.Errorf("extplugin/http: build request: %s", watcher.ScrubError(err, secrets...))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if tok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		if errors.Is(err, watcher.ErrSSRFBlocked) {
			return PluginResponse{}, 0, secrets, fmt.Errorf("extplugin/http: %w", watcher.ErrSSRFBlocked)
		}
		return PluginResponse{}, 0, secrets, fmt.Errorf("extplugin/http: call %s: %s", capability, watcher.ScrubError(err, secrets...))
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, watcher.MaxEvidenceBytes+1))
	if err != nil {
		return PluginResponse{}, resp.StatusCode, secrets, fmt.Errorf("extplugin/http: read response: %s", watcher.ScrubError(err, secrets...))
	}
	if len(raw) > watcher.MaxEvidenceBytes {
		return PluginResponse{}, resp.StatusCode, secrets, fmt.Errorf("extplugin/http: response exceeds %d bytes", watcher.MaxEvidenceBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return PluginResponse{}, resp.StatusCode, secrets, fmt.Errorf("extplugin/http: HTTP %d: %s", resp.StatusCode, watcher.ScrubSummary(string(raw), secrets...))
	}
	parsed, err := decodeResponse(raw)
	if err != nil {
		return PluginResponse{}, resp.StatusCode, secrets, err
	}
	return parsed, resp.StatusCode, secrets, nil
}

// Probe implements watcher.ProbePlugin.
func (p *HTTPPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	resp, _, secrets, err := p.call(ctx, CapProbe, PluginRequest{
		Target: req.Target,
		Params: req.Params,
	}, req.Secrets)
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	return toProbeResult(resp, time.Since(start), secrets)
}

// QueryLogs implements watcher.LogQueryPlugin.
func (p *HTTPPlugin) QueryLogs(ctx context.Context, req watcher.LogQueryRequest) (watcher.LogQueryResult, error) {
	wire := PluginRequest{
		Query:  req.Query,
		Limit:  req.Limit,
		Params: req.Params,
	}
	if !req.Start.IsZero() {
		wire.Since = req.Start.UTC().Format(time.RFC3339)
	}
	if !req.End.IsZero() {
		wire.Until = req.End.UTC().Format(time.RFC3339)
	}
	resp, _, secrets, err := p.call(ctx, CapLogQuery, wire, req.Secrets)
	if err != nil {
		return watcher.LogQueryResult{}, err
	}
	return toLogQueryResult(resp, secrets)
}

// QueryMetrics implements watcher.MetricQueryPlugin.
func (p *HTTPPlugin) QueryMetrics(ctx context.Context, req watcher.MetricQueryRequest) (watcher.MetricQueryResult, error) {
	resp, _, secrets, err := p.call(ctx, CapMetricQuery, PluginRequest{
		Query:  req.Query,
		Params: req.Params,
	}, req.Secrets)
	if err != nil {
		return watcher.MetricQueryResult{}, err
	}
	return toMetricQueryResult(resp, secrets)
}

// QueryChanges implements watcher.ChangeProvider.
func (p *HTTPPlugin) QueryChanges(ctx context.Context, req watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
	wire := PluginRequest{
		Target:     req.Service,
		Namespaces: req.Namespaces,
		Params:     req.Params,
	}
	if !req.Since.IsZero() {
		wire.Since = req.Since.UTC().Format(time.RFC3339)
	}
	if !req.Until.IsZero() {
		wire.Until = req.Until.UTC().Format(time.RFC3339)
	}
	resp, _, secrets, err := p.call(ctx, CapChangeQuery, wire, req.Secrets)
	if err != nil {
		return watcher.ChangeQueryResult{}, err
	}
	return toChangeQueryResult(resp, secrets)
}

// CheckSilence implements watcher.SilencePlugin.
func (p *HTTPPlugin) CheckSilence(ctx context.Context, req watcher.SilenceQueryRequest) (watcher.SilenceResult, error) {
	resp, _, secrets, err := p.call(ctx, CapSilence, PluginRequest{
		Labels:    req.Labels,
		TagPrefix: req.TagPrefix,
		Params:    req.Params,
	}, req.Secrets)
	if err != nil {
		return watcher.SilenceResult{}, err
	}
	return toSilenceResult(resp, secrets)
}

// PreCheck implements watcher.RemediationPlugin.
func (p *HTTPPlugin) PreCheck(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePreCheck, req)
}

// Execute implements watcher.RemediationPlugin.
func (p *HTTPPlugin) Execute(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediateExecute, req)
}

// PostVerify implements watcher.RemediationPlugin.
func (p *HTTPPlugin) PostVerify(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePostVerify, req)
}

func (p *HTTPPlugin) remediatePhase(ctx context.Context, capName string, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	merged := mergeFixedAndValidated(req.FixedParams, validated)
	resp, _, secrets, err := p.call(ctx, capName, PluginRequest{
		Action:     req.Action,
		Target:     req.Target,
		IncidentID: req.IncidentID,
		ApprovalID: req.ApprovalID,
		Params:     merged,
	}, req.Secrets)
	if err != nil {
		return watcher.RemediationStepResult{}, err
	}
	return toRemediationStepResult(resp, secrets)
}

// Notify implements watcher.NotifierPlugin.
func (p *HTTPPlugin) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	ev := req.Event
	resp, code, secrets, err := p.call(ctx, CapNotify, PluginRequest{
		Params: req.Params,
		Event:  &ev,
	}, req.Secrets)
	if err != nil {
		return watcher.NotifyResult{StatusCode: code}, err
	}
	return toNotifyResult(resp, code, secrets)
}

func mergeFixedAndValidated(fixed, validated map[string]any) map[string]any {
	out := make(map[string]any, len(fixed)+len(validated))
	for k, v := range validated {
		out[k] = v
	}
	for k, v := range fixed {
		out[k] = v
	}
	return out
}
