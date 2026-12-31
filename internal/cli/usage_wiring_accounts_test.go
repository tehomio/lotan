package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
)

// Multi-account fixtures: the verified Claude rotation holds the base account
// "anthropic" and reserves, and the published snapshot holds each member's
// usage (usage_wiring_helpers_test.go).

const (
	acctBase = "anthropic"
	acct2    = "anthropic-account-2"
	acct3    = "anthropic-account-3"

	tokBase = "tok_BASE_SECRET_7c1d"
	tok2    = "tok_ACCT2_SECRET_44e0"

	farFutureMs = int64(4102444800000) // 2100-01-01
)

// acctEntry is an oauth auth-store entry for token, expiring at expiresMs.
func acctEntry(token string, expiresMs int64) string {
	return fmt.Sprintf(`{"type":"oauth","access":%q,"refresh":"r","expires":%d}`, token, expiresMs)
}

// noteLog captures notify lines.
type noteLog struct {
	mu    sync.Mutex
	lines []string
}

func (n *noteLog) add(s string) {
	n.mu.Lock()
	n.lines = append(n.lines, s)
	n.mu.Unlock()
}

func (n *noteLog) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.lines)
}

func (n *noteLog) count(substr string) int {
	c := 0
	for _, l := range n.all() {
		if strings.Contains(l, substr) {
			c++
		}
	}
	return c
}

func filterPrefix(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

// viewKeys is the keys of f's current views, in order.
func (f *readerFixture) viewKeys() []string {
	var out []string
	for _, v := range f.w.accountViews(f.clock.now()) {
		out = append(out, v.key)
	}
	return out
}

// freshAll is a fresh reading at for every key in pcts (five-hour window).
func freshAll(at time.Time, pcts map[string]float64) map[string]stateEntry {
	out := make(map[string]stateEntry, len(pcts))
	for k, p := range pcts {
		out[k] = stateEntry{fetchedAt: at, five: win(p, at.Add(3*time.Hour))}
	}
	return out
}

func TestWiringReadsEveryRotationMemberInRotationOrder(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct3, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{
		acctBase: 30, acct2: 20, acct3: 25, "anthropic-account-02": 1, "openai": 2,
	}))
	f.w.read()
	if got, want := f.viewKeys(), []string{acctBase, acct3, acct2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("accounts = %v, want %v (the verified rotation's order)", got, want)
	}
	if obs := f.w.observe(); obs.FreshPct != 20 || obs.AnyPct != 20 {
		t.Fatalf("observation = %+v, want account 2's 20%% (non-members never count)", obs)
	}
}

// A generation claiming a member the verified rotation does not hold is a
// mismatch: its rows give no headroom, not even the matching ones.
func TestWiringFileClaimedMemberIsAMismatch(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase)
	publishSnapshot(t, f.home, rotationsOf(acctBase, acct2), freshAll(unitT0, map[string]float64{acctBase: 10, acct2: 5}), f.w.stale, unitT0)
	f.w.read()
	if obs := f.w.observe(); !obs.Known || obs.Detected {
		t.Fatalf("observation = %+v, want known and undetected", obs)
	}
	if got, want := f.states(), map[string]accountState{acctBase: stateAbsent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if n := len(filterPrefix(f.notes.all(), usageReadPrefix)); n != 1 {
		t.Fatalf("mismatch notices = %q, want one", f.notes.all())
	}
}

func TestWiringLoginJoinsOnTheNextPassAndLogoutLeaves(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 60, acct2: 25}))
	f.w.read()
	if got := f.viewKeys(); !reflect.DeepEqual(got, []string{acctBase}) {
		t.Fatalf("accounts = %v, want the base only", got)
	}
	f.login(t, acctBase, acct2)
	if got := f.viewKeys(); !reflect.DeepEqual(got, []string{acctBase}) {
		t.Fatalf("before the next pass: accounts = %v, want the base only", got)
	}
	f.w.read()
	if got := f.viewKeys(); !reflect.DeepEqual(got, []string{acctBase, acct2}) {
		t.Fatalf("after login: accounts = %v, want both", got)
	}
	if obs := f.w.observe(); obs.FreshPct != 25 {
		t.Fatalf("after login: %+v, want account 2's 25%%", obs)
	}
	f.login(t, acctBase)
	f.w.read()
	if got := f.viewKeys(); !reflect.DeepEqual(got, []string{acctBase}) {
		t.Fatalf("after logout: accounts = %v, want the base only", got)
	}
	if obs := f.w.observe(); obs.FreshPct != 60 {
		t.Fatalf("after logout: %+v, want the base's 60%%", obs)
	}
}

func TestWiringDiscoverAccountsFalseReadsOnlyTheBase(t *testing.T) {
	cfg := wiringConfig(t, 900)
	cfg.Usage.DiscoverAccounts = false
	f := newFixtureFor(t, cfg, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 70, acct2: 5}))
	f.w.read()
	views := f.w.accountViews(unitT0)
	if len(views) != 1 || views[0].key != acctBase {
		t.Fatalf("views = %+v, want only the base", views)
	}
	if obs := f.w.observe(); obs.FreshPct != 70 {
		t.Fatalf("observation = %+v, want the base's 70%%", obs)
	}
}

// Unresolved rotations are unknown membership: nothing is pooled and no
// reading is carried, before or after a success; the next resolution
// recovers.
func TestWiringUnresolvedRotationsPoolNoMember(t *testing.T) {
	t.Run("after a success", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		f.write(t, freshAll(unitT0, map[string]float64{acctBase: 60, acct2: 25}))
		f.w.read()
		f.rot.set(usageclient.Rotations{}, usageclient.ErrRotationMalformed)
		f.w.read()
		if got := f.viewKeys(); len(got) != 0 {
			t.Fatalf("accounts = %v, want none while the rotations are unknown", got)
		}
		if obs := f.w.observe(); !obs.Known || obs.Detected {
			t.Fatalf("observation = %+v, want known and undetected", obs)
		}
		f.rot.set(rotationsOf(acctBase, acct2), nil)
		f.w.read()
		if obs := f.w.observe(); !obs.Fresh || obs.FreshPct != 25 {
			t.Fatalf("after recovery: %+v, want fresh 25%%", obs)
		}
	})
	t.Run("before any success", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0)
		f.write(t, freshAll(unitT0, map[string]float64{acctBase: 60, acct2: 25}))
		f.rot.set(usageclient.Rotations{}, usageclient.ErrRotationAmbiguous)
		f.w.read()
		if got := f.viewKeys(); len(got) != 0 {
			t.Fatalf("accounts = %v, want none", got)
		}
		want := usageReadPrefix + "the effective subscription rotations are unresolved"
		if got := filterPrefix(f.notes.all(), usageReadPrefix); !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("notices = %q, want %q", got, want)
		}
	})
}

func TestWiringEntryForAnUndiscoveredKeyIsIgnored(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 60, acct3: 5}))
	f.w.read()
	if got, want := f.states(), map[string]accountState{acctBase: stateFresh, acct2: stateAbsent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if obs := f.w.observe(); obs.AnyPct != 60 {
		t.Fatalf("observation = %+v, want the base's 60%% (account 3 is not discovered)", obs)
	}
	for k := range usageRatios(t, rec) {
		if strings.HasPrefix(k, acct3+"/") {
			t.Fatalf("an undiscovered key has a series: %s", k)
		}
	}
	if _, ok := accountStateSeries(t, rec)[acct3]; ok {
		t.Fatal("an undiscovered key has an account_state series")
	}
}

// Rows are matched by the exact (label, Pi selector) pair: the same label
// under another selector is a different member.
func TestWiringMatchesTheExactMemberPair(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	other := rotationsOf(acctBase, acct2)
	other[0].Members[1].PiProvider = "anthropic-9"
	publishSnapshot(t, f.home, other, freshAll(unitT0, map[string]float64{acctBase: 40, acct2: 30}), f.w.stale, unitT0)
	f.w.read()
	if got, want := f.states(), map[string]accountState{acctBase: stateAbsent, acct2: stateAbsent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 40, acct2: 30}))
	f.w.read()
	if got, want := f.states(), map[string]accountState{acctBase: stateFresh, acct2: stateFresh}; !reflect.DeepEqual(got, want) {
		t.Fatalf("positive control: states = %v, want %v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The throttle acts on the least-used readable account
func TestWiringThrottlesOnTheLeastUsedAccount(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 92, acct2: 78}))
	dec := advanceAt(t, f, unitT0)
	if dec.Level != throttle.Level75 || dec.Pct != 78 || dec.Halted {
		t.Fatalf("decision = level %v pct %v halted %v, want 75%% at 78 (the least-used account)", dec.Level, dec.Pct, dec.Halted)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The throttle acts on the least-used readable account
func TestWiringHaltsOnlyWhenEveryAccountIsAtHalt(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 97, acct2: 50}))
	if dec := advanceAt(t, f, unitT0); dec.Halted || dec.Level != throttle.LevelFull {
		t.Fatalf("one account at 97%% and one at 50%%: decision level %v halted %v, want none", dec.Level, dec.Halted)
	}
	at := unitT0.Add(time.Minute)
	f.write(t, freshAll(at, map[string]float64{acctBase: 97, acct2: 96}))
	if dec := advanceAt(t, f, at); !dec.Halted || dec.Pct != 96 {
		t.Fatalf("every account at or above 95%%: decision pct %v halted %v, want halted at 96", dec.Pct, dec.Halted)
	}
}

func TestWiringLoggedOutAccountLeavesPoolAndSeries(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 96, acct2: 40}))
	if dec := advanceAt(t, f, unitT0); dec.Level != throttle.LevelFull || dec.Halted {
		t.Fatalf("account 2 at 40%%: level %v halted %v, want none", dec.Level, dec.Halted)
	}
	if _, ok := usageRatios(t, rec)[acct2+"/five_hour"]; !ok {
		t.Fatal("fixture: account 2 has no series")
	}
	f.login(t, acctBase)
	dec := advanceAt(t, f, unitT0.Add(time.Minute))
	if !dec.Halted || dec.Pct != 96 {
		t.Fatalf("after logging account 2 out: pct %v halted %v, want the base's 96%% halt", dec.Pct, dec.Halted)
	}
	got := usageRatios(t, rec)
	for k := range got {
		if strings.HasPrefix(k, acct2+"/") {
			t.Fatalf("account 2's series did not end: %v", got)
		}
	}
	if got["pool/five_hour"] != 0.96 {
		t.Fatalf("pool series = %v, want the base's 0.96", got)
	}
	if _, ok := accountStateSeries(t, rec)[acct2]; ok {
		t.Fatal("account 2's account_state series did not end")
	}
}

// A failed read carries the accepted readings only for the identical
// rotations: when a member logged out in the same pass, the membership is not
// re-proven and every carried reading is dropped, with its state and series.
func TestWiringReadErrorDropsCarriedReadingsOnAMembershipChange(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, freshAll(unitT0, map[string]float64{acctBase: 96, acct2: 40}))
	f.w.read()
	if obs := f.w.observe(); !obs.Fresh || obs.FreshPct != 40 {
		t.Fatalf("fixture: good read %+v, want account 2's 40%%", obs)
	}
	if _, ok := accountStateSeries(t, rec)[acct2]; !ok {
		t.Fatal("fixture: account 2 has no account_state series")
	}
	f.rot.set(rotationsOf(acctBase), nil)
	f.writeRaw(t, `{"version":1,`)
	f.readAt(unitT0.Add(time.Minute))
	if n := len(filterPrefix(f.notes.all(), usageReadPrefix)); n != 1 {
		t.Fatalf("fixture: %d read-error notices, want the corrupt file notified once", n)
	}
	if got, want := f.states(), map[string]accountState{acctBase: stateAbsent}; !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v, want %v (nothing carried across a membership change)", got, want)
	}
	f.w.snapMu.Lock()
	carried := len(f.w.readings)
	f.w.snapMu.Unlock()
	if carried != 0 {
		t.Fatalf("%d readings carried across a membership change", carried)
	}
	if obs := f.w.observe(); !obs.Known || obs.Detected {
		t.Fatalf("observation = %+v, want known and undetected", obs)
	}
	for k := range usageRatios(t, rec) {
		if strings.HasPrefix(k, acct2+"/") {
			t.Fatalf("account 2's usage_ratio series did not end: %v", usageRatios(t, rec))
		}
	}
	if _, ok := accountStateSeries(t, rec)[acct2]; ok {
		t.Fatal("account 2's account_state series did not end")
	}
}

func TestWiringKnownFalseBeforeTheFirstRead(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	seedLevel(t, f.cfg.UsageJournalPath(), 82, unitT0.Add(3*time.Hour), unitT0)
	if obs := f.w.observe(); obs.Known {
		t.Fatalf("no read yet: observation = %+v, want Known false", obs)
	}
	dec, err := f.w.controller.Advance(6)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Level != throttle.Level80 {
		t.Fatalf("no read yet: level %v, want the persisted 80%%", dec.Level)
	}
	// Positive control: after the first read the observation is known (even
	// with no reading at all: every account absent is undetected, not unknown).
	f.w.read()
	if obs := f.w.observe(); !obs.Known || obs.Detected {
		t.Fatalf("after a read of a missing file: observation = %+v, want known, undetected", obs)
	}
}

func TestWiringNotifiesAccountSetOnlyOnChangeAndNeverForOneAccount(t *testing.T) {
	const line = "usage throttle: polling "
	t.Run("one account", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0, acctBase)
		for i := 0; i < 5; i++ {
			f.w.read()
		}
		if n := f.notes.count(line); n != 0 {
			t.Fatalf("a single account printed the account set: %q", f.notes.all())
		}
	})
	t.Run("two accounts", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		f.w.read()
		want := []string{line + "2 subscription account(s): anthropic, anthropic-account-2"}
		if got := filterPrefix(f.notes.all(), line); !reflect.DeepEqual(got, want) {
			t.Fatalf("first-read notices = %q, want %q", got, want)
		}
		for i := 0; i < 4; i++ {
			f.w.read()
		}
		if got := filterPrefix(f.notes.all(), line); !reflect.DeepEqual(got, want) {
			t.Fatalf("an unchanged rediscovery printed again: %q", got)
		}
		f.login(t, acctBase, acct2, acct3)
		f.w.read()
		f.w.read()
		want = append(want, line+"3 subscription account(s): anthropic, anthropic-account-2, anthropic-account-3")
		if got := filterPrefix(f.notes.all(), line); !reflect.DeepEqual(got, want) {
			t.Fatalf("notices = %q, want %q", got, want)
		}
	})
}

// A follower reads only the snapshot: it writes neither the auth store nor
// the snapshot, and no token reaches a notice, the ledger or a series.
func TestWiringNeverWritesCredentials(t *testing.T) {
	rec := telemetrytest.Install(t)
	f := newReaderFixture(t, 900, unitT0)
	body := fmt.Sprintf(`{%q:%s,%q:%s}`, acctBase, acctEntry(tokBase, farFutureMs), acct2, acctEntry(tok2, farFutureMs))
	if err := os.WriteFile(f.auth, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	snapPath := filepath.Join(f.home, usageclient.SnapshotFileName)
	before := map[string][]byte{}
	mtimes := map[string]time.Time{}
	for _, p := range []string{f.auth, snapPath} {
		before[p] = ledgerBytes(t, p)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		mtimes[p] = fi.ModTime()
	}
	for i := 0; i < 3; i++ {
		advanceAt(t, f, unitT0.Add(time.Duration(i)*time.Minute))
	}
	for _, p := range []string{f.auth, snapPath} {
		if !bytes.Equal(ledgerBytes(t, p), before[p]) {
			t.Fatalf("%s was rewritten", p)
		}
		if fi, err := os.Stat(p); err != nil || !fi.ModTime().Equal(mtimes[p]) {
			t.Fatalf("%s mtime changed (%v)", p, err)
		}
	}
	outputs := append([]string{string(ledgerBytes(t, f.cfg.UsageJournalPath()))}, f.notes.all()...)
	for k := range usageRatios(t, rec) {
		outputs = append(outputs, k)
	}
	for _, out := range outputs {
		for _, tok := range []string{tokBase, tok2} {
			if strings.Contains(out, tok) {
				t.Fatalf("a token leaked into %q", out)
			}
		}
	}
}

// absentWindow, as sampleOf's seven, leaves the seven_day window out.
const absentWindow = -1.0

// sampleOf is a sample with the given windows; a negative seven
// (absentWindow) omits seven_day.
func sampleOf(five, seven float64) usageclient.Sample {
	return usageclient.Sample{
		FiveHour: usageclient.Window{Utilization: five, Present: true},
		SevenDay: usageclient.Window{Utilization: seven, Present: seven >= 0},
	}
}

func seriesMap(series []sessiontrace.UsageSeries) map[string]float64 {
	out := map[string]float64{}
	for _, s := range series {
		out[s.Account+"/"+s.Window] = s.Ratio
	}
	return out
}

func TestUsageSeriesAccountsAndPool(t *testing.T) {
	views := []accountView{
		{key: acctBase, state: stateFresh, sample: sampleOf(90, 40)},
		{key: acct2, state: stateFresh, sample: sampleOf(30, 70)},
	}
	got := seriesMap(seriesFromViews(views, acct2, true))
	want := map[string]float64{
		"anthropic/five_hour": 0.90, "anthropic/seven_day": 0.40,
		"anthropic-account-2/five_hour": 0.30, "anthropic-account-2/seven_day": 0.70,
		// The pool carries the level-setting account's windows.
		"pool/five_hour": 0.30, "pool/seven_day": 0.70,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("series = %v, want %v", got, want)
	}
}

func TestUsageSeriesStaleReportedAbsentDropped(t *testing.T) {
	views := []accountView{
		{key: acctBase, state: stateFresh, sample: sampleOf(60, absentWindow)},
		{key: acct2, state: stateStale, sample: sampleOf(5, absentWindow)},
		{key: acct3, state: stateAbsent},
	}
	series := seriesFromViews(views, acct2, true)
	want := map[string]float64{"anthropic/five_hour": 0.60, "anthropic-account-2/five_hour": 0.05, "pool/five_hour": 0.05}
	if got := seriesMap(series); !reflect.DeepEqual(got, want) {
		t.Fatalf("series = %v, want %v (the absent account has no series)", got, want)
	}
	for _, s := range series {
		wantState := map[string]string{acctBase: "fresh", acct2: "stale", usageclient.PoolAccount: ""}[s.Account]
		if s.State != wantState {
			t.Fatalf("series %+v: state %q, want %q", s, s.State, wantState)
		}
	}
}

func TestUsageSeriesPoolEndsWhenNoAccountHasAReading(t *testing.T) {
	views := []accountView{{key: acctBase, state: stateAbsent}, {key: acct2, state: stateAbsent}}
	if got := seriesFromViews(views, "", false); len(got) != 0 {
		t.Fatalf("every account absent: series = %v, want none", got)
	}
}

func TestUsageSeriesSingleAccountPoolEqualsAccount(t *testing.T) {
	for _, seven := range []float64{absentWindow, 25} {
		got := seriesFromViews([]accountView{{key: acctBase, state: stateFresh, sample: sampleOf(55, seven)}}, acctBase, true)
		acct, pool := map[string]float64{}, map[string]float64{}
		for _, s := range got {
			switch s.Account {
			case acctBase:
				acct[s.Window] = s.Ratio
			case usageclient.PoolAccount:
				pool[s.Window] = s.Ratio
			default:
				t.Fatalf("unexpected series %+v", s)
			}
		}
		if len(acct) == 0 || !reflect.DeepEqual(acct, pool) {
			t.Fatalf("seven=%v: account series %v, pool series %v, want equal", seven, acct, pool)
		}
	}
}
