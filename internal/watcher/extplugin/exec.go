package extplugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

const (
	defaultExecTimeout   = 30 * time.Second
	execWaitDelay        = 3 * time.Second
	maxExecStderrBytes   = 4 << 10
	minScrubbedEnvValLen = 4
)

// ExecConfig configures a runner-only external-exec plugin adapter.
type ExecConfig struct {
	Name       string
	BinaryPath string
	Args       []string
	EnvAllow   []string
	Timeout    time.Duration
}

// ExecPlugin implements all seven watcher plugin interfaces by invoking a
// static absolute binary directly via exec.CommandContext (zero shell, scrubbed
// environment + explicit env_allow, stdin JSON <= 32 KiB, stdout JSON capped at
// 64 KiB). It is strictly runner-only (RunnerOnly() == true).
type ExecPlugin struct {
	name       string
	binaryPath string
	args       []string
	envAllow   map[string]struct{}
	timeout    time.Duration
}

var (
	_ watcher.ProbePlugin       = (*ExecPlugin)(nil)
	_ watcher.LogQueryPlugin    = (*ExecPlugin)(nil)
	_ watcher.MetricQueryPlugin = (*ExecPlugin)(nil)
	_ watcher.SilencePlugin     = (*ExecPlugin)(nil)
	_ watcher.ChangeProvider    = (*ExecPlugin)(nil)
	_ watcher.RemediationPlugin = (*ExecPlugin)(nil)
	_ watcher.NotifierPlugin    = (*ExecPlugin)(nil)
	_ watcher.RunnerOnlyPlugin  = (*ExecPlugin)(nil)
)

// NewExecPlugin validates cfg and builds a runner-only external-exec plugin.
func NewExecPlugin(cfg ExecConfig) (*ExecPlugin, error) {
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "external-exec"
	}
	bin := strings.TrimSpace(cfg.BinaryPath)
	if bin == "" {
		return nil, errors.New("extplugin/exec: binary_path is required")
	}
	if !filepath.IsAbs(bin) {
		return nil, fmt.Errorf("extplugin/exec: binary_path %q must be an absolute path", bin)
	}
	if watcher.ContainsShellMetachars(bin) {
		return nil, fmt.Errorf("extplugin/exec: binary_path %q contains disallowed characters", bin)
	}

	allow := make(map[string]struct{}, len(cfg.EnvAllow))
	for _, k := range cfg.EnvAllow {
		k = strings.TrimSpace(k)
		if k != "" {
			allow[k] = struct{}{}
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultExecTimeout
	}
	return &ExecPlugin{
		name:       name,
		binaryPath: bin,
		args:       append([]string(nil), cfg.Args...),
		envAllow:   allow,
		timeout:    timeout,
	}, nil
}

// Name implements watcher.Plugin.
func (p *ExecPlugin) Name() string { return p.name }

// RunnerOnly implements watcher.RunnerOnlyPlugin. external-exec MUST never run
// on lotan-server.
func (p *ExecPlugin) RunnerOnly() bool { return true }

func (p *ExecPlugin) run(ctx context.Context, capability string, req PluginRequest, resolver watcher.SecretResolver) (PluginResponse, []string, error) {
	req.Capability = capability
	inBytes, err := encodeRequest(req)
	if err != nil {
		return PluginResponse{}, nil, err
	}

	childEnv, strippedSecrets := buildScrubbedEnv(os.Environ(), p.envAllow)
	secrets := watcher.KnownSecretsFrom(resolver, strippedSecrets...)

	runCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, p.binaryPath, p.args...)
	cmd.Env = childEnv
	cmd.WaitDelay = execWaitDelay
	cmd.Stdin = bytes.NewReader(inBytes)

	stdout := &cappedBuffer{max: watcher.MaxEvidenceBytes}
	stderr := &cappedBuffer{max: maxExecStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err = cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return PluginResponse{}, secrets, ctx.Err()
		}
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return PluginResponse{}, secrets, fmt.Errorf("extplugin/exec: command timed out after %s", p.timeout)
		}
		errMsg := watcher.ScrubSummary(stderr.String(), secrets...)
		if errMsg != "" {
			return PluginResponse{}, secrets, fmt.Errorf("extplugin/exec: %v: %s", err, errMsg)
		}
		return PluginResponse{}, secrets, fmt.Errorf("extplugin/exec: %s", watcher.ScrubError(err, secrets...))
	}

	if stdout.wasTruncated() {
		return PluginResponse{}, secrets, fmt.Errorf("extplugin/exec: stdout exceeded %d bytes", watcher.MaxEvidenceBytes)
	}
	parsed, err := decodeResponse(stdout.Bytes())
	if err != nil {
		return PluginResponse{}, secrets, err
	}
	return parsed, secrets, nil
}

// buildScrubbedEnv constructs a strict child environment containing only
// explicitly allowlisted variables (never nil so os/exec never inherits
// os.Environ()). Sensitive stripped values are returned so they can be
// redacted if echoed.
func buildScrubbedEnv(environ []string, allow map[string]struct{}) (kept, strippedSecrets []string) {
	kept = []string{}
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if _, ok := allow[name]; ok {
			kept = append(kept, kv)
			continue
		}
		if isSensitiveEnvName(name) && len(value) >= minScrubbedEnvValLen {
			strippedSecrets = append(strippedSecrets, value)
		}
	}
	return kept, strippedSecrets
}

func isSensitiveEnvName(name string) bool {
	u := strings.ToUpper(name)
	if strings.HasPrefix(u, "VAULT_") || strings.HasPrefix(u, "LOTAN_") {
		return true
	}
	for _, kw := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "KEY", "CREDENTIAL"} {
		if strings.Contains(u, kw) {
			return true
		}
	}
	return false
}

// cappedBuffer keeps the first max bytes written and discards the rest while
// always reporting len(p) written so a flooding child never blocks on a full
// pipe.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if room := c.max - c.buf.Len(); room < n {
		c.truncated = true
		p = p[:max(room, 0)]
	}
	c.buf.Write(p)
	return n, nil
}

func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func (c *cappedBuffer) wasTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}

// Probe implements watcher.ProbePlugin.
func (p *ExecPlugin) Probe(ctx context.Context, req watcher.ProbeRequest) (watcher.ProbeResult, error) {
	start := time.Now()
	resp, secrets, err := p.run(ctx, CapProbe, PluginRequest{
		Target: req.Target,
		Params: req.Params,
	}, req.Secrets)
	if err != nil {
		return watcher.ProbeResult{}, err
	}
	return toProbeResult(resp, time.Since(start), secrets)
}

// QueryLogs implements watcher.LogQueryPlugin.
func (p *ExecPlugin) QueryLogs(ctx context.Context, req watcher.LogQueryRequest) (watcher.LogQueryResult, error) {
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
	resp, secrets, err := p.run(ctx, CapLogQuery, wire, req.Secrets)
	if err != nil {
		return watcher.LogQueryResult{}, err
	}
	return toLogQueryResult(resp, secrets)
}

// QueryMetrics implements watcher.MetricQueryPlugin.
func (p *ExecPlugin) QueryMetrics(ctx context.Context, req watcher.MetricQueryRequest) (watcher.MetricQueryResult, error) {
	resp, secrets, err := p.run(ctx, CapMetricQuery, PluginRequest{
		Query:  req.Query,
		Params: req.Params,
	}, req.Secrets)
	if err != nil {
		return watcher.MetricQueryResult{}, err
	}
	return toMetricQueryResult(resp, secrets)
}

// QueryChanges implements watcher.ChangeProvider.
func (p *ExecPlugin) QueryChanges(ctx context.Context, req watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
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
	resp, secrets, err := p.run(ctx, CapChangeQuery, wire, req.Secrets)
	if err != nil {
		return watcher.ChangeQueryResult{}, err
	}
	return toChangeQueryResult(resp, secrets)
}

// CheckSilence implements watcher.SilencePlugin.
func (p *ExecPlugin) CheckSilence(ctx context.Context, req watcher.SilenceQueryRequest) (watcher.SilenceResult, error) {
	resp, secrets, err := p.run(ctx, CapSilence, PluginRequest{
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
func (p *ExecPlugin) PreCheck(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePreCheck, req)
}

// Execute implements watcher.RemediationPlugin.
func (p *ExecPlugin) Execute(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediateExecute, req)
}

// PostVerify implements watcher.RemediationPlugin.
func (p *ExecPlugin) PostVerify(ctx context.Context, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	return p.remediatePhase(ctx, CapRemediatePostVerify, req)
}

func (p *ExecPlugin) remediatePhase(ctx context.Context, capName string, req watcher.RemediationRequest) (watcher.RemediationStepResult, error) {
	validated, err := req.AllowedParams.Validate(req.Params)
	if err != nil {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusRefused,
			Summary: watcher.ScrubSummary(err.Error()),
		}, err
	}
	merged := mergeFixedAndValidated(req.FixedParams, validated)
	resp, secrets, err := p.run(ctx, capName, PluginRequest{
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
func (p *ExecPlugin) Notify(ctx context.Context, req watcher.NotifyRequest) (watcher.NotifyResult, error) {
	ev := req.Event
	resp, secrets, err := p.run(ctx, CapNotify, PluginRequest{
		Params: req.Params,
		Event:  &ev,
	}, req.Secrets)
	if err != nil {
		return watcher.NotifyResult{}, err
	}
	return toNotifyResult(resp, 0, secrets)
}
