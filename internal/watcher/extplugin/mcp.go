package extplugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// MCPCaller invokes a named tool on a configured runner-local MCP server and
// returns its raw text or JSON output.
type MCPCaller interface {
	CallTool(ctx context.Context, server, tool string, args map[string]any) (string, error)
}

// MCPConfig configures a runner-only external-mcp watcher plugin adapter.
type MCPConfig struct {
	Name         string
	Server       string
	DefaultTool  string
	AllowedTools []string
	Caller       MCPCaller
}

// MCPPlugin implements watcher plugin capabilities by invoking an allowlisted
// MCP tool on a runner/worker and scrubbing + framing its output in
// <untrusted-flow-data>. It is strictly runner-only (RunnerOnly() == true).
type MCPPlugin struct {
	name         string
	server       string
	defaultTool  string
	allowedTools map[string]struct{}
	caller       MCPCaller
}

var (
	_ watcher.ProbePlugin       = (*MCPPlugin)(nil)
	_ watcher.LogQueryPlugin    = (*MCPPlugin)(nil)
	_ watcher.MetricQueryPlugin = (*MCPPlugin)(nil)
	_ watcher.SilencePlugin     = (*MCPPlugin)(nil)
	_ watcher.ChangeProvider    = (*MCPPlugin)(nil)
	_ watcher.RemediationPlugin = (*MCPPlugin)(nil)
	_ watcher.NotifierPlugin    = (*MCPPlugin)(nil)
	_ watcher.RunnerOnlyPlugin  = (*MCPPlugin)(nil)
)

// NewMCPPlugin validates cfg and constructs a runner-only external-mcp plugin.
func NewMCPPlugin(cfg MCPConfig) (*MCPPlugin, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "external-mcp"
	}
	server := strings.TrimSpace(cfg.Server)
	if server == "" {
		return nil, errors.New("extplugin/mcp: server is required")
	}
	if cfg.Caller == nil {
		return nil, errors.New("extplugin/mcp: caller is required")
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedTools))
	for _, t := range cfg.AllowedTools {
		t = strings.TrimSpace(t)
		if t != "" {
			allowed[t] = struct{}{}
		}
	}
	defaultTool := strings.TrimSpace(cfg.DefaultTool)
	if len(allowed) == 0 {
		if defaultTool == "" {
			return nil, errors.New("extplugin/mcp: at least one allowed tool is required")
		}
		allowed[defaultTool] = struct{}{}
	} else if defaultTool != "" {
		if _, ok := allowed[defaultTool]; !ok {
			return nil, fmt.Errorf("extplugin/mcp: default_tool %q is not in allowed_tools", defaultTool)
		}
	}
	return &MCPPlugin{
		name:         name,
		server:       server,
		defaultTool:  defaultTool,
		allowedTools: allowed,
		caller:       cfg.Caller,
	}, nil
}

// Name implements watcher.Plugin.
func (p *MCPPlugin) Name() string { return p.name }

// RunnerOnly implements watcher.RunnerOnlyPlugin. external-mcp MUST never run
// on lotan-server.
func (p *MCPPlugin) RunnerOnly() bool { return true }

func (p *MCPPlugin) resolveTool(params map[string]any) (string, error) {
	tool := p.defaultTool
	if raw, ok := params["tool"].(string); ok && strings.TrimSpace(raw) != "" {
		tool = strings.TrimSpace(raw)
	}
	if tool == "" {
		return "", errors.New("extplugin/mcp: tool is required")
	}
	if _, ok := p.allowedTools[tool]; !ok {
		return "", fmt.Errorf("extplugin/mcp: tool %q is not in allowed_tools", tool)
	}
	return tool, nil
}

func (p *MCPPlugin) invoke(ctx context.Context, capability string, params map[string]any, resolver watcher.SecretResolver) (framed string, evJSON string, truncated bool, rawResp *PluginResponse, secrets []string, err error) {
	tool, err := p.resolveTool(params)
	if err != nil {
		return "", "", false, nil, nil, err
	}
	secrets = watcher.KnownSecretsFrom(resolver)

	args := make(map[string]any, len(params))
	for k, v := range params {
		if k == "tool" {
			continue
		}
		args[k] = v
	}

	out, err := p.caller.CallTool(ctx, p.server, tool, args)
	if err != nil {
		return "", "", false, nil, secrets, fmt.Errorf("extplugin/mcp: call %s/%s: %s", p.server, tool, watcher.ScrubError(err, secrets...))
	}

	// If the tool returned a structured lotan.watcher.plugin.resp/v1 payload, parse it.
	var parsed PluginResponse
	if len(out) <= watcher.MaxEvidenceBytes {
		if dec, decErr := decodeResponse([]byte(out)); decErr == nil {
			parsed = dec
			rawResp = &parsed
		}
	}

	var dataForFrame any = map[string]any{
		"server":     p.server,
		"tool":       tool,
		"capability": capability,
		"output":     out,
	}
	if rawResp != nil {
		dataForFrame = map[string]any{
			"server":     p.server,
			"tool":       tool,
			"capability": capability,
			"response":   rawResp,
		}
	}

	framed, trunc, err := watcher.FrameUntrustedData(fmt.Sprintf("MCP tool %s/%s (%s)", p.server, tool, capability), dataForFrame, secrets...)
	if err != nil {
		return "", "", trunc, rawResp, secrets, err
	}
	evJSON, evTrunc := watcher.ScrubEvidence(map[string]any{
		"server": p.server,
		"tool":   tool,
		"framed": framed,
	}, secrets...)
	return framed, evJSON, trunc || evTrunc, rawResp, secrets, nil
}

// Probe implements watcher.ProbePlugin.
func (p *MCPPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapProbe, req.Params, req.Secrets)
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	if parsed != nil {
		res, err := toProbeResult(*parsed, time.Since(start), secrets)
		if err != nil {
			return watcher.ProbeResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.ProbeResult{
		Status:       watcher.StatusError,
		Summary:      watcher.ScrubSummary("mcp probe returned unstructured response (expected "+ResponseSchema+")", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
		Duration:     time.Since(start),
	}, nil
}

// QueryLogs implements watcher.LogQueryPlugin.
func (p *MCPPlugin) QueryLogs(ctx context.Context, req watcher.LogQueryRequest) (watcher.LogQueryResult, error) {
	params := cloneParams(req.Params)
	if req.Query != "" {
		params["query"] = req.Query
	}
	framed, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapLogQuery, params, req.Secrets)
	if err != nil {
		return watcher.LogQueryResult{}, err
	}
	if parsed != nil {
		res, err := toLogQueryResult(*parsed, secrets)
		if err != nil {
			return watcher.LogQueryResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.LogQueryResult{
		Entries:      []watcher.LogEntry{{Line: framed}},
		Summary:      watcher.ScrubSummary("mcp log query completed", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

// QueryMetrics implements watcher.MetricQueryPlugin.
func (p *MCPPlugin) QueryMetrics(ctx context.Context, req watcher.MetricQueryRequest) (watcher.MetricQueryResult, error) {
	params := cloneParams(req.Params)
	if req.Query != "" {
		params["query"] = req.Query
	}
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapMetricQuery, params, req.Secrets)
	if err != nil {
		return watcher.MetricQueryResult{}, err
	}
	if parsed != nil {
		res, err := toMetricQueryResult(*parsed, secrets)
		if err != nil {
			return watcher.MetricQueryResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.MetricQueryResult{
		Summary:      watcher.ScrubSummary("mcp metric query completed", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

// QueryChanges implements watcher.ChangeProvider.
func (p *MCPPlugin) QueryChanges(ctx context.Context, req watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
	params := cloneParams(req.Params)
	if len(req.Namespaces) > 0 {
		params["namespaces"] = req.Namespaces
	}
	if !req.Since.IsZero() {
		params["since"] = req.Since.UTC().Format(time.RFC3339)
	}
	if !req.Until.IsZero() {
		params["until"] = req.Until.UTC().Format(time.RFC3339)
	}
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapChangeQuery, params, req.Secrets)
	if err != nil {
		return watcher.ChangeQueryResult{}, err
	}
	if parsed != nil {
		res, err := toChangeQueryResult(*parsed, secrets)
		if err != nil {
			return watcher.ChangeQueryResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.ChangeQueryResult{
		Summary:      watcher.ScrubSummary("mcp change query completed", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

// CheckSilence implements watcher.SilencePlugin.
func (p *MCPPlugin) CheckSilence(ctx context.Context, req watcher.SilenceQueryRequest) (watcher.SilenceResult, error) {
	params := cloneParams(req.Params)
	if req.TagPrefix != "" {
		params["tag_prefix"] = req.TagPrefix
	}
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapSilence, params, req.Secrets)
	if err != nil {
		return watcher.SilenceResult{}, err
	}
	if parsed != nil {
		res, err := toSilenceResult(*parsed, secrets)
		if err != nil {
			return watcher.SilenceResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.SilenceResult{
		Silenced:     false,
		Summary:      watcher.ScrubSummary("mcp silence check completed", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

// PreCheck implements watcher.RemediationPlugin.
func (p *MCPPlugin) PreCheck(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePreCheck, req)
}

// Execute implements watcher.RemediationPlugin.
func (p *MCPPlugin) Execute(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediateExecute, req)
}

// PostVerify implements watcher.RemediationPlugin.
func (p *MCPPlugin) PostVerify(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePostVerify, req)
}

func (p *MCPPlugin) remediatePhase(ctx context.Context, capName string, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	merged := mergeFixedAndValidated(req.FixedParams, validated)
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, capName, merged, req.Secrets)
	if err != nil {
		return watcher.RemediationStepResult{}, err
	}
	if parsed != nil {
		res, err := toRemediationStepResult(*parsed, secrets)
		if err != nil {
			return watcher.RemediationStepResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.RemediationStepResult{
		Passed:       false,
		Status:       watcher.StatusError,
		Summary:      watcher.ScrubSummary("mcp remediation step returned unstructured response (expected "+ResponseSchema+")", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

// Notify implements watcher.NotifierPlugin.
func (p *MCPPlugin) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	params := cloneParams(req.Params)
	if b, err := json.Marshal(req.Event); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			params["event"] = m
		}
	}
	_, evJSON, trunc, parsed, secrets, err := p.invoke(ctx, CapNotify, params, req.Secrets)
	if err != nil {
		return watcher.NotifyResult{}, err
	}
	if parsed != nil {
		res, err := toNotifyResult(*parsed, 0, secrets)
		if err != nil {
			return watcher.NotifyResult{}, err
		}
		res.EvidenceJSON = evJSON
		res.Truncated = res.Truncated || trunc
		return res, nil
	}
	return watcher.NotifyResult{
		Delivered:    true,
		Summary:      watcher.ScrubSummary("mcp notification sent", secrets...),
		EvidenceJSON: evJSON,
		Truncated:    trunc,
	}, nil
}

func cloneParams(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
