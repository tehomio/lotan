package cli

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/throttle"
)

// Readability episodes: an account entering stale or absent opens one
// usage.account_unreadable episode (one record, one notice), returning to
// fresh closes it silently with one usage.account_readable.

// openEpisode is account's open ledger episode.
func openEpisode(t *testing.T, w *usageWiring, account string) (throttle.UnreadableEpisode, bool) {
	t.Helper()
	st, err := w.ledger.Load()
	if err != nil {
		t.Fatal(err)
	}
	ep, ok := st.Unreadable[account]
	return ep, ok
}

// noRetiredWords fails t when any notice uses a retired word of the old
// probe-based episodes.
func noRetiredWords(t *testing.T, notes *noteLog) {
	t.Helper()
	for _, n := range notes.all() {
		for _, word := range []string{"carried", "held", "excluded", "probe", "429", "credential"} {
			if strings.Contains(n, word) {
				t.Fatalf("notice %q uses the retired word %q", n, word)
			}
		}
	}
}

// episodeNotice is the exact notice of an episode opened at since.
func episodeNotice(account string, since time.Time, s accountState) string {
	return fmt.Sprintf("usage throttle: subscription account %s unreadable since %s (%s); %s",
		account, events.FormatTS(since), s, episodeEffect(s))
}

// bothFresh writes a fresh reading for both accounts, fetched at at.
func bothFresh(t *testing.T, f *readerFixture, at time.Time) {
	t.Helper()
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: at, five: win(10, at.Add(3*time.Hour))},
		acct2:    {fetchedAt: at, five: win(20, at.Add(3*time.Hour))},
	})
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The readability notice names the account's effect
func TestEpisodeEffect(t *testing.T) {
	for s, want := range map[accountState]string{
		stateStale:  "its last reading counts as a lower bound",
		stateAbsent: "it has no reading",
		stateFresh:  "",
	} {
		if got := episodeEffect(s); got != want {
			t.Errorf("episodeEffect(%s) = %q, want %q", s, got, want)
		}
	}
	since := time.Date(2026, 11, 5, 1, 2, 3, 0, time.UTC)
	want := "usage throttle: subscription account anthropic-account-2 unreadable since " + events.FormatTS(since) +
		" (stale); its last reading counts as a lower bound"
	if got := episodeNotice(acct2, since, stateStale); got != want {
		t.Fatalf("notice = %q, want %q", got, want)
	}
}

func TestWiringStaleAccountOpensOneEpisode(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	path := f.cfg.UsageJournalPath()
	bothFresh(t, f, unitT0)
	f.w.read()
	if n := ledgerEvents(t, path, throttle.EvAccountUnreadable); n != 0 {
		t.Fatalf("fresh accounts journaled %d episodes", n)
	}
	// Account 2's reading ages past stale_after while the base keeps updating.
	staleAt := unitT0.Add(20 * time.Minute)
	for i := 0; i < 3; i++ {
		at := staleAt.Add(time.Duration(i) * time.Minute)
		f.write(t, map[string]stateEntry{
			acctBase: {fetchedAt: at, five: win(10, at.Add(3*time.Hour))},
			acct2:    {fetchedAt: unitT0, five: win(20, unitT0.Add(3*time.Hour))},
		})
		f.readAt(at)
	}
	recs := ledgerRecords(t, path, throttle.EvAccountUnreadable)
	if len(recs) != 1 {
		t.Fatalf("account_unreadable records = %d, want 1", len(recs))
	}
	ep, ok := openEpisode(t, f.w, acct2)
	if !ok || ep.Kind != "stale" || !ep.Since.Equal(staleAt) {
		t.Fatalf("episode = %+v (open %v), want kind stale since %v (the read)", ep, ok, staleAt)
	}
	if got, want := filterPrefix(f.notes.all(), "usage throttle: subscription account"), []string{episodeNotice(acct2, staleAt, stateStale)}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	noRetiredWords(t, f.notes)

	// Fresh again: one silent usage.account_readable.
	back := staleAt.Add(10 * time.Minute)
	bothFresh(t, f, back)
	f.readAt(back)
	f.readAt(back.Add(time.Minute))
	if n := ledgerEvents(t, path, throttle.EvAccountReadable); n != 1 {
		t.Fatalf("account_readable records = %d, want 1", n)
	}
	if _, ok := openEpisode(t, f.w, acct2); ok {
		t.Fatal("the episode is still open after a fresh reading")
	}
	if n := f.notes.count("unreadable since"); n != 1 {
		t.Fatalf("notices = %q, want no new one on close", f.notes.all())
	}
}

func TestWiringAbsentAccountOpensAnAbsentEpisode(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	f.w.read()
	f.readAt(unitT0.Add(time.Minute))
	ep, ok := openEpisode(t, f.w, acct2)
	if !ok || ep.Kind != "absent" || !ep.Since.Equal(unitT0) {
		t.Fatalf("episode = %+v (open %v), want kind absent since %v", ep, ok, unitT0)
	}
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvAccountUnreadable); n != 1 {
		t.Fatalf("account_unreadable records = %d, want 1", n)
	}
	want := "usage throttle: subscription account anthropic-account-2 unreadable since " + events.FormatTS(unitT0) +
		" (absent); it has no reading"
	if got := filterPrefix(f.notes.all(), "usage throttle: subscription account"); len(got) != 1 || got[0] != want {
		t.Fatalf("notices = %q, want %q", got, want)
	}
	noRetiredWords(t, f.notes)
}

// A change between stale and absent while the episode is open emits nothing.
func TestWiringStaleToAbsentKeepsOneEpisode(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{
		acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))},
		acct2:    {fetchedAt: unitT0.Add(-time.Hour), five: win(20, unitT0.Add(time.Hour))},
	})
	f.w.read()
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	f.readAt(unitT0.Add(time.Minute))
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvAccountUnreadable); n != 1 {
		t.Fatalf("account_unreadable records = %d, want 1", n)
	}
	if n := f.notes.count("unreadable since"); n != 1 {
		t.Fatalf("notices = %q, want 1", f.notes.all())
	}
}

func TestWiringNoReadOpensNoEpisode(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	if _, err := f.w.controller.Advance(4); err != nil {
		t.Fatal(err)
	}
	if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvAccountUnreadable); n != 0 {
		t.Fatalf("account_unreadable records = %d before any read, want 0", n)
	}
	if n := f.notes.count("unreadable since"); n != 0 {
		t.Fatalf("notices before any read = %q", f.notes.all())
	}
}

func TestWiringDepartedAccountDropsItsEpisode(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	path := f.cfg.UsageJournalPath()
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	f.w.read()
	if _, ok := openEpisode(t, f.w, acct2); !ok {
		t.Fatal("fixture: account 2's absent episode did not open")
	}
	lines := ledgerLines(t, path)
	f.login(t, acctBase)
	f.readAt(unitT0.Add(time.Minute))
	f.w.episodeMu.Lock()
	marked := f.w.openEpisodes[memberKey{provider: acctBase, account: acct2}]
	f.w.episodeMu.Unlock()
	if marked {
		t.Fatal("the departed account kept its open-episode mark")
	}
	if n := ledgerLines(t, path); n != lines {
		t.Fatalf("the departure journaled %d record(s)", n-lines)
	}
	// Rejoining while still absent re-adopts the persisted episode: no second record.
	f.login(t, acctBase, acct2)
	f.readAt(unitT0.Add(2 * time.Minute))
	if n := ledgerEvents(t, path, throttle.EvAccountUnreadable); n != 1 {
		t.Fatalf("account_unreadable records = %d after the rejoin, want 1", n)
	}
	if n := f.notes.count("unreadable since"); n != 1 {
		t.Fatalf("notices = %q, want only the first", f.notes.all())
	}
	// ... and its next fresh reading closes it.
	bothFresh(t, f, unitT0.Add(3*time.Minute))
	f.readAt(unitT0.Add(3 * time.Minute))
	if _, ok := openEpisode(t, f.w, acct2); ok {
		t.Fatal("the rejoined account's episode is still open after a fresh reading")
	}
}

func TestWiringRestartKeepsAndClosesAPersistedEpisode(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	prejournal := func(t *testing.T, f *readerFixture) {
		t.Helper()
		if opened, err := throttle.NewLedger(f.cfg.UsageJournalPath(), nil).RecordAccountUnreadable(acct2, "stale", t0); err != nil || !opened {
			t.Fatalf("pre-journal: opened %v err %v", opened, err)
		}
	}

	t.Run("still not fresh", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		prejournal(t, f)
		f.write(t, map[string]stateEntry{
			acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))},
			acct2:    {fetchedAt: unitT0.Add(-time.Hour), five: win(20, unitT0.Add(time.Hour))},
		})
		f.w.read()
		f.readAt(unitT0.Add(time.Minute))
		if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvAccountUnreadable); n != 1 {
			t.Fatalf("account_unreadable records = %d, want the persisted one only", n)
		}
		if n := f.notes.count("unreadable since"); n != 0 {
			t.Fatalf("notices = %q, want none for a persisted episode", f.notes.all())
		}
	})

	t.Run("fresh again", func(t *testing.T) {
		f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
		prejournal(t, f)
		bothFresh(t, f, unitT0)
		f.w.read()
		if n := ledgerEvents(t, f.cfg.UsageJournalPath(), throttle.EvAccountReadable); n != 1 {
			t.Fatalf("account_readable records = %d, want 1", n)
		}
		if _, ok := openEpisode(t, f.w, acct2); ok {
			t.Fatal("the persisted episode is still open")
		}
	})
}
