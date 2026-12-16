// Package budget is the active API spend guardrail: in usage.mode = "api" it
// prices the tokens a fleet has spent, per run and per UTC day, from the
// worker.usage events the journals hold plus a live worker-usage.json that has
// not yet been folded, and judges that spend against the local-only
// [usage.api_budget] caps. It also keeps the per-provider HTTP 429 backoff
// (backoff.go), and reads a frozen worker pane's screen for the HTTP 429 that
// holds its provider in every billing mode (screen.go).
//
// The package decides and never acts: the scheduler (budgetphase.go) holds
// spawns, journals budget.warn / budget.exceeded and parks runs on its
// verdicts. Everything is derived from journals on every call, in the
// scheduler's usual no-cache style.
package budget

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/pricing"
)

// Cap names, as they spell in [usage.api_budget] and on budget events.
const (
	CapUSDPerRun    = "max_usd_per_run"
	CapUSDPerDay    = "max_usd_per_day"
	CapTokensPerRun = "max_tokens_per_run"
	CapTokensPerDay = "max_tokens_per_day"
)

// Scopes and units of a cap.
const (
	ScopeRun  = "run"
	ScopeDay  = "day"
	UnitUSD   = "usd"
	UnitToken = "tokens"
)

const (
	workerUsageEvent = "worker.usage"
	usageFileName    = "worker-usage.json"
	journalFileName  = "journal.jsonl"
	// usageFileMaxSize bounds the live usage file read, like the worker's own.
	usageFileMaxSize = 64 * 1024
)

// Spend is what a run or a UTC day has cost. USD sums the usage that could be
// priced; USDKnown is false when any usage could not (an unpriced model or
// missing token counts), in which case USD is a lower bound and only the token
// caps are a hard ceiling. Tokens counts every reported token field.
type Spend struct {
	USD      float64
	USDKnown bool
	Tokens   int64
}

// RunSpend and DailySpend name the two scopes of Spend.
type (
	RunSpend   = Spend
	DailySpend = Spend
)

func (s *Spend) add(o Spend) {
	s.USD += o.USD
	s.USDKnown = s.USDKnown && o.USDKnown
	s.Tokens += o.Tokens
}

// Tracker prices and judges API spend. The zero value is inactive.
type Tracker struct {
	Caps   config.APIBudget
	Prices pricing.PriceTable
}

// Enabled reports whether the guardrail applies: API billing mode with at
// least one cap above zero.
func Enabled(usage config.Usage) bool {
	c := usage.APIBudget
	return usage.APIMode() && (c.MaxUSDPerRun > 0 || c.MaxUSDPerDay > 0 || c.MaxTokensPerRun > 0 || c.MaxTokensPerDay > 0)
}

// Run is the spend of one run: every worker.usage in records plus live, the
// run's not-yet-folded worker-usage.json object (nil for none).
func (t Tracker) Run(records []events.Event, live map[string]any) RunSpend {
	return t.fold(records, live, nil)
}

// Daily is the spend of the UTC day containing now: the worker.usage events
// stamped that day in every run journal under runsDir and archiveDir, plus the
// live usage file of every run directory. An archive made before that day
// cannot hold usage from it and is not opened. Unreadable journals count as
// no usage; a guardrail must not become an outage.
func (t Tracker) Daily(runsDir, archiveDir string, now time.Time) DailySpend {
	day := now.UTC().Truncate(24 * time.Hour)
	total := Spend{USDKnown: true}
	for _, dir := range childDirs(runsDir) {
		records, _ := journal.Read(filepath.Join(dir, journalFileName))
		total.add(t.fold(records, ReadLiveUsage(dir), &day))
	}
	for _, dir := range childDirs(archiveDir) {
		if archivedBefore(filepath.Base(dir), day) {
			continue
		}
		records, _ := journal.Read(filepath.Join(dir, journalFileName))
		total.add(t.fold(records, nil, &day))
	}
	return total
}

// childDirs lists the directories directly inside dir, sorted.
func childDirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

// archivedBefore reports whether an archive directory name (<run>-<stamp>
// with an optional -<n> suffix) was made before day. A name it cannot read is
// opened, never skipped.
func archivedBefore(name string, day time.Time) bool {
	const stampLen = len("20060102T150405Z")
	for i := len(name) - stampLen; i > 0; i-- {
		if name[i-1] != '-' {
			continue
		}
		if at, err := time.Parse("20060102T150405Z", name[i:i+stampLen]); err == nil {
			return at.Before(day)
		}
	}
	return false
}

// fold prices every worker.usage in records, restricted to events stamped in
// the UTC day starting at only (nil: all of them), plus live (always today's).
func (t Tracker) fold(records []events.Event, live map[string]any, only *time.Time) Spend {
	total := Spend{USDKnown: true}
	identity := map[string][2]string{} // spawn token -> provider, model
	for _, r := range records {
		switch r.Event {
		case events.RunSpawned, events.RunRevived:
			spawn, _ := r.Data["spawn"].(string)
			provider, _ := r.Data[events.RunSpawnedProviderKey].(string)
			model, _ := r.Data["model"].(string)
			if spawn != "" {
				identity[spawn] = [2]string{provider, model}
			}
		case workerUsageEvent:
			if only != nil && !sameUTCDay(r.TS, *only) {
				continue
			}
			spawn, _ := r.Data["spawn"].(string)
			total.add(t.price(r.Data, identity[spawn]))
		}
	}
	if live != nil {
		spawn, _ := live["spawn"].(string)
		total.add(t.price(live, identity[spawn]))
	}
	return total
}

func sameUTCDay(ts string, day time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return false
	}
	return at.UTC().Truncate(24 * time.Hour).Equal(day)
}

// tokenKeys are the five token fields of a usage object, in
// pricing.TokenCounts order.
var tokenKeys = [5]string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "reasoning_tokens"}

// price is the spend of one usage object and its subagents. Provider and model
// come from the object itself, else from the spawn that ran it (fallback).
func (t Tracker) price(data map[string]any, fallback [2]string) Spend {
	provider := firstString(data["provider"], fallback[0], events.ProviderAnthropic)
	model := firstString(data["request_model"], data["response_model"], data["model"], fallback[1])
	out := t.priceOne(data, provider, model)
	if subs, ok := data["subagents"].([]any); ok {
		for _, raw := range subs {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			sp := firstString(entry["provider"], provider)
			sm := firstString(entry["model"], model)
			out.add(t.priceOne(entry, sp, sm))
		}
	}
	return out
}

func firstString(values ...any) string {
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// priceOne prices the five token fields of one object. An object reporting
// neither input nor output tokens carries no usage. A field that is absent
// counts as zero tokens; the dollars are known only when the model is priced.
func (t Tracker) priceOne(data map[string]any, provider, model string) Spend {
	var counts [5]int64
	reported := false
	for i, key := range tokenKeys {
		if n, ok := events.IntValue(data[key]); ok && n >= 0 {
			counts[i] = n
			reported = reported || i < 2
		}
	}
	if !reported {
		return Spend{USDKnown: true}
	}
	var tokens int64
	for _, n := range counts {
		tokens += n
	}
	tc := pricing.TokenCounts{Input: &counts[0], Output: &counts[1], CacheRead: &counts[2], CacheWrite: &counts[3], Reasoning: &counts[4]}
	usd, ok := t.Prices.Cost(provider, model, tc)
	return Spend{USD: usd, USDKnown: ok, Tokens: tokens}
}

// ReadLiveUsage reads runDir's worker-usage.json without claiming it. nil when
// it is absent, oversized or not a JSON object.
func ReadLiveUsage(runDir string) map[string]any {
	f, err := os.Open(filepath.Join(runDir, usageFileName))
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	body, err := io.ReadAll(io.LimitReader(f, usageFileMaxSize+1))
	if err != nil || len(body) > usageFileMaxSize {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.UseNumber()
	var out map[string]any
	if decoder.Decode(&out) != nil {
		return nil
	}
	return out
}

// Level is how a Verdict stands against the caps.
type Level int

// The levels, ascending.
const (
	LevelOK Level = iota
	LevelWarn
	LevelExceeded
)

// Verdict is the strongest standing across the caps: the cap that reached it,
// its scope and unit, what was used and the limit.
type Verdict struct {
	Level Level
	Cap   string
	Scope string
	Unit  string
	Used  float64
	Limit float64
	// UnpricedUSD is true when a USD cap is set but the spend has unpriced
	// usage, so the dollars are a lower bound.
	UnpricedUSD bool
}

type capCheck struct {
	name, scope, unit string
	limit, used       float64
}

// Judge compares a run's and the day's spend with every cap. An exceeded cap
// (spend above it) wins over a warning (spend at warn_ratio of it).
func (t Tracker) Judge(run RunSpend, day DailySpend) Verdict {
	c := t.Caps
	checks := []capCheck{
		{CapUSDPerRun, ScopeRun, UnitUSD, c.MaxUSDPerRun, run.USD},
		{CapTokensPerRun, ScopeRun, UnitToken, float64(c.MaxTokensPerRun), float64(run.Tokens)},
		{CapUSDPerDay, ScopeDay, UnitUSD, c.MaxUSDPerDay, day.USD},
		{CapTokensPerDay, ScopeDay, UnitToken, float64(c.MaxTokensPerDay), float64(day.Tokens)},
	}
	verdict := Verdict{}
	for _, k := range checks {
		if k.limit <= 0 {
			continue
		}
		if k.unit == UnitUSD && (!run.USDKnown || !day.USDKnown) {
			verdict.UnpricedUSD = true
		}
		level := LevelOK
		switch {
		case k.used > k.limit:
			level = LevelExceeded
		case k.used >= k.limit*c.WarnRatio:
			level = LevelWarn
		}
		if level > verdict.Level {
			v := Verdict{Level: level, Cap: k.name, Scope: k.scope, Unit: k.unit, Used: k.used, Limit: k.limit, UnpricedUSD: verdict.UnpricedUSD}
			verdict = v
		}
	}
	return verdict
}

// Admission reports whether the day's spend has met a daily cap, so no new
// run may start. The cap, used and limit are in the Verdict.
func (t Tracker) Admission(day DailySpend) (Verdict, bool) {
	c := t.Caps
	if c.MaxUSDPerDay > 0 && day.USD >= c.MaxUSDPerDay {
		return Verdict{Level: LevelExceeded, Cap: CapUSDPerDay, Scope: ScopeDay, Unit: UnitUSD, Used: day.USD, Limit: c.MaxUSDPerDay}, true
	}
	if c.MaxTokensPerDay > 0 && day.Tokens >= c.MaxTokensPerDay {
		return Verdict{Level: LevelExceeded, Cap: CapTokensPerDay, Scope: ScopeDay, Unit: UnitToken, Used: float64(day.Tokens), Limit: float64(c.MaxTokensPerDay)}, true
	}
	return Verdict{}, false
}
