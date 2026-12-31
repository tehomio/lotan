package telemetry

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

type userVectors struct {
	Cases []struct {
		Name, Content string
		Env           map[string]string
		Expect        struct {
			Refused               bool
			Rule                  string
			Disabled              bool
			SDKDisabled           bool              `json:"sdk_disabled"`
			LocalLogMaxBytes      int64             `json:"local_log_max_bytes"`
			FileValues            map[string]string `json:"file_values"`
			Effective             map[string]resolvedValue
			SignalsOff            []string          `json:"signals_off"`
			ResourceAttributes    map[string]string `json:"resource_attributes"`
			ResourceAttributesAdd map[string]string `json:"resource_attributes_add"`
		}
	}
	EndpointCases []struct {
		Name, Endpoint string
		Allowed        bool
	} `json:"endpoint_cases"`
	AttributeCases []struct {
		Name       string
		Local, Add map[string]string
		Allowed    bool
	} `json:"attribute_cases"`
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#User telemetry configuration file format (R13)
func TestUserConfigVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/user-config-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors userVectors
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.Cases) == 0 || len(vectors.EndpointCases) == 0 || len(vectors.AttributeCases) == 0 {
		t.Fatal("empty vector group")
	}
	for _, c := range vectors.Cases {
		t.Run(c.Name, func(t *testing.T) {
			f := readUserFile(t, c.Content)
			if (f.Problem != nil) != c.Expect.Refused {
				t.Fatal("refusal differs")
			}
			if c.Expect.Rule != "" && (f.Problem == nil || f.Problem.Rule != c.Expect.Rule) {
				t.Fatal("refusal rule differs")
			}
			if c.Expect.FileValues != nil && !reflect.DeepEqual(f.Values, c.Expect.FileValues) {
				t.Fatal("accepted file values differ (values withheld)")
			}
			getenv := func(k string) string { return c.Env[k] }
			s := ResolveOTLP(getenv, f)
			if s.Disabled != c.Expect.Disabled || s.SDKDisabled != c.Expect.SDKDisabled || s.LocalLogMaxBytes != c.Expect.LocalLogMaxBytes {
				t.Fatal("disabled/cap settings differ")
			}
			if !reflect.DeepEqual(effectiveRouting(s), c.Expect.Effective) {
				t.Fatal("routing differs (values withheld)")
			}
			if c.Expect.FileValues != nil {
				b, err := RenderOTLPFile(routingFileConfig(t, c.Expect.FileValues))
				if err != nil || string(b) != c.Content {
					t.Fatal("rendered file differs from vector content (values withheld)")
				}
				rendered := readUserFile(t, string(b))
				if rendered.Problem != nil || !reflect.DeepEqual(effectiveRouting(ResolveOTLP(getenv, rendered)), c.Expect.Effective) {
					t.Fatal("rendered file resolves differently (values withheld)")
				}
			}
			if strings.Join(s.SignalsOff, ",") != strings.Join(c.Expect.SignalsOff, ",") || !reflect.DeepEqual(s.ResourceAttributes, c.Expect.ResourceAttributes) || !reflect.DeepEqual(s.ResourceAttributesAdd, c.Expect.ResourceAttributesAdd) {
				t.Fatal("file-only settings differ (values withheld)")
			}
		})
	}
	for _, c := range vectors.EndpointCases {
		t.Run("endpoint/"+c.Name, func(t *testing.T) {
			if otlpEndpointProtected(c.Endpoint) != c.Allowed {
				t.Fatal("cleartext protection differs")
			}
			for _, key := range endpointFileKeys {
				f := readUserFile(t, key+"="+c.Endpoint+"\n"+otlpHeadersKey+"=Authorization=Bearer%20abc\n")
				if (f.Problem == nil) != c.Allowed {
					t.Fatal("file endpoint refusal differs")
				}
				if f.Problem != nil && f.Problem.Rule != RuleCleartextEndpoint {
					t.Fatal("unexpected endpoint rule")
				}
			}
		})
	}
	for _, c := range vectors.AttributeCases {
		t.Run("attributes/"+c.Name, func(t *testing.T) {
			if (ValidateResourceAttributes(c.Local, c.Add) == nil) != c.Allowed {
				t.Fatal("attribute bound verdict differs")
			}
			raw := attributesKey + "=" + encodeFilePairs(c.Local) + "\n" + attributesAddKey + "=" + encodeFilePairs(c.Add) + "\n"
			f := readUserFile(t, raw)
			if (f.Problem == nil) != c.Allowed {
				t.Fatal("reader attribute verdict differs")
			}
			b, err := RenderOTLPFile(FileConfig{ResourceAttributes: c.Local, ResourceAttributesAdd: c.Add})
			if (err == nil) != c.Allowed {
				t.Fatal("renderer attribute verdict differs")
			}
			if err == nil && readUserFile(t, string(b)).Problem != nil {
				t.Fatal("renderer emitted refused file")
			}
			if f.Problem != nil && strings.Contains(f.Problem.Error(), "private") {
				t.Fatal("attribute value leaked")
			}
		})
	}
}

type resolvedValue = struct{ Value, Source string }

// effectiveRouting maps every OTEL routing key that resolved non-empty to its value and source.
func effectiveRouting(s OTLPSettings) map[string]resolvedValue {
	effective := map[string]resolvedValue{}
	for key, v := range map[string]OTLPValue{otlpEndpointKey: s.Endpoint, otlpProtocolKey: s.Protocol, otlpHeadersKey: s.Headers, otlpTracesEndpointKey: s.TracesEndpoint, otlpMetricsEndpointKey: s.MetricsEndpoint, otlpLogsEndpointKey: s.LogsEndpoint} {
		if v.Source != SourceNone {
			effective[key] = resolvedValue{v.Value, string(v.Source)}
		}
	}
	return effective
}

// routingFileConfig rebuilds the renderer input for a vector's accepted endpoint and protocol keys.
func routingFileConfig(t *testing.T, values map[string]string) FileConfig {
	t.Helper()
	var cfg FileConfig
	fields := map[string]*string{otlpEndpointKey: &cfg.Endpoint, otlpProtocolKey: &cfg.Protocol, otlpTracesEndpointKey: &cfg.TracesEndpoint, otlpMetricsEndpointKey: &cfg.MetricsEndpoint, otlpLogsEndpointKey: &cfg.LogsEndpoint}
	for key, value := range values {
		field, ok := fields[key]
		if !ok {
			t.Fatalf("file_values key %s has no renderer round-trip", key)
		}
		*field = value
	}
	return cfg
}
