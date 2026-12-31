package sessiontrace

import (
	"reflect"
	"testing"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Subscription gauges carry the provider (R5)
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#One pool series per provider (R5)
func TestLiveUsageProviderAttribute(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "pool", Window: "five_hour", Provider: "openai", Ratio: 0.2},
		{Account: "pool", Window: "five_hour", Provider: "anthropic", Ratio: 0.1},
		{Account: "anthropic-account-2", Window: "five_hour", Provider: "anthropic", Ratio: 0.3},
		{Account: "legacy", Window: "five_hour", Ratio: 0.4},
		{Account: "bad", Window: "five_hour", Provider: "Bad Provider", Ratio: 0.5},
	})
	got := liveCollect(t, r)["lotan.subscription.usage_ratio"]
	if len(got) != 4 {
		t.Fatalf("want 4 series (unsafe provider dropped), got %v", got)
	}
	by := map[string]float64{}
	for _, s := range got {
		p, has := s.attrs["lotan.usage.provider"]
		if s.attrs["lotan.usage.account"] == "legacy" {
			if has {
				t.Fatalf("empty provider must export no attribute: %v", s.attrs)
			}
			continue
		}
		by[s.attrs["lotan.usage.account"]+"/"+p] = s.value
	}
	want := map[string]float64{"pool/openai": 0.2, "pool/anthropic": 0.1, "anthropic-account-2/anthropic": 0.3}
	if !reflect.DeepEqual(by, want) {
		t.Fatalf("by = %v, want %v", by, want)
	}
}

func TestLiveUsageProviderSortOrder(t *testing.T) {
	l, _ := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "pool", Window: "w", Provider: "openai"},
		{Account: "pool", Window: "w", Provider: "anthropic"},
		{Account: "a", Window: "z"},
	})
	var order []string
	for _, s := range l.usage {
		order = append(order, s.Account+"/"+s.Window+"/"+s.Provider)
	}
	if want := []string{"a/z/", "pool/w/anthropic", "pool/w/openai"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Subscription gauges carry the provider (R5)
func TestLiveAccountStateProviderAttribute(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetAccountStates([]AccountState{
		{Account: "anthropic-account-2", State: "fresh", Provider: "anthropic"},
		{Account: "legacy", State: "fresh"},
		{Account: "bad", State: "fresh", Provider: "Bad Provider"},
	})
	got := liveCollect(t, r)["lotan.subscription.account_state"]
	if len(got) != 2 {
		t.Fatalf("want 2 series, got %v", got)
	}
	for _, s := range got {
		p, has := s.attrs["lotan.usage.provider"]
		switch s.attrs["lotan.usage.account"] {
		case "anthropic-account-2":
			if p != "anthropic" {
				t.Fatalf("provider = %q", p)
			}
		case "legacy":
			if has {
				t.Fatalf("empty provider exported: %v", s.attrs)
			}
		default:
			t.Fatalf("unexpected %v", s.attrs)
		}
	}
}

// The same member ID under two providers is two account-state series; a
// repeated (account, provider) pair keeps its last entry.
func TestLiveAccountStateDeduplicatesByProviderAndAccount(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetAccountStates([]AccountState{
		{Account: "main", State: "stale", Provider: "openai-codex"},
		{Account: "main", State: "fresh", Provider: "anthropic"},
		{Account: "main", State: "absent", Provider: "openai-codex"},
		{Account: "alt", State: "fresh", Provider: "openai-codex"},
	})
	var order []string
	for _, a := range l.accounts {
		order = append(order, a.Account+"/"+a.Provider+"/"+a.State)
	}
	want := []string{"alt/openai-codex/fresh", "main/anthropic/fresh", "main/openai-codex/absent"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("kept = %v, want %v (last wins per pair, sorted by account then provider)", order, want)
	}
	got := liveCollect(t, r)["lotan.subscription.account_state"]
	byPair := map[string]string{}
	for _, s := range got {
		byPair[s.attrs["lotan.usage.account"]+"@"+s.attrs["lotan.usage.provider"]] = s.attrs["lotan.usage.state"]
	}
	wantPairs := map[string]string{"alt@openai-codex": "fresh", "main@anthropic": "fresh", "main@openai-codex": "absent"}
	if !reflect.DeepEqual(byPair, wantPairs) {
		t.Fatalf("exported = %v, want %v", byPair, wantPairs)
	}
}
