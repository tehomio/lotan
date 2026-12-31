package journalotel_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/telemetry"
)

// localLogJournalEvent is the event the tests append; it must surface as a log record.
const localLogJournalEvent = "worker.phase"

// collector is a loopback OTLP/HTTP endpoint that counts the connections it accepts and keeps
// the body of every POST to /v1/logs.
type collector struct {
	conns atomic.Int32
	mu    sync.Mutex
	logs  [][]byte
}

func newCollector(t *testing.T) (*collector, string) {
	t.Helper()
	c := &collector{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost && r.URL.Path == "/v1/logs" {
			c.mu.Lock()
			c.logs = append(c.logs, body)
			c.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			c.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return c, srv.URL
}

func (c *collector) logBodies() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.logs...)
}

// installFromFile isolates the telemetry environment, writes the user file rendered from cfg,
// runs telemetry.Install from it with endpoint in the environment (which the disabled marker
// must beat), installs journalotel and appends one journal event. It returns the local log
// directory.
func installFromFile(t *testing.T, cfg telemetry.FileConfig, envEndpoint string) string {
	t.Helper()
	for _, name := range []string{
		"OTEL_SDK_DISABLED", "OTEL_SERVICE_NAME", "OTEL_RESOURCE_ATTRIBUTES",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", envEndpoint)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	content, err := telemetry.RenderOTLPFile(cfg)
	if err != nil {
		t.Fatalf("RenderOTLPFile: %v", err)
	}
	if err := telemetry.WriteOTLPFile(telemetry.OTLPFilePath(os.Getenv), content); err != nil {
		t.Fatalf("WriteOTLPFile: %v", err)
	}
	p, err := telemetry.Install(context.Background(), telemetry.Options{Mode: telemetry.ShortLived, Version: "1"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v; want enabled, nil", p.Enabled(), err)
	}
	t.Cleanup(func() { telemetry.SetCurrent(nil) })
	journalotel.Install(p)
	t.Cleanup(func() { journal.SetObserver(nil) })
	app(t, jpath(t), "worker", localLogJournalEvent, map[string]any{"phase": "build"})
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	return filepath.Join(state, "lotan", "telemetry")
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log while disabled (R13)
func TestLocalLogJournalDisabledWritesLocallyAndOpensNoSocket(t *testing.T) {
	c, url := newCollector(t)
	dir := installFromFile(t, telemetry.FileConfig{Disabled: true}, url)
	b, err := os.ReadFile(filepath.Join(dir, "logs.jsonl"))
	if err != nil {
		t.Fatalf("read logs.jsonl: %v", err)
	}
	if !strings.Contains(string(b), `"resourceLogs"`) || !strings.Contains(string(b), `"stringValue":"`+localLogJournalEvent+`"`) {
		t.Fatalf("logs.jsonl = %s, want a log record for %s", b, localLogJournalEvent)
	}
	if n := c.conns.Load(); n != 0 {
		t.Fatalf("collector accepted %d connections, want 0", n)
	}
}

func TestLocalLogJournalEnabledExportsAndWritesNoLocalLog(t *testing.T) {
	c, url := newCollector(t)
	dir := installFromFile(t, telemetry.FileConfig{Endpoint: url}, "")
	found := false
	for _, body := range c.logBodies() {
		found = found || bytes.Contains(body, []byte(localLogJournalEvent))
	}
	if !found {
		t.Fatalf("collector got no log record for %s", localLogJournalEvent)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("local log dir exists (%v), want none", err)
	}
}
