package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// otelEnv is every OTEL_* variable Install, the resource detector and the
// exporters read that a test could inherit from its environment.
var otelEnv = []string{
	"OTEL_SDK_DISABLED",
	"OTEL_SERVICE_NAME",
	"OTEL_RESOURCE_ATTRIBUTES",
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_PROTOCOL",
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
	"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
	"OTEL_EXPORTER_OTLP_HEADERS",
	"OTEL_EXPORTER_OTLP_TRACES_HEADERS",
	"OTEL_EXPORTER_OTLP_METRICS_HEADERS",
	"OTEL_EXPORTER_OTLP_LOGS_HEADERS",
	"OTEL_EXPORTER_OTLP_TIMEOUT",
	"OTEL_EXPORTER_OTLP_COMPRESSION",
	"OTEL_EXPORTER_OTLP_INSECURE",
	"OTEL_EXPORTER_OTLP_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_CLIENT_KEY",
	"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_TRACES_CLIENT_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_TRACES_CLIENT_KEY",
	"OTEL_EXPORTER_OTLP_METRICS_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_METRICS_CLIENT_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_METRICS_CLIENT_KEY",
	"OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE",
	"OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY",
}

// syncBuffer is a mutex-guarded stderr capture.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// isolate clears the OTEL_* environment, captures stderr and restores
// Current when the test ends.
func isolate(t *testing.T) *syncBuffer {
	t.Helper()
	for _, name := range otelEnv {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	buf := &syncBuffer{}
	prevErr := stderr
	stderr = buf
	prevCur := current.Load()
	t.Cleanup(func() {
		stderr = prevErr
		current.Store(prevCur)
	})
	return buf
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Telemetry is never fatal (R11)
func TestDisabledWhenNoEndpoint(t *testing.T) {
	buf := isolate(t)
	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
	if err != nil {
		t.Fatalf("Install error = %v, want nil", err)
	}
	if p != Disabled() {
		t.Fatalf("Install returned %p, want Disabled() %p", p, Disabled())
	}
	if p.Enabled() {
		t.Fatal("Enabled() = true with no endpoint")
	}
	_, span := p.Tracer().Start(context.Background(), "x")
	if span.IsRecording() || span.SpanContext().IsValid() {
		t.Fatalf("span recording=%v valid=%v, want a non-recording invalid span", span.IsRecording(), span.SpanContext().IsValid())
	}
	span.End()
	if _, ok := p.Meter().(metricnoop.Meter); !ok {
		t.Fatalf("Meter() is %T, want metric noop", p.Meter())
	}
	ctr, err := p.Meter().Int64Counter("c")
	if err != nil {
		t.Fatalf("noop counter: %v", err)
	}
	ctr.Add(context.Background(), 1)
	if _, ok := p.Logger().(lognoop.Logger); !ok {
		t.Fatalf("Logger() is %T, want log noop", p.Logger())
	}
	var rec log.Record
	rec.SetBody(attribute.StringValue("x"))
	p.Logger().Emit(context.Background(), rec)
	start := time.Now()
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	if d := time.Since(start); d >= 100*time.Millisecond {
		t.Fatalf("Shutdown took %v", d)
	}
	if s := buf.String(); s != "" {
		t.Fatalf("stderr = %q, want empty", s)
	}
	if Current() != p {
		t.Fatal("Current() is not the returned Providers")
	}

	for _, v := range []string{"true", "TRUE", " True "} {
		t.Run("OTEL_SDK_DISABLED="+v, func(t *testing.T) {
			buf := isolate(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
			t.Setenv("OTEL_SDK_DISABLED", v)
			p, err := Install(context.Background(), Options{})
			if err != nil || p != Disabled() || p.Enabled() {
				t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
			}
			if Current() != Disabled() {
				t.Fatal("Current() is not Disabled()")
			}
			if s := buf.String(); s != "" {
				t.Fatalf("stderr = %q, want empty", s)
			}
		})
	}
}

// otlpSink records the path and X-Test header of every request.
type otlpSink struct {
	mu   sync.Mutex
	hits map[string][]string
}

func newOTLPSink(t *testing.T) (*otlpSink, *httptest.Server) {
	t.Helper()
	s := &otlpSink{hits: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if r.Method == http.MethodPost {
			s.hits[r.URL.Path] = append(s.hits[r.URL.Path], r.Header.Get("X-Test"))
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *otlpSink) headers(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits[path]...)
}

// emitAll records one span, one counter point and one log record.
func emitAll(t *testing.T, p *Providers) {
	t.Helper()
	_, span := p.Tracer().Start(context.Background(), "op")
	span.End()
	ctr, err := p.Meter().Int64Counter("lotan.test.count")
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	ctr.Add(context.Background(), 1)
	var rec log.Record
	rec.SetBody(attribute.StringValue("hello"))
	p.Logger().Emit(context.Background(), rec)
}

func resValue(p *Providers, k attribute.Key) string {
	v, _ := p.res.Set().Value(k)
	return v.String()
}

func TestInstallReadsStandardEnv(t *testing.T) {
	t.Run("general endpoint and headers", func(t *testing.T) {
		buf := isolate(t)
		sink, srv := newOTLPSink(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test=abc")
		p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
		if err != nil || !p.Enabled() {
			t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
		}
		emitAll(t, p)
		if err := p.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
			got := sink.headers(path)
			if len(got) == 0 {
				t.Errorf("no POST to %s", path)
			}
			for _, h := range got {
				if h != "abc" {
					t.Errorf("%s X-Test = %q, want abc", path, h)
				}
			}
		}
		if s := buf.String(); s != "" {
			t.Fatalf("stderr = %q", s)
		}
	})

	perSignal := []struct {
		signal, envVar, path string
		// others reports whether a signal other than this one got an SDK
		// provider.
		others func(p *Providers) bool
	}{
		{"traces", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "/custom/traces",
			func(p *Providers) bool { return p.meterProvider != nil || p.loggerProvider != nil }},
		{"metrics", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "/custom/metrics",
			func(p *Providers) bool { return p.tracerProvider != nil || p.loggerProvider != nil }},
		{"logs", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "/custom/logs",
			func(p *Providers) bool { return p.tracerProvider != nil || p.meterProvider != nil }},
	}
	for _, c := range perSignal {
		t.Run("per-signal endpoint only/"+c.signal, func(t *testing.T) {
			isolate(t)
			sink, srv := newOTLPSink(t)
			t.Setenv(c.envVar, srv.URL+c.path)
			p, err := Install(context.Background(), Options{Mode: ShortLived})
			if err != nil || !p.Enabled() {
				t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
			}
			if c.others(p) {
				t.Fatalf("another signal got an SDK provider with only a %s endpoint", c.signal)
			}
			emitAll(t, p)
			if err := p.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			if len(sink.headers(c.path)) == 0 {
				t.Errorf("no POST to %s", c.path)
			}
			sink.mu.Lock()
			defer sink.mu.Unlock()
			for path, hits := range sink.hits {
				if path != c.path {
					t.Errorf("%d POSTs to %s, want none", len(hits), path)
				}
			}
		})
	}

	t.Run("invalid endpoint", func(t *testing.T) {
		cases := []struct{ name, envVar, value string }{
			{"general malformed", "OTEL_EXPORTER_OTLP_ENDPOINT", "http://user:SECRET3@host:4318/v1/traces%zz"},
			{"traces no scheme", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "SECRET4host:4318"},
			{"metrics bad host", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://[::1SECRET5"},
			{"logs no host", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "/SECRET6/v1/logs"},
			// The log exporter reads the raw value untrimmed: a leading
			// space or tab sends it to its localhost default, a trailing
			// space lands in the URL path.
			{"general leading space", "OTEL_EXPORTER_OTLP_ENDPOINT", " http://127.0.0.1:1/SECRET7"},
			{"general trailing space", "OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1/SECRET9 "},
			{"logs leading space", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", " http://127.0.0.1:1/SECRET10"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				buf := isolate(t)
				t.Setenv(c.envVar, c.value)
				p, err := Install(context.Background(), Options{})
				if err == nil || p != Disabled() || Current() != Disabled() {
					t.Fatalf("Install = %p, %v; want Disabled() and an error", p, err)
				}
				s := buf.String()
				if strings.Count(s, "\n") != 1 || !strings.HasPrefix(s, "lotan: telemetry disabled: ") || !strings.Contains(s, c.envVar+" ") {
					t.Fatalf("stderr = %q, want one 'telemetry disabled' line naming %s", s, c.envVar)
				}
				if strings.Contains(s, "SECRET") || strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("stderr %q or error %q echoes the endpoint value", s, err)
				}
			})
		}
	})

	t.Run("unsupported protocol", func(t *testing.T) {
		buf := isolate(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json")
		p, err := Install(context.Background(), Options{})
		if err == nil || p != Disabled() || Current() != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled() and an error", p, err)
		}
		s := buf.String()
		if strings.Count(s, "\n") != 1 || !strings.HasSuffix(s, "\n") || !strings.Contains(s, "OTEL_EXPORTER_OTLP_PROTOCOL") {
			t.Fatalf("stderr = %q, want one line naming OTEL_EXPORTER_OTLP_PROTOCOL", s)
		}
	})

	t.Run("resource attributes and service name", func(t *testing.T) {
		isolate(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "lotan.bead.id=b-1,lotan.component=agent,lotan.version=evil")
		t.Setenv("OTEL_SERVICE_NAME", "custom")
		p, err := Install(context.Background(), Options{Mode: ShortLived, ServiceName: "ignored", Version: "1.2.3"})
		if err != nil {
			t.Fatalf("Install: %v", err)
		}
		defer func() { _ = p.Shutdown(context.Background()) }()
		want := map[attribute.Key]string{
			AttrServiceName:      "custom",
			AttrBeadID:           "b-1",
			AttrComponent:        ComponentCLI,
			AttrLotanVersion:     "1.2.3",
			AttrServiceVersion:   "1.2.3",
			AttrServiceNamespace: "lotan",
		}
		for k, v := range want {
			if got := resValue(p, k); got != v {
				t.Errorf("resource %s = %q, want %q", k, got, v)
			}
		}
		pl, err := Install(context.Background(), Options{Mode: LongLived, Version: "1.2.3"})
		if err != nil {
			t.Fatalf("Install LongLived: %v", err)
		}
		defer func() { _ = pl.Shutdown(context.Background()) }()
		if got := resValue(pl, AttrComponent); got != ComponentScheduler {
			t.Errorf("LongLived component = %q, want %q", got, ComponentScheduler)
		}
	})

	t.Run("malformed resource attributes", func(t *testing.T) {
		buf := isolate(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "=x,%zz=1,novalue")
		p, err := Install(context.Background(), Options{})
		if err == nil || p != Disabled() || Current() != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled() and an error", p, err)
		}
		s := buf.String()
		if strings.Count(s, "\n") != 1 || !strings.HasPrefix(s, "lotan: telemetry disabled: ") {
			t.Fatalf("stderr = %q, want one 'telemetry disabled' line", s)
		}
	})
}

// childEnvVar marks a re-executed test binary that runs Install for
// TestInstallNeverEchoesMalformedEnvValues.
const childEnvVar = "LOTAN_TELEMETRY_STDERR_CHILD"

// TestInstallNeverEchoesMalformedEnvValues runs Install in a child process,
// whose real stderr is what otel's default global logger would write to, with
// malformed header and endpoint values that carry secrets, and checks none of
// them reaches stderr.
func TestInstallNeverEchoesMalformedEnvValues(t *testing.T) {
	if os.Getenv(childEnvVar) == "1" {
		p, _ := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
		emitAll(t, p)
		_ = p.Shutdown(context.Background())
		return
	}
	cases := []struct {
		name string
		env  []string
	}{
		{"header without '='", []string{
			"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1",
			"OTEL_EXPORTER_OTLP_HEADERS=Authorization Bearer sk-SECRET1",
		}},
		{"header with a bad escape", []string{
			"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1",
			"OTEL_EXPORTER_OTLP_TRACES_HEADERS=%zzSECRET2",
			"OTEL_EXPORTER_OTLP_METRICS_HEADERS=x-key=%zzSECRET2",
		}},
		{"endpoint with a password", []string{
			"OTEL_EXPORTER_OTLP_ENDPOINT=http://user:SECRET3@host:4318/v1/traces%zz",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInstallNeverEchoesMalformedEnvValues$", "-test.count=1")
			cmd.Env = append(append(childEnv(), childEnvVar+"=1", "XDG_CONFIG_HOME="+t.TempDir()), c.env...)
			var out, errOut bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errOut
			if err := cmd.Run(); err != nil {
				t.Fatalf("child: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
			}
			if s := errOut.String(); strings.Contains(s, "SECRET") {
				t.Fatalf("child stderr echoes a secret: %q", s)
			}
		})
	}
}

// childEnv is the test's environment without any OTEL_* variable.
func childEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OTEL_") {
			out = append(out, kv)
		}
	}
	return out
}

func TestDeriveSpanIDIsStableAndNonZero(t *testing.T) {
	tid := NewTraceID()
	other := NewTraceID()
	if tid == other {
		t.Fatal("NewTraceID returned the same id twice")
	}
	if !tid.IsValid() {
		t.Fatal("NewTraceID returned an invalid id")
	}
	first := DeriveSpanID(tid, IdentityRun)
	if again := DeriveSpanID(tid, IdentityRun); again != first {
		t.Fatal("DeriveSpanID is not stable")
	}
	idents := []string{IdentityRun, IdentityWorker("a"), IdentityStep(1), IdentityWorkflow("m")}
	seen := map[trace.SpanID]string{}
	for _, ident := range idents {
		id := DeriveSpanID(tid, ident)
		if !id.IsValid() {
			t.Fatalf("DeriveSpanID(%q) is invalid", ident)
		}
		if prev, dup := seen[id]; dup {
			t.Fatalf("DeriveSpanID(%q) == DeriveSpanID(%q)", ident, prev)
		}
		seen[id] = ident
	}
	if DeriveSpanID(tid, IdentityRun) == DeriveSpanID(other, IdentityRun) {
		t.Fatal("two trace ids derived the same span id")
	}
	if got, want := nonZeroSpanID([8]byte{}), (trace.SpanID{0, 0, 0, 0, 0, 0, 0, 1}); got != want {
		t.Fatalf("nonZeroSpanID(zero) = %v, want %v", got, want)
	}
	in := [8]byte{1, 2, 3, 4, 5, 6, 7, 0}
	if got := nonZeroSpanID(in); got != trace.SpanID(in) {
		t.Fatalf("nonZeroSpanID(%v) = %v, want unchanged", in, got)
	}
}

// otlpLenField is one length-delimited field of a protobuf message.
type otlpLenField struct {
	num  uint64
	data []byte
}

// otlpVarint decodes the base-128 varint at the start of b.
func otlpVarint(b []byte) (uint64, int, error) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1, nil
		}
	}
	return 0, 0, errors.New("truncated varint")
}

// otlpLenFields returns the length-delimited fields of the protobuf message
// b, skipping every other wire type. It is a minimal decoder so the test
// needs no protobuf module of its own.
func otlpLenFields(b []byte) ([]otlpLenField, error) {
	var out []otlpLenField
	for len(b) > 0 {
		tag, n, err := otlpVarint(b)
		if err != nil {
			return nil, err
		}
		b = b[n:]
		switch tag & 7 {
		case 0:
			_, n, err = otlpVarint(b)
			if err != nil {
				return nil, err
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return nil, errors.New("truncated fixed64")
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return nil, errors.New("truncated fixed32")
			}
			b = b[4:]
		case 2:
			l, n, err := otlpVarint(b)
			if err != nil {
				return nil, err
			}
			b = b[n:]
			if uint64(len(b)) < l {
				return nil, errors.New("truncated length-delimited field")
			}
			out = append(out, otlpLenField{num: tag >> 3, data: b[:l]})
			b = b[l:]
		default:
			return nil, fmt.Errorf("unsupported wire type %d", tag&7)
		}
	}
	return out, nil
}

// otlpMetricsResources decodes an ExportMetricsServiceRequest body and
// returns the string attributes of each ResourceMetrics' resource
// (request.resource_metrics=1 -> resource=1 -> attributes=1 -> KeyValue
// key=1, value=2 -> AnyValue string_value=1).
func otlpMetricsResources(body []byte) ([]map[string]string, error) {
	rms, err := otlpLenFields(body)
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for _, rm := range rms {
		if rm.num != 1 {
			continue
		}
		attrs := map[string]string{}
		fields, err := otlpLenFields(rm.data)
		if err != nil {
			return nil, err
		}
		for _, res := range fields {
			if res.num != 1 {
				continue
			}
			kvs, err := otlpLenFields(res.data)
			if err != nil {
				return nil, err
			}
			for _, kv := range kvs {
				if kv.num != 1 {
					continue
				}
				parts, err := otlpLenFields(kv.data)
				if err != nil {
					return nil, err
				}
				var key, val string
				for _, part := range parts {
					switch part.num {
					case 1:
						key = string(part.data)
					case 2:
						anys, err := otlpLenFields(part.data)
						if err != nil {
							return nil, err
						}
						for _, a := range anys {
							if a.num == 1 {
								val = string(a.data)
							}
						}
					}
				}
				attrs[key] = val
			}
		}
		out = append(out, attrs)
	}
	return out, nil
}

// TestInstallStripsSessionIDsFromExportedMetrics drives the real Install
// path against an OTLP/HTTP sink and decodes what arrives at /v1/metrics:
// the metric SDK re-merges OTEL_RESOURCE_ATTRIBUTES into its resource, so
// only the exporter wrapper Install puts under the periodic reader keeps the
// session ids off the wire.
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Metrics carry no session identifiers (R5)
func TestInstallStripsSessionIDsFromExportedMetrics(t *testing.T) {
	isolate(t)
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rd io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			rd = gz
		}
		b, err := io.ReadAll(rd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/metrics" {
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srv.URL+"/v1/metrics")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "lotan.bead.id=b-1,lotan.run.id=r-1,lotan.drain.epic=agentic")
	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "4.5.6"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	ctr, err := p.Meter().Int64Counter("lotan.test.count")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(context.Background(), 1)
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("no POST to /v1/metrics")
	}
	seen := 0
	for _, body := range bodies {
		resources, err := otlpMetricsResources(body)
		if err != nil {
			t.Fatalf("decode /v1/metrics body: %v", err)
		}
		for _, attrs := range resources {
			seen++
			for _, k := range []attribute.Key{AttrBeadID, AttrRunID} {
				if v, ok := attrs[string(k)]; ok {
					t.Errorf("exported metric resource carries %s=%q", k, v)
				}
			}
			if got := attrs[string(AttrDrainEpic)]; got != "agentic" {
				t.Errorf("exported metric resource %s = %q, want agentic", AttrDrainEpic, got)
			}
			if got := attrs[string(AttrLotanVersion)]; got != "4.5.6" {
				t.Errorf("exported metric resource %s = %q, want 4.5.6", AttrLotanVersion, got)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no resource_metrics in any /v1/metrics body")
	}
}

// stuckProcessor is a span processor whose flush and shutdown ignore their
// context and never return until released.
type stuckProcessor struct{ release chan struct{} }

func (stuckProcessor) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (stuckProcessor) OnEnd(sdktrace.ReadOnlySpan)                     {}
func (s stuckProcessor) Shutdown(context.Context) error                { <-s.release; return nil }
func (s stuckProcessor) ForceFlush(context.Context) error              { <-s.release; return nil }

// TestShutdownStopsWaitingAtTheBudget proves Shutdown returns at its budget
// even when an SDK call ignores its context and never returns.
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Telemetry is never fatal (R11)
func TestShutdownStopsWaitingAtTheBudget(t *testing.T) {
	isolate(t)
	stuck := stuckProcessor{release: make(chan struct{})}
	t.Cleanup(func() { close(stuck.release) })
	p, err := NewProviders(context.Background(), Options{Mode: ShortLived}, Pipeline{SpanProcessor: stuck})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = p.Shutdown(context.Background())
	d := time.Since(start)
	if d >= 3*time.Second || d < p.budget {
		t.Fatalf("Shutdown took %v, want about the %v budget", d, p.budget)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want context.DeadlineExceeded", err)
	}
	if err2 := p.Shutdown(context.Background()); err2 != err {
		t.Fatalf("second Shutdown = %v, want the first result %v", err2, err)
	}
}

// connCounter is a loopback TCP listener that counts the connections it
// accepts and closes each at once.
type connCounter struct {
	addr  string
	conns atomic.Int32
}

func newConnCounter(t *testing.T) *connCounter {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &connCounter{addr: lis.Addr().String()}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			c.conns.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = lis.Close() })
	return c
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log while disabled (R13)
func TestInstallLocalLogNoNetwork(t *testing.T) {
	for _, protocol := range []string{"http/protobuf", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			buf := isolate(t)
			dir := localLogHome(t)
			lis := newConnCounter(t)
			endpoint := "http://" + lis.addr
			for _, name := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"} {
				t.Setenv(name, endpoint)
			}
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocol)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20s3cr3t")
			t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "x-api-key=s3cr3t")
			writeOTLPConfig(t, markerFile(), 0o600)
			p, err := installAndFlush(t)
			if err != nil || !p.Enabled() {
				t.Fatalf("Install = enabled %v, %v; want enabled, nil", p.Enabled(), err)
			}
			if n := lis.conns.Load(); n != 0 {
				t.Fatalf("listener accepted %d connections, want 0", n)
			}
			for _, name := range []string{"traces.jsonl", "metrics.jsonl", "logs.jsonl"} {
				if lines := installedLocalLog(t, dir, name); strings.Contains(strings.Join(lines, "\n"), "s3cr3t") {
					t.Fatalf("%s carries a header or credential", name)
				}
			}
			if s := buf.String(); s != "" {
				t.Fatalf("stderr = %q, want empty", s)
			}
		})
	}
}

func TestInstallGRPCExport(t *testing.T) {
	t.Run("file protocol and headers", func(t *testing.T) {
		buf := isolate(t)
		c := &grpcCollector{}
		addr := startGRPCCollector(t, c, nil)
		writeOTLPConfig(t, fileContent("http://"+addr, "OTEL_EXPORTER_OTLP_PROTOCOL=grpc", "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
		p, err := installAndFlush(t)
		if err != nil || !p.Enabled() {
			t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
		}
		for _, sig := range []string{otlpSignalTraces, otlpSignalMetrics, otlpSignalLogs} {
			calls := c.received(sig)
			if len(calls) == 0 {
				t.Fatalf("collector got no %s export", sig)
			}
			for _, call := range calls {
				if got := call.md.Get("authorization"); len(got) != 1 || got[0] != "Bearer FILESECRET" || call.tls {
					t.Fatalf("%s metadata authorization = %v, tls %v; want [Bearer FILESECRET] in plaintext", sig, got, call.tls)
				}
			}
		}
		if s := buf.String(); s != "" {
			t.Fatalf("stderr = %q, want empty", s)
		}
	})
	t.Run("env protocol", func(t *testing.T) {
		isolate(t)
		c := &grpcCollector{}
		addr := startGRPCCollector(t, c, nil)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+addr)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test=envtok")
		p, err := installAndFlush(t)
		if err != nil || !p.Enabled() {
			t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
		}
		for _, sig := range []string{otlpSignalTraces, otlpSignalMetrics, otlpSignalLogs} {
			calls := c.received(sig)
			if len(calls) == 0 || len(calls[0].md.Get("x-test")) != 1 || calls[0].md.Get("x-test")[0] != "envtok" {
				t.Fatalf("collector %s calls = %v, want x-test=envtok metadata", sig, calls)
			}
		}
	})
	t.Run("endpoint with a path", func(t *testing.T) {
		buf := isolate(t)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1/v1/SECRETPATH")
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
		p, err := Install(context.Background(), Options{})
		if err == nil || p != Disabled() || Current() != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled() and an error", p, err)
		}
		s := buf.String()
		if strings.Count(s, "\n") != 1 || !strings.Contains(s, "OTEL_EXPORTER_OTLP_ENDPOINT") || strings.Contains(s, "SECRETPATH") {
			t.Fatalf("stderr = %q, want one line naming the key and not the value", s)
		}
	})
}
