package main

import (
	usageclient "github.com/tehomio/lotan/internal/usage"
)

// keyedSample is one subscription account's usable sample, named by the
// account's auth-store key.
type keyedSample struct {
	key    string
	sample usageclient.Sample
}

// leastUsedSample is the minimum effective percentage over samples and the
// first index holding it; ok is false when no sample has a present window.
//
// THE MIN RULE: the pool's usage is the minimum effective percentage over the
// accounts, because the harness fails over to the least-used account, so the
// fleet can keep working until every account is spent.
func leastUsedSample(samples []keyedSample) (pct float64, selected int, ok bool) {
	for i, ks := range samples {
		p, _, present := ks.sample.Effective()
		if present && (!ok || p < pct) {
			pct, selected, ok = p, i, true
		}
	}
	return pct, selected, ok
}

// earliestBindingWindow is, over every sample's BindingWindow(th), the window
// with the earliest ResetsAt; on equal resets a provider-stamped reset wins
// over a nominal one, then the lower index (the strict comparisons keep the
// earlier pick on a full tie).
//
// THE RESET RULE: with th = throttle.BindingThreshold(pct), each account has
// at least one window at or above th, and its BindingWindow(th) is when that
// account falls below th. The pool falls below th when ANY account does, so
// the earliest of those resets is the pool's.
func earliestBindingWindow(samples []keyedSample, th float64) usageclient.Window {
	var chosen usageclient.Window
	found := false
	for _, ks := range samples {
		w, present := ks.sample.BindingWindow(th)
		if !present {
			continue
		}
		if !found || w.ResetsAt.Before(chosen.ResetsAt) ||
			(w.ResetsAt.Equal(chosen.ResetsAt) && chosen.NominalReset && !w.NominalReset) {
			chosen, found = w, true
		}
	}
	return chosen
}

// accountState is one pooled account's state for a read: the account_state
// contract tokens fresh (reading no older than stale_after_seconds), stale and
// absent (stateStale and stateAbsent are declared in usage_series.go).
type accountState string

const stateFresh accountState = "fresh"

// accountView is one account's classification. sample is meaningful for fresh
// and stale views (a stale view's sample is its CarriedAt copy). provider is
// the auth_keys entry the account pools under ("" when unknown).
type accountView struct {
	key      string
	provider string
	state    accountState
	sample   usageclient.Sample
}
