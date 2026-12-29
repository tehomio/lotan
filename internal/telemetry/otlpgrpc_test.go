package telemetry

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// grpcSecretMarker stands in for a credential or for collector-controlled
// text; no exporter error may contain it.
const grpcSecretMarker = "MARKER-GRPC-SECRET"

// grpcCall is one export request the collector received.
type grpcCall struct {
	signal string
	md     metadata.MD
	tls    bool
	// clientCert reports that the peer presented a verified client certificate.
	clientCert bool
}

// grpcCollector is an in-process OTLP gRPC collector for the three signals.
// reply decides each request's outcome; partial, when set, is returned as the
// response's partial-success message.
type grpcCollector struct {
	coltracepb.UnimplementedTraceServiceServer
	colmetricspb.UnimplementedMetricsServiceServer
	collogspb.UnimplementedLogsServiceServer

	reply   func(ctx context.Context) error
	partial string

	mu    sync.Mutex
	calls []grpcCall
}

func (c *grpcCollector) record(ctx context.Context, signal string) error {
	call := grpcCall{signal: signal}
	call.md, _ = metadata.FromIncomingContext(ctx)
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			call.tls = true
			call.clientCert = len(info.State.VerifiedChains) > 0
		}
	}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	c.mu.Unlock()
	if c.reply != nil {
		return c.reply(ctx)
	}
	return nil
}

// received returns the calls for signal so far.
func (c *grpcCollector) received(signal string) []grpcCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []grpcCall
	for _, call := range c.calls {
		if call.signal == signal {
			out = append(out, call)
		}
	}
	return out
}

func (c *grpcCollector) Export(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	if err := c.record(ctx, otlpSignalTraces); err != nil {
		return nil, err
	}
	resp := &coltracepb.ExportTraceServiceResponse{}
	if c.partial != "" {
		resp.PartialSuccess = &coltracepb.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: c.partial}
	}
	return resp, nil
}

// grpcMetricsService and grpcLogsService give the collector the Export
// method of the other two services, whose names collide with the trace one.
type (
	grpcMetricsService struct{ *grpcCollector }
	grpcLogsService    struct{ *grpcCollector }
)

func (s grpcMetricsService) Export(ctx context.Context, _ *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	if err := s.record(ctx, otlpSignalMetrics); err != nil {
		return nil, err
	}
	resp := &colmetricspb.ExportMetricsServiceResponse{}
	if s.partial != "" {
		resp.PartialSuccess = &colmetricspb.ExportMetricsPartialSuccess{RejectedDataPoints: 1, ErrorMessage: s.partial}
	}
	return resp, nil
}

func (s grpcLogsService) Export(ctx context.Context, _ *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	if err := s.record(ctx, otlpSignalLogs); err != nil {
		return nil, err
	}
	resp := &collogspb.ExportLogsServiceResponse{}
	if s.partial != "" {
		resp.PartialSuccess = &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: 1, ErrorMessage: s.partial}
	}
	return resp, nil
}

// startGRPCCollector serves c on a loopback port, over TLS when tlsCfg is
// non-nil, and returns its host:port.
func startGRPCCollector(t *testing.T, c *grpcCollector, tlsCfg *tls.Config) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if tlsCfg != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}
	srv := grpc.NewServer(opts...)
	coltracepb.RegisterTraceServiceServer(srv, c)
	colmetricspb.RegisterMetricsServiceServer(srv, grpcMetricsService{c})
	collogspb.RegisterLogsServiceServer(srv, grpcLogsService{c})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// genLoopbackServerCert returns a self-signed server certificate for
// 127.0.0.1 and the path of its PEM, which serves as the CA file.
func genLoopbackServerCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "collector"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		writePEM(t, "collector-ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// grpcSignalCase drives one signal's gRPC constructor and a single export.
type grpcSignalCase struct {
	signal string
	// export builds the signal's exporter for endpoint under pol and headers,
	// exports one item and shuts the exporter down. It returns the
	// constructor's error, else the export's.
	export func(t *testing.T, pol exportPolicy, endpoint string, headers map[string]string) error
}

// shutdownGRPC shuts an exporter down, bounded, ignoring the result: the
// export result is what the tests check.
func shutdownGRPC(shutdown func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = shutdown(ctx)
}

var grpcSignalCases = []grpcSignalCase{
	{otlpSignalTraces, func(t *testing.T, pol exportPolicy, endpoint string, headers map[string]string) error {
		t.Helper()
		exp, err := newOTLPGRPCSpanExporter(context.Background(), pol, endpoint, headers)
		if err != nil {
			return err
		}
		defer shutdownGRPC(exp.Shutdown)
		span := tracetest.SpanStub{Name: "s"}.Snapshot()
		return exp.ExportSpans(context.Background(), []sdktrace.ReadOnlySpan{span})
	}},
	{otlpSignalMetrics, func(t *testing.T, pol exportPolicy, endpoint string, headers map[string]string) error {
		t.Helper()
		exp, err := newOTLPGRPCMetricExporter(context.Background(), pol, endpoint, headers)
		if err != nil {
			return err
		}
		defer shutdownGRPC(exp.Shutdown)
		rm := &metricdata.ResourceMetrics{
			Resource: resource.Empty(),
			ScopeMetrics: []metricdata.ScopeMetrics{{Metrics: []metricdata.Metrics{{
				Name: "m",
				Data: metricdata.Gauge[int64]{DataPoints: []metricdata.DataPoint[int64]{{Value: 1}}},
			}}}},
		}
		return exp.Export(context.Background(), rm)
	}},
	{otlpSignalLogs, func(t *testing.T, pol exportPolicy, endpoint string, headers map[string]string) error {
		t.Helper()
		exp, err := newOTLPGRPCLogExporter(context.Background(), pol, endpoint, headers)
		if err != nil {
			return err
		}
		defer shutdownGRPC(exp.Shutdown)
		var r sdklog.Record
		r.SetBody(attribute.StringValue("l"))
		return exp.Export(context.Background(), []sdklog.Record{r})
	}},
}

// testGRPCPolicy is a retry-off policy whose timeout bounds a test's wait.
var testGRPCPolicy = exportPolicy{timeout: 5 * time.Second}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Export protocol (R13)
func TestOTLPGRPCExportsEachSignalWithEnvHeadersAsMetadata(t *testing.T) {
	isolate(t)
	c := &grpcCollector{}
	endpoint := "http://" + startGRPCCollector(t, c, nil)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-otlp-test=env-value,Authorization=Bearer%20env-token")
	for _, sc := range grpcSignalCases {
		t.Run(sc.signal, func(t *testing.T) {
			if err := sc.export(t, testGRPCPolicy, endpoint, nil); err != nil {
				t.Fatalf("export: %v", err)
			}
			calls := c.received(sc.signal)
			if len(calls) != 1 {
				t.Fatalf("collector got %d %s requests, want 1", len(calls), sc.signal)
			}
			md := calls[0].md
			if got := md.Get("x-otlp-test"); len(got) != 1 || got[0] != "env-value" {
				t.Fatalf("metadata x-otlp-test = %q, want [env-value]", got)
			}
			if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer env-token" {
				t.Fatalf("metadata authorization = %q, want [Bearer env-token]", got)
			}
			if calls[0].tls {
				t.Fatal("http endpoint was dialled over TLS")
			}
		})
	}
}

func TestOTLPGRPCExplicitHeadersReplaceEnvHeaders(t *testing.T) {
	isolate(t)
	c := &grpcCollector{}
	endpoint := "http://" + startGRPCCollector(t, c, nil)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-otlp-test=env-value")
	for _, sc := range grpcSignalCases {
		t.Run(sc.signal, func(t *testing.T) {
			if err := sc.export(t, testGRPCPolicy, endpoint, map[string]string{"X-File": "file-value"}); err != nil {
				t.Fatalf("export: %v", err)
			}
			calls := c.received(sc.signal)
			if len(calls) != 1 {
				t.Fatalf("collector got %d %s requests, want 1", len(calls), sc.signal)
			}
			if got := calls[0].md.Get("x-file"); len(got) != 1 || got[0] != "file-value" {
				t.Fatalf("metadata x-file = %q, want [file-value]", got)
			}
			if got := calls[0].md.Get("x-otlp-test"); len(got) != 0 {
				t.Fatalf("metadata x-otlp-test = %q, want none once headers are given", got)
			}
		})
	}
}

func TestOTLPGRPCHTTPSUsesTLSFromTheOTLPEnvironment(t *testing.T) {
	cert, caPath := genLoopbackServerCert(t)
	unrelated, _, _ := genClientPair(t)
	for _, sc := range grpcSignalCases {
		t.Run(sc.signal+"/system roots do not trust the collector", func(t *testing.T) {
			isolate(t)
			c := &grpcCollector{}
			endpoint := "https://" + startGRPCCollector(t, c, &tls.Config{Certificates: []tls.Certificate{cert}})
			err := sc.export(t, testGRPCPolicy, endpoint, nil)
			if err == nil {
				t.Fatal("export succeeded against an untrusted collector")
			}
			if n := len(c.received(sc.signal)); n != 0 {
				t.Fatalf("collector got %d requests over an untrusted handshake", n)
			}
		})
		t.Run(sc.signal+"/generic certificate", func(t *testing.T) {
			isolate(t)
			c := &grpcCollector{}
			endpoint := "https://" + startGRPCCollector(t, c, &tls.Config{Certificates: []tls.Certificate{cert}})
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caPath)
			if err := sc.export(t, testGRPCPolicy, endpoint+"/", nil); err != nil {
				t.Fatalf("export: %v", err)
			}
			calls := c.received(sc.signal)
			if len(calls) != 1 || !calls[0].tls {
				t.Fatalf("calls = %+v, want one TLS request", calls)
			}
		})
		t.Run(sc.signal+"/signal certificate overrides generic", func(t *testing.T) {
			isolate(t)
			c := &grpcCollector{}
			endpoint := "https://" + startGRPCCollector(t, c, &tls.Config{Certificates: []tls.Certificate{cert}})
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", unrelated)
			t.Setenv("OTEL_EXPORTER_OTLP_"+sc.signal+"_CERTIFICATE", caPath)
			if err := sc.export(t, testGRPCPolicy, endpoint, nil); err != nil {
				t.Fatalf("export: %v", err)
			}
			if calls := c.received(sc.signal); len(calls) != 1 || !calls[0].tls {
				t.Fatalf("calls = %+v, want one TLS request", calls)
			}
		})
		t.Run(sc.signal+"/client certificate", func(t *testing.T) {
			isolate(t)
			certPath, keyPath, der := genClientPair(t)
			clientCA, err := x509.ParseCertificate(der)
			if err != nil {
				t.Fatal(err)
			}
			pool := x509.NewCertPool()
			pool.AddCert(clientCA)
			c := &grpcCollector{}
			endpoint := "https://" + startGRPCCollector(t, c, &tls.Config{
				Certificates: []tls.Certificate{cert},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    pool,
			})
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caPath)
			if err := sc.export(t, testGRPCPolicy, endpoint, nil); err == nil {
				t.Fatal("export without a client certificate succeeded against a collector requiring one")
			}
			t.Setenv("OTEL_EXPORTER_OTLP_"+sc.signal+"_CLIENT_CERTIFICATE", certPath)
			t.Setenv("OTEL_EXPORTER_OTLP_"+sc.signal+"_CLIENT_KEY", keyPath)
			if err := sc.export(t, testGRPCPolicy, endpoint, nil); err != nil {
				t.Fatalf("export with the env client certificate: %v", err)
			}
			if calls := c.received(sc.signal); len(calls) != 1 || !calls[0].clientCert {
				t.Fatalf("calls = %+v, want one request with a verified client certificate", calls)
			}
		})
	}
}

// TestOTLPGRPCHTTPIsPlaintextEvenWithEnvTLS pins that the scheme alone picks
// the transport: left to itself the gRPC exporter dials TLS to an http
// endpoint whenever an OTLP certificate variable is set.
func TestOTLPGRPCHTTPIsPlaintextEvenWithEnvTLS(t *testing.T) {
	_, caPath := genLoopbackServerCert(t)
	for _, sc := range grpcSignalCases {
		t.Run(sc.signal, func(t *testing.T) {
			isolate(t)
			c := &grpcCollector{}
			addr := startGRPCCollector(t, c, nil)
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", caPath)
			t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "false")
			if err := sc.export(t, testGRPCPolicy, "http://"+addr, nil); err != nil {
				t.Fatalf("http export: %v", err)
			}
			if calls := c.received(sc.signal); len(calls) != 1 || calls[0].tls {
				t.Fatalf("calls = %+v, want one plaintext request", calls)
			}
			if err := sc.export(t, testGRPCPolicy, "https://"+addr, nil); err == nil {
				t.Fatal("https export to a plaintext collector succeeded")
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Export protocol (R13)
func TestOTLPGRPCEndpointShape(t *testing.T) {
	isolate(t)
	rejected := []string{
		"",
		"127.0.0.1:4317",
		"grpc://127.0.0.1:4317",
		"https://127.0.0.1:4317/v1/traces",
		"https://user:" + grpcSecretMarker + "@127.0.0.1:4317",
		"https://127.0.0.1:4317?token=" + grpcSecretMarker,
		"https://127.0.0.1:4317#" + grpcSecretMarker,
		"https://127.0.0.1:4317/?",
		"https:///",
	}
	accepted := []string{"https://127.0.0.1:4317", "https://127.0.0.1:4317/", "http://127.0.0.1", "http://[::1]:4317", "https://gw.example:4317"}
	for _, sc := range grpcSignalCases {
		for _, ep := range rejected {
			t.Run(sc.signal+"/rejects "+ep, func(t *testing.T) {
				err := sc.export(t, testGRPCPolicy, ep, nil)
				if !errors.Is(err, errOTLPGRPCEndpoint) {
					t.Fatalf("err = %v, want errOTLPGRPCEndpoint", err)
				}
				if strings.Contains(err.Error(), grpcSecretMarker) {
					t.Fatalf("error echoes the endpoint: %q", err)
				}
			})
		}
		for _, ep := range accepted {
			t.Run(sc.signal+"/accepts "+ep, func(t *testing.T) {
				if _, err := otlpGRPCTransport(ep, sc.signal); err != nil {
					t.Fatalf("otlpGRPCTransport: %v", err)
				}
			})
		}
	}
}

// exportAllGRPC runs every signal's export concurrently against endpoint
// and returns each one's error and duration.
func exportAllGRPC(t *testing.T, pol exportPolicy, endpoint string) (map[string]error, map[string]time.Duration) {
	t.Helper()
	var mu sync.Mutex
	errs := map[string]error{}
	took := map[string]time.Duration{}
	var wg sync.WaitGroup
	for _, sc := range grpcSignalCases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			err := sc.export(t, pol, endpoint, nil)
			mu.Lock()
			errs[sc.signal], took[sc.signal] = err, time.Since(start)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return errs, took
}

func TestOTLPGRPCShortLivedTimeoutBoundsAHungCollector(t *testing.T) {
	isolate(t)
	pol := exportPolicyFor(ShortLived)
	c := &grpcCollector{reply: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	errs, took := exportAllGRPC(t, pol, "http://"+startGRPCCollector(t, c, nil))
	for _, sc := range grpcSignalCases {
		err, d := errs[sc.signal], took[sc.signal]
		if err == nil {
			t.Fatalf("%s: export against a hung collector succeeded", sc.signal)
		}
		if !strings.Contains(err.Error(), "code DeadlineExceeded") {
			t.Fatalf("%s: err = %q, want the DeadlineExceeded code", sc.signal, err)
		}
		if d < pol.timeout-100*time.Millisecond || d > pol.timeout+time.Second {
			t.Fatalf("%s: export took %v, want about the ShortLived timeout %v", sc.signal, d, pol.timeout)
		}
	}
}

func TestOTLPGRPCRetryFollowsTheModePolicy(t *testing.T) {
	unavailable := func(context.Context) error { return status.Error(codes.Unavailable, "down") }
	t.Run("ShortLived does not retry", func(t *testing.T) {
		isolate(t)
		pol := exportPolicyFor(ShortLived)
		c := &grpcCollector{reply: unavailable}
		errs, took := exportAllGRPC(t, pol, "http://"+startGRPCCollector(t, c, nil))
		for _, sc := range grpcSignalCases {
			if err := errs[sc.signal]; err == nil || !strings.Contains(err.Error(), "code Unavailable") {
				t.Fatalf("%s: err = %v, want the Unavailable code", sc.signal, err)
			}
			if d := took[sc.signal]; d >= pol.timeout/2 {
				t.Fatalf("%s: export took %v, want an immediate failure without retry", sc.signal, d)
			}
			if n := len(c.received(sc.signal)); n != 1 {
				t.Fatalf("%s: collector got %d requests, want 1", sc.signal, n)
			}
		}
	})
	t.Run("LongLived retries until its timeout", func(t *testing.T) {
		isolate(t)
		pol := exportPolicyFor(LongLived)
		if !pol.retry {
			t.Fatal("LongLived policy has retry off")
		}
		// The default retry backs off at least 2.5s, so a shortened timeout
		// shows the retry as an export that waits out its deadline instead of
		// failing at once.
		pol.timeout = 500 * time.Millisecond
		c := &grpcCollector{reply: unavailable}
		errs, took := exportAllGRPC(t, pol, "http://"+startGRPCCollector(t, c, nil))
		for _, sc := range grpcSignalCases {
			if errs[sc.signal] == nil {
				t.Fatalf("%s: export against an unavailable collector succeeded", sc.signal)
			}
			if d := took[sc.signal]; d < pol.timeout-50*time.Millisecond || d > pol.timeout+time.Second {
				t.Fatalf("%s: export took %v, want it to wait for a retry until the %v timeout", sc.signal, d, pol.timeout)
			}
		}
	})
}

// TestOTLPGRPCErrorsDiscloseNoCollectorTextOrHeader drives a collector that
// echoes a credential in its status message and in a partial-success
// message, and checks every exporter error keeps the status code but neither
// the collector's text nor a header value.
func TestOTLPGRPCErrorsDiscloseNoCollectorTextOrHeader(t *testing.T) {
	headers := map[string]string{"authorization": "Bearer " + grpcSecretMarker}
	t.Run("status message", func(t *testing.T) {
		isolate(t)
		c := &grpcCollector{reply: func(ctx context.Context) error {
			md, _ := metadata.FromIncomingContext(ctx)
			return status.Error(codes.Unauthenticated, "rejected "+strings.Join(md.Get("authorization"), ","))
		}}
		endpoint := "http://" + startGRPCCollector(t, c, nil)
		for _, sc := range grpcSignalCases {
			err := sc.export(t, testGRPCPolicy, endpoint, headers)
			if err == nil || !strings.Contains(err.Error(), "code Unauthenticated") {
				t.Fatalf("%s: err = %v, want the Unauthenticated code", sc.signal, err)
			}
			if strings.Contains(err.Error(), grpcSecretMarker) || strings.Contains(err.Error(), "rejected") {
				t.Fatalf("%s: error discloses collector text: %q", sc.signal, err)
			}
			if n := len(c.received(sc.signal)); n != 1 {
				t.Fatalf("%s: collector got %d requests, want 1", sc.signal, n)
			}
		}
	})
	t.Run("partial success message", func(t *testing.T) {
		isolate(t)
		c := &grpcCollector{partial: "echo " + grpcSecretMarker}
		endpoint := "http://" + startGRPCCollector(t, c, nil)
		for _, sc := range grpcSignalCases {
			err := sc.export(t, testGRPCPolicy, endpoint, headers)
			if err == nil || !strings.Contains(err.Error(), "OTLP partial success") {
				t.Fatalf("%s: err = %v, want a partial-success error", sc.signal, err)
			}
			if strings.Contains(err.Error(), grpcSecretMarker) {
				t.Fatalf("%s: error discloses collector text: %q", sc.signal, err)
			}
		}
	})
}

func TestOTLPGRPCRedactedErrorKeepsContextSentinels(t *testing.T) {
	err := redactOTLPGRPCError(otlpSignalLogs, "flush", errors.Join(errors.New(grpcSecretMarker), context.DeadlineExceeded))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want it to match context.DeadlineExceeded", err)
	}
	if strings.Contains(err.Error(), grpcSecretMarker) {
		t.Fatalf("error discloses its cause's text: %q", err)
	}
	if redactOTLPGRPCError(otlpSignalLogs, "flush", nil) != nil {
		t.Fatal("a nil error was not kept nil")
	}
}
