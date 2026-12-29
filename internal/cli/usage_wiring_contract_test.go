package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// This file holds the usage-wiring-reader acceptance tests under their
// contract names (openspec change shachar-usage-probe-outage-hold,
// execution.yaml).

const contractNoticePrefix = "usage throttle: subscription account"

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The readability notice names the account's effect
func TestWiringEpisodeNoticeText(t *testing.T) {
	var all []string

	// Stale notice, written out literally rather than via episodeNotice.
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	bothFresh(t, f, unitT0)
	f.w.read()
	staleAt := unitT0.Add(20 * time.Minute)
	for i := 0; i < 3; i++ {
		at := staleAt.Add(time.Duration(i) * time.Minute)
		f.write(t, map[string]stateEntry{
			acctBase: {fetchedAt: at, five: win(10, at.Add(3*time.Hour))},
			acct2:    {fetchedAt: unitT0, five: win(20, unitT0.Add(3*time.Hour))},
		})
		f.readAt(at)
	}
	wantStale := []string{contractNoticePrefix + " anthropic-account-2 unreadable since " +
		events.FormatTS(staleAt) + " (stale); its last reading counts as a lower bound"}
	got := filterPrefix(f.notes.all(), contractNoticePrefix)
	if len(got) != 1 || got[0] != wantStale[0] {
		t.Fatalf("stale notices = %q, want %q", got, wantStale)
	}
	all = append(all, got...)

	// Absent notice: acct2 is a rotation member with no reading in the snapshot.
	g := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	g.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	g.w.read()
	g.readAt(unitT0.Add(time.Minute))
	wantAbsent := []string{contractNoticePrefix + " anthropic-account-2 unreadable since " +
		events.FormatTS(unitT0) + " (absent); it has no reading"}
	got = filterPrefix(g.notes.all(), contractNoticePrefix)
	if len(got) != 1 || got[0] != wantAbsent[0] {
		t.Fatalf("absent notices = %q, want %q", got, wantAbsent)
	}
	all = append(all, got...)

	for _, n := range all {
		for _, word := range []string{"token", "credential"} {
			if strings.Contains(n, word) {
				t.Fatalf("notice %q contains %q", n, word)
			}
		}
	}
}
