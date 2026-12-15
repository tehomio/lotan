package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/worker"
)

// mainTelemetryClearEnv blanks every OTEL variable that could make an ambient
// developer endpoint leak into a test.
func mainTelemetryClearEnv(t *testing.T) {
	t.Helper()
	isolateEnvironment(t)
	for _, key := range []string{
		"OTEL_SDK_DISABLED",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_PROTOCOL",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("TEVEL_SCHEDULER_RUN", "")
}

// mainTelemetryListener accepts connections, reads and discards, and never
// answers. It returns its address and a counter of accepted connections.
func mainTelemetryListener(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int64
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conns = append(conns, c)
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		for _, c := range conns {
			_ = c.Close()
		}
	})
	return l.Addr().String(), &accepted
}

type mainTelemetryOutcome struct {
	code           int
	stdout, stderr string
	journal        []map[string]any
	elapsed        time.Duration
}

// mainTelemetryArgv returns the command argv (without globals) for a case.
func mainTelemetryArgv(command string) []string {
	switch command {
	case "report":
		return []string{"report", "--run", "tevel-a1", "--phase", "build"}
	case "pr":
		return []string{"pr", "--run", "tevel-a1", "--number", "7", "--url", "https://example.test/7"}
	case "done":
		return []string{"done", "--run", "tevel-a1", "--number", "8"}
	case "ask":
		return []string{"ask", "--run", "tevel-a1", "--question", "which?", "--no-wait"}
	case "report-fails":
		return []string{"report", "--phase", "build"}
	}
	panic("unknown case " + command)
}

// mainTelemetryJournal reads the run journal with ts dropped.
func mainTelemetryJournal(t *testing.T, state string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "runs", "tevel-a1", "journal.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("journal line %q: %v", line, err)
		}
		delete(rec, "ts")
		out = append(out, rec)
	}
	return out
}

// mainTelemetryRun runs one command either through run() or, when direct, through
// the handler table (the pre-change path), against a fresh state dir.
func mainTelemetryRun(t *testing.T, command string, direct bool) mainTelemetryOutcome {
	t.Helper()
	repo, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	argv := mainTelemetryArgv(command)
	var stdout, stderr bytes.Buffer
	start := time.Now()
	var code int
	if direct {
		handler := commandHandlers(options{repo: repo, stateDir: state}, &stdout, &stderr)[argv[0]]
		code = handler(argv[1:])
	} else {
		code = run(append([]string{"--repo", repo, "--state-dir", state}, argv...), &stdout, &stderr)
	}
	out := mainTelemetryOutcome{code, stdout.String(), stderr.String(), mainTelemetryJournal(t, state), time.Since(start)}
	// ask mints a random question id; mask it (in stdout and the journal) so
	// two runs of the same argv are comparable.
	for _, rec := range out.journal {
		if data, ok := rec["data"].(map[string]any); ok {
			if id, ok := data["question_id"].(string); ok {
				out.stdout = strings.ReplaceAll(out.stdout, id, "<question-id>")
				data["question_id"] = "<question-id>"
			}
		}
	}
	return out
}

func TestTelemetryModeIsLongLivedOnlyForLoopServeAndAttach(t *testing.T) {
	for _, c := range []string{"loop", "serve", "attach"} {
		if got := telemetryMode(c); got != telemetry.LongLived {
			t.Errorf("telemetryMode(%q) = %v, want LongLived", c, got)
		}
	}
	for _, c := range []string{"tick"} {
		if got := telemetryMode(c); got != telemetry.ShortLived {
			t.Errorf("telemetryMode(%q) = %v, want ShortLived", c, got)
		}
	}
}

func TestEveryCommandExitsWithinBudgetWhenTheEndpointNeverAnswers(t *testing.T) {
	mainTelemetryClearEnv(t)
	baseline := map[string]int{}
	for _, c := range []string{"report", "pr", "done", "ask", "report-fails"} {
		baseline[c] = mainTelemetryRun(t, c, false).code
	}
	if baseline["report-fails"] == exitOK {
		t.Fatalf("the failing argv must exit non-zero, got %d", baseline["report-fails"])
	}
	addr, accepted := mainTelemetryListener(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+addr)
	for _, c := range []string{"report", "pr", "done", "ask"} {
		got := mainTelemetryRun(t, c, false)
		if got.code != baseline[c] || got.code != exitOK {
			t.Errorf("%s: code %d, baseline %d", c, got.code, baseline[c])
		}
		if got.elapsed >= 3*time.Second {
			t.Errorf("%s took %v, want < 3s", c, got.elapsed)
		}
	}
	// Fixture honesty: an export was really attempted against the silent endpoint.
	if accepted.Load() == 0 {
		t.Error("listener saw no connection: the timing assertions above are vacuous")
	}
	got := mainTelemetryRun(t, "report-fails", false)
	if got.code != baseline["report-fails"] || got.elapsed >= 3*time.Second {
		t.Errorf("failing report: code %d (baseline %d) in %v", got.code, baseline["report-fails"], got.elapsed)
	}
}

// mainTelemetryLogsServer answers 200 to every request and counts /v1/logs ones.
func mainTelemetryLogsServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var logs atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/logs" {
			logs.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, &logs
}

func TestCommandJournalAppendsReachTheLogEndpointBeforeExit(t *testing.T) {
	mainTelemetryClearEnv(t)
	server, logs := mainTelemetryLogsServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")
	if got := mainTelemetryRun(t, "report", false); got.code != exitOK {
		t.Fatalf("report exit %d stderr %q", got.code, got.stderr)
	}
	if logs.Load() < 1 {
		t.Fatal("no log export reached the endpoint before run returned")
	}
}

func TestCommandsBehaveIdenticallyWithNoEndpoint(t *testing.T) {
	mainTelemetryClearEnv(t)
	for _, c := range []string{"report", "pr", "done", "ask"} {
		t.Run(c, func(t *testing.T) {
			viaRun := mainTelemetryRun(t, c, false)
			direct := mainTelemetryRun(t, c, true)
			if viaRun.code != direct.code || viaRun.stdout != direct.stdout || viaRun.stderr != direct.stderr {
				t.Fatalf("run=%+v direct=%+v", viaRun, direct)
			}
			if len(viaRun.journal) == 0 {
				t.Fatal("fixture honesty: the command wrote no journal records")
			}
			if !reflect.DeepEqual(viaRun.journal, direct.journal) {
				t.Fatalf("journal differs:\nrun    %v\ndirect %v", viaRun.journal, direct.journal)
			}
			if strings.Contains(viaRun.stderr, "telemetry") {
				t.Fatalf("stderr mentions telemetry: %q", viaRun.stderr)
			}
		})
	}
}

func TestRunResetsTelemetryGlobalsAfterTheCommand(t *testing.T) {
	mainTelemetryClearEnv(t)
	server, logs := mainTelemetryLogsServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")
	mainTelemetryRun(t, "report", false)
	if logs.Load() < 1 {
		t.Fatal("fixture honesty: providers were never enabled")
	}
	if telemetry.Current().Enabled() {
		t.Fatal("telemetry.Current() is still enabled after run returned")
	}
}

// Weak but cheap: with a disabled Current() before and after, this can only
// catch an install that exports something; the request count is the real check.
func TestVersionAndUnknownSubcommandDoNotInstallTelemetry(t *testing.T) {
	mainTelemetryClearEnv(t)
	server, logs := mainTelemetryLogsServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")
	for _, argv := range [][]string{{"--version"}, {"bogus"}} {
		var stdout, stderr bytes.Buffer
		run(argv, &stdout, &stderr)
		if logs.Load() != 0 || telemetry.Current().Enabled() {
			t.Fatalf("%v installed telemetry (requests=%d)", argv, logs.Load())
		}
	}
}

// TestRunRegistersAReloadPreExecFlush proves run registers a reload pre-exec
// hook that force-flushes the installed providers — what a reloading loop's
// exec skips the deferred flush for — without tearing telemetry down, since a
// failed exec leaves the loop running; and clears the hook on return. The
// fake worker stands in for the loop: it emits a batched log record, drives
// the hook exactly as reload.Restart does right before syscall.Exec, then
// emits again as a loop whose exec failed would.
func TestRunRegistersAReloadPreExecFlush(t *testing.T) {
	mainTelemetryClearEnv(t)
	server, logs := mainTelemetryLogsServer(t)
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")
	var hooks []func()
	prevSet := setReloadPreExec
	setReloadPreExec = func(fn func()) { hooks = append(hooks, fn) }
	t.Cleanup(func() { setReloadPreExec = prevSet })
	var flushed, stillOn bool
	var afterHook int64
	prevRun := runWorker
	runWorker = func(worker.Options) int {
		installed := telemetry.Current()
		emitMainTelemetryLog("before reload")
		hooks[0]()
		afterHook = logs.Load()
		flushed = afterHook >= 1
		stillOn = telemetry.Current() == installed && installed.Enabled()
		emitMainTelemetryLog("after a failed exec")
		return exitOK
	}
	t.Cleanup(func() { runWorker = prevRun })

	repo := t.TempDir()
	argv := []string{"--repo", repo, "--state-dir", filepath.Join(t.TempDir(), "state"), "worker", "--run", "tevel-a1", "--spawn", "ab12cd34", "--", "true"}
	if code := run(argv, io.Discard, io.Discard); code != exitOK {
		t.Fatalf("worker exit %d", code)
	}
	if len(hooks) != 2 || hooks[0] == nil || hooks[1] != nil {
		t.Fatalf("hooks registered = %d (first nil=%v), want [flush, nil]", len(hooks), len(hooks) > 0 && hooks[0] == nil)
	}
	if !flushed || !stillOn {
		t.Fatalf("pre-exec hook: exported=%v, telemetry still installed=%v; want both", flushed, stillOn)
	}
	if got := logs.Load(); got <= afterHook {
		t.Fatalf("log exports = %d after return, want > %d: the record emitted after the hook was lost", got, afterHook)
	}
}

// emitMainTelemetryLog emits one log record with body through the current
// providers.
func emitMainTelemetryLog(body string) {
	var rec otellog.Record
	rec.SetBody(attribute.StringValue(body))
	telemetry.Current().Logger().Emit(context.Background(), rec)
}

// countingExporter is an sdkmetric.Exporter that counts Export calls and
// returns a configurable error.
type countingExporter struct {
	exports atomic.Int64
	err     error
}

func (e *countingExporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (e *countingExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (e *countingExporter) Export(context.Context, *metricdata.ResourceMetrics) error {
	e.exports.Add(1)
	return e.err
}

func (e *countingExporter) ForceFlush(context.Context) error { return nil }
func (e *countingExporter) Shutdown(context.Context) error   { return nil }

// failingSpanExporter is an sdktrace.SpanExporter whose every export fails.
type failingSpanExporter struct{}

func (failingSpanExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return errors.New("trace export failed")
}
func (failingSpanExporter) Shutdown(context.Context) error { return nil }

// failingLogExporter is an sdklog.Exporter whose every export fails.
type failingLogExporter struct{}

func (failingLogExporter) Export(context.Context, []sdklog.Record) error {
	return errors.New("log export failed")
}
func (failingLogExporter) Shutdown(context.Context) error   { return nil }
func (failingLogExporter) ForceFlush(context.Context) error { return nil }

// countForceFlushExports runs forceFlushTelemetry over providers whose metric
// exporter returns metricErr, plus a batched trace or log pipeline whose
// exporter always fails when failing is "trace" or "log", and returns the
// metric export count.
func countForceFlushExports(t *testing.T, metricErr error, failing string) int64 {
	t.Helper()
	ctx := context.Background()
	exp := &countingExporter{err: metricErr}
	pipe := telemetry.Pipeline{MetricReader: sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Hour))}
	switch failing {
	case "trace":
		pipe.SpanProcessor = sdktrace.NewBatchSpanProcessor(failingSpanExporter{}, sdktrace.WithBatchTimeout(time.Hour))
	case "log":
		pipe.LogProcessor = sdklog.NewBatchProcessor(failingLogExporter{}, sdklog.WithExportInterval(time.Hour))
	}
	p, err := telemetry.NewProviders(ctx,
		telemetry.Options{Mode: telemetry.ShortLived, ServiceName: "shachar", Version: "test"}, pipe)
	if err != nil {
		t.Fatalf("NewProviders: %v", err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	c, err := p.Meter().Int64Counter("test.reload.flush")
	if err != nil {
		t.Fatalf("Int64Counter: %v", err)
	}
	c.Add(ctx, 1)
	switch failing {
	case "trace":
		_, span := p.Tracer().Start(ctx, "test.reload.span")
		span.End()
	case "log":
		var rec otellog.Record
		rec.SetBody(attribute.StringValue("test.reload.log"))
		p.Logger().Emit(ctx, rec)
	}
	forceFlushTelemetry(p)
	return exp.exports.Load()
}

func TestForceFlushTelemetryCollectsTwiceWhenFirstSucceeds(t *testing.T) {
	if got := countForceFlushExports(t, nil, ""); got != 2 {
		t.Fatalf("exports = %d, want 2", got)
	}
}

func TestForceFlushTelemetrySkipsSecondCollectionOnError(t *testing.T) {
	if got := countForceFlushExports(t, errors.New("export failed"), ""); got != 1 {
		t.Fatalf("exports = %d, want 1", got)
	}
}

// TestForceFlushTelemetryCollectsTwiceWhenOnlyTraceOrLogFails proves a trace
// or log export failure does not skip the second metric collection: the gate
// is the metric export's own result, not the joined flush error.
func TestForceFlushTelemetryCollectsTwiceWhenOnlyTraceOrLogFails(t *testing.T) {
	for _, failing := range []string{"trace", "log"} {
		t.Run(failing, func(t *testing.T) {
			if got := countForceFlushExports(t, nil, failing); got != 2 {
				t.Fatalf("metric exports with a failing %s exporter = %d, want 2", failing, got)
			}
		})
	}
}

// repoTelemetryRun runs `report` against a fresh repo under an isolated HOME
// whose user-global otlp.env routes to globalAddr, with extra global flags, and
// lets prepare add a private otlp.env to the repo layout before the run.
func repoTelemetryRun(t *testing.T, globalAddr string, prepare func(layout config.Layout), flags ...string) {
	t.Helper()
	mainTelemetryClearEnv(t)
	t.Setenv("HOME", t.TempDir())
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	writeTelemetryEnv(t, filepath.Join(xdg, "shachar", "otlp.env"), "http://"+globalAddr)
	repo, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	if prepare != nil {
		layout, err := config.ResolveLayout(repo)
		if err != nil {
			t.Fatal(err)
		}
		prepare(layout)
	}
	argv := append([]string{"--repo", repo, "--state-dir", state}, flags...)
	var stdout, stderr bytes.Buffer
	if code := run(append(argv, mainTelemetryArgv("report")...), &stdout, &stderr); code != exitOK {
		t.Fatalf("report exited %d: %s", code, stderr.String())
	}
}

func writeTelemetryEnv(t *testing.T, path, endpoint string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("OTEL_EXPORTER_OTLP_ENDPOINT="+endpoint+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRepoTelemetryDisabledSendsNoOTLPTrafficDespiteGlobalOTLPFile(t *testing.T) {
	globalAddr, global := mainTelemetryListener(t)
	repoTelemetryRun(t, globalAddr, nil)
	if global.Load() == 0 {
		t.Fatal("fixture honesty: with telemetry enabled the global otlp.env must be used")
	}

	globalAddr, global = mainTelemetryListener(t)
	off := filepath.Join(t.TempDir(), "off.toml")
	if err := os.WriteFile(off, []byte("[telemetry]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoTelemetryRun(t, globalAddr, nil, "--config", off)
	if n := global.Load(); n != 0 {
		t.Fatalf("telemetry.enabled = false still opened %d connections to the global collector", n)
	}
}

func TestRepoPrivateOTLPFileOverridesTheGlobalOne(t *testing.T) {
	globalAddr, global := mainTelemetryListener(t)
	repoAddr, repo := mainTelemetryListener(t)
	repoTelemetryRun(t, globalAddr, func(layout config.Layout) {
		writeTelemetryEnv(t, filepath.Join(layout.RepoDir, "otlp.env"), "http://"+repoAddr)
	})
	if repo.Load() == 0 {
		t.Fatal("the repository's private otlp.env was not used")
	}
	if n := global.Load(); n != 0 {
		t.Fatalf("the global collector received %d connections despite the repository override", n)
	}
}

// The effective [telemetry] namespace reaches Install, which then picks the
// service name: no command hard-codes "shachar" over it.
func TestTelemetryOptionsCarryTheRepositoryNamespace(t *testing.T) {
	mainTelemetryClearEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "lotan.toml")
	if err := os.WriteFile(cfg, []byte("[telemetry]\nnamespace = \"lotan\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := telemetryOptions("report", options{repo: repo, config: cfg}); o.Disabled || o.Namespace != telemetry.NamespaceLotan || o.ServiceName != "" {
		t.Fatalf("telemetryOptions = %+v, want namespace lotan and no service-name override", o)
	}
	if o := telemetryOptions("report", options{repo: repo}); o.Namespace != telemetry.NamespaceTevel {
		t.Fatalf("default namespace = %q, want tevel", o.Namespace)
	}
}
