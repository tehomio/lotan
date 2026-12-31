package telemetry

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

// planFromFile writes content as an accepted user file, resolves it under env
// and returns the export plan, the file's path and its error. A nil content
// means no file.
func planFromFile(t *testing.T, content *string, env map[string]string) (ExportPlan, string, error) {
	t.Helper()
	var f OTLPFile
	if content != nil {
		f = readUserFile(t, *content)
		if f.Problem != nil {
			t.Fatalf("user file refused: %s", f.Problem.Rule)
		}
	}
	getenv := func(k string) string { return env[k] }
	plan, err := PlanExport(ResolveOTLP(getenv, f), getenv, f.Path)
	return plan, f.Path, err
}

func ptr(s string) *string { return &s }

// wantSignal compares one signal's plan, withholding header values from the
// failure message.
func wantSignal(t *testing.T, name string, got, want SignalExport) {
	t.Helper()
	if got.On != want.On || got.URL != want.URL || got.ExplicitURL != want.ExplicitURL {
		t.Errorf("%s = {On:%v URL:%q ExplicitURL:%v}, want {On:%v URL:%q ExplicitURL:%v}",
			name, got.On, got.URL, got.ExplicitURL, want.On, want.URL, want.ExplicitURL)
	}
	if !reflect.DeepEqual(got.Headers, want.Headers) {
		t.Errorf("%s headers differ (values withheld)", name)
	}
}

func wantPlan(t *testing.T, got ExportPlan, protocol string, traces, metrics, logs SignalExport) {
	t.Helper()
	if got.Protocol != protocol {
		t.Errorf("Protocol = %q, want %q", got.Protocol, protocol)
	}
	wantSignal(t, "traces", got.Traces, traces)
	wantSignal(t, "metrics", got.Metrics, metrics)
	wantSignal(t, "logs", got.Logs, logs)
}

// wantNoValue fails when err's text carries any of the given values.
func wantNoValue(t *testing.T, err error, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(err.Error(), v) {
			t.Fatalf("error %q carries a value", err)
		}
	}
}

func TestExportPlanTodaysEnvOnly(t *testing.T) {
	plan, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1/base"})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Exporting() {
		t.Fatal("Exporting() = false")
	}
	wantPlan(t, plan, ProtocolHTTPProtobuf,
		SignalExport{On: true, URL: "http://127.0.0.1:1/base/v1/traces"},
		SignalExport{On: true, URL: "http://127.0.0.1:1/base/v1/metrics"},
		SignalExport{On: true, URL: "http://127.0.0.1:1/base/v1/logs"})
}

func TestExportPlanTodaysEnvPerSignalOnly(t *testing.T) {
	plan, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://127.0.0.1:1/custom/metrics"})
	if err != nil {
		t.Fatal(err)
	}
	wantPlan(t, plan, ProtocolHTTPProtobuf,
		SignalExport{},
		SignalExport{On: true, URL: "http://127.0.0.1:1/custom/metrics"},
		SignalExport{})
}

func TestExportPlanTodaysFile(t *testing.T) {
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example/base\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n"
	hdr := map[string]string{"Authorization": "Bearer abc"}
	t.Run("file only", func(t *testing.T) {
		plan, _, err := planFromFile(t, ptr(content), nil)
		if err != nil {
			t.Fatal(err)
		}
		wantPlan(t, plan, ProtocolHTTPProtobuf,
			SignalExport{On: true, URL: "https://gw.example/base/v1/traces", ExplicitURL: true, Headers: hdr},
			SignalExport{On: true, URL: "https://gw.example/base/v1/metrics", ExplicitURL: true, Headers: hdr},
			SignalExport{On: true, URL: "https://gw.example/base/v1/logs", ExplicitURL: true, Headers: hdr})
	})
	t.Run("env general wins and keeps file headers", func(t *testing.T) {
		plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://env.example"})
		if err != nil {
			t.Fatal(err)
		}
		wantPlan(t, plan, ProtocolHTTPProtobuf,
			SignalExport{On: true, URL: "https://env.example/v1/traces", Headers: hdr},
			SignalExport{On: true, URL: "https://env.example/v1/metrics", Headers: hdr},
			SignalExport{On: true, URL: "https://env.example/v1/logs", Headers: hdr})
	})
	t.Run("env headers win", func(t *testing.T) {
		plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "authorization=envtok"})
		if err != nil {
			t.Fatal(err)
		}
		if plan.Traces.Headers != nil || plan.Metrics.Headers != nil || plan.Logs.Headers != nil {
			t.Fatal("file headers planned although the environment's win")
		}
	})
	t.Run("per-signal env endpoint and headers beat the file", func(t *testing.T) {
		plan, _, err := planFromFile(t, ptr(content), map[string]string{
			"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "https://env.example/custom/metrics",
			"OTEL_EXPORTER_OTLP_METRICS_HEADERS":  "authorization=envtok",
		})
		if err != nil {
			t.Fatal(err)
		}
		wantPlan(t, plan, ProtocolHTTPProtobuf,
			SignalExport{On: true, URL: "https://gw.example/base/v1/traces", ExplicitURL: true, Headers: hdr},
			SignalExport{On: true, URL: "https://env.example/custom/metrics"},
			SignalExport{On: true, URL: "https://gw.example/base/v1/logs", ExplicitURL: true, Headers: hdr})
	})
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Per-signal routing (R13)
func TestExportPlanFilePerSignalEndpoints(t *testing.T) {
	for _, sig := range []string{"traces", "metrics", "logs"} {
		key := "OTEL_EXPORTER_OTLP_" + strings.ToUpper(sig) + "_ENDPOINT"
		fileURL := "https://file-" + sig + ".example/v1/" + sig
		envURL := "https://env-" + sig + ".example/v1/" + sig
		content := key + "=" + fileURL + "\n"
		for _, c := range []struct {
			name     string
			env      map[string]string
			url      string
			explicit bool
		}{
			{"env absent", nil, fileURL, true},
			{"env empty", map[string]string{key: ""}, fileURL, true},
			{"env override", map[string]string{key: envURL}, envURL, false},
		} {
			t.Run(sig+"/"+c.name, func(t *testing.T) {
				plan, _, err := planFromFile(t, ptr(content), c.env)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]SignalExport{sig: {On: true, URL: c.url, ExplicitURL: c.explicit}}
				wantPlan(t, plan, ProtocolHTTPProtobuf, want["traces"], want["metrics"], want["logs"])
			})
		}
	}
}

func TestExportPlanFilePerSignalOverridesFileGeneral(t *testing.T) {
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nOTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://logs.example/ingest\n"
	plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://env.example/t"})
	if err != nil {
		t.Fatal(err)
	}
	wantPlan(t, plan, ProtocolHTTPProtobuf,
		SignalExport{On: true, URL: "https://env.example/t"},
		SignalExport{On: true, URL: "https://gw.example/v1/metrics", ExplicitURL: true},
		SignalExport{On: true, URL: "https://logs.example/ingest", ExplicitURL: true})
}

func TestExportPlanSignalsOff(t *testing.T) {
	t.Run("off beats an environment endpoint", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nLOTAN_TELEMETRY_SIGNALS_OFF=logs\n"
		plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "https://env.example/v1/logs"})
		if err != nil {
			t.Fatal(err)
		}
		wantPlan(t, plan, ProtocolHTTPProtobuf,
			SignalExport{On: true, URL: "https://gw.example/v1/traces", ExplicitURL: true},
			SignalExport{On: true, URL: "https://gw.example/v1/metrics", ExplicitURL: true},
			SignalExport{})
	})
	t.Run("every signal off is silent", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nOTEL_EXPORTER_OTLP_PROTOCOL=bogus\nLOTAN_TELEMETRY_SIGNALS_OFF=traces,metrics,logs\n"
		plan, _, err := planFromFile(t, ptr(content), nil)
		if err != nil || plan.Exporting() {
			t.Fatalf("plan exporting %v, err %v; want nothing and no error", plan.Exporting(), err)
		}
	})
}

func TestExportPlanNothingToExport(t *testing.T) {
	for _, c := range []struct {
		name    string
		content *string
		env     map[string]string
	}{
		{"no file no env", nil, nil},
		{"protocol without endpoint", nil, map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "bogus"}},
		{"whitespace-only per-signal endpoint", nil, map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": " "}},
		{"marker beats environment", ptr("LOTAN_TELEMETRY_DISABLED=true\n"), map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://env.example"}},
		{"sdk disabled", nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://env.example", "OTEL_SDK_DISABLED": "true"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan, _, err := planFromFile(t, c.content, c.env)
			if err != nil || plan.Exporting() || plan.Protocol != "" {
				t.Fatalf("plan = %+v, err %v; want an empty plan and no error", plan, err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Export protocol (R13)
func TestExportPlanProtocol(t *testing.T) {
	const endpoint = "https://gw.example:4317"
	for _, c := range []struct{ value, want string }{
		{"", ProtocolHTTPProtobuf},
		{"http/protobuf", ProtocolHTTPProtobuf},
		{" http/protobuf ", ProtocolHTTPProtobuf},
		{"grpc", ProtocolGRPC},
	} {
		t.Run("accepts "+c.value, func(t *testing.T) {
			plan, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL": c.value})
			if err != nil || plan.Protocol != c.want {
				t.Fatalf("Protocol = %q, %v; want %q", plan.Protocol, err, c.want)
			}
		})
	}
	t.Run("env value refused and named", func(t *testing.T) {
		_, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL": "http/json"})
		if err == nil || err.Error() != "OTEL_EXPORTER_OTLP_PROTOCOL=http/json is not supported (only http/protobuf or grpc)" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("file value refused and never echoed", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=" + endpoint + "\nOTEL_EXPORTER_OTLP_PROTOCOL=SECRETPROTO\n"
		_, path, err := planFromFile(t, ptr(content), nil)
		if err == nil || err.Error() != "OTEL_EXPORTER_OTLP_PROTOCOL from "+path+" is not supported (only http/protobuf or grpc)" {
			t.Fatalf("err = %v", err)
		}
		wantNoValue(t, err, "SECRETPROTO")
	})
	for _, v := range []string{"GRPC", "http/json", "grpc "} {
		t.Run("refuses "+v, func(t *testing.T) {
			_, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL": v})
			if strings.TrimSpace(v) == "grpc" {
				if err != nil {
					t.Fatalf("trimmed grpc refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("protocol accepted")
			}
		})
	}
}

func TestExportPlanGRPC(t *testing.T) {
	t.Run("general endpoint is used verbatim by every signal", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example:4317\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n"
		hdr := map[string]string{"Authorization": "Bearer abc"}
		plan, _, err := planFromFile(t, ptr(content), nil)
		if err != nil {
			t.Fatal(err)
		}
		s := SignalExport{On: true, URL: "https://gw.example:4317", ExplicitURL: true, Headers: hdr}
		wantPlan(t, plan, ProtocolGRPC, s, s, s)
	})
	t.Run("per-signal endpoints verbatim and env ones explicit", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4317/\nOTEL_EXPORTER_OTLP_PROTOCOL=grpc\nOTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://logs.example\n"
		plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://env.example:4317"})
		if err != nil {
			t.Fatal(err)
		}
		wantPlan(t, plan, ProtocolGRPC,
			SignalExport{On: true, URL: "https://env.example:4317", ExplicitURL: true},
			SignalExport{On: true, URL: "http://127.0.0.1:4317/", ExplicitURL: true},
			SignalExport{On: true, URL: "https://logs.example", ExplicitURL: true})
	})
	for _, c := range []struct{ name, key, value string }{
		{"general path", "OTEL_EXPORTER_OTLP_ENDPOINT", "https://gw.example:4317/SECRET/v1"},
		{"general query", "OTEL_EXPORTER_OTLP_ENDPOINT", "https://gw.example:4317?SECRET=1"},
		{"general fragment", "OTEL_EXPORTER_OTLP_ENDPOINT", "https://gw.example:4317#SECRET"},
		{"general userinfo", "OTEL_EXPORTER_OTLP_ENDPOINT", "https://user:SECRET@gw.example:4317"},
		{"general scheme", "OTEL_EXPORTER_OTLP_ENDPOINT", "ftp://SECRET.example:4317"},
		{"traces path", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://gw.example:4317/v1/SECRET"},
		{"metrics query", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "https://gw.example:4317/?SECRET"},
		{"logs path", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://127.0.0.1:4317/SECRET"},
	} {
		t.Run("refuses "+c.name, func(t *testing.T) {
			_, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": "grpc", c.key: c.value})
			if err == nil || !strings.HasPrefix(err.Error(), c.key+" ") {
				t.Fatalf("err = %v; want an error naming %s", err, c.key)
			}
			wantNoValue(t, err, "SECRET")
		})
	}
	t.Run("http/protobuf keeps paths", func(t *testing.T) {
		_, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://gw.example:4318/v1/traces"})
		if err != nil {
			t.Fatal(err)
		}
	})
}

// TestExportPlanInvalidEndpoint pins today's wording: the first invalid
// endpoint key in general, traces, metrics, logs order is named, never its
// value, whether the value comes from the environment or the file.
func TestExportPlanInvalidEndpoint(t *testing.T) {
	for _, c := range []struct{ name, key, value, want string }{
		{"general malformed", "OTEL_EXPORTER_OTLP_ENDPOINT", "http://user:SECRET@host:4318/v1/traces%zz", "is not a valid URL with a scheme and host"},
		{"traces no scheme", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "SECRET4host:4318", "is not a valid URL with a scheme and host"},
		{"metrics bad host", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://[::1SECRET5", "is not a valid URL with a scheme and host"},
		{"logs no host", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "/SECRET6/v1/logs", "is not a valid URL with a scheme and host"},
		{"general leading space", "OTEL_EXPORTER_OTLP_ENDPOINT", " http://127.0.0.1:1/SECRET7", "has leading or trailing whitespace"},
		{"logs trailing space", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://127.0.0.1:1/SECRET12 ", "has leading or trailing whitespace"},
	} {
		t.Run("env/"+c.name, func(t *testing.T) {
			_, _, err := planFromFile(t, nil, map[string]string{c.key: c.value})
			if err == nil || err.Error() != c.key+" "+c.want {
				t.Fatalf("err = %v; want %q", err, c.key+" "+c.want)
			}
			wantNoValue(t, err, "SECRET")
		})
		t.Run("file/"+c.name, func(t *testing.T) {
			_, _, err := planFromFile(t, ptr(c.key+"="+c.value+"\n"), nil)
			if err == nil || err.Error() != c.key+" "+c.want {
				t.Fatalf("err = %v; want %q", err, c.key+" "+c.want)
			}
			wantNoValue(t, err, "SECRET")
		})
	}
	t.Run("whitespace-only per-signal endpoint with a general one", func(t *testing.T) {
		_, _, err := planFromFile(t, nil, map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": " "})
		if err == nil || err.Error() != "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT has leading or trailing whitespace" {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("off signal's endpoint is still checked", func(t *testing.T) {
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example\nLOTAN_TELEMETRY_SIGNALS_OFF=logs\n"
		_, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "nohost"})
		if err == nil || !strings.HasPrefix(err.Error(), "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT ") {
			t.Fatalf("err = %v", err)
		}
	})
}

// fileSettings is the resolution of a file holding headers and one endpoint
// key with value, built directly because ReadOTLPFile refuses such a file
// before a plan is ever made when the endpoint is cleartext.
func fileSettings(key, value, protocol string) OTLPSettings {
	s := OTLPSettings{
		Protocol: OTLPValue{Value: protocol, Source: SourceFile},
		Headers:  OTLPValue{Value: "Authorization=Bearer%20SECRETTOKEN", Source: SourceFile},
	}
	v := OTLPValue{Value: value, Source: SourceFile}
	switch key {
	case otlpEndpointKey:
		s.Endpoint = v
	case otlpTracesEndpointKey:
		s.TracesEndpoint = v
	case otlpMetricsEndpointKey:
		s.MetricsEndpoint = v
	case otlpLogsEndpointKey:
		s.LogsEndpoint = v
	}
	return s
}

// TestExportPlanCleartextVectors checks that the plan's cleartext verdict on
// a file holding headers agrees with every endpoint case of the shared
// user-config vectors, for every endpoint key and under both protocols.
// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Cleartext endpoints are loopback only (R13)
func TestExportPlanCleartextVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/user-config-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors userVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.EndpointCases) == 0 {
		t.Fatal("no endpoint cases")
	}
	getenv := func(string) string { return "" }
	for _, c := range vectors.EndpointCases {
		for _, key := range endpointFileKeys {
			for _, proto := range []string{ProtocolHTTPProtobuf, ProtocolGRPC} {
				t.Run(c.Name+"/"+key+"/"+proto, func(t *testing.T) {
					_, err := PlanExport(fileSettings(key, c.Endpoint, proto), getenv, "/p/otlp.env")
					if errors.Is(err, ErrCleartextEndpoint) == c.Allowed {
						t.Fatalf("cleartext verdict differs from allowed=%v (err %v)", c.Allowed, err)
					}
					if err != nil {
						wantNoValue(t, err, "SECRETTOKEN", c.Endpoint)
					}
					if !c.Allowed && err.Error() != key+" from /p/otlp.env: "+RuleCleartextEndpoint {
						t.Fatalf("err = %q", err)
					}
				})
			}
		}
	}
}

func TestExportPlanCleartextOnlyWithFileHeaders(t *testing.T) {
	getenv := func(string) string { return "" }
	t.Run("no headers", func(t *testing.T) {
		s := fileSettings(otlpTracesEndpointKey, "http://gw.example:4318", "")
		s.Headers = OTLPValue{}
		plan, err := PlanExport(s, getenv, "/p/otlp.env")
		if err != nil || !plan.Traces.On {
			t.Fatalf("plan traces on %v, err %v", plan.Traces.On, err)
		}
	})
	t.Run("environment endpoint is not judged", func(t *testing.T) {
		// Today's shared vector env-overrides-endpoint-keeps-file-headers:
		// the rule judges the file's own values only.
		content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://file:4318\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc\n"
		plan, _, err := planFromFile(t, ptr(content), map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://env:4318"})
		if err != nil || plan.Traces.URL != "http://env:4318/v1/traces" || plan.Traces.Headers == nil {
			t.Fatalf("plan traces %q headers %v, err %v", plan.Traces.URL, plan.Traces.Headers != nil, err)
		}
	})
}

func TestExportPlanMalformedFileHeaders(t *testing.T) {
	s := OTLPSettings{
		Endpoint: OTLPValue{Value: "https://gw.example", Source: SourceFile},
		Headers:  OTLPValue{Value: "SECRET%zz", Source: SourceFile},
	}
	_, err := PlanExport(s, func(string) string { return "" }, "/p/otlp.env")
	if err == nil || err.Error() != "OTEL_EXPORTER_OTLP_HEADERS from /p/otlp.env: "+RuleHeaders {
		t.Fatalf("err = %v", err)
	}
}
