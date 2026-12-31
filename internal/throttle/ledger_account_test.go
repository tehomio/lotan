package throttle

import (
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
)

func readLedgerEvents(t *testing.T, path string) []events.Event {
	t.Helper()
	evs, err := journal.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func wantOpened(t *testing.T, got bool, err error, want bool) {
	t.Helper()
	if err != nil || got != want {
		t.Fatalf("got (%v, %v), want (%v, nil)", got, err, want)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account readability episodes are journaled to the usage ledger
func TestLedgerRecordAccountUnreadableOpensOnce(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	since := t0.Add(-time.Hour)
	ok, err := l.RecordAccountUnreadable("acct-a", "token_expired", since)
	wantOpened(t, ok, err, true)
	evs := readLedgerEvents(t, p)
	if len(evs) != 1 || evs[0].Event != EvAccountUnreadable || evs[0].Data["account"] != "acct-a" ||
		evs[0].Data["kind"] != "token_expired" || evs[0].Data["since"] != events.FormatTS(since) {
		t.Fatalf("events %+v", evs)
	}
	st, err := l.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Unreadable["acct-a"]; got != (UnreadableEpisode{Kind: "token_expired", Since: since}) {
		t.Fatalf("episode %+v", got)
	}
	ok, err = l.RecordAccountUnreadable("acct-a", "token_expired", since)
	wantOpened(t, ok, err, false)
	ok, err = l.RecordAccountUnreadable("acct-a", "other", t0)
	wantOpened(t, ok, err, false)
	if n := len(readLedgerEvents(t, p)); n != 1 {
		t.Fatalf("lines %d", n)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account readability episodes are journaled to the usage ledger
func TestLedgerRecordAccountReadableClosesAndReopens(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	ok, err := l.RecordAccountUnreadable("acct-a", "k", t0)
	wantOpened(t, ok, err, true)
	ok, err = l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, true)
	evs := readLedgerEvents(t, p)
	if len(evs) != 2 || evs[1].Event != EvAccountReadable ||
		!reflect.DeepEqual(evs[1].Data, map[string]any{"account": "acct-a"}) {
		t.Fatalf("events %+v", evs)
	}
	st, _ := l.Load()
	if st.Unreadable != nil {
		t.Fatalf("unreadable %+v", st.Unreadable)
	}
	ok, err = l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, false)
	if n := len(readLedgerEvents(t, p)); n != 2 {
		t.Fatalf("lines %d", n)
	}
	since := t0.Add(time.Minute)
	ok, err = l.RecordAccountUnreadable("acct-a", "k2", since)
	wantOpened(t, ok, err, true)
	if n := len(readLedgerEvents(t, p)); n != 3 {
		t.Fatalf("lines %d", n)
	}
	st, _ = l.Load()
	if got := st.Unreadable["acct-a"]; got != (UnreadableEpisode{Kind: "k2", Since: since}) {
		t.Fatalf("episode %+v", got)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Account readability episodes are journaled to the usage ledger
func TestLedgerRecordAccountReadableWithoutEpisodeWritesNothing(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	ok, err := l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, false)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("stat err %v", err)
	}
	ok, err = l.RecordAccountUnreadable("acct-b", "k", t0)
	wantOpened(t, ok, err, true)
	ok, err = l.RecordAccountReadable("acct-b")
	wantOpened(t, ok, err, true)
	ok, err = l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, false)
	if n := len(readLedgerEvents(t, p)); n != 2 {
		t.Fatalf("lines %d", n)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Open readability episodes survive a restart
func TestLedgerRecordAccountUnreadableSurvivesRestart(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l1 := NewLedger(p, fixedClock())
	ok, err := l1.RecordAccountUnreadable("acct-a", "k", t0)
	wantOpened(t, ok, err, true)
	l2 := NewLedger(p, fixedClock())
	ok, err = l2.RecordAccountUnreadable("acct-a", "k", t0)
	wantOpened(t, ok, err, false)
	if n := len(readLedgerEvents(t, p)); n != 1 {
		t.Fatalf("lines %d", n)
	}
	ok, err = l2.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, true)
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readability episode records are credential-free and restart-safe
func TestLedgerRecordAccountUnreadableIndependentPerAccount(t *testing.T) {
	l := NewLedger(ledgerPath(t.TempDir()), fixedClock())
	for _, a := range []string{"acct-a", "acct-b"} {
		ok, err := l.RecordAccountUnreadable(a, "k", t0)
		wantOpened(t, ok, err, true)
	}
	ok, err := l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, true)
	st, _ := l.Load()
	if _, b := st.Unreadable["acct-b"]; len(st.Unreadable) != 1 || !b {
		t.Fatalf("unreadable %+v", st.Unreadable)
	}
	ok, err = l.RecordAccountUnreadable("acct-b", "k", t0)
	wantOpened(t, ok, err, false)
	ok, err = l.RecordAccountReadable("acct-a")
	wantOpened(t, ok, err, false)
}

func TestLedgerRecordAccountUnreadableEmptyAccountWritesNothing(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	ok, err := l.RecordAccountUnreadable("", "k", t0)
	wantOpened(t, ok, err, false)
	ok, err = l.RecordAccountReadable("")
	wantOpened(t, ok, err, false)
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("stat err %v", err)
	}
}

func TestLedgerRecordAccountUnreadableWritesSinceAsUTC(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	since := time.Date(2026, 5, 1, 7, 30, 0, 0, time.FixedZone("UTC-5", -5*3600))
	ok, err := l.RecordAccountUnreadable("acct-a", "k", since)
	wantOpened(t, ok, err, true)
	evs := readLedgerEvents(t, p)
	if got := evs[0].Data["since"]; got != "2026-05-01T12:30:00+00:00" || got != events.FormatTS(since.UTC()) {
		t.Fatalf("since %v", got)
	}
	st, _ := l.Load()
	if !st.Unreadable["acct-a"].Since.Equal(since) {
		t.Fatalf("episode %+v", st.Unreadable["acct-a"])
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Readability episode records are credential-free and restart-safe
func TestLedgerRecordAccountUnreadableDataCarriesOnlyContractKeys(t *testing.T) {
	p := ledgerPath(t.TempDir())
	l := NewLedger(p, fixedClock())
	if ok, err := l.RecordAccountUnreadable("acct-a", "k", t0); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := l.RecordAccountReadable("acct-a"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	evs := readLedgerEvents(t, p)
	keys := func(m map[string]any) []string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return ks
	}
	if got := keys(evs[0].Data); !reflect.DeepEqual(got, []string{"account", "kind", "since"}) {
		t.Fatalf("keys %v", got)
	}
	if got := keys(evs[1].Data); !reflect.DeepEqual(got, []string{"account"}) {
		t.Fatalf("keys %v", got)
	}
}
