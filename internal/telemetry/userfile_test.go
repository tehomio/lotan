package telemetry

import (
	"bytes"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readUserFile(t *testing.T, content string) OTLPFile {
	t.Helper()
	p := filepath.Join(t.TempDir(), "otlp.env")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return ReadOTLPFile(p)
}

func TestRenderOTLPFileCompatibility(t *testing.T) {
	b, err := RenderOTLPFile(FileConfig{Endpoint: "https://gw.example", Protocol: "http/protobuf", CredentialHeader: "Authorization", CredentialValue: "Bearer abc"})
	want := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n"
	if err != nil || string(b) != want {
		t.Fatal("legacy rendering differs")
	}
}

func TestRenderOTLPFileLegacyTrailingSpaceToken(t *testing.T) {
	token := "abc  "
	legacy := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20" + url.PathEscape(token) + "\n"
	b, err := RenderOTLPFile(FileConfig{Endpoint: "https://gw.example", Protocol: "http/protobuf", CredentialHeader: "Authorization", CredentialValue: "Bearer " + token})
	if err != nil || string(b) != legacy {
		t.Fatal("trailing-space token not rendered as legacy init wrote it")
	}
	f := readUserFile(t, string(b))
	if f.Problem != nil {
		t.Fatal("legacy trailing-space file refused")
	}
	h, err := ParseHeaders(ResolveOTLP(func(string) string { return "" }, f).Headers.Value)
	if err != nil || len(h) != 1 || h["Authorization"] != "Bearer abc" {
		t.Fatal("trailing-space token did not read back")
	}
}

func TestRenderOTLPFileRefusesInvalidHeaderNames(t *testing.T) {
	cred := func(name string) FileConfig {
		return FileConfig{CredentialHeader: name, CredentialValue: "private"}
	}
	static := func(name string) FileConfig {
		return FileConfig{CredentialHeader: "Authorization", CredentialValue: "private", Headers: map[string]string{name: "private"}}
	}
	cases := []FileConfig{
		static("Authorization=secret"), static("authorization=secret"), static("secret=x"), static("secret,Authorization"),
		static(""), static(" secret"), static("secret "), static("sec ret"), static("sécret"), static("secret:"),
		cred("Authorization=secret"), cred("secret,x"), cred(" secret"), cred("secret\t"), cred("sécret"),
	}
	for i, c := range cases {
		b, err := RenderOTLPFile(c)
		if err == nil || b != nil {
			t.Errorf("case %d: invalid header name accepted", i)
			continue
		}
		if msg := err.Error(); !strings.HasPrefix(msg, otlpHeadersKey+": ") || strings.Contains(msg, "private") || strings.Contains(msg, "secret") {
			t.Errorf("case %d: error not value-free: %q", i, msg)
		}
	}
	b, err := RenderOTLPFile(static("X-Tok_en.1!#$%&'*+^`|~"))
	if err != nil {
		t.Fatal("RFC 7230 token name refused")
	}
	h, err := ParseHeaders(ResolveOTLP(func(string) string { return "" }, readUserFile(t, string(b))).Headers.Value)
	if err != nil || h["Authorization"] != "private" || h["X-Tok_en.1!#$%&'*+^`|~"] != "private" {
		t.Fatal("token header name did not round trip")
	}
}

func TestRenderOTLPFileRoundTrip(t *testing.T) {
	capBytes := int64(12345)
	cfg := FileConfig{Endpoint: "https://gw.example", TracesEndpoint: "http://localhost:4318/v1/traces", MetricsEndpoint: "https://metrics.example", LogsEndpoint: "https://logs.example", Protocol: "grpc", CredentialHeader: "X-Key", CredentialValue: "private credential", Headers: map[string]string{"Z": "last", "A": "first"}, SignalsOff: []string{"logs", "traces"}, ResourceAttributes: map[string]string{"team": "a,b=c+é"}, ResourceAttributesAdd: map[string]string{"service.name": "worker"}, LocalLogMaxBytes: &capBytes}
	a, err := RenderOTLPFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := RenderOTLPFile(cfg)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatal("nondeterministic render")
	}
	if !strings.Contains(string(a), "X-Key=private%20credential,A=first,Z=last") {
		t.Fatal("header order differs")
	}
	f := readUserFile(t, string(a))
	if f.Problem != nil {
		t.Fatal(f.Problem)
	}
	s := ResolveOTLP(func(string) string { return "" }, f)
	if !reflect.DeepEqual(s.ResourceAttributes, cfg.ResourceAttributes) || !reflect.DeepEqual(s.ResourceAttributesAdd, cfg.ResourceAttributesAdd) || s.LocalLogMaxBytes != capBytes || s.TracesEndpoint.Value != cfg.TracesEndpoint {
		t.Fatal("round trip differs")
	}
}

func TestRenderOTLPFileRefusesUnreadable(t *testing.T) {
	neg := int64(-1)
	cases := []FileConfig{
		{Disabled: true, Endpoint: "https://gw"}, {Disabled: true, Protocol: "grpc"}, {Disabled: true, SignalsOff: []string{"logs"}},
		{Endpoint: "https://gw\nOTEL_EXPORTER_OTLP_HEADERS=hidden"},
		{Endpoint: "http://remote", CredentialHeader: "Authorization", CredentialValue: "private"},
		{TracesEndpoint: "http://remote", Headers: map[string]string{"X": "private"}},
		{SignalsOff: []string{"logs", "logs"}}, {SignalsOff: []string{"unknown"}},
		{ResourceAttributes: map[string]string{"team": "private\nvalue"}}, {LocalLogMaxBytes: &neg},
		{Headers: map[string]string{"X": strings.Repeat("private", 4000)}},
		{CredentialHeader: "Authorization", CredentialValue: "private", Headers: map[string]string{"authorization": "other"}},
		{Headers: map[string]string{" X": "private"}},
	}
	for i, c := range cases {
		b, err := RenderOTLPFile(c)
		if err == nil || b != nil {
			t.Errorf("case %d: unsafe rendering accepted", i)
		}
		if err != nil && strings.Contains(err.Error(), "private") {
			t.Errorf("case %d: value leaked", i)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration precedence (R13)
func TestUserFilePrecedence(t *testing.T) {
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://env", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://env/logs", "LOTAN_TELEMETRY_DISABLED": "true", "LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES": "ignored=value", "LOTAN_TELEMETRY_SIGNALS_OFF": "traces", "LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES": "0"}
	get := func(k string) string { return env[k] }
	f := readUserFile(t, "OTEL_EXPORTER_OTLP_ENDPOINT=https://file\nOTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://file/traces\nLOTAN_TELEMETRY_SIGNALS_OFF=logs\n")
	s := ResolveOTLP(get, f)
	if s.Disabled || s.Endpoint.Source != SourceEnv || s.LogsEndpoint.Source != SourceEnv || s.TracesEndpoint.Source != SourceFile || !reflect.DeepEqual(s.SignalsOff, []string{"logs"}) || len(s.ResourceAttributes) != 0 || s.LocalLogMaxBytes != 104857600 {
		t.Fatal("precedence differs")
	}
	f = readUserFile(t, "LOTAN_TELEMETRY_DISABLED=true\n")
	s = ResolveOTLP(get, f)
	if !s.Disabled || s.Endpoint.Value != "" || s.LogsEndpoint.Value != "" || s.Headers.Value != "" {
		t.Fatal("marker did not suppress routing")
	}
	env["OTEL_SDK_DISABLED"] = "true"
	if !ResolveOTLP(get, f).SDKDisabled {
		t.Fatal("SDK disable lost")
	}
	f = readUserFile(t, "LOTAN_TELEMETRY_DISABLED=true\nOTEL_EXPORTER_OTLP_ENDPOINT=\n")
	s = ResolveOTLP(get, f)
	if f.Problem == nil || s.Disabled || s.Endpoint.Source != SourceEnv {
		t.Fatal("refused file contributed values")
	}
}

func TestRenderOTLPFileSizeBoundary(t *testing.T) {
	overhead := len("OTEL_EXPORTER_OTLP_ENDPOINT=\n")
	c := FileConfig{Endpoint: "https://" + strings.Repeat("x", maxOTLPFileSize-overhead-len("https://"))}
	b, err := RenderOTLPFile(c)
	if err != nil || len(b) != maxOTLPFileSize || readUserFile(t, string(b)).Problem != nil {
		t.Fatal("16 KiB file refused")
	}
	c.Endpoint += "x"
	if b, err := RenderOTLPFile(c); err == nil || b != nil {
		t.Fatal("over-limit rendering accepted")
	}
}

func TestRenderOTLPFileDisabled(t *testing.T) {
	capBytes := int64(0)
	b, err := RenderOTLPFile(FileConfig{Disabled: true, LocalLogMaxBytes: &capBytes, ResourceAttributes: map[string]string{"team": "private"}})
	if err != nil {
		t.Fatal(err)
	}
	s := ResolveOTLP(func(string) string { return "" }, readUserFile(t, string(b)))
	if !s.Disabled || s.LocalLogMaxBytes != 0 || s.ResourceAttributes["team"] != "private" {
		t.Fatal("disabled roundtrip differs")
	}
}
