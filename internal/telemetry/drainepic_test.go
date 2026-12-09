package telemetry

import (
	"net/url"
	"reflect"
	"testing"
)

func TestDrainEpicAttr(t *testing.T) {
	if string(AttrDrainEpic) != "tevel.drain.epic" {
		t.Fatalf("key = %q", AttrDrainEpic)
	}
	for _, tc := range []struct {
		id string
		ok bool
	}{{"tevel-e1", true}, {"", false}, {"bad id", false}} {
		t.Run(tc.id, func(t *testing.T) {
			attr, ok := DrainEpicAttr(tc.id)
			if ok != tc.ok {
				t.Fatalf("ok = %v", ok)
			}
			if ok && (attr.Key != AttrDrainEpic || attr.Value.AsString() != tc.id) {
				t.Fatalf("attribute = %v", attr)
			}
		})
	}
}

func TestStampDrainEpic(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]any
		id   string
		want map[string]any
	}{
		{"safe", map[string]any{}, "tevel-e1", map[string]any{"drain_epic": "tevel-e1"}},
		{"nil", nil, "tevel-e1", nil},
		{"empty", map[string]any{}, "", map[string]any{}},
		{"unsafe", map[string]any{}, "bad id", map[string]any{}},
		{"preserve", map[string]any{"drain_epic": "old"}, "bad id", map[string]any{"drain_epic": "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			StampDrainEpic(tc.data, tc.id)
			if !reflect.DeepEqual(tc.data, tc.want) {
				t.Fatalf("got %#v, want %#v", tc.data, tc.want)
			}
		})
	}
}

func TestStampWorkerDrainEpic(t *testing.T) {
	key := "OTEL_RESOURCE_ATTRIBUTES"
	for _, tc := range []struct {
		name string
		env  map[string]string
		id   string
		want map[string]string
	}{
		{"append", map[string]string{key: "service.name=x,custom=1"}, "tevel-e1", map[string]string{key: "service.name=x,custom=1,tevel.drain.epic=tevel-e1"}},
		{"replace duplicates", map[string]string{key: " , tevel.drain.epic = old=extra , custom=1 ,tevel.drain.epic=old2, tevel.drain.epic , other = v , "}, "tevel-e1", map[string]string{key: "custom=1,other = v,tevel.drain.epic=tevel-e1"}},
		{"missing", map[string]string{}, "a._-9", map[string]string{key: "tevel.drain.epic=" + url.PathEscape("a._-9")}},
		{"unsafe slash", map[string]string{key: "x=1"}, "bad/id", map[string]string{key: "x=1"}},
		{"empty", map[string]string{key: "x=1"}, "", map[string]string{key: "x=1"}},
		{"nil", nil, "tevel-e1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			StampWorkerDrainEpic(tc.env, tc.id)
			if !reflect.DeepEqual(tc.env, tc.want) {
				t.Fatalf("got %#v, want %#v", tc.env, tc.want)
			}
		})
	}
}

func TestDrainEpicFromData(t *testing.T) {
	data := map[string]any{}
	StampDrainEpic(data, "tevel-e1")
	for _, tc := range []struct {
		name string
		data map[string]any
		want string
	}{
		{"round trip", data, "tevel-e1"}, {"literal wire key", map[string]any{"drain_epic": "tevel-e1"}, "tevel-e1"},
		{"nil", nil, ""}, {"non-string", map[string]any{"drain_epic": 1}, ""},
		{"unsafe", map[string]any{"drain_epic": "bad id"}, ""}, {"no fallback", map[string]any{"focus_epic": "tevel-e1"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DrainEpicFromData(tc.data); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
