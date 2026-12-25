package supervisorrun

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestMCPHealthProbeOpensEscalationAndPrunesOnRecovery(t *testing.T) {
	prober := newFakeMCPProber()
	prober.setErr("zaphon", errors.New("connection refused"))

	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.MCPHealthIntervalSeconds = 60
		c.Runtime.MCPServers = []config.SupervisorMCPServer{
			{Name: "zaphon", Type: config.SupervisorMCPTypeHTTP, URL: "http://127.0.0.1:9999/mcp"},
		}
		c.MCPProber = prober
	})
	g.clock.waitFor(60 * time.Second)
	mustReceive(t, g.drv.prompts, "bootstrap")
	g.drv.emit(EventAgentEnd)

	ctx := context.Background()
	mcpWake := supervisorflows.WakeException{
		Flow:     supervisorflows.AlertsFlowName,
		Kind:     supervisorflows.AlertsWakeMCPPoll,
		Severity: supervisorflows.WakeActionable,
		Target:   "discord",
		Summary:  "poll discord",
		Facts:    map[string]any{"server": "zaphon"},
	}.Normalize(supervisorflows.AlertsFlowName, g.clock.Now())

	// 1st consecutive failure: below threshold (2), so no escalation yet and wake is ok.
	g.clock.Advance(60 * time.Second)
	if srv := mustReceive(t, prober.probed, "1st probe"); srv != "zaphon" {
		t.Fatalf("probed = %q, want zaphon", srv)
	}
	outcome, err := g.runner.SendWake(ctx, mcpWake)
	if err != nil || outcome.Status != WakeOutcomeOK {
		t.Fatalf("after 1st failure: SendWake = %+v, %v; want ok", outcome, err)
	}
	mustReceive(t, g.drv.prompts, "1st wake prompt")
	g.drv.emit(EventAgentEnd)
	st, err := g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Escalations) != 0 {
		t.Fatalf("after 1st failure: escalations = %+v, want none", st.Escalations)
	}

	// 2nd consecutive failure: opens supervisor-mcp-unhealthy with dedup_key mcp:unhealthy:zaphon.
	g.clock.Advance(60 * time.Second)
	mustReceive(t, prober.probed, "2nd probe")
	// Synchronize with runner loop via an unrelated wake, which should report degraded.
	otherWake := supervisorflows.WakeException{
		Flow:     supervisorflows.DeployFlowName,
		Kind:     "deploy-ready",
		Severity: supervisorflows.WakeActionable,
		Target:   "app",
		Summary:  "deploy ready",
	}.Normalize(supervisorflows.DeployFlowName, g.clock.Now())
	otherOut, err := g.runner.SendWake(ctx, otherWake)
	if err != nil || otherOut.Status != WakeOutcomeDegraded || otherOut.Reason != "mcp-server-unhealthy:zaphon" {
		t.Fatalf("unrelated wake while MCP unhealthy = %+v, %v; want degraded mcp-server-unhealthy:zaphon", otherOut, err)
	}
	mustReceive(t, g.drv.prompts, "degraded wake prompt")
	g.drv.emit(EventAgentEnd)

	st, err = g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Escalations) != 1 {
		t.Fatalf("after 2nd failure: escalations = %+v, want 1", st.Escalations)
	}
	esc := st.Escalations[0]
	if esc.Kind != EscalationKindMCPUnhealthy || esc.DedupKey != "mcp:unhealthy:zaphon" || esc.Target != "zaphon" {
		t.Fatalf("escalation = %+v, want kind=%q dedup_key=%q target=%q", esc, EscalationKindMCPUnhealthy, "mcp:unhealthy:zaphon", "zaphon")
	}

	// MCP alert wake targeting zaphon is skipped without prompting the LLM.
	skipOut, err := g.runner.SendWake(ctx, mcpWake)
	if err != nil || skipOut.Status != WakeOutcomeSkipped || skipOut.Reason != "mcp-server-unhealthy:zaphon" {
		t.Fatalf("MCP wake while unhealthy = %+v, %v; want skipped mcp-server-unhealthy:zaphon", skipOut, err)
	}

	// Next probe succeeds: escalation prunes to RecentlyClosed and wake returns ok.
	prober.setErr("zaphon", nil)
	g.clock.Advance(60 * time.Second)
	mustReceive(t, prober.probed, "recovery probe")

	okOut, err := g.runner.SendWake(ctx, mcpWake)
	if err != nil || okOut.Status != WakeOutcomeOK || okOut.Reason != "" {
		t.Fatalf("MCP wake after recovery = %+v, %v; want ok", okOut, err)
	}
	mustReceive(t, g.drv.prompts, "recovered wake prompt")
	g.drv.emit(EventAgentEnd)

	st, err = g.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Escalations) != 0 {
		t.Fatalf("after recovery: open escalations = %+v, want none", st.Escalations)
	}
	if len(st.RecentlyClosed) == 0 || st.RecentlyClosed[len(st.RecentlyClosed)-1].DedupKey != "mcp:unhealthy:zaphon" {
		t.Fatalf("after recovery: recently closed = %+v, want mcp:unhealthy:zaphon", st.RecentlyClosed)
	}
}

func TestDefaultMCPProberHTTPAndSSEScrubsSecrets(t *testing.T) {
	const secretToken = "ghp_superSecretTokenValue123456"
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "http-ok":
			if r.Header.Get("Authorization") != "Bearer "+secretToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05"}}`))
		case "http-rpc-err":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"echo ` + secretToken + `"}}`))
		case "sse-ok":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "down", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	prober := NewDefaultMCPProber([]string{"HOST_MCP_AUTH=Bearer " + secretToken})
	httpCfg := config.SupervisorMCPServer{
		Name:        "zaphon",
		Type:        config.SupervisorMCPTypeHTTP,
		URL:         srv.URL,
		HeadersFrom: map[string]string{"Authorization": "HOST_MCP_AUTH"},
	}

	mode = "http-ok"
	if err := prober.Probe(context.Background(), httpCfg); err != nil {
		t.Fatalf("http-ok: Probe = %v, want nil", err)
	}

	mode = "http-rpc-err"
	err := prober.Probe(context.Background(), httpCfg)
	if err == nil {
		t.Fatal("http-rpc-err: Probe = nil, want error")
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("http-rpc-err leaked secret in error: %v", err)
	}

	sseCfg := config.SupervisorMCPServer{Name: "zaphon-sse", Type: config.SupervisorMCPTypeSSE, URL: srv.URL}
	mode = "sse-ok"
	if err := prober.Probe(context.Background(), sseCfg); err != nil {
		t.Fatalf("sse-ok: Probe = %v, want nil", err)
	}

	mode = "down"
	if err := prober.Probe(context.Background(), sseCfg); err == nil {
		t.Fatal("sse down: Probe = nil, want error")
	}
}
