package cli

import (
	"bytes"
	"context"
	"fmt"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/zellij"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const wiringToken = "tok_WIRING_SECRET_9f3a"

// TestMain disables the production wiring seam for the rest of the package:
// the default [usage] mode is subscription, so without this every existing test
// that reaches runConduct would resolve a usage role and read the snapshot
// under the user's home. Tests here opt back in through useRealUsageWiring or
// useCountingUsageWiring.
//
// It also points XDG_STATE_HOME at a temp dir, so no test that runs a
// release-version reconcile writes a record into the real user state dir.
// XDG_CONFIG_HOME is pointed at a temp dir too, so no test that reaches
// telemetry.Install reads the real user OTLP config file and exports to its
// endpoint.
//
// HOME is pointed at a temp dir as well, so a test that reaches
// init/update/release-watch without its own t.Setenv("HOME", ...) writes the
// harness bundle under that dir, never into the developer's real ~/.pi/agent.
// The go tool's GOPATH and GOCACHE default from HOME, so they are pinned to
// their real values first: the tests that `go build` the binary keep the warm
// module and build caches instead of downloading into the temp HOME.
func TestMain(m *testing.M) {
	// Hundreds of tests here run `init`/`update`, each installing the whole
	// payload with two fsyncs per file (~28k fsyncs per run, measured). On a
	// CI runner with slow fsync that alone pushed this package past go test's
	// 10m timeout (tevel-540x7j.19). Nothing here pins durability; that is
	// internal/install's and internal/fspath's, whose tests keep real fsync.
	// Set before runAsCLIChild so a re-executed CLI child skips them too.
	install.SkipFsyncForTests()
	// Scrub an ambient LOTAN_QA_PROBE so `go test ./internal/cli` can run
	// inside a QA probe without tripping the mutating-command guard, unless
	// this process is the explicit QA probe CLI helper subprocess.
	if os.Getenv("QA_PROBE_CLI_HELPER") != "1" {
		_ = os.Unsetenv(envQAProbe)
	}
	if code, ok := runAsCLIChild(); ok {
		os.Exit(code)
	}
	if code, ok := runAsFakeWorkerACPChild(); ok {
		os.Exit(code)
	}
	usageWiringFor = func(config.Config, *conductor.AgyUsage, func(string)) *usageWiring { return nil }
	// No test reaches a real hub or launches shachar-server unless it asks to.
	hubClientFor = func(config.Config, *scheduler.HubWorker, *fleetFollow, func(string)) func() { return func() {} }
	// Nor does any test see the hub role in the conductor's seams unless it
	// asks to: the usage-seam assertions are about the usage wiring alone.
	hubRoleFor = func(*conductor.Seams, config.Config, *scheduler.HubWorker, *fleetFollow, func(string)) func() {
		return func() {}
	}
	state, err := os.MkdirTemp("", "shachar-cmd-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = os.Setenv("XDG_STATE_HOME", state)
	config, err := os.MkdirTemp("", "shachar-cmd-config-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = os.Setenv("XDG_CONFIG_HOME", config)
	pinGoToolDirs()
	home, err := os.MkdirTemp("", "shachar-cmd-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = os.Setenv("HOME", home)
	// An ambient pi override would send every init/update/release-watch
	// harness write into the real pi agent dir.
	_ = os.Setenv("PI_CODING_AGENT_DIR", "")
	// Scrub an ambient LOTAN_RUN so tests running inside a worker pane do not
	// pick up the pane's live bead id and reach out to the real tracker.
	_ = os.Unsetenv("LOTAN_RUN")
	// An ambient HERDR_ENV would auto-detect herdr in every process-env test,
	// and a live HERDR_SOCKET_PATH would let one reach the real multiplexer.
	// Scrub every HERDR_* and HC_* (herdr-core) variable and point the socket at a path that cannot
	// exist (mirrors internal/herdr/main_test.go).
	for _, kv := range os.Environ() {
		if key, _, _ := strings.Cut(kv, "="); strings.HasPrefix(key, "HERDR_") || strings.HasPrefix(key, "HC_") || key == "LOTAN_HERDR_SPACE" {
			_ = os.Unsetenv(key)
		}
	}
	herdrDir, err := os.MkdirTemp("", "shachar-cmd-herdr-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	_ = os.Setenv("HERDR_SOCKET_PATH", filepath.Join(herdrDir, "absent", "herdr.sock"))
	zellijRunner = unscriptedZellijRunner{}
	// No skill eval test publishes to or reads from the host repository's
	// evidence store (its git common dir) unless it asks to.
	evalEvidenceStore = func(string, bool) string { return "" }
	code := m.Run()
	removeLotanBinary()
	_ = os.RemoveAll(state)
	_ = os.RemoveAll(config)
	_ = os.RemoveAll(home)
	_ = os.RemoveAll(herdrDir)
	os.Exit(code)
}

// pinGoToolDirs sets GOPATH and GOCACHE to the values the go tool would
// derive from the real HOME, when they are not already set, so swapping HOME
// does not move them. It runs before HOME is swapped. A directory it cannot
// derive is left unset: the go tool would fail to derive it too.
func pinGoToolDirs() {
	if os.Getenv("GOPATH") == "" {
		if realHome, err := os.UserHomeDir(); err == nil {
			_ = os.Setenv("GOPATH", filepath.Join(realHome, "go"))
		}
	}
	if os.Getenv("GOCACHE") == "" {
		if cache, err := os.UserCacheDir(); err == nil {
			_ = os.Setenv("GOCACHE", filepath.Join(cache, "go-build"))
		}
	}
}

// TestMain's HOME swap is what keeps an unisolated harness write out of the
// real pi agent dir: the resolved harness directories sit under the temp HOME.
func TestMainIsolatesHome(t *testing.T) {
	home := os.Getenv("HOME")
	if !filepath.IsAbs(home) || !strings.Contains(filepath.Base(home), "shachar-cmd-home-") {
		t.Fatalf("HOME = %q, want TestMain's temp dir", home)
	}
	tg, err := install.Resolve(true, "")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	wantPi := filepath.Join(resolved, ".pi", "agent")
	wantRoot := filepath.Join(resolved, ".lotan", "user-assets")
	if tg.Root != wantRoot || tg.Harness.Pi != wantPi {
		t.Fatalf("Resolve(user) = root %q pi %q, want root %q pi %q", tg.Root, tg.Harness.Pi, wantRoot, wantPi)
	}
}

func TestMainIsolatesUserOTLPConfig(t *testing.T) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(xdg) {
		t.Fatalf("XDG_CONFIG_HOME = %q, want an absolute temp dir", xdg)
	}
	got := telemetry.OTLPFilePath(os.Getenv)
	if !strings.HasPrefix(got, xdg+string(filepath.Separator)) {
		t.Fatalf("OTLPFilePath = %q, want under %q", got, xdg)
	}
	if home, err := os.UserHomeDir(); err == nil {
		userConfig := filepath.Join(home, ".config") + string(filepath.Separator)
		if strings.HasPrefix(got, userConfig) {
			t.Fatalf("OTLPFilePath = %q is under the real config dir %q", got, userConfig)
		}
	}
}

func wiringAuthFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	body := fmt.Sprintf(`{"anthropic":{"type":"oauth","access":%q,"refresh":"r","expires":4102444800000}}`, wiringToken)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// usageHome points HOME at a fresh private home (0755, a 0700 ~/.lotan) for
// t and returns the canonical ~/.lotan, where the snapshot and the lease live.
func usageHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, ".lotan")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

// wiringConfig is a subscription-mode [usage] config whose auth store (wiringAuthFile)
// sits alone in a temp dir; the snapshot home is the test's own (usageHome).
func wiringConfig(t *testing.T, stale float64) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.DefaultConfig(root)
	cfg.StateDir = filepath.Join(root, ".scheduler")
	cfg.Usage.Mode = config.UsageModeSubscription
	cfg.Usage.AuthKey = usageclient.DefaultAuthKey
	cfg.Usage.AuthFile = wiringAuthFile(t)
	cfg.Usage.StaleAfterSeconds = stale
	return cfg
}

// stateWin is one usage window of a fixture reading: its used percent and its
// reset instant (zero is a nominal reset: the reading's time plus the
// window's length).
type stateWin struct {
	pct   float64
	reset time.Time
}

// stateEntry is one member's reading; a nil window omits it (five is the
// five-hour window, seven the seven-day one).
type stateEntry struct {
	fetchedAt   time.Time
	five, seven *stateWin
}

// win is a *stateWin for a stateEntry slot.
func win(pct float64, reset time.Time) *stateWin { return &stateWin{pct: pct, reset: reset} }

// isCodexKey reports whether a fixture member label belongs to the Codex
// rotation (it starts with the Codex routing key); every other label is a
// Claude member.
func isCodexKey(k string) bool { return strings.HasPrefix(k, provCodex) }

// rotationsOf is the verified rotation pair holding keys in order: each
// Codex label (isCodexKey) in the Codex rotation, every other label in the
// Claude one. Each member's Pi selector is its label.
func rotationsOf(keys ...string) usageclient.Rotations {
	rot := usageclient.Rotations{
		{Provider: usageclient.Anthropic, Members: []usageclient.MemberID{}},
		{Provider: usageclient.Codex, Members: []usageclient.MemberID{}},
	}
	for _, k := range keys {
		i := 0
		if isCodexKey(k) {
			i = 1
		}
		rot[i].Members = append(rot[i].Members, usageclient.MemberID{AccountID: k, PiProvider: k})
	}
	return rot
}

// stateSample is e's sample: each present window with its reset (a zero reset
// is nominal).
func stateSample(e stateEntry) *usageclient.Sample {
	s := &usageclient.Sample{ObservedAt: e.fetchedAt.UTC()}
	for _, slot := range []struct {
		w   *stateWin
		dst *usageclient.Window
		len time.Duration
	}{{e.five, &s.FiveHour, usageclient.FiveHour}, {e.seven, &s.SevenDay, usageclient.SevenDay}} {
		if slot.w == nil {
			continue
		}
		*slot.dst = usageclient.Window{Utilization: slot.w.pct, ResetsAt: slot.w.reset.UTC(), Present: true}
		if slot.w.reset.IsZero() {
			slot.dst.ResetsAt, slot.dst.NominalReset = e.fetchedAt.Add(slot.len).UTC(), true
		}
	}
	return s
}

// snapshotOf is the generation a writer would publish at pub for rot: each
// member with an entry is fresh when sampled within freshFor of pub, else
// stale; a member without one is unavailable. Entries for non-members are
// left out, as the writer samples only the rotation.
func snapshotOf(rot usageclient.Rotations, entries map[string]stateEntry, freshFor time.Duration, pub time.Time) usageclient.Snapshot {
	return familySnapshotOf(rot, [2]map[string]stateEntry{entries, entries}, freshFor, pub)
}

// familySnapshotOf is snapshotOf with each family's entries apart (Claude
// first), for equal labels in the two families.
func familySnapshotOf(rot usageclient.Rotations, entries [2]map[string]stateEntry, freshFor time.Duration, pub time.Time) usageclient.Snapshot {
	snap := usageclient.Snapshot{PublishedAt: pub.UTC().Truncate(time.Millisecond), FreshFor: freshFor}
	snap.Rotations = make([]usageclient.RotationObservation, len(rot))
	for i, r := range rot {
		snap.Rotations[i] = usageclient.RotationObservation{Provider: r.Provider, Members: []usageclient.Observation{}}
		for _, m := range r.Members {
			o := usageclient.Observation{Member: m, Status: usageclient.StatusUnavailable}
			if e, ok := entries[i][m.AccountID]; ok {
				o.Sample = stateSample(e)
				o.Status = usageclient.StatusStale
				if pub.Sub(e.fetchedAt) <= freshFor {
					o.Status = usageclient.StatusFresh
				}
			}
			snap.Rotations[i].Members = append(snap.Rotations[i].Members, o)
		}
	}
	return snap
}

// latest is the latest of at and every entry's fetch time.
func latest(at time.Time, entries map[string]stateEntry) time.Time {
	for _, e := range entries {
		if e.fetchedAt.After(at) {
			at = e.fetchedAt
		}
	}
	return at
}

// publishSnapshot atomically publishes rot's generation of entries into home
// through the production codec, published at the latest of now and every
// fetch time, with the fresh bound freshFor.
func publishSnapshot(t *testing.T, home string, rot usageclient.Rotations, entries map[string]stateEntry, freshFor time.Duration, now time.Time) {
	t.Helper()
	pub := latest(now, entries)
	if err := usageclient.WriteSnapshot(home, snapshotOf(rot, entries, freshFor, pub), pub); err != nil {
		t.Fatalf("publish fixture snapshot: %v", err)
	}
}

// writeRawSnapshot replaces home's snapshot with body verbatim (0600,
// atomically), for corrupt and unsupported generations.
func writeRawSnapshot(t *testing.T, home, body string) {
	t.Helper()
	path := filepath.Join(home, usageclient.SnapshotFileName)
	tmp, err := os.CreateTemp(home, "raw-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmp.WriteString(body); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
}

// rotationBox is a settable rotation source standing in for the
// credential-free stock resolver.
type rotationBox struct {
	mu  sync.Mutex
	rot usageclient.Rotations
	err error
	n   int
}

func newRotationBox(keys ...string) *rotationBox { return &rotationBox{rot: rotationsOf(keys...)} }

func (b *rotationBox) resolve(ctx context.Context) (usageclient.Rotations, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n++
	if err := ctx.Err(); err != nil {
		return usageclient.Rotations{}, err
	}
	return b.rot, b.err
}

func (b *rotationBox) set(rot usageclient.Rotations, err error) {
	b.mu.Lock()
	b.rot, b.err = rot, err
	b.mu.Unlock()
}

func (b *rotationBox) get() usageclient.Rotations {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.rot
}

func (b *rotationBox) calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

// asFollower makes w a prepared, non-contending follower over home and
// rotations, with no layout, lease, record, sampler, publication or exec
// reachable: each of those seams fails the test if touched.
func asFollower(t *testing.T, w *usageWiring, home string, rotations *rotationBox) {
	t.Helper()
	w.src.rotations = rotations.resolve
	failSeam := func(name string) { t.Errorf("a follower reached the %s seam", name) }
	w.src.layout = func(string) (config.Layout, error) {
		failSeam("layout")
		return config.Layout{}, fmt.Errorf("no layout")
	}
	w.src.acquire = func(string) (io.Closer, error) { failSeam("lease"); return nil, fmt.Errorf("no lease") }
	w.src.writeRecord = func(string, string) error { failSeam("record"); return fmt.Errorf("no record") }
	w.src.newSampler = func(string) usageSampler { failSeam("sampler"); return nil }
	w.src.writeSnap = func(string, usageclient.Snapshot, time.Time) error {
		failSeam("publication")
		return fmt.Errorf("no publication")
	}
	w.src.restart = func([]string) error { failSeam("restart"); return fmt.Errorf("no exec") }
	w.life.mu.Lock()
	w.life.prepared, w.life.home, w.life.contends = true, home, false
	w.life.mu.Unlock()
}

// testClock is a settable clock for w.now.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) set(at time.Time) {
	c.mu.Lock()
	c.at = at
	c.mu.Unlock()
}

// pinClock pins w's clock (observation and controller alike) to at and
// returns the clock so the test can move it.
func pinClock(w *usageWiring, at time.Time) *testClock {
	c := &testClock{at: at}
	w.now = c.now
	return c
}

// readCounter counts snapshot reads.
type readCounter struct {
	mu sync.Mutex
	n  int
}

func (c *readCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// wrap routes w's snapshot reads through c (installed before start).
func (c *readCounter) wrap(w *usageWiring) {
	inner := w.src.readSnap
	w.src.readSnap = func(home string, now time.Time) (usageclient.Snapshot, error) {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
		return inner(home, now)
	}
}

// countReads counts w's snapshot reads in the returned counter.
func countReads(w *usageWiring) *readCounter {
	c := &readCounter{}
	c.wrap(w)
	return c
}

// useCountingUsageWiring opts the test into the real wiring (as
// useRealUsageWiring) with the base account's verified rotation injected in
// place of the stock resolver and every built wiring's snapshot reads counted
// in the returned counter. The role is the real one: prepare resolves the
// layout of the run's repository (a plain directory never contends for the
// lease) and reads the snapshot under the test's HOME.
func useCountingUsageWiring(t *testing.T) *readCounter {
	t.Helper()
	c := &readCounter{}
	rotations := newRotationBox(acctBase)
	old := usageWiringFor
	usageWiringFor = func(cfg config.Config, agy *conductor.AgyUsage, notify func(string)) *usageWiring {
		w := buildUsageWiring(cfg, agy, notify)
		if w != nil {
			w.src.rotations = rotations.resolve
			c.wrap(w)
		}
		return w
	}
	t.Cleanup(func() { usageWiringFor = old })
	return c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// tickRecord is what the stub fleet saw on one tick.
type tickRecord struct {
	halted bool
	level  string
	budget *int
}

type recordingFleet struct {
	mu    sync.Mutex
	ticks []tickRecord
}

func (f *recordingFleet) Tick(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
	rec := tickRecord{budget: budget}
	if ctx != nil && ctx.Throttle != nil {
		rec.halted, rec.level = ctx.Throttle.Halted, ctx.Throttle.Level
	}
	f.mu.Lock()
	f.ticks = append(f.ticks, rec)
	f.mu.Unlock()
	return scheduler.TickReport{Owns: "rust"}, nil
}

func (f *recordingFleet) Snapshot() (multiplexer.Snapshot, error) {
	return zellij.Adapt(zellij.NewFake()).Snapshot()
}

func (f *recordingFleet) seen() []tickRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]tickRecord(nil), f.ticks...)
}

// readerFixture is an UNSTARTED, prepared follower wiring over a private
// snapshot home and an injected rotation pair holding keys (the base account
// "anthropic" when none are given), its clock pinned, its notices captured.
// Tests drive it with w.read(), the snapshot writers and the rotation box.
type readerFixture struct {
	cfg   config.Config
	home  string
	auth  string
	rot   *rotationBox
	w     *usageWiring
	notes *noteLog
	clock *testClock
	last  map[string]stateEntry
}

// newReaderFixture builds a readerFixture with stale_after_seconds stale and
// the clock pinned to at.
func newReaderFixture(t *testing.T, stale float64, at time.Time, keys ...string) *readerFixture {
	t.Helper()
	if len(keys) == 0 {
		keys = []string{acctBase}
	}
	return newFixtureFor(t, wiringConfig(t, stale), at, keys...)
}

// newFixtureFor is newReaderFixture over cfg.
func newFixtureFor(t *testing.T, cfg config.Config, at time.Time, keys ...string) *readerFixture {
	t.Helper()
	home := usageHome(t)
	notes := &noteLog{}
	w := buildUsageWiring(cfg, nil, notes.add)
	if w == nil {
		t.Fatal("subscription-mode config built no wiring")
	}
	t.Cleanup(w.stop)
	rot := newRotationBox(keys...)
	asFollower(t, w, home, rot)
	return &readerFixture{cfg: cfg, home: home, auth: cfg.Usage.AuthFile, rot: rot, w: w, notes: notes, clock: pinClock(w, at)}
}

// write publishes entries for the fixture's current rotations as a writer's
// generation would: fresh within stale_after_seconds of its publication,
// published at the latest of the clock and every reading.
func (f *readerFixture) write(t *testing.T, entries map[string]stateEntry) {
	t.Helper()
	f.last = entries
	publishSnapshot(t, f.home, f.rot.get(), entries, f.w.stale, f.clock.now())
}

// writeRaw replaces the published snapshot with body verbatim.
func (f *readerFixture) writeRaw(t *testing.T, body string) {
	t.Helper()
	writeRawSnapshot(t, f.home, body)
}

// login changes the verified rotations to keys and republishes the last
// written readings for them, as the lease holder's next pass would: a
// joining member is read on the next pass, a departed one is gone.
func (f *readerFixture) login(t *testing.T, keys ...string) {
	t.Helper()
	f.rot.set(rotationsOf(keys...), nil)
	f.write(t, f.last)
}

// readAt moves the clock to at and runs one pass.
func (f *readerFixture) readAt(at time.Time) {
	f.clock.set(at)
	f.w.read()
}

// states is the fixture's member states at the clock's instant, by label.
func (f *readerFixture) states() map[string]accountState {
	out := map[string]accountState{}
	for _, v := range f.w.accountViews(f.clock.now()) {
		out[v.key] = v.state
	}
	return out
}

// runServeThrottled drives `lotan serve` through run() with the real
// conductor, real usage wiring and a stub fleet. The ledger is pre-seeded
// halted (reset in the future) and the published snapshot holds a fresh pct
// reading for the base account.
func runServeThrottled(t *testing.T, pct float64, ticks int) (*recordingFleet, string, string, string) {
	t.Helper()
	useCountingUsageWiring(t)
	repo := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	auth := wiringAuthFile(t)
	publishSnapshot(t, usageHome(t), rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(pct, time.Now().Add(3*time.Hour))},
	}, 15*time.Minute, time.Now())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	lowerUsagePollFloor(t)
	toml := fmt.Sprintf("[usage]\nauth_file = %q\npoll_seconds = 0.05\n", auth)
	if err := os.WriteFile(cfgPath, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a halted ledger through the real ledger, using the real pure policy.
	ledger := throttle.NewLedger(filepath.Join(state, "usage", "journal.jsonl"), nil)
	now := events.Utcnow()
	_, _, recs := throttle.Advance(throttle.State{Detected: true}, throttle.Observation{
		Known: true, Detected: true, Pct: 99, ResetAt: now.Add(3 * time.Hour), At: now}, 4, now)
	if err := ledger.Append(recs...); err != nil {
		t.Fatal(err)
	}
	seeded, err := ledger.Load()
	if err != nil || !seeded.Halted {
		t.Fatalf("fixture: seeded ledger Halted=%v err=%v", seeded.Halted, err)
	}

	fleet := &recordingFleet{}
	oldSeams, oldWatch := seamsFor, watchFor
	t.Cleanup(func() { seamsFor, watchFor = oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(cfg config.Config, st *store.Store, opts options, session string, revive bool, watch reload.Poller) conductor.Seams {
		return conductor.Seams{
			MakeScheduler: func(config.Config, func() *pressure.Snapshot, scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
				return fleet, nil
			},
			MakeCompactor: func(config.Config, *store.Store, string, string) (conductor.Compactor, error) {
				return nil, fmt.Errorf("no compactor in this test")
			},
			Render: func(scheduler.TickReport, bool) string { return "" },
			Emit:   func(any, string, bool) {},
			Sleep:  func(float64) { time.Sleep(100 * time.Millisecond) },
			Clock:  func() float64 { return 0 },
			Notify: func(string) {},
		}
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", repo, "--state-dir", state, "--config", cfgPath, "--session", "probe-not-real",
		"serve", "--max-ticks", fmt.Sprint(ticks), "--no-reload", "--interval", "0.05"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("serve exit %d\nstdout=%s\nstderr=%s", code, stdout.String(), stderr.String())
	}
	return fleet, filepath.Join(state, "usage", "journal.jsonl"), stdout.String(), stderr.String()
}

func ledgerBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func seedHaltedLedger(t *testing.T, path string) {
	t.Helper()
	ledger := throttle.NewLedger(path, nil)
	now := events.Utcnow()
	_, _, recs := throttle.Advance(throttle.State{Detected: true}, throttle.Observation{
		Known: true, Detected: true, Pct: 99, ResetAt: now.Add(2 * time.Hour), At: now}, 4, now)
	if err := ledger.Append(recs...); err != nil {
		t.Fatal(err)
	}
	if st, err := ledger.Load(); err != nil || !st.Halted {
		t.Fatalf("fixture: seeded ledger Halted=%v err=%v", st.Halted, err)
	}
}

// stubConductSeams replaces seamsFor/watchFor with a stub fleet so run() can
// drive the real conductor without a zellij.
func stubConductSeams(t *testing.T, fleet conductor.Fleet) {
	t.Helper()
	oldSeams, oldWatch := seamsFor, watchFor
	t.Cleanup(func() { seamsFor, watchFor = oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{
			MakeScheduler: func(config.Config, func() *pressure.Snapshot, scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
				return fleet, nil
			},
			MakeCompactor: func(config.Config, *store.Store, string, string) (conductor.Compactor, error) {
				return nil, fmt.Errorf("no compactor in this test")
			},
			Render: func(scheduler.TickReport, bool) string { return "" },
			Emit:   func(any, string, bool) {},
			Sleep:  func(float64) {},
			Clock:  func() float64 { return 0 },
			Notify: func(string) {},
		}
	}
}

// lowerUsagePollFloor lowers config.MinUsagePollSeconds (the test-only seam)
// for t, so a test can drive the real poller through a loaded config at a
// sub-second cadence. Restored on cleanup; no test in this package is parallel.
func lowerUsagePollFloor(t *testing.T) {
	t.Helper()
	old := config.MinUsagePollSeconds
	config.MinUsagePollSeconds = 0
	t.Cleanup(func() { config.MinUsagePollSeconds = old })
}

func writeUsageConfig(t *testing.T, body string) string {
	t.Helper()
	lowerUsagePollFloor(t)
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// unscriptedZellijRunner fails closed: a test that reaches zellij without
// useZellijScript errors instead of exec'ing a real binary.
type unscriptedZellijRunner struct{}

func (unscriptedZellijRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	return process.CommandResult{Argv: argv}, fmt.Errorf("test reached the zellij runner without useZellijScript: %q", argv)
}

// ledgerLines is the number of journal lines in the ledger at path, 0 when the
// file does not exist.
func ledgerLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}
