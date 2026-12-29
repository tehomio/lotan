package supervisorrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

func fakeACPDriver(t *testing.T, opts ...func(*AgyACPConfig)) (*AgyACPDriver, []string, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "messages.jsonl")
	env := append(os.Environ(), fakeACPModeEnv+"=1", fakeACPLogEnv+"="+logPath)
	cfg := AgyACPConfig{
		Command:          []string{os.Args[0], "-test.run=^$"},
		Dir:              dir,
		StateFile:        filepath.Join(dir, "runtime-state.json"),
		TrimHighTokens:   70000,
		TrimTargetTokens: 48000,
	}
	for _, o := range opts {
		o(&cfg)
	}
	d := NewAgyACPDriver(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = d.Close(ctx)
	})
	return d, env, logPath
}

func driverEventKinds(evs []DriverEvent) []DriverEventKind {
	var kinds []DriverEventKind
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind)
	}
	return kinds
}

// acpParams returns the params of every logged request or notification
// named method, in order.
func acpParams(t *testing.T, logPath, method string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range loggedCommands(t, logPath) {
		if m["method"] == method {
			p, _ := m["params"].(map[string]any)
			out = append(out, p)
		}
	}
	return out
}

func promptTexts(t *testing.T, logPath string) []string {
	t.Helper()
	var texts []string
	for _, p := range acpParams(t, logPath, "session/prompt") {
		blocks, _ := p["prompt"].([]any)
		if len(blocks) > 0 {
			b, _ := blocks[0].(map[string]any)
			texts = append(texts, b["text"].(string))
		}
	}
	return texts
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`agy` ACP driver semantics in `lotan supervisor run`
func TestAgyACPDriverRunsSessionAndMapsUpdates(t *testing.T) {
	d, env, logPath := fakeACPDriver(t, func(c *AgyACPConfig) {
		c.Model = "gemini-test"
		c.SystemPromptAppend = "Read ~/.lotan/skills/lotan-supervisor.md"
	})
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}

	if err := d.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	evs := turnEvents(t, d.Events())
	want := []DriverEventKind{
		EventAgentStart, EventTextDelta, EventTextDelta,
		EventToolStart, EventSubagentState, EventToolEnd, EventSubagentState,
		EventToolStart, EventToolEnd, EventContextStats, EventMessageEnd, EventAgentEnd,
	}
	if got := driverEventKinds(evs); !slices.Equal(got, want) {
		t.Fatalf("event kinds = %v, want %v", got, want)
	}
	if evs[1].Text+evs[2].Text != "Hello" || evs[10].Text != "Hello" || evs[10].Err != "" {
		t.Errorf("streamed %q%q, message_end %+v; want Hello", evs[1].Text, evs[2].Text, evs[10])
	}
	if sa := evs[4].SubagentInfo; evs[3].ToolName != "invoke_subagent" || sa == nil || sa.ID != "call-1" || sa.Status != "running" {
		t.Errorf("subagent start = %+v / %+v", evs[3], sa)
	}
	if sa := evs[6].SubagentInfo; sa == nil || sa.ID != "call-1" || sa.Status != "completed" || evs[5].Err != "" {
		t.Errorf("subagent end = %+v / %+v", evs[5], sa)
	}
	if evs[7].ToolName != "read_file" || evs[8].ToolName != "read_file" || evs[8].Err != "no such file" {
		t.Errorf("failed tool = %+v / %+v", evs[7], evs[8])
	}
	if c := evs[9].Context; c == nil || c.EstimatedTokens != 1234 || c.TrimHighTokens != 70000 || c.TrimTargetTokens != 48000 {
		t.Errorf("context stats = %+v", evs[9].Context)
	}
	if d.ActiveTurn() {
		t.Error("ActiveTurn after the turn ended")
	}
	if err := d.TrimContext(ctx); !errors.Is(err, ErrTrimUnsupported) {
		t.Errorf("TrimContext = %v, want ErrTrimUnsupported", err)
	}

	if err := d.NewSession(ctx, "boot"); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if evs := turnEvents(t, d.Events()); evs[len(evs)-2].Kind != EventMessageEnd || evs[len(evs)-2].Text != "echo:boot" {
		t.Errorf("bootstrap turn = %+v", evs)
	}
	if err := d.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, ok := <-d.Events(); ok {
		t.Error("events channel still open after Close")
	}

	var methods []string
	for _, m := range loggedCommands(t, logPath) {
		if s, ok := m["method"].(string); ok {
			methods = append(methods, s)
			continue
		}
		// The only client response: the permission request, cancelled.
		res, _ := m["result"].(map[string]any)
		outcome, _ := res["outcome"].(map[string]any)
		if m["id"] != "perm-1" || outcome["outcome"] != "cancelled" {
			t.Errorf("permission answer = %v, want cancelled perm-1", m)
		}
		methods = append(methods, "<response>")
	}
	wantMethods := []string{
		"initialize", "session/new", "session/set_model", "session/prompt", "<response>",
		"session/close", "session/new", "session/set_model", "session/prompt",
	}
	if !slices.Equal(methods, wantMethods) {
		t.Errorf("messages = %v, want %v", methods, wantMethods)
	}
	news := acpParams(t, logPath, "session/new")
	meta, _ := news[0]["_meta"].(map[string]any)
	ag, _ := meta["antigravity"].(map[string]any)
	sp, _ := ag["systemPrompt"].(map[string]any)
	if news[0]["cwd"] != d.cfg.Dir || sp["append"] != d.cfg.SystemPromptAppend {
		t.Errorf("session/new params = %v", news[0])
	}
	models := acpParams(t, logPath, "session/set_model")
	if models[0]["modelId"] != "gemini-test" || models[0]["sessionId"] != "sess-1" || models[1]["sessionId"] != "sess-2" {
		t.Errorf("set_model params = %v", models)
	}
	if c := acpParams(t, logPath, "session/close"); c[0]["sessionId"] != "sess-1" {
		t.Errorf("session/close params = %v", c)
	}
	if p := acpParams(t, logPath, "session/prompt"); p[1]["sessionId"] != "sess-2" {
		t.Errorf("bootstrap prompt went to %v, want the new session", p[1]["sessionId"])
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`agy` ACP driver semantics in `lotan supervisor run`
func TestAgyACPDriverQueuesFollowUpsAndAbortCancels(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	d, env, logPath := fakeACPDriver(t)
	env = append(env, fakeACPGateEnv+"="+gate)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	waitTurnStarted := func() {
		t.Helper()
		if err := d.Prompt(ctx, "wait"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		for _, want := range []DriverEventKind{EventAgentStart, EventTextDelta} {
			if ev := nextEvent(t, d.Events()); ev.Kind != want {
				t.Fatalf("event = %+v, want %s", ev, want)
			}
		}
	}

	// Abort cancels the turn and drops what was queued behind it.
	waitTurnStarted()
	if err := d.Steer(ctx, "dropped"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if err := d.Abort(ctx); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if d.ActiveTurn() {
		t.Error("ActiveTurn after Abort returned")
	}
	if got := driverEventKinds(turnEvents(t, d.Events())); !slices.Equal(got, []DriverEventKind{EventMessageEnd, EventAgentEnd}) {
		t.Errorf("aborted turn ended with %v", got)
	}

	// A later turn delivers its queued follow-up as soon as it ends, in one
	// continuous turn.
	waitTurnStarted()
	if err := d.Steer(ctx, "follow"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	w, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err := w.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	evs := turnEvents(t, d.Events())
	if got := driverEventKinds(evs); !slices.Equal(got, []DriverEventKind{EventMessageEnd, EventTextDelta, EventMessageEnd, EventAgentEnd}) {
		t.Fatalf("follow-up events = %v", got)
	}
	if evs[0].Text != "waiting" || evs[2].Text != "echo:follow" {
		t.Errorf("messages = %q, %q", evs[0].Text, evs[2].Text)
	}

	if err := d.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := promptTexts(t, logPath); !slices.Equal(got, []string{"wait", "wait", "follow"}) {
		t.Errorf("prompts sent = %v, want the dropped one never sent", got)
	}
	if c := acpParams(t, logPath, "session/cancel"); len(c) != 1 || c[0]["sessionId"] != "sess-1" {
		t.Errorf("session/cancel = %v, want one for sess-1", c)
	}
}

func TestAgyACPDriverStripsCredentialsAndSurfacesExit(t *testing.T) {
	d, env, _ := fakeACPDriver(t)
	envOut := filepath.Join(t.TempDir(), "env")
	env = append(env,
		fakeACPEnvOutEnv+"="+envOut,
		"VAULT_TOKEN="+fakeVaultValue,
		"LOTAN_HUB_TOKEN=hub-bearer-value",
		EnvSupervisorRuntime+"=0",
		"KEEP_ME=1",
		// The fake echoes the stripped Vault token to stderr, standing in
		// for a harness that learned it elsewhere.
		fakeACPLeakEnv+"="+fakeVaultValue,
	)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx, env); !errors.Is(err, ErrAlreadyRunning) {
		t.Errorf("second Start = %v, want ErrAlreadyRunning", err)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	child := strings.Split(string(raw), "\n")
	for _, want := range []string{EnvSupervisorRuntime + "=1", EnvSupervisorStateFile + "=" + d.cfg.StateFile, EnvSupervisorTrimHigh + "=70000", "KEEP_ME=1"} {
		if !slices.Contains(child, want) {
			t.Errorf("child env lacks %s", want)
		}
	}
	for _, kv := range child {
		if name, _, _ := strings.Cut(kv, "="); name == "VAULT_TOKEN" || name == "LOTAN_HUB_TOKEN" || kv == EnvSupervisorRuntime+"=0" {
			t.Errorf("child env leaks %s", kv)
		}
	}

	if err := d.Prompt(ctx, "crash"); err != nil && !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Prompt to a crashing harness = %v", err)
	}
	var ev DriverEvent
	for ev.Kind != EventProcessExit {
		ev = nextEvent(t, d.Events())
		if ev.Kind == EventMessageEnd || ev.Kind == EventAgentEnd {
			t.Fatalf("crashed turn reported %+v, want only process_exit", ev)
		}
	}
	if !strings.Contains(ev.Err, "exit status 3") {
		t.Errorf("process_exit = %q, want exit status 3", ev.Err)
	}
	if !strings.Contains(ev.Err, "[REDACTED]") || strings.Contains(ev.Err, fakeVaultValue) || strings.Contains(d.Stderr(), fakeVaultValue) {
		t.Errorf("exit report does not redact the credential: %q", ev.Err)
	}
	if d.ActiveTurn() {
		t.Error("ActiveTurn after the harness exited")
	}
	if err := d.Prompt(ctx, "x"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Prompt after exit = %v, want ErrNotRunning", err)
	}

	if err := d.Start(ctx, env); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if err := d.Prompt(ctx, "again"); err != nil {
		t.Fatalf("Prompt after restart: %v", err)
	}
	if evs := turnEvents(t, d.Events()); evs[0].Kind != EventAgentStart {
		t.Errorf("restarted turn = %v", driverEventKinds(evs))
	}
}

func TestAgyACPDriverStartFailureStopsChild(t *testing.T) {
	for _, step := range []string{"initialize", "set_model"} {
		t.Run(step, func(t *testing.T) {
			d, env, _ := fakeACPDriver(t, func(c *AgyACPConfig) { c.Model = "gemini-test" })
			ctx := testCtx(t)
			// The failing fake ignores stdin EOF, so Start returns only if
			// it kills the child.
			failed := make(chan error, 1)
			go func() { failed <- d.Start(ctx, append(slices.Clone(env), fakeACPFailEnv+"="+step)) }()
			select {
			case err := <-failed:
				if err == nil || !strings.Contains(err.Error(), "scripted failure") {
					t.Fatalf("Start = %v, want the handshake failure", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Start did not stop the wedged child")
			}

			if err := d.Start(ctx, env); err != nil {
				t.Fatalf("Start after a failed start: %v", err)
			}
			if err := d.Prompt(ctx, "x"); err != nil {
				t.Fatal(err)
			}
			// The failed child left no process_exit behind.
			if ev := nextEvent(t, d.Events()); ev.Kind != EventAgentStart {
				t.Errorf("first event = %+v, want agent_start", ev)
			}
		})
	}
}

func TestAgyACPDriverPassesMCPServersAndRedactsTheirSecrets(t *testing.T) {
	const grafanaToken = "glsa_grafana-host-token-value"
	const lokiAuth = "Basic bG9raS11c2VyOnBhc3N3b3Jk"
	d, env, logPath := fakeACPDriver(t, func(c *AgyACPConfig) {
		c.MCPServers = []config.SupervisorMCPServer{
			{
				Name: "grafana", Type: config.SupervisorMCPTypeStdio, Command: "mcp-grafana", Args: config.StringList{"-t", "stdio"},
				Env: map[string]string{"GRAFANA_URL": "https://grafana.example"}, EnvFrom: map[string]string{"GRAFANA_TOKEN": "HOST_GRAFANA_TOKEN"},
			},
			{Name: "loki", Type: config.SupervisorMCPTypeHTTP, URL: "https://loki.example/mcp", HeadersFrom: map[string]string{"Authorization": "HOST_LOKI_AUTH"}},
		}
	})
	env = append(env, "HOST_GRAFANA_TOKEN="+grafanaToken, "HOST_LOKI_AUTH="+lokiAuth, fakeACPLeakEnv+"="+grafanaToken+" "+lokiAuth)
	ctx := testCtx(t)
	if err := d.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	news := acpParams(t, logPath, "session/new")
	if len(news) != 1 {
		t.Fatalf("session/new calls = %d", len(news))
	}
	want := []any{
		map[string]any{
			"name": "grafana", "command": "mcp-grafana", "args": []any{"-t", "stdio"},
			"env": []any{
				map[string]any{"name": "GRAFANA_URL", "value": "https://grafana.example"},
				map[string]any{"name": "GRAFANA_TOKEN", "value": grafanaToken},
			},
		},
		map[string]any{
			"type": "http", "name": "loki", "url": "https://loki.example/mcp",
			"headers": []any{map[string]any{"name": "Authorization", "value": lokiAuth}},
		},
	}
	if got := news[0]["mcpServers"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("session/new mcpServers = %#v\nwant %#v", got, want)
	}

	if err := d.Prompt(ctx, "crash"); err != nil && !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Prompt to a crashing harness = %v", err)
	}
	var ev DriverEvent
	for ev.Kind != EventProcessExit {
		ev = nextEvent(t, d.Events())
	}
	for _, secret := range []string{grafanaToken, lokiAuth} {
		if strings.Contains(ev.Err, secret) || strings.Contains(d.Stderr(), secret) {
			t.Errorf("captured stderr leaks an MCP secret: %q", ev.Err)
		}
	}
	if !strings.Contains(ev.Err, "[REDACTED]") {
		t.Errorf("exit report = %q, want the MCP secrets redacted", ev.Err)
	}
}
