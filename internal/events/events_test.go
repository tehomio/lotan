package events

import (
	"encoding/json"
	"testing"
)

func TestEvent_NormalizedData(t *testing.T) {
	t.Run("nil data becomes a non-nil empty map", func(t *testing.T) {
		e := Event{Run: "r", Actor: ActorScheduler, Event: RunClaimed}
		got := e.NormalizedData()
		if got == nil {
			t.Fatal("NormalizedData() returned nil, want non-nil empty map")
		}
		if len(got) != 0 {
			t.Fatalf("NormalizedData() = %v, want empty", got)
		}
		b, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if string(b) != "{}" {
			t.Fatalf("nil Data serialized as %s, want {} (never null)", b)
		}
	})

	t.Run("populated data comes back unchanged", func(t *testing.T) {
		data := map[string]any{"a": 1.0, "b": "two"}
		e := Event{Run: "r", Actor: ActorScheduler, Event: RunClaimed, Data: data}
		got := e.NormalizedData()
		if len(got) != len(data) || got["a"] != data["a"] || got["b"] != data["b"] {
			t.Fatalf("NormalizedData() = %v, want %v", got, data)
		}
	})

	t.Run("an event constructed from normalized data never marshals data as null", func(t *testing.T) {
		e := Event{Run: "r", Actor: ActorScheduler, Event: RunClaimed}
		e.Data = e.NormalizedData()
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(b, &raw); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if string(raw["data"]) != "{}" {
			t.Fatalf("data field = %s, want {}", raw["data"])
		}
	})
}

func TestEventFromJSONMap(t *testing.T) {
	t.Run("full map round-trips every field", func(t *testing.T) {
		raw := map[string]any{
			"run":   "run-1",
			"actor": ActorWorker,
			"event": WorkerPR,
			"data":  map[string]any{"pr": "https://example.com/1"},
			"seq":   json.Number("5"),
			"ts":    "2026-08-11T12:34:56+00:00",
		}
		e, ok := EventFromJSONMap(raw)
		if !ok {
			t.Fatal("EventFromJSONMap returned ok=false, want true")
		}
		if e.Run != "run-1" || e.Actor != ActorWorker || e.Event != WorkerPR || e.Seq != 5 || e.TS != "2026-08-11T12:34:56+00:00" {
			t.Fatalf("EventFromJSONMap = %+v, fields did not round-trip", e)
		}
		if e.Data["pr"] != "https://example.com/1" {
			t.Fatalf("data did not round-trip: %v", e.Data)
		}
	})

	t.Run("missing run/actor/event become empty strings", func(t *testing.T) {
		e, ok := EventFromJSONMap(map[string]any{"seq": json.Number("1")})
		if !ok {
			t.Fatal("ok = false, want true")
		}
		if e.Run != "" || e.Actor != "" || e.Event != "" {
			t.Fatalf("EventFromJSONMap({}) = %+v, want all empty strings", e)
		}
	})

	t.Run("a nil run becomes empty string, not the literal None", func(t *testing.T) {
		e, ok := EventFromJSONMap(map[string]any{"run": nil, "seq": json.Number("1")})
		if !ok {
			t.Fatal("ok = false, want true")
		}
		if e.Run != "" {
			t.Fatalf("run = %q, want empty string (not %q)", e.Run, "None")
		}
	})

	t.Run("a numeric run is formatted", func(t *testing.T) {
		e, ok := EventFromJSONMap(map[string]any{"run": json.Number("42"), "seq": json.Number("1")})
		if !ok {
			t.Fatal("ok = false, want true")
		}
		if e.Run != "42" {
			t.Fatalf("run = %q, want %q", e.Run, "42")
		}
	})

	t.Run("data that is not a map becomes an empty non-nil map", func(t *testing.T) {
		e, ok := EventFromJSONMap(map[string]any{"data": "not a map", "seq": json.Number("1")})
		if !ok {
			t.Fatal("ok = false, want true")
		}
		if e.Data == nil {
			t.Fatal("data = nil, want non-nil empty map")
		}
		if len(e.Data) != 0 {
			t.Fatalf("data = %v, want empty", e.Data)
		}
	})

	t.Run("a missing seq is rejected", func(t *testing.T) {
		if _, ok := EventFromJSONMap(map[string]any{}); ok {
			t.Fatal("ok = true, want false")
		}
	})

	t.Run("seq as an overflowing json.Number gives ok=false", func(t *testing.T) {
		if _, ok := EventFromJSONMap(map[string]any{"seq": json.Number("1e999")}); ok {
			t.Fatal("ok = true, want false")
		}
	})

	t.Run("seq as a numeric string is rejected", func(t *testing.T) {
		if _, ok := EventFromJSONMap(map[string]any{"seq": "5"}); ok {
			t.Fatal("ok = true, want false")
		}
	})

	t.Run("seq as float64 is rejected", func(t *testing.T) {
		if _, ok := EventFromJSONMap(map[string]any{"seq": float64(7)}); ok {
			t.Fatal("ok = true, want false")
		}
	})
}

// TestScalarText pins ScalarText's spelling for every arm: literal text for a
// json.Number (never re-rendered through a float), base 10 for ints, 'g' for a
// native float64, and ok=false for nil and containers.
func TestScalarText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		in     any
		want   string
		wantOK bool
	}{
		{"string", "already a string", "already a string", true},
		{"true", true, "true", true},
		{"false", false, "false", true},
		{"integer literal", json.Number("7"), "7", true},
		{"fraction literal", json.Number("3.5"), "3.5", true},
		{"exponent literal stays literal", json.Number("1e3"), "1e3", true},
		{"trailing zeros stay", json.Number("3.00"), "3.00", true},
		{"negative zero stays", json.Number("-0"), "-0", true},
		{"past int64 verbatim", json.Number("12345678901234567890"), "12345678901234567890", true},
		{"overflowing exponent verbatim", json.Number("1e999"), "1e999", true},
		{"int", 7, "7", true},
		{"negative int", -7, "-7", true},
		{"int64", int64(9223372036854775807), "9223372036854775807", true},
		{"float64 shortest", 0.1, "0.1", true},
		{"float64 g threshold", 1e15, "1e+15", true},
		{"nil", nil, "", false},
		{"array", []any{json.Number("1")}, "", false},
		{"object", map[string]any{"a": json.Number("1")}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ScalarText(tc.in)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("ScalarText(%#v) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
			if c := coerceStr(tc.in); c != tc.want {
				t.Fatalf("coerceStr(%#v) = %q, want %q", tc.in, c, tc.want)
			}
		})
	}
}
