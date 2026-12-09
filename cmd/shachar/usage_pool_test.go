package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
)

const (
	poolStale = 900 * time.Second
	poolMax   = 4
)

var poolT0 = time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)

func poolWin(util float64, reset time.Time) usageclient.Window {
	return usageclient.Window{Utilization: util, ResetsAt: reset, Present: true}
}

func poolNominal(util float64, reset time.Time) usageclient.Window {
	w := poolWin(util, reset)
	w.NominalReset = true
	return w
}

func poolSample(five, seven usageclient.Window, at time.Time) usageclient.Sample {
	return usageclient.Sample{FiveHour: five, SevenDay: seven, ObservedAt: at}
}

// poolRead is one member's accepted fresh row, sampled at fetched.
type poolRead struct {
	key    string
	sample usageclient.Sample
}

// poolReading is one account's accepted reading, sampled at fetched.
func poolReading(key string, fetched time.Time, five, seven usageclient.Window) poolRead {
	return poolRead{key: key, sample: poolSample(five, seven, fetched)}
}

// poolWiring is a wiring holding just what accountViews reads: one provider
// pool (keyed by keys[0]) over keys, and an accepted generation of fresh rows
// with the fresh bound stale.
func poolWiring(stale time.Duration, keys []string, rs ...poolRead) *usageWiring {
	readings := make(map[memberKey]usageclient.Observation, len(rs))
	for _, r := range rs {
		sample := r.sample
		readings[memberKey{provider: keys[0], account: r.key}] = usageclient.Observation{
			Member: usageclient.MemberID{AccountID: r.key, PiProvider: r.key}, Status: usageclient.StatusFresh, Sample: &sample,
		}
	}
	return &usageWiring{stale: stale, freshFor: stale, pools: []providerPool{{key: keys[0], accounts: keys, present: true}}, readings: readings}
}

// poolFresh is one fresh view per sample, keyed account-a, account-b, ...
func poolFresh(samples ...usageclient.Sample) []accountView {
	out := make([]accountView, len(samples))
	for i, s := range samples {
		out[i] = accountView{key: "account-" + string(rune('a'+i)), state: stateFresh, sample: s}
	}
	return out
}

// poolFive is a sample with only a 5h window.
func poolFive(util float64, reset time.Time) usageclient.Sample {
	return poolSample(poolWin(util, reset), usageclient.Window{}, poolT0)
}

func TestClassifyAccountFreshStaleAbsent(t *testing.T) {
	now := poolT0
	keys := []string{acctBase, acct2, acct3}
	live := poolWin(50, now.Add(time.Hour))
	past := poolWin(70, now.Add(-time.Minute))
	rows := []struct {
		name  string
		age   time.Duration
		five  usageclient.Window
		state accountState
	}{
		{"age zero is fresh", 0, live, stateFresh},
		{"exactly stale_after is fresh", poolStale, live, stateFresh},
		{"one ns past stale_after is stale", poolStale + time.Nanosecond, live, stateStale},
		{"1000h is still stale", 1000 * time.Hour, live, stateStale},
		{"stale with a passed reset", time.Hour, past, stateStale},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			rd := poolReading(acctBase, now.Add(-r.age), r.five, usageclient.Window{})
			w := poolWiring(poolStale, []string{acctBase}, rd)
			views := w.accountViews(now)
			if len(views) != 1 || views[0].key != acctBase || views[0].state != r.state {
				t.Fatalf("views = %+v, want one %s view", views, r.state)
			}
			want := rd.sample
			if r.state == stateStale {
				want = rd.sample.CarriedAt(now)
			}
			if !reflect.DeepEqual(views[0].sample, want) {
				t.Fatalf("sample = %+v, want %+v", views[0].sample, want)
			}
		})
	}
	t.Run("stale window past its reset reads 0", func(t *testing.T) {
		rd := poolReading(acctBase, now.Add(-time.Hour), past, live)
		v := poolWiring(poolStale, []string{acctBase}, rd).accountViews(now)[0]
		if v.sample.FiveHour.Utilization != 0 || v.sample.SevenDay.Utilization != 50 {
			t.Fatalf("stale sample = %+v, want 5h 0 and 7d 50", v.sample)
		}
	})
	t.Run("absent and unlisted", func(t *testing.T) {
		stray := poolReading("stray", now, live, usageclient.Window{})
		fresh := poolReading(acct2, now, live, usageclient.Window{})
		w := poolWiring(poolStale, keys, fresh, stray)
		views := w.accountViews(now)
		if len(views) != 3 {
			t.Fatalf("len(views) = %d, want 3", len(views))
		}
		wantStates := []accountState{stateAbsent, stateFresh, stateAbsent}
		for i, v := range views {
			if v.key != keys[i] || v.state != wantStates[i] {
				t.Fatalf("views[%d] = %s/%s, want %s/%s", i, v.key, v.state, keys[i], wantStates[i])
			}
		}
		if !reflect.DeepEqual(views[0].sample, usageclient.Sample{}) {
			t.Fatalf("absent sample = %+v, want zero", views[0].sample)
		}
	})
}

func TestPooledObservationFreshSetsLevel(t *testing.T) {
	now := poolT0
	reset := now.Add(time.Hour)
	t.Run("minimum effective usage wins", func(t *testing.T) {
		views := poolFresh(
			poolSample(poolWin(90, reset), poolWin(10, reset), now),
			poolSample(poolWin(40, reset), poolWin(30, reset), now),
			poolSample(poolWin(55, reset), usageclient.Window{}, now),
			poolSample(poolWin(20, reset), poolWin(40, reset), now),
		)
		obs, freshKey, anyKey, ok := pooledFA(views, now, true)
		if !obs.Known || !obs.Detected || !obs.Fresh || !ok || !obs.At.Equal(now) {
			t.Fatalf("obs = %+v ok=%v", obs, ok)
		}
		if obs.FreshPct != 40 || obs.AnyPct != 40 || freshKey != "account-b" || anyKey != "account-b" {
			t.Fatalf("F=%v A=%v keys %q %q, want 40/40 account-b", obs.FreshPct, obs.AnyPct, freshKey, anyKey)
		}
	})
	levels := []struct {
		pct    float64
		level  throttle.Level
		halted bool
	}{
		{74.9, throttle.LevelFull, false},
		{75, throttle.Level75, false},
		{80, throttle.Level80, false},
		{90, throttle.Level90, false},
		{95, throttle.LevelHalted, true},
	}
	for _, r := range levels {
		t.Run("threshold", func(t *testing.T) {
			obs, _, _, _ := pooledFA(poolFresh(poolFive(r.pct, reset)), now, true)
			if obs.FreshPct != r.pct {
				t.Fatalf("FreshPct = %v, want %v", obs.FreshPct, r.pct)
			}
			_, dec, _ := throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
			if dec.Level != r.level || dec.Halted != r.halted {
				t.Fatalf("%v%%: level %v halted %v, want %v %v", r.pct, dec.Level, dec.Halted, r.level, r.halted)
			}
		})
	}
	t.Run("halt only when every fresh account is at the halt", func(t *testing.T) {
		obs, _, _, _ := pooledFA(poolFresh(poolFive(99, reset), poolFive(94, reset)), now, true)
		_, dec, _ := throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
		if dec.Halted {
			t.Fatalf("{99,94} halted; F = %v", obs.FreshPct)
		}
		obs, freshKey, _, _ := pooledFA(poolFresh(poolFive(99, reset), poolFive(95, reset)), now, true)
		_, dec, _ = throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
		if obs.FreshPct != 95 || dec.Level != throttle.LevelHalted || freshKey != "account-b" {
			t.Fatalf("{99,95}: F %v level %v key %q", obs.FreshPct, dec.Level, freshKey)
		}
	})
}

func TestPooledObservationStaleIsLowerBound(t *testing.T) {
	now := poolT0
	past := now.Add(-time.Hour)
	keys := []string{acctBase, acct2}
	t.Run("only stale accounts", func(t *testing.T) {
		w := poolWiring(poolStale, keys,
			poolReading(acctBase, past, poolWin(60, now.Add(time.Hour)), usageclient.Window{}),
			poolReading(acct2, past, poolWin(30, now.Add(time.Hour)), usageclient.Window{}))
		obs, freshKey, anyKey, ok := pooledFA(w.accountViews(now), now, true)
		if obs.Fresh || !obs.Detected || !ok || obs.AnyPct != 30 || anyKey != acct2 || freshKey != "" {
			t.Fatalf("obs = %+v keys %q %q ok=%v", obs, freshKey, anyKey, ok)
		}
	})
	t.Run("a stale window past its reset contributes 0", func(t *testing.T) {
		w := poolWiring(poolStale, keys[:1],
			poolReading(acctBase, past, poolWin(80, now.Add(-time.Minute)), usageclient.Window{}))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if obs.Fresh || !obs.Detected || obs.AnyPct != 0 {
			t.Fatalf("obs = %+v, want stale AnyPct 0", obs)
		}
	})
	t.Run("stale lowers A but never F", func(t *testing.T) {
		w := poolWiring(poolStale, keys,
			poolReading(acctBase, now, poolWin(60, now.Add(time.Hour)), usageclient.Window{}),
			poolReading(acct2, past, poolWin(30, now.Add(time.Hour)), usageclient.Window{}))
		obs, freshKey, anyKey, _ := pooledFA(w.accountViews(now), now, true)
		if !obs.Fresh || obs.FreshPct != 60 || obs.AnyPct != 30 || freshKey != acctBase || anyKey != acct2 {
			t.Fatalf("obs = %+v keys %q %q", obs, freshKey, anyKey)
		}
	})
	t.Run("a stale minimum never lowers the level", func(t *testing.T) {
		w := poolWiring(poolStale, keys[:1],
			poolReading(acctBase, past, poolWin(35, now.Add(3*time.Hour)), usageclient.Window{}))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		prev := throttle.State{Detected: true, Level: throttle.Level80, Pct: 84, ResetAt: now.Add(2 * time.Hour)}
		next, dec, _ := throttle.AdvancePooled(prev, obs, poolMax, now)
		if next.Level != throttle.Level80 || dec.Level != throttle.Level80 {
			t.Fatalf("level = %v/%v, want 80%%", next.Level, dec.Level)
		}
	})
}

func TestPooledObservationUndetectedOnlyWithNoReading(t *testing.T) {
	now := poolT0
	keys := []string{acctBase, acct2}
	five := poolWin(50, now.Add(time.Hour))
	fresh := poolReading(acctBase, now, five, usageclient.Window{})
	stale := poolReading(acctBase, now.Add(-time.Hour), five, usageclient.Window{})
	rows := []struct {
		name         string
		views        []accountView
		known        bool
		want         throttle.PooledObservation
		wantOK       bool
		wantFreshSet bool
	}{
		{"not known", poolWiring(poolStale, keys, fresh).accountViews(now), false, throttle.PooledObservation{Known: false}, false, false},
		{"every view absent", poolWiring(poolStale, keys).accountViews(now), true, throttle.PooledObservation{Known: true, At: now}, false, false},
		{"nil views", nil, true, throttle.PooledObservation{Known: true, At: now}, false, false},
		{"one stale, rest absent", poolWiring(poolStale, keys, stale).accountViews(now), true, throttle.PooledObservation{Known: true, Detected: true}, true, false},
		{"one fresh, rest absent", poolWiring(poolStale, keys, fresh).accountViews(now), true, throttle.PooledObservation{Known: true, Detected: true, Fresh: true}, true, true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			obs, freshKey, anyKey, ok := pooledFA(r.views, now, r.known)
			if ok != r.wantOK || obs.Known != r.want.Known || obs.Detected != r.want.Detected || obs.Fresh != r.want.Fresh {
				t.Fatalf("obs = %+v ok=%v, want %+v ok=%v", obs, ok, r.want, r.wantOK)
			}
			if !r.known {
				if !reflect.DeepEqual(obs, throttle.PooledObservation{Known: false}) || freshKey != "" || anyKey != "" {
					t.Fatalf("unknown obs = %+v keys %q %q", obs, freshKey, anyKey)
				}
				return
			}
			if !obs.At.Equal(now) {
				t.Fatalf("At = %v, want %v", obs.At, now)
			}
			if (freshKey != "") != r.wantFreshSet || (anyKey != "") != r.wantOK {
				t.Fatalf("keys %q %q", freshKey, anyKey)
			}
		})
	}
}

func TestPooledObservationWorkedChecks(t *testing.T) {
	now := poolT0
	past := now.Add(-time.Hour)
	keys := []string{acctBase, acct2}
	none := usageclient.Window{}
	t.Run("a: fresh 100 beside stale 35", func(t *testing.T) {
		w := poolWiring(poolStale, keys,
			poolReading(acctBase, now, poolWin(100, now.Add(time.Hour)), none),
			poolReading(acct2, past, poolWin(35, now.Add(3*time.Hour)), none))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if !obs.Fresh || obs.FreshPct != 100 || obs.AnyPct != 35 {
			t.Fatalf("obs = %+v", obs)
		}
		_, dec, _ := throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
		if dec.Level != throttle.LevelFull || dec.Halted || dec.Cap != poolMax {
			t.Fatalf("decision = %+v, want full width", dec)
		}
	})
	t.Run("b: fresh 84 beside stale 100 seven-day", func(t *testing.T) {
		reset := now.Add(2 * time.Hour)
		w := poolWiring(poolStale, keys,
			poolReading(acct2, now, poolWin(84, reset), none),
			poolReading(acctBase, past, none, poolWin(100, now.Add(96*time.Hour))))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if !obs.Fresh || obs.FreshPct != 84 || obs.AnyPct != 84 || !obs.AnyReset.Equal(reset) {
			t.Fatalf("obs = %+v", obs)
		}
		next, dec, _ := throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
		if dec.Level != throttle.Level80 || !next.ResetAt.Equal(obs.AnyReset) {
			t.Fatalf("level %v resetAt %v", dec.Level, next.ResetAt)
		}
	})
	t.Run("c: both stale holds until the reset", func(t *testing.T) {
		reset := now.Add(2 * time.Hour)
		w := poolWiring(poolStale, keys,
			poolReading(acct2, past, poolWin(84, reset), none),
			poolReading(acctBase, past, none, poolWin(100, now.Add(96*time.Hour))))
		prev := throttle.State{Detected: true, Level: throttle.Level80, Pct: 84, ResetAt: reset}
		for _, at := range []time.Time{now, now.Add(time.Hour)} {
			obs, _, _, _ := pooledFA(w.accountViews(at), at, true)
			if obs.Fresh || obs.AnyPct != 84 {
				t.Fatalf("at %v obs = %+v", at, obs)
			}
			next, dec, _ := throttle.AdvancePooled(prev, obs, poolMax, at)
			if next.Level != throttle.Level80 || dec.Level != throttle.Level80 {
				t.Fatalf("at %v level = %v, want 80%% held", at, dec.Level)
			}
		}
		at := reset.Add(time.Minute)
		obs, _, _, _ := pooledFA(w.accountViews(at), at, true)
		if obs.AnyPct != 0 {
			t.Fatalf("after reset AnyPct = %v, want 0", obs.AnyPct)
		}
		_, dec, _ := throttle.AdvancePooled(prev, obs, poolMax, at)
		if dec.Level != throttle.LevelFull || dec.Cap != poolMax {
			t.Fatalf("after reset decision = %+v, want full width", dec)
		}
	})
}

func TestPooledObservationIncidentReplay(t *testing.T) {
	day := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	fetched := day.Add(-6 * time.Hour)
	baseReset := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	acct2Reset := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	none := usageclient.Window{}
	w := poolWiring(poolStale, []string{acctBase, acct2},
		poolReading(acctBase, fetched, none, poolWin(100, baseReset)),
		poolReading(acct2, fetched, none, poolWin(84, acct2Reset)))
	var st throttle.State
	for h := range 24 {
		at := day.Add(time.Duration(h) * time.Hour)
		obs, _, _, _ := pooledFA(w.accountViews(at), at, true)
		if !obs.Known || !obs.Detected || obs.Fresh || obs.AnyPct != 84 || !obs.AnyReset.Equal(acct2Reset) {
			t.Fatalf("hour %d obs = %+v", h, obs)
		}
		var dec throttle.Decision
		st, dec, _ = throttle.AdvancePooled(st, obs, poolMax, at)
		if !dec.Detected || dec.Level < throttle.Level80 || dec.Cap >= poolMax {
			t.Fatalf("hour %d decision = %+v, want detected and limited", h, dec)
		}
	}
}

func TestPooledObservationSevenDayOnly(t *testing.T) {
	now := poolT0
	reset := now.Add(50 * time.Hour)
	none := usageclient.Window{}
	keys := []string{acctBase}
	t.Run("fresh 88", func(t *testing.T) {
		w := poolWiring(poolStale, keys, poolReading(acctBase, now, none, poolWin(88, reset)))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if !obs.Fresh || obs.FreshPct != 88 || obs.AnyPct != 88 ||
			!obs.FreshReset.Equal(reset) || !obs.AnyReset.Equal(reset) || obs.FreshNominal {
			t.Fatalf("obs = %+v, want 88%% bound by the 7d reset", obs)
		}
		next, dec, _ := throttle.AdvancePooled(throttle.State{}, obs, poolMax, now)
		if dec.Level != throttle.Level80 || !next.ResetAt.Equal(reset) {
			t.Fatalf("level %v resetAt %v", dec.Level, next.ResetAt)
		}
	})
	t.Run("stale 97 holds until the 7d reset", func(t *testing.T) {
		w := poolWiring(poolStale, keys, poolReading(acctBase, now.Add(-time.Hour), none, poolWin(97, reset)))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if obs.Fresh || obs.AnyPct != 97 {
			t.Fatalf("obs = %+v, want stale 97", obs)
		}
		at := reset.Add(time.Minute)
		obs, _, _, _ = pooledFA(w.accountViews(at), at, true)
		if obs.AnyPct != 0 {
			t.Fatalf("after reset AnyPct = %v, want 0", obs.AnyPct)
		}
	})
}

func TestBindingResetEarliestAmongLevelSetters(t *testing.T) {
	now := poolT0
	h := func(d time.Duration) time.Time { return now.Add(d) }
	rows := []struct {
		name        string
		samples     []usageclient.Sample
		wantReset   time.Time
		wantNominal bool
	}{
		{"halt: earliest account release", []usageclient.Sample{
			poolFive(96, h(4*time.Hour)), poolFive(99, h(30*time.Minute)),
		}, h(30 * time.Minute), false},
		{"throttled, 7d later than B", []usageclient.Sample{
			poolSample(poolWin(97, h(time.Hour)), poolWin(80, h(72*time.Hour)), now), poolFive(82, h(3*time.Hour)),
		}, h(3 * time.Hour), false},
		{"throttled, 7d earlier than B", []usageclient.Sample{
			poolSample(poolWin(97, h(time.Hour)), poolWin(80, h(2*time.Hour)), now), poolFive(82, h(5*time.Hour)),
		}, h(2 * time.Hour), false},
		{"tie: stamped beats nominal", []usageclient.Sample{
			poolSample(poolNominal(80, h(2*time.Hour)), usageclient.Window{}, now), poolFive(85, h(2*time.Hour)),
		}, h(2 * time.Hour), false},
		{"tie: stamped beats nominal, reversed", []usageclient.Sample{
			poolFive(85, h(2*time.Hour)), poolSample(poolNominal(80, h(2*time.Hour)), usageclient.Window{}, now),
		}, h(2 * time.Hour), false},
		{"tie: both nominal", []usageclient.Sample{
			poolSample(poolNominal(80, h(2*time.Hour)), usageclient.Window{}, now),
			poolSample(poolNominal(85, h(2*time.Hour)), usageclient.Window{}, now),
		}, h(2 * time.Hour), true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			obs, _, _, _ := pooledFA(poolFresh(r.samples...), now, true)
			if !obs.FreshReset.Equal(r.wantReset) || obs.FreshNominal != r.wantNominal {
				t.Fatalf("fresh reset %v nominal %v, want %v %v", obs.FreshReset, obs.FreshNominal, r.wantReset, r.wantNominal)
			}
			if !obs.AnyReset.Equal(obs.FreshReset) || obs.AnyNominal != obs.FreshNominal {
				t.Fatalf("any reset %v nominal %v differs from fresh", obs.AnyReset, obs.AnyNominal)
			}
		})
	}
	t.Run("F and A each use their own set", func(t *testing.T) {
		past := now.Add(-time.Hour)
		w := poolWiring(poolStale, []string{"x", "y"},
			poolReading("x", now, poolWin(80, h(3*time.Hour)), usageclient.Window{}),
			poolReading("y", past, poolWin(90, h(time.Hour)), usageclient.Window{}))
		obs, _, _, _ := pooledFA(w.accountViews(now), now, true)
		if !obs.FreshReset.Equal(h(3*time.Hour)) || !obs.AnyReset.Equal(h(time.Hour)) {
			t.Fatalf("FreshReset %v AnyReset %v, want +3h and +1h", obs.FreshReset, obs.AnyReset)
		}
	})
}
