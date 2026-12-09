package main

import (
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/events"
)

// Unreadable-account episode tracking for usageWiring. The fields it guards
// (episodeMu, openEpisodes, lastPresent) live on usageWiring. A member is its
// provider plus its label (memberKey), so equal labels in two providers keep
// separate in-memory episodes; each is journalled on its own provider's
// scoped ledger.

// episodeEffect is the notice's description of what an account in state s
// means for the pool; "" for fresh, which never opens an episode.
func episodeEffect(s accountState) string {
	switch s {
	case stateStale:
		return "its last reading counts as a lower bound"
	case stateAbsent:
		return "it has no reading"
	default:
		return ""
	}
}

// trackEpisodes journals and announces unreadable-account episodes for the
// views of the read at at. It runs under episodeMu throughout (taken after
// gaugeMu by the caller's refresh).
//
// Each account's records go through its provider's scoped ledger
// (providerLedger). An account that newly appears in the views (every account
// on the first call, and one rejoining after it left) has its episode marked
// open when the ledger still holds one, so its next fresh reading closes it and its next
// episode after that notifies (a Load error seeds nothing). An account no
// longer in the views loses its mark without an event. A stale or absent
// account with no open episode opens one: one RecordAccountUnreadable (kind
// "stale" or "absent") dated at at and, when the ledger opened it (or could
// not journal it), one notice. A fresh account with an open episode closes it
// silently. A change between stale and absent while open emits nothing.
func (w *usageWiring) trackEpisodes(views []accountView, at time.Time) {
	w.episodeMu.Lock()
	defer w.episodeMu.Unlock()
	present := make(map[memberKey]bool, len(views))
	for _, v := range views {
		present[v.member()] = true
	}
	w.seedJoinedEpisodes(views)
	w.lastPresent = present
	w.pruneDeparted(present)
	for _, v := range views {
		switch {
		case v.state != stateFresh && !w.openEpisodes[v.member()]:
			w.openEpisode(v, at)
		case v.state == stateFresh && w.openEpisodes[v.member()]:
			w.closeEpisode(v)
		}
	}
}

// seedJoinedEpisodes marks open the episode of every account in views absent
// from lastPresent (new or rejoining) that its provider's scoped ledger still
// holds one for; a Load error seeds nothing for that provider. Called with
// episodeMu held (under gaugeMu), before lastPresent is replaced.
func (w *usageWiring) seedJoinedEpisodes(views []accountView) {
	joined := map[string][]string{}
	var providers []string
	for _, v := range views {
		if w.lastPresent[v.member()] {
			continue
		}
		if _, seen := joined[v.provider]; !seen {
			providers = append(providers, v.provider)
		}
		joined[v.provider] = append(joined[v.provider], v.key)
	}
	for _, p := range providers {
		st, err := w.providerLedger(p).Load()
		if err != nil {
			continue
		}
		for _, k := range joined[p] {
			if _, open := st.Unreadable[k]; open {
				w.openEpisodes[memberKey{provider: p, account: k}] = true
			}
		}
	}
}

// pruneDeparted drops the open-episode marks of accounts not in present,
// without an event. Called with episodeMu held (under gaugeMu).
func (w *usageWiring) pruneDeparted(present map[memberKey]bool) {
	for k := range w.openEpisodes {
		if !present[k] {
			delete(w.openEpisodes, k)
		}
	}
}

// openEpisode journals v's unreadable episode (RecordAccountUnreadable on v's
// provider's scoped ledger, kind v.state, dated since), marks it open and notices it when the ledger opened
// it or could not journal it. Called with episodeMu held (under gaugeMu).
func (w *usageWiring) openEpisode(v accountView, since time.Time) {
	opened, err := w.providerLedger(v.provider).RecordAccountUnreadable(v.key, string(v.state), since)
	w.openEpisodes[v.member()] = true
	w.sayJournalError(v.key, err)
	if opened || err != nil {
		w.say(fmt.Sprintf("usage throttle: subscription account %s unreadable since %s (%s); %s",
			v.key, events.FormatTS(since), v.state, episodeEffect(v.state)))
	}
}

// closeEpisode journals v's recovery (RecordAccountReadable on v's provider's
// scoped ledger) and clears its mark, silently apart from a journal error.
// Called with episodeMu held (under gaugeMu).
func (w *usageWiring) closeEpisode(v accountView) {
	_, err := w.providerLedger(v.provider).RecordAccountReadable(v.key)
	w.sayJournalError(v.key, err)
	delete(w.openEpisodes, v.member())
}

// sayJournalError notifies that account's episode state could not be
// journalled; a nil err says nothing.
func (w *usageWiring) sayJournalError(account string, err error) {
	if err != nil {
		w.say(fmt.Sprintf("usage throttle: cannot journal account %s state: %v", account, err))
	}
}

// member is the view's provider-qualified identity: its provider routing key
// and its verified member label.
func (v accountView) member() memberKey {
	return memberKey{provider: v.provider, account: v.key}
}
