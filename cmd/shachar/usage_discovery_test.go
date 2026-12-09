package main

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
)

// The base-only discovery rule: a non-primary provider whose rotation is its
// family's base login alone is discovered only while the accepted generation
// reads that login available; with no accepted generation it keeps its
// previous eligibility. Every fixture here halts the anthropic primary (96%)
// so an undiscovered codex leaves the whole fleet halted.

func TestProviderPresentTable(t *testing.T) {
	codexBase := usageclient.MemberID{AccountID: provCodex, PiProvider: provCodex}
	claudeBase := usageclient.MemberID{AccountID: acctBase, PiProvider: acctBase}
	codexKey := memberKey{provider: provCodex, account: provCodex}
	claudeKey := memberKey{provider: acctBase, account: acctBase}
	rotOf := func(p usageclient.Provider, ms ...usageclient.MemberID) usageclient.Rotation {
		return usageclient.Rotation{Provider: p, Members: ms}
	}
	codexOnly := rotOf(usageclient.Codex, codexBase)
	acc := &acceptedGeneration{}
	read := func(k memberKey, s usageclient.Status) map[memberKey]usageclient.Observation {
		return map[memberKey]usageclient.Observation{k: {Status: s}}
	}
	for _, tc := range []struct {
		name     string
		i        int
		rot      usageclient.Rotation
		accepted *acceptedGeneration
		readings map[memberKey]usageclient.Observation
		prev     bool
		want     bool
	}{
		{"primary empty", 0, rotOf(usageclient.Anthropic), nil, nil, false, true},
		{"primary base-only unavailable", 0, rotOf(usageclient.Anthropic, claudeBase), acc,
			read(claudeKey, usageclient.StatusUnavailable), false, true},
		{"known empty, previously present", 1, rotOf(usageclient.Codex), acc, nil, true, false},
		{"base-only fresh", 1, codexOnly, acc, read(codexKey, usageclient.StatusFresh), false, true},
		{"base-only stale", 1, codexOnly, acc, read(codexKey, usageclient.StatusStale), false, true},
		{"base-only unavailable", 1, codexOnly, acc, read(codexKey, usageclient.StatusUnavailable), true, false},
		{"base-only no row", 1, codexOnly, acc, map[memberKey]usageclient.Observation{}, true, false},
		{"base-only row under another family", 1, codexOnly, acc,
			read(memberKey{provider: acctBase, account: provCodex}, usageclient.StatusFresh), true, false},
		{"base-only no accepted, previously present", 1, codexOnly, nil, nil, true, true},
		{"base-only no accepted, previously absent", 1, codexOnly, nil, nil, false, false},
		{"non-primary claude base-only unavailable", 1, rotOf(usageclient.Anthropic, claudeBase), acc,
			read(claudeKey, usageclient.StatusUnavailable), true, false},
		{"two members, base unavailable", 1,
			rotOf(usageclient.Codex, codexBase, usageclient.MemberID{AccountID: "work", PiProvider: "work"}), acc,
			read(codexKey, usageclient.StatusUnavailable), false, true},
		{"one non-base member unread", 1,
			rotOf(usageclient.Codex, usageclient.MemberID{AccountID: "main", PiProvider: provCodex}), acc,
			map[memberKey]usageclient.Observation{}, false, true},
		{"base label, other selector", 1,
			rotOf(usageclient.Codex, usageclient.MemberID{AccountID: provCodex, PiProvider: "other"}), acc,
			read(codexKey, usageclient.StatusUnavailable), false, true},
		{"one non-base member, no accepted", 1,
			rotOf(usageclient.Codex, usageclient.MemberID{AccountID: "main", PiProvider: "main"}), nil, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerPresent(tc.i, tc.rot, tc.accepted, tc.readings, tc.prev); got != tc.want {
				t.Fatalf("providerPresent = %v, want %v", got, tc.want)
			}
		})
	}
}

// haltedClaude is the anthropic readings that halt the primary.
func haltedClaude() map[string]stateEntry {
	return map[string]stateEntry{acctBase: provEntry(96), acct2: provEntry(96)}
}

// withCodex is entries plus a codex base-login reading e.
func withCodex(entries map[string]stateEntry, e stateEntry) map[string]stateEntry {
	out := map[string]stateEntry{provCodex: e}
	for k, v := range entries {
		out[k] = v
	}
	return out
}

// newBaseOnlyFixture is a providers fixture (discovery on) whose codex
// rotation is the base login alone, beside two anthropic members.
func newBaseOnlyFixture(t *testing.T) *readerFixture {
	t.Helper()
	return newProvidersFixture(t, acctBase, acct2, provCodex)
}

// pooledNow is f's pooled member labels.
func pooledNow(f *readerFixture) []string {
	f.w.snapMu.Lock()
	defer f.w.snapMu.Unlock()
	return pooledAccounts(f.w.pools)
}

// codexAccepted asserts the pass accepted a generation and reports the codex
// base login's status in it ("" when it has no row).
func codexAccepted(t *testing.T, f *readerFixture) usageclient.Status {
	t.Helper()
	f.w.snapMu.Lock()
	defer f.w.snapMu.Unlock()
	if f.w.accepted == nil {
		t.Fatal("fixture: no accepted generation")
	}
	return f.w.readings[memberKey{provider: provCodex, account: provCodex}].Status
}

// journalMark is the number of records in f's journal, so a later check reads
// only what follows.
func journalMark(t *testing.T, f *readerFixture) int {
	t.Helper()
	return len(journalEvents(t, f))
}

// wantCodexUndiscovered asserts codex is out of the pool, the decision, the
// journal records after since and the latest polling notice, and the fleet
// halts on the primary alone.
func wantCodexUndiscovered(t *testing.T, f *readerFixture, since int) {
	t.Helper()
	if f.w.discovered(1) {
		t.Fatal("codex discovered")
	}
	if got := pooledNow(f); slices.Contains(got, provCodex) {
		t.Fatalf("pooled accounts %v include codex", got)
	}
	dec := advance(t, f)
	if x := dec.Providers[1]; x.Discovered || x.Share != 0 || !dec.Halted || !dec.Providers[0].Halted {
		t.Fatalf("decision %+v, want codex undiscovered and the fleet halted", dec)
	}
	for _, e := range journalEvents(t, f)[since:] {
		if e.Data["provider"] == provCodex || e.Data["account"] == provCodex {
			t.Fatalf("journal holds a codex record: %+v", e)
		}
	}
	if polls := filterPolling(f.notes.all()); len(polls) > 0 && strings.Contains(polls[len(polls)-1], provCodex) {
		t.Fatalf("the latest polling notice names codex: %q", polls)
	}
}

// filterPolling is the polling notices among notes, in order.
func filterPolling(notes []string) []string {
	var out []string
	for _, n := range notes {
		if strings.Contains(n, "polling") {
			out = append(out, n)
		}
	}
	return out
}

// wantCodexDiscovered asserts codex pools its base login and keeps the fleet
// running beside the halted primary.
func wantCodexDiscovered(t *testing.T, f *readerFixture) {
	t.Helper()
	if !f.w.discovered(1) {
		t.Fatal("codex undiscovered")
	}
	if got := pooledNow(f); !slices.Contains(got, provCodex) {
		t.Fatalf("pooled accounts %v lack codex", got)
	}
	dec := advance(t, f)
	if x := dec.Providers[1]; !x.Discovered || x.Halted || dec.Halted {
		t.Fatalf("decision %+v, want codex discovered and the fleet running", dec)
	}
}

// scenario: An undiscovered provider does not keep the fleet running.
func TestDiscoveryBaseOnlyUnavailableCodexIsUndiscovered(t *testing.T) {
	f := newBaseOnlyFixture(t)
	f.write(t, haltedClaude())
	f.w.read()
	if s := codexAccepted(t, f); s != usageclient.StatusUnavailable {
		t.Fatalf("fixture: codex reads %q, want unavailable", s)
	}
	wantCodexUndiscovered(t, f, 0)
	if f.notes.count("polling 2 subscription account(s): anthropic, anthropic-account-2") != 1 {
		t.Fatalf("notices %q, want one polling notice naming only the anthropic accounts", f.notes.all())
	}
}

// A later generation reading codex available discovers it; reading it
// unavailable again undiscovers it.
func TestDiscoveryBaseOnlyFollowsTheAcceptedReading(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Time // the publication instant of the readable generation
		want usageclient.Status
	}{
		{"fresh", unitT0, usageclient.StatusFresh},
		{"stale", unitT0.Add(20 * time.Minute), usageclient.StatusStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBaseOnlyFixture(t)
			f.write(t, haltedClaude())
			f.w.read()
			wantCodexUndiscovered(t, f, 0)

			f.clock.set(tc.at)
			f.write(t, withCodex(haltedClaude(), provEntry(10)))
			f.w.read()
			if s := codexAccepted(t, f); s != tc.want {
				t.Fatalf("fixture: codex reads %q, want %q", s, tc.want)
			}
			wantCodexDiscovered(t, f)
			if f.notes.count("polling 3 subscription account(s): anthropic, anthropic-account-2, openai-codex") != 1 {
				t.Fatalf("notices %q, want codex named once discovered", f.notes.all())
			}

			mark := journalMark(t, f)
			f.write(t, haltedClaude())
			f.w.read()
			if s := codexAccepted(t, f); s != usageclient.StatusUnavailable {
				t.Fatalf("fixture: codex reads %q, want unavailable", s)
			}
			wantCodexUndiscovered(t, f, mark)
			if f.notes.count("polling 2 subscription account(s): anthropic, anthropic-account-2") != 2 {
				t.Fatalf("notices %q, want the anthropic-only polling notice again", f.notes.all())
			}
		})
	}
}

// With no accepted generation (snapshot missing, or a generation for other
// rotations) a base-only codex keeps its previous eligibility: the initial
// one (undiscovered with discovery on, present with it off) and a proven one.
func TestDiscoveryBaseOnlyWithoutAcceptedKeepsEligibility(t *testing.T) {
	mismatch := func(t *testing.T, f *readerFixture) {
		t.Helper()
		publishSnapshot(t, f.home, rotationsOf(acctBase, acct2), haltedClaude(), f.w.stale, f.clock.now())
	}
	noAccepted := map[string]func(t *testing.T, f *readerFixture){
		"missing":    func(*testing.T, *readerFixture) {}, // nothing was ever published
		"mismatched": mismatch,
	}
	pass := func(t *testing.T, f *readerFixture, setup func(*testing.T, *readerFixture)) {
		t.Helper()
		setup(t, f)
		f.w.read()
		f.w.snapMu.Lock()
		acc := f.w.accepted
		f.w.snapMu.Unlock()
		if acc != nil {
			t.Fatal("fixture: the pass accepted a generation")
		}
	}
	for _, how := range []string{"missing", "mismatched"} {
		for _, discover := range []bool{true, false} {
			name := how + "/discover_on"
			if !discover {
				name = how + "/discover_off"
			}
			t.Run(name, func(t *testing.T) {
				cfg := providersConfig(t)
				cfg.Usage.DiscoverAccounts = discover
				f := newFixtureFor(t, cfg, unitT0, acctBase, acct2, provCodex)
				initial := f.w.discovered(1)
				if initial == discover {
					t.Fatalf("fixture: initial codex eligibility %v with discover_accounts %v", initial, discover)
				}
				pass(t, f, noAccepted[how])
				if got := f.w.discovered(1); got != initial {
					t.Fatalf("codex discovered %v, want the initial %v kept", got, initial)
				}
			})
		}
	}
	// A proven eligibility, either way, survives a generation for other
	// rotations (which drops the accepted one).
	t.Run("mismatched/after_proof", func(t *testing.T) {
		f := newBaseOnlyFixture(t)
		f.write(t, withCodex(haltedClaude(), provEntry(10)))
		f.w.read()
		wantCodexDiscovered(t, f)
		pass(t, f, mismatch)
		if !f.w.discovered(1) {
			t.Fatal("codex lost its proven eligibility without an accepted generation")
		}
		mark := journalMark(t, f)
		f.write(t, haltedClaude())
		f.w.read()
		wantCodexUndiscovered(t, f, mark)
		pass(t, f, mismatch)
		if f.w.discovered(1) {
			t.Fatal("codex rediscovered without an accepted generation")
		}
	})
}

// The primary's base login reading unavailable stays pooled and keeps the
// fail-safe hold of its halt.
func TestDiscoveryBaseOnlyPrimaryKeepsTheFailSafeHold(t *testing.T) {
	f := newProvidersFixture(t, acctBase, provCodex)
	f.write(t, map[string]stateEntry{acctBase: provEntry(96), provCodex: provEntry(96)})
	f.w.read()
	if dec := advance(t, f); !dec.Providers[0].Halted {
		t.Fatalf("fixture: anthropic %+v, want halted", dec.Providers[0])
	}
	f.write(t, map[string]stateEntry{provCodex: provEntry(96)})
	f.w.read()
	f.w.snapMu.Lock()
	status := f.w.readings[memberKey{provider: acctBase, account: acctBase}].Status
	f.w.snapMu.Unlock()
	if status != usageclient.StatusUnavailable {
		t.Fatalf("fixture: anthropic reads %q, want unavailable", status)
	}
	if !f.w.discovered(0) || !slices.Contains(pooledNow(f), acctBase) {
		t.Fatalf("anthropic discovered %v pooled %v, want pooled", f.w.discovered(0), pooledNow(f))
	}
	if obs := f.w.observeProvider(0); !obs.Known || obs.Detected {
		t.Fatalf("primary observation %+v, want known and undetected", obs)
	}
	dec := advance(t, f)
	if a := dec.Providers[0]; !a.Discovered || !a.Halted || !dec.Halted {
		t.Fatalf("decision %+v, want the primary's halt held", dec)
	}
}

// A codex rotation of two members, its base login unavailable, is discovered
// (today's rule); a known empty one is undiscovered.
func TestDiscoveryOtherMembershipsKeepTodaysRule(t *testing.T) {
	const codex2 = provCodex + "-2"
	f := newProvidersFixture(t, acctBase, acct2, provCodex, codex2)
	entries := haltedClaude()
	entries[codex2] = provEntry(10)
	f.write(t, entries)
	f.w.read()
	if s := codexAccepted(t, f); s != usageclient.StatusUnavailable {
		t.Fatalf("fixture: codex base login reads %q, want unavailable", s)
	}
	wantCodexDiscovered(t, f)

	g := newProvidersFixture(t, acctBase, acct2)
	g.write(t, withCodex(haltedClaude(), provEntry(10)))
	g.w.read()
	if got := g.rot.get()[1].Members; len(got) != 0 {
		t.Fatalf("fixture: codex rotation %v, want known empty", got)
	}
	wantCodexUndiscovered(t, g, 0)
}

// scriptedSampler is a writer sampler publishing entries for whatever
// rotations it is asked to sample, at the fixture clock: a member without an
// entry is published unavailable.
type scriptedSampler struct {
	f       *readerFixture
	entries map[string]stateEntry
}

func (s *scriptedSampler) Poll(_ context.Context, rot usageclient.Rotations, _ *usageclient.Snapshot,
	staleAfter time.Duration,
) (usageclient.Snapshot, error) {
	return snapshotOf(rot, s.entries, staleAfter, s.f.clock.now()), nil
}

// The same rule holds for a writer pass (its own publication) and a follower
// pass (the published generation).
func TestDiscoveryBaseOnlyWriterAndFollowerPasses(t *testing.T) {
	roles := map[string]func(t *testing.T, f *readerFixture, entries map[string]stateEntry){
		"writer": func(t *testing.T, f *readerFixture, entries map[string]stateEntry) {
			t.Helper()
			f.w.src.writeSnap = usageclient.WriteSnapshot
			f.w.writerPass(context.Background(), &scriptedSampler{f: f, entries: entries})
		},
		"follower": func(t *testing.T, f *readerFixture, entries map[string]stateEntry) {
			t.Helper()
			f.write(t, entries)
			f.w.followerPass(context.Background())
		},
	}
	for _, role := range []string{"writer", "follower"} {
		t.Run(role, func(t *testing.T) {
			f := newBaseOnlyFixture(t)
			pass := roles[role]
			pass(t, f, haltedClaude())
			if s := codexAccepted(t, f); s != usageclient.StatusUnavailable {
				t.Fatalf("fixture: codex reads %q, want unavailable", s)
			}
			wantCodexUndiscovered(t, f, 0)
			pass(t, f, withCodex(haltedClaude(), provEntry(10)))
			if s := codexAccepted(t, f); s != usageclient.StatusFresh {
				t.Fatalf("fixture: codex reads %q, want fresh", s)
			}
			wantCodexDiscovered(t, f)
			mark := journalMark(t, f)
			pass(t, f, haltedClaude())
			wantCodexUndiscovered(t, f, mark)
			for _, e := range journalEvents(t, f) {
				if e.Event == throttle.EvAccountUnreadable && e.Data["provider"] == provCodex {
					t.Fatalf("an episode was journalled for codex: %+v", e)
				}
			}
		})
	}
}
