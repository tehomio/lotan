package agyacp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newFakeClient(t *testing.T, opts ...func(*Config)) (*Client, string) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "messages.jsonl")
	cfg := Config{
		Argv:         []string{os.Args[0], "-test.run=^$"},
		Dir:          dir,
		Env:          append(os.Environ(), fakeACPModeEnv+"=1", fakeACPLogEnv+"="+logPath),
		ProcessGroup: true,
	}
	for _, o := range opts {
		o(&cfg)
	}
	c := New(cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Close(ctx)
	})
	return c, logPath
}

func waitTurnEnd(t *testing.T, ch <-chan Event) {
	t.Helper()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatal("events channel closed unexpectedly")
			}
			if ev.Kind == EventAgentEnd {
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for ACP turn end")
		}
	}
}

func loggedMessages(t *testing.T, logPath string) []map[string]any {
	t.Helper()
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open log %s: %v", logPath, err)
	}
	defer func() { _ = f.Close() }()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("decode log line: %v", err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan log: %v", err)
	}
	return out
}

func TestClientSessionLifecycleAndEvents(t *testing.T) {
	c, logPath := newFakeClient(t, func(cfg *Config) {
		cfg.ClientName = "lotan-worker"
		cfg.ClientVersion = "2"
	})
	ctx := testCtx(t)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if c.PID() <= 0 {
		t.Fatalf("PID() = %d, want > 0 while running", c.PID())
	}

	if err := c.Prompt(ctx, "hi"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	waitTurnEnd(t, c.Events())

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c.PID() != 0 {
		t.Errorf("PID() = %d after Close, want 0", c.PID())
	}

	var sawInit, sawUnknownReply bool
	for _, m := range loggedMessages(t, logPath) {
		if m["method"] == "initialize" {
			sawInit = true
			params, _ := m["params"].(map[string]any)
			clientInfo, _ := params["clientInfo"].(map[string]any)
			if clientInfo["name"] != "lotan-worker" || clientInfo["version"] != "2" {
				t.Errorf("initialize clientInfo = %v, want lotan-worker/2", clientInfo)
			}
		}
		if m["id"] == "unk-1" {
			sawUnknownReply = true
			errObj, _ := m["error"].(map[string]any)
			if code, _ := errObj["code"].(float64); int(code) != acpMethodNotFound {
				t.Errorf("unknown request answer = %v, want code %d", m, acpMethodNotFound)
			}
		}
	}
	if !sawInit {
		t.Error("initialize request not logged")
	}
	if !sawUnknownReply {
		t.Error("unknown server request reply (id=unk-1) not logged")
	}
}

func TestStderrRingBoundsAndRedacts(t *testing.T) {
	const (
		literal  = "my-literal-secret-99999"
		tailFrag = "secret-99999"
		ringMax  = 52
	)
	// Line 1 (31 bytes) + line 2 (39 bytes) = 70 bytes > ringMax (52).
	// The 18-byte trim cuts into line 1's literal, leaving only tailFrag
	// before '\n'; dropping the cut leading line prevents tailFrag from
	// surviving redaction.
	r := NewStderrRing(ringMax, []string{literal})
	_, _ = r.Write([]byte("prefix-" + literal + "\n"))
	_, _ = r.Write([]byte("kept line with " + literal + "\n"))

	got := r.Tail(ringMax)
	if strings.Contains(got, tailFrag) {
		t.Errorf("Tail leaked truncated secret fragment %q: %q", tailFrag, got)
	}
	if want := "kept line with [REDACTED]"; got != want {
		t.Errorf("Tail = %q, want %q", got, want)
	}
}
