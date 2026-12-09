package usage

import (
	"reflect"
	"testing"
	"time"
)

func TestAgyUsageStockEnvelopePublishesOnlyQuotaAndPreservesPi(t *testing.T) {
	pi, _, now := loadCanonical(t)
	// Stock 1.5.25 shape; changed fractions and dates, no account fields.
	const reply = `{"status":"SUCCESS","response":"not quota data","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.05,"reset_time":"2026-12-06T10:35:54Z"},{"id":"gemini-weekly","remaining_fraction":0.8,"reset_time":"2026-12-13T05:35:54Z"}]},
		{"name":"Claude and GPT models","buckets":[{"id":"3p-5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"3p-weekly","remaining_fraction":0.7,"reset_time":"2026-12-11T06:55:39Z"}]}
	]}}}`
	sample, err := parseAgy([]byte(reply), now)
	if err != nil || len(sample.Buckets) != 4 || sample.Buckets["gemini-5h"].Remaining != 0.05 || sample.Buckets["3p-5h"] != (AgyReading{Remaining: 1}) {
		t.Fatalf("native quotas: %+v, %v", sample, err)
	}
	home := shacharHome(t)
	if err := WriteSnapshot(home, pi, now); err != nil {
		t.Fatal(err)
	}
	if err := PublishAgy(home, sample, now); err != nil {
		t.Fatal(err)
	}
	mixed, err := ReadSnapshot(home, now)
	if err != nil || mixed.PublishedAt != pi.PublishedAt || !reflect.DeepEqual(mixed.Rotations, pi.Rotations) || mixed.Antigravity == nil || len(mixed.Antigravity.Buckets) != 4 {
		t.Fatalf("native publication replaced Pi or lost the extension: %+v, %v", mixed, err)
	}
	now = now.Add(time.Minute)
	pi.PublishedAt = now
	if err := WriteSnapshot(home, pi, now); err != nil {
		t.Fatal(err)
	}
	mixed, err = ReadSnapshot(home, now)
	if err != nil || !mixed.PublishedAt.Equal(now) || !reflect.DeepEqual(mixed.Rotations, pi.Rotations) || mixed.Antigravity == nil || mixed.Antigravity.SampledAtMs != sample.SampledAtMs {
		t.Fatalf("Pi publication erased or re-aged the native sample: %+v, %v", mixed, err)
	}
}
