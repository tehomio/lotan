package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
)

// usageWiring binds the user-wide usage snapshot and the per-provider
// throttle (throttle.FleetController) to the production seams. A nil
// *usageWiring is the off state (API billing mode) and every method is
// nil-safe.
//
// Roles. Once this process wins its local conductor election, prepare
// (conductor.Seams.PrepareConduct) resolves the private ~/.lotan home and
// tries the user-wide lease (internal/usagewriter). Only the lease-holding
// conductor is the writer: after ConductStart it constructs and runs the
// writer-only usage.Sampler; every other conductor is a follower that only
// reads (usage_writer.go). A spectator that never wins its local election, a one-shot tick and
// an API-mode fleet do none of this.
//
// Observation. Every pass — the writer's after each publication, a
// follower's every poll_seconds, both once at activation — resolves the two
// effective stock rotations credential-free (usage.ResolveRotations) and
// reads the published snapshot through the same validating reader
// (usage.ReadSnapshot). A generation is accepted only when its rotations are
// exactly the resolved ones (Snapshot.Match). Each usage.auth_keys routing
// key that names one of the two stock families (the provider name IS the
// family id) pools that family's members, the primary first; with
// discover_accounts off only the member labelled with the key itself. Each
// member is fresh (a fresh reading no older than the smaller of the
// snapshot's bound and stale_after_seconds), stale (a stale or aged reading:
// its sample read as of now, a window whose reset passed counting 0%) or
// absent (unavailable, or no window). Each provider's controller lane sees
// one F/A pooled observation of its own members' views (pooledFA), and the
// gauges and the readability episodes are refreshed from the same views.
//
// Failures. Unresolved rotations pool no member and discover no provider,
// keeping each provider's last proven eligibility. A missing, unsafe,
// invalid or unsupported snapshot, or a failed writer publication, keeps the
// previously accepted readings only when the rotations re-resolved to the
// identical pair, and then only as stale lower bounds; a mismatched or
// unprovable membership drops every carried reading. Nothing is repaired,
// re-timed or relabelled, and no auth store or legacy cache is read here.
//
// Discovery (providerPresent, usage_discovery.go). A listed provider other
// than the primary is undiscovered while its effective rotation is known and
// empty, or is its family's base login alone and the accepted generation
// reads that login unavailable (or has no row for it); with no accepted
// generation a base-only provider keeps its previous eligibility. An
// undiscovered provider pools no member, so it is never journalled, never
// named in the polling notice and never holds the fleet. The primary always
// pools, so a primary with no reading keeps the fail-safe hold of an
// all-absent pool.
//
// Lock order: gaugeMu, then episodeMu, never the reverse. snapMu, warnMu and
// life.mu are leaf locks: none is held while waiting, doing I/O, calling
// notify, the ledger or taking another lock.
type usageWiring struct {
	repoRoot, authFile string
	base               string // the primary provider's key (auth_keys[0])
	discover           bool
	stale, poll        time.Duration
	controller         *throttle.FleetController
	ledger             *throttle.Ledger // the unscoped ledger
	notify             func(string)

	// now is the wiring's clock (events.Utcnow by default); the observation,
	// the gauges, the episodes and the controller all read it.
	now func() time.Time
	// src is the source, role and lifecycle seams (usage_writer.go).
	src usageSeams

	snapMu   sync.Mutex                            // guards everything down to readDone; a leaf lock
	pools    []providerPool                        // one per auth_keys entry, in order (the primary first)
	readings map[memberKey]usageclient.Observation // the accepted generation's rows
	freshFor time.Duration                         // the accepted generation's fresh bound
	degraded bool                                  // the accepted rows are carried stale-only
	accepted *acceptedGeneration                   // the accepted generation, nil when none
	readDone bool                                  // a pass has completed (successfully or not)

	gaugeMu sync.Mutex // serialises refreshUsageGauges

	episodeMu    sync.Mutex         // guards openEpisodes and lastPresent; taken after gaugeMu, never before
	openEpisodes map[memberKey]bool // members with an open unreadable episode
	lastPresent  map[memberKey]bool // members present at the previous trackEpisodes

	warnMu      sync.Mutex // guards lastReadErr; a leaf lock
	lastReadErr string     // the last read error category notified, "" after a good read

	life usageLife // the role and worker lifecycle (usage_writer.go)
}

// providerPool is one auth_keys provider's pooled members.
type providerPool struct {
	key string
	// accounts is the provider's pooled member labels, in rotation order.
	accounts []string
	// present is whether the provider is eligible: the primary always is; any
	// other provider by the discovery rule (providerPresent), under which a
	// rotation that is the base login alone needs a readable accepted reading.
	// It is the provider's Discovered flag.
	present bool
}

// memberKey names one member: the provider routing key it pools under and its
// verified member label. Equal labels in two providers are two members.
type memberKey struct{ provider, account string }

// acceptedGeneration is the last snapshot generation accepted for a pair of
// rotations, kept raw (unaged) so a later failure can carry it stale-only and
// the writer can hand it to its sampler as the previous generation.
type acceptedGeneration struct {
	rotations usageclient.Rotations
	snapshot  usageclient.Snapshot
}

// pooled reports whether the pool at index i contributes accounts: the
// primary always does, any other provider only when present.
func (p providerPool) pooled(i int) bool {
	return i == 0 || p.present
}

func usageSeconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

// usageAuthKeys is the provider key list of u: AuthKeys, or the legacy single
// AuthKey when AuthKeys is empty (an unloaded config).
func usageAuthKeys(u config.Usage) []string {
	if len(u.AuthKeys) > 0 {
		return slices.Clone(u.AuthKeys)
	}
	return []string{u.AuthKey}
}

// apiModeNewLedger is throttle.NewLedger, the one constructor
// buildUsageWiring opens the usage ledger with. It is a variable ONLY as a
// test seam: an API-mode test counts its calls to prove no ledger is ever
// constructed; production code never assigns it.
var apiModeNewLedger = throttle.NewLedger

// buildUsageWiring returns nil in API billing mode ([usage] mode = "api"),
// before anything else: no provider key list, ledger, usage seam, selector or
// path is built, so the subscription usage machinery never runs. It performs
// no I/O and starts nothing: the role is decided in prepare and the first read
// happens in start, which runConduct drives through
// conductor.Seams.PrepareConduct and OnConduct (only the conductor reads). It
// builds one provider pool per auth_keys entry (order kept) and a
// throttle.FleetController over them, weighted by provider_weights. The
// controller's clock is w.now, so a test that pins w.now moves the observation
// and the controller's decisions together.
//
// Before the first pass a provider's present flag is true only with discovery
// off; with discovery on a non-primary provider is undiscovered until a pass
// discovers it (providerPresent).
func buildUsageWiring(cfg config.Config, agy *conductor.AgyUsage, notify func(string)) *usageWiring {
	if cfg.Usage.APIMode() {
		return nil
	}
	u := cfg.Usage
	keys := usageAuthKeys(u)
	ledger := apiModeNewLedger(cfg.UsageJournalPath(), nil)
	w := &usageWiring{
		repoRoot: cfg.RepoRoot, authFile: u.AuthFile, base: keys[0], discover: u.DiscoverAccounts,
		stale: max(usageSeconds(u.StaleAfterSeconds), 0), poll: usageSeconds(u.PollSeconds),
		ledger: ledger, notify: notify,
		now:          events.Utcnow,
		src:          productionUsageSeams(cfg.RepoRoot, u.AuthFile),
		openEpisodes: make(map[memberKey]bool), lastPresent: make(map[memberKey]bool),
	}
	providers := make([]throttle.FleetProvider, 0, len(keys))
	for i, k := range keys {
		w.pools = append(w.pools, providerPool{key: k, present: !u.DiscoverAccounts})
		if family, ok := agyFamilyOf(k); ok {
			providers = append(providers, agyFleetProvider(k, family, u.ProviderWeights[k], agy, func() time.Time { return w.now() }))
			continue
		}
		providers = append(providers, throttle.FleetProvider{
			Key: k, Weight: u.ProviderWeights[k],
			Observe:    func() throttle.PooledObservation { return w.observeProvider(i) },
			Discovered: func() bool { return w.discovered(i) },
		})
	}
	w.controller = throttle.NewFleetController(ledger, providers, func() time.Time { return w.now() }, notify)
	return w
}

// agyFamilyOf is the agy quota family ("gemini" or "claude") a throttle
// provider key is observed from: google-ai-ultra and agy-gemini share the
// Gemini windows, agy-claude observes the 3p windows. Any other key is a
// ~/.lotan/usage.json rotation provider.
func agyFamilyOf(key string) (string, bool) {
	switch key {
	case events.ProviderGoogleAIUltra, events.ProviderAgyGemini:
		return "gemini", true
	case events.ProviderAgyClaude:
		return "claude", true
	}
	return "", false
}

// agyFleetProvider is an agy-observed throttle provider (google-ai-ultra,
// agy-gemini or agy-claude): observed from the native agy windows of family
// (conductor.AgyUsage.ObservationForFamily) rather than a ~/.lotan/usage.json
// rotation, and discovered only once agy has read one of that family's
// windows. Each family is independent. A nil agy (Antigravity polling off) is
// never discovered, so its share moves to the other providers.
func agyFleetProvider(key, family string, weight int, agy *conductor.AgyUsage, now func() time.Time) throttle.FleetProvider {
	if agy == nil {
		return throttle.FleetProvider{Key: key, Weight: weight,
			Observe:    func() throttle.PooledObservation { return throttle.PooledObservation{} },
			Discovered: func() bool { return false }}
	}
	return throttle.FleetProvider{Key: key, Weight: weight,
		Observe:    func() throttle.PooledObservation { return agy.ObservationForFamily(family, now()) },
		Discovered: func() bool { return agy.ObservedFamily(family) }}
}

// usagePass is what one observation pass saw: the resolved rotations (or why
// they are unknown) and the snapshot read for them (or why there is none;
// errUsagePublication when the writer could not publish this pass).
type usagePass struct {
	rotations usageclient.Rotations
	rotErr    error
	snapshot  usageclient.Snapshot
	snapErr   error
}

// errUsagePublication is the in-memory failure a writer pass feeds when its
// publication failed: the disk keeps its previous generation and is not read.
var errUsagePublication = errors.New("usage: snapshot publication failed")

// read is one follower pass, synchronously: resolve the rotations, read the
// published snapshot, apply. It never samples, publishes or opens a
// credential.
func (w *usageWiring) read() {
	w.followerPass(context.Background())
}

// apply installs what a pass saw, then notifies the account set and the read
// error and refreshes the gauges and the readability episodes. The pools,
// readings and accepted generation change together under snapMu; nothing is
// waited for or notified under it. The accepted generation is settled first,
// so the pools' discovery sees this pass's readings.
func (w *usageWiring) apply(p usagePass) {
	w.snapMu.Lock()
	prev := pooledAccounts(w.pools)
	readErr := p.rotErr
	switch {
	case p.rotErr != nil:
		w.dropAcceptedLocked()
	case p.snapErr == nil && p.snapshot.Match(p.rotations) == nil:
		w.accepted = &acceptedGeneration{rotations: p.rotations, snapshot: p.snapshot}
		w.readings = readingsOf(p.snapshot)
		w.freshFor, w.degraded = p.snapshot.FreshFor, false
	case p.snapErr == nil:
		readErr = usageclient.ErrRotationMismatch
		w.dropAcceptedLocked()
	default:
		readErr = p.snapErr
		if w.accepted != nil && rotationsEqual(w.accepted.rotations, p.rotations) {
			w.degraded = true
		} else {
			w.dropAcceptedLocked()
		}
	}
	w.pools = w.poolsFor(p)
	w.readDone = true
	keys := pooledAccounts(w.pools)
	w.snapMu.Unlock()
	w.onAccounts(prev, keys)
	w.noteReadError(readErr)
	now := w.now()
	w.refreshUsageGauges(w.accountViews(now), now)
}

// dropAcceptedLocked forgets every carried reading; snapMu is held.
func (w *usageWiring) dropAcceptedLocked() {
	w.accepted, w.readings, w.degraded = nil, nil, false
}

// readingsOf is every row of s keyed by its family (the routing key that pools
// it) and member label.
func readingsOf(s usageclient.Snapshot) map[memberKey]usageclient.Observation {
	out := make(map[memberKey]usageclient.Observation)
	for _, rot := range s.Rotations {
		for _, o := range rot.Members {
			out[memberKey{provider: string(rot.Provider), account: o.Member.AccountID}] = o
		}
	}
	return out
}

// rotationFor is the rotation of the stock family the auth_keys routing key
// names, through the proven identity mapping only: the routing key of a family
// IS its stock base provider id. Any other key has no provable membership.
func rotationFor(rotations usageclient.Rotations, key string) (usageclient.Rotation, bool) {
	for _, rot := range rotations {
		if string(rot.Provider) == key {
			return rot, true
		}
	}
	return usageclient.Rotation{}, false
}

// poolsFor is every provider's pool after pass p; snapMu is held and the
// pass's accepted generation already settled. With known rotations a provider
// that names a family pools its members (the member labelled with the key
// itself only, with discovery off) and is eligible by the discovery rule
// (providerPresent). With unknown rotations, or a key naming no family, a
// provider pools nothing and keeps its eligibility.
func (w *usageWiring) poolsFor(p usagePass) []providerPool {
	out := make([]providerPool, len(w.pools))
	for i, prev := range w.pools {
		out[i] = providerPool{key: prev.key, present: prev.present}
		if p.rotErr != nil {
			continue
		}
		rot, ok := rotationFor(p.rotations, prev.key)
		if !ok {
			continue
		}
		for _, m := range rot.Members {
			if w.discover || m.AccountID == prev.key {
				out[i].accounts = append(out[i].accounts, m.AccountID)
			}
		}
		out[i].present = providerPresent(i, rot, w.accepted, w.readings, prev.present)
	}
	return out
}

// pooledAccounts is the union of the pooled providers' member labels, in
// provider order.
func pooledAccounts(pools []providerPool) []string {
	var out []string
	for i, p := range pools {
		if p.pooled(i) {
			out = append(out, p.accounts...)
		}
	}
	return out
}

// discovered is the provider at index i's present flag (its Discovered seam).
func (w *usageWiring) discovered(i int) bool {
	w.snapMu.Lock()
	defer w.snapMu.Unlock()
	return w.pools[i].present
}

// onAccounts notifies the new member set — labels only — when it differs
// from the previous one and either has more than one member, so a
// single-account fleet never prints it.
func (w *usageWiring) onAccounts(prev, keys []string) {
	if !slices.Equal(prev, keys) && (len(prev) > 1 || len(keys) > 1) {
		w.say(fmt.Sprintf("usage throttle: polling %d subscription account(s): %s", len(keys), strings.Join(keys, ", ")))
	}
}

// usageReadPrefix starts every read-error notice.
const usageReadPrefix = "usage throttle: cannot read the usage snapshot: "

// usageReadCategory is err's fixed, bounded description: never a path, a
// provider response, an auth error or file content.
func usageReadCategory(err error) string {
	switch {
	case errors.Is(err, usageclient.ErrRotationUnresolved):
		return "the effective subscription rotations are unresolved"
	case errors.Is(err, usageclient.ErrRotationMismatch):
		return "its rotations do not match the effective subscription rotations"
	case errors.Is(err, errUsagePublication):
		return "the designated writer could not publish it"
	case errors.Is(err, usageclient.ErrSnapshotMissing):
		return "it is missing"
	case errors.Is(err, usageclient.ErrSnapshotUnsafe):
		return "its location is unsafe"
	case errors.Is(err, usageclient.ErrSnapshotVersion):
		return "its version is unsupported"
	case errors.Is(err, usageclient.ErrSnapshotInvalid):
		return "it is invalid"
	default:
		return "it could not be read"
	}
}

// noteReadError notifies err's category unless it is the one last notified;
// a good pass (nil err) re-arms the notice.
func (w *usageWiring) noteReadError(err error) {
	msg := ""
	if err != nil {
		msg = usageReadCategory(err)
	}
	w.warnMu.Lock()
	repeat := msg == w.lastReadErr
	w.lastReadErr = msg
	w.warnMu.Unlock()
	if err != nil && !repeat {
		w.say(usageReadPrefix + msg)
	}
}

// accountViews is one view per pooled member, in provider then rotation
// order, at now. Each view carries the provider it pools under.
func (w *usageWiring) accountViews(now time.Time) []accountView {
	w.snapMu.Lock()
	defer w.snapMu.Unlock()
	var views []accountView
	for i, p := range w.pools {
		if !p.pooled(i) {
			continue
		}
		for _, k := range p.accounts {
			views = append(views, w.viewLocked(p.key, k, now))
		}
	}
	return views
}

// viewLocked classifies member k of provider at now; snapMu is held. A row
// declared unavailable, or with no window, is absent. A fresh row stays fresh
// while its sample is no older than the smaller of the generation's bound and
// stale_after_seconds and the generation is not carried; otherwise it is
// stale, read as of now (Sample.CarriedAt). The source's status and times are
// used as published: nothing is promoted.
func (w *usageWiring) viewLocked(provider, k string, now time.Time) accountView {
	o, ok := w.readings[memberKey{provider: provider, account: k}]
	if !ok || o.Status == usageclient.StatusUnavailable || o.Sample == nil ||
		(!o.Sample.FiveHour.Present && !o.Sample.SevenDay.Present) {
		return accountView{key: k, provider: provider, state: stateAbsent}
	}
	bound := min(w.freshFor, w.stale)
	if o.Status == usageclient.StatusFresh && !w.degraded && now.Sub(o.Sample.ObservedAt) <= bound {
		return accountView{key: k, provider: provider, state: stateFresh, sample: *o.Sample}
	}
	return accountView{key: k, provider: provider, state: stateStale, sample: o.Sample.CarriedAt(now)}
}

// providerViews is the subset of views pooling under provider, in order.
func providerViews(views []accountView, provider string) []accountView {
	var out []accountView
	for _, v := range views {
		if v.provider == provider {
			out = append(out, v)
		}
	}
	return out
}

// readKnown reports whether a pass has completed.
func (w *usageWiring) readKnown() bool {
	w.snapMu.Lock()
	defer w.snapMu.Unlock()
	return w.readDone
}

// pooledFA is the F/A pooled observation of views at now. Before any read
// (known false) it is {Known: false}, which keeps the persisted state. F is
// the minimum effective usage over the fresh views and A over every view with
// a reading (fresh as-is, stale as its lower bound); each reset is the
// earliest binding reset (earliestBindingWindow) over the same accounts at
// the threshold of its minimum. Detected is false only when every account is
// absent. freshKey and anyKey name the accounts holding each minimum; anyOK
// is false when no account has a reading.
func pooledFA(views []accountView, now time.Time, known bool) (obs throttle.PooledObservation, freshKey, anyKey string, anyOK bool) {
	if !known {
		return throttle.PooledObservation{Known: false}, "", "", false
	}
	var fresh, anySet []keyedSample
	for _, v := range views {
		switch v.state {
		case stateFresh:
			fresh = append(fresh, keyedSample{key: v.key, sample: v.sample})
			anySet = append(anySet, keyedSample{key: v.key, sample: v.sample})
		case stateStale:
			anySet = append(anySet, keyedSample{key: v.key, sample: v.sample})
		}
	}
	obs = throttle.PooledObservation{Known: true, At: now}
	anyPct, anyIdx, ok := leastUsedSample(anySet)
	if !ok {
		return obs, "", "", false
	}
	anyBind := earliestBindingWindow(anySet, throttle.BindingThreshold(anyPct))
	obs.Detected = true
	obs.AnyPct, obs.AnyReset, obs.AnyNominal = anyPct, anyBind.ResetsAt, anyBind.NominalReset
	anyKey = anySet[anyIdx].key
	if freshPct, freshIdx, ok := leastUsedSample(fresh); ok {
		freshBind := earliestBindingWindow(fresh, throttle.BindingThreshold(freshPct))
		obs.Fresh = true
		obs.FreshPct, obs.FreshReset, obs.FreshNominal = freshPct, freshBind.ResetsAt, freshBind.NominalReset
		freshKey = fresh[freshIdx].key
	}
	return obs, freshKey, anyKey, true
}

// observeProvider is provider i's observation source: the pooled F/A
// observation of that provider's current readings only, at w.now().
func (w *usageWiring) observeProvider(i int) throttle.PooledObservation {
	now := w.now()
	w.snapMu.Lock()
	key := w.pools[i].key
	w.snapMu.Unlock()
	obs, _, _, _ := pooledFA(providerViews(w.accountViews(now), key), now, w.readKnown())
	return obs
}

// observe is the primary provider's observation (observeProvider(0)); for a
// single-key config it is the whole pool's.
func (w *usageWiring) observe() throttle.PooledObservation {
	return w.observeProvider(0)
}

// providerLedger is the ledger scoped to provider (its legacy records the
// primary's); "" is the unscoped ledger.
func (w *usageWiring) providerLedger(provider string) *throttle.Ledger {
	if provider == "" {
		return w.ledger
	}
	return w.ledger.For(provider, w.base)
}

// say notifies msg when a notifier is set.
func (w *usageWiring) say(msg string) {
	if w.notify != nil {
		w.notify(msg)
	}
}

// refreshUsageGauges publishes from views at now: the
// lotan.subscription.usage_ratio series (seriesFromViews per provider, each
// provider's pool series following the account whose reading sets its
// level), the per-account state gauge (accountStates), and the readability
// episodes (trackEpisodes).
//
// A provider's level-setting account mirrors throttle.AdvancePooled: the
// fresh minimum when it is at or below the provider's current level (its
// scoped ledger's level, halted when halted), otherwise the any-reading
// minimum; an unreadable ledger takes the any-reading minimum.
func (w *usageWiring) refreshUsageGauges(views []accountView, now time.Time) {
	w.gaugeMu.Lock()
	defer w.gaugeMu.Unlock()
	var series []sessiontrace.UsageSeries
	for _, provider := range viewProviders(views) {
		pv := providerViews(views, provider)
		obs, freshKey, anyKey, anyOK := pooledFA(pv, now, true)
		poolKey := anyKey
		if obs.Fresh {
			if st, err := w.providerLedger(provider).Load(); err == nil {
				cur := st.Level
				if st.Halted {
					cur = throttle.LevelHalted
				}
				if throttle.LevelOf(obs.FreshPct) <= cur {
					poolKey = freshKey
				}
			}
		}
		series = append(series, seriesFromViews(pv, poolKey, anyOK)...)
	}
	live := scheduler.SharedLive(telemetry.Current())
	live.SetUsageSeries(series)
	live.SetAccountStates(accountStates(views))
	w.trackEpisodes(views, now)
}

// viewProviders is the distinct providers of views, in first-seen order.
func viewProviders(views []accountView) []string {
	var out []string
	for _, v := range views {
		if !slices.Contains(out, v.provider) {
			out = append(out, v.provider)
		}
	}
	return out
}

// sampleObservation turns a usable sample into a detected observation: the
// effective (maximum) percentage, and as ResetAt the binding reset: the latest
// reset among the windows at or above throttle.BindingThreshold, flagged
// nominal when that window's resets_at was missing or unparsable. ok is false
// when neither window is present. poolObservation of one sample equals it.
func sampleObservation(s usageclient.Sample) (throttle.Observation, bool) {
	pct, _, ok := s.Effective()
	if !ok {
		return throttle.Observation{}, false
	}
	bind, _ := s.BindingWindow(throttle.BindingThreshold(pct))
	return throttle.Observation{Known: true, Detected: true, Pct: pct, ResetAt: bind.ResetsAt,
		NominalReset: bind.NominalReset, At: s.ObservedAt}, true
}

// beadPriorityWith reads a bead's live priority through `bd show`, run by
// runner in cwd; a nil runner is the real process runner.
func beadPriorityWith(runner process.Runner, cwd string) func(string) (int, bool) {
	cli := beads.NewCLI(runner, cwd)
	return func(id string) (int, bool) {
		record, err := cli.Show(id)
		if err != nil {
			return 0, false
		}
		if record.Priority == nil {
			return 0, false
		}
		return *record.Priority, true
	}
}

// applyUsageWiring layers the throttle (the wiring's FleetController) onto
// seams built by seamsFor. It is a no-op for a nil wiring (Seams.Throttle
// stays nil: byte-identical behaviour). The scheduler's HandoffLedger, the
// unscoped ledger, is attached to every scheduler the maker builds. Neither a nil wiring nor a nil controller ever boxes a
// typed nil into the Seams.Throttle interface.
func applyUsageWiring(seams *conductor.Seams, cfg config.Config, w *usageWiring) {
	if w == nil {
		return
	}
	if w.controller != nil {
		seams.Throttle = w.controller
	}
	seams.BeadPriority = beadPriorityWith(nil, cfg.RepoRoot)
	seams.HandoffGraceSeconds = cfg.Usage.HandoffGraceSeconds
	inner := seams.MakeScheduler
	if inner == nil {
		return
	}
	var handoffs scheduler.HandoffLedger = w.ledger
	seams.MakeScheduler = func(c config.Config, probe func() *pressure.Snapshot,
		scope scheduler.ScopeMemoryFunc,
	) (conductor.Fleet, error) {
		fleet, err := inner(c, probe, scope)
		if err != nil {
			return nil, err
		}
		if sf, ok := fleet.(conductor.SchedulerFleet); ok && sf.Scheduler != nil {
			sf.Handoffs = handoffs
		}
		return fleet, nil
	}
}
