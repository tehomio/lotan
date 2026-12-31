package budget

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/pricing"
)

var noon = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

func testPrices() pricing.PriceTable {
	return pricing.PriceTable{Version: "t", Currency: "USD", Prices: []pricing.Price{
		// $1 per million input tokens, nothing else.
		{Provider: "anthropic", Model: "m1", Input: 1},
	}}
}

func usageEvent(ts string, spawn string, input int64, model string) events.Event {
	data := map[string]any{"spawn": spawn, "input_tokens": input, "output_tokens": 0, "request_model": model}
	return events.Event{Event: workerUsageEvent, TS: ts, Data: data}
}

func appendUsage(t *testing.T, dir string, e events.Event) {
	t.Helper()
	if _, err := journal.Append(journal.Path(dir), journal.Entry{Run: filepath.Base(dir), Event: e.Event, Data: e.Data, Actor: events.ActorWorker},
		func() time.Time { t, _ := time.Parse(time.RFC3339, e.TS); return t }); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Active API spend guardrails and user-overridable pricing
func TestBudgetRunSpendPricesJournaledAndLiveUsage(t *testing.T) {
	tracker := Tracker{Prices: testPrices()}
	records := []events.Event{
		usageEvent("2026-07-28T10:00:00Z", "s1", 2_000_000, "m1"),
		usageEvent("2026-07-28T11:00:00Z", "s2", 1_000_000, "unpriced"),
	}
	live := map[string]any{"input_tokens": 500_000, "output_tokens": 0, "request_model": "m1"}
	got := tracker.Run(records, live)
	if got.USD != 2.5 || got.Tokens != 3_500_000 || got.USDKnown {
		t.Errorf("run spend = %+v; want $2.50 over 3.5M tokens with USD marked unknown (one model is unpriced)", got)
	}
	if clean := tracker.Run(records[:1], nil); !clean.USDKnown || clean.USD != 2 {
		t.Errorf("priced-only spend = %+v; want $2 known", clean)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Active API spend guardrails and user-overridable pricing
func TestBudgetDailySpendCountsOnlyTodayAcrossRunsAndArchives(t *testing.T) {
	root := t.TempDir()
	runs, archive := filepath.Join(root, "runs"), filepath.Join(root, "archive")
	active := filepath.Join(runs, "a1")
	appendUsage(t, active, usageEvent("2026-07-27T23:00:00Z", "s0", 9_000_000, "m1")) // yesterday
	appendUsage(t, active, usageEvent("2026-07-28T09:00:00Z", "s1", 1_000_000, "m1"))
	appendUsage(t, filepath.Join(archive, "a0-20260728T080000Z"), usageEvent("2026-07-28T07:00:00Z", "s2", 3_000_000, "m1"))
	appendUsage(t, filepath.Join(archive, "a9-20260727T080000Z"), usageEvent("2026-07-27T07:00:00Z", "s3", 7_000_000, "m1")) // archived yesterday: not opened
	if err := os.WriteFile(filepath.Join(active, "worker-usage.json"), []byte(`{"input_tokens":500000,"output_tokens":0,"request_model":"m1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got := Tracker{Prices: testPrices()}.Daily(runs, archive, noon)
	if got.USD != 4.5 || got.Tokens != 4_500_000 || !got.USDKnown {
		t.Errorf("daily spend = %+v; want today's $4.50 (yesterday and the older archive excluded)", got)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Active API spend guardrails and user-overridable pricing
func TestBudgetJudgeWarnsAtRatioAndExceedsAboveCap(t *testing.T) {
	tracker := Tracker{Caps: config.APIBudget{MaxUSDPerRun: 5, MaxTokensPerDay: 1000, WarnRatio: 0.8}}
	known := func(usd float64, tokens int64) Spend { return Spend{USD: usd, USDKnown: true, Tokens: tokens} }
	cases := []struct {
		name string
		run  Spend
		day  Spend
		want Level
		cap  string
	}{
		{"under", known(3.9, 0), known(0, 0), LevelOK, ""},
		{"at warn ratio", known(4, 0), known(0, 0), LevelWarn, CapUSDPerRun},
		{"at the cap is not over it", known(5, 0), known(0, 0), LevelWarn, CapUSDPerRun},
		{"over the run cap", known(5.4, 0), known(0, 0), LevelExceeded, CapUSDPerRun},
		{"daily tokens over", known(0, 0), known(0, 1001), LevelExceeded, CapTokensPerDay},
		{"exceeded beats a warning", known(4.5, 0), known(0, 2000), LevelExceeded, CapTokensPerDay},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if v := tracker.Judge(c.run, c.day); v.Level != c.want || v.Cap != c.cap {
				t.Errorf("verdict = %+v; want level %d cap %q", v, c.want, c.cap)
			}
		})
	}
	if v := tracker.Judge(Spend{Tokens: 10}, known(0, 0)); !v.UnpricedUSD {
		t.Error("an unpriced run under a USD cap must be flagged")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Active API spend guardrails and user-overridable pricing
func TestBudgetAdmissionHoldsWhenADailyCapIsMet(t *testing.T) {
	tracker := Tracker{Caps: config.APIBudget{MaxUSDPerDay: 20, MaxTokensPerDay: 100}}
	if _, held := tracker.Admission(Spend{USD: 19.99, Tokens: 99}); held {
		t.Error("held below both daily caps")
	}
	if v, held := tracker.Admission(Spend{USD: 20}); !held || v.Cap != CapUSDPerDay {
		t.Errorf("a met USD cap: held=%v verdict=%+v", held, v)
	}
	if v, held := tracker.Admission(Spend{Tokens: 100}); !held || v.Cap != CapTokensPerDay {
		t.Errorf("a met token cap: held=%v verdict=%+v", held, v)
	}
}
