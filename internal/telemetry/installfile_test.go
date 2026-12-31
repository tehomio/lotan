package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.opentelemetry.io/otel/attribute"
)

// writeOTLPConfig writes the user OTLP config file under a fresh
// XDG_CONFIG_HOME with exactly mode (umask-proof) and returns its path. Call
// it after isolate(t).
func writeOTLPConfig(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "lotan", "otlp.env")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// authSink records the Authorization header of every POST, per path.
type authSink struct {
	mu   sync.Mutex
	hits map[string][]string
}

func newAuthSink(t *testing.T) (*authSink, *httptest.Server) {
	t.Helper()
	s := &authSink{hits: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		if r.Method == http.MethodPost {
			s.hits[r.URL.Path] = append(s.hits[r.URL.Path], r.Header.Get("Authorization"))
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

func (s *authSink) auth(path string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits[path]...)
}

func (s *authSink) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.hits {
		n += len(v)
	}
	return n
}

const fileSecretHeader = "Authorization=Bearer%20FILESECRET"

func fileContent(endpoint string, extra ...string) string {
	lines := append([]string{"OTEL_EXPORTER_OTLP_ENDPOINT=" + endpoint}, extra...)
	return strings.Join(lines, "\n") + "\n"
}

// installAndFlush installs in ShortLived mode, emits all signals and shuts down.
func installAndFlush(t *testing.T) (*Providers, error) {
	t.Helper()
	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
	if err == nil {
		emitAll(t, p)
	}
	_ = p.Shutdown(context.Background())
	return p, err
}

func wantAuth(t *testing.T, s *authSink, path, want string) {
	t.Helper()
	got := s.auth(path)
	if len(got) == 0 {
		t.Fatalf("no POST to %s", path)
	}
	for _, a := range got {
		if a != want {
			t.Fatalf("POST %s Authorization = %q, want %q", path, a, want)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration file location (R13)
func TestInstallFileOnlyExport(t *testing.T) {
	buf := isolate(t)
	sink, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v; want enabled, nil", p.Enabled(), err)
	}
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		wantAuth(t, sink, path, "Bearer FILESECRET")
	}
	if s := buf.String(); s != "" {
		t.Fatalf("stderr = %q, want empty", s)
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration precedence (R13)
func TestInstallEnvWinsOverFile(t *testing.T) {
	buf := isolate(t)
	a, srvA := newAuthSink(t)
	b, srvB := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srvB.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srvA.URL)
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	// The file's headers still apply: only the endpoint is overridden.
	wantAuth(t, a, "/v1/metrics", "Bearer FILESECRET")
	if n := b.total(); n != 0 {
		t.Fatalf("file server got %d requests, want 0", n)
	}
	if s := buf.String(); s != "" {
		t.Fatalf("stderr = %q, want empty", s)
	}
}

func TestInstallEnvHeadersWinOverFileHeaders(t *testing.T) {
	buf := isolate(t)
	sink, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20ENVTOKEN")
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	// The file's endpoint still applies: only the headers are overridden.
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		wantAuth(t, sink, path, "Bearer ENVTOKEN")
	}
	if s := buf.String(); s != "" {
		t.Fatalf("stderr = %q, want empty", s)
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration precedence (R13)
func TestInstallDisabledWinsOverFile(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o640} {
		t.Run(mode.String(), func(t *testing.T) {
			buf := isolate(t)
			sink, srv := newAuthSink(t)
			writeOTLPConfig(t, fileContent(srv.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), mode)
			t.Setenv("OTEL_SDK_DISABLED", "true")
			p, err := installAndFlush(t)
			if err != nil || p != Disabled() {
				t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
			}
			if n := sink.total(); n != 0 {
				t.Fatalf("file server got %d requests", n)
			}
			if s := buf.String(); s != "" {
				t.Fatalf("stderr = %q, want empty (file must not be read)", s)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration file refusal (R13)
func TestInstallRefusedFile(t *testing.T) {
	t.Run("no env endpoint", func(t *testing.T) {
		buf := isolate(t)
		sink, srv := newAuthSink(t)
		path := writeOTLPConfig(t, fileContent(srv.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o640)
		p, err := installAndFlush(t)
		if err != nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
		}
		if n := sink.total(); n != 0 {
			t.Fatalf("file server got %d requests", n)
		}
		want := "lotan: telemetry config file ignored: " + path + ": mode\n"
		if got := buf.String(); got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
	})
	t.Run("with env endpoint", func(t *testing.T) {
		buf := isolate(t)
		fileSink, fileSrv := newAuthSink(t)
		envSink, envSrv := newAuthSink(t)
		path := writeOTLPConfig(t, fileContent(fileSrv.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o640)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", envSrv.URL)
		p, err := installAndFlush(t)
		if err != nil || !p.Enabled() {
			t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
		}
		wantAuth(t, envSink, "/v1/metrics", "")
		if n := fileSink.total(); n != 0 {
			t.Fatalf("file server got %d requests", n)
		}
		want := "lotan: telemetry config file ignored: " + path + ": mode\n"
		got := buf.String()
		if got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
		if strings.Contains(got, "FILESECRET") || strings.Contains(got, fileSrv.URL) {
			t.Fatalf("stderr leaks a file value: %q", got)
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration file cleartext endpoint refusal (R13)
func TestInstallRefusedCleartextEndpoint(t *testing.T) {
	const cleartext = "http://otlp.invalid:4318"
	t.Run("no env endpoint", func(t *testing.T) {
		buf := isolate(t)
		path := writeOTLPConfig(t, fileContent(cleartext, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
		p, err := installAndFlush(t)
		if err != nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
		}
		want := "lotan: telemetry config file ignored: " + path + ": cleartext-endpoint\n"
		got := buf.String()
		if got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
		if strings.Contains(got, "FILESECRET") || strings.Contains(got, "otlp.invalid") {
			t.Fatalf("stderr leaks a file value: %q", got)
		}
	})
	t.Run("with env endpoint", func(t *testing.T) {
		buf := isolate(t)
		envSink, envSrv := newAuthSink(t)
		path := writeOTLPConfig(t, fileContent(cleartext, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", envSrv.URL)
		p, err := installAndFlush(t)
		if err != nil || !p.Enabled() {
			t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
		}
		for _, sp := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
			wantAuth(t, envSink, sp, "")
		}
		want := "lotan: telemetry config file ignored: " + path + ": cleartext-endpoint\n"
		got := buf.String()
		if got != want {
			t.Fatalf("stderr = %q, want %q", got, want)
		}
		if strings.Contains(got, "FILESECRET") || strings.Contains(got, "otlp.invalid") {
			t.Fatalf("stderr leaks a file value: %q", got)
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration is read once and never propagated (R13)
func TestInstallFileNotPropagated(t *testing.T) {
	isolate(t)
	_, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf", "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	keys := []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_HEADERS"}
	m := WorkerEnv(Session{TraceID: NewTraceID()}, true, "spawn", "bead", "run", "dom", "epic", "/root", "1", "")
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("os.Getenv(%s) = %q, want empty", k, v)
		}
		if _, ok := m[k]; ok {
			t.Fatalf("WorkerEnv has %s", k)
		}
	}
}

func TestInstallSilentAndNonFatal(t *testing.T) {
	t.Run("no file no env", func(t *testing.T) {
		buf := isolate(t)
		p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
		if err != nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
		}
		if s := buf.String(); s != "" {
			t.Fatalf("stderr = %q, want empty", s)
		}
	})
	t.Run("refused file", func(t *testing.T) {
		buf := isolate(t)
		writeOTLPConfig(t, "not a valid line\n", 0o600)
		p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
		if err != nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), nil", p, err)
		}
		if n := strings.Count(buf.String(), "\n"); n != 1 || !strings.HasPrefix(buf.String(), "lotan: telemetry config file ignored: ") {
			t.Fatalf("stderr = %q, want one ignored line", buf.String())
		}
	})
}

func TestInstallFileEndpointPathJoining(t *testing.T) {
	isolate(t)
	sink, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL+"/base"), 0o600)
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	for _, path := range []string{"/base/v1/traces", "/base/v1/metrics", "/base/v1/logs"} {
		if len(sink.auth(path)) == 0 {
			t.Fatalf("no POST to %s", path)
		}
	}
}

func TestInstallPerSignalEnvBeatsFileGeneral(t *testing.T) {
	isolate(t)
	a, srvA := newAuthSink(t)
	b, srvB := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srvB.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srvA.URL+"/custom/metrics")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "authorization=envtok")
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	wantAuth(t, a, "/custom/metrics", "envtok")
	wantAuth(t, b, "/v1/traces", "Bearer FILESECRET")
	wantAuth(t, b, "/v1/logs", "Bearer FILESECRET")
	if got := b.auth("/v1/metrics"); len(got) != 0 {
		t.Fatalf("file server got metrics: %v", got)
	}
}

func TestInstallFileSourcedConfigErrors(t *testing.T) {
	t.Run("unsupported protocol", func(t *testing.T) {
		buf := isolate(t)
		path := writeOTLPConfig(t, fileContent("http://127.0.0.1:1", "OTEL_EXPORTER_OTLP_PROTOCOL=http/json"), 0o600)
		p, err := Install(context.Background(), Options{})
		if err == nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), error", p, err)
		}
		s := buf.String()
		if strings.Count(s, "\n") != 1 || !strings.Contains(s, "OTEL_EXPORTER_OTLP_PROTOCOL") || !strings.Contains(s, path) || strings.Contains(strings.ReplaceAll(s, path, ""), "http/json") {
			t.Fatalf("stderr = %q", s)
		}
	})
	t.Run("invalid endpoint", func(t *testing.T) {
		buf := isolate(t)
		writeOTLPConfig(t, fileContent("nohost"), 0o600)
		p, err := Install(context.Background(), Options{})
		if err == nil || p != Disabled() {
			t.Fatalf("Install = %p, %v; want Disabled(), error", p, err)
		}
		s := buf.String()
		if strings.Count(s, "\n") != 1 || !strings.Contains(s, "OTEL_EXPORTER_OTLP_ENDPOINT") || strings.Contains(s, "nohost") {
			t.Fatalf("stderr = %q", s)
		}
	})
}

// gwRecorder counts the POSTs a TLS gateway receives per path.
type gwRecorder struct {
	mu    sync.Mutex
	paths map[string]int
}

func (g *gwRecorder) count(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.paths[path]
}

func TestInstallFileBearerNotRedirected(t *testing.T) {
	buf := isolate(t)
	var sinkHits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits.Add(1)
	}))
	defer sink.Close()
	rec := &gwRecorder{paths: map[string]int{}}
	gw := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			rec.mu.Lock()
			rec.paths[r.URL.Path]++
			rec.mu.Unlock()
		}
		w.Header().Set("Location", sink.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer gw.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, gw))
	writeOTLPConfig(t, fileContent(gw.URL, "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	if _, err := installAndFlush(t); err != nil {
		t.Fatalf("Install: %v", err)
	}
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		if rec.count(path) == 0 {
			t.Errorf("gateway got no POST to %s", path)
		}
	}
	if n := sinkHits.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0", n)
	}
	if strings.Contains(buf.String(), "FILESECRET") {
		t.Errorf("stderr leaks the secret: %q", buf.String())
	}
}

func TestInstallEnvOnlyFollowsSDKClient(t *testing.T) {
	isolate(t)
	sink := &gwRecorder{paths: map[string]int{}}
	sinkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			sink.mu.Lock()
			sink.paths[r.URL.Path]++
			sink.mu.Unlock()
		}
	}))
	defer sinkSrv.Close()
	gw := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", sinkSrv.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer gw.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, gw))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", gw.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test=abc")
	if _, err := installAndFlush(t); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Env-only configuration keeps the SDK's default client, which follows
	// the redirect; only file-sourced headers get the no-redirect client.
	for _, path := range []string{"/v1/traces", "/v1/metrics", "/v1/logs"} {
		if sink.count(path) == 0 {
			t.Errorf("redirect target got no POST to %s", path)
		}
	}
}

func TestInstallFileHeadersEnvEndpointNotRedirected(t *testing.T) {
	isolate(t)
	var sinkHits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits.Add(1)
	}))
	defer sink.Close()
	gw := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", sink.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer gw.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, gw))
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", gw.URL)
	writeOTLPConfig(t, fileContent("http://127.0.0.1:1", "OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	if _, err := installAndFlush(t); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if n := sinkHits.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0", n)
	}
}

// markerFile is an accepted user file carrying the disabled marker, a local
// and an add-only configured resource attribute, and extra lines.
func markerFile(extra ...string) string {
	lines := append([]string{
		"LOTAN_TELEMETRY_DISABLED=true",
		"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=deploy.env=lab",
		"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=team=core",
	}, extra...)
	return strings.Join(lines, "\n") + "\n"
}

// localLogHome points XDG_STATE_HOME at a fresh directory and returns the
// local log directory Install writes to under it.
func localLogHome(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	return filepath.Join(state, "lotan", "telemetry")
}

// installedLocalLog returns the lines of dir/name, failing when the file is
// missing, empty or not private.
func installedLocalLog(t *testing.T, dir, name string) []string {
	t.Helper()
	path := filepath.Join(dir, name)
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("local log %s: %v", name, err)
	}
	if fi.Mode() != 0o600 {
		t.Fatalf("local log %s mode = %v, want -rw-------", name, fi.Mode())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) == 0 || !strings.HasSuffix(string(b), "\n") {
		t.Fatalf("local log %s = %q, want newline-terminated lines", name, b)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// wantResourceAttr fails unless every line of a local-log file carries the
// resource attribute key=value under its top-level field.
func wantResourceAttr(t *testing.T, name string, lines []string, top, key, value string) {
	t.Helper()
	for _, line := range lines {
		v := localLogDecode(t, []byte(line))
		attrs, _ := localLogPath(t, v, top, 0, "resource", "attributes").([]any)
		found := false
		for _, a := range attrs {
			kv, _ := a.(map[string]any)
			val, _ := kv["value"].(map[string]any)
			if kv["key"] == key && val["stringValue"] == value {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s resource lacks %s=%s: %s", name, key, value, line)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log while disabled (R13)
func TestInstallMarkerWritesLocalLog(t *testing.T) {
	for _, protocol := range []string{"", "http/protobuf", "grpc"} {
		t.Run("env protocol "+protocol, func(t *testing.T) {
			buf := isolate(t)
			dir := localLogHome(t)
			sink, srv := newAuthSink(t)
			// The marker beats every OTEL_* routing variable the environment holds.
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", srv.URL+"/v1/traces")
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20ENVSECRET")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", protocol)
			writeOTLPConfig(t, markerFile(), 0o600)
			p, err := installAndFlush(t)
			if err != nil || !p.Enabled() {
				t.Fatalf("Install = enabled %v, %v; want enabled, nil", p.Enabled(), err)
			}
			if n := sink.total(); n != 0 {
				t.Fatalf("the environment's endpoint got %d requests, want 0", n)
			}
			fi, err := os.Lstat(dir)
			if err != nil || fi.Mode() != os.ModeDir|0o700 {
				t.Fatalf("local log dir = %v, %v; want drwx------", fi, err)
			}
			for _, f := range []struct{ name, top string }{
				{"traces.jsonl", "resourceSpans"},
				{"metrics.jsonl", "resourceMetrics"},
				{"logs.jsonl", "resourceLogs"},
			} {
				lines := installedLocalLog(t, dir, f.name)
				if strings.Contains(strings.Join(lines, "\n"), "ENVSECRET") {
					t.Fatalf("%s carries the environment's header", f.name)
				}
				wantResourceAttr(t, f.name, lines, f.top, "deploy.env", "lab")
				wantResourceAttr(t, f.name, lines, f.top, "team", "core")
			}
			if s := buf.String(); s != "" {
				t.Fatalf("stderr = %q, want empty", s)
			}
		})
	}
}

func TestInstallMarkerLongLivedWritesLocalLog(t *testing.T) {
	isolate(t)
	dir := localLogHome(t)
	writeOTLPConfig(t, markerFile(), 0o600)
	p, err := Install(context.Background(), Options{Mode: LongLived, Version: "1"})
	if err != nil || !p.Enabled() || Current() != p {
		t.Fatalf("Install = enabled %v, %v; want enabled, current, nil", p.Enabled(), err)
	}
	emitAll(t, p)
	_ = p.Shutdown(context.Background())
	for _, name := range []string{"traces.jsonl", "metrics.jsonl", "logs.jsonl"} {
		installedLocalLog(t, dir, name)
	}
}

func TestInstallMarkerWithoutLocalLog(t *testing.T) {
	cases := []struct {
		name        string
		file        string // empty: no file
		mode        os.FileMode
		sdkDisabled bool
		envEndpoint bool
		wantStderr  string // substring; empty means stderr must be empty
		wantExport  bool
	}{
		{name: "cap zero", file: markerFile("LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=0"), mode: 0o600, envEndpoint: true},
		{name: "sdk disabled", file: markerFile(), mode: 0o600, sdkDisabled: true, envEndpoint: true},
		{name: "refused by mode", file: markerFile(), mode: 0o640, wantStderr: ": mode\n"},
		{name: "refused marker with routing", file: markerFile("OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.invalid"), mode: 0o600, envEndpoint: true, wantStderr: "config file ignored: ", wantExport: true},
		{name: "no file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := isolate(t)
			dir := localLogHome(t)
			sink, srv := newAuthSink(t)
			if c.file != "" {
				writeOTLPConfig(t, c.file, c.mode)
			}
			if c.sdkDisabled {
				t.Setenv("OTEL_SDK_DISABLED", "true")
			}
			if c.envEndpoint {
				t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
			}
			p, err := installAndFlush(t)
			if err != nil {
				t.Fatalf("Install error = %v, want nil", err)
			}
			if c.wantExport {
				wantAuth(t, sink, "/v1/logs", "")
			} else {
				if p != Disabled() || Current() != Disabled() {
					t.Fatalf("Install = %p, want Disabled()", p)
				}
				if n := sink.total(); n != 0 {
					t.Fatalf("endpoint got %d requests, want 0", n)
				}
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatalf("local log dir exists (%v), want none", err)
			}
			s := buf.String()
			if c.wantStderr == "" && s != "" || !strings.Contains(s, c.wantStderr) {
				t.Fatalf("stderr = %q, want %q", s, c.wantStderr)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Per-signal routing (R13)
func TestInstallSignalsOffBeatsEnvEndpoint(t *testing.T) {
	isolate(t)
	a, srvA := newAuthSink(t)
	b, srvB := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srvB.URL, "LOTAN_TELEMETRY_SIGNALS_OFF=metrics"), 0o600)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srvA.URL+"/custom/metrics")
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	if n := a.total(); n != 0 {
		t.Fatalf("metrics endpoint got %d requests, want 0", n)
	}
	wantAuth(t, b, "/v1/traces", "")
	wantAuth(t, b, "/v1/logs", "")
	if got := b.auth("/v1/metrics"); len(got) != 0 {
		t.Fatalf("general endpoint got metrics: %v", got)
	}
}

func TestInstallFilePerSignalEndpoint(t *testing.T) {
	isolate(t)
	a, srvA := newAuthSink(t)
	b, srvB := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srvB.URL,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+srvA.URL+"/custom/traces",
		"OTEL_EXPORTER_OTLP_HEADERS="+fileSecretHeader), 0o600)
	p, err := installAndFlush(t)
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	wantAuth(t, a, "/custom/traces", "Bearer FILESECRET")
	wantAuth(t, b, "/v1/metrics", "Bearer FILESECRET")
	wantAuth(t, b, "/v1/logs", "Bearer FILESECRET")
	if got := b.auth("/v1/traces"); len(got) != 0 {
		t.Fatalf("general endpoint got traces: %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Configured resource attributes (R13)
func TestInstallConfiguredAttributesWhileExporting(t *testing.T) {
	isolate(t)
	_, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL,
		"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=deploy.env=lab,service.namespace=override",
		"LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=team=core,lotan.component=ignored"), 0o600)
	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	defer func() { _ = p.Shutdown(context.Background()) }()
	want := map[attribute.Key]string{
		"deploy.env":         "lab",
		"team":               "core",
		AttrServiceNamespace: "override",
		AttrComponent:        ComponentCLI,
	}
	meter := p.MeterResource().Set()
	for k, v := range want {
		if got := resValue(p, k); got != v {
			t.Errorf("trace/log resource %s = %q, want %q", k, got, v)
		}
		if got, _ := meter.Value(k); got.AsString() != v {
			t.Errorf("metric resource %s = %q, want %q", k, got.AsString(), v)
		}
	}
}
