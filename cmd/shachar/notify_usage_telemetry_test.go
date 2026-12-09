package main

import (
	"bytes"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// usageRatios collects tevel.subscription.usage_ratio keyed by "account/window"; it fails the
// test if any series lacks either label, or repeats a label pair.
func usageRatios(t *testing.T, rec *telemetrytest.Recorder) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	rm := rec.Collect(t)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricSubscriptionUsageRatio {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if !ok {
				t.Fatalf("usage_ratio data is %T", m.Data)
			}
			for _, p := range g.DataPoints {
				acct, hasAcct := p.Attributes.Value(telemetry.AttrUsageAccount)
				w, hasWin := p.Attributes.Value(telemetry.AttrUsageWindow)
				if !hasAcct || !hasWin {
					t.Fatalf("usage_ratio lacks the account or window label: %v", p.Attributes)
				}
				k := acct.AsString() + "/" + w.AsString()
				if _, dup := out[k]; dup {
					t.Fatalf("duplicate usage_ratio series %s", k)
				}
				out[k] = p.Value
			}
		}
	}
	return out
}

// usageRatioStates collects the tevel.usage.state attribute of every usage_ratio series, keyed by
// "account/window"; "" when the series has no state attribute (the pool's).
func usageRatioStates(t *testing.T, rec *telemetrytest.Recorder) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricSubscriptionUsageRatio {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if !ok {
				t.Fatalf("usage_ratio data is %T", m.Data)
			}
			for _, p := range g.DataPoints {
				acct, _ := p.Attributes.Value(telemetry.AttrUsageAccount)
				w, _ := p.Attributes.Value(telemetry.AttrUsageWindow)
				st, _ := p.Attributes.Value(telemetry.AttrUsageState)
				out[acct.AsString()+"/"+w.AsString()] = st.AsString()
			}
		}
	}
	return out
}

// accountStateSeries collects tevel.subscription.account_state: account -> tevel.usage.state. It
// fails the test on a repeated account.
func accountStateSeries(t *testing.T, rec *telemetrytest.Recorder) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricSubscriptionAccountState {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("account_state data is %T", m.Data)
			}
			for _, p := range g.DataPoints {
				acct, _ := p.Attributes.Value(telemetry.AttrUsageAccount)
				st, _ := p.Attributes.Value(telemetry.AttrUsageState)
				if _, dup := out[acct.AsString()]; dup {
					t.Fatalf("duplicate account_state series for %s", acct.AsString())
				}
				out[acct.AsString()] = st.AsString()
			}
		}
	}
	return out
}

// AT5: account_state carries only fresh|stale|absent, one per discovered key;
// usage_ratio has one series per present window of each fresh or stale
// account (a stale window whose reset passed reads 0) and none for an absent
// one; the pool series is stateless.
func TestWiringPublishesAccountStates(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2, acct3)
	old := unitT0.Add(-time.Hour)
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: unitT0, five: win(50, unitT0.Add(time.Hour))},
		acct2:    {fetchedAt: old, five: win(20, unitT0.Add(-time.Minute)), seven: win(30, unitT0.Add(48*time.Hour))},
	})
	f.w.read()
	want := map[string]string{acctBase: "fresh", acct2: "stale", acct3: "absent"}
	if got := accountStateSeries(t, rec); !reflect.DeepEqual(got, want) {
		t.Fatalf("account_state = %v, want %v", got, want)
	}
	states := usageRatioStates(t, rec)
	wantStates := map[string]string{
		acctBase + "/five_hour": "fresh",
		acct2 + "/five_hour":    "stale", acct2 + "/seven_day": "stale",
		"pool/five_hour": "",
	}
	if !reflect.DeepEqual(states, wantStates) {
		t.Fatalf("usage_ratio states = %v, want %v", states, wantStates)
	}
	// Account 2 is stale (its passed 5h window reads 0); the fresh base's 50%
	// is at or below the current level (none), so it sets the level and the
	// pool carries its windows.
	wantRatios(t, rec, map[string]float64{
		acctBase + "/five_hour": 0.50,
		acct2 + "/five_hour":    0, acct2 + "/seven_day": 0.30,
		"pool/five_hour": 0.50,
	})
	// Every state value stays within the contract across reads.
	f.write(t, map[string]stateEntry{acct3: {fetchedAt: unitT0, seven: win(10, unitT0.Add(time.Hour))}})
	f.readAt(unitT0.Add(time.Minute))
	for acct, st := range accountStateSeries(t, rec) {
		if st != "fresh" && st != "stale" && st != "absent" {
			t.Fatalf("account_state %s = %q, outside fresh|stale|absent", acct, st)
		}
	}
}

func wantRatios(t *testing.T, rec *telemetrytest.Recorder, want map[string]float64) {
	t.Helper()
	got := usageRatios(t, rec)
	if len(got) != len(want) {
		t.Fatalf("ratios = %v, want %v", got, want)
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || math.Abs(g-v) > 1e-9 {
			t.Fatalf("ratios = %v, want %v", got, want)
		}
	}
}

// The pool series carries the windows of the account whose reading sets the
// level: the stale lower bound when no fresh reading is at or below the
// current level, the fresh minimum when one is.
func TestPoolSeriesFollowsTheLevelSettingAccount(t *testing.T) {
	t.Run("base fresh 100%, account-2 stale 35%: pool is account-2", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		f.write(t, map[string]stateEntry{
			acctBase: {fetchedAt: unitT0, five: win(100, unitT0.Add(time.Hour))},
			acct2:    {fetchedAt: unitT0.Add(-time.Hour), five: win(35, unitT0.Add(time.Hour))},
		})
		f.w.read()
		if got := usageRatios(t, rec)["pool/five_hour"]; math.Abs(got-0.35) > 1e-9 {
			t.Fatalf("pool/five_hour = %v, want account 2's 0.35", got)
		}
	})
	t.Run("80% level, base fresh 78%, account-2 stale 10%: pool is the base", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		seedLevel(t, f.cfg.UsageJournalPath(), 85, unitT0.Add(3*time.Hour), unitT0)
		f.write(t, map[string]stateEntry{
			acctBase: {fetchedAt: unitT0, five: win(78, unitT0.Add(time.Hour))},
			acct2:    {fetchedAt: unitT0.Add(-time.Hour), five: win(10, unitT0.Add(time.Hour))},
		})
		f.w.read()
		if got := usageRatios(t, rec)["pool/five_hour"]; math.Abs(got-0.78) > 1e-9 {
			t.Fatalf("pool/five_hour = %v, want the fresh base's 0.78 (it sets the level)", got)
		}
	})
}

// The pool series ends only while no account has a reading.
func TestPoolSeriesEndsOnlyWhileNoAccountHasAReading(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{acct2: {fetchedAt: unitT0.Add(-time.Hour), five: win(40, unitT0.Add(time.Hour))}})
	f.w.read()
	wantRatios(t, rec, map[string]float64{acct2 + "/five_hour": 0.40, "pool/five_hour": 0.40})
	f.write(t, map[string]stateEntry{})
	f.readAt(unitT0.Add(time.Minute))
	wantRatios(t, rec, map[string]float64{})
	if got := accountStateSeries(t, rec); !reflect.DeepEqual(got, map[string]string{acctBase: "absent", acct2: "absent"}) {
		t.Fatalf("account_state = %v, want both absent", got)
	}
}

// The gauge follows each read: each account's present windows plus the
// pool's, replaced as a whole on every read.
func TestSubscriptionUsageRatioGaugeFollowsTheRead(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(42, unitT0.Add(time.Hour)), seven: win(10, unitT0.Add(48*time.Hour))}})
	f.w.read()
	wantRatios(t, rec, map[string]float64{
		"anthropic/five_hour": 0.42, "anthropic/seven_day": 0.10, "pool/five_hour": 0.42, "pool/seven_day": 0.10,
	})
	at := unitT0.Add(time.Minute)
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: at, five: win(80, unitT0.Add(time.Hour)), seven: win(10, unitT0.Add(48*time.Hour))},
		acct2:    {fetchedAt: at, five: win(30, unitT0.Add(time.Hour)), seven: win(20, unitT0.Add(48*time.Hour))},
	})
	f.readAt(at)
	wantRatios(t, rec, map[string]float64{
		"anthropic/five_hour": 0.80, "anthropic/seven_day": 0.10,
		"anthropic-account-2/five_hour": 0.30, "anthropic-account-2/seven_day": 0.20,
		"pool/five_hour": 0.30, "pool/seven_day": 0.20,
	})
	// An absent window ends its series; an account without an entry ends all of its series.
	at = unitT0.Add(2 * time.Minute)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: at, five: win(80, unitT0.Add(time.Hour))}})
	f.readAt(at)
	wantRatios(t, rec, map[string]float64{"anthropic/five_hour": 0.80, "pool/five_hour": 0.80})
}

func TestNotifyMessagesBecomeWarnLogs(t *testing.T) {
	rec := telemetrytest.Install(t)
	cfg := config.DefaultConfig(t.TempDir())
	seams := buildSeams(cfg, store.New(cfg, nil), options{}, "", true, nil)

	oldErr := emitErr
	t.Cleanup(func() { emitErr = oldErr })
	var stderr bytes.Buffer
	emitErr = &stderr
	msg := "registry anomaly https://u:p@h.invalid/"
	seams.Notify(msg)

	if stderr.String() != msg+"\n" {
		t.Fatalf("stderr = %q, want the message unchanged", stderr.String())
	}
	recs := rec.Logs.Records()
	if len(recs) != 1 {
		t.Fatalf("log records = %d, want 1", len(recs))
	}
	body := recs[0].Body().AsString()
	if recs[0].Severity() != log.SeverityWarn || strings.Contains(body, "u:p") || !strings.Contains(body, "https://[REDACTED]@h.invalid/") {
		t.Fatalf("severity/body = %v %q", recs[0].Severity(), body)
	}
}
