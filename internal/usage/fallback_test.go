package usage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fallbackPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(lotanHome(t), "agy-fallback.json")
}

func utc(y int, m time.Month, d, h, min int) time.Time {
	return time.Date(y, m, d, h, min, 0, 0, time.UTC)
}

func TestNextMonthResetUTC(t *testing.T) {
	cases := map[string]struct{ now, want time.Time }{
		"mid-month":     {utc(2025, time.March, 14, 9, 30), utc(2025, time.April, 1, 0, 0)},
		"leap february": {utc(2024, time.February, 29, 23, 59), utc(2024, time.March, 1, 0, 0)},
		"december roll": {utc(2025, time.December, 31, 23, 59), utc(2026, time.January, 1, 0, 0)},
		"non-utc input": {time.Date(2025, time.January, 31, 23, 0, 0, 0, time.FixedZone("x", -2*3600)), utc(2025, time.March, 1, 0, 0)},
	}
	for name, c := range cases {
		if got := NextMonthResetUTC(c.now); !got.Equal(c.want) {
			t.Errorf("%s: got %v, want %v", name, got, c.want)
		}
	}
}

func TestFallbackMissingAndCorruptFailClosed(t *testing.T) {
	path := fallbackPath(t)
	s, err := ReadAgyFallback(path)
	if err != nil || s.IsActive(time.Now()) {
		t.Fatalf("missing: %+v, %v", s, err)
	}
	if err := ClearAgyFallback(path); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"garbage": "{nope", "version": `{"version":2,"active":true}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := ReadAgyFallback(path)
		if !errors.Is(err, ErrAgyFallbackInvalid) || s.IsActive(time.Now()) {
			t.Errorf("%s: %+v, %v", name, s, err)
		}
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err := ReadAgyFallback(path); !errors.Is(err, ErrAgyFallbackUnsafe) || s.Active {
		t.Errorf("0644: %+v, %v", s, err)
	}
}

func TestRecordAgyFallback429QuotaLatchesImmediately(t *testing.T) {
	path := fallbackPath(t)
	now := utc(2025, time.December, 20, 10, 0)
	s, activated, err := RecordAgyFallback429(path, now, true)
	if err != nil || !activated {
		t.Fatalf("activated=%v err=%v", activated, err)
	}
	if s.Source != "auto" || s.Reason != "quota-exhausted" || s.LatchedAtMs != now.UnixMilli() ||
		s.ExpiresAtMs != utc(2026, time.January, 1, 0, 0).UnixMilli() {
		t.Errorf("state = %+v", s)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", info, err)
	}
	got, err := ReadAgyFallback(path)
	if err != nil || !got.IsActive(now) || got.ExpiresAtMs != s.ExpiresAtMs {
		t.Errorf("persisted = %+v, %v", got, err)
	}
}

func TestRecordAgyFallback429SlidingWindow(t *testing.T) {
	path := fallbackPath(t)
	t0 := utc(2025, time.June, 10, 12, 0)
	if s, activated, err := RecordAgyFallback429(path, t0, false); err != nil || activated || s.Active || len(s.Recent429Ms) != 1 {
		t.Fatalf("first: %+v %v %v", s, activated, err)
	}
	// Outside the 5 minute window: the first 429 is pruned, no latch.
	t1 := t0.Add(FallbackWindow + time.Second)
	if s, activated, _ := RecordAgyFallback429(path, t1, false); activated || s.Active || len(s.Recent429Ms) != 1 {
		t.Fatalf("stale first 429 latched: %+v", s)
	}
	// Second inside the window latches.
	t2 := t1.Add(time.Minute)
	s, activated, err := RecordAgyFallback429(path, t2, false)
	if err != nil || !activated || s.Reason != "consecutive-429" || !s.IsActive(t2) {
		t.Fatalf("second: %+v %v %v", s, activated, err)
	}
	// Further 429s on an active latch change nothing.
	again, activated, _ := RecordAgyFallback429(path, t2.Add(time.Second), true)
	if activated || again.LatchedAtMs != s.LatchedAtMs || again.Reason != s.Reason {
		t.Errorf("active latch rewritten: %+v", again)
	}
}

func TestFallbackRecent429Bounded(t *testing.T) {
	path := fallbackPath(t)
	now := utc(2025, time.June, 10, 12, 0)
	s := AgyFallbackState{Recent429Ms: []int64{}}
	for i := 0; i < 20; i++ {
		s.Recent429Ms = append(s.Recent429Ms, now.UnixMilli()-int64(i))
	}
	if err := WriteAgyFallback(path, s); err != nil {
		t.Fatal(err)
	}
	got, _, err := RecordAgyFallback429(path, now.Add(time.Second), false)
	if err != nil || len(got.Recent429Ms) > MaxRecent429 {
		t.Errorf("recent = %d entries, err %v", len(got.Recent429Ms), err)
	}
}

func TestFallbackAutoExpiryAndManualSurvivesMonthRollover(t *testing.T) {
	path := fallbackPath(t)
	now := utc(2025, time.March, 31, 23, 59)
	auto, _, err := RecordAgyFallback429(path, now, true)
	if err != nil {
		t.Fatal(err)
	}
	reset := utc(2025, time.April, 1, 0, 0)
	if !auto.IsActive(reset.Add(-time.Millisecond)) || auto.IsExpired(reset.Add(-time.Millisecond)) {
		t.Error("auto latch lapsed before the reset")
	}
	if auto.IsActive(reset) || !auto.IsExpired(reset) {
		t.Error("auto latch survived 00:00 UTC on the 1st")
	}

	manual, err := SetAgyFallbackManual(path, now, "operator")
	if err != nil {
		t.Fatal(err)
	}
	later := reset.AddDate(1, 0, 0)
	if !manual.IsActive(later) || manual.IsExpired(later) || manual.ExpiresAtMs != 0 || manual.Reason != "manual" {
		t.Errorf("manual = %+v", manual)
	}
	got, err := ReadAgyFallback(path)
	if err != nil || got.Note != "operator" || got.Source != "manual" {
		t.Errorf("persisted manual = %+v, %v", got, err)
	}
}

func TestClearAgyFallbackResetsAutoAndManual(t *testing.T) {
	path := fallbackPath(t)
	now := utc(2025, time.March, 5, 8, 0)
	for _, set := range []func() error{
		func() error { _, _, err := RecordAgyFallback429(path, now, true); return err },
		func() error { _, err := SetAgyFallbackManual(path, now, ""); return err },
	} {
		if err := set(); err != nil {
			t.Fatal(err)
		}
		if err := ClearAgyFallback(path); err != nil {
			t.Fatal(err)
		}
		got, err := ReadAgyFallback(path)
		if err != nil || got.Active || got.Source != "" || len(got.Recent429Ms) != 0 {
			t.Errorf("after clear: %+v, %v", got, err)
		}
	}
}
