package cli

// API billing mode ([usage] mode = "api"): the subscription usage machinery
// never runs, and the usage state a subscription fleet recorded is left
// exactly as it was. Every package-level identifier this file declares is
// prefixed apiMode / TestAPIMode.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/zellij"
)

// apiModeDomain is the one fleet every world here serves: the name the
// repository's one fleet registers under (the conductor reaps any other).
const apiModeDomain = singleFleetRegistryName

// apiModeFloorMB is the world's guardrails.min_memory_available_mb.
const apiModeFloorMB = 4096.0

// apiModeTally is how many times each attempt the usage machinery could make
// was made: the ledger constructor (apiModeNewLedger) and each usage seam a
// built wiring would call — rotation resolution (account discovery), the home
// layout, the lease, the usage-writer record write, and the snapshot reader
// and writer. all is their sum.
type apiModeTally struct {
	ledgers, rotations, layouts, acquires, records, reads, writes, all int
}

func (c apiModeTally) String() string {
	return fmt.Sprintf("ledgers=%d rotations=%d layouts=%d acquires=%d records=%d reads=%d writes=%d",
		c.ledgers, c.rotations, c.layouts, c.acquires, c.records, c.reads, c.writes)
}

// apiModeCounts is a concurrency-safe apiModeTally.
type apiModeCounts struct {
	mu sync.Mutex
	n  apiModeTally
}

// inc counts one attempt of the kind field picks.
func (c *apiModeCounts) inc(field func(*apiModeTally) *int) {
	c.mu.Lock()
	*field(&c.n)++
	c.n.all++
	c.mu.Unlock()
}

func (c *apiModeCounts) snapshot() apiModeTally {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// apiModeCountUsage replaces apiModeNewLedger with a counting wrapper and,
// through usageWiringFor, wraps every usage seam of any wiring
// buildUsageWiring builds with a counting wrapper (rotations is the base
// account's verified rotation, so discovery needs no stock policy). It
// returns the counters.
func apiModeCountUsage(t *testing.T) *apiModeCounts {
	t.Helper()
	c := &apiModeCounts{}
	oldLedger, oldFor := apiModeNewLedger, usageWiringFor
	t.Cleanup(func() { apiModeNewLedger, usageWiringFor = oldLedger, oldFor })
	apiModeNewLedger = func(path string, clock func() time.Time) *throttle.Ledger {
		c.inc(func(n *apiModeTally) *int { return &n.ledgers })
		return oldLedger(path, clock)
	}
	rotations := newRotationBox(acctBase)
	usageWiringFor = func(cfg config.Config, agy *conductor.AgyUsage, notify func(string)) *usageWiring {
		w := buildUsageWiring(cfg, agy, notify)
		if w == nil {
			return nil
		}
		src := w.src
		w.src.rotations = func(ctx context.Context) (usageclient.Rotations, error) {
			c.inc(func(n *apiModeTally) *int { return &n.rotations })
			return rotations.resolve(ctx)
		}
		w.src.layout = func(root string) (config.Layout, error) {
			c.inc(func(n *apiModeTally) *int { return &n.layouts })
			return src.layout(root)
		}
		w.src.acquire = func(home string) (io.Closer, error) {
			c.inc(func(n *apiModeTally) *int { return &n.acquires })
			return src.acquire(home)
		}
		w.src.writeRecord = func(home, key string) error {
			c.inc(func(n *apiModeTally) *int { return &n.records })
			return src.writeRecord(home, key)
		}
		w.src.readSnap = func(home string, now time.Time) (usageclient.Snapshot, error) {
			c.inc(func(n *apiModeTally) *int { return &n.reads })
			return src.readSnap(home, now)
		}
		w.src.writeSnap = func(home string, s usageclient.Snapshot, now time.Time) error {
			c.inc(func(n *apiModeTally) *int { return &n.writes })
			return src.writeSnap(home, s, now)
		}
		return w
	}
	return c
}

// apiModeProbe is a deterministic host-pressure reading: MemAvailable is
// availableMB on every read, and reads are counted.
type apiModeProbe struct {
	mu          sync.Mutex
	availableMB float64
	calls       int
}

func (p *apiModeProbe) read() *pressure.Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	available := p.availableMB
	return &pressure.Snapshot{AvailableMB: &available}
}

func (p *apiModeProbe) set(availableMB float64) {
	p.mu.Lock()
	p.availableMB = availableMB
	p.mu.Unlock()
}

func (p *apiModeProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// apiModeWorld is a repository, a state directory and a config file driven
// through run() with the real conductor and a real scheduler over fakes: a
// recording zellij session, an in-memory tracker holding ready beads, and the
// deterministic host-pressure probe.
type apiModeWorld struct {
	repo, state, home, cfgPath string
	zf                         *zellij.Fake
	beads                      *beads.Fake
	probe                      *apiModeProbe

	mu         sync.Mutex
	seams      []conductor.Seams
	schedulers []*scheduler.Scheduler
	reports    []scheduler.TickReport
	notices    []string
	// emitted is every document the conductor handed Emit, rendered as the
	// CLI's emitter prints it (text or --json, as the command asked).
	emitted bytes.Buffer
}

// apiModeNewWorld builds a world whose config file carries usage (the
// [usage] table's body, "" for none) and, when declared, a registered fleet
// for apiModeDomain. HOME is a fresh temp dir (no ~/.lotan).
func apiModeNewWorld(t *testing.T, usage string, declared bool) *apiModeWorld {
	t.Helper()
	isolateEnvironment(t)
	conductRemoveZellijEnv(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	w := &apiModeWorld{
		repo: t.TempDir(), state: filepath.Join(t.TempDir(), "state"), home: home,
		zf: zellij.NewFake(), beads: beads.NewFake(), probe: &apiModeProbe{availableMB: 2 * apiModeFloorMB},
	}
	w.beads.ReadyBeads = []beads.Record{beads.Bead("tevel-api1", "an API-mode bead",
		beads.WithLabels([]any{"auto", "domain:" + apiModeDomain}))}
	var body strings.Builder
	fmt.Fprintf(&body, "[zellij]\nmax_panes = 2\n\n[selection]\ndomain = %q\n\n", apiModeDomain)
	fmt.Fprintf(&body, "[guardrails]\nmin_memory_available_mb = %g\nmax_spawns_per_tick = 2\n\n", apiModeFloorMB)
	body.WriteString("[worker]\ncommand = [\"pi\", \"/build {bead}\"]\n\n[tracker]\ncommit_interval_seconds = 0\n\n")
	if usage != "" {
		body.WriteString("[usage]\n" + usage)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(`#!/bin/sh
: > "$HOME/agy-called"
printf '%s\n' '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[{"id":"gemini-5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"gemini-weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	w.cfgPath = writeUsageConfig(t, body.String())
	w.stub(t)
	if declared {
		// [[fleets]] is retired and declares nothing: a registration is what
		// makes `lotan tick` rotate the fleet.
		ts := events.FormatTS(time.Now())
		reg := fleets.Registration{Domain: apiModeDomain, TabBase: "Rust", Source: fleets.SourceServe, RegisteredAt: ts, UpdatedAt: ts}
		if _, err := fleets.Register(w.state, reg); err != nil {
			t.Fatalf("register %s: %v", apiModeDomain, err)
		}
	}
	w.admitBead(t)
	return w
}

// admitBead puts the world's bead on the drain list as a one-bead drain: the
// `auto` label is inert, so a drain entry is the only way a bead is admitted.
func (w *apiModeWorld) admitBead(t *testing.T) {
	t.Helper()
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return w.beads }
	t.Cleanup(func() { newAdmissionBeads = previous })
	w.beads.Records["tevel-api1"] = w.beads.ReadyBeads[0]
	w.runArgs(t, "drain", "add", "tevel-api1")
}

// stub binds the seams: every MakeScheduler builds a real scheduler over the
// world's fakes and probe, Render records each tick's report, Notify each
// notice; conductorRun and conductorRotateOnce record the seams they are
// handed and run the real conductor.
func (w *apiModeWorld) stub(t *testing.T) {
	t.Helper()
	oldSeams, oldWatch, oldRun, oldRotate := seamsFor, watchFor, conductorRun, conductorRotateOnce
	t.Cleanup(func() { seamsFor, watchFor, conductorRun, conductorRotateOnce = oldSeams, oldWatch, oldRun, oldRotate })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(cfg config.Config, st *store.Store, _ options, _ string, _ bool, _ reload.Poller) conductor.Seams {
		return conductor.Seams{
			MakeScheduler: func(config.Config, func() *pressure.Snapshot, scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
				s := scheduler.New(scheduler.Options{
					Config: cfg, Mux: zellij.Adapt(w.zf), Beads: w.beads, Github: github.NewFake(),
					Store: st, Runner: &process.RecordingRunner{}, Sleep: func(float64) {},
					MemoryProbe: w.probe.read,
				})
				w.mu.Lock()
				w.schedulers = append(w.schedulers, s)
				w.mu.Unlock()
				return conductor.SchedulerFleet{Scheduler: s}, nil
			},
			MakeCompactor: func(config.Config, *store.Store, string, string) (conductor.Compactor, error) {
				return nil, fmt.Errorf("no compactor in this test")
			},
			Render: func(r scheduler.TickReport, _ bool) string {
				w.mu.Lock()
				w.reports = append(w.reports, r)
				w.mu.Unlock()
				return ""
			},
			Emit: func(payload any, text string, asJSON bool) {
				w.mu.Lock()
				defer w.mu.Unlock()
				emitTo(&w.emitted, io.Discard, payload, text, asJSON)
			},
			Sleep: func(float64) {},
			Clock: func() float64 { return 0 },
			Notify: func(m string) {
				w.mu.Lock()
				w.notices = append(w.notices, m)
				w.mu.Unlock()
			},
		}
	}
	conductorRun = func(cfg config.Config, st *store.Store, s conductor.Seams, interval float64, maxTicks int,
		asJSON, verbose bool, reg *fleets.Registration,
	) (int, error) {
		w.recordSeams(s)
		return conductor.Run(cfg, st, s, interval, maxTicks, asJSON, verbose, reg)
	}
	conductorRotateOnce = func(cfg config.Config, st *store.Store, s conductor.Seams, asJSON, verbose bool) (conductor.RotationOutcome, error) {
		w.recordSeams(s)
		return conductor.RotateOnce(cfg, st, s, asJSON, verbose)
	}
}

func (w *apiModeWorld) recordSeams(s conductor.Seams) {
	w.mu.Lock()
	w.seams = append(w.seams, s)
	w.mu.Unlock()
}

// serve runs `lotan serve --max-ticks 1`: the conduct path.
func (w *apiModeWorld) serve(t *testing.T) {
	t.Helper()
	w.runArgs(t, "serve", "--max-ticks", "1", "--no-reload")
}

// tick runs `lotan tick` over the declared fleet: the registered tick path.
func (w *apiModeWorld) tick(t *testing.T) {
	t.Helper()
	w.runArgs(t, "tick")
}

func (w *apiModeWorld) runArgs(t *testing.T, sub ...string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	argv := append([]string{"--repo", w.repo, "--state-dir", w.state, "--config", w.cfgPath,
		"--session", "probe-not-real"}, sub...)
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("%v exit %d\nstdout=%s\nstderr=%s", sub, code, stdout.String(), stderr.String())
	}
}

// lastReport is the report of the world's last tick.
func (w *apiModeWorld) lastReport(t *testing.T) scheduler.TickReport {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.reports) == 0 {
		t.Fatalf("no tick report was rendered; notices %q", w.notices)
	}
	return w.reports[len(w.reports)-1]
}

// apiModeCaptureStderr points emitErr (stderrQuietly's sink: the usage
// wiring's notices and readability episodes) at a buffer for t.
func apiModeCaptureStderr(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	old := emitErr
	emitErr = buf
	t.Cleanup(func() { emitErr = old })
	return buf
}

// requireNoUsageSeams fails unless every seam the usage wiring sets is unset
// in every recorded Seams and no scheduler the world built carries a handoff
// ledger.
func (w *apiModeWorld) requireNoUsageSeams(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.seams) == 0 || len(w.schedulers) == 0 {
		t.Fatalf("fixture: the conductor never ran (seams %d, schedulers %d); notices %q",
			len(w.seams), len(w.schedulers), w.notices)
	}
	for _, s := range w.seams {
		apiModeRequireUnsetSeams(t, s)
	}
	for _, s := range w.schedulers {
		if s.Handoffs != nil {
			t.Fatalf("API mode attached a handoff ledger to the scheduler fleet: %#v", s.Handoffs)
		}
	}
}

// apiModeRequireUnsetSeams fails unless s carries none of the throttle seams
// or usage lifecycle hooks the usage wiring sets.
func apiModeRequireUnsetSeams(t *testing.T, s conductor.Seams) {
	t.Helper()
	if s.Throttle != nil || s.BeadPriority != nil || s.HandoffGraceSeconds != 0 || s.AgyCrossFamily != nil {
		t.Fatalf("API mode set a throttle seam: Throttle=%v BeadPriority set=%v HandoffGraceSeconds=%v AgyCrossFamily=%v",
			s.Throttle, s.BeadPriority != nil, s.HandoffGraceSeconds, s.AgyCrossFamily != nil)
	}
	if s.PrepareConduct != nil || s.OnConduct != nil || s.Restart != nil {
		t.Fatal("API mode set a usage lifecycle hook (PrepareConduct, OnConduct or Restart)")
	}
}

// apiModeRequireNoUsageWork fails unless the counters saw no usage attempt
// and stderr carries no usage notice or readability episode. phase names the
// tick in the failure message.
func apiModeRequireNoUsageWork(t *testing.T, counts *apiModeCounts, stderr *bytes.Buffer, phase string) {
	t.Helper()
	if got := counts.snapshot(); got.all != 0 || got.acquires != 0 || got.records != 0 {
		t.Fatalf("API mode attempted usage work on the %s: %v", phase, got)
	}
	if strings.Contains(stderr.String(), "usage throttle") {
		t.Fatalf("API mode emitted a usage notice or readability episode on the %s: %q", phase, stderr.String())
	}
}

// requireNoUsageFootprint fails unless the world has no usage state
// directory, no ~/.lotan, and rec saw no subscription usage series or
// account states.
func (w *apiModeWorld) requireNoUsageFootprint(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	apiModeRequireAbsent(t, filepath.Join(w.state, config.UsageDirName))
	apiModeRequireAbsent(t, filepath.Join(w.home, ".lotan"))
	apiModeRequireAbsent(t, filepath.Join(w.home, "agy-called"))
	if r := usageRatios(t, rec); len(r) != 0 {
		t.Fatalf("API mode emitted subscription usage series: %v", r)
	}
	if s := accountStateSeries(t, rec); len(s) != 0 {
		t.Fatalf("API mode emitted subscription account states: %v", s)
	}
}

// apiModeRequireAbsent fails unless path does not exist.
func apiModeRequireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s: stat err = %v, want not-exist", path, err)
	}
}

// requireHeldByPressure fails unless the last tick had a free slot, rejected
// tevel-api1 for memory, started and claimed nothing, and read the probe.
func (w *apiModeWorld) requireHeldByPressure(t *testing.T) {
	t.Helper()
	r := w.lastReport(t)
	if r.FreeSlots < 1 {
		t.Fatalf("fixture: no free slot to hold (report %+v)", r)
	}
	held := slices.ContainsFunc(r.Rejections, func(rej map[string]string) bool {
		return rej["bead"] == "tevel-api1" && strings.HasPrefix(rej["reason"], "memory:")
	})
	if !held || len(w.zf.Spawns) != 0 || len(w.beads.Claimed) != 0 {
		t.Fatalf("host pressure did not hold the API-mode fleet: rejections %v spawns %d claimed %v",
			r.Rejections, len(w.zf.Spawns), w.beads.Claimed)
	}
	if w.probe.count() == 0 {
		t.Fatal("fixture: the pressure probe was never read")
	}
}

// apiModePaths are the two ways a fleet is ticked: the conduct path (serve)
// and the registered one-shot tick.
var apiModePaths = []struct {
	name     string
	declared bool
	drive    func(*apiModeWorld, *testing.T)
}{
	{"conduct path", false, (*apiModeWorld).serve},
	{"registered tick path", true, (*apiModeWorld).tick},
}

// Scope item 3: in API mode neither tick path builds the usage wiring or
// attempts any of its work, while host pressure still sizes the fleet.
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#API billing mode builds no subscription usage machinery
func TestAPIModeTickPathsRunNoUsageMachinery(t *testing.T) {
	for _, path := range apiModePaths {
		t.Run(path.name, func(t *testing.T) {
			counts := apiModeCountUsage(t)
			rec := telemetrytest.Install(t)
			stderr := apiModeCaptureStderr(t)
			w := apiModeNewWorld(t, "mode = \"api\"\n", path.declared)
			// Host pressure below the floor lowers the effective pane
			// ceiling to the panes already running: none may start.
			w.probe.set(apiModeFloorMB / 2)
			path.drive(w, t)

			apiModeRequireNoUsageWork(t, counts, stderr, "pressured tick")
			w.requireNoUsageSeams(t)
			w.requireNoUsageFootprint(t, rec)
			w.requireHeldByPressure(t)

			// Positive control on the same world: with the host above the
			// floor the same API-mode path starts the bead.
			w.probe.set(apiModeFloorMB * 2)
			path.drive(w, t)
			if len(w.zf.Spawns) != 1 || !slices.Contains(w.beads.Claimed, "tevel-api1") {
				t.Fatalf("control: an unpressured API-mode tick did not start the bead: spawns %d claimed %v report %+v",
					len(w.zf.Spawns), w.beads.Claimed, w.lastReport(t))
			}
			w.requireRunCrossFamily(t, "tevel-api1", false)
			apiModeRequireNoUsageWork(t, counts, stderr, "control tick")
			w.requireNoUsageFootprint(t, rec)
		})
	}
}

func (w *apiModeWorld) requireRunCrossFamily(t *testing.T, runID string, want bool) {
	t.Helper()
	cfg := config.DefaultConfig(w.repo)
	cfg.StateDir = w.state
	run, err := store.New(cfg, nil).LoadRun(runID)
	if err != nil {
		t.Fatalf("LoadRun(%s): %v", runID, err)
	}
	if run.CrossFamily != want {
		t.Fatalf("%s CrossFamily = %t, want %t", runID, run.CrossFamily, want)
	}
}

func TestAPIModeDirectTickSkipsMixedCacheProbe(t *testing.T) {
	for _, mode := range []string{config.UsageModeAPI, config.UsageModeSubscription} {
		t.Run(mode, func(t *testing.T) {
			w := apiModeNewWorld(t, fmt.Sprintf("mode = %q\n", mode), false)
			var stderr bytes.Buffer
			// The test multiplexer refuses IO. Direct tick probes before
			// reaching it, so neither row needs a real fleet or tracker.
			code := runTickSubcommand(nil, options{repo: w.repo, stateDir: w.state, config: w.cfgPath, multiplexer: "zellij"},
				"probe-not-real", io.Discard, &stderr)
			if code != exitError {
				t.Fatalf("fixture: direct tick exit=%d stderr=%s", code, &stderr)
			}
			if mode == config.UsageModeAPI {
				apiModeRequireAbsent(t, filepath.Join(w.home, "agy-called"))
				apiModeRequireAbsent(t, filepath.Join(w.home, ".lotan"))
			} else if _, err := os.Stat(filepath.Join(w.home, ".lotan", "usage.json")); err != nil {
				t.Fatalf("control: native quota was not published: %v", err)
			}
		})
	}
}

func TestAPIModeDirectTickWiresAgyCrossFamily(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage string
		want  bool
	}{
		{"subscription", "", true},
		{"api mode", "mode = \"api\"\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := apiModeNewWorld(t, tc.usage, false)
			oldTick := directTick
			t.Cleanup(func() { directTick = oldTick })
			var gotSeam bool
			directTick = func(s *scheduler.Scheduler) (scheduler.TickReport, error) {
				if s.AgyCrossFamily != nil {
					gotSeam = s.AgyCrossFamily()
				}
				return scheduler.TickReport{}, nil
			}
			var stderr bytes.Buffer
			if code := runTickSubcommand(nil, options{repo: w.repo, stateDir: w.state, config: w.cfgPath, multiplexer: "zellij"},
				"probe-not-real", io.Discard, &stderr); code != exitOK {
				t.Fatalf("direct tick exit=%d stderr=%s", code, &stderr)
			}
			if gotSeam != tc.want {
				t.Fatalf("directTick AgyCrossFamily() = %t, want %t", gotSeam, tc.want)
			}
		})
	}
}

// requireSubscriptionSeams fails unless the first recorded Seams carries the
// throttle seams and every scheduler the world built carries a handoff
// ledger.
func (w *apiModeWorld) requireSubscriptionSeams(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.seams) == 0 || w.seams[0].Throttle == nil || w.seams[0].HandoffGraceSeconds == 0 || w.seams[0].AgyCrossFamily == nil {
		t.Fatalf("subscription mode left the throttle/agy seams unset: %+v", w.seams)
	}
	if !w.seams[0].AgyCrossFamily() {
		t.Fatal("subscription mode AgyCrossFamily returned false with healthy fake agy")
	}
	if _, err := os.Stat(filepath.Join(w.home, "agy-called")); err != nil {
		t.Fatalf("subscription mode skipped default Antigravity probe: %v", err)
	}
	for _, s := range w.schedulers {
		if s.Handoffs == nil {
			t.Fatal("subscription mode attached no handoff ledger to the scheduler fleet")
		}
	}
}

// The positive control for the counting fakes: the same fixture with mode
// omitted (subscription) builds the wiring, and the counters see it.
func TestAPIModeControlSubscriptionBuildsTheWiring(t *testing.T) {
	for _, path := range apiModePaths {
		t.Run(path.name, func(t *testing.T) {
			counts := apiModeCountUsage(t)
			apiModeCaptureStderr(t)
			w := apiModeNewWorld(t, "", path.declared)
			path.drive(w, t)
			got := counts.snapshot()
			if got.ledgers == 0 {
				t.Fatalf("subscription mode built no ledger: %v", got)
			}
			// Only the conductor decides a usage role; a one-shot tick builds
			// the wiring but never prepares or starts it.
			if !path.declared && got.layouts == 0 {
				t.Fatalf("subscription conductor never resolved its usage role: %v", got)
			}
			w.requireSubscriptionSeams(t)
			// cross_family needs another discovered, un-halted [usage]
			// auth_keys provider; the default auth_keys lists anthropic
			// alone, so healthy Antigravity quota does not set it.
			w.requireRunCrossFamily(t, "tevel-api1", false)
		})
	}
}

// seedHaltedLedger records a subscription fleet's state in the world's usage
// journal: halted at 99% (a hardening level) with a handoff of the live run
// requested an hour ago, its grace long spent. It returns the journal path,
// the loaded record and the journal's bytes.
func (w *apiModeWorld) seedHaltedLedger(t *testing.T) (string, throttle.State, []byte) {
	t.Helper()
	journal := config.Config{StateDir: w.state}.UsageJournalPath()
	ledger := throttle.NewLedger(journal, nil)
	now := events.Utcnow()
	_, _, recs := throttle.Advance(throttle.State{Detected: true}, throttle.Observation{
		Known: true, Detected: true, Pct: 99, ResetAt: now.Add(3 * time.Hour), At: now}, 2, now)
	if err := ledger.Append(recs...); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Requested(throttle.HandoffRequest{RunID: "tevel-api1", BeadID: "tevel-api1",
		Domain: apiModeDomain, At: now.Add(-time.Hour), Pct: 99, Level: throttle.LevelHalted.String()}); err != nil {
		t.Fatal(err)
	}
	seeded, err := ledger.Load()
	if err != nil || !seeded.Halted || !seeded.Hardening || len(seeded.Pending) != 1 {
		t.Fatalf("fixture: seeded ledger %+v err=%v, want halted, hardening and one pending handoff", seeded, err)
	}
	before, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	return journal, seeded, before
}

// apiModeRequireJournalUnchanged fails unless journal still holds exactly
// before.
func apiModeRequireJournalUnchanged(t *testing.T, journal string, before []byte) {
	t.Helper()
	after, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("API mode changed the usage journal:\nbefore %s\nafter  %s", before, after)
	}
}

// requirePaneKept fails unless no pane was closed and pane is still live.
func (w *apiModeWorld) requirePaneKept(t *testing.T, pane string) {
	t.Helper()
	if len(w.zf.Closed) != 0 {
		t.Fatalf("API mode closed panes %v", w.zf.Closed)
	}
	if _, ok := w.zf.Pane(pane); !ok {
		t.Fatalf("the live run's pane %s is gone", pane)
	}
}

// requireSubscriptionReadsBack fails unless a subscription wiring on the
// world's state reads back exactly seeded, halt, hardening and handoff
// included.
func (w *apiModeWorld) requireSubscriptionReadsBack(t *testing.T, seeded throttle.State) {
	t.Helper()
	cfg := config.DefaultConfig(w.repo)
	cfg.StateDir = w.state
	sub := buildUsageWiring(cfg, nil, nil)
	if sub == nil {
		t.Fatal("subscription mode built no wiring")
	}
	got, err := sub.ledger.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, seeded) {
		t.Fatalf("subscription read-back = %+v, want the recorded %+v", got, seeded)
	}
	if !got.Halted || !got.Hardening || got.Pending[0].RunID != "tevel-api1" {
		t.Fatalf("subscription read-back lost the halt, hardening or handoff: %+v", got)
	}
}

// Scope item 4: an API-mode tick leaves a recorded halt, hardening and
// pending handoff exactly as they were, closes no pane, and a later
// subscription wiring reads them back unchanged.
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#API billing mode builds no subscription usage machinery
func TestAPIModeLeavesRecordedUsageStateAlone(t *testing.T) {
	counts := apiModeCountUsage(t)
	stderr := apiModeCaptureStderr(t)
	w := apiModeNewWorld(t, "mode = \"api\"\n", true)
	w.tick(t)
	if len(w.zf.Spawns) != 1 {
		t.Fatalf("fixture: the first tick started no live run: %+v", w.lastReport(t))
	}
	pane := w.zf.Panes[len(w.zf.Panes)-1].PaneID
	journal, seeded, before := w.seedHaltedLedger(t)

	w.tick(t)

	apiModeRequireJournalUnchanged(t, journal, before)
	w.requirePaneKept(t, pane)
	apiModeRequireNoUsageWork(t, counts, stderr, "seeded tick")
	w.requireNoUsageSeams(t)
	w.requireSubscriptionReadsBack(t, seeded)
}

func TestLocalPublishMixedCacheFalseDisablesAgyPolling(t *testing.T) {
	for _, path := range apiModePaths {
		t.Run(path.name, func(t *testing.T) {
			w := apiModeNewWorld(t, "", path.declared)
			layout, err := config.ResolveLayout(w.repo)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(layout.LocalConfigPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(layout.LocalConfigPath, []byte("[antigravity]\npublish_mixed_cache = false\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			path.drive(w, t)
			apiModeRequireAbsent(t, filepath.Join(w.home, "agy-called"))
			w.mu.Lock()
			seams := slices.Clone(w.seams)
			w.mu.Unlock()
			if len(seams) == 0 || seams[0].AgyCrossFamily != nil {
				t.Fatalf("local opt-out still set AgyCrossFamily: %+v", seams)
			}
			w.requireRunCrossFamily(t, "tevel-api1", false)
		})
	}
}
