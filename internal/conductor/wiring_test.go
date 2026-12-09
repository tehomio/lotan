// THE WIRING PROOF. Not another conductor behaviour test.
//
// Every other row in this package asks what the conductor DOES. The D-rows
// listed below ask the one question no package-scoped review can ask: does the scope_memory
// capability actually MEASURE something, or does it merely report success?
// They follow the whole thread, in one process, with nothing stubbed in the
// middle — a byte written to a file on disk, through limits.SliceCgroupDir and
// limits.ScopeUnit naming the directory it sits in, through ConductStart's
// binder, through Seams.MakeScheduler into the REAL scheduler.New the harness
// builds, through scheduler.checkMemoryWedges in the REAL tick a REAL
// Conductor.Rotate drives, and out the far end as a line in the run's own
// journal carrying an arithmetic that could only have been computed from those
// bytes.
//
// WHY THIS FILE EXISTS AS ITS OWN THING, and why its absence would not be
// noticed. Measured on tevel-5ynd7 / PR #609: twelve work packages each passed
// their own package-scoped checks, and the hygiene gate then found that
// nobody had threaded `slice_name` through to limits.apply, its only caller.
// The slice got a MemoryHigh and STAYED EMPTY. The derived pane ceiling was
// computed from a limit constraining nothing; the "fleet-scoped" pressure brake
// read an empty cgroup at 0.00, WEAKER than the host probe it replaced; and
// ensure_slice's read-back reported `applied` — the very trichotomy built to
// catch silent no-ops reported success. A check scoped to one package
// cannot ask "does anything actually call this?", by construction, and
// neither can a reviewer reading one package's diff. So the question gets
// its own file, its own fixture tree, and its own owner.
//
// THE ROWS ARE ONE ARGUMENT AND NONE OF THEM STANDS ALONE:
//
//	D1 wedged fixture on disk       -> exactly one run.memory_wedged, whose
//	                                   detail carries the fixture's own numbers.
//	                                   Run twice over two fixtures sharing NO
//	                                   figure, so no hardcoded detail string can
//	                                   satisfy both — a mutant that does was
//	                                   planted and survived a one-fixture D1
//	D2 healthy fixture on disk      -> none (without it, D1 also passes against
//	                                   an implementation that journals a wedge
//	                                   unconditionally)
//	D3 slice unresolvable           -> none, AND a nil bound seam (so "nothing
//	                                   journalled" is the check being OFF, not
//	                                   the fixture being unreachable)
//	D4 scope directory exists, EMPTY -> none and no error, with the seam bound
//	                                   and answering unknown. The direct
//	                                   analogue of #609's empty-slice-reads-0.00
//	D6 TWO runs, one world, one bound seam, one wedged fixture and one healthy
//	                                -> each measured as ITSELF, through the SAME
//	                                   closure instance. See below
//	D7 ONE identity whose scope files CHANGE between two rotations
//	                                -> the transition is journalled, in BOTH
//	                                   directions. The row that requires the
//	                                   binder to go back to disk. See below
//	D8 ONE identity whose scope is ABSENT on its first visit, wedged on its next
//	                                -> the wedge is journalled. Unknown once is
//	                                   not unknown forever. See below
//
// There is no D5 row on purpose: D5 is the package's GREP AUDIT — a command
// run to confirm the non-test hits are not confined to internal/limits — and
// a grep cannot be a committed Go test.
//
// WHY D6 IS PART OF THE CHARTER AND NOT AN EXTRA. Every other row asks the
// bound seam about exactly ONE (runID, token) pair, so a binder that MEMOIZES
// its first answer — correct for whichever pane is asked first, forever — is
// indistinguishable from a correct one here: that mutant leaves every other
// row green. A file whose whole claim is to be the standalone, package-blind
// proof of the thread cannot lean on an adjacent file it does not own to
// exclude a defect, so the property lives here. It has to hold
// THROUGH ONE BINDER INSTANCE: two worlds each asking once would not catch it.
//
// WHY D7 IS ALSO PART OF THE CHARTER. D1 rotates twice, but both rotations read
// the SAME fixture, so it pins only the once-per-episode latch. A binder that
// read each identity once and FROZE the answer satisfies D1 completely — and
// satisfies D6 too, because a per-identity cache is argument-dependent, so
// every identity gets its own correct first answer. That mutant survived the
// ENTIRE internal/conductor package, not merely this file: the sixth rung at
// least died against a neighbouring test, this one died against nothing in the
// tree. It is a real functional defect, and it breaks BOTH transitions the
// phase exists to report. D7 changes the bytes under one identity between
// rotations, which nothing but a genuine re-read can notice.
//
// AND D8, THE SAME ARGUMENT ONE RUNG FURTHER DOWN. A binder that re-reads every
// KNOWN state but freezes the UNKNOWN one is argument-dependent AND re-reading,
// so D6 and both of D7's arms stay green — and it survived the whole tree. Its
// trigger is ordinary operation rather than a fixture: this phase runs BEFORE
// spawn, so a freshly spawned pane is routinely visited once while its scope is
// still unreadable, and under that binder it is never measured again for the
// rest of its life. D8 is the unknown -> wedged transition, the one direction
// D7 cannot cover, because both of its arms begin from a scope that reads.
//
// AND IT IS A COST FLOOR, NOT A PROOF OF UNIQUENESS. EIGHT distinct rungs of
// one defect have now been measured across two packages in this run:
//
//  1. drop the parameter                          (harness)
//  2. substitute the closure, preserving nil-ness
//  3. hardcode the identity forwarded
//  4. be the identity only on the seeded spellings
//  5. hardcode the detail string
//  6. memoize the FIRST answer                    (survived every row here)
//  7. cache PER IDENTITY, frozen thereafter       (survived the whole package)
//  8. cache only the UNKNOWN answer, per identity (survived the whole tree)
//
// Each was cheaper than the last, and each was found only AFTER the rows as
// they then stood had been iterated against
// (negative-controls-bound-families-not-the-space). Rungs 6, 7 and 8 each
// arrived on the review pass immediately after the one that had just found the
// previous set.
//
// WHAT IS AND IS NOT EXCLUDED, MEASURED RATHER THAN HOPED:
//
//   - EXCLUDED, BUT BY ACCIDENT — a wall-clock TTL cache. Measured: a 1-second
//     TTL turns both of D7's arms and D8 red. That is NOT a property anybody
//     designed in; it holds only because a rotation here completes in well
//     under a second, so any TTL longer than the row's own runtime freezes the
//     state. A refactor that slows these rows down would silently lose the
//     coverage and nothing would say so — which is exactly why it is written
//     here as an accident rather than left to read as a guarantee.
//   - NOT EXCLUDED — a FLEET-SLICE FALLBACK: reading
//     limits.ReadMemoryState(sliceDir) when the per-scope read comes back nil.
//     It survives only because no row here seeds control files at the SLICE
//     directory itself. In production ensureSlice writes a MemoryHigh there, so
//     such a binder would attribute FLEET-WIDE accounting to a single pane and
//     journal it as that pane's own wedge. Recorded here so the next reader
//     does not have to rediscover it; left open because it takes deliberately
//     reaching for a different function rather than being a patch anyone
//     drifts into.
//   - NOT EXCLUDED — a state derived from a wrong-but-argument-dependent path.
//
// NOTHING HERE CLOSES THE FAMILY. Eight rungs is the measured history of this
// one seam, not a bound on it. This file raises the price of the family; it
// does not bound it.
//
// EVERY PATH IS DERIVED, NEVER SPELLED. wiringSliceDir calls the production
// limits.SliceCgroupDir and wiringScopeDir performs limits.ScopeMemory's own
// join, so a fixture laid at a path that has drifted from the code cannot
// quietly become a fixture the code never reads — which is the shape a
// hard-coded string that happens to match today rots into.
//
// AND EVERY IDENTITY IS THE SCHEDULER'S OWN. The run id is the bead a real
// rotation claimed and the spawn token is the one that rotation MINTED, read
// back off the store after the fact; neither is a constant this file chose, so
// the fixture cannot be named from something the production path does not
// actually carry.
//
// NO ROW HERE MAY CALL t.Parallel() — see harness_test.go's header.
package conductor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
)

// -- the fixture figures -------------------------------------------------

// wiringMB is the one literal these fixtures are built from. The control files
// below are written as MB multiples rather than as pasted byte counts so that
// the number in the file and the number the journal line is asserted to carry
// are visibly the same number.
const wiringMB = int64(1024 * 1024)

// wiringFigures is one scope's accounting, in MB, and the single source both
// the fixture FILES and the assertions are generated from. Stated in MB so the
// number written into memory.current and the number the journal line is
// asserted to carry are visibly the same number.
type wiringFigures struct {
	name                               string
	currentMB, highMB, anonMB, shmemMB int64
}

// unreclaimableMB is what MemoryState.Unreclaimable must arrive at under a
// forbidden swap: anon AND shmem, not shmem alone.
func (f wiringFigures) unreclaimableMB() int64 { return f.anonMB + f.shmemMB }

// files is this scope's four control files, exactly as the kernel writes them:
// a bare byte count and a trailing newline.
func (f wiringFigures) files() map[string]string {
	return map[string]string{
		"memory.current": fmt.Sprintf("%d\n", f.currentMB*wiringMB),
		"memory.high":    fmt.Sprintf("%d\n", f.highMB*wiringMB),
		// The setting that creates the deadlock. NOT "max": a zero here is a
		// real, load-bearing value, and limits.ParseControlSize keeps the two
		// apart on purpose.
		"memory.swap.max": "0\n",
		"memory.stat":     wiringStat(f.anonMB, f.shmemMB),
	}
}

// wiringWedgedIncident is the real thing, off bead tevel-pv6gr
// (cgroup-tmpfs-swapmax-deadlock): the pane that sat in D state for fourteen
// hours accumulating no CPU.
//
// THE ARITHMETIC IS THE WHOLE POINT, and the obvious reading of it is wrong.
// shmem alone (7993) is UNDER the ceiling (8192), so a `shmem >= high` test
// would have stayed silent through the entire incident. anon + shmem is 8550,
// which is over — and it can never come down, because memory.swap.max is 0 and
// tmpfs pages are charged as shmem whose only reclaim path is swap. Forbid swap
// and they are 100% pinned: memory.current can never come under memory.high, so
// the kernel penalty-sleeps the task in __mem_cgroup_handle_over_high forever.
// memory.high does not kill, so with memory.max empty nothing ever ends it.
var wiringWedgedIncident = wiringFigures{
	name: "tevel-pv6gr, the measured incident", currentMB: 8677, highMB: 8192, anonMB: 557, shmemMB: 7993,
}

// wiringWedgedVariant is a SECOND wedged scope sharing not one figure with the
// incident above, and it is required rather than belt-and-braces.
//
// With a single wedged fixture, a checkMemoryWedges that journals a HARDCODED
// detail string — never calling Describe at all — passes D1 outright: the
// literal it would be written with is exactly the literal D1 asserts. Measured,
// not hypothesised: that mutant was planted and stayed green against a
// single-fixture D1. Two fixtures make the detail have to be a FUNCTION of the
// bytes on disk, because no one constant satisfies both. It is the same rung
// this run climbed four times over on the seam itself — drop the parameter,
// substitute the closure, hardcode the identity, be the identity only on the
// seeded spellings — arriving here on the DETAIL instead.
//
// Its own arithmetic is checked below and is deliberately marginal: 3000 + 1100
// = 4100 against a 4096 ceiling, over by 4 MB, where shmem alone (1100) is
// nowhere near it.
var wiringWedgedVariant = wiringFigures{
	name: "a second wedged scope sharing no figure with the first", currentMB: 5000, highMB: 4096, anonMB: 3000, shmemMB: 1100,
}

// wiringHealthy is D2's negative control: same forbidden swap, a residue of
// 906 + 260 = 1166 MB, comfortably under an 8192 MB ceiling.
var wiringHealthy = wiringFigures{
	name: "healthy", currentMB: 2438, highMB: 8192, anonMB: 906, shmemMB: 260,
}

// wiringStat is a realistic multi-line memory.stat body around the two counters
// that matter. The extra keys are not decoration: ParseMemoryStat takes the
// LAST occurrence of a key and skips lines it cannot parse, so a body holding
// only `anon` and `shmem` would not exercise the parser the thread actually
// runs through.
func wiringStat(anonMB, shmemMB int64) string {
	return fmt.Sprintf(
		"anon %d\n"+
			"file 274726912\n"+
			"kernel_stack 1032192\n"+
			"pagetables 25165824\n"+
			"percpu 1179648\n"+
			"sock 12288\n"+
			"shmem %d\n"+
			"file_mapped 96468992\n"+
			"file_dirty 1105920\n"+
			"file_writeback 0\n"+
			"inactive_anon %d\n"+
			"active_anon %d\n"+
			"inactive_file 158765056\n"+
			"active_file 115961856\n"+
			"unevictable 0\n"+
			"slab_reclaimable 33554432\n"+
			"slab_unreclaimable 8339456\n",
		anonMB*wiringMB, shmemMB*wiringMB, shmemMB*wiringMB, anonMB*wiringMB,
	)
}

// -- the world -----------------------------------------------------------

const (
	wiringDomain = testFleet
	wiringTab    = testTab
	wiringBeadID = "tevel-w1"
	wiringSlice  = "tevel-fleet"
)

// wiringControlGroup is the ControlGroup a fake systemctl names for the fleet
// slice — deliberately a unit path no real session has, for startup_test.go's
// own reason: every row here points Seams.CgroupRoot at a t.TempDir(), and the
// mutant those rows must kill is a cgroup root that never reaches limits, which
// would send the read to the REAL /sys/fs/cgroup at this same relative path. A
// name that cannot exist there is what makes that mutant fail rather than
// coincidentally agree.
const wiringControlGroup = "/user.slice/user-1000.slice/user@1000.service/tevel-conductor-wiring-test.slice"

// wiringResolvingRunner is a systemctl that resolves the fleet slice.
func wiringResolvingRunner() *process.RecordingRunner {
	runner := &process.RecordingRunner{}
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup"}, wiringControlGroup, 0,
	)
	return runner
}

// wiringFailingRunner is D3's: the same query, exiting non-zero, which is one
// of resolveSliceDir's five ways to answer "no slice".
func wiringFailingRunner() *process.RecordingRunner {
	runner := &process.RecordingRunner{}
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup"}, "", 1,
	)
	return runner
}

// wiringConfig is the fixture with the per-pane cgroup layer ON and a fleet
// slice NAMED — the only configuration in which resolveSliceDir, and therefore
// scope_memory, can resolve at all.
//
// Fleet.MemoryHigh is deliberately left EMPTY: ensureSlice's own gate is
// `cgroup && fleet.memory_high`, so it no-ops and these rows need no
// slice-level ceiling fixture — only the per-pane scope files the thread under
// test actually reads.
func wiringConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	cfg.Worker.Limits.Cgroup = true
	cfg.Fleet.Slice = wiringSlice
	return cfg
}

// wiringSliceDir is the fleet slice's cgroup directory under root, resolved by
// calling the PRODUCTION limits.SliceCgroupDir rather than by re-joining its
// parts here. If that function's join ever changes, this fixture moves with it
// instead of silently landing somewhere the conductor no longer reads.
func wiringSliceDir(t *testing.T, root string) string {
	t.Helper()
	dir, ok := limits.SliceCgroupDir(
		wiringSlice, limits.Platform{Run: wiringResolvingRunner()}, root,
	)
	if !ok {
		t.Fatalf("limits.SliceCgroupDir(%q, …, %q) reported not-found; the fixture cannot be placed", wiringSlice, root)
	}
	return dir
}

// wiringScopeDir is limits.ScopeMemory's OWN join, spelled with the same
// primitive it uses: filepath.Join, which cleans the joined path.
func wiringScopeDir(sliceDir, runID, token string) string {
	return filepath.Join(sliceDir, limits.ScopeUnit(runID, token)+".scope")
}

// wiringSeedDir creates a scope directory and writes the named control files
// into it. With a nil map it creates the directory and NOTHING else, which is
// D4's whole fixture.
func wiringSeedDir(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create scope dir %s: %v", dir, err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s/%s: %v", dir, name, err)
		}
	}
}

// wiringWorld is one conductor, already past ConductStart and past the rotation
// that claimed a bead and spawned its pane, plus the identity that rotation
// actually minted.
// wiringRun is one spawned run's identity, as the SCHEDULER minted it.
type wiringRun struct {
	runID string
	// token is READ BACK off the store, never chosen here. The fixture
	// directory is named from it, so a fixture can only ever sit at the path
	// the production path will look in.
	token string
}

type wiringWorld struct {
	*world
	conductor *Conductor
	root      string
	// runs are every run the opening rotation spawned, in bead order.
	runs []wiringRun
}

// runID and token are the FIRST run's, which is the only one the single-run
// rows have.
func (ww *wiringWorld) runID() string { return ww.runs[0].runID }
func (ww *wiringWorld) token() string { return ww.runs[0].token }

// assertRunSpawned is the FIXTURE-HONESTY gate on one run, and not optional.
//
// A run that never spawned, or spawned with no token, or is not on
// board.Active(), is a run the wedge phase never reaches — and a test built
// over one passes with the seam never called at all. That is the exact shape
// the fleet recorded as tests-that-exclude-their-own-subject, measured verbatim
// in this area: a memory-pressure test whose seeded bead was rejected by
// selection before pressure was ever consulted, leaving three functions at 0%
// coverage and the row green.
//
// The spawn token is READ BACK rather than chosen, which is what makes every
// fixture path in this file derive from the PRODUCTION spawn rather than from
// an identity the test picked. Every failure names the run it belongs to,
// because a helper shared across runs must not make a failure ambiguous about
// which one it was.
func assertRunSpawned(t *testing.T, w *world, board model.Board, id string) wiringRun {
	t.Helper()
	run, err := w.store.LoadRun(id)
	if err != nil {
		t.Fatalf("load run %s after the spawning rotation: %v", id, err)
	}
	if run.SpawnToken == "" {
		t.Fatalf("run %s has no spawn token after a rotation; nothing spawned, so no scope was ever named", id)
	}
	if !run.Active() {
		t.Fatalf("run %s is not active after a rotation (lifecycle %q); the wedge phase only visits board.Active()",
			id, run.Lifecycle)
	}
	var onBoard bool
	for _, active := range board.Active() {
		if active.RunID == id {
			onBoard = true
		}
	}
	if !onBoard {
		t.Fatalf("run %s is not on board.Active(); the wedge phase would never see it", id)
	}
	return wiringRun{runID: id, token: run.SpawnToken}
}

// assertUniqueTokens is the guard that keeps a multi-identity row honest: every
// run must have its OWN token, or a two-identity row is secretly a one-identity
// row.
//
// Two equal tokens resolve to ONE scope directory, which silently restores the
// single-identity shape that rungs three and four of this file's ladder
// exploited — a binder that hardcodes the identity it forwards, and one that is
// the identity only on the seeded spellings, both survive a fixture whose
// "two" panes share a scope.
func assertUniqueTokens(t *testing.T, runs []wiringRun) {
	t.Helper()
	for i := range runs {
		for j := i + 1; j < len(runs); j++ {
			if runs[i].token == runs[j].token {
				t.Fatalf("runs %s and %s share spawn token %q; they would resolve to ONE scope directory",
					runs[i].runID, runs[j].runID, runs[i].token)
			}
		}
	}
}

// newWiringWorld drives everything up to the point where a fixture can be
// placed: a registered fleet, one ready bead per beadID, ConductStart, and one
// real rotation that claims them, spawns their panes and mints their spawn
// tokens.
//
// A token cannot be known before this: it is minted inside the spawn. That is
// why fixtures are laid BETWEEN two rotations rather than before the first —
// and it is the stronger arrangement, because each directory is then named from
// the identity the scheduler itself carries rather than from one this file
// invented and hoped matched.
//
// checkMemoryWedges runs BEFORE spawn in the phase order, so the first rotation
// never consults the seam for these runs — board.Active() is still empty when
// the phase runs. The rotation a caller drives afterwards is the first one that
// sees them.
//
// With no beadID given it seeds exactly one, wiringBeadID. Passing two spawns
// two runs in ONE world under ONE binder, which is the whole fixture D6 needs
// and which nothing else here does; cfg.Zellij.MaxPanes is 2 in the base
// fixture, so two is also the most this world can hold.
func newWiringWorld(t *testing.T, runner *process.RecordingRunner, root string, beadIDs ...string) *wiringWorld {
	t.Helper()
	if len(beadIDs) == 0 {
		beadIDs = []string{wiringBeadID}
	}
	cfg := wiringConfig(t)
	if len(beadIDs) > cfg.Zellij.MaxPanes {
		t.Fatalf("asked for %d runs but max_panes is %d; not all of them would spawn", len(beadIDs), cfg.Zellij.MaxPanes)
	}
	w := buildWorld(t, cfg, worldPlatform(limits.Platform{Run: runner}), worldCgroupRoot(root))
	registerFleet(t, cfg, wiringDomain, wiringTab, nil, fleets.SourceServe)
	ready := make([]beads.Record, 0, len(beadIDs))
	for _, id := range beadIDs {
		ready = append(ready, beads.Bead(id, "wedge target", beads.WithLabels([]any{"auto", "domain:" + wiringDomain})))
	}
	cycleReady(t, &cfg, w, ready...)

	c := New(cfg, w.store, w.seams, false, false)
	if err := c.ConductStart(); err != nil {
		t.Fatalf("ConductStart: %v", err)
	}
	if err := c.Rotate(nil, 0); err != nil {
		t.Fatalf("first Rotate: %v", err)
	}

	board, err := w.store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	runs := make([]wiringRun, 0, len(beadIDs))
	for _, id := range beadIDs {
		run := assertRunSpawned(t, w, board, id)
		// The pane's wrapper reporting in, exactly as the scheduler package's
		// own wedge fixture does — a live run rather than one that spawned and
		// never spoke.
		if _, err := w.store.Record(
			id, events.WorkerStarted,
			map[string]any{"pid": 4242, "spawn": run.token}, events.ActorWorker,
		); err != nil {
			t.Fatalf("record worker.started for %s: %v", id, err)
		}
		runs = append(runs, run)
	}
	assertUniqueTokens(t, runs)

	// Nothing more to claim: later rotations must observe the runs that exist,
	// not spawn another.
	w.beads.ReadyBeads = nil

	return &wiringWorld{world: w, conductor: c, root: root, runs: runs}
}

// rotate drives one more real rotation, which is one real Scheduler.Tick, which
// is one real pass through checkMemoryWedges.
func (ww *wiringWorld) rotate(t *testing.T) {
	t.Helper()
	if err := ww.conductor.Rotate(nil, 0); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
}

// scopeMemory is the seam THE SCHEDULER ITSELF HOLDS — never w.scopeMemories,
// the merely-recorded argument. The distinction was measured on this very run:
// a harness that substitutes a hollow closure for scheduler.Options.ScopeMemory
// while preserving nil-ness leaves the recorded argument genuine and passed a
// zero-finding review, because the non-emptiness proof had been applied to the
// recorded argument instead of to the object checkMemoryWedges actually calls.
func (ww *wiringWorld) scopeMemory(t *testing.T) scheduler.ScopeMemoryFunc {
	t.Helper()
	if len(ww.fleets) != 1 {
		t.Fatalf("fleets built = %d, want exactly 1", len(ww.fleets))
	}
	return ww.fleets[0].sched.ScopeMemory
}

// wiringWedgeRecords is every run.memory_wedged record on ONE run's own
// journal.
//
// Per-run, not the scheduler's shared journal: "a wedge was journalled" and "a
// wedge was journalled AGAINST THIS RUN" are different claims, and only the
// second one says the phase identified the pane it measured.
func wiringWedgeRecords(t *testing.T, ww *wiringWorld) []map[string]any {
	t.Helper()
	return wiringWedgeRecordsFor(t, ww, ww.runID())
}

// wiringWedgeRecordsFor is the same, for a named run — what a multi-run row
// needs, since "somebody was journalled" is not the claim.
func wiringWedgeRecordsFor(t *testing.T, ww *wiringWorld, runID string) []map[string]any {
	t.Helper()
	return wiringRecordsFor(t, ww, runID, events.RunMemoryWedged)
}

// wiringRecordsFor is every record of ONE event on ONE run's own journal.
//
// Generalised over the event name because this phase writes a PAIR — the wedge
// and its retraction — and a file that can only read half of it can only prove
// half of it.
func wiringRecordsFor(t *testing.T, ww *wiringWorld, runID, event string) []map[string]any {
	t.Helper()
	records, err := journal.Read(ww.store.JournalPath(runID))
	if err != nil {
		t.Fatalf("read run %s journal: %v", runID, err)
	}
	var found []map[string]any
	for _, record := range records {
		if record.Event == event {
			found = append(found, record.Data)
		}
	}
	return found
}

// wiringWedgeActions is every "memory-wedged" action across every TickReport
// the conductor rendered — the report side of the same phase, observed on the
// conductor's own output rather than in the store.
func wiringWedgeActions(ww *wiringWorld) []scheduler.Action {
	return wiringActionsOfKind(ww, "memory-wedged")
}

// wiringActionsOfKind is the same for either half of the pair.
func wiringActionsOfKind(ww *wiringWorld, kind string) []scheduler.Action {
	var found []scheduler.Action
	for _, report := range ww.rec.reports {
		for _, action := range report.Actions {
			if action.Kind == kind {
				found = append(found, action)
			}
		}
	}
	return found
}

// wiringDetail is one record's detail string, or a test failure.
func wiringDetail(t *testing.T, record map[string]any) string {
	t.Helper()
	detail, ok := record["detail"].(string)
	if !ok {
		t.Fatalf("%s record carries no string detail: %#v", events.RunMemoryWedged, record)
	}
	return detail
}

// -- D1: THE THREAD ------------------------------------------------------

// TestWiringAWedgedScopeOnDiskArrivesInTheRunsJournal is the row everything
// else in this run is trusting.
//
// Four bytes-on-disk facts (current, high, swap.max, and memory.stat's anon and
// shmem) become one journal line whose text names all of them. Nothing in the
// middle is stubbed: the directory is named by limits.SliceCgroupDir and
// limits.ScopeUnit, opened by limits.ReadMemoryState through ConductStart's own
// binder, parsed by limits.ParseControlSize and limits.ParseMemoryStat,
// arithmetic'd by MemoryState.Unreclaimable and rendered by
// MemoryState.Describe, judged by MemoryState.Wedged inside
// scheduler.checkMemoryWedges during a real tick, and written by store.Record.
//
// EVERY ASSERTED NUMBER IS UNFORGEABLE BY THE WIRING. Each row's figures exist
// nowhere but in the fixture files that row wrote a moment earlier; there is no
// default, no constant and no fallback anywhere on the path that could produce
// them, and the two rows share not one figure, so no hardcoded detail string
// can satisfy both. That is what makes this a measurement rather than a
// read-back reporting success.
func TestWiringAWedgedScopeOnDiskArrivesInTheRunsJournal(t *testing.T) {
	for _, figures := range []wiringFigures{wiringWedgedIncident, wiringWedgedVariant} {
		t.Run(figures.name, func(t *testing.T) {
			// The arithmetic this whole capability turns on, asserted on the
			// FIXTURE before anything reads it: the residue is over the
			// ceiling, and shmem alone is not. A fixture that failed the
			// second half would let a `shmem >= high` implementation pass.
			if figures.unreclaimableMB() < figures.highMB {
				t.Fatalf("fixture %+v is not wedged; this row would prove nothing", figures)
			}
			if figures.shmemMB >= figures.highMB {
				t.Fatalf("fixture %+v is wedged on shmem ALONE; the anon term would go unexercised", figures)
			}

			root := t.TempDir()
			ww := newWiringWorld(t, wiringResolvingRunner(), root)

			scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())
			wiringSeedDir(t, scopeDir, figures.files())

			// A PRECONDITION, not the proof: the seam the scheduler holds is
			// bound and finds this fixture. Asserted separately so that a
			// failure below is legible as "the phase did not journal it"
			// rather than as "the fixture was never reachable" — the two have
			// opposite fixes.
			reader := ww.scopeMemory(t)
			if reader == nil {
				t.Fatal("the scheduler's own ScopeMemory is nil; ConductStart bound nothing, or MakeScheduler dropped it")
			}
			state := reader(ww.runID(), ww.token())
			if state == nil {
				t.Fatalf("ScopeMemory(%q, %q) = nil; the fixture at %s is not the directory the bound seam reads",
					ww.runID(), ww.token(), scopeDir)
			}
			if !state.Wedged() {
				t.Fatalf("the seeded fixture does not read as wedged: %+v", *state)
			}

			ww.rotate(t)

			records := wiringWedgeRecords(t, ww)
			if len(records) != 1 {
				t.Fatalf("run %s journal holds %d %s records, want exactly 1",
					ww.runID(), len(records), events.RunMemoryWedged)
			}
			detail, ok := records[0]["detail"].(string)
			if !ok {
				t.Fatalf("%s record carries no string detail: %#v", events.RunMemoryWedged, records[0])
			}
			for _, want := range []string{
				fmt.Sprintf("unreclaimable %d MB", figures.unreclaimableMB()),
				fmt.Sprintf("anon %d", figures.anonMB),
				fmt.Sprintf("shmem %d", figures.shmemMB),
				fmt.Sprintf("MemoryHigh %d MB", figures.highMB),
				fmt.Sprintf("current %d MB", figures.currentMB),
			} {
				if !strings.Contains(detail, want) {
					t.Errorf("detail = %q, want it to contain %q — a number that can only have come from the fixture FILE",
						detail, want)
				}
			}

			// The same phase's other output: the conductor rendered a report
			// naming this run. A journal write with no report line would mean
			// the pane is wedged and nobody watching the fleet is told.
			actions := wiringWedgeActions(ww)
			if len(actions) != 1 || actions[0].RunID != ww.runID() {
				t.Fatalf("memory-wedged actions on the rendered reports = %#v, want exactly one for %s", actions, ww.runID())
			}
			if !strings.Contains(actions[0].Detail, fmt.Sprintf("current %d MB", figures.currentMB)) {
				t.Errorf("report action detail = %q, want the fixture's own current figure", actions[0].Detail)
			}

			// CROSS-TICK, and deliberately so. The wedge is a persisted LATCH
			// written once per EPISODE, not once per tick — the journal is
			// re-read under a lock to compute each next seq, so a line every
			// tick makes every later append more expensive. A single-rotation
			// version of this row would pass against an implementation that
			// re-journals forever, which is
			// tests-that-exclude-their-own-subject's tenth shape.
			ww.rotate(t)
			if again := wiringWedgeRecords(t, ww); len(again) != 1 {
				t.Fatalf("after a second rotation the journal holds %d %s records, want still exactly 1: "+
					"the latch is per-episode", len(again), events.RunMemoryWedged)
			}
		})
	}
}

// -- D2: THE NEGATIVE CONTROL --------------------------------------------

// TestWiringAHealthyScopeOnDiskJournalsNothing is the row that makes D1 mean
// something.
//
// Identical world, identical wiring, identical path — only the numbers in the
// files differ. Without it, D1 passes just as well against an implementation
// that journals a wedge for every active run unconditionally, having read
// nothing at all.
//
// The seam is asserted to return a real, non-nil, NOT-wedged state, so the
// silence is attributable to the arithmetic rather than to an unreadable scope
// — which is the same silence D4 produces for an entirely different reason.
func TestWiringAHealthyScopeOnDiskJournalsNothing(t *testing.T) {
	root := t.TempDir()
	ww := newWiringWorld(t, wiringResolvingRunner(), root)

	scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())
	wiringSeedDir(t, scopeDir, wiringHealthy.files())

	reader := ww.scopeMemory(t)
	if reader == nil {
		t.Fatal("the scheduler's own ScopeMemory is nil; there is nothing for this row to control for")
	}
	state := reader(ww.runID(), ww.token())
	if state == nil {
		t.Fatalf("ScopeMemory(%q, %q) = nil; this row must silence a scope that WAS read, not one that was not",
			ww.runID(), ww.token())
	}
	if state.Wedged() {
		t.Fatalf("the healthy fixture reads as wedged: %+v", *state)
	}
	// The number that proves this is the HEALTHY fixture and not a stale
	// wedged one left over from another row's tmpdir.
	if !strings.Contains(state.Describe(), fmt.Sprintf("current %d MB", wiringHealthy.currentMB)) {
		t.Fatalf("state.Describe() = %q, want the healthy fixture's own current figure", state.Describe())
	}

	ww.rotate(t)

	if records := wiringWedgeRecords(t, ww); len(records) != 0 {
		t.Fatalf("run %s journal holds %d %s records, want none: %d + %d MB is under a %d MB ceiling",
			ww.runID(), len(records), events.RunMemoryWedged,
			wiringHealthy.anonMB, wiringHealthy.shmemMB, wiringHealthy.highMB)
	}
	if actions := wiringWedgeActions(ww); len(actions) != 0 {
		t.Fatalf("memory-wedged actions = %#v, want none", actions)
	}
}

// -- D6: TWO IDENTITIES THROUGH ONE BINDER -------------------------------

// wiringSecondBeadID is D6's second run. Sorts AFTER wiringBeadID, so the
// wedge phase — which visits board.Active() in sorted order — asks about the
// first run first. That ordering is what makes a binder caching its FIRST
// answer hand the wrong state to THIS run rather than the other way round.
const wiringSecondBeadID = "tevel-w2"

// TestWiringTwoRunsAreMeasuredIndependentlyThroughOneBoundSeam is the row that
// makes this file's charter true rather than merely claimed.
//
// WHAT IT EXISTS FOR, precisely. Every other row here builds a fresh world and
// asks the bound seam about exactly ONE (runID, token) pair — the precondition
// read and the real tick's read use the same identity. A binder that MEMOIZES
// its first answer and returns it for every later call is therefore
// indistinguishable from a correct one, from this file alone: it is correct for
// whichever pane is asked first, forever. That mutant leaves every other
// TestWiring row green. A file whose stated job is to be the standalone,
// package-blind proof of the thread cannot depend on an adjacent file it does
// not own to exclude a defect, so the property moves in here.
//
// THE PROPERTY HAS TO HOLD THROUGH ONE BINDER INSTANCE. Two worlds each asking
// once would not catch this — each would memoize its own single identity and
// answer it correctly. So this row spawns TWO runs into ONE world under ONE
// ConductStart, and asks the ONE bound closure about both, in order.
//
// BOTH IDENTITIES COME FROM THE PRODUCTION PATH. Neither run id/token pair is
// chosen here: both beads are claimed and spawned by the same real rotation,
// and both tokens are read back off the store afterwards, with newWiringWorld
// asserting the two differ (equal tokens would collapse the two scopes onto one
// directory and silently restore the one-identity shape). Nothing was given up
// to get the second identity — cfg.Zellij.MaxPanes is 2, so the base fixture
// already holds exactly the two panes this needs.
//
// THE TWO FIXTURES DISAGREE IN BOTH DIRECTIONS, which is what makes the
// assertions cheap and total: the first run is WEDGED and the second is
// HEALTHY. A memoizing binder fails three separate ways — the second direct
// read comes back wedged with the first's numbers, the second run gets a
// run.memory_wedged record it must not have, and the rendered report names two
// panes instead of one.
//
// A COST FLOOR, NOT A PROOF OF UNIQUENESS — see the file header for the full
// list. This row is the sixth rung's grave, and it is explicitly NOT the
// family's: two identities through one binder does not exclude a binder that
// caches PER IDENTITY, which is exactly the seventh rung that arrived on the
// next review pass and which [TestWiringAScopeIsReReadEachTickSoBothTransitionsAreReported]
// exists to kill. This row raises the price; nothing here closes the family.
func TestWiringTwoRunsAreMeasuredIndependentlyThroughOneBoundSeam(t *testing.T) {
	root := t.TempDir()
	ww := newWiringWorld(t, wiringResolvingRunner(), root, wiringBeadID, wiringSecondBeadID)
	if len(ww.runs) != 2 {
		t.Fatalf("runs = %#v, want two: this row is about one binder serving two panes", ww.runs)
	}
	first, second := ww.runs[0], ww.runs[1]

	sliceDir := wiringSliceDir(t, root)
	wiringSeedDir(t, wiringScopeDir(sliceDir, first.runID, first.token), wiringWedgedIncident.files())
	wiringSeedDir(t, wiringScopeDir(sliceDir, second.runID, second.token), wiringHealthy.files())

	// ONE closure, captured once and used for both reads. Re-fetching it
	// between calls would let a per-call rebuild hide the very caching this
	// row exists to exclude.
	reader := ww.scopeMemory(t)
	if reader == nil {
		t.Fatal("the scheduler's own ScopeMemory is nil; there is no binder for this row to interrogate")
	}

	firstState := reader(first.runID, first.token)
	if firstState == nil {
		t.Fatalf("ScopeMemory(%q, %q) = nil; the first run's fixture is not where the bound seam reads",
			first.runID, first.token)
	}
	if !firstState.Wedged() ||
		!strings.Contains(firstState.Describe(), fmt.Sprintf("current %d MB", wiringWedgedIncident.currentMB)) {
		t.Fatalf("the first run reads as %q, want the WEDGED fixture's own figures", firstState.Describe())
	}

	// THE SECOND CALL ON THE SAME CLOSURE. A memoizing binder answers this
	// with the wedged state above.
	secondState := reader(second.runID, second.token)
	if secondState == nil {
		t.Fatalf("ScopeMemory(%q, %q) = nil; the second run's fixture is not where the bound seam reads",
			second.runID, second.token)
	}
	if secondState.Wedged() {
		t.Fatalf("the second run reads as WEDGED (%q) though its fixture is healthy — the binder is answering the "+
			"FIRST identity's scope for a second pane", secondState.Describe())
	}
	if !strings.Contains(secondState.Describe(), fmt.Sprintf("current %d MB", wiringHealthy.currentMB)) {
		t.Fatalf("the second run reads as %q, want its OWN fixture's current %d MB — a binder that caches its first "+
			"answer, or ignores its arguments, produces exactly this",
			secondState.Describe(), wiringHealthy.currentMB)
	}

	ww.rotate(t)

	// And the same distinction through the REAL tick, which visits both runs
	// in one pass over board.Active() using that same one closure.
	firstRecords := wiringWedgeRecordsFor(t, ww, first.runID)
	if len(firstRecords) != 1 {
		t.Fatalf("run %s journal holds %d %s records, want exactly 1", first.runID, len(firstRecords), events.RunMemoryWedged)
	}
	if detail := wiringDetail(t, firstRecords[0]); !strings.Contains(
		detail, fmt.Sprintf("current %d MB", wiringWedgedIncident.currentMB),
	) {
		t.Errorf("run %s detail = %q, want its own fixture's current figure", first.runID, detail)
	}
	if secondRecords := wiringWedgeRecordsFor(t, ww, second.runID); len(secondRecords) != 0 {
		t.Fatalf("run %s journal holds %d %s records, want none: its scope is healthy, and a wedge here means the "+
			"phase measured the OTHER pane's cgroup and attributed it to this one",
			second.runID, len(secondRecords), events.RunMemoryWedged)
	}
	actions := wiringWedgeActions(ww)
	if len(actions) != 1 || actions[0].RunID != first.runID {
		t.Fatalf("memory-wedged actions = %#v, want exactly one, for %s", actions, first.runID)
	}
}

// -- D7: THE SAME IDENTITY, RE-READ ACROSS TICKS -------------------------

// TestWiringAScopeIsReReadEachTickSoBothTransitionsAreReported is the row that
// requires the binder to actually GO BACK TO DISK.
//
// WHAT IT PROVES THAT D1 CANNOT. D1 also rotates twice — but both of its
// rotations read the SAME fixture, so it pins only the once-per-episode latch
// (a wedge is journalled once per episode, not once per tick). A binder that
// read each identity's scope once and then froze the answer forever satisfies
// D1 completely, and satisfies D6 too, because a per-identity cache is
// argument-dependent: every identity gets its own correct FIRST answer. Here
// the bytes under ONE identity CHANGE between two rotations, and nothing but a
// genuine re-read can notice.
//
// IT IS A REAL FUNCTIONAL DEFECT, NOT A THEORETICAL ONE. The scope is read
// inside the per-tick loop, so a frozen state breaks BOTH
// transitions this phase exists to report, and both are exercised below:
//
//   - wedged -> healthy: the pane recovers and run.memory_recovered is never
//     written, so the latch stays set forever and the journal keeps saying a
//     pane is deadlocked long after it stopped being.
//   - healthy -> wedged: the pane wedges AFTER its first read and
//     run.memory_wedged is never written AT ALL — the incident this whole
//     capability exists to catch, silently missed, with every read-back
//     reporting success.
//
// THE RECOVERY HALF HAS NO OTHER END-TO-END PROOF ANYWHERE.
// `grep -rn RunMemoryRecovered internal/conductor` finds nothing else, and
// internal/scheduler's own TestMemoryWedgeRecoveryRetractsTheWedge drives
// sequenceReader(memWedged, memHealthy) — an INJECTED seam that returns a
// different state per call by construction, which is precisely the thing that
// cannot exercise the real binder's re-read. The transition is only observable
// against a real binder over real files that change, which is this file's whole
// remit.
func TestWiringAScopeIsReReadEachTickSoBothTransitionsAreReported(t *testing.T) {
	for _, tt := range []struct {
		name string
		// before is what the scope holds for the first rotation, after is what
		// it is OVERWRITTEN with — same directory, same identity, same binder.
		before, after wiringFigures
		// wantEvent is the event the SECOND rotation must journal, and
		// wantAction its counterpart on the rendered report.
		wantEvent, wantAction string
		// wedgesAfterFirst is the starting state the first rotation must
		// establish: the wedged arm has to actually latch before there is
		// anything for the second rotation to retract.
		wedgesAfterFirst int
	}{
		{
			name:   "wedged then healthy journals the recovery",
			before: wiringWedgedIncident, after: wiringHealthy,
			wantEvent: events.RunMemoryRecovered, wantAction: "memory-recovered",
			wedgesAfterFirst: 1,
		},
		{
			name:   "healthy then wedged journals the wedge",
			before: wiringHealthy, after: wiringWedgedIncident,
			wantEvent: events.RunMemoryWedged, wantAction: "memory-wedged",
			wedgesAfterFirst: 0,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			ww := newWiringWorld(t, wiringResolvingRunner(), root)
			scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())

			wiringSeedDir(t, scopeDir, tt.before.files())
			ww.rotate(t)
			if got := len(wiringWedgeRecords(t, ww)); got != tt.wedgesAfterFirst {
				t.Fatalf("after the first rotation: %d %s records, want %d — the starting state is wrong, "+
					"so the transition below would prove nothing", got, events.RunMemoryWedged, tt.wedgesAfterFirst)
			}
			// Whatever the transition is expected to journal must NOT have
			// been journalled yet, or the assertion after it proves nothing.
			if got := wiringRecordsFor(t, ww, ww.runID(), tt.wantEvent); len(got) != 0 {
				t.Fatalf("after the first rotation: %d %s records, want none before the transition", len(got), tt.wantEvent)
			}

			// THE SAME DIRECTORY, REWRITTEN. Not a new scope, not a new
			// identity, not a new world: only the bytes change. A binder
			// holding a per-identity cache returns its frozen first answer
			// here and journals nothing.
			wiringSeedDir(t, scopeDir, tt.after.files())

			ww.rotate(t)

			records := wiringRecordsFor(t, ww, ww.runID(), tt.wantEvent)
			if len(records) != 1 {
				t.Fatalf("after the transition rotation: %d %s records, want 1 — either the binder never re-read "+
					"the scope, or the phase does not journal this transition; either way the pane's change of "+
					"state was never noticed", len(records), tt.wantEvent)
			}
			if actions := wiringActionsOfKind(ww, tt.wantAction); len(actions) != 1 || actions[0].RunID != ww.runID() {
				t.Fatalf("%s actions on the rendered reports = %#v, want exactly one for %s",
					tt.wantAction, actions, ww.runID())
			}

			// A THIRD rotation, over the unchanged post-transition fixture:
			// the pair is written once per EPISODE, so the transition must not
			// re-journal on every later tick.
			ww.rotate(t)
			if again := wiringRecordsFor(t, ww, ww.runID(), tt.wantEvent); len(again) != 1 {
				t.Fatalf("after a third rotation: %d %s records, want still 1 — the pair is per-episode, not per-tick",
					len(again), tt.wantEvent)
			}
		})
	}
}

// -- D8: UNKNOWN ONCE IS NOT UNKNOWN FOREVER -----------------------------

// TestWiringAScopeUnreadableOnItsFirstVisitIsStillMeasuredLater closes the
// eighth rung: a binder that re-reads every KNOWN state but memoizes the
// UNKNOWN (nil) one, per identity.
//
// It is the most plausible mutant in the whole family — "stop hammering a scope
// that is not there" is an optimisation somebody drifts into, not one they have
// to reach for. It is argument-dependent, so D6 stays green; it re-reads every
// known state, so BOTH of D7's arms stay green (each starts from a readable
// scope); and it survives `go test -race -count=1 ./...` over the entire tree.
//
// AND ITS TRIGGER IS ORDINARY OPERATION, NOT A CONTRIVED FIXTURE. This phase
// runs BEFORE spawn in the tick order, so a freshly spawned pane is routinely
// visited once while its scope is still unreadable — the scope directory has
// not appeared yet, or the memory controller has not been delegated yet. Under
// this mutant that pane is never measured again for the rest of its life, and
// its wedge is never noticed. That is #609's shape exactly: a capability
// reporting success forever against something it stopped looking at.
//
// The row is deliberately minimal. One identity, one transition, from genuinely
// UNKNOWN to WEDGED — the direction D7 cannot cover, because both of its arms
// begin from a scope that reads.
func TestWiringAScopeUnreadableOnItsFirstVisitIsStillMeasuredLater(t *testing.T) {
	root := t.TempDir()
	ww := newWiringWorld(t, wiringResolvingRunner(), root)
	scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())

	// NOTHING IS SEEDED YET. The scope directory does not exist, which is the
	// honest state of a pane whose scope systemd has not created — not an
	// empty directory standing in for one.
	if _, err := os.Stat(scopeDir); !os.IsNotExist(err) {
		t.Fatalf("scope dir %s must NOT exist for this row's first rotation (stat err = %v)", scopeDir, err)
	}

	// FIXTURE HONESTY: the first read really is unknown, and it is unknown
	// because the scope is absent rather than because the seam is unbound —
	// which is D3's condition, not this one.
	reader := ww.scopeMemory(t)
	if reader == nil {
		t.Fatal("the scheduler's own ScopeMemory is nil; this row is about a check that IS on and finds nothing yet")
	}
	if state := reader(ww.runID(), ww.token()); state != nil {
		t.Fatalf("ScopeMemory before the scope exists = %v, want nil", state)
	}

	ww.rotate(t)
	if got := len(wiringWedgeRecords(t, ww)); got != 0 {
		t.Fatalf("after the unknown rotation: %d %s records, want none — an unreadable scope is not a wedged one",
			got, events.RunMemoryWedged)
	}

	// THE SCOPE APPEARS, wedged, at the same derived path under the same
	// identity. A binder that cached its first UNKNOWN answer never notices.
	wiringSeedDir(t, scopeDir, wiringWedgedIncident.files())

	ww.rotate(t)

	records := wiringWedgeRecords(t, ww)
	if len(records) != 1 {
		t.Fatalf("after the scope appeared: %d %s records, want exactly 1 — a pane whose scope was unreadable on its "+
			"FIRST visit must still be measured on its next one, or it is never measured again for the rest of its life",
			len(records), events.RunMemoryWedged)
	}
	if detail := wiringDetail(t, records[0]); !strings.Contains(
		detail, fmt.Sprintf("current %d MB", wiringWedgedIncident.currentMB),
	) {
		t.Errorf("detail = %q, want the fixture's own current figure", detail)
	}
	if actions := wiringWedgeActions(ww); len(actions) != 1 || actions[0].RunID != ww.runID() {
		t.Fatalf("memory-wedged actions = %#v, want exactly one for %s", actions, ww.runID())
	}
}

// -- D3: THE OFF ARM -----------------------------------------------------

// TestWiringAnUnresolvableSliceLeavesTheCheckOffRatherThanBlind pins the
// difference between "measured nothing" and "was never switched on".
//
// The WEDGED fixture is on disk at exactly the path a resolving world would
// read, so the silence below cannot be explained by an absent fixture. What
// differs is that systemctl fails the ControlGroup query, so resolveSliceDir
// reports not-found and ConductStart's `if ok` binds NOTHING.
//
// nil is load-bearing here and must not be softened into a default. A nil
// scopeMemory means "this fleet has no per-pane scopes, so the check is OFF". A
// default would point the check at an unresolved directory and read a scope
// that does not exist — which is precisely the shape #609 shipped: a
// fleet-scoped probe reading an empty cgroup and reporting 0.00, weaker than
// what it replaced, with every read-back saying success.
func TestWiringAnUnresolvableSliceLeavesTheCheckOffRatherThanBlind(t *testing.T) {
	root := t.TempDir()
	ww := newWiringWorld(t, wiringFailingRunner(), root)

	// Laid at the path the RESOLVING world would read (wiringSliceDir uses its
	// own resolving runner), so this row is genuinely the same fixture as D1's
	// with only the resolution failing.
	scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())
	wiringSeedDir(t, scopeDir, wiringWedgedIncident.files())
	if _, err := os.Stat(filepath.Join(scopeDir, "memory.current")); err != nil {
		t.Fatalf("the wedged fixture is not on disk, so this row proves nothing: %v", err)
	}

	// Asserted SEPARATELY from the silence below, which is the whole point of
	// this row: nothing was journalled BECAUSE the seam is nil.
	if len(ww.scopeMemories) != 1 {
		t.Fatalf("world.scopeMemories = %#v, want exactly one entry", ww.scopeMemories)
	}
	if ww.scopeMemories[0] != nil {
		t.Fatal("the scopeMemory handed to MakeScheduler is non-nil; want nil when the slice cannot resolve")
	}
	if ww.scopeMemory(t) != nil {
		t.Fatal("the scheduler's own ScopeMemory is non-nil; want nil when the slice cannot resolve")
	}

	ww.rotate(t)

	if records := wiringWedgeRecords(t, ww); len(records) != 0 {
		t.Fatalf("run %s journal holds %d %s records, want none: the check is off", ww.runID(), len(records), events.RunMemoryWedged)
	}
	if actions := wiringWedgeActions(ww); len(actions) != 0 {
		t.Fatalf("memory-wedged actions = %#v, want none", actions)
	}
}

// -- D4: THE EMPTY-CGROUP TRAP -------------------------------------------

// TestWiringAnEmptyScopeDirectoryIsUnknownNotHealthyAndNotWedged is the direct
// analogue of PR #609's defect, transplanted onto this thread.
//
// There, a slice was created, given a MemoryHigh, read back as `applied` — and
// stayed EMPTY, so the probe pointed at it measured 0.00 forever and every gate
// downstream reported success against a cgroup constraining nothing. Here the
// scope directory EXISTS and holds no control files, which is a real condition:
// a scope collected between the tick deciding to look and the read landing, or
// a host where the memory controller was never delegated.
//
// The required answer is UNKNOWN — no record, no error, no crash — and it is
// asserted to be DISTINGUISHABLE FROM BOTH neighbours. It is not D1: nothing is
// journalled. It is not D3: the seam is bound and non-nil, so the check is on
// and looking. An implementation that read an empty directory as "healthy" and
// one that read it as "wedged" would each be silently wrong in one direction,
// and only the pair of assertions below separates them from being right.
func TestWiringAnEmptyScopeDirectoryIsUnknownNotHealthyAndNotWedged(t *testing.T) {
	root := t.TempDir()
	ww := newWiringWorld(t, wiringResolvingRunner(), root)

	scopeDir := wiringScopeDir(wiringSliceDir(t, root), ww.runID(), ww.token())
	wiringSeedDir(t, scopeDir, nil) // the directory, and nothing in it

	entries, err := os.ReadDir(scopeDir)
	if err != nil {
		t.Fatalf("the scope directory must EXIST for this row: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("scope dir %s holds %d entries, want it empty", scopeDir, len(entries))
	}

	// UNLIKE D3: the seam is bound. The check is on, it is pointed at this
	// directory, and it looked.
	reader := ww.scopeMemory(t)
	if reader == nil {
		t.Fatal("the scheduler's own ScopeMemory is nil; this row is about a check that IS on and finds nothing")
	}
	state := reader(ww.runID(), ww.token())
	if state != nil {
		t.Fatalf("ScopeMemory over an empty scope dir = %+v, want nil: a directory with no control files is UNKNOWN, "+
			"and reading it as a zeroed state is exactly PR #609's empty-slice-reads-0.00", *state)
	}

	ww.rotate(t)

	// UNLIKE D1: nothing is journalled, and the rotation did not fail.
	if records := wiringWedgeRecords(t, ww); len(records) != 0 {
		t.Fatalf("run %s journal holds %d %s records, want none: an unreadable scope is not a wedged one",
			ww.runID(), len(records), events.RunMemoryWedged)
	}
	if actions := wiringWedgeActions(ww); len(actions) != 0 {
		t.Fatalf("memory-wedged actions = %#v, want none", actions)
	}
	if code := ww.conductor.ExitCode(); code != 0 {
		t.Fatalf("conductor exit code = %d, want 0: an unknown scope must not fail the tick", code)
	}
}
