package cli

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

const provCodex = "openai-codex"

// providersConfig is an enabled config over auth_keys [anthropic,
// openai-codex] weighted 2:1, discovery on.
func providersConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := wiringConfig(t, 900)
	cfg.Usage.AuthKeys = []string{acctBase, provCodex}
	cfg.Usage.ProviderWeights = map[string]int{acctBase: 2, provCodex: 1}
	cfg.Usage.DiscoverAccounts = true
	return cfg
}

// newProvidersFixture is a readerFixture over providersConfig whose verified
// rotations hold members (rotationsOf).
func newProvidersFixture(t *testing.T, members ...string) *readerFixture {
	t.Helper()
	return newFixtureFor(t, providersConfig(t), unitT0, members...)
}

// provEntry is a fresh state entry at unitT0 with a 5h window at pct.
func provEntry(pct float64) stateEntry {
	return stateEntry{fetchedAt: unitT0, five: win(pct, unitT0.Add(3*time.Hour))}
}

// advance runs the fleet controller once at width 6.
func advance(t *testing.T, f *readerFixture) throttle.Decision {
	t.Helper()
	dec, err := f.w.controller.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if len(dec.Providers) != 2 || dec.Providers[0].Provider != acctBase || dec.Providers[1].Provider != provCodex {
		t.Fatalf("providers = %+v, want [anthropic openai-codex]", dec.Providers)
	}
	return dec
}

// journalEvents is every record in f's usage journal.
func journalEvents(t *testing.T, f *readerFixture) []events.Event {
	t.Helper()
	recs, err := journal.Read(f.cfg.UsageJournalPath())
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestWiringProvidersSplitsWidthByWeight(t *testing.T) {
	f := newProvidersFixture(t, acctBase, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10), provCodex: provEntry(10)})
	f.w.read()
	dec := advance(t, f)
	a, x := dec.Providers[0], dec.Providers[1]
	if !a.Discovered || !x.Discovered || a.Halted || x.Halted || dec.Halted {
		t.Fatalf("decision %+v", dec)
	}
	if a.Share != 4 || a.Cap != 4 || x.Share != 2 || x.Cap != 2 || dec.Cap != 6 {
		t.Fatalf("caps anthropic %d/%d codex %d/%d fleet %d, want 4/4 2/2 6", a.Share, a.Cap, x.Share, x.Cap, dec.Cap)
	}
	if a.Pct != 10 || x.Pct != 10 {
		t.Fatalf("pct anthropic %v codex %v, want 10 each", a.Pct, x.Pct)
	}
}

func TestWiringProvidersHaltedCodexYieldsItsShare(t *testing.T) {
	f := newProvidersFixture(t, acctBase, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10), provCodex: provEntry(96)})
	f.w.read()
	dec := advance(t, f)
	a, x := dec.Providers[0], dec.Providers[1]
	if !x.Halted || x.Cap != 0 || x.Share != 0 {
		t.Fatalf("codex %+v, want halted with no share", x)
	}
	if a.Halted || a.Share != 6 || a.Cap != 6 || dec.Halted {
		t.Fatalf("anthropic %+v fleet halted %v, want share 6 and the fleet running", a, dec.Halted)
	}
}

func TestWiringProvidersBothHaltedHaltsTheFleet(t *testing.T) {
	f := newProvidersFixture(t, acctBase, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(96), provCodex: provEntry(96)})
	f.w.read()
	dec := advance(t, f)
	if !dec.Halted || !dec.Providers[0].Halted || !dec.Providers[1].Halted || dec.Cap != 0 {
		t.Fatalf("decision %+v, want the fleet halted", dec)
	}
}

// A listed key whose verified rotation is empty is undiscovered: it pools no
// member, never holds the fleet, never journals, and the polling notice names
// only pooled members.
func TestWiringProvidersUndiscoveredKeyIsInert(t *testing.T) {
	f := newProvidersFixture(t, acctBase, acct2)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10), acct2: provEntry(20), provCodex: provEntry(99)})
	f.w.read()
	if f.w.discovered(1) {
		t.Fatal("openai-codex discovered with an empty rotation")
	}
	dec := advance(t, f)
	a, x := dec.Providers[0], dec.Providers[1]
	if x.Discovered || x.Halted || x.Share != 0 || dec.Halted || a.Share != 6 || a.Cap != 6 {
		t.Fatalf("decision %+v, want codex undiscovered and anthropic at full width", dec)
	}
	for _, e := range journalEvents(t, f) {
		if e.Data["provider"] == provCodex || e.Data["account"] == provCodex {
			t.Fatalf("journal holds a codex record: %+v", e)
		}
	}
	for _, n := range f.notes.all() {
		if strings.Contains(n, provCodex) {
			t.Fatalf("notice names the undiscovered key: %q", n)
		}
	}
	if f.notes.count("polling 2 subscription account(s): anthropic, anthropic-account-2") != 1 {
		t.Fatalf("notices %q, want one polling notice naming the anthropic accounts", f.notes.all())
	}
}

// Unknown membership keeps a provider's last proven eligibility but pools
// nothing, so it neither discovers a provider nor gives headroom.
func TestWiringProvidersUnknownMembershipKeepsEligibilityOnly(t *testing.T) {
	f := newProvidersFixture(t, acctBase, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10), provCodex: provEntry(10)})
	f.w.read()
	if !f.w.discovered(1) {
		t.Fatal("fixture: codex not discovered")
	}
	f.rot.set(usageclient.Rotations{}, usageclient.ErrRotationUnproven)
	f.w.read()
	if !f.w.discovered(1) {
		t.Fatal("unknown membership lost codex's proven eligibility")
	}
	for i := range 2 {
		if obs := f.w.observeProvider(i); !obs.Known || obs.Detected {
			t.Fatalf("provider %d observation %+v, want known and undetected", i, obs)
		}
	}
	g := newProvidersFixture(t, acctBase)
	g.rot.set(usageclient.Rotations{}, usageclient.ErrRotationUnproven)
	g.w.read()
	if g.w.discovered(1) {
		t.Fatal("unknown membership discovered a provider")
	}
}

// The primary key is always discovered: with no anthropic login its all-absent
// pool keeps today's fail-safe (undetected) while codex runs.
func TestWiringProvidersMissingPrimaryLoginKeepsFailSafe(t *testing.T) {
	f := newProvidersFixture(t, provCodex)
	f.write(t, map[string]stateEntry{provCodex: provEntry(10)})
	f.w.read()
	if obs := f.w.observeProvider(0); !obs.Known || obs.Detected {
		t.Fatalf("primary observation %+v, want known and undetected", obs)
	}
	dec := advance(t, f)
	if !dec.Providers[0].Discovered || dec.Providers[0].Detected {
		t.Fatalf("anthropic %+v, want discovered and undetected", dec.Providers[0])
	}
}

func TestWiringProvidersAccountRemovedKeepsPooling(t *testing.T) {
	f := newProvidersFixture(t, acctBase, acct2, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(40), acct2: provEntry(20), provCodex: provEntry(10)})
	f.w.read()
	if obs := f.w.observeProvider(0); !obs.Fresh || obs.FreshPct != 20 {
		t.Fatalf("anthropic pool %+v, want fresh 20", obs)
	}
	if obs := f.w.observeProvider(1); !obs.Fresh || obs.FreshPct != 10 {
		t.Fatalf("codex pool %+v, want fresh 10 (its own accounts only)", obs)
	}
	advance(t, f)
	f.rot.set(rotationsOf(acctBase, provCodex), nil)
	f.write(t, map[string]stateEntry{acctBase: provEntry(40), provCodex: provEntry(10)})
	f.w.read()
	if obs := f.w.observeProvider(0); !obs.Fresh || obs.FreshPct != 40 {
		t.Fatalf("anthropic pool %+v, want fresh 40 after acct2 left", obs)
	}
	dec := advance(t, f)
	if dec.Halted || dec.Providers[0].Halted || !dec.Providers[0].Detected {
		t.Fatalf("decision %+v, want anthropic pooling", dec)
	}
	for _, n := range f.notes.all() {
		if strings.Contains(n, "cannot") || strings.Contains(n, "unreadable") {
			t.Fatalf("a failure was noticed: %q", n)
		}
	}
	for _, e := range journalEvents(t, f) {
		if e.Event == throttle.EvAccountUnreadable {
			t.Fatalf("an unreadable episode was journalled: %+v", e)
		}
	}
}

// One pass reads the snapshot once, for every provider's members.
func TestWiringProvidersReadTheSnapshotOncePerPass(t *testing.T) {
	f := newProvidersFixture(t, acctBase, acct2, provCodex)
	reads := countReads(f.w)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10)})
	f.w.read()
	f.w.read()
	if n, r := reads.count(), f.rot.calls(); n != 2 || r != 2 {
		t.Fatalf("snapshot reads %d, rotation resolutions %d, want 2 each", n, r)
	}
}

// An absent codex account opens its episode on codex's scoped ledger. Codex
// holds a second, readable member, so it is discovered (a base-only codex
// reading unavailable would be undiscovered and journal nothing).
func TestWiringProvidersEpisodesCarryTheProvider(t *testing.T) {
	const codex2 = provCodex + "-2"
	f := newProvidersFixture(t, acctBase, codex2, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10), codex2: provEntry(10)})
	f.w.read()
	var got []string
	for _, e := range journalEvents(t, f) {
		if e.Event == throttle.EvAccountUnreadable {
			got = append(got, e.Data["account"].(string)+"@"+e.Data["provider"].(string))
		}
	}
	if !reflect.DeepEqual(got, []string{provCodex + "@" + provCodex}) {
		t.Fatalf("unreadable records %v, want only openai-codex@openai-codex", got)
	}
}

// A single-key config journals exactly today's episode record plus provider.
func TestWiringProvidersSingleKeyEpisodeAddsOnlyProvider(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{acctBase: provEntry(10)})
	f.w.read()
	var recs []map[string]any
	for _, e := range journalEvents(t, f) {
		if e.Event == throttle.EvAccountUnreadable {
			recs = append(recs, e.Data)
		}
	}
	want := map[string]any{"account": acct2, "kind": "absent", "since": events.FormatTS(unitT0), "provider": acctBase}
	if len(recs) != 1 || !reflect.DeepEqual(recs[0], want) {
		t.Fatalf("unreadable records %v, want [%v]", recs, want)
	}
}

// provSeries is one exported usage_ratio point.
type provSeries struct {
	provider, account, window, state string
	value                            float64
}

// collectProviderSeries is every usage_ratio point and every account_state
// point's provider (account -> provider).
func collectProviderSeries(t *testing.T, rec *telemetrytest.Recorder) ([]provSeries, map[string]string) {
	t.Helper()
	var ratios []provSeries
	states := map[string]string{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case telemetry.MetricSubscriptionUsageRatio:
				g, ok := m.Data.(metricdata.Gauge[float64])
				if !ok {
					t.Fatalf("usage_ratio data is %T", m.Data)
				}
				for _, p := range g.DataPoints {
					pr, _ := p.Attributes.Value(telemetry.AttrUsageProvider)
					ac, _ := p.Attributes.Value(telemetry.AttrUsageAccount)
					wn, _ := p.Attributes.Value(telemetry.AttrUsageWindow)
					st, _ := p.Attributes.Value(telemetry.AttrUsageState)
					ratios = append(ratios, provSeries{pr.AsString(), ac.AsString(), wn.AsString(), st.AsString(), p.Value})
				}
			case telemetry.MetricSubscriptionAccountState:
				g, ok := m.Data.(metricdata.Gauge[int64])
				if !ok {
					t.Fatalf("account_state data is %T", m.Data)
				}
				for _, p := range g.DataPoints {
					pr, _ := p.Attributes.Value(telemetry.AttrUsageProvider)
					ac, _ := p.Attributes.Value(telemetry.AttrUsageAccount)
					states[ac.AsString()] = pr.AsString()
				}
			}
		}
	}
	return ratios, states
}

// acceptance-pool-series-provider-values: one pool series per provider, each
// carrying its provider's own level-setting reading.
func TestWiringProvidersPoolSeriesValues(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newProvidersFixture(t, acctBase, acct2, provCodex)
	reset := unitT0.Add(48 * time.Hour)
	f.write(t, map[string]stateEntry{
		acctBase:  {fetchedAt: unitT0, seven: win(30, reset)},
		acct2:     {fetchedAt: unitT0, seven: win(50, reset)},
		provCodex: {fetchedAt: unitT0, seven: win(60, reset)},
	})
	f.w.read()
	ratios, states := collectProviderSeries(t, rec)
	var pools []provSeries
	byAccount := map[string]provSeries{}
	for _, s := range ratios {
		if s.account == usageclient.PoolAccount {
			pools = append(pools, s)
			continue
		}
		byAccount[s.account+"/"+s.window] = s
	}
	slices.SortFunc(pools, func(a, b provSeries) int { return strings.Compare(a.provider, b.provider) })
	want := []provSeries{
		{provider: acctBase, account: usageclient.PoolAccount, window: "seven_day", value: 0.30},
		{provider: provCodex, account: usageclient.PoolAccount, window: "seven_day", value: 0.60},
	}
	if !reflect.DeepEqual(pools, want) {
		t.Fatalf("pool series %+v, want %+v", pools, want)
	}
	if s := byAccount[acct2+"/seven_day"]; s.provider != acctBase || s.value != 0.50 {
		t.Fatalf("anthropic-account-2 series %+v, want provider anthropic at 0.50", s)
	}
	if s := byAccount[provCodex+"/seven_day"]; s.provider != provCodex {
		t.Fatalf("codex series %+v, want provider openai-codex", s)
	}
	if states[acct2] != acctBase || states[acctBase] != acctBase || states[provCodex] != provCodex {
		t.Fatalf("account_state providers %v", states)
	}
}

// Equal member labels in Claude and Codex are two members: separate samples,
// account-state points, in-memory episodes and journalled episodes on each
// provider's scoped ledger, including across a restart.
func TestWiringProvidersEqualLabelsStayProviderScoped(t *testing.T) {
	const label = "main"
	rec := telemetrytest.Install(t)
	cfg := providersConfig(t)
	f := newFixtureFor(t, cfg, unitT0)
	rot := usageclient.Rotations{
		{Provider: usageclient.Anthropic, Members: []usageclient.MemberID{{AccountID: label, PiProvider: "anthropic"}}},
		{Provider: usageclient.Codex, Members: []usageclient.MemberID{{AccountID: label, PiProvider: "openai-codex"}}},
	}
	f.rot.set(rot, nil)
	publish := func(at time.Time, claude, codex map[string]stateEntry) {
		t.Helper()
		snap := familySnapshotOf(rot, [2]map[string]stateEntry{claude, codex}, f.w.stale, at)
		if err := usageclient.WriteSnapshot(f.home, snap, at); err != nil {
			t.Fatal(err)
		}
	}
	publish(unitT0, map[string]stateEntry{label: provEntry(30)}, map[string]stateEntry{label: provEntry(70)})
	f.w.read()
	if a, x := f.w.observeProvider(0), f.w.observeProvider(1); a.FreshPct != 30 || x.FreshPct != 70 {
		t.Fatalf("observations anthropic %+v codex %+v, want 30 and 70 from separate rows", a, x)
	}
	pairs := map[string]string{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricSubscriptionAccountState {
				continue
			}
			for _, p := range m.Data.(metricdata.Gauge[int64]).DataPoints {
				ac, _ := p.Attributes.Value(telemetry.AttrUsageAccount)
				pr, _ := p.Attributes.Value(telemetry.AttrUsageProvider)
				st, _ := p.Attributes.Value(telemetry.AttrUsageState)
				pairs[ac.AsString()+"@"+pr.AsString()] = st.AsString()
			}
		}
	}
	if want := map[string]string{label + "@" + acctBase: "fresh", label + "@" + provCodex: "fresh"}; !reflect.DeepEqual(pairs, want) {
		t.Fatalf("account_state points %v, want %v", pairs, want)
	}

	// Both unreadable: two episodes, one per provider.
	publish(unitT0.Add(time.Minute), map[string]stateEntry{}, map[string]stateEntry{})
	f.readAt(unitT0.Add(time.Minute))
	unreadable := func() []string {
		var got []string
		for _, e := range journalEvents(t, f) {
			if e.Event == throttle.EvAccountUnreadable {
				got = append(got, e.Data["account"].(string)+"@"+e.Data["provider"].(string))
			}
		}
		slices.Sort(got)
		return got
	}
	want := []string{label + "@" + acctBase, label + "@" + provCodex}
	if got := unreadable(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unreadable episodes %v, want %v", got, want)
	}
	if n := f.notes.count("unreadable since"); n != 2 {
		t.Fatalf("episode notices = %q, want two", f.notes.all())
	}

	// A restarted loop over the same ledger re-adopts both open episodes, and
	// one provider's recovery closes only its own.
	g := newFixtureFor(t, cfg, unitT0.Add(2*time.Minute))
	g.rot.set(rot, nil)
	if err := usageclient.WriteSnapshot(g.home, familySnapshotOf(rot,
		[2]map[string]stateEntry{{label: {fetchedAt: unitT0.Add(2 * time.Minute), five: win(20, unitT0.Add(3*time.Hour))}}, {}},
		g.w.stale, unitT0.Add(2*time.Minute)), unitT0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	g.w.read()
	if got := unreadable(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after restart: unreadable episodes %v, want the persisted two only", got)
	}
	var readable []string
	for _, e := range journalEvents(t, f) {
		if e.Event == throttle.EvAccountReadable {
			readable = append(readable, e.Data["account"].(string)+"@"+e.Data["provider"].(string))
		}
	}
	if !reflect.DeepEqual(readable, []string{label + "@" + acctBase}) {
		t.Fatalf("readable records %v, want only the anthropic member's", readable)
	}
	g.w.episodeMu.Lock()
	open := maps.Clone(g.w.openEpisodes)
	g.w.episodeMu.Unlock()
	if !reflect.DeepEqual(open, map[memberKey]bool{{provider: provCodex, account: label}: true}) {
		t.Fatalf("open episodes after restart %v, want only codex's", open)
	}
}

// google-ai-ultra is observed from agy's Gemini windows: with polling off
// (nil agy) it is undiscovered and anthropic takes the whole width; once agy
// reads fresh Gemini windows the width splits 1:1.
func TestWiringGoogleAIUltraProviderFollowsAgy(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	reset := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	cli := "#!/bin/sh\nprintf '%s\\n' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"usage\",\"data\":{\"groups\":[{\"buckets\":[" +
		"{\"id\":\"gemini-5h\",\"remaining_fraction\":0.9,\"reset_time\":\"" + reset + "\"}," +
		"{\"id\":\"gemini-weekly\",\"remaining_fraction\":0.9,\"reset_time\":\"" + reset + "\"}]}]}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, config.WorkerHarnessAgy), []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                      string
		polling                   bool
		wantDiscovered            bool
		wantAnthropic, wantGemini int
	}{
		{"agy polling off", false, false, 2, 0},
		{"agy reads gemini", true, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := wiringConfig(t, 900)
			cfg.Usage.AuthKeys = []string{acctBase, events.ProviderGoogleAIUltra}
			cfg.Usage.ProviderWeights = map[string]int{acctBase: 1, events.ProviderGoogleAIUltra: 1}
			home := usageHome(t)
			publishSnapshot(t, home, rotationsOf(acctBase), map[string]stateEntry{
				acctBase: {fetchedAt: time.Now(), five: win(10, time.Now().Add(time.Hour))},
			}, 15*time.Minute, time.Now())
			var agy *conductor.AgyUsage
			if tc.polling {
				agy = conductor.NewAgyUsage(cfg, nil)
				if !agy.Probe(t.Context()) {
					t.Fatal("fake agy probe was not readable")
				}
			}
			w := buildUsageWiring(cfg, agy, nil)
			asFollower(t, w, home, newRotationBox(acctBase))
			w.read()
			dec, err := w.controller.Advance(2)
			if err != nil {
				t.Fatal(err)
			}
			a, g := dec.Providers[0], dec.Providers[1]
			if g.Provider != events.ProviderGoogleAIUltra || g.Discovered != tc.wantDiscovered || dec.Halted {
				t.Fatalf("decision %+v", dec)
			}
			if a.Cap != tc.wantAnthropic || g.Cap != tc.wantGemini {
				t.Fatalf("caps anthropic %d google-ai-ultra %d, want %d/%d", a.Cap, g.Cap, tc.wantAnthropic, tc.wantGemini)
			}
		})
	}
}

// writeAgyUsageCLI installs a fake agy whose usage reports gemini and 3p
// windows at the given used percentages, all resetting at the given instants.
func writeAgyUsageCLI(t *testing.T, geminiUsed, claudeUsed float64, geminiReset, claudeReset time.Time) {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	b := func(id string, used float64, reset time.Time) string {
		return fmt.Sprintf(`{"id":"%s","remaining_fraction":%.2f,"reset_time":"%s"}`, id, 1-used/100, reset.UTC().Format(time.RFC3339))
	}
	cli := "#!/bin/sh\nprintf '%s\\n' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"usage\",\"data\":{\"groups\":[{\"buckets\":[" +
		b("gemini-5h", geminiUsed, geminiReset) + "," + b("gemini-weekly", geminiUsed, geminiReset) + "," +
		b("3p-5h", claudeUsed, claudeReset) + "," + b("3p-weekly", claudeUsed, claudeReset) + "]}]}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, config.WorkerHarnessAgy), []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestWiringAgyFamiliesThrottleIndependently(t *testing.T) {
	gemReset, claudeReset := time.Now().Add(3*time.Hour).Truncate(time.Second), time.Now().Add(time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name                      string
		gemUsed, claudeUsed       float64
		haltedGemini, haltedClde  bool
		wantGemCap, wantClaudeCap int
	}{
		{"3p-5h at 96% halts agy-claude only", 30, 96, false, true, 4, 0},
		{"gemini at 96% halts agy-gemini only", 96, 30, true, false, 0, 4},
		{"both families halted halts the fleet", 96, 96, true, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usageHome(t)
			writeAgyUsageCLI(t, tc.gemUsed, tc.claudeUsed, gemReset, claudeReset)
			cfg := wiringConfig(t, 900)
			cfg.Worker.Harnesses = []string{config.WorkerHarnessAgy}
			cfg.Usage.AuthKeys = []string{events.ProviderAgyGemini, events.ProviderAgyClaude}
			cfg.Usage.ProviderWeights = map[string]int{events.ProviderAgyGemini: 1, events.ProviderAgyClaude: 1}
			agy := conductor.NewAgyUsage(cfg, nil)
			if !agy.Probe(t.Context()) {
				t.Fatal("fake agy probe was not readable")
			}
			dec, err := buildUsageWiring(cfg, agy, nil).controller.Advance(4)
			if err != nil {
				t.Fatal(err)
			}
			g, c := dec.Providers[0], dec.Providers[1]
			if g.Provider != events.ProviderAgyGemini || c.Provider != events.ProviderAgyClaude || !g.Discovered || !c.Discovered {
				t.Fatalf("decision %+v", dec)
			}
			if g.Halted != tc.haltedGemini || c.Halted != tc.haltedClde || dec.Halted != (tc.haltedGemini && tc.haltedClde) {
				t.Fatalf("halted gemini=%t claude=%t fleet=%t, want %t/%t", g.Halted, c.Halted, dec.Halted, tc.haltedGemini, tc.haltedClde)
			}
			if g.Cap != tc.wantGemCap || c.Cap != tc.wantClaudeCap {
				t.Fatalf("caps gemini=%d claude=%d, want %d/%d", g.Cap, c.Cap, tc.wantGemCap, tc.wantClaudeCap)
			}
			// A halted family forces its own panes off (force cap 0) and the
			// other family keeps its own; a halted family resumes at its own reset.
			for _, p := range []throttle.ProviderDecision{g, c} {
				halted := p.Halted
				if halted != (p.ForceCap != nil && *p.ForceCap == 0) {
					t.Fatalf("%s: halted=%t force cap=%v", p.Provider, halted, p.ForceCap)
				}
			}
			if tc.haltedClde && !c.ResetAt.Equal(claudeReset) || tc.haltedGemini && !g.ResetAt.Equal(gemReset) {
				t.Fatalf("resets gemini=%v claude=%v, want %v/%v", g.ResetAt, c.ResetAt, gemReset, claudeReset)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestProbeAgyOnceObservesWhenAgyHarnessListedOrCacheEnabled(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		harnesses []string
		publish   bool
		want      bool
	}{
		{"agy listed", config.UsageModeSubscription, []string{config.WorkerHarnessAgy}, false, true},
		{"agy listed beside pi", config.UsageModeSubscription, []string{config.WorkerHarnessPi, config.WorkerHarnessAgy}, false, true},
		{"mixed cache only", config.UsageModeSubscription, []string{config.WorkerHarnessPi}, true, true},
		{"neither", config.UsageModeSubscription, []string{config.WorkerHarnessPi}, false, false},
		{"api mode", config.UsageModeAPI, []string{config.WorkerHarnessAgy}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usageHome(t)
			soon := time.Now().Add(time.Hour)
			writeAgyUsageCLI(t, 10, 10, soon, soon)
			cfg := config.DefaultConfig(t.TempDir())
			cfg.Usage.Mode = tc.mode
			cfg.Worker.Harness, cfg.Worker.Harnesses = tc.harnesses[0], tc.harnesses
			cfg.Antigravity.PublishMixedCache = tc.publish
			agy := probeAgyOnce(cfg)
			if !tc.want {
				if agy != nil {
					t.Fatal("probeAgyOnce returned agy usage, want nil")
				}
				return
			}
			if agy == nil || !agy.ObservedFamily("gemini") || !agy.ObservedFamily("claude") {
				t.Fatalf("probeAgyOnce = %+v, want agy usage that observed both families", agy)
			}
		})
	}
}
