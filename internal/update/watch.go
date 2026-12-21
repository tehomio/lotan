package update

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/term"
)

// WatchInterval is how often a running loop looks for a newer release.
const WatchInterval = time.Hour

// ReleaseWatch is the file-watch leg of reload: once per
// WatchInterval it calls Apply (the same primitive as `lotan update`) and
// then polls the wrapped source, whose binary fingerprint has by then changed
// if a swap happened, so the existing SourceWatch performs the restart. It
// rides [reload] enabled / --no-reload; the caller must not build one for a
// dev build (WatchEligible) or a nil source. It never returns Restart or
// Refused itself and never journals; outcomes go to notify, once per change.
//
// Once per process image, on the first Poll where this process neither
// swapped the binary nor is about to restart, it also reconciles each of
// req.Targets in-process from THIS binary's payload (install.Reconcile) —
// but only a scope whose reconcile record (see RecordDir) names no release,
// or one older than req.Current; it then records req.Current. Only the
// process that swaps runs Apply's child reconcile, so without this a loop
// restarted by someone else's swap (another repo's `lotan update`, another
// loop) would never bring its own targets up to date, and a post-swap child
// that did not complete (it recorded nothing) would never be retried. A child
// that refused assets did record the new release, so this skips it: the
// refused paths wait for the operator. The record makes it a no-op on every
// other start: a config-only re-exec or a plain restart of the same release
// finds its own version recorded and leaves local edits alone, and an older
// image finds a newer version recorded and skips (this start reconcile never
// downgrades; an explicit `lotan update --assets-only` always writes its
// own payload). A dev-build image never reconciles here. Notify hears about
// it only when something was written or refused, or the reconcile failed.
type ReleaseWatch struct {
	source    reload.Poller
	req       Request
	notify    func(string)
	interval  time.Duration
	now       func() time.Time
	apply     func(Request) (Result, error)
	readHold  func() (RollbackHold, bool, error)
	entries   func(install.Target) ([]archive.Entry, error)
	reconcile func(install.Target, []archive.Entry) (install.ReconcileReport, error)
	publish   func(PublishRequest) (PublishResult, error)
	next      time.Time
	last      string
	pending   bool      // this process image has not reconciled its targets yet
	retryAt   time.Time // a repo publish kept on a local branch is retried from here
}

// NewReleaseWatch wraps source. notify may be nil.
func NewReleaseWatch(source reload.Poller, req Request, notify func(string)) *ReleaseWatch {
	return &ReleaseWatch{source: source, req: req, notify: notify,
		interval: WatchInterval, now: time.Now, apply: Apply, readHold: ReadHold,
		entries: install.ExpectedEntries, reconcile: install.Reconcile, publish: PublishRepoAssets, pending: true}
}

// Request is the current update request (Current advances after a swap).
func (w *ReleaseWatch) Request() Request { return w.req }

// Poll implements reload.Poller.
func (w *ReleaseWatch) Poll() reload.Decision {
	now := w.now()
	if !now.Before(w.next) {
		w.next = now.Add(w.interval)
		w.check()
	}
	var d reload.Decision
	if w.source != nil {
		d = w.source.Poll()
	}
	if w.pending && !d.Restart && !now.Before(w.retryAt) {
		w.pending = false
		if w.reconcileOwn() {
			// A repo publish was kept on a local branch and not recorded:
			// retry it (the recorded targets skip) at the next check.
			w.pending, w.retryAt = true, now.Add(w.interval)
		}
	}
	return d
}

// reconcileOwn brings every target that is behind this image's release up
// to it, notifying only about a target where something was written or
// refused, or that failed. A repo-scope target in a git checkout is
// published (PublishRepoAssets) rather than reconciled in place; retry
// reports a publish left on a local branch, which recorded nothing.
func (w *ReleaseWatch) reconcileOwn() (retry bool) {
	cur, err := ParseVersion(w.req.Current)
	if err != nil {
		return false // a dev build neither compares nor records
	}
	entries := memoEntries(w.entries)
	runner := w.req.Runner
	if runner == nil {
		runner = process.Default
	}
	for _, t := range w.req.Targets {
		if t.Scope == install.ScopeRepo {
			if _, git := gitCheckout(runner, t.Root); git {
				retry = w.publishOwn(t, cur, runner) || retry
				continue
			}
		}
		rep, ran, err := reconcileIfBehind(t, cur, func() ([]archive.Entry, error) { return entries(t) }, w.reconcile)
		if err != nil {
			w.emit(fmt.Sprintf("release watch: reconciling installed agent assets in %s scope (%s) from lotan %s failed: %v",
				t.Scope, t.Root, w.req.Current, err))
			continue
		}
		if ran && (len(rep.Written) > 0 || len(rep.Removed) > 0 || len(rep.Refused) > 0) {
			w.emit(reconcileNote(t, w.req.Current, rep))
		}
	}
	return retry
}

// publishOwn publishes t's assets when t's record is behind cur, and reports
// whether the publish was kept on a local branch or not published (so
// nothing was recorded).
func (w *ReleaseWatch) publishOwn(t install.Target, cur Version, runner process.Runner) bool {
	fail := func(err error) {
		w.emit(fmt.Sprintf("release watch: publishing installed agent assets in %s scope (%s) from lotan %s failed: %v",
			t.Scope, t.Root, w.req.Current, err))
	}
	behind, err := recordBehind(t, cur)
	if err != nil {
		fail(err)
		return false
	}
	if !behind {
		return false
	}
	res, err := w.publish(PublishRequest{Target: t, Version: w.req.Current, Runner: runner})
	if err != nil {
		fail(err)
		return false
	}
	rep := res.Reconcile
	switch {
	case res.PRURL != "":
		msg := fmt.Sprintf("release watch: published agent asset update for %s scope (%s) from lotan %s as %s (branch %s",
			t.Scope, t.Root, w.req.Current, res.PRURL, res.Branch)
		if res.AutoMerge {
			msg += ", auto-merge requested)"
		} else {
			msg += ")"
		}
		if res.Warning != "" {
			msg += ": " + res.Warning
		}
		w.emit(msg)
	case res.Fallback == FallbackLocalBranch || res.Fallback == FallbackNotPublished:
		w.emit(fmt.Sprintf("release watch: agent asset update for %s scope (%s) from lotan %s not published: %s",
			t.Scope, t.Root, w.req.Current, res.Warning))
	case len(rep.Written) > 0 || len(rep.Removed) > 0 || len(rep.Refused) > 0:
		w.emit(reconcileNote(t, w.req.Current, rep))
	}
	return !res.Published()
}

// memoEntries loads each target's entries at most once, and only when it
// needs them. Repo roots may carry distinct overlays and tier overrides.
func memoEntries(load func(install.Target) ([]archive.Entry, error)) func(install.Target) ([]archive.Entry, error) {
	type result struct {
		es  []archive.Entry
		err error
	}
	done := map[install.Target]result{}
	return func(t install.Target) ([]archive.Entry, error) {
		r, ok := done[t]
		if !ok {
			r.es, r.err = load(t)
			done[t] = r
		}
		return r.es, r.err
	}
}

func reconcileNote(t install.Target, current string, rep install.ReconcileReport) string {
	msg := fmt.Sprintf("release watch: reconciled installed agent assets in %s scope (%s) from lotan %s: %d written, %d refused",
		t.Scope, t.Root, current, len(rep.Written), len(rep.Refused))
	if len(rep.Removed) != 0 {
		msg += fmt.Sprintf(", %d retired overlay formulas removed", len(rep.Removed))
	}
	var refused []string
	for _, r := range rep.Refused {
		refused = append(refused, fmt.Sprintf("%s (%s)", r.Path, r.Reason))
	}
	if len(refused) > 0 {
		msg += ": " + strings.Join(refused, "; ")
	}
	return msg
}

func (w *ReleaseWatch) check() {
	if w.readHold != nil {
		if hold, hasHold, herr := w.readHold(); herr != nil {
			w.say(fmt.Sprintf("release watch: staying on lotan %s: read rollback hold: %v", w.req.Current, herr))
			return
		} else if hasHold && hold.FailedRollback {
			w.say(fmt.Sprintf("release watch: staying on lotan %s: %v: previous host rollback failed (blocked %s, snapshot %s); manual recovery and clear-hold required",
				w.req.Current, ErrRollbackHold, hold.BlockedVersion, hold.SnapshotID))
			return
		}
	}
	res, err := w.apply(w.req)
	var msg string
	switch {
	case err != nil:
		msg = fmt.Sprintf("release watch: staying on lotan %s: %v", w.req.Current, err)
	case res.RolledBack:
		msg = fmt.Sprintf("release watch: staying on lotan %s: upgrade to %s was rolled back (snapshot %s)",
			w.req.Current, res.To, res.SnapshotID)
	case res.Swapped && res.AssetsOK():
		w.pending = false // the new binary reconciled; this image's payload is now stale
		w.req.Current = res.To
		msg = fmt.Sprintf("release watch: swapped lotan %s -> %s at %s%s; restarting into it at this service boundary",
			res.From, res.To, res.Exe, serverNote(res))
	case res.Swapped:
		// This image's payload is stale either way. A hard-failed child wrote
		// no record, so the restarted image's start reconcile retries it; a
		// child that refused assets recorded the new release, so nothing
		// retries those automatically.
		w.pending = false
		w.req.Current = res.To
		msg = fmt.Sprintf("release watch: swapped lotan %s -> %s at %s%s, but reconciling installed assets failed (%s)%s",
			res.From, res.To, res.Exe, serverNote(res), failureSummary(res), failureAdvice(res))
	default:
		w.last = ""
		return
	}
	w.say(msg)
}

// serverNote names the hub server and any sibling a swap installed beside
// the binary.
func serverNote(res Result) string {
	note := " (the release has no hub server)"
	if res.Server != "" {
		note = " and " + filepath.Base(res.Server) + " at " + res.Server
	}
	for _, s := range res.Siblings {
		note += ", " + filepath.Base(s) + " at " + s
	}
	return note
}

// say notifies a check outcome unless it repeats the last one.
func (w *ReleaseWatch) say(msg string) {
	if msg == w.last {
		return
	}
	w.last = msg
	w.emit(msg)
}

// emit notifies msg terminal-scrubbed: it can carry a child's stderr or a
// path from disk. The once-per-image reconcile outcomes go straight here, so
// they do not disturb the check's de-duplication.
func (w *ReleaseWatch) emit(msg string) {
	if w.notify != nil {
		w.notify(term.ScrubTerminalText(msg))
	}
}

// failureAdvice says what happens next for the failed children: a refusal
// (ExitRefused) is recorded as reconciled, so only the operator brings those
// paths current; any other failure recorded nothing, so the restarted loop
// retries it.
func failureAdvice(res Result) string {
	var refused, hard bool
	for _, a := range res.Assets {
		switch a.ExitCode {
		case 0:
		case ExitRefused:
			refused = true
		default:
			hard = true
		}
	}
	var advice string
	if refused {
		advice += "; refused assets stay as they are until the obstruction is removed and `lotan update --assets-only` is run (the new release is recorded as reconciled, so nothing retries them automatically)"
	}
	if hard {
		advice += "; for a reconcile that did not complete, if the binary watch accepts the new binary, the restarted loop retries it, otherwise run `lotan update --assets-only`"
	}
	return advice
}

func failureSummary(res Result) string {
	var parts []string
	for _, a := range res.Assets {
		if a.ExitCode == 0 {
			continue
		}
		line := ""
		for _, l := range strings.Split(a.Stderr, "\n") {
			if s := strings.TrimSpace(l); s != "" {
				line = s
			}
		}
		parts = append(parts, fmt.Sprintf("%s: exit %d: %s", a.Target.Scope, a.ExitCode, line))
	}
	return strings.Join(parts, "; ")
}
