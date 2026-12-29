//go:build integration

package itest_test

// Seam 6 — provider throttling and reload safety: real compiled `lotan`
// driving a real Git checkout with the headless (detached-subprocess) pane
// backend, the typed bd / gh / pi / agy shims and a stand-in harness
// executable (`claude` / `codex`) that records the argv it was launched with
// and prints a scripted screen. Every journey runs the way an operator's
// machine does (`lotan drain add`, `lotan tick`, `lotan loop`, `lotan fallback`,
// `lotan status`) and is observed through the tick report, the CLI's JSON
// documents, the scheduler's journals and ledgers on disk, and the harness
// stand-in's recorded argv.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/worker"
)

// Fixtures under testdata/throttle/.
const (
	thrAdapterFixture        = "testdata/throttle/adapter.toml"
	thrTiersFixture          = "testdata/throttle/tiers.toml"
	thrTiersDowngraded       = "testdata/throttle/tiers-downgraded.toml"
	thrTiersHatchDowngraded  = "testdata/throttle/tiers-hatch-downgraded.toml"
	thrTiersRepoPath         = ".lotan/adapters/tiers.toml"
	thrProviderUltra         = "google-ai-ultra"
	thrProviderAnthropic     = "anthropic"
	thrAllowanceHoldFileName = "provider-allowance-hold.json"
	thrRateLimitHoldFileName = "provider-429-hold.json"
)

// ---- the world ---------------------------------------------------------------

// thrOpts shapes a throttle world.
type thrOpts struct {
	// harness is the [worker] harness: "claude" or "codex".
	harness string
	// authKeys is [usage] auth_keys, in order.
	authKeys []string
	// beads are the open beads the bd shim starts with.
	beads []BdBead
	// screens are the screens the harness stand-in prints, by run id.
	screens map[string]string
	// stall turns on a fast stalled-pane check (a screen frozen for one second).
	// A pane can only be judged stalled once its worker.started follows the
	// scheduler's run.spawned, which a fast pane does not guarantee (it can
	// start first, under -race especially), so a stall scenario also gates
	// each pane's start: the wrapper holds until openGate(run).
	stall bool
}

// thrWorld is a conductor world whose Build panes run a stand-in claude or
// codex executable, under a tier ladder the scenario controls.
type thrWorld struct {
	*condWorld
	// HarnessDir holds the stand-in executable, its recorded argv and screens.
	HarnessDir string
}

// thrHarnessScript is the stand-in agent: it records its argv (one argument
// per line) in <run>.argv, paints <run>.screen when the scenario scripted one,
// and then sits at its prompt like a harness waiting for input.
func thrHarnessScript(dir string) string {
	q := shellQuote(dir)
	return "#!/bin/sh\n" +
		// Written aside and renamed, so a reader never sees a half-written argv.
		`for a in "$@"; do printf '%s\n' "$a"; done > ` + q + `/"$LOTAN_RUN".argv.tmp` + "\n" +
		`mv ` + q + `/"$LOTAN_RUN".argv.tmp ` + q + `/"$LOTAN_RUN".argv` + "\n" +
		`if [ -f ` + q + `/"$LOTAN_RUN".screen ]; then cat ` + q + `/"$LOTAN_RUN".screen; fi` + "\n" +
		"exec sleep 600\n"
}

// thrWorkerTable is the [worker] table for harness: its stand-in executable
// (a literal absolute path to claude or codex, as the config accepts) with the
// {model} and {effort} placeholders the tier ladder resolves.
func thrWorkerTable(t testing.TB, harness, dir string, gated bool) string {
	t.Helper()
	exe := filepath.Join(dir, harness)
	writeFile(t, exe, thrHarnessScript(dir), 0o755)
	var argv []string
	switch harness {
	case "claude":
		argv = []string{exe, "--model", "{model}", "--effort", "{effort}"}
	case "codex":
		argv = []string{exe, "-m", "{model}", "-c", "model_reasoning_effort={effort}"}
	default:
		t.Fatalf("no stand-in for harness %q", harness)
	}
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = strconv.Quote(a)
	}
	table := "harness = " + strconv.Quote(harness) + "\ncommand = [" + strings.Join(quoted, ", ") + "]"
	if gated {
		// The wrapper is the pane's first process; it waits for its run's
		// gate file and then becomes the real `lotan worker`.
		wrapper := filepath.Join(dir, "gated-lotan")
		q := shellQuote(dir)
		writeFile(t, wrapper, "#!/bin/sh\nrun=\nprev=\n"+
			`for a in "$@"; do if [ "$prev" = --run ]; then run=$a; fi; prev=$a; done`+"\n"+
			`while [ ! -e `+q+`/"$run".gate ]; do sleep 0.05; done`+"\n"+
			"exec "+shellQuote(bins.Lotan)+` "$@"`+"\n", 0o755)
		table += "\nwrapper = [" + strconv.Quote(wrapper) + "]"
	}
	return table
}

func newThrWorld(t *testing.T, ctx context.Context, o thrOpts) *thrWorld {
	t.Helper()
	dir := t.TempDir()
	for run, screen := range o.screens {
		writeFile(t, filepath.Join(dir, run+".screen"), screen, 0o644)
	}
	keys := make([]string, len(o.authKeys))
	for i, k := range o.authKeys {
		keys[i] = strconv.Quote(k)
	}
	extra := "[usage]\nauth_keys = [" + strings.Join(keys, ", ") + "]\n"
	if o.stall {
		// The first-report grace is off (0), so grace_seconds alone selects a
		// silent pane; the settle gap between the two screen samples is short.
		extra += "\n[stall]\ngrace_seconds = 0.2\nfirst_report_grace_seconds = 0\nsettle_seconds = 0.05\n"
	}
	w := newCondWorld(t, ctx, condOpts{
		beads:  o.beads,
		worker: thrWorkerTable(t, o.harness, dir, o.stall),
		extra:  extra,
	})
	userCore := filepath.Join(w.Home, ".lotan", "user-assets")
	writeFile(t, filepath.Join(userCore, ".lotan/adapters/adapter.toml"), readFixture(t, thrAdapterFixture), 0o644)
	writeFile(t, filepath.Join(userCore, thrTiersRepoPath), readFixture(t, thrTiersFixture), 0o644)
	return &thrWorld{condWorld: w, HarnessDir: dir}
}

// openGate lets run's gated pane start its worker (see thrOpts.stall). Call it
// once the scheduler journaled the run's run.spawned.
func (w *thrWorld) openGate(t testing.TB, run string) {
	t.Helper()
	writeFile(t, filepath.Join(w.HarnessDir, run+".gate"), "", 0o644)
}

// addBead adds an open bead to the bd shim and drains it.
func (w *thrWorld) addBead(t testing.TB, id string) {
	t.Helper()
	UpdateShimState(w.Env, "bd", func(st *BdState) { st.Beads = append(st.Beads, condBead(id, "Bead "+id, "task", "")) })
	w.must(t, 0, "drain", "add", id)
}

// useLadder replaces the user core's tier ladder with fixture. Every tick is
// a fresh process, so the next one reads it.
func (w *thrWorld) useLadder(t testing.TB, fixture string) {
	t.Helper()
	writeFile(t, filepath.Join(w.Home, ".lotan", "user-assets", thrTiersRepoPath), readFixture(t, fixture), 0o644)
}

// rotate runs one full conductor rotation (`lotan loop --max-ticks 1`), which
// is what wires the usage throttle and the agy fallback in; a direct `lotan
// tick` has neither. It returns the rotation's report.
func (w *thrWorld) rotate(t testing.TB) Result {
	t.Helper()
	return w.must(t, 0, "loop", "--no-reload", "--max-ticks", "1")
}

// spawned is run's run.spawned event.
func (w *thrWorld) spawned(t testing.TB, run string) condEvent {
	t.Helper()
	ev, ok := condFind(w.journal(t, run), "run.spawned")
	if !ok {
		t.Fatalf("run %s has no run.spawned; events: %v", run, condNames(w.journal(t, run)))
	}
	return ev
}

// launchedArgv is the argv the stand-in harness recorded for run, once it ran.
func (w *thrWorld) launchedArgv(t testing.TB, run string) []string {
	t.Helper()
	path := filepath.Join(w.HarnessDir, run+".argv")
	var args []string
	WaitFor(t, condTickTimeout, "the harness of "+run+" to record its argv", func() bool {
		b, err := os.ReadFile(path)
		if err != nil || len(b) == 0 {
			return false
		}
		args = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		return true
	})
	return args
}

// route is the provider, model and effort run.spawned recorded.
func thrRoute(ev condEvent) (provider, model, effort string) {
	return condStr(ev, "provider"), condStr(ev, "model"), condStr(ev, "effort")
}

func (w *thrWorld) requireRoute(t testing.TB, run, provider, model, effort string) {
	t.Helper()
	p, m, e := thrRoute(w.spawned(t, run))
	if p != provider || m != model || e != effort {
		t.Errorf("run.spawned of %s = provider %q model %q effort %q; want %q %q %q", run, p, m, e, provider, model, effort)
	}
}

// holdLedger is a provider-hold ledger of the conductor's state directory,
// provider -> consecutive rate-limited screens; nil when the ledger is absent.
func (w *thrWorld) holdLedger(t testing.TB, name string) map[string]int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.StateDir, "budget", name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Providers map[string]struct {
			Consecutive int `json:"consecutive"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, b)
	}
	out := map[string]int{}
	for p, v := range doc.Providers {
		out[p] = v.Consecutive
	}
	return out
}

// ---- IT-THR-01 ---------------------------------------------------------------

// A pane's own harness error is the last thing on its screen, just above the
// prompt; everything higher up is earlier output.
const (
	// thrUltraAllowance429 is Pi's error for a spent Google AI Ultra monthly
	// third-party allowance, wrapped at the pane width.
	thrUltraAllowance429 = "Error: 429 You've reached your monthly Google AI Ultra allowance in third-party\n" +
		"apps. Switch to a Gemini API key (https://aistudio.google.com/apikey) or wait for it to reset.\n"
	// thrOwnPaneScreen is a google-ai-ultra pane frozen on its own spent allowance.
	thrOwnPaneScreen = "● Working on ultra-1\n" + thrUltraAllowance429 + "> \n"
	// thrSubagentScreen is an anthropic pane whose cross-family Gemini reviewer
	// subagent reported the Gemini allowance error just above the prompt.
	thrSubagentScreen = "● review-sdet (gemini) failed:\n" + thrUltraAllowance429 + "● continuing without that review\n> \n"
)

// thrScrolledToolScreen is an anthropic pane whose grep of the docs printed a
// vendor-less 429 many lines above the prompt.
func thrScrolledToolScreen() string {
	return "$ grep -n 429 docs/scheduler-usage-throttle.md\nError: 429 Too Many Requests\n" +
		strings.Repeat("  ok  internal/budget\n", 12) + "> \n"
}

func TestITThrProviderHoldAttribution(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:             "IT-THR-01",
		Boundary:       "throttle",
		SpecRefs:       []string{"openspec/specs/lotan/throttling/spec.md#Each provider has its own throttle level"},
		Invariant:      "isolation:provider-429-attribution",
		RegressionBead: "lotan-qrev",
	})
	w := newThrWorld(t, ctx, thrOpts{
		harness:  "claude",
		authKeys: []string{thrProviderUltra, thrProviderAnthropic},
		beads:    []BdBead{condBead("ultra-1", "A pane on the spent allowance", "task", "")},
		screens: map[string]string{
			"ultra-1":   thrOwnPaneScreen,
			"anth-sub":  thrSubagentScreen,
			"anth-tool": thrScrolledToolScreen(),
		},
		stall: true,
	})

	// With the throttle reading nothing, the first auth key takes the first
	// pane, on that provider's ladder binding.
	w.must(t, 0, "drain", "add", "ultra-1")
	w.tickUntil(t, "ultra-1's pane to start", func(c condTick) bool { return c.has("spawned", "ultra-1", "") })
	w.requireRoute(t, "ultra-1", thrProviderUltra, "itest-gemini-capable", "medium")
	w.openGate(t, "ultra-1")

	// Its pane freezes on its own monthly 429; the stalled-pane check reads
	// that screen and holds the provider, for hours.
	hold := w.tickUntil(t, "the stall check to hold google-ai-ultra", func(c condTick) bool { return c.has("provider-hold", "ultra-1", "") })
	if !hold.has("provider-hold", "ultra-1", thrProviderUltra+" is out of allowance (HTTP 429)") {
		t.Errorf("provider hold names the wrong provider or limit: %s", hold.kinds())
	}
	if ledger := w.holdLedger(t, thrAllowanceHoldFileName); len(ledger) != 1 || ledger[thrProviderUltra] != 1 {
		t.Errorf("allowance hold ledger = %v, want only google-ai-ultra held once", ledger)
	}
	if ledger := w.holdLedger(t, thrRateLimitHoldFileName); ledger != nil {
		t.Errorf("plain 429 hold ledger = %v, want none", ledger)
	}

	// The next two beads route to the healthy provider instead of back into
	// the 429, on anthropic's binding.
	w.addBead(t, "anth-sub")
	w.addBead(t, "anth-tool")
	w.tickUntil(t, "both beads' panes to start", func(condTick) bool {
		return condCount(w.journal(t, "anth-sub"), "run.spawned") == 1 && condCount(w.journal(t, "anth-tool"), "run.spawned") == 1
	})
	for _, run := range []string{"anth-sub", "anth-tool"} {
		w.requireRoute(t, run, thrProviderAnthropic, "itest-capable", "medium")
		w.openGate(t, run)
	}

	// Both anthropic panes freeze on screens that mention a 429 which is not
	// their own harness's: a Gemini reviewer subagent's allowance error just
	// above the prompt, and a vendor-less 429 in tool output scrolled far
	// above it. The check reads both screens (it stalls both runs) yet holds
	// nothing on anthropic.
	stalled := func(run string) bool { return condCount(w.journal(t, run), "run.stalled") == 1 }
	var held []string
	w.tickUntil(t, "both anthropic panes to be read as stalled", func(c condTick) bool {
		for _, a := range c.Actions {
			if a.Kind == "provider-hold" {
				held = append(held, a.RunID+": "+a.Detail)
			}
		}
		return stalled("anth-sub") && stalled("anth-tool")
	})
	if len(held) != 0 {
		t.Errorf("a 429 that is not the pane's own held a provider: %q", held)
	}
	if ledger := w.holdLedger(t, thrAllowanceHoldFileName); len(ledger) != 1 || ledger[thrProviderUltra] != 1 {
		t.Errorf("allowance hold ledger = %v after the anthropic panes' screens, want only google-ai-ultra", ledger)
	}
	if ledger := w.holdLedger(t, thrRateLimitHoldFileName); ledger != nil {
		t.Errorf("plain 429 hold ledger = %v after the anthropic panes' screens, want none", ledger)
	}

	// Anthropic is still open: with google-ai-ultra held and anthropic open,
	// the next bead starts on anthropic (admission would close if every
	// provider were held).
	w.addBead(t, "anth-next")
	w.tickUntil(t, "the next bead's pane to start on anthropic", func(c condTick) bool { return c.has("spawned", "anth-next", "") })
	w.requireRoute(t, "anth-next", thrProviderAnthropic, "itest-capable", "medium")
	w.openGate(t, "anth-next")
}

// ---- IT-THR-02 ---------------------------------------------------------------

// thrLatchWriterTool is the stand-in for the other processes that report
// google-ai-ultra 429s to the user-wide latch (the Pi extension in
// production): a separate process under the scenario's HOME that records one
// 429 through the latch's own locked writer and prints whether it latched.
const thrLatchWriterTool = "agy-429-writer"

func init() { shimHandlers[thrLatchWriterTool] = thrLatchWriterShim }

func thrLatchWriterShim(s *shimIO) int {
	if len(s.args) != 2 {
		return s.unsupported()
	}
	// The 429 instant is fixed by the caller: a clock read here, before the
	// latch's flock is taken, could land a later-locking writer's 429 earlier
	// than the one already recorded, which the latch drops as a future-dated
	// entry.
	ms, err := strconv.ParseInt(s.args[1], 10, 64)
	if err != nil {
		return s.fail("bad 429 time %q: %v", s.args[1], err)
	}
	_, activated, err := usage.RecordAgyFallback429(s.args[0], time.UnixMilli(ms), false)
	if err != nil {
		return s.fail("record 429: %v", err)
	}
	return s.printJSON(map[string]bool{"activated": activated})
}

// thrFallbackDoc is `lotan fallback --json` and the agy_fallback section of
// `lotan --json status`.
type thrFallbackDoc struct {
	Active       bool   `json:"active"`
	Effective    bool   `json:"effective"`
	Mode         string `json:"mode"`
	AgyAvailable bool   `json:"agy_available"`
	Source       string `json:"source"`
	Reason       string `json:"reason"`
	ExpiresAt    string `json:"expires_at"`
	Recent429    int    `json:"recent_429"`
	// EffectiveReason says why an active or forced latch is not effective.
	EffectiveReason string `json:"effective_reason"`
}

func (w *thrWorld) fallbackStatus(t testing.TB) thrFallbackDoc {
	t.Helper()
	var doc thrFallbackDoc
	res := w.must(t, 0, "fallback", "status", "--json")
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("lotan fallback status --json is not JSON: %v\n%s", err, res.Stdout)
	}
	return doc
}

// statusFallback is the agy_fallback section of `lotan --json status`; nil
// when status omits it.
func (w *thrWorld) statusFallback(t testing.TB) *thrFallbackDoc {
	t.Helper()
	var doc struct {
		AgyFallback *thrFallbackDoc `json:"agy_fallback"`
	}
	res := w.must(t, 0, "--json", "status")
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("lotan --json status is not JSON: %v", err)
	}
	return doc.AgyFallback
}

// withoutAgy removes agy from the scenario PATH: the agy shim goes, and any
// directory of the host PATH that carries a real agy is replaced by a shadow
// directory of symlinks to everything else in it.
func withoutAgy(t testing.TB, e *Env) {
	t.Helper()
	if err := os.Remove(filepath.Join(e.BinDir, "agy")); err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, dir := range filepath.SplitList(e.Getenv("PATH")) {
		if st, err := os.Stat(filepath.Join(dir, "agy")); err != nil || st.IsDir() {
			dirs = append(dirs, dir)
			continue
		}
		shadow := t.TempDir()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if ent.Name() != "agy" {
				if err := os.Symlink(filepath.Join(dir, ent.Name()), filepath.Join(shadow, ent.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}
		dirs = append(dirs, shadow)
	}
	e.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
	for _, dir := range dirs {
		if st, err := os.Stat(filepath.Join(dir, "agy")); err == nil && !st.IsDir() {
			t.Fatalf("agy is still on the scenario PATH in %s", dir)
		}
	}
}

func TestITThrAgyFallbackLatch(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=agy-fallback-worktree-resolution
	// itaudit:drift-reviewed=user-scope-default-install
	// itaudit:drift-reviewed=lotan-7xqnj
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-THR-02",
		Boundary: "throttle",
		SpecRefs: []string{
			"openspec/specs/lotan/throttling/spec.md#Persisted google-ai-ultra fallback latch with monthly auto-clear",
			"openspec/specs/lotan/harness/spec.md#Telemetry-independent google-ai-ultra 429 detection",
			"openspec/specs/lotan/harness/spec.md#Dynamic N-provider cross-family reviewer routing",
			"openspec/specs/lotan/harness/spec.md#Fallback subagent delegation via antigravity_delegate",
			"openspec/specs/lotan/tiers/spec.md#Bindings resolve per persona and provider",
			"openspec/specs/lotan/cli/spec.md#Fallback management subcommand",
			"openspec/specs/lotan/cli/spec.md#`activate` in a consumer repository and outside any repository",
			"openspec/specs/lotan/cli/spec.md#Offline `lotan tiers resolve` resolves the detected scope's ladder",
			"openspec/specs/lotan/cli/spec.md#User-scope installs publish inlined `agy` and Pi persona agents with absolute references",
			"openspec/specs/lotan/cli/spec.md#User-scope `lotan install` publishes supervisor skills for `agy`",
			"openspec/specs/lotan/tiers/spec.md#The tier ladder composes core, user and committed layers",
			"openspec/specs/lotan/tiers/spec.md#Split-root and four-layer Antigravity (`agy-tiers.toml`) resolution",
			"openspec/specs/lotan/payload/spec.md#Overlay agy agents are installed per repository under namespaced names",
		},
		RegressionBead: "lotan-831o",
	})
	w := newThrWorld(t, ctx, thrOpts{
		harness:  "claude",
		authKeys: []string{thrProviderUltra, thrProviderAnthropic},
		beads:    []BdBead{condBead("fb-1", "A bead routed during the fallback", "task", "")},
	})
	latch := filepath.Join(w.Home, ".lotan", "agy-fallback.json")

	// No latch yet: inactive, nothing in status.
	if doc := w.fallbackStatus(t); doc.Active || doc.Effective || doc.Mode != "auto" || !doc.AgyAvailable {
		t.Fatalf("fallback status before any 429 = %+v, want inactive, mode auto, agy available", doc)
	}
	if fb := w.statusFallback(t); fb != nil {
		t.Fatalf("status reports an agy_fallback section before any latch: %+v", fb)
	}

	// Several processes (the scheduler, the CLI, the Pi extension in
	// production) report google-ai-ultra 429s at once. The latch's flock
	// serialises them: exactly one write sees the second 429 and latches, the
	// rest find it active and leave it as it is.
	w.InstallShim(thrLatchWriterTool, nil)
	var (
		wg          sync.WaitGroup
		activations atomic.Int32
		now         = time.Now()
	)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := w.Run(ctx, w.Repo, thrLatchWriterTool, latch, strconv.FormatInt(now.UnixMilli(), 10))
			if res.Code != 0 {
				t.Errorf("%s: exit %d\n%s", thrLatchWriterTool, res.Code, res.Stderr)
				return
			}
			var out struct {
				Activated bool `json:"activated"`
			}
			if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
				t.Errorf("%s printed %q: %v", thrLatchWriterTool, res.Stdout, err)
			}
			if out.Activated {
				activations.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := activations.Load(); n != 1 {
		t.Fatalf("%d concurrent 429 writers each latched the fallback, want exactly one", n)
	}
	if st, err := os.Stat(latch); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("latch file %s: %v, mode %v; want a 0600 regular file", latch, err, st)
	}
	if _, err := os.Stat(filepath.Join(w.Home, ".lotan", "agy-fallback.lock")); err != nil {
		t.Errorf("the latch's lock file is missing: %v", err)
	}

	// The latch is visible, with agy on PATH, to `fallback status` and `status`.
	doc := w.fallbackStatus(t)
	if !doc.Active || !doc.Effective || doc.Source != "auto" || doc.Reason != "consecutive-429" || !doc.AgyAvailable || doc.Recent429 != 2 {
		t.Fatalf("fallback status after the latch = %+v, want active+effective, auto/consecutive-429, 2 recent 429s", doc)
	}
	if expires, err := time.Parse(time.RFC3339, doc.ExpiresAt); err != nil || expires.Day() != 1 || expires.Hour() != 0 || !expires.After(now) {
		t.Errorf("latch expires_at %q: want 00:00 UTC on the 1st of next month (err %v)", doc.ExpiresAt, err)
	}
	if fb := w.statusFallback(t); fb == nil || !fb.Active || !fb.Effective || fb.Reason != "consecutive-429" {
		t.Fatalf("status agy_fallback = %+v, want the active, effective latch", fb)
	}
	if doc.EffectiveReason != "" {
		t.Errorf("an effective latch reports effective_reason %q, want none", doc.EffectiveReason)
	}

	// Outside any Git repository no [usage] auth_keys can be resolved for the
	// directory (and no explicit config is in play), so the same latch is not
	// effective, and says to pass --repo.
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		res := w.Run(ctx, w.Home, bins.Lotan, "fallback", "status", "--json")
		var outside thrFallbackDoc
		if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &outside) != nil {
			t.Fatalf("lotan fallback status --json outside a repo: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		if !outside.Active || outside.Effective || outside.EffectiveReason != "outside-repo-unconfigured" {
			t.Errorf("fallback status outside a repo = %+v, want active, not effective, outside-repo-unconfigured", outside)
		}
		if text := w.Run(ctx, w.Home, bins.Lotan, "fallback", "status"); !strings.Contains(text.Stdout, "--repo") {
			t.Errorf("fallback status text outside a repo does not name --repo:\n%s", text.Stdout)
		}
	})

	// With agy on PATH the next pane routes to google-ai-ultra but launches
	// Claude (anthropic's binding), delegating to agy: run.spawned says so.
	w.must(t, 0, "drain", "add", "fb-1")
	w.rotate(t)
	spawned := w.spawned(t, "fb-1")
	if v, _ := spawned.Data["agy_fallback"].(bool); !v {
		t.Errorf("run.spawned during the fallback lacks agy_fallback: %v", spawned.Data)
	}
	w.requireRoute(t, "fb-1", thrProviderUltra, "itest-capable", "medium")

	// agy leaves PATH: the latch stays on file, but the fallback cannot
	// engage — it fails closed, so status says so and routing is native again.
	withoutAgy(t, w.Env)
	doc = w.fallbackStatus(t)
	if !doc.Active || doc.Effective || doc.AgyAvailable || doc.EffectiveReason != "agy-unavailable" {
		t.Fatalf("fallback status without agy = %+v, want active, not effective, agy unavailable (effective_reason agy-unavailable)", doc)
	}
	if fb := w.statusFallback(t); fb == nil || !fb.Active || fb.Effective || fb.AgyAvailable {
		t.Fatalf("status agy_fallback without agy = %+v, want the latch reported but not effective", fb)
	}
	w.addBead(t, "fb-2")
	w.rotate(t)
	if _, ok := w.spawned(t, "fb-2").Data["agy_fallback"]; ok {
		t.Errorf("run.spawned without agy carries agy_fallback: %v", w.spawned(t, "fb-2").Data)
	}
	w.requireRoute(t, "fb-2", thrProviderUltra, "itest-gemini-capable", "medium")

	// A latch file that cannot be read fails closed too: inactive, never wedged.
	if err := os.WriteFile(latch, []byte(`{"version": 99, "active": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if doc := w.fallbackStatus(t); doc.Active || doc.Effective {
		t.Errorf("fallback status with an unsupported latch file = %+v, want inactive", doc)
	}

	// An operator latch is manual, lasts until cleared, and clearing it takes
	// the section out of status again.
	w.must(t, 0, "fallback", "on", "--note", "itest")
	if doc := w.fallbackStatus(t); !doc.Active || doc.Source != "manual" || doc.ExpiresAt != "" {
		t.Errorf("fallback status after `fallback on` = %+v, want an active manual latch with no expiry", doc)
	}
	w.must(t, 0, "fallback", "off")
	if doc := w.fallbackStatus(t); doc.Active || doc.Recent429 != 0 {
		t.Errorf("fallback status after `fallback off` = %+v, want a cleared latch", doc)
	}
	if fb := w.statusFallback(t); fb != nil {
		t.Errorf("status still reports an agy_fallback section after the latch was cleared: %+v", fb)
	}

	// The same agy delegation must work where the repository carries no
	// .lotan/: user-scope install and activation, then a linked worktree.
	thrUserScopeAgents(t, w)
	thrWorktreeTiersResolve(t, w)
}

// withEnv runs fn with key set to value in the scenario environment, then
// restores the previous value. A blank value reads as unset to lotan.
func (w *thrWorld) withEnv(t testing.TB, key, value string, fn func()) {
	t.Helper()
	prev := w.Getenv(key)
	w.Setenv(key, value)
	defer w.Setenv(key, prev)
	fn()
}

// thrUserScopeAgents is the user-scope half of the agy fallback: outside any
// repository, `lotan init --yes` installs inlined persona agents for agy and Pi,
// `lotan verify` audits them, `lotan activate` merges only the subagent
// bindings into the operator's existing Pi settings, and a registered
// consumer repository's overlay persona installs agy-ovl-<h8>-<name>.md and
// retires it when removed.
func thrUserScopeAgents(t *testing.T, w *thrWorld) {
	t.Helper()
	ctx := w.ctx
	outside := t.TempDir()
	piDir := filepath.Join(w.Home, ".pi", "agent")
	prevPiDir := w.Getenv("PI_CODING_AGENT_DIR")
	w.Setenv("PI_CODING_AGENT_DIR", piDir)
	defer w.Setenv("PI_CODING_AGENT_DIR", prevPiDir)
	settingsPath := filepath.Join(piDir, "settings.json")
	customAgent := filepath.Join(piDir, "agents", "custom.md")
	const customBody = "---\nname: custom\n---\nA user-owned agent.\n"
	const initialSettings = `{"defaultProvider": "operator-provider", "defaultModel": "operator-model", "packages": ["npm:operator-pkg"], "subagents": {"keepMe": {"x": 1}}}`
	writeFile(t, settingsPath, initialSettings, 0o600)
	writeFile(t, customAgent, customBody, 0o600)

	runOut := func(wantCode int, args ...string) Result {
		t.Helper()
		res := w.Run(ctx, outside, bins.Lotan, args...)
		if res.Code != wantCode {
			t.Fatalf("lotan %v (outside) = exit %d, want %d\nstdout: %s\nstderr: %s", args, res.Code, wantCode, res.Stdout, res.Stderr)
		}
		return res
	}

	// Install outside any repository: no --user flag, and user files stay put.
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		runOut(0, "init", "--yes")
		runOut(0, "verify")
	})
	agyAgent := filepath.Join(w.Home, ".gemini", "config", "plugins", "lotan", "agents", "agy-mid-engineer.md")
	piAgent := filepath.Join(piDir, "agents", "lotan", "mid-engineer.md")
	for path, name := range map[string]string{agyAgent: "agy-mid-engineer", piAgent: "mid-engineer"} {
		body := readFixture(t, path)
		if !strings.Contains(body, "name: \""+name+"\"") ||
			strings.Contains(body, "Read `.lotan/personas/") {
			t.Errorf("%s is not an inlined mid-engineer agent:\n%s", path, body)
		}
	}
	if got := readFixture(t, customAgent); got != customBody {
		t.Errorf("init rewrote the user-owned agent: %q", got)
	}
	// User-scope init publishes agy plugin wrappers of every core skill and
	// workflow pointing to ~/.lotan/user-assets/.lotan/{skills,workflows}/<name>.md
	// by absolute path.
	for skill, kind := range map[string]string{"lotan-supervisor": "skills", "lotan-supervisor-deploy": "skills", "lotan-research": "skills", "lotan-build": "workflows"} {
		wrapper := filepath.Join(w.Home, ".gemini", "config", "plugins", "lotan", "skills", skill, "SKILL.md")
		body := readFixture(t, wrapper)
		wantPtr := filepath.Join(w.Home, ".lotan", "user-assets", ".lotan", kind, skill+".md")
		if !strings.Contains(body, "<!-- generated by lotan-harness-adapters; do not edit -->") ||
			!strings.Contains(body, wantPtr) ||
			strings.Contains(body, "`.lotan/"+kind+"/") {
			t.Errorf("%s lacks expected generated marker or absolute pointer %q:\n%s", wrapper, wantPtr, body)
		}
	}

	// verify audits $PI_CODING_AGENT_DIR/agents/lotan/ only: a stray file
	// there is drift, a sibling user agent is not.
	stray := filepath.Join(piDir, "agents", "lotan", "stray.md")
	writeFile(t, stray, "stray\n", 0o600)
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		runOut(1, "verify")
	})
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		runOut(0, "verify")
	})

	// Activate merges only the subagent bindings (reset settings first so Changed=true).
	writeFile(t, settingsPath, initialSettings, 0o600)
	var act struct {
		Schema   string `json:"schema"`
		Settings string `json:"settings"`
		Changed  bool   `json:"changed"`
	}
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		if err := json.Unmarshal([]byte(runOut(0, "--json", "activate").Stdout), &act); err != nil {
			t.Fatal(err)
		}
	})
	if act.Schema != "lotan.activate.user/v1" || act.Settings != settingsPath || !act.Changed {
		t.Errorf("activate = %+v, want a change to %s", act, settingsPath)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readFixture(t, settingsPath)), &settings); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"defaultProvider": `"operator-provider"`, "defaultModel": `"operator-model"`, "packages": `["npm:operator-pkg"]`} {
		var got bytes.Buffer
		if err := json.Compact(&got, settings[key]); err != nil || got.String() != want {
			t.Errorf("settings.%s = %s, want the operator's %s kept", key, settings[key], want)
		}
	}
	var subagents map[string]json.RawMessage
	if err := json.Unmarshal(settings["subagents"], &subagents); err != nil {
		t.Fatalf("settings.subagents: %v", err)
	}
	for _, key := range []string{"agentOverrides", "agentOverridesByProvider", "reviewerBindings", "keepMe"} {
		if _, ok := subagents[key]; !ok {
			t.Errorf("settings.subagents lacks %q; has %v", key, slices.Sorted(maps.Keys(subagents)))
		}
	}
	if _, ok := subagents["modelScope"]; ok {
		t.Errorf("activate wrote subagents.modelScope, which would block the operator's own agents")
	}
	// A second activation finds the settings current, and verify stays clean.
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		if err := json.Unmarshal([]byte(runOut(0, "--json", "activate").Stdout), &act); err != nil || act.Changed {
			t.Errorf("second activate = %+v (%v), want unchanged", act, err)
		}
		runOut(0, "verify")
	})
	if got := readFixture(t, customAgent); got != customBody {
		t.Errorf("activate rewrote the user-owned agent: %q", got)
	}

	// A registered consumer repository's overlay persona installs
	// agy-ovl-<h8>-<name>.md and verify passes; removing it retires the file.
	ovlRepo := filepath.Join(w.Root, "ovl-consumer")
	if err := copyTree(bins.TemplateRepo, ovlRepo); err != nil {
		t.Fatalf("copy template repo for ovl-consumer: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(ovlRepo, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	var paths struct {
		RepoLayerDir string `json:"repo_layer_dir"`
		OwnerRepoKey string `json:"owner_repo_key"`
		RepoKey      string `json:"repo_key"`
	}
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		res := w.Run(ctx, ovlRepo, bins.ReleaseLotan, "--json", "config", "--paths")
		if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &paths) != nil {
			t.Fatalf("config --paths in ovlRepo = %d %s %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	repoID := paths.OwnerRepoKey
	if repoID == "" {
		repoID = paths.RepoKey
	}
	sum := sha256.Sum256([]byte(repoID))
	h8 := hex.EncodeToString(sum[:])[:8]
	agyOvl := filepath.Join(w.Home, ".gemini", "config", "plugins", "lotan", "agents", "agy-ovl-"+h8+"-specialist.md")

	if err := os.MkdirAll(filepath.Join(paths.RepoLayerDir, "personas"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(paths.RepoLayerDir, "overlay.toml"), "[personas.specialist]\ndescription = \"Repo overlay specialist\"\nrole = \"review\"\ntier = \"balanced\"\n", 0o600)
	writeFile(t, filepath.Join(paths.RepoLayerDir, "personas", "specialist.md"), "# Specialist\n", 0o600)

	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		if res := w.Run(ctx, ovlRepo, bins.ReleaseLotan, "init", "--yes"); res.Code != 0 {
			t.Fatalf("init in ovlRepo = %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		if res := w.Run(ctx, ovlRepo, bins.ReleaseLotan, "verify"); res.Code != 0 {
			t.Fatalf("verify in ovlRepo with overlay persona = %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	if body := readFixture(t, agyOvl); !strings.Contains(body, `name: "agy-ovl-`+h8+`-specialist"`) {
		t.Errorf("%s missing expected frontmatter name:\n%s", agyOvl, body)
	}

	// Remove the overlay persona and re-run update --assets-only: agy-ovl file is retired.
	if err := os.RemoveAll(paths.RepoLayerDir); err != nil {
		t.Fatal(err)
	}
	w.withEnv(t, "LOTAN_CONFIG", "", func() {
		if res := w.Run(ctx, ovlRepo, bins.Lotan, "update", "--assets-only"); res.Code != 0 {
			t.Fatalf("update after overlay removal = %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		if res := w.Run(ctx, ovlRepo, bins.ReleaseLotan, "verify"); res.Code != 0 {
			t.Fatalf("verify after overlay removal = %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	if _, err := os.Stat(agyOvl); !os.IsNotExist(err) {
		t.Errorf("removed overlay persona left %s behind (err=%v)", agyOvl, err)
	}
}

// thrWorktreeTiersResolve runs `lotan tiers resolve --agy` in a linked
// worktree without .lotan/: the core comes from the user core
// (~/.lotan/user-assets), layered with the worktree's own .agents/agy-tiers.toml
// while committed .agents/overlay/ personas are ignored.
func thrWorktreeTiersResolve(t *testing.T, w *thrWorld) {
	t.Helper()
	ctx := w.ctx
	// Temporarily mark the user core's balanced gemini binding so its origin
	// shows in the answer, then restore it.
	userAgyTiers := filepath.Join(w.Home, ".lotan", "user-assets", ".lotan", "adapters", "agy-tiers.toml")
	origAgyTiers := readFixture(t, userAgyTiers)
	re := regexp.MustCompile(`(?m)^(\[tiers\.balanced\.gemini\]\r?\n)model\s*=\s*"[^"]*"`)
	if !re.MatchString(origAgyTiers) {
		t.Fatalf("the installed agy-tiers.toml has no [tiers.balanced.gemini] model binding to rewrite")
	}
	writeFile(t, userAgyTiers, re.ReplaceAllString(origAgyTiers, "${1}model = \"user-core-gemini-balanced\""), 0o644)
	defer writeFile(t, userAgyTiers, origAgyTiers, 0o644)

	primary := filepath.Join(w.Root, "primary")
	if err := copyTree(bins.TemplateRepo, primary); err != nil {
		t.Fatalf("copy template repo for primary: %v", err)
	}
	wt := filepath.Join(w.Root, "primary-wt")
	w.run(primary, "git", "worktree", "add", "--quiet", "-b", "feature", wt)
	if thrExists(filepath.Join(wt, ".lotan")) {
		t.Fatalf("the linked worktree has a .lotan/: the journey needs one without")
	}
	writeFile(t, filepath.Join(wt, ".agents", "agy-tiers.toml"), "[personas.sdet.gemini]\nmodel = \"worktree-gemini-sdet\"\neffort = \"high\"\n", 0o644)
	writeFile(t, filepath.Join(wt, ".agents", "overlay", "overlay.toml"), "[personas.wt-specialist]\ndescription = \"A worktree-local specialist\"\nrole = \"review\"\ntier = \"balanced\"\n", 0o644)
	writeFile(t, filepath.Join(wt, ".agents", "overlay", "personas", "wt-specialist.md"), "# Worktree specialist\n", 0o644)

	resolve := func(persona string) (int, tiersDoc, string) {
		t.Helper()
		res := w.Run(ctx, wt, bins.Lotan, "tiers", "resolve", "--agy", "--json", persona)
		var doc tiersDoc
		if res.Code == 0 {
			if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
				t.Fatalf("lotan tiers resolve --agy %s is not JSON: %v\n%s", persona, err, res.Stdout)
			}
		}
		return res.Code, doc, res.Stderr
	}

	// The worktree's tier override layers over the user core, while a
	// committed .agents/overlay/ persona is ignored.
	code, doc, errs := resolve("sdet")
	if code != 0 || doc.Schema != "lotan.tiers.resolve/v1" || doc.Target != "agy" || doc.Model != "worktree-gemini-sdet" || doc.Effort != "high" {
		t.Errorf("sdet in the worktree = exit %d %+v (%s), want the worktree override", code, doc, errs)
	}
	if code, doc, errs = resolve("mid-engineer"); code != 0 || doc.Model != "user-core-gemini-balanced" || doc.Family != "gemini" {
		t.Errorf("mid-engineer in the worktree = exit %d %+v (%s), want the user core binding", code, doc, errs)
	}
	if code, _, errs = resolve("wt-specialist"); code != 1 || !strings.Contains(errs, "unknown persona") {
		t.Errorf("wt-specialist from committed .agents/overlay/ = exit %d (%s), want ignored (exit 1, unknown persona)", code, errs)
	}
}

// tiersDoc is `lotan tiers resolve --json`.
type tiersDoc struct {
	Schema string `json:"schema"`
	Tier   string `json:"tier"`
	Target string `json:"target"`
	Family string `json:"family"`
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// ---- IT-THR-03 ---------------------------------------------------------------

// containsRun reports whether run occurs contiguously in argv.
func containsRun(argv, run []string) bool {
	for i := 0; i+len(run) <= len(argv); i++ {
		if slices.Equal(argv[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

func TestITThrTierLadderOrchestratorFloor(t *testing.T) {
	t.Parallel()
	// itaudit:drift-reviewed=agy-fallback-worktree-resolution
	// itaudit:drift-reviewed=pr-506
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-THR-03",
		Boundary: "throttle",
		SpecRefs: []string{
			"openspec/specs/lotan/tiers/spec.md#Bindings resolve per persona and provider",
			"openspec/specs/lotan/worker/spec.md#Build pane model comes from the orchestrator persona",
			"openspec/specs/lotan/cli/spec.md#Worktree sweep never touches owned or open work",
			"openspec/specs/lotan/cli/spec.md#`lotan disk` and `lotan disk gc` include the `handoff_archive` category",
			"openspec/specs/lotan/throttling/spec.md#Automatic TTL pruning of archived session handoffs",
		},
		Invariant:      "wiring:tier-ladder-orchestrator-floor",
		RegressionBead: "lotan-66x4",
	})
	// Each harness resolves its own pane's {model} and {effort} from the same
	// ladder, on the provider the pane is routed to.
	cases := []struct {
		harness    string
		authKeys   []string
		provider   string
		model      string
		effort     string
		argvTokens []string
		// downgraded is the ladder that then breaks the orchestrator floor on
		// the provider the pane would take.
		downgraded string
	}{
		{
			harness: "claude", authKeys: []string{thrProviderAnthropic, thrProviderUltra},
			provider: thrProviderAnthropic, model: "itest-capable", effort: "medium",
			argvTokens: []string{"--model", "itest-capable", "--effort", "medium"},
			downgraded: thrTiersDowngraded,
		},
		{
			harness: "codex", authKeys: []string{thrProviderUltra, thrProviderAnthropic},
			provider: thrProviderUltra, model: "itest-gemini-capable", effort: "medium",
			argvTokens: []string{"-m", "itest-gemini-capable", "-c", "model_reasoning_effort=medium"},
			downgraded: thrTiersHatchDowngraded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			w := newThrWorld(t, ctx, thrOpts{
				harness:  tc.harness,
				authKeys: tc.authKeys,
				beads:    []BdBead{condBead("ok-1", "Resolved from the ladder", "task", "")},
			})

			// The pane starts with the ladder's binding for its provider; the
			// resolved model, effort and provider are in run.spawned and in
			// the argv the harness was launched with.
			w.must(t, 0, "drain", "add", "ok-1")
			w.tickUntil(t, "ok-1's pane to start", func(c condTick) bool { return c.has("spawned", "ok-1", "") })
			w.requireRoute(t, "ok-1", tc.provider, tc.model, tc.effort)
			if got := w.spawned(t, "ok-1"); condStr(got, "persona") != "build-orchestrator" || condStr(got, "tier") != "capable" {
				t.Errorf("run.spawned persona/tier = %q/%q, want build-orchestrator/capable", condStr(got, "persona"), condStr(got, "tier"))
			}
			if argv := w.launchedArgv(t, "ok-1"); !containsRun(argv, tc.argvTokens) {
				t.Errorf("%s launched with argv %q, want the resolved binding %q in it", tc.harness, argv, tc.argvTokens)
			}

			// The ladder is rebound so the orchestrator shares a mechanical
			// persona's model: the next pane is refused, naming the floor, and
			// nothing is started.
			w.useLadder(t, tc.downgraded)
			w.addBead(t, "low-1")
			res := w.Lotan(ctx, "--json", "tick")
			var rep condTick
			if err := json.Unmarshal([]byte(res.Stdout), &rep); err != nil {
				t.Fatalf("tick report is not JSON: %v\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
			}
			refusal := strings.Join(rep.Errors, "\n")
			for _, want := range []string{"low-1", "orchestrator floor", "build-orchestrator", "itest-"} {
				if !strings.Contains(refusal, want) {
					t.Errorf("tick errors %q lack %q", rep.Errors, want)
				}
			}
			if rep.has("spawned", "low-1", "") || condCount(w.journal(t, "low-1"), "run.spawned") != 0 {
				t.Errorf("the downgraded orchestrator was spawned: %s", rep.kinds())
			}
			if _, err := os.Stat(filepath.Join(w.HarnessDir, "low-1.argv")); err == nil {
				t.Errorf("the harness was launched for the downgraded orchestrator")
			}
			// The pane that already runs keeps running.
			if condCount(w.journal(t, "ok-1"), "run.lost")+condCount(w.journal(t, "ok-1"), "run.released") != 0 {
				t.Errorf("ok-1's journal changed under the refusal: %v", condNames(w.journal(t, "ok-1")))
			}
		})
	}
	// Formerly IT-THR-05 (invariant wiring:disk-report-and-reclaim-cli).
	t.Run("disk_inspect_and_reclaim", func(t *testing.T) {
		runITThr05DiskInspectAndReclaim(t, ctx)
	})
}

// ---- IT-THR-04 ---------------------------------------------------------------

// replaceFile swaps path for a new regular file with body and mode, by rename
// as a release swap does: a running image keeps its old inode.
func replaceFile(t testing.TB, path string, body []byte, mode os.FileMode) {
	t.Helper()
	if err := writeAtomic(path, body, mode); err != nil {
		t.Fatal(err)
	}
}

// copyBinary copies the compiled lotan to dst, so a scenario can swap "its"
// binary without touching the one every scenario shares.
func copyBinary(t testing.TB, dst string) []byte {
	t.Helper()
	src, err := os.Open(bins.Lotan)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	body, err := io.ReadAll(src)
	if err != nil {
		t.Fatal(err)
	}
	replaceFile(t, dst, body, 0o755)
	return body
}

// refusals are the scheduler.reload_refused records of the conductor's own
// journal, oldest first.
func (w *condWorld) refusals(t testing.TB) []condEvent {
	t.Helper()
	var out []condEvent
	for _, ev := range w.journal(t, "_scheduler") {
		if ev.Event == "scheduler.reload_refused" {
			out = append(out, ev)
		}
	}
	return out
}

func TestITThrReloadFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:        "IT-THR-04",
		Boundary:  "throttle",
		Invariant: "resilience:reload-fail-closed",
	})
	w := newCondWorld(t, ctx, condOpts{
		beads:       []BdBead{condBead("live-1", "A pane that must outlive every refused reload", "task", "")},
		worker:      "harness = \"generic\"\ncommand = [\"/bin/sh\", \"-c\", \"exec sleep 600\"]",
		pollSeconds: 1,
	})
	w.must(t, 0, "drain", "add", "live-1")

	// The conductor runs from its own copy of the binary, which is the file
	// its reload watch fingerprints and would re-exec.
	exe := filepath.Join(w.Root, "conductor-bin", "lotan")
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	good := copyBinary(t, exe)
	loop := w.Start("lotan loop", w.Repo, exe, "loop", "--interval", "0.2")
	WaitFor(t, condTickTimeout, "the loop to start the worker", func() bool {
		if loop.Exited() {
			t.Fatalf("lotan loop exited early:\n%s", loop.Output())
		}
		return condCount(w.journal(t, "live-1"), "worker.started") == 1
	})
	started, _ := condFind(w.journal(t, "live-1"), "worker.started")
	pane := int(started.Data["pid"].(float64))

	// waitRotations waits until the loop printed n more tick reports.
	rotations := func() int { return strings.Count(loop.Output(), "slaves tab:") }
	waitRotations := func(n int, desc string) {
		t.Helper()
		target := rotations() + n
		WaitFor(t, condTickTimeout, desc, func() bool {
			if loop.Exited() {
				t.Fatalf("lotan loop exited while %s:\n%s", desc, loop.Output())
			}
			return rotations() >= target
		})
	}
	const refusedLine = "scheduler source changed but will not start; staying put"
	requireSafe := func(when string) {
		t.Helper()
		if loop.Exited() {
			t.Fatalf("the loop died %s:\n%s", when, loop.Output())
		}
		if !groupAlive(pane) {
			t.Fatalf("the live pane (pid %d) was killed %s", pane, when)
		}
		evs := w.journal(t, "live-1")
		for _, banned := range []string{"run.lost", "run.revived", "run.released"} {
			if condCount(evs, banned) != 0 {
				t.Fatalf("live-1 recorded %s %s: %v", banned, when, condNames(evs))
			}
		}
	}

	// 1. The binary is replaced by something that is not an executable image:
	// the candidate cannot even start, so the loop refuses to exec into it,
	// logs and journals the refusal once, and carries on ticking.
	replaceFile(t, exe, []byte("this is not an executable image\n"), 0o755)
	WaitFor(t, condTickTimeout, "the invalid candidate to be refused", func() bool { return len(w.refusals(t)) == 1 })
	waitRotations(2, "two more rotations after the first refusal")
	if got := w.refusals(t); len(got) != 1 || !strings.Contains(condStr(got[0], "reason"), "could not be started for checking") {
		t.Fatalf("refusals after the invalid candidate = %v, want exactly one naming that it could not be started", got)
	}
	if n := strings.Count(loop.Output(), refusedLine); n != 1 {
		t.Errorf("the loop logged the refusal %d times over several polls of the same bad version, want once:\n%s", n, loop.Output())
	}
	requireSafe("after refusing an invalid candidate")

	// 2. A second, different broken version: a candidate that starts and
	// crashes. It is a new version, so it is refused (once) on its own; the
	// loop is still alive to notice.
	replaceFile(t, exe, []byte("#!/bin/sh\necho 'candidate crashed' >&2\nexit 3\n"), 0o755)
	WaitFor(t, condTickTimeout, "the crashing candidate to be refused", func() bool { return len(w.refusals(t)) == 2 })
	waitRotations(1, "a rotation after the second refusal")
	got := w.refusals(t)
	if len(got) != 2 || !strings.Contains(condStr(got[1], "reason"), "does not start") || !strings.Contains(condStr(got[1], "reason"), "candidate crashed") {
		t.Fatalf("refusals after the crashing candidate = %v, want a second one carrying the candidate's own error", got)
	}
	if n := strings.Count(loop.Output(), refusedLine); n != 2 {
		t.Errorf("the loop logged %d refusals for two broken versions, want two:\n%s", n, loop.Output())
	}
	if n := condCount(w.journal(t, "_scheduler"), "scheduler.reloaded"); n != 0 {
		t.Errorf("the loop journaled %d reloads while every candidate was broken", n)
	}
	requireSafe("after refusing a crashing candidate")

	// 3. The binary is fixed — a working image that differs from the one the
	// loop runs (restoring the very same bytes would not be a change): the
	// same watch, still running, restarts into it, and the pane is untouched
	// across the exec.
	loopPID := loop.Pid()
	replaceFile(t, exe, append(slices.Clone(good), 0), 0o755)
	WaitFor(t, condTickTimeout, "the loop to reload into the fixed binary", func() bool {
		return condCount(w.journal(t, "_scheduler"), "scheduler.reloaded") == 1 && condCount(w.journal(t, "_scheduler"), "scheduler.started") == 2
	})
	if re, ok := condFind(w.journal(t, "_scheduler"), "scheduler.started"); !ok || re.Data["pid"] != float64(loopPID) || loop.Exited() {
		t.Errorf("the reload replaced the loop process (started %v, exited %v); want an in-place exec as pid %d", re.Data["pid"], loop.Exited(), loopPID)
	}
	if n := len(w.refusals(t)); n != 2 {
		t.Errorf("%d refusals after the fix, want the same two", n)
	}
	requireSafe("across the reload into the fixed binary")
	if st, _ := condFind(w.journal(t, "live-1"), "worker.started"); int(st.Data["pid"].(float64)) != pane {
		t.Errorf("the pane was restarted across the reload")
	}
}

// ---- IT-THR-05 (folded into IT-THR-03) --------------------------------------

// thrDiskConfig is a home-local [disk] table for a journey that must not depend
// on how full the host's disk is: every soft and hard floor is off (so the
// host can never put the scenario under pressure), the temp sweep is confined
// to a private directory under the scenario HOME (never the host's /tmp) and
// the Git maintenance pass is off (it is not under test). set overrides or
// adds keys, each as its TOML value text.
func thrDiskConfig(set map[string]string) string {
	keys := map[string]string{
		"tmp_dir":                     `"~/disk-tmp"`,
		"git_maintenance_enabled":     "false",
		"soft_min_free_gib":           "0",
		"soft_min_free_percent":       "0",
		"soft_min_free_inode_percent": "0",
		"hard_min_free_gib":           "0",
		"hard_min_free_percent":       "0",
		"hard_min_free_inode_percent": "0",
	}
	maps.Copy(keys, set)
	var b strings.Builder
	b.WriteString("[disk]\n")
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		b.WriteString(k + " = " + keys[k] + "\n")
	}
	return b.String()
}

// thrDiskCategory is one category of a lotan.disk/v1 or lotan.disk.gc/v1 report.
type thrDiskCategory struct {
	Category       string `json:"category"`
	Path           string `json:"path"`
	BytesBefore    int64  `json:"bytes_before"`
	BytesAfter     int64  `json:"bytes_after"`
	ReclaimedBytes int64  `json:"reclaimed_bytes"`
	ItemsRemoved   int    `json:"items_removed"`
	Skipped        bool   `json:"skipped"`
	Error          string `json:"error"`
}

// thrDiskDoc is the part of the disk documents the journey reads.
type thrDiskDoc struct {
	Schema              string            `json:"schema"`
	Applied             bool              `json:"applied"`
	Tier                string            `json:"tier"`
	TotalReclaimedBytes int64             `json:"total_reclaimed_bytes"`
	HoldActive          bool              `json:"hold_active"`
	Errors              []string          `json:"errors"`
	Mounts              []json.RawMessage `json:"mounts"`
	State               struct {
		HoldActive      bool   `json:"hold_active"`
		LastReclaimTier string `json:"last_reclaim_tier"`
	} `json:"state"`
	Categories []thrDiskCategory `json:"categories"`
}

func (d thrDiskDoc) category(t testing.TB, name string) thrDiskCategory {
	t.Helper()
	for _, c := range d.Categories {
		if c.Category == name {
			return c
		}
	}
	t.Fatalf("%s report has no %q category: %+v", d.Schema, name, d.Categories)
	return thrDiskCategory{}
}

// thrDiskJSON runs `lotan --json <args>` expecting exit 0 and decodes its document.
func thrDiskJSON(t testing.TB, w *condWorld, args ...string) thrDiskDoc {
	t.Helper()
	res := w.must(t, 0, append([]string{"--json"}, args...)...)
	var doc thrDiskDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("lotan --json %s is not JSON: %v\n%s", strings.Join(args, " "), err, res.Stdout)
	}
	return doc
}

// thrSeedShardCache fills root with n regular files of size bytes in
// two-hex-digit shard directories, oldest first (file i is n-i minutes old),
// plus the two Go bookkeeping files the trim must never evict. It returns the
// shard files oldest first.
func thrSeedShardCache(t testing.TB, root string, n, size int) []string {
	t.Helper()
	now := time.Now()
	var files []string
	for i := range n {
		p := filepath.Join(root, fmt.Sprintf("%02x", i), fmt.Sprintf("entry-%02d-d", i))
		writeFile(t, p, strings.Repeat("x", size), 0o600)
		at := now.Add(-48*time.Hour - time.Duration(n-i)*time.Minute)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		files = append(files, p)
	}
	writeFile(t, filepath.Join(root, "trim.txt"), "1700000000\n", 0o600)
	writeFile(t, filepath.Join(root, "testexpire.txt"), "1700000000\n", 0o600)
	return files
}

// thrTreeBytes is the total size of the regular files under root.
func thrTreeBytes(t testing.TB, root string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

func thrExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func runITThr05DiskInspectAndReclaim(t *testing.T, ctx context.Context) {
	// 0.00001 GiB (10737 bytes) caps GOCACHE; its 75% low watermark is 8053.
	const (
		gocacheCap = 10737
		watermark  = gocacheCap * 75 / 100
	)
	w := newCondWorld(t, ctx, condOpts{
		beads:     []BdBead{condBead("art-1", "A bead whose tree is idle", "task", "")},
		repoFiles: map[string]string{".gitignore": "target/\nbuild/\n"},
		extra:     thrDiskConfig(map[string]string{"gocache_max_gib": "0.00001"}),
	})
	if err := os.MkdirAll(filepath.Join(w.Home, "disk-tmp"), 0o700); err != nil {
		t.Fatal(err)
	}

	// An idle linked worktree: its run is archived (no live run owns it), its
	// bead is still open (so the worktree sweep keeps it whole), and it holds
	// a gitignored build tree nested below the root, a force-added tracked
	// file inside another gitignored directory and an ordinary file.
	wt := filepath.Join(w.Root, "lotan-art-1")
	w.Git("worktree", "add", "--quiet", "-b", "sched/art-1", wt, "origin/main")
	writeFile(t, filepath.Join(wt, "build", "keep.txt"), "tracked despite the ignore rule\n", 0o644)
	w.run(wt, "git", "add", "-f", "build/keep.txt")
	w.run(wt, "git", "commit", "--quiet", "-m", "feat: track a file inside an ignored directory")
	artifacts := []string{
		filepath.Join(wt, "rust", "target", "debug", "app.o"),
		filepath.Join(wt, "rust", "target", "debug", "deps", "lib.rlib"),
	}
	const artifactBytes = 3000 + 2000
	writeFile(t, artifacts[0], strings.Repeat("o", 3000), 0o644)
	writeFile(t, artifacts[1], strings.Repeat("r", 2000), 0o444)
	writeFile(t, filepath.Join(wt, "src", "main.rs"), "fn main() {}\n", 0o644)
	writeFile(t, filepath.Join(w.StateDir, "archive", "art-1-"+time.Now().UTC().Format("20060102T150405Z"), "summary.json"),
		fmt.Sprintf(`{"run_id":"art-1","bead_id":"art-1","worktree":%q,"branch":"sched/art-1"}`, realPath(wt)), 0o600)

	// An over-cap GOCACHE: 20 shard entries of 1000 bytes (oldest first) and
	// the two Go bookkeeping files.
	cache := filepath.Join(w.Home, ".cache", "go-build")
	shards := thrSeedShardCache(t, cache, 20, 1000)
	bookkeeping := []string{filepath.Join(cache, "trim.txt"), filepath.Join(cache, "testexpire.txt")}
	cacheBefore := thrTreeBytes(t, cache)

	// Session handoffs under ~/.lotan/handoffs/proj: an aged archived one (the
	// only reclaimable file), an aged active one, a fresh archived one and a
	// symlink inside archive/ whose outside target must survive.
	aged := time.Now().Add(-45 * 24 * time.Hour)
	handoffDir := filepath.Join(w.Home, ".lotan", "handoffs", "proj")
	agedArchived := filepath.Join(handoffDir, "archive", "old.md")
	freshArchived := filepath.Join(handoffDir, "archive", "fresh.md")
	agedActive := filepath.Join(handoffDir, "active-old.md")
	sentinel := filepath.Join(w.Home, "handoff-sentinel.md")
	const handoffBytes = 400
	writeFile(t, agedArchived, strings.Repeat("a", handoffBytes), 0o600)
	writeFile(t, freshArchived, strings.Repeat("f", 100), 0o600)
	writeFile(t, agedActive, strings.Repeat("v", 300), 0o600)
	writeFile(t, sentinel, strings.Repeat("s", 200), 0o600)
	for _, p := range []string{agedArchived, agedActive, sentinel} {
		if err := os.Chtimes(p, aged, aged); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(sentinel, filepath.Join(handoffDir, "archive", "link.md")); err != nil {
		t.Fatal(err)
	}
	handoffsIntact := func(when string, archivedGone bool) {
		t.Helper()
		if present := thrExists(agedArchived); present == archivedGone {
			t.Fatalf("%s: aged archived handoff present = %v, want %v", when, present, !archivedGone)
		}
		for _, p := range []string{freshArchived, agedActive, sentinel, filepath.Join(handoffDir, "archive", "link.md")} {
			if !thrExists(p) {
				t.Fatalf("%s: %s is gone", when, p)
			}
		}
	}

	unchanged := func(when string) {
		t.Helper()
		for _, p := range append(slices.Clone(artifacts), filepath.Join(wt, "build", "keep.txt"), filepath.Join(wt, "src", "main.rs")) {
			if !thrExists(p) {
				t.Fatalf("%s: %s is gone", when, p)
			}
		}
		if got := thrTreeBytes(t, cache); got != cacheBefore {
			t.Fatalf("%s: GOCACHE is %d bytes, want the untouched %d", when, got, cacheBefore)
		}
	}

	// 1. `lotan disk` is read-only: it measures what could go.
	inspect := thrDiskJSON(t, w, "disk")
	if inspect.Schema != "lotan.disk/v1" || len(inspect.Mounts) == 0 || inspect.State.HoldActive {
		t.Fatalf("lotan disk = %+v, want schema lotan.disk/v1, monitored mounts and no hold", inspect)
	}
	if got := inspect.category(t, "gocache"); got.BytesBefore != cacheBefore || got.ReclaimedBytes != 0 {
		t.Fatalf("lotan disk gocache = %+v, want %d bytes measured and nothing reclaimed", got, cacheBefore)
	}
	if got := inspect.category(t, "artifacts"); got.BytesBefore != artifactBytes {
		t.Fatalf("lotan disk artifacts = %+v, want the %d bytes of rust/target measured", got, artifactBytes)
	}
	if got := inspect.category(t, "handoff_archive"); got.BytesBefore != handoffBytes+100 || got.ReclaimedBytes != 0 {
		t.Fatalf("lotan disk handoff_archive = %+v, want %d archived bytes measured and nothing reclaimed", got, handoffBytes+100)
	}
	unchanged("after lotan disk")
	handoffsIntact("after lotan disk", false)
	if thrExists(filepath.Join(w.StateDir, "disk-state.json")) {
		t.Fatal("lotan disk wrote disk-state.json; it must change nothing")
	}

	// 2. `lotan disk gc` without --apply plans the same reclaim, deleting nothing.
	plan := thrDiskJSON(t, w, "disk", "gc")
	if plan.Schema != "lotan.disk.gc/v1" || plan.Applied || plan.Tier != "manual" || len(plan.Errors) > 0 {
		t.Fatalf("lotan disk gc = %+v, want an unapplied manual lotan.disk.gc/v1 plan without errors", plan)
	}
	if got := plan.category(t, "artifacts"); got.ReclaimedBytes != artifactBytes || got.ItemsRemoved != 1 {
		t.Fatalf("planned artifacts = %+v, want rust/target (%d bytes, 1 item)", got, artifactBytes)
	}
	if got := plan.category(t, "gocache"); got.ReclaimedBytes <= 0 || got.BytesAfter > watermark {
		t.Fatalf("planned gocache = %+v, want a plan down to at most the %d byte watermark", got, watermark)
	}
	if got := plan.category(t, "handoff_archive"); got.ReclaimedBytes != handoffBytes || got.ItemsRemoved != 1 {
		t.Fatalf("planned handoff_archive = %+v, want the aged archived handoff (%d bytes, 1 item)", got, handoffBytes)
	}
	unchanged("after lotan disk gc (dry run)")
	handoffsIntact("after lotan disk gc (dry run)", false)
	if thrExists(filepath.Join(w.StateDir, "disk-state.json")) {
		t.Fatal("a dry-run lotan disk gc wrote disk-state.json")
	}

	// 3. --apply reclaims it.
	applied := thrDiskJSON(t, w, "disk", "gc", "--apply")
	if applied.Schema != "lotan.disk.gc/v1" || !applied.Applied || len(applied.Errors) > 0 || applied.HoldActive {
		t.Fatalf("lotan disk gc --apply = %+v, want an applied lotan.disk.gc/v1 report without errors or hold", applied)
	}
	if got := applied.category(t, "artifacts"); got.ReclaimedBytes != artifactBytes || got.ItemsRemoved != 1 {
		t.Fatalf("applied artifacts = %+v, want rust/target stripped (%d bytes, 1 item)", got, artifactBytes)
	}
	if thrExists(filepath.Join(wt, "rust", "target")) {
		t.Errorf("rust/target survived the strip")
	}
	if got := applied.category(t, "handoff_archive"); got.ReclaimedBytes != handoffBytes || got.ItemsRemoved != 1 {
		t.Errorf("applied handoff_archive = %+v, want the aged archived handoff pruned (%d bytes, 1 item)", got, handoffBytes)
	}
	handoffsIntact("after lotan disk gc --apply", true)
	// What git tracks and what the author wrote survive, and the worktree
	// (its bead is open) is still a registered checkout with every tracked file intact.
	if b, err := os.ReadFile(filepath.Join(wt, "build", "keep.txt")); err != nil || string(b) != "tracked despite the ignore rule\n" {
		t.Errorf("build/keep.txt = %q (%v), want the tracked file untouched", b, err)
	}
	if !thrExists(filepath.Join(wt, "src", "main.rs")) {
		t.Errorf("src/main.rs was removed")
	}
	if got := w.linkedWorktrees(t); got[realPath(wt)] != "sched/art-1" {
		t.Errorf("git worktrees = %v, want %s still on sched/art-1", got, wt)
	}
	if out := w.run(wt, "git", "status", "--porcelain", "--untracked-files=no"); out != "" {
		t.Errorf("the stripped worktree's tracked files changed: %q", out)
	}
	// GOCACHE came down to the 75% watermark by evicting oldest shard files;
	// the bookkeeping files stay.
	if got := thrTreeBytes(t, cache); got > watermark || got == 0 {
		t.Errorf("GOCACHE is %d bytes after the trim, want 1..%d", got, watermark)
	}
	for _, p := range bookkeeping {
		if !thrExists(p) {
			t.Errorf("%s was evicted; Go's bookkeeping files must stay", p)
		}
	}
	if thrExists(shards[0]) || !thrExists(shards[len(shards)-1]) {
		t.Errorf("trim kept the oldest entry (%v) or lost the newest (%v), want oldest-first eviction", thrExists(shards[0]), !thrExists(shards[len(shards)-1]))
	}
	if got := applied.category(t, "gocache"); got.BytesBefore != cacheBefore || got.BytesAfter > watermark || got.ReclaimedBytes != cacheBefore-got.BytesAfter {
		t.Errorf("applied gocache = %+v, want %d bytes trimmed to at most %d", got, cacheBefore, watermark)
	}

	// 4. The pass is recorded where `lotan status` reads it.
	var status struct {
		Disk struct {
			Enabled          bool   `json:"enabled"`
			HoldActive       bool   `json:"hold_active"`
			LastReclaimBytes int64  `json:"last_reclaim_bytes"`
			LastReclaimAt    string `json:"last_reclaim_at"`
		} `json:"disk"`
	}
	if err := json.Unmarshal([]byte(w.must(t, 0, "--json", "status").Stdout), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Disk.Enabled || status.Disk.HoldActive || status.Disk.LastReclaimBytes != applied.TotalReclaimedBytes || status.Disk.LastReclaimAt == "" {
		t.Errorf("status disk = %+v, want enabled, no hold and the applied pass's %d reclaimed bytes", status.Disk, applied.TotalReclaimedBytes)
	}
}

// ---- IT-THR-05 ---------------------------------------------------------------

const thrAgyDualTiers = `default_provider = "agy-gemini"

[tiers.frontier.agy-gemini]
model = "itest-gemini-frontier"
effort = "high"

[tiers.frontier.agy-claude]
model = "itest-claude-frontier"
effort = "high"

[tiers.capable.agy-gemini]
model = "itest-gemini-capable"
effort = "medium"

[tiers.capable.agy-claude]
model = "itest-claude-capable"
effort = "medium"

[tiers.efficient.agy-gemini]
model = "itest-gemini-efficient"
effort = "low"

[tiers.efficient.agy-claude]
model = "itest-claude-efficient"
effort = "low"

[personas.build-orchestrator]
tier = "capable"
effort = "medium"
[personas.workflow-mechanic]
tier = "efficient"
[personas.release-mechanic]
tier = "efficient"
`

const thrAgyFamiliesTiers = `default_family = "gemini"

[tiers.frontier.gemini]
model = "itest-gemini-frontier"
effort = "high"

[tiers.frontier.claude]
model = "itest-claude-frontier"
effort = "high"

[tiers.capable.gemini]
model = "itest-gemini-capable"
effort = "medium"

[tiers.capable.claude]
model = "itest-claude-capable"
effort = "medium"

[tiers.efficient.gemini]
model = "itest-gemini-efficient"
effort = "low"

[tiers.efficient.claude]
model = "itest-claude-efficient"
effort = "low"
`

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
// @spec-ref: openspec/specs/lotan/throttling/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestITThrAgyDualFamilyThrottleAndHandoff(t *testing.T) {
	t.Parallel()
	ctx := itest.Register(t, itest.Scenario{
		ID:       "IT-THR-05",
		Boundary: "throttle",
		SpecRefs: []string{
			"openspec/specs/lotan/throttling/spec.md#Each provider has its own throttle level",
			"openspec/specs/lotan/throttling/spec.md#Hardening and the forced handoff act per provider",
		},
	})

	w := newCondWorld(t, ctx, condOpts{
		beads: []BdBead{
			condBead("agy-c1", "First bead routed to agy-claude", "task", ""),
			condBead("agy-g1", "Second bead routed to agy-gemini while agy-claude halts", "task", ""),
		},
		worker: `harnesses = ["agy"]
command = ["agy", "acp", "--model", "{model}", "--effort", "{effort}"]`,
		extra: `[scheduler]
max_panes = 2

[usage]
auth_keys = ["agy-gemini", "agy-claude"]
provider_weights = { agy-gemini = 1, agy-claude = 1 }
`,
	})
	// Install the dual-family tier ladders in the user core root (consumer repo).
	coreAdapters := filepath.Join(w.Home, ".lotan", "user-assets", ".lotan", "adapters")
	writeFile(t, filepath.Join(coreAdapters, "adapter.toml"), readFixture(t, thrAdapterFixture), 0o644)
	writeFile(t, filepath.Join(coreAdapters, "tiers.toml"), thrAgyDualTiers, 0o644)
	writeFile(t, filepath.Join(coreAdapters, "agy-tiers.toml"), thrAgyFamiliesTiers, 0o644)

	// 1. Dual-family admission: seed agy usage so agy-claude (5% used) has
	// lower utilization than agy-gemini (40% used), drain agy-c1 and run one
	// full conductor rotation (`lotan loop --no-reload --max-ticks 1`).
	resetAt := time.Now().UTC().Add(2 * time.Hour)
	// Every ACP turn is held open, so the live agy-c1 ACP worker (whose
	// command carries no initial prompt) stays up for the steers below.
	w.InstallShim("agy", &AgyState{
		UsageJSON: agyUsageEnvelope(0.60, 0.90, 0.95, 0.95, resetAt),
		HoldOn:    "*",
	})
	w.must(t, 0, "drain", "add", "agy-c1")
	w.must(t, 0, "loop", "--no-reload", "--max-ticks", "1")
	WaitFor(t, condTickTimeout, "agy-c1 worker.started", func() bool {
		return condCount(w.journal(t, "agy-c1"), "worker.started") == 1
	})
	spawnedC1, ok := condFind(w.journal(t, "agy-c1"), "run.spawned")
	if !ok || condStr(spawnedC1, "provider") != "agy-claude" {
		t.Fatalf("agy-c1 run.spawned provider = %q, want agy-claude (events=%v)", condStr(spawnedC1, "provider"), condNames(w.journal(t, "agy-c1")))
	}
	c1Spawn := condStr(spawnedC1, "spawn")
	c1RunDir := filepath.Join(w.StateDir, "runs", "agy-c1")
	// The live agy-c1 ACP worker marks its session in worker-acp.json, so the
	// scheduler delivers the forced handoff through steer-*.json.
	WaitFor(t, condTickTimeout, "agy-c1 worker-acp.json from the live worker", func() bool {
		m, err := worker.ReadACPMarker(c1RunDir)
		return err == nil && m.Spawn == c1Spawn && m.Harness == "agy" && m.Model == "itest-claude-capable"
	})

	// 2. 95% 3p-5h forced handoff via steer-*.json while agy-gemini stays open:
	// push 3p-5h to 95% used (remaining 0.05) and keep gemini-5h at 10% used
	// (remaining 0.90). Drain agy-g1 and rotate.
	// The live agy-c1 ACP session is the only one open so far; capture its
	// id so the handoff prompt can be pinned to it.
	var c1Session string
	WaitFor(t, condTickTimeout, "agy-c1 ACP session open", func() bool {
		var st AgyState
		w.ReadShimState("agy", &st)
		if len(st.Open) != 1 {
			return false
		}
		c1Session = st.Open[0]
		return true
	})
	// Update only the usage feed: the shim's live session state (Open,
	// Sessions, Commands) must survive so agy-c1's session keeps answering
	// and agy-g1 gets a fresh session id.
	UpdateShimState(w.Env, "agy", func(st *AgyState) {
		st.UsageJSON = agyUsageEnvelope(0.90, 0.95, 0.05, 0.90, resetAt)
	})
	w.must(t, 0, "drain", "add", "agy-g1")
	w.must(t, 0, "loop", "--no-reload", "--max-ticks", "1")

	// agy-c1 must receive a forced handoff via a 0600 steer-*.json file,
	// which its live ACP worker claims and steers into the session,
	// recording it in worker-stream.jsonl.
	WaitFor(t, condTickTimeout, "agy-c1 handoff steer delivered over ACP", func() bool {
		stream, err := os.ReadFile(worker.ACPStreamPath(c1RunDir))
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(stream)), "\n") {
			var rec worker.ACPStreamRecord
			if json.Unmarshal([]byte(line), &rec) == nil && rec.Kind == "steer" && rec.SteerKind == "handoff" {
				return true
			}
		}
		return false
	})
	// The handoff reached agy-c1's own live session as a session/prompt the
	// shim accepted (the session is still open), and no steer file is left.
	WaitFor(t, condTickTimeout, "agy-c1 handoff session/prompt on its own ACP session", func() bool {
		var st AgyState
		w.ReadShimState("agy", &st)
		return slices.Contains(st.Open, c1Session) && slices.ContainsFunc(st.Commands, func(c AgyCommand) bool {
			return c.Method == "session/prompt" && c.SessionID == c1Session && strings.Contains(c.Text, "agy-c1")
		})
	})
	if worker.HasPendingSteerFiles(c1RunDir) {
		t.Errorf("steer files still pending in %s after the ACP handoff delivery", c1RunDir)
	}

	// agy-g1 must still be admitted on agy-gemini independently of agy-claude's halt.
	WaitFor(t, condTickTimeout, "agy-g1 worker.started", func() bool {
		return condCount(w.journal(t, "agy-g1"), "worker.started") == 1
	})
	spawnedG1, ok := condFind(w.journal(t, "agy-g1"), "run.spawned")
	if !ok || condStr(spawnedG1, "provider") != "agy-gemini" {
		t.Fatalf("agy-g1 run.spawned provider = %q, want agy-gemini (events=%v)", condStr(spawnedG1, "provider"), condNames(w.journal(t, "agy-g1")))
	}

	// 3. Fail-closed [usage.api_budget] guard: combining harnesses = ["agy"]
	// with positive API budget caps must fail config load with exit 2.
	budgetCfgPath := filepath.Join(w.Home, ".lotan", "agy-api-budget.toml")
	writeFile(t, budgetCfgPath, `[worker]
harnesses = ["agy"]
command = ["agy", "acp", "--process-per-session"]

[usage.api_budget]
max_usd_per_run = 5.0
`, 0o600)
	prevCfg := w.Getenv("LOTAN_CONFIG")
	w.Setenv("LOTAN_CONFIG", budgetCfgPath)
	t.Cleanup(func() { w.Setenv("LOTAN_CONFIG", prevCfg) })
	budgetRes := w.must(t, 2, "config")
	if !strings.Contains(budgetRes.Stderr, "usage.api_budget") || !strings.Contains(budgetRes.Stderr, "agy") {
		t.Errorf("agy + [usage.api_budget] stderr = %q, want refusal naming usage.api_budget and agy", budgetRes.Stderr)
	}
}
