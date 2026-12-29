package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// attributeSentinel is a distinctive attribute value, so a refusal that
// echoes a value is caught.
const attributeSentinel = "sentinel-attribute-value"

// loadAttributeLayers loads a fresh repository whose committed layer is
// committed, home-local layer is home, environment-named layer is env and
// explicit layer is explicit; an empty body leaves that layer out.
func loadAttributeLayers(t *testing.T, committed, home, env, explicit string) (Telemetry, error) {
	t.Helper()
	repo := newRepo(t)
	if committed != "" {
		write(t, repo, NeutralConfigRelPath, committed)
	}
	if home != "" {
		write(t, repo, LocalConfigRelPath, home)
	}
	if env != "" {
		envPath := filepath.Join(t.TempDir(), "env.toml")
		write(t, filepath.Dir(envPath), filepath.Base(envPath), env)
		t.Setenv(ConfigPathEnv, envPath)
	}
	explicitPath := ""
	if explicit != "" {
		explicitPath = writeExplicit(t, explicit)
	}
	cfg, err := Load(repo, explicitPath)
	return cfg.Telemetry, err
}

// wantAttributes fails unless got carries exactly local and committed as its
// two attribute maps (nil and empty alike meaning none) and every other field
// at its default, so attributes never leak into another Telemetry field.
func wantAttributes(t *testing.T, got Telemetry, local, committed map[string]string) {
	t.Helper()
	same := func(a, b map[string]string) bool { return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b) }
	if !same(got.LocalAttributes, local) || !same(got.CommittedAttributes, committed) {
		t.Fatalf("LocalAttributes = %v, CommittedAttributes = %v; want %v and %v",
			got.LocalAttributes, got.CommittedAttributes, local, committed)
	}
	rest := got
	rest.LocalAttributes, rest.CommittedAttributes = nil, nil
	if !reflect.DeepEqual(rest, DefaultTelemetry()) {
		t.Fatalf("attributes leaked into another field: %+v", rest)
	}
}

// The committed layer's [telemetry.attributes] is committed-class, in every
// TOML spelling.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry resource attributes are layer-classed
func TestTelemetryAttributesCommittedLayerIsCommittedClass(t *testing.T) {
	for _, body := range []string{
		"[telemetry.attributes]\nteam = \"platform\"\n",
		"telemetry.attributes.team = \"platform\"\n",
		"telemetry = {attributes = {team = \"platform\"}}\n",
		"[telemetry]\nattributes = {team = \"platform\"}\n",
	} {
		got, err := loadAttributeLayers(t, body, "", "", "")
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		wantAttributes(t, got, nil, map[string]string{"team": "platform"})
	}
}

// The home-local, environment-named and explicit layers are local-class.
func TestTelemetryAttributesLocalLayersAreLocalClass(t *testing.T) {
	body := "[telemetry.attributes]\nteam = \"core\"\n"
	for name, layers := range map[string][4]string{
		"home":     {"", body, "", ""},
		"env":      {"", "", body, ""},
		"explicit": {"", "", "", body},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := loadAttributeLayers(t, layers[0], layers[1], layers[2], layers[3])
			if err != nil {
				t.Fatal(err)
			}
			wantAttributes(t, got, map[string]string{"team": "core"}, nil)
		})
	}
}

// A key set in both classes appears only in LocalAttributes, with the local
// value; a committed-only key stays committed-class.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry resource attributes are layer-classed
func TestTelemetryAttributesLocalWinsOverCommitted(t *testing.T) {
	got, err := loadAttributeLayers(t,
		"[telemetry.attributes]\nteam = \"platform\"\nregion = \"eu\"\n",
		"[telemetry.attributes]\nteam = \"core\"\n", "", "")
	if err != nil {
		t.Fatal(err)
	}
	wantAttributes(t, got, map[string]string{"team": "core"}, map[string]string{"region": "eu"})
}

// Within the local class the layers merge key by key in layer order: home,
// then the environment-named layer, then the explicit file.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry resource attributes are layer-classed
func TestTelemetryAttributesMergeInLayerOrder(t *testing.T) {
	got, err := loadAttributeLayers(t, "",
		"[telemetry.attributes]\na = \"home\"\nb = \"home\"\nc = \"home\"\n",
		"[telemetry.attributes]\nb = \"env\"\nc = \"env\"\n",
		"[telemetry.attributes]\nc = \"explicit\"\n")
	if err != nil {
		t.Fatal(err)
	}
	wantAttributes(t, got, map[string]string{"a": "home", "b": "env", "c": "explicit"}, nil)
}

// An explicit file that is the committed policy under another name is held to
// the committed-only refusals, and so its attributes are committed-class.
func TestTelemetryAttributesPolicyAliasIsCommittedClass(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[telemetry.attributes]\nteam = \"platform\"\n")
	alias := filepath.Join(t.TempDir(), "alias.toml")
	if err := os.Symlink(filepath.Join(repo, NeutralConfigRelPath), alias); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(repo, alias)
	if err != nil {
		t.Fatal(err)
	}
	wantAttributes(t, cfg.Telemetry, nil, map[string]string{"team": "platform"})
}

// expand: with no attributes table both maps are empty and the table is
// today's default; an empty attributes table is the same.
func TestTelemetryAttributesAbsentLeavesTodaysValues(t *testing.T) {
	for _, body := range []string{"", "[telemetry]\n", "[telemetry.attributes]\n"} {
		got, err := loadAttributeLayers(t, body, body, "", body)
		if err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
		wantAttributes(t, got, nil, nil)
	}
	// The committed kill switch still loads beside committed attributes.
	got, err := loadAttributeLayers(t, "[telemetry]\nenabled = false\n[telemetry.attributes]\nteam = \"platform\"\n",
		"", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled || !reflect.DeepEqual(got.CommittedAttributes, map[string]string{"team": "platform"}) {
		t.Fatalf("Telemetry = %+v, want disabled with team committed-class", got)
	}
}

// The attribute keys are not unknown keys; a case variant of the table name
// still is, and so is a stray field name.
func TestTelemetryAttributesNotReportedUnknown(t *testing.T) {
	for _, body := range []string{
		"[telemetry.attributes]\nteam = \"platform\"\n",
		"telemetry.attributes.\"service.namespace\" = \"lab\"\n",
	} {
		if _, err := loadAttributeLayers(t, body, "", "", body); err != nil {
			t.Fatalf("Load(%q): %v", body, err)
		}
	}
	for _, tc := range []struct{ body, key string }{
		{"[telemetry.ATTRIBUTES]\nteam = \"x\"\n", "telemetry.ATTRIBUTES"},
		{"[telemetry]\nlocal_attributes = {team = \"x\"}\n", "telemetry.local_attributes"},
		{"[telemetry]\nLocalAttributes = {team = \"x\"}\n", "telemetry.LocalAttributes"},
	} {
		_, err := loadAttributeLayers(t, "", "", "", tc.body)
		requireRefusalNaming(t, tc.body, err, "unknown key", tc.key)
	}
}

// The 16-key bound counts the union of both classes: a key set in both counts
// once, and 17 distinct keys across the layers are refused naming the table.
func TestTelemetryAttributesKeyBoundCountsBothClasses(t *testing.T) {
	table := func(from, to int, value string) string {
		var b strings.Builder
		b.WriteString("[telemetry.attributes]\n")
		for i := from; i < to; i++ {
			fmt.Fprintf(&b, "key%d = %q\n", i, value)
		}
		return b.String()
	}
	got, err := loadAttributeLayers(t, table(0, 16, "committed"), table(0, 8, "local"), "", "")
	if err != nil {
		t.Fatalf("16 distinct keys with overlap: %v", err)
	}
	if len(got.LocalAttributes) != 8 || len(got.CommittedAttributes) != 8 {
		t.Fatalf("LocalAttributes %v, CommittedAttributes %v; want 8 and 8", got.LocalAttributes, got.CommittedAttributes)
	}
	body := table(0, 9, attributeSentinel) + " / " + table(9, 17, attributeSentinel)
	_, err = loadAttributeLayers(t, table(0, 9, attributeSentinel), table(9, 17, attributeSentinel), "", "")
	requireRefusalNaming(t, body, err, "telemetry.attributes", "16")
	if strings.Contains(err.Error(), attributeSentinel) {
		t.Fatalf("refusal echoes a value: %v", err)
	}
}

// A bad key, a bad value or a non-string value is refused naming the key and
// never the value, from either class.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry resource attributes are bounded
func TestTelemetryAttributesBoundsRefusedNamingKey(t *testing.T) {
	long := strings.Repeat("x", 129)
	for _, tc := range []struct{ name, entry, key string }{
		{"key digit", "1team = \"" + attributeSentinel + "\"", "1team"},
		{"key underscore", "_team = \"" + attributeSentinel + "\"", "_team"},
		{"key space", "\"bad key\" = \"" + attributeSentinel + "\"", "bad key"},
		{"key empty", "\"\" = \"" + attributeSentinel + "\"", `""`},
		{"key long", "A" + strings.Repeat("x", 128) + " = \"" + attributeSentinel + "\"", "A" + strings.Repeat("x", 128)},
		{"value empty", "team = \"\"", "telemetry.attributes.team"},
		{"value long", "team = \"" + attributeSentinel + long + "\"", "telemetry.attributes.team"},
		{"value newline", "team = \"" + attributeSentinel + "\\nmore\"", "telemetry.attributes.team"},
		{"value tab", "team = \"" + attributeSentinel + "\\tmore\"", "telemetry.attributes.team"},
		{"value c1", "team = \"" + attributeSentinel + "\\u0085more\"", "telemetry.attributes.team"},
		{"value format", "team = \"" + attributeSentinel + "\\u200bmore\"", "telemetry.attributes.team"},
		{"value bidi", "team = \"" + attributeSentinel + "\\u202emore\"", "telemetry.attributes.team"},
		{"value line separator", "team = \"" + attributeSentinel + "\\u2028more\"", "telemetry.attributes.team"},
		{"value paragraph separator", "team = \"" + attributeSentinel + "\\u2029more\"", "telemetry.attributes.team"},
		{"value integer", "team = 424242424242", "team"},
		{"value bool", "team = true", "team"},
		{"value array", "team = [\"" + attributeSentinel + "\"]", "team"},
		{"value table", "team = {x = \"" + attributeSentinel + "\"}", "team"},
		{"value dotted table", "team.x = \"" + attributeSentinel + "\"", "team"},
	} {
		body := "[telemetry.attributes]\n" + tc.entry + "\n"
		for class, layers := range map[string][4]string{
			"committed": {body, "", "", ""},
			"local":     {"", "", "", body},
		} {
			t.Run(tc.name+"/"+class, func(t *testing.T) {
				_, err := loadAttributeLayers(t, layers[0], layers[1], layers[2], layers[3])
				requireRefusalNaming(t, body, err, "telemetry.attributes", tc.key)
				for _, leak := range []string{attributeSentinel, "424242424242"} {
					if strings.Contains(err.Error(), leak) {
						t.Fatalf("refusal echoes a value: %v", err)
					}
				}
			})
		}
	}
	// Accepted edges: one-byte and 128-byte values, spaces inside, a 128-byte
	// key, the full key alphabet and a multi-byte value within 128 bytes.
	body := "[telemetry.attributes]\n" +
		"a = \"x\"\n" +
		"b = \"" + strings.Repeat("x", 128) + "\"\n" +
		"c = \" spaced value \"\n" +
		"A" + strings.Repeat("x", 127) + " = \"v\"\n" +
		"\"a.B_0-z\" = \"v\"\n" +
		"e = \"" + strings.Repeat("é", 64) + "\"\n"
	if _, err := loadAttributeLayers(t, "", "", "", body); err != nil {
		t.Fatalf("Load(%q): %v", body, err)
	}
}

// A [telemetry.attributes] that is not a table is refused naming it.
func TestTelemetryAttributesNotATableRefused(t *testing.T) {
	for _, body := range []string{
		"[telemetry]\nattributes = \"" + attributeSentinel + "\"\n",
		"[telemetry]\nattributes = [\"" + attributeSentinel + "\"]\n",
	} {
		_, err := loadAttributeLayers(t, body, "", "", "")
		requireRefusalNaming(t, body, err, "telemetry.attributes")
		if strings.Contains(err.Error(), attributeSentinel) {
			t.Fatalf("refusal echoes a value: %v", err)
		}
	}
}

// Attributes need no endpoint, and validateTelemetry still runs on the merged
// table beside them.
func TestTelemetryAttributesWithRoutingValidation(t *testing.T) {
	got, err := loadAttributeLayers(t, "", "", "",
		"[telemetry]\notlp_endpoint = \""+telemetryEndpoint+"\"\n[telemetry.attributes]\nteam = \"core\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got.OTLPEndpoint != telemetryEndpoint || !reflect.DeepEqual(got.LocalAttributes, map[string]string{"team": "core"}) {
		t.Fatalf("Telemetry = %+v", got)
	}
	body := "[telemetry]\notlp_protocol = \"http/json\"\n[telemetry.attributes]\nteam = \"core\"\n"
	_, err = loadAttributeLayers(t, "", "", "", body)
	requireRefusalNaming(t, body, err, "telemetry.otlp_protocol")
	body = "[telemetry]\ncredential_env = \"SENTINEL_VAR\"\n[telemetry.attributes]\nteam = \"core\"\n"
	_, err = loadAttributeLayers(t, "", "", "", body)
	requireRefusalNaming(t, body, err, "telemetry.credential_env", "needs an endpoint")
	// The committed-layer refusal still covers every local-only key beside
	// committed attributes.
	body = "[telemetry]\notlp_endpoint = \"" + telemetryEndpoint + "\"\n[telemetry.attributes]\nteam = \"core\"\n"
	_, err = loadAttributeLayers(t, body, "", "", "")
	requireRefusalNaming(t, body, err, "telemetry.otlp_endpoint", LocalLayerName)
}

// TestTelemetryAttributesAgreeWithSharedVectors runs every attribute-bound
// case of the shared user-config vectors through the configuration validator
// (local as LocalAttributes, add as CommittedAttributes): each verdict must
// match the vector, which the telemetry package's ValidateResourceAttributes
// and file reader also pass, so the config mirror and the runtime rule cannot
// drift.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Telemetry resource attributes are bounded
func TestTelemetryAttributesAgreeWithSharedVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "telemetry", "testdata", "user-config-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		AttributeCases []struct {
			Name    string            `json:"name"`
			Local   map[string]string `json:"local"`
			Add     map[string]string `json:"add"`
			Allowed *bool             `json:"allowed"`
		} `json:"attribute_cases"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors.AttributeCases) == 0 {
		t.Fatal("no attribute_cases in the shared vectors")
	}
	for _, c := range vectors.AttributeCases {
		if c.Allowed == nil {
			t.Fatalf("attribute case %q lacks allowed", c.Name)
		}
		section := DefaultTelemetry()
		section.LocalAttributes, section.CommittedAttributes = c.Local, c.Add
		_, err := validateTelemetryAttributes(section)
		if (err == nil) != *c.Allowed {
			t.Errorf("%s: validateTelemetryAttributes error = %v, want allowed %v", c.Name, err, *c.Allowed)
		}
		for _, attrs := range []map[string]string{c.Local, c.Add} {
			for _, v := range attrs {
				if err != nil && len(v) > 1 && strings.Contains(err.Error(), v) {
					t.Errorf("%s: refusal %q echoes a value", c.Name, err)
				}
			}
		}
	}
}

// validateTelemetryAttributes moves nothing into CommittedAttributes and does
// not alias the caller's maps when it drops an overridden committed key.
func TestTelemetryAttributesOverrideDoesNotMutateInput(t *testing.T) {
	committed := map[string]string{"team": "platform", "region": "eu"}
	section := DefaultTelemetry()
	section.LocalAttributes = map[string]string{"team": "core"}
	section.CommittedAttributes = committed
	got, err := validateTelemetryAttributes(section)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.CommittedAttributes, map[string]string{"region": "eu"}) ||
		!reflect.DeepEqual(got.LocalAttributes, map[string]string{"team": "core"}) {
		t.Fatalf("got Local %v, Committed %v", got.LocalAttributes, got.CommittedAttributes)
	}
	if len(committed) != 2 {
		t.Fatalf("input map mutated: %v", committed)
	}
}
