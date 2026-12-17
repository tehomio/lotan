package telemetry_test

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

func journalDataByKey(kvs []attribute.KeyValue) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range kvs {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestJournalDataAttrsExportsOnlyAllowlistedScalars(t *testing.T) {
	if telemetry.JournalDataAttrs(nil) != nil || telemetry.JournalDataAttrs(map[string]any{}) != nil {
		t.Error("nil/empty map should yield nil")
	}
	p := telemetry.JournalDataPrefix
	secrets := map[string]any{
		"question": "SECRET-q", "options": []any{"SECRET-o"}, "answer": "SECRET-a",
		"text": "SECRET-t", "detail": "SECRET-d", "message": "SECRET-m", "reason": "SECRET-r",
		"argv": []any{"SECRET-v"}, "env": map[string]any{"K": "SECRET-e"},
		"state": map[string]any{"x": "SECRET-s"},
		"spawn": strings.Repeat("a", 129),
	}
	got := telemetry.JournalDataAttrs(secrets)
	if len(got) != len(secrets) {
		t.Fatalf("got %d attrs for %d keys", len(got), len(secrets))
	}
	m := journalDataByKey(got)
	for k, v := range secrets {
		b, _ := json.Marshal(v)
		val, ok := m[p+k+".bytes"]
		if !ok || val.AsInt64() != int64(len(b)) {
			t.Errorf("%s: bytes attr = %v, want %d", k, val, len(b))
		}
		if _, verbatim := m[p+k]; verbatim {
			t.Errorf("%s exported verbatim", k)
		}
	}
	if m[p+"spawn.bytes"].AsInt64() != 131 {
		t.Errorf("spawn bytes = %d", m[p+"spawn.bytes"].AsInt64())
	}
	for _, kv := range got {
		if strings.Contains(kv.Value.String(), "SECRET") {
			t.Errorf("leaked value in %s", kv.Key)
		}
	}

	m = journalDataByKey(telemetry.JournalDataAttrs(map[string]any{
		"spawn": "s-1", "pid": json.Number("123"), "exit_code": 7, "is_draft": true,
		"round": float64(2.5), "at": "build.verify",
	}))
	if m[p+"spawn"].AsString() != "s-1" || m[p+"spawn"].Type() != attribute.STRING {
		t.Error("spawn")
	}
	if m[p+"pid"].Type() != attribute.INT64 || m[p+"pid"].AsInt64() != 123 {
		t.Error("pid")
	}
	if m[p+"exit_code"].Type() != attribute.INT64 || m[p+"exit_code"].AsInt64() != 7 {
		t.Error("exit_code")
	}
	if m[p+"is_draft"].Type() != attribute.BOOL || !m[p+"is_draft"].AsBool() {
		t.Error("is_draft")
	}
	if m[p+"round"].Type() != attribute.FLOAT64 || m[p+"round"].AsFloat64() != 2.5 {
		t.Error("round")
	}
	if m[p+"at"].AsString() != "build.verify" {
		t.Error("at verbatim")
	}

	bad := journalDataByKey(telemetry.JournalDataAttrs(map[string]any{"at": "Build.Verify"}))
	if _, ok := bad[p+"at"]; ok || bad[p+"at.bytes"].AsInt64() != int64(len(`"Build.Verify"`)) {
		t.Errorf("bad at = %v", bad)
	}

	ordered := telemetry.JournalDataAttrs(map[string]any{"pid": 1, "at": "a.b", "bead": "x", "zzz": 1})
	var keys []string
	for _, kv := range ordered {
		keys = append(keys, string(kv.Key))
	}
	want := []string{p + "at", p + "bead", p + "pid", p + "zzz.bytes"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v", keys)
	}
}

func TestJournalDataAttrsEdges(t *testing.T) {
	p := telemetry.JournalDataPrefix
	one := func(k string, v any) attribute.Value {
		got := telemetry.JournalDataAttrs(map[string]any{k: v})
		if len(got) != 1 {
			t.Fatalf("%s: %d attrs", k, len(got))
		}
		return got[0].Value
	}
	key := func(k string, v any) string {
		return string(telemetry.JournalDataAttrs(map[string]any{k: v})[0].Key)
	}

	s128, s129 := strings.Repeat("a", 128), strings.Repeat("a", 129)
	if k := key("bead", s128); k != p+"bead" {
		t.Errorf("128-byte string key = %s", k)
	}
	if v := one("bead", s128); v.AsString() != s128 {
		t.Error("128-byte string not kept verbatim")
	}
	if k := key("bead", s129); k != p+"bead.bytes" {
		t.Errorf("129-byte string key = %s", k)
	}

	at128 := "a." + strings.Repeat("b", 126)
	at129 := "a." + strings.Repeat("b", 127)
	if k := key("at", at128); k != p+"at" {
		t.Errorf("128-byte at key = %s", k)
	}
	if k := key("at", at129); k != p+"at.bytes" {
		t.Errorf("129-byte at key = %s", k)
	}
	if k := key("at", 5); k != p+"at.bytes" {
		t.Errorf("non-string at key = %s", k)
	}

	if v := one("pid", uint64(1)<<63); v.Type() != attribute.FLOAT64 || v.AsFloat64() != float64(uint64(1)<<63) {
		t.Errorf("uint64 > MaxInt64 = %v (%v)", v, v.Type())
	}
	if v := one("pid", uint64(7)); v.Type() != attribute.INT64 || v.AsInt64() != 7 {
		t.Errorf("uint64 small = %v", v)
	}
	if v := one("pid", uint64(math.MaxInt64)); v.Type() != attribute.INT64 || v.AsInt64() != math.MaxInt64 {
		t.Errorf("uint64 MaxInt64 = %v (%v)", v, v.Type())
	}
	if v := one("pid", float32(1.5)); v.Type() != attribute.FLOAT64 || v.AsFloat64() != 1.5 {
		t.Errorf("float32 = %v (%v)", v, v.Type())
	}
	if v := one("pid", json.Number("2.5")); v.Type() != attribute.FLOAT64 || v.AsFloat64() != 2.5 {
		t.Errorf("json.Number float = %v", v)
	}
	if k := key("pid", "x"+s129); k != p+"pid.bytes" {
		t.Errorf("long string = %s", k)
	}

	cases := map[string]any{
		"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736", "prev_trace_id": "0af7651916cd43dd8448eb211c80319c",
		"prev_span_id": "00f067aa0ba902b7", "spawn": "s-1", "pid": 42, "exit_code": 3, "signal": "TERM",
		"state": "running", "ci": "green", "number": 12, "is_draft": true, "phase": "build.verify",
		"bead": "tevel-t4shj.1", "domain": "agentic", "pane": "%3", "round": 2,
	}
	if len(cases) != 16 {
		t.Fatalf("allowlist cases = %d", len(cases))
	}
	for k, v := range cases {
		got := telemetry.JournalDataAttrs(map[string]any{k: v})
		if len(got) != 1 || string(got[0].Key) != p+k {
			t.Errorf("allowlisted %s not verbatim: %v", k, got)
			continue
		}
		switch x := v.(type) {
		case string:
			if got[0].Value.AsString() != x {
				t.Errorf("%s value = %v", k, got[0].Value)
			}
		case int:
			if got[0].Value.AsInt64() != int64(x) {
				t.Errorf("%s value = %v", k, got[0].Value)
			}
		case bool:
			if !got[0].Value.AsBool() {
				t.Errorf("%s value = %v", k, got[0].Value)
			}
		}
	}

	// json.Marshal failure falls back to the fmt.Sprint length.
	ch := make(chan int)
	if v := one("zzz", ch); v.AsInt64() != int64(len(fmt.Sprint(ch))) || key("zzz", ch) != p+"zzz.bytes" {
		t.Errorf("chan fallback = %v", v)
	}
	if v := one("zzz", math.NaN()); v.AsInt64() != 3 {
		t.Errorf("NaN fallback = %v", v)
	}
}

func TestJournalDataAttrsBoundsNonAllowlistedKeys(t *testing.T) {
	p := telemetry.JournalDataPrefix
	other := p + "_other.bytes"
	unsafe := map[string]any{
		strings.Repeat("k", 129): "v1",
		"has space":              "v22",
		"ctl\nkey":               "v333",
		"tab\tkey":               1,
		"UPPER":                  true,
		"":                       nil,
		"dot.at.end\x00":         "x",
	}
	for k, v := range unsafe {
		got := telemetry.JournalDataAttrs(map[string]any{k: v})
		b, _ := json.Marshal(v)
		if len(got) != 1 || string(got[0].Key) != other || got[0].Value.AsInt64() != int64(len(b)) {
			t.Errorf("key %q: got %v, want single %s=%d", k, got, other, len(b))
		}
	}

	// Every rejected key folds into one placeholder whose size is the sum;
	// safe non-allowlisted keys keep their own .bytes attribute.
	mixed := map[string]any{
		strings.Repeat("k", 129): "v1", "has space": "v22", "safe_key": "abc",
		strings.Repeat("s", 128): 7, "bead": "x",
	}
	got := telemetry.JournalDataAttrs(mixed)
	m := journalDataByKey(got)
	if len(got) != len(m) {
		t.Fatalf("duplicate attribute keys: %v", got)
	}
	if m[other].AsInt64() != int64(len(`"v1"`)+len(`"v22"`)) {
		t.Errorf("%s = %v", other, m[other])
	}
	if m[p+"safe_key.bytes"].AsInt64() != int64(len(`"abc"`)) {
		t.Errorf("safe_key.bytes = %v", m[p+"safe_key.bytes"])
	}
	if m[p+strings.Repeat("s", 128)+".bytes"].AsInt64() != 1 {
		t.Error("128-byte safe key should keep its own .bytes attribute")
	}
	if m[p+"bead"].AsString() != "x" {
		t.Error("allowlisted bead not verbatim")
	}
	if len(got) != 4 {
		t.Errorf("got %d attrs, want 4: %v", len(got), got)
	}
	for _, kv := range got {
		if strings.ContainsAny(string(kv.Key), " \n\t") || len(kv.Key) > len(p)+128+len(".bytes") {
			t.Errorf("unbounded key %q", kv.Key)
		}
	}
}

func TestJournalDataAttrsExportsProviderAndCrossFamily(t *testing.T) {
	p := telemetry.JournalDataPrefix
	pk, cf := events.RunSpawnedProviderKey, events.RunSpawnedCrossFamilyKey

	m := journalDataByKey(telemetry.JournalDataAttrs(map[string]any{
		pk: "openai-codex", cf: false,
	}))
	if len(m) != 2 {
		t.Fatalf("got %d attrs, want 2: %v", len(m), m)
	}
	if v := m[p+pk]; v.Type() != attribute.STRING || v.AsString() != "openai-codex" {
		t.Errorf("provider = %v (%v)", v, v.Type())
	}
	if v := m[p+cf]; v.Type() != attribute.BOOL || v.AsBool() {
		t.Errorf("cross_family false = %v (%v)", v, v.Type())
	}
	if _, ok := m[p+pk+".bytes"]; ok {
		t.Error("provider exported a .bytes attribute alongside the verbatim one")
	}
	if _, ok := m[p+cf+".bytes"]; ok {
		t.Error("cross_family exported a .bytes attribute alongside the verbatim one")
	}

	m = journalDataByKey(telemetry.JournalDataAttrs(map[string]any{cf: true}))
	if v := m[p+cf]; v.Type() != attribute.BOOL || !v.AsBool() {
		t.Errorf("cross_family true = %v (%v)", v, v.Type())
	}

	long := strings.Repeat("a", 129)
	m = journalDataByKey(telemetry.JournalDataAttrs(map[string]any{pk: long}))
	if _, verbatim := m[p+pk]; verbatim {
		t.Error("129-byte provider exported verbatim")
	}
	if v := m[p+pk+".bytes"]; v.AsInt64() != 131 {
		t.Errorf("provider bytes = %d, want 131", v.AsInt64())
	}

	m = journalDataByKey(telemetry.JournalDataAttrs(map[string]any{cf: map[string]any{"x": "SECRET"}}))
	if _, verbatim := m[p+cf]; verbatim {
		t.Error("map cross_family exported verbatim")
	}
	if _, ok := m[p+cf+".bytes"]; !ok || len(m) != 1 {
		t.Errorf("map cross_family attrs = %v, want only %s.bytes", m, p+cf)
	}
}

func TestJournalDataAttrsExportsAgyFallback(t *testing.T) {
	p := telemetry.JournalDataPrefix
	k := events.RunSpawnedAgyFallbackKey

	m := journalDataByKey(telemetry.JournalDataAttrs(map[string]any{k: true}))
	if v := m[p+k]; v.Type() != attribute.BOOL || !v.AsBool() {
		t.Errorf("agy_fallback = %v (%v), want verbatim bool true", v, v.Type())
	}
	if _, ok := m[p+k+".bytes"]; ok || len(m) != 1 {
		t.Errorf("agy_fallback attrs = %v, want only the verbatim bool", m)
	}
}

func TestJournalDataAttrsExportsTier(t *testing.T) {
	p := telemetry.JournalDataPrefix
	tk, pk, cf := events.RunSpawnedTierKey, events.RunSpawnedProviderKey, events.RunSpawnedCrossFamilyKey

	m := journalDataByKey(telemetry.JournalDataAttrs(map[string]any{tk: "fast"}))
	if len(m) != 1 {
		t.Fatalf("got %d attrs, want 1: %v", len(m), m)
	}
	if v := m[p+tk]; v.Type() != attribute.STRING || v.AsString() != "fast" {
		t.Errorf("tier = %v (%v)", v, v.Type())
	}
	if _, ok := m[p+tk+".bytes"]; ok {
		t.Error("tier exported a .bytes attribute alongside the verbatim one")
	}

	base := map[string]any{pk: "openai-codex", cf: false}
	want := telemetry.JournalDataAttrs(base)
	got := telemetry.JournalDataAttrs(map[string]any{pk: "openai-codex", cf: false})
	if len(got) != len(want) {
		t.Fatalf("without tier: got %d attrs, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Key != want[i].Key || got[i].Value != want[i].Value {
			t.Errorf("without tier: attr %d = %v, want %v", i, got[i], want[i])
		}
	}
	if _, ok := journalDataByKey(got)[p+tk]; ok {
		t.Error("tier attribute present when tier absent")
	}

	long := strings.Repeat("t", 129)
	m = journalDataByKey(telemetry.JournalDataAttrs(map[string]any{tk: long}))
	if _, verbatim := m[p+tk]; verbatim {
		t.Error("129-byte tier exported verbatim")
	}
	if v := m[p+tk+".bytes"]; v.AsInt64() != 131 {
		t.Errorf("tier bytes = %d, want 131", v.AsInt64())
	}
}
