package supervisorrun

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	eventually(t, "1st MCP probe failure recorded", func() bool {
		g.runner.mcpHealth.mu.RLock()
		n := g.runner.mcpHealth.failures["zaphon"]
		g.runner.mcpHealth.mu.RUnlock()
		return n == 1
	})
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
	eventually(t, "mcp unhealthy escalation opened", func() bool {
		s, err := g.store.Load()
		return err == nil && len(s.Escalations) == 1
	})
	// Unrelated wake should report degraded while zaphon is unhealthy.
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
	eventually(t, "mcp unhealthy escalation pruned", func() bool {
		s, err := g.store.Load()
		return err == nil && len(s.Escalations) == 0
	})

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

func TestMCPHealthProbeDoesNotBlockWakesAndRunsSingleFlight(t *testing.T) {
	prober := newFakeMCPProber()
	release := make(chan struct{})
	prober.setBlock(release)
	prober.setErr("slow-mcp", errors.New("timed out"))

	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.MCPHealthIntervalSeconds = 60
		c.Runtime.MCPServers = []config.SupervisorMCPServer{
			{Name: "slow-mcp", Type: config.SupervisorMCPTypeStdio, Command: "/bin/true"},
		}
		c.MCPProber = prober
	})
	g.clock.waitFor(60 * time.Second)
	mustReceive(t, g.drv.prompts, "bootstrap")
	g.drv.emit(EventAgentEnd)

	// Start a probe cycle that blocks inside Probe.
	g.clock.Advance(60 * time.Second)
	if srv := mustReceive(t, prober.probed, "in-flight probe"); srv != "slow-mcp" {
		t.Fatalf("probed = %q, want slow-mcp", srv)
	}

	// While the probe is blocked, an unrelated wake must be acked ok (not skipped)
	// and delivered to the harness without waiting for the probe to finish.
	disp := &Dispatcher{Sink: g.runner}
	deployWake := supervisorflows.WakeException{
		Flow:     supervisorflows.DeployFlowName,
		Kind:     "deploy-ready",
		Severity: supervisorflows.WakeActionable,
		Target:   "app",
		Summary:  "deploy ready",
	}.Normalize(supervisorflows.DeployFlowName, g.clock.Now())
	out, err := disp.Wake(context.Background(), deployWake)
	if err != nil || out.Status != WakeOutcomeOK {
		t.Fatalf("Wake during blocked MCP probe = %+v, %v; want ok", out, err)
	}
	mustReceive(t, g.drv.prompts, "deploy wake delivered during blocked probe")
	g.drv.emit(EventAgentEnd)

	// A second tick while the first probe is still in flight must not start a
	// concurrent probe cycle (single-flight).
	g.clock.Advance(60 * time.Second)
	g.sync()
	select {
	case srv := <-prober.probed:
		t.Fatalf("unexpected concurrent probe for %q while first probe still in flight", srv)
	default:
	}

	// Release the in-flight probe; its failure is recorded and the next tick runs.
	prober.setBlock(nil)
	close(release)
	eventually(t, "1st probe failure applied", func() bool {
		g.runner.mcpHealth.mu.RLock()
		n := g.runner.mcpHealth.failures["slow-mcp"]
		g.runner.mcpHealth.mu.RUnlock()
		return n == 1
	})
	g.clock.Advance(60 * time.Second)
	if srv := mustReceive(t, prober.probed, "next probe after release"); srv != "slow-mcp" {
		t.Fatalf("probed = %q, want slow-mcp", srv)
	}
}

func TestSkippedWedgedWakeIsDroppedAndNeverDelivered(t *testing.T) {
	status := &fakeStatus{calls: make(chan struct{}, 4)}
	block := make(chan struct{})
	status.setBlock(block)

	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.StatusIntervalSec = 60
		c.Status = status
	})
	g.clock.waitFor(60 * time.Second)
	mustReceive(t, g.drv.prompts, "bootstrap")
	g.drv.emit(EventAgentEnd)

	// Wedge the runner loop inside the status pass.
	g.clock.Advance(60 * time.Second)
	mustReceive(t, status.calls, "status pass blocking runner loop")

	type wakeRes struct {
		out WakeOutcome
		err error
	}
	resCh := make(chan wakeRes, 1)
	disp := &Dispatcher{Sink: g.runner}
	wedgedWake := supervisorflows.WakeException{
		Flow:     supervisorflows.DeployFlowName,
		Kind:     "deploy-ready",
		Severity: supervisorflows.WakeActionable,
		Target:   "app",
		Summary:  "should be dropped on skip",
	}.Normalize(supervisorflows.DeployFlowName, g.clock.Now())
	go func() {
		out, err := disp.Wake(context.Background(), wedgedWake)
		resCh <- wakeRes{out: out, err: err}
	}()

	// Wait for SendWake to arm its dispatch timeout, then expire it deterministically.
	g.clock.waitFor(dispatchTimeout)
	g.clock.Advance(dispatchTimeout)
	res := mustReceive(t, resCh, "skipped wake ack")
	if res.err != nil || res.out.Status != WakeOutcomeSkipped || res.out.Reason != "runner-turn-wedged" {
		t.Fatalf("wedged Wake = %+v, %v; want skipped runner-turn-wedged", res.out, res.err)
	}

	// Unblock the runner loop and drain it: the skipped wake must NOT be delivered.
	status.setBlock(nil)
	close(block)
	g.sync()
	g.noPrompt()

	// Subsequent wake after the loop unblocks is acked ok and delivered normally.
	okWake := supervisorflows.WakeException{
		Flow:     supervisorflows.DeployFlowName,
		Kind:     "deploy-ready",
		Severity: supervisorflows.WakeActionable,
		Target:   "app2",
		Summary:  "delivered after recovery",
	}.Normalize(supervisorflows.DeployFlowName, g.clock.Now())
	okOut, err := disp.Wake(context.Background(), okWake)
	if err != nil || okOut.Status != WakeOutcomeOK {
		t.Fatalf("post-recovery Wake = %+v, %v; want ok", okOut, err)
	}
	prompt := mustReceive(t, g.drv.prompts, "post-recovery wake prompt")
	if strings.Contains(prompt, "should be dropped on skip") || !strings.Contains(prompt, "delivered after recovery") {
		t.Fatalf("unexpected prompt after recovery: %q", prompt)
	}
}

func TestDefaultMCPProberStdioBoundedWithEscapedChild(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "leak-mcp.sh")
	script := "#!/bin/sh\nsetsid sh -c 'tmp=\"$1.tmp\"; echo $$ > \"$tmp\" && mv \"$tmp\" \"$1\"; exec sleep 30' _ \"$1\" &\nexec sleep 30\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil { //nolint:gosec // test helper script in t.TempDir
		t.Fatal(err)
	}
	killPIDFile := func(path string) {
		b, err := os.ReadFile(path) //nolint:gosec // test temp file
		if err != nil {
			return
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	// 1) Probe times out promptly even when a setsid grandchild keeps stdout/stderr open.
	pidFile1 := filepath.Join(dir, "child1.pid")
	t.Cleanup(func() { killPIDFile(pidFile1) })
	srv1 := config.SupervisorMCPServer{
		Name:    "leaker",
		Type:    config.SupervisorMCPTypeStdio,
		Command: scriptPath,
		Args:    []string{pidFile1},
	}
	prober := NewDefaultMCPProber(nil)
	prober.timeout = 200 * time.Millisecond

	start := time.Now()
	err := prober.Probe(context.Background(), srv1)
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("Probe = %v, want %v", err, context.DeadlineExceeded)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("Probe took %v, want bounded near %v", elapsed, prober.timeout)
	}

	// 2) Runner.Run drains mcpWG promptly on cancel while a probe's escaped child is still alive.
	pidFile2 := filepath.Join(dir, "child2.pid")
	t.Cleanup(func() { killPIDFile(pidFile2) })
	srv2 := config.SupervisorMCPServer{
		Name:    "leaker-run",
		Type:    config.SupervisorMCPTypeStdio,
		Command: scriptPath,
		Args:    []string{pidFile2},
	}
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.MCPHealthIntervalSeconds = 60
		c.Runtime.MCPServers = []config.SupervisorMCPServer{srv2}
		c.MCPProber = NewDefaultMCPProber(nil)
	})
	g.clock.waitFor(60 * time.Second)
	mustReceive(t, g.drv.prompts, "bootstrap")
	g.drv.emit(EventAgentEnd)

	g.clock.Advance(60 * time.Second)
	eventually(t, "escaped setsid grandchild running", func() bool {
		_, statErr := os.Stat(pidFile2)
		return statErr == nil
	})

	stopStart := time.Now()
	g.stop()
	if stopElapsed := time.Since(stopStart); stopElapsed >= 2*time.Second {
		t.Fatalf("Runner shutdown took %v with escaped probe child, want prompt drain", stopElapsed)
	}
}
