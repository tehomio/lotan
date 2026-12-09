package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// stubProcess stubs the hostname and PID seams, restoring them on cleanup.
func stubProcess(t *testing.T, host func() (string, error), pid int) {
	t.Helper()
	prevHost, prevPID := processHostname, processPID
	processHostname = host
	processPID = func() int { return pid }
	t.Cleanup(func() { processHostname, processPID = prevHost, prevPID })
}

func resourceValue(t *testing.T, kvs []attribute.KeyValue, key attribute.Key) (string, bool) {
	t.Helper()
	for _, kv := range kvs {
		if kv.Key == key {
			return kv.Value.String(), true
		}
	}
	return "", false
}

func TestMeterResourceCarriesProcessInstanceID(t *testing.T) {
	isolate(t)
	stubProcess(t, func() (string, error) { return "host-a", nil }, 4242)
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=shared,tevel.drain.epic=agentic,tevel.bead.id=b-1,tevel.run.id=r-1")
	reader := sdkmetric.NewManualReader()
	p, err := NewProviders(context.Background(), Options{Mode: ShortLived, Version: "1"}, Pipeline{
		SpanProcessor: sdktrace.NewSimpleSpanProcessor(tracetest.NewInMemoryExporter()),
		MetricReader:  reader,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := p.Meter().Int64Counter("tevel.test.count")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(context.Background(), 1)

	if got, ok := resourceValue(t, p.MeterResource().Attributes(), AttrServiceInstanceID); !ok || got != "host-a:4242" {
		t.Fatalf("MeterResource service.instance.id = %q (%v), want host-a:4242", got, ok)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	attrs := rm.Resource.Attributes()
	if got, ok := resourceValue(t, attrs, AttrServiceInstanceID); !ok || got != "host-a:4242" {
		t.Fatalf("collected service.instance.id = %q (%v), want host-a:4242", got, ok)
	}
	if got, _ := resourceValue(t, attrs, AttrDrainEpic); got != "agentic" {
		t.Fatalf("collected tevel.drain.epic = %q, want agentic", got)
	}
	for _, k := range []attribute.Key{AttrBeadID, AttrRunID} {
		if _, ok := resourceValue(t, p.MeterResource().Attributes(), k); ok {
			t.Fatalf("MeterResource carries %s", k)
		}
	}
	if got, ok := resourceValue(t, p.res.Attributes(), AttrServiceInstanceID); !ok || got != "shared" {
		t.Fatalf("trace/log resource service.instance.id = %q (%v), want shared", got, ok)
	}

	t.Run("unset env", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
		q, err := NewProviders(context.Background(), Options{Mode: ShortLived, Version: "1"}, Pipeline{
			MetricReader: sdkmetric.NewManualReader(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := resourceValue(t, q.res.Attributes(), AttrServiceInstanceID); ok {
			t.Fatalf("trace/log resource carries service.instance.id %q", got)
		}
	})
}

func TestProcessInstanceIDFallsBackToUnknownHost(t *testing.T) {
	cases := []struct {
		name string
		host func() (string, error)
		pid  int
		want string
	}{
		{"error", func() (string, error) { return "", errors.New("x") }, 4242, "unknown:4242"},
		{"empty", func() (string, error) { return "", nil }, 4242, "unknown:4242"},
		{"set", func() (string, error) { return "h", nil }, 7, "h:7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stubProcess(t, c.host, c.pid)
			if got := processInstanceID(); got != c.want {
				t.Fatalf("processInstanceID() = %q, want %q", got, c.want)
			}
		})
	}
}

// instanceChildEnvVar marks the child processes of
// TestTwoShacharProcessesNeverShareAMetricSeries.
const instanceChildEnvVar = "SHACHAR_TELEMETRY_INSTANCE_CHILD"

// runInstanceChild is the child-process body: record one counter and flush it.
func runInstanceChild(t *testing.T) {
	ctx := context.Background()
	p, _ := Install(ctx, Options{Mode: ShortLived, Version: "1"})
	ctr, err := p.Meter().Int64Counter("tevel.test.shared")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(ctx, 1, metric.WithAttributes(attribute.String("k", "v")))
	_ = p.Shutdown(ctx)
}

// metricsBodySink collects the bodies POSTed to /v1/metrics.
type metricsBodySink struct {
	mu     sync.Mutex
	bodies [][]byte
}

// readBody returns the request body, gunzipping it when needed.
func readBody(r *http.Request) ([]byte, error) {
	var rd io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		rd = gz
	}
	return io.ReadAll(rd)
}

func (s *metricsBodySink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := readBody(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/metrics" {
		s.mu.Lock()
		s.bodies = append(s.bodies, b)
		s.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

// startInstanceChild re-execs the test binary as a child exporting to endpoint.
func startInstanceChild(ctx context.Context, t *testing.T, endpoint string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTwoShacharProcessesNeverShareAMetricSeries$", "-test.count=1")
	cmd.Env = append(childEnv(),
		instanceChildEnvVar+"=1",
		"XDG_CONFIG_HOME="+t.TempDir(),
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT="+endpoint,
		"OTEL_RESOURCE_ATTRIBUTES=service.instance.id=shared,tevel.bead.id=b-1",
	)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	return cmd, &out
}

// waitInstanceChild reports a failed child exit with its output.
func waitInstanceChild(t *testing.T, name string, cmd *exec.Cmd, out *bytes.Buffer) {
	t.Helper()
	if err := cmd.Wait(); err != nil {
		t.Errorf("child %s: %v\n%s", name, err, out.String())
	}
}

// collectInstanceIDs checks every exported resource and returns the set of
// service.instance.id values seen.
func collectInstanceIDs(t *testing.T, bodies [][]byte) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	for _, b := range bodies {
		resources, err := otlpMetricsResources(b)
		if err != nil {
			t.Fatalf("decode body: %v", err)
		}
		for _, res := range resources {
			got[checkExportedResource(t, res)] = true
		}
	}
	return got
}

// checkExportedResource asserts one exported resource and returns its instance id.
func checkExportedResource(t *testing.T, res map[string]string) string {
	t.Helper()
	id, ok := res["service.instance.id"]
	if !ok {
		t.Fatalf("exported resource has no service.instance.id: %v", res)
	}
	if id == "shared" {
		t.Fatalf("exported resource kept the inherited service.instance.id: %v", res)
	}
	if _, ok := res["tevel.bead.id"]; ok {
		t.Fatalf("exported resource carries tevel.bead.id: %v", res)
	}
	return id
}

// checkInstanceIDs asserts got is exactly two ids, including both <host>:<pid>.
func checkInstanceIDs(t *testing.T, got map[string]bool, pids ...int) {
	t.Helper()
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	if len(got) != 2 {
		t.Fatalf("got %d distinct service.instance.id values %v, want 2", len(got), got)
	}
	for _, pid := range pids {
		if !got[host+":"+strconv.Itoa(pid)] {
			t.Fatalf("service.instance.id set = %v, missing %s:%d", got, host, pid)
		}
	}
}

// TestTwoShacharProcessesNeverShareAMetricSeries starts two real processes that
// record the same counter with the same attributes and an inherited, shared
// service.instance.id, and checks the OTLP metrics they export carry distinct
// service.instance.id values equal to "<host>:<pid>".
func TestTwoShacharProcessesNeverShareAMetricSeries(t *testing.T) {
	if os.Getenv(instanceChildEnvVar) == "1" {
		runInstanceChild(t)
		return
	}
	isolate(t)
	sink := &metricsBodySink{}
	srv := httptest.NewServer(sink)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	endpoint := srv.URL + "/v1/metrics"
	cmdA, outA := startInstanceChild(ctx, t, endpoint)
	cmdB, outB := startInstanceChild(ctx, t, endpoint)
	waitInstanceChild(t, "A", cmdA, outA)
	waitInstanceChild(t, "B", cmdB, outB)
	if t.Failed() {
		return
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	got := collectInstanceIDs(t, sink.bodies)
	checkInstanceIDs(t, got, cmdA.Process.Pid, cmdB.Process.Pid)
}
