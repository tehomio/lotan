package hubcmd

import (
	"time"

	"github.com/tehomio/lotan/internal/hubserver"
)

// Option is a test seam of Main: internal test wiring only. cmd/lotan-server
// passes none, so a released lotan-server runs with every default below. The
// only caller that passes one is the test-only main internal/itest/seamserver,
// which nothing under cmd/ imports. No flag, environment variable or
// configuration key sets an Option, and none may ever be added
// (supervisor-release-control, lotan-cxpa7.16).
type Option func(*options)

// options are the seams Main runs with.
type options struct {
	// now is the release control clock; nil is time.Now.
	now func() time.Time
	// releaseControlInterval is the supervisor host's release controller
	// cadence; zero keeps hubsupervisor.DefaultReleaseControlInterval.
	releaseControlInterval time.Duration
	// releaseOIDCKeys replaces the GitHub JWKS key set of the release step
	// claim route's OIDC verifier; nil keeps GitHub's.
	releaseOIDCKeys hubserver.OIDCKeySource
	// watcherTickInterval overrides the WatcherCoordinator tick cadence and
	// escalation notifier interval; zero keeps the production defaults.
	watcherTickInterval time.Duration
	// notifierAllowAddr is one loopback host:port allowed through the SSRF
	// guard on server-side notifiers (seamserver only); empty enforces full
	// SSRF blocking everywhere.
	notifierAllowAddr string
}

// WithClock makes now the clock of release control: the release
// controller's own reads (its cadence decisions, the soak floor, the soak
// baseline and samples, verify and claim timeouts, the timestamps it writes)
// and this process's start time (hubProcess.startedAt), which the soak's
// restart signal and the rollout check read. now must never go backwards,
// including across a restart of the process, or a timestamp written before
// the restart would lie in the restarted server's future.
//
// It deliberately does not reach hubserver, the dispatcher or the release
// pipeline manager: they keep real time, and so do the soak readers that
// compare against timestamps those write (the stuck-work reader's
// ExpiredLeases and the drain reader's completed leases), and the hub's log
// rate counter.
func WithClock(now func() time.Time) Option {
	return func(o *options) { o.now = now }
}

// WithReleaseControlInterval sets how often the supervisor host runs the
// release controller (hubsupervisor.Options.ReleaseControlInterval).
func WithReleaseControlInterval(d time.Duration) Option {
	return func(o *options) { o.releaseControlInterval = d }
}

// WithReleaseOIDCKeys makes keys the key source of the release step claim
// route's GitHub OIDC verifier instead of GitHub's JWKS.
func WithReleaseOIDCKeys(keys hubserver.OIDCKeySource) Option {
	return func(o *options) { o.releaseOIDCKeys = keys }
}

// WithWatcherTickInterval overrides the WatcherCoordinator tick cadence and
// escalation-notification interval (seamserver only).
func WithWatcherTickInterval(d time.Duration) Option {
	return func(o *options) { o.watcherTickInterval = d }
}

// WithNotifierAllowAddr permits server-side notifiers to dial one exact
// loopback host:port while keeping the SSRF guard active for every other
// address (seamserver only).
func WithNotifierAllowAddr(addr string) Option {
	return func(o *options) { o.notifierAllowAddr = addr }
}

func newOptions(opts []Option) options {
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// clock is the release control clock.
func (o options) clock() func() time.Time {
	if o.now != nil {
		return o.now
	}
	return time.Now
}

// releaseOIDC is the verifier of the release step claim route.
func (o options) releaseOIDC() *hubserver.GitHubOIDC {
	var keys hubserver.OIDCKeySource = &hubserver.JWKSKeySet{URL: hubserver.GitHubOIDCJWKSURL}
	if o.releaseOIDCKeys != nil {
		keys = o.releaseOIDCKeys
	}
	return &hubserver.GitHubOIDC{Keys: keys}
}
