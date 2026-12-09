package compact

// SCOPE: this file covers the Compactor type itself — its triggers, its
// cooldown, its reset/brief mechanics. Which ticks reach a Compactor and what
// a Compactor failure does to the loop is wiring that belongs to whichever
// package assembles the loop (conductor/cmd), not to this package.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

const (
	resetLine = "/reset-me"
	skillCmd  = "/scheduler"
	// homePane matches zellij.NewFake's own seeded pane id, so a Compactor built with the default Options.HomePaneID
	// below points at a pane the fake actually has.
	homePane = zellij.TerminalPanePrefix + "7"
)

// frozenClock is a test clock: each call yields the current instant and advances one second, replacing the SECOND
// field modulo 60 rather than adding a duration — the same shape
// internal/store's own tickingClock test double uses (that one is
// package-private to internal/store, so it is not reusable from here).
type frozenClock struct {
	now time.Time
}

func newFrozenClock() *frozenClock {
	return &frozenClock{now: time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *frozenClock) Now() time.Time {
	current := c.now
	c.now = time.Date(c.now.Year(), c.now.Month(), c.now.Day(),
		c.now.Hour(), c.now.Minute(), (c.now.Second()+1)%60, 0, time.UTC)
	return current
}

// newFixture builds a fresh repo-rooted config and a Store over it, each
// with its own frozenClock — a fresh triple per test.
func newFixture(t *testing.T) (config.Config, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.DefaultConfig(dir)
	return cfg, store.New(cfg, newFrozenClock().Now)
}

// compactConfig is base with [compact] switched on and the harness bindings
// bound — with overrides
// expressed as a mutator over the zero-or-more fields a test wants to
// change.
func compactConfig(base config.Config, mutate func(*config.Compact)) config.Config {
	cfg := base
	c := config.DefaultCompact()
	c.Enabled = true
	c.ResetLine = resetLine
	c.SkillCommand = skillCmd
	c.SettlePollSeconds = 1.0
	c.SettleTimeoutSeconds = 5.0
	c.CooldownSeconds = 300.0
	if mutate != nil {
		mutate(&c)
	}
	cfg.Compact = c
	return cfg
}

// mustNewCompactor is New with test defaults (sleep no-op, nonce "n0nce",
// pid 4242, env {}) plus a fresh frozenClock when the caller did not supply
// one. Fails the test
// on a constructor error, since every call site here is expected to
// succeed; TestNewRefusesANilEnv below calls New directly to exercise the
// refusal itself.
func mustNewCompactor(t *testing.T, cfg config.Config, mux multiplexer.Client, s *store.Store, opts Options) *Compactor {
	t.Helper()
	if opts.HomePaneID == "" {
		opts.HomePaneID = homePane
	}
	if opts.Env == nil {
		opts.Env = map[string]string{}
	}
	if opts.Sleep == nil {
		opts.Sleep = func(float64) {}
	}
	if opts.NonceSource == nil {
		opts.NonceSource = func() string { return "n0nce" }
	}
	if opts.PID == nil {
		pid := 4242
		opts.PID = &pid
	}
	if opts.Clock == nil {
		opts.Clock = newFrozenClock().Now
	}
	c, err := New(cfg, mux, s, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

// tickReport builds a TickReport that closed the given beads. Callers that
// need PromptsSupervisor set it on the returned report directly (it is an
// exported field).
func tickReport(closed ...string) *scheduler.TickReport {
	report := &scheduler.TickReport{HomeTab: "Agentic", Active: len(closed)}
	for _, bead := range closed {
		report.Add(beadClosedKind, bead, "the pane closed its bead")
	}
	return report
}

// typedInto returns what was typed into a pane, so the per-domain tests can
// ask about a pane other than homePane.
func typedInto(f *zellij.Fake, paneID string) []string {
	var out []string
	for _, w := range f.Written {
		if w[0] == paneID {
			out = append(out, w[1])
		}
	}
	return out
}

// compactEvents returns the data of every scheduler.compacted journal event.
func compactEvents(t *testing.T, s *store.Store) []map[string]any {
	t.Helper()
	recs, err := journal.Read(s.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	var out []map[string]any
	for _, e := range recs {
		if e.Event == events.SchedulerCompacted {
			out = append(out, e.Data)
		}
	}
	return out
}

// promptsSeen returns the supervisor digest of every prompts-seen journal event.
func promptsSeen(t *testing.T, s *store.Store) []string {
	t.Helper()
	recs, err := journal.Read(s.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	var out []string
	for _, e := range recs {
		if e.Event == events.SchedulerPromptsSeen {
			sup, _ := e.Data["supervisor"].(string)
			out = append(out, sup)
		}
	}
	return out
}

// refusingZellij is a session whose home pane refuses the nth write.
// Embedding *zellij.Fake and overriding only WriteChars is the whole of it.
type refusingZellij struct {
	*zellij.Fake
	refuseWrite int
	writes      int
}

func newRefusingZellij(refuseWrite int) *refusingZellij {
	return &refusingZellij{Fake: zellij.NewFake(), refuseWrite: refuseWrite}
}

func (r *refusingZellij) WriteChars(paneID, text string) error {
	r.writes++
	if r.writes == r.refuseWrite {
		return errs.Zellijf("cannot write to %s", paneID)
	}
	return r.Fake.WriteChars(paneID, text)
}

// -- the switch --------------------------------------------------------

func TestAfterTickDisabledNeverTouchesThePane(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, cfg, zellij.Adapt(f), s, Options{})

	if got := c.AfterTick(tickReport("tevel-a1")); got != nil {
		t.Fatalf("AfterTick = %+v, want nil (compact.enabled is false by default)", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
	if got := compactEvents(t, s); len(got) != 0 {
		t.Errorf("compact events = %v, want none", got)
	}
}

// -- the bead-close trigger ----------------------------------------------

func TestAClosedBeadResetsAndBriefsTheHomePane(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	typed := typedInto(f, homePane)
	if len(typed) != 2 {
		t.Fatalf("typed = %v, want [reset, brief]", typed)
	}
	reset, brief := typed[0], typed[1]
	if reset != resetLine {
		t.Errorf("reset = %q, want %q", reset, resetLine)
	}
	// The brief leads with the harness's own way of loading the runbook, so
	// the agent reads its instructions and this line in one turn.
	if !strings.HasPrefix(brief, skillCmd) {
		t.Errorf("brief = %q, want prefix %q", brief, skillCmd)
	}
	for _, want := range []string{"tevel-a1", "4242", "do NOT start another one"} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief = %q, want to contain %q", brief, want)
		}
	}
	if !slices.Equal(outcome.Closed, []string{"tevel-a1"}) {
		t.Errorf("outcome.Closed = %v, want [tevel-a1]", outcome.Closed)
	}
	if !outcome.Sent {
		t.Error("outcome.Sent = false, want true")
	}
}

// TestTheBriefIsOneLine: a TUI agent reads Enter as submit, so a second
// line lands in the next prompt.
func TestTheBriefIsOneLine(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	c.AfterTick(tickReport("tevel-a1"))

	typed := typedInto(f, homePane)
	if len(typed) < 2 {
		t.Fatalf("typed = %v, want at least 2 lines", typed)
	}
	if strings.Contains(typed[1], "\n") {
		t.Errorf("brief = %q, want no newline", typed[1])
	}
}

func TestTheResetIsJournalledWithItsMarker(t *testing.T) {
	cfg, s := newFixture(t)
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(zellij.NewFake()), s, Options{})

	c.AfterTick(tickReport("tevel-a1", "tevel-b2"))

	recs := compactEvents(t, s)
	if len(recs) != 1 {
		t.Fatalf("compact events = %v, want exactly one", recs)
	}
	recorded := recs[0]
	if recorded["nonce"] != "n0nce" {
		t.Errorf("nonce = %v, want n0nce", recorded["nonce"])
	}
	closed, _ := recorded["closed"].([]any)
	if len(closed) != 2 || closed[0] != "tevel-a1" || closed[1] != "tevel-b2" {
		t.Errorf("closed = %v, want [tevel-a1 tevel-b2]", recorded["closed"])
	}
	reason, _ := recorded["reason"].(string)
	if !strings.Contains(reason, "2 bead(s) closed") {
		t.Errorf("reason = %q, want to contain '2 bead(s) closed'", reason)
	}
}

func TestOnBeadClosedOffIgnoresAClose(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.OnBeadClosed = false
		c.TokensCommand = nil
	})
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	if got := c.AfterTick(tickReport("tevel-a1")); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
}

func TestNoteClosedDedupesInFirstSeenOrder(t *testing.T) {
	c := &Compactor{}

	// Build first report with multiple actions
	report1 := &scheduler.TickReport{HomeTab: "Agentic", Active: 5}
	report1.Add(beadClosedKind, "tevel-b2", "closed")
	report1.Add(beadClosedKind, "tevel-a1", "closed")
	report1.Add(beadClosedKind, "tevel-b2", "closed") // duplicate
	report1.Add("spawned", "tevel-z9", "spawned")     // different kind
	report1.Add(beadClosedKind, "", "closed")         // empty RunID

	c.noteClosed(report1)

	// Build second report with more beads
	report2 := &scheduler.TickReport{HomeTab: "Agentic", Active: 2}
	report2.Add(beadClosedKind, "tevel-c3", "closed")
	report2.Add(beadClosedKind, "tevel-a1", "closed") // duplicate from first report

	c.noteClosed(report2)

	if !slices.Equal(c.closed, []string{"tevel-b2", "tevel-a1", "tevel-c3"}) {
		t.Errorf("c.closed = %v, want [tevel-b2 tevel-a1 tevel-c3]", c.closed)
	}
}

// -- the cooldown ----------------------------------------------------------

func TestASecondCloseInsideTheCooldownWaits(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	c.AfterTick(tickReport("tevel-a1"))
	if got := c.AfterTick(tickReport("tevel-b2")); got != nil {
		t.Fatalf("second AfterTick = %+v, want nil (still cooling down)", got)
	}

	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2 (the first reset and its brief, nothing more)", got)
	}
}

// TestABeadClosingInsideTheCooldownIsNamedByTheNextBrief: cooling down must
// not mean forgetting — nothing else will ever name that bead.
func TestABeadClosingInsideTheCooldownIsNamedByTheNextBrief(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 30.0 })
	f := zellij.NewFake()
	clock := newFrozenClock()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{Clock: clock.Now})

	c.AfterTick(tickReport("tevel-a1"))
	c.AfterTick(tickReport("tevel-b2")) // refused: still cooling down
	clock.now = clock.now.Add(5 * time.Minute)
	c.AfterTick(tickReport()) // nothing closed this tick

	typed := typedInto(f, homePane)
	if len(typed) == 0 {
		t.Fatal("typed = [], want at least one line")
	}
	if !strings.Contains(typed[len(typed)-1], "tevel-b2") {
		t.Errorf("last typed = %q, want to contain tevel-b2", typed[len(typed)-1])
	}
}

// TestTheCooldownSurvivesAReload: a re-exec is a fresh process; the clock it
// must honour is in the journal. A second Compactor over the same store —
// the re-exec analogue — must inherit the first one's cooldown.
func TestTheCooldownSurvivesAReload(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 300.0 })
	clock := newFrozenClock()
	first := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Clock: clock.Now})
	first.AfterTick(tickReport("tevel-a1"))

	successor := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Clock: clock.Now})

	if got := successor.AfterTick(tickReport("tevel-b2")); got != nil {
		t.Fatalf("successor AfterTick = %+v, want nil (cooldown inherited from the journal)", got)
	}
}

// -- the token ceiling -----------------------------------------------------

func TestAContextPastTheThresholdResetsWithNothingClosed(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokenThreshold = 100_000
		c.TokensCommand = []string{"probe"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "120000\n", 0)
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{Runner: runner})

	outcome := c.AfterTick(tickReport())

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if outcome.Tokens != 120000 {
		t.Errorf("Tokens = %d, want 120000", outcome.Tokens)
	}
	typed := typedInto(f, homePane)
	if len(typed) < 2 || !strings.Contains(typed[1], "Nothing finished since the last reset") {
		t.Errorf("typed = %v, want the no-closes brief", typed)
	}
}

func TestAContextUnderTheThresholdIsLeftAlone(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokenThreshold = 100_000
		c.TokensCommand = []string{"probe"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "99999", 0)
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{Runner: runner})

	if got := c.AfterTick(tickReport()); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
}

// TestTheProbeIsHandedTheMarkerFromTheLastBrief: a probe cannot find the
// post-reset session without it.
func TestTheProbeIsHandedTheMarkerFromTheLastBrief(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.CooldownSeconds = 0.0
		c.TokensCommand = []string{"probe"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "1", 0)
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{
		Runner:      runner,
		NonceSource: func() string { return "marker1" },
	})

	c.AfterTick(tickReport())           // measures with no marker yet
	c.AfterTick(tickReport("tevel-a1")) // closes a bead: resets, mints one
	c.AfterTick(tickReport())           // measures again

	opts := runner.OptionsMatching("probe")
	if len(opts) != 2 {
		t.Fatalf("probe calls = %d, want 2 (the two measuring ticks)", len(opts))
	}
	if got := opts[0].Env[NonceEnv]; got != "" {
		t.Errorf("first probe nonce = %q, want empty", got)
	}
	if got := opts[1].Env[NonceEnv]; got != "marker1" {
		t.Errorf("second probe nonce = %q, want marker1", got)
	}
}

// TestARelativeProbeIsResolvedAgainstTheRepoRoot: a path in a config file
// must not depend on who started the loop.
func TestARelativeProbeIsResolvedAgainstTheRepoRoot(t *testing.T) {
	cfg, s := newFixture(t)
	probeDir := filepath.Join(cfg.RepoRoot, "scripts")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	probe := filepath.Join(probeDir, "context-tokens")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\necho 1\n"), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokensCommand = []string{"scripts/context-tokens"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{probe}, "1", 0)
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Runner: runner})

	c.AfterTick(tickReport())

	calls := runner.CallsMatching(probe)
	if len(calls) != 1 {
		t.Fatalf("calls matching %q = %v, want exactly one", probe, runner.Calls)
	}
	if !slices.Equal(calls[0], []string{probe}) {
		t.Errorf("argv = %v, want [%s]", calls[0], probe)
	}
}

// TestAProbeOnThePathIsLeftAlone: only a name that exists under the root is
// rewritten; $PATH still works.
func TestAProbeOnThePathIsLeftAlone(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokensCommand = []string{"context-tokens", "--flag"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"context-tokens"}, "1", 0)
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Runner: runner})

	c.AfterTick(tickReport())

	if len(runner.Calls) != 1 {
		t.Fatalf("calls = %v, want exactly one", runner.Calls)
	}
	want := []string{"context-tokens", "--flag"}
	if !slices.Equal(runner.Calls[0], want) {
		t.Errorf("argv = %v, want %v", runner.Calls[0], want)
	}
}

// TestParseTokensReadsTheLastNonBlankLineAcrossCRLF pins the line walk: a
// "\r\n" probe output reads its last non-blank line's integer.
func TestParseTokensReadsTheLastNonBlankLineAcrossCRLF(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokensCommand = []string{"probe"}
	})
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{
		Runner: &process.RecordingRunner{},
		Notify: func(string) {},
	})
	got := c.parseTokens("noise\r\n42\r\n")
	if got == nil || *got != 42 {
		t.Fatalf("parseTokens = %v, want 42", got)
	}
}

// TestAnUnusableProbeAnswerNeverResets: an unmeasurable context is not
// evidence of a large one.
func TestAnUnusableProbeAnswerNeverResets(t *testing.T) {
	cases := []struct {
		name       string
		stdout     string
		returncode int
		complaint  string
	}{
		{"empty", "", 0, "printed nothing"},
		{"not-a-number", "not-a-number", 0, `printed "not-a-number", which is not a token count`},
		{"underscore", "1_000", 0, `printed "1_000", which is not a token count`},
		{"unicode-digit", "\u0663", 0, "printed \"\u0663\", which is not a token count"},
		{"nonzero-exit", "100000", 1, "exited 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, s := newFixture(t)
			settings := compactConfig(cfg, func(c *config.Compact) {
				c.TokenThreshold = 1
				c.TokensCommand = []string{"probe"}
			})
			runner := &process.RecordingRunner{}
			runner.Register([]string{"probe"}, tc.stdout, tc.returncode)
			var notes []string
			f := zellij.NewFake()
			c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{
				Runner: runner,
				Notify: func(m string) { notes = append(notes, m) },
			})

			if got := c.AfterTick(tickReport()); got != nil {
				t.Fatalf("AfterTick = %+v, want nil", got)
			}
			if got := typedInto(f, homePane); len(got) != 0 {
				t.Errorf("typed = %v, want none", got)
			}
			found := false
			for _, n := range notes {
				if strings.Contains(n, tc.complaint) {
					found = true
				}
			}
			if !found {
				t.Errorf("notes = %v, want one containing %q", notes, tc.complaint)
			}
		})
	}
}

func TestABrokenProbeIsReportedOnceNotOncePerTick(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.TokensCommand = []string{"probe"} })
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "", 1)
	var notes []string
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{
		Runner: runner,
		Notify: func(m string) { notes = append(notes, m) },
	})

	for range 5 {
		c.AfterTick(tickReport())
	}

	if len(notes) != 1 {
		t.Errorf("notes = %v, want exactly one", notes)
	}
}

func TestNoProbeMeansNoTokenCeiling(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.TokenThreshold = 1
		c.TokensCommand = nil
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "9999999", 0) // never reached
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Runner: runner})

	if got := c.AfterTick(tickReport()); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("calls = %v, want none", runner.Calls)
	}
}

// -- the edited-runbook trigger --------------------------------------------

// TestAFirstReadingIsRecordedButNeverActedOn: nothing can have changed from
// no record at all. Without this the first tick after this ships resets a
// supervisor that has just started the loop, for an edit nobody made.
func TestAFirstReadingIsRecordedButNeverActedOn(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	report := tickReport()
	report.PromptsSupervisor = "v1"
	if got := c.AfterTick(report); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
	if got := promptsSeen(t, s); !slices.Equal(got, []string{"v1"}) {
		t.Errorf("promptsSeen = %v, want [v1]", got)
	}
}

func TestAnEditedRunbookResetsTheSupervisor(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1) // baseline

	r2 := tickReport()
	r2.PromptsSupervisor = "v2"
	outcome := c.AfterTick(r2)

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !strings.Contains(outcome.Reason, "runbook was edited") {
		t.Errorf("Reason = %q, want to contain 'runbook was edited'", outcome.Reason)
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
	if got := promptsSeen(t, s); !slices.Equal(got, []string{"v1", "v2"}) {
		t.Errorf("promptsSeen = %v, want [v1 v2]", got)
	}
}

func TestTheSameEditDoesNotResetTwice(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1)
	r2 := tickReport()
	r2.PromptsSupervisor = "v2"
	c.AfterTick(r2)

	r3 := tickReport()
	r3.PromptsSupervisor = "v2"
	if got := c.AfterTick(r3); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
}

// TestABeadCloseResetAlsoSettlesAPendingEdit: one reset re-reads the runbook
// whatever prompted it. Leaving the reading pending would reset the pane a
// second time on the next tick for a change the first reset had already
// resolved.
func TestABeadCloseResetAlsoSettlesAPendingEdit(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1)

	r2 := tickReport("tevel-a1")
	r2.PromptsSupervisor = "v2"
	first := c.AfterTick(r2)
	r3 := tickReport()
	r3.PromptsSupervisor = "v2"
	second := c.AfterTick(r3)

	if first == nil {
		t.Fatal("first AfterTick = nil, want an Outcome")
	}
	if !strings.Contains(first.Reason, "bead(s) closed") {
		t.Errorf("first.Reason = %q, want to contain 'bead(s) closed'", first.Reason)
	}
	if second != nil {
		t.Fatalf("second AfterTick = %+v, want nil (edit already settled by the first reset)", second)
	}
}

// TestAResetThatNeverLandedLeavesTheEditPending: adopting a reading nobody
// acted on is how the edit goes unnoticed.
func TestAResetThatNeverLandedLeavesTheEditPending(t *testing.T) {
	cfg, s := newFixture(t)
	busy := zellij.NewFake()
	busy.Screens[homePane] = []string{"frame-1", "frame-2", "frame-3", "frame-4"}
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.CooldownSeconds = 0.0
		c.SettlePollSeconds = 1.0
		c.SettleTimeoutSeconds = 3.0
	})
	c := mustNewCompactor(t, settings, zellij.Adapt(busy), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1)

	r2 := tickReport()
	r2.PromptsSupervisor = "v2"
	deferred := c.AfterTick(r2)

	if deferred == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if deferred.Sent {
		t.Error("deferred.Sent = true, want false")
	}
	if got := promptsSeen(t, s); !slices.Equal(got, []string{"v1"}) {
		t.Errorf("promptsSeen = %v, want [v1]", got)
	}

	// The pane goes quiet; the edit is still owed a reset.
	idle := zellij.NewFake()
	later := mustNewCompactor(t, settings, zellij.Adapt(idle), s, Options{})
	r3 := tickReport()
	r3.PromptsSupervisor = "v2"
	if got := later.AfterTick(r3); got == nil {
		t.Error("later AfterTick = nil, want an Outcome (edit still owed a reset)")
	}
}

// TestTheRunbookTriggerSurvivesAReload: the process that notices an edit is
// rarely the one that was running when it landed.
func TestTheRunbookTriggerSurvivesAReload(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	first := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	first.AfterTick(r1)

	successor := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{})
	r2 := tickReport()
	r2.PromptsSupervisor = "v2"
	if got := successor.AfterTick(r2); got == nil {
		t.Error("successor AfterTick = nil, want an Outcome")
	}
}

// TestNoSupervisorPromptConfiguredNeverResets: an empty prompt list is the
// off position, not the loudest setting.
func TestNoSupervisorPromptConfiguredNeverResets(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	r := tickReport()
	r.PromptsSupervisor = ""
	if got := c.AfterTick(r); got != nil {
		t.Fatalf("AfterTick = %+v, want nil", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
	if got := promptsSeen(t, s); len(got) != 0 {
		t.Errorf("promptsSeen = %v, want none", got)
	}
}

// TestAnEditDoesNotRunTheTokenProbe: cheapest certain answer first — a
// subprocess is not needed to settle this.
func TestAnEditDoesNotRunTheTokenProbe(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.CooldownSeconds = 0.0
		c.TokensCommand = []string{"probe"}
	})
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "1", 0)
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Runner: runner})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1)
	runner.Calls = nil
	runner.CallOptions = nil

	r2 := tickReport()
	r2.PromptsSupervisor = "v2"
	c.AfterTick(r2)

	if len(runner.Calls) != 0 {
		t.Errorf("calls = %v, want none", runner.Calls)
	}
}

func TestResetNowSettlesTheReadingItWasHanded(t *testing.T) {
	cfg, s := newFixture(t)
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(zellij.NewFake()), s, Options{})
	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	c.AfterTick(r1)

	c.ResetNow("by hand", nil, "v2")

	if got := promptsSeen(t, s); !slices.Equal(got, []string{"v1", "v2"}) {
		t.Errorf("promptsSeen = %v, want [v1 v2]", got)
	}
}

// -- settling ----------------------------------------------------------

// TestAPaneThatIsStillRepaintingIsLeftAlone: a reset typed into a mid-turn
// agent arrives as a prompt, not a reset.
func TestAPaneThatIsStillRepaintingIsLeftAlone(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	f.Screens[homePane] = []string{"frame-1", "frame-2", "frame-3", "frame-4", "frame-5"}
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.SettlePollSeconds = 1.0
		c.SettleTimeoutSeconds = 3.0
	})
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if outcome.Sent {
		t.Error("Sent = true, want false")
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
	if got := compactEvents(t, s); len(got) != 0 {
		t.Errorf("compact events = %v, want none", got)
	}
	// Deferred, not dropped: the close is still owed a brief.
	if got := c.closed; !slices.Equal(got, []string{"tevel-a1"}) {
		t.Errorf("closed = %v, want [tevel-a1]", got)
	}
	found := false
	for _, e := range outcome.Errors {
		if strings.Contains(e, "mid-turn") {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %v, want one containing 'mid-turn'", outcome.Errors)
	}
}

// TestAnIdlePaneIsResetAndBriefed: a pane with a static screen is a
// supervisor waiting for something to do.
func TestAnIdlePaneIsResetAndBriefed(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake() // a pane with no scripted frames is frozen
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if !outcome.Settled {
		t.Error("Settled = false, want true")
	}
	// Two samples to establish it was idle, two more to see the reset finish.
	want := []string{homePane, homePane, homePane, homePane}
	if !slices.Equal(f.Dumped, want) {
		t.Errorf("Dumped = %v, want %v", f.Dumped, want)
	}
}

// TestAPaneThatNeverSettlesAfterTheResetIsBriefedAnyway: a context that went
// blank with no explanation is worse than an early brief.
func TestAPaneThatNeverSettlesAfterTheResetIsBriefedAnyway(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	f.Screens[homePane] = []string{"idle", "idle", "resetting-1", "resetting-2", "resetting-3"}
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.SettlePollSeconds = 1.0
		c.SettleTimeoutSeconds = 3.0
	})
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if outcome.Settled {
		t.Error("Settled = true, want false")
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
	if !strings.Contains(outcome.Describe(), "never settled") {
		t.Errorf("Describe = %q, want to contain 'never settled'", outcome.Describe())
	}
}

func TestAZeroSettleSendsTheBriefWithoutLooking(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	settings := compactConfig(cfg, func(c *config.Compact) { c.SettlePollSeconds = 0.0 })
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	c.AfterTick(tickReport("tevel-a1"))

	if len(f.Dumped) != 0 {
		t.Errorf("Dumped = %v, want none", f.Dumped)
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
}

// -- failure policy ------------------------------------------------------

// TestAResetThatNeverLandedChangesNothing: nothing is journalled, no
// cooldown starts, and the closes stay pending.
func TestAResetThatNeverLandedChangesNothing(t *testing.T) {
	cfg, s := newFixture(t)
	f := newRefusingZellij(1)
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if outcome.Sent {
		t.Error("Sent = true, want false")
	}
	if got := compactEvents(t, s); len(got) != 0 {
		t.Errorf("compact events = %v, want none", got)
	}
	if got := typedInto(f.Fake, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none", got)
	}
	if got := c.closed; !slices.Equal(got, []string{"tevel-a1"}) {
		t.Errorf("closed = %v, want [tevel-a1]", got)
	}
	if !strings.Contains(outcome.Describe(), "NOT reset") {
		t.Errorf("Describe = %q, want to contain 'NOT reset'", outcome.Describe())
	}
}

// TestAResetWhoseBriefFailedIsStillRecorded: the context is gone either way;
// a retry would clear the pane a second time.
func TestAResetWhoseBriefFailedIsStillRecorded(t *testing.T) {
	cfg, s := newFixture(t)
	f := newRefusingZellij(2)
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if got := len(compactEvents(t, s)); got != 1 {
		t.Errorf("compact events = %d, want 1", got)
	}
	found := false
	for _, e := range outcome.Errors {
		if strings.Contains(e, "could not brief") {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %v, want one containing 'could not brief'", outcome.Errors)
	}
	if got := c.closed; len(got) != 0 {
		t.Errorf("closed = %v, want none", got)
	}
}

// TestAnUnreadablePaneNeitherDefersNorStopsTheBrief: a dump that fails is
// not evidence of a busy pane — the asymmetry that stops a broken
// dump-screen from masquerading as a permanently mid-turn supervisor and
// switching this mechanism off in silence.
func TestAnUnreadablePaneNeitherDefersNorStopsTheBrief(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	f.DumpErrors[homePane] = struct{}{}
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
	if outcome.Settled {
		t.Error("Settled = true, want false")
	}
	var beforeFound, afterFound bool
	for _, e := range outcome.Errors {
		if strings.Contains(e, "before the reset") {
			beforeFound = true
		}
		if strings.Contains(e, "while it reset") {
			afterFound = true
		}
	}
	if !beforeFound {
		t.Errorf("errors = %v, want one containing 'before the reset'", outcome.Errors)
	}
	if !afterFound {
		t.Errorf("errors = %v, want one containing 'while it reset'", outcome.Errors)
	}
}

// -- the hand-driven path --------------------------------------------------

func TestResetNowIgnoresTheCooldownAndNeedsNoTick(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{})
	c.AfterTick(tickReport("tevel-a1"))

	outcome := c.ResetNow("asked for by hand", nil, "")

	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if got := len(compactEvents(t, s)); got != 2 {
		t.Errorf("compact events = %d, want 2", got)
	}
	typed := typedInto(f, homePane)
	if len(typed) == 0 {
		t.Fatal("typed = [], want at least one line")
	}
	brief := typed[len(typed)-1]
	if !strings.Contains(brief, "Nothing finished since the last reset") {
		t.Errorf("brief = %q, want to contain 'Nothing finished since the last reset'", brief)
	}
	// No tick to quote, so the brief does not claim a pane count it cannot know.
	if strings.Contains(brief, "pane(s) were working") {
		t.Errorf("brief = %q, want no pane count", brief)
	}
}

// TestResetNowDoesNotDeferOnABusyPane: the caller is mid-turn by
// construction — deferring would never fire at all.
func TestResetNowDoesNotDeferOnABusyPane(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	f.Screens[homePane] = []string{"frame-1", "frame-2", "frame-3", "frame-4"}
	settings := compactConfig(cfg, func(c *config.Compact) {
		c.SettlePollSeconds = 1.0
		c.SettleTimeoutSeconds = 3.0
	})
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	outcome := c.ResetNow("proving the bindings", nil, "")

	if !outcome.Sent {
		t.Error("Sent = false, want true")
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2", got)
	}
}

func TestAnUnboundSkillCommandStillBriefs(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.SkillCommand = "" })
	f := zellij.NewFake()
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{})

	c.AfterTick(tickReport("tevel-a1"))

	typed := typedInto(f, homePane)
	if len(typed) < 2 {
		t.Fatalf("typed = %v, want at least 2 lines", typed)
	}
	brief := typed[1]
	wantPrefix := "[" + NoncePrefix + " "
	if !strings.HasPrefix(brief, wantPrefix) {
		t.Errorf("brief = %q, want prefix %q", brief, wantPrefix)
	}
	if !strings.Contains(brief, "tevel-a1") {
		t.Errorf("brief = %q, want to contain tevel-a1", brief)
	}
}

// -- per-domain (several attached fleets, one conductor process) -----------

// TestTheHomePaneComesFromTheConstructorNotFromZellij proves reset() gets
// the pane from c.homePaneID, not by asking zellij: the fake's own
// HomePane is deliberately set to something else, and only the constructor-
// supplied id is ever written to.
func TestTheHomePaneComesFromTheConstructorNotFromZellij(t *testing.T) {
	cfg, s := newFixture(t)
	f := zellij.NewFake()
	f.HomePane = "some-other-pane"
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(f), s, Options{HomePaneID: homePane})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil || !outcome.Sent {
		t.Fatalf("AfterTick = %+v, want a sent Outcome", outcome)
	}
	typed := typedInto(f, homePane)
	if len(typed) != 2 || typed[0] != resetLine {
		t.Errorf("typed into %s = %v, want [%s, brief]", homePane, typed, resetLine)
	}
	if got := typedInto(f, "some-other-pane"); len(got) != 0 {
		t.Errorf("typed into some-other-pane = %v, want none", got)
	}
}

// TestTwoDomainsCooldownsAreIndependent: resetting one domain must not hold
// another domain's own cooldown open — or the reverse. One shared cooldown
// would be exactly the bug per-domain model.Compaction exists to fix.
func TestTwoDomainsCooldownsAreIndependent(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 300.0 })
	const alphaPane, betaPane = "terminal_alpha", "terminal_beta"
	alphaZellij, betaZellij := zellij.NewFake(), zellij.NewFake()
	alpha := mustNewCompactor(t, settings, zellij.Adapt(alphaZellij), s, Options{HomePaneID: alphaPane, Domain: "alpha"})
	beta := mustNewCompactor(t, settings, zellij.Adapt(betaZellij), s, Options{HomePaneID: betaPane, Domain: "beta"})

	if got := alpha.AfterTick(tickReport("tevel-a1")); got == nil {
		t.Fatal("alpha AfterTick = nil, want an Outcome (starts alpha's own cooldown)")
	}
	if got := beta.AfterTick(tickReport("tevel-b1")); got == nil {
		t.Fatal("beta AfterTick = nil, want an Outcome (beta is unaffected by it)")
	}
	if got := alpha.AfterTick(tickReport("tevel-a2")); got != nil {
		t.Fatalf("alpha second AfterTick = %+v, want nil (alpha is the one cooling down)", got)
	}

	if got := len(typedInto(alphaZellij, alphaPane)); got != 2 {
		t.Errorf("alpha typed count = %d, want 2", got)
	}
	if got := len(typedInto(betaZellij, betaPane)); got != 2 {
		t.Errorf("beta typed count = %d, want 2", got)
	}
}

func TestTheResetAndThePromptsReadingAreJournalledWithTheirDomain(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.CooldownSeconds = 0.0 })
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Domain: "ops"})

	r := tickReport("tevel-a1")
	r.PromptsSupervisor = "v1"
	c.AfterTick(r)

	recs := compactEvents(t, s)
	if len(recs) != 1 {
		t.Fatalf("compact events = %v, want exactly one", recs)
	}
	if recs[0]["domain"] != "ops" {
		t.Errorf("compacted domain = %v, want ops", recs[0]["domain"])
	}

	seenRecs, err := journal.Read(s.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("journal.Read: %v", err)
	}
	var seenDomain any
	found := false
	for _, e := range seenRecs {
		if e.Event == events.SchedulerPromptsSeen {
			seenDomain = e.Data["domain"]
			found = true
		}
	}
	if !found {
		t.Fatal("no scheduler.prompts_seen event recorded")
	}
	if seenDomain != "ops" {
		t.Errorf("prompts_seen domain = %v, want ops", seenDomain)
	}
}

// -- New's own contract: Env is required ------------------------------------

// TestNewRefusesANilEnv holds the declared output contract literally: New's
// Env is REQUIRED, with no os.Environ() fallback (RULE 1 — see the package
// doc comment on Compactor.env and internal/process/options_env_guard_test.go).
func TestNewRefusesANilEnv(t *testing.T) {
	cfg, s := newFixture(t)
	_, err := New(cfg, zellij.Adapt(zellij.NewFake()), s, Options{HomePaneID: homePane})

	if err == nil {
		t.Fatal("New with a nil Env = nil error, want a refusal")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("New with a nil Env error = %v, want errs.ErrScheduler", err)
	}
}

// TestMeasureTokensHandsTheProbeExactlyCallerEnvPlusNonce is the guard's own
// subject [AC 8, AC 9, AC 10]: the env handed to the probe is the caller-
// supplied env plus the nonce, asserted key by key — never through %v/%+v,
// which is exactly the shape options_env_guard_test.go's RULE 2 forbids for
// a whole process.Options.
func TestMeasureTokensHandsTheProbeExactlyCallerEnvPlusNonce(t *testing.T) {
	cfg, s := newFixture(t)
	settings := compactConfig(cfg, func(c *config.Compact) { c.TokensCommand = []string{"probe"} })
	runner := &process.RecordingRunner{}
	runner.Register([]string{"probe"}, "1", 0)
	callerEnv := map[string]string{"PATH": "/usr/bin", "HOME": "/home/x"}
	c := mustNewCompactor(t, settings, zellij.Adapt(zellij.NewFake()), s, Options{Runner: runner, Env: callerEnv})

	c.MeasureTokens()

	opts := runner.OptionsMatching("probe")
	if len(opts) != 1 {
		t.Fatalf("OptionsMatching(probe) = %d calls, want 1", len(opts))
	}
	env := opts[0].Env
	want := map[string]string{"PATH": "/usr/bin", "HOME": "/home/x", NonceEnv: ""}
	if len(env) != len(want) {
		t.Fatalf("env has %d keys, want %d: %v", len(env), len(want), env)
	}
	for k, v := range want {
		got, ok := env[k]
		if !ok || got != v {
			t.Errorf("env[%q] = %q, ok=%v, want %q", k, got, ok, v)
		}
	}
	// The caller's own map must not be mutated by the per-call nonce addition
	// (RULE 1's "per-call addition on top of a caller-supplied env" builds a
	// COPY): callerEnv still has exactly its original two keys.
	if len(callerEnv) != 2 {
		t.Errorf("callerEnv = %v, want unmutated (2 keys)", callerEnv)
	}
}

// TestComposeBriefMentionsPendingQuestions: the questions clause is real
// production code — proven here so it is not left unverified.
func TestComposeBriefMentionsPendingQuestions(t *testing.T) {
	cfg, s := newFixture(t)
	c := mustNewCompactor(t, compactConfig(cfg, nil), zellij.Adapt(zellij.NewFake()), s, Options{})
	report := tickReport()
	report.Questions = []map[string]string{{"run": "tevel-a1"}, {"run": "tevel-b2"}}

	brief := c.ComposeBrief(report, nil, "nonce1")

	if !strings.Contains(brief, "2 question(s) are waiting on you") {
		t.Errorf("brief = %q, want to mention the 2 pending questions", brief)
	}
	if !strings.Contains(brief, "`"+config.Program+" questions`") {
		t.Errorf("brief = %q, want to name `%s questions`", brief, config.Program)
	}
}

// -- store failures degrade rather than abort -------------------------------
//
// Three paths documented at length in compact.go — loadOnce's unreadable-
// journal fallback, reset's own store.Record failure, and adoptPrompts'
// store.Record failure — degrade rather than abort, because
// AfterTick/ResetNow have no error return. A degrade that is only
// described in a comment and never exercised is an assertion nothing
// checks: if notify() silently stopped firing, or the tick started
// aborting instead of continuing, every other test in this file would
// still pass. These three prove both halves for each path: the message,
// and that the operation completed rather than crashing.
//
// Both provocations are ROOT-PROOF (CI runs go test ./... as uid 0):
// ENAMETOOLONG for the read side (a 300-byte path component — the same
// shape internal/scheduler/core_test.go's own
// TestCoreMeasureStartPropagatesAStoreLoadRunFailure uses, reused rather
// than re-derived) and EISDIR for the write side (a directory sitting at
// the journal file's own path — opening a directory O_RDWR fails for every
// uid, not just non-root). Neither depends on a permission bit CI's root
// would bypass.

// unreadableJournalCompactStore builds a Store whose OWN journal read fails
// with ENAMETOOLONG: state_dir carries a 300-byte path component, so every
// path under it — including config.SchedulerRunID's journal — fails at
// os.Open regardless of whether "runs/" or the run id exist, because the
// too-long component is resolved before either.
func unreadableJournalCompactStore(t *testing.T) (config.Config, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{RepoRoot: dir, StateDir: filepath.Join(dir, strings.Repeat("y", 300))}
	return cfg, store.New(cfg, newFrozenClock().Now)
}

// makeJournalPathADirectory forces every future store.Record on runID's
// journal to fail EISDIR, while leaving a PRIOR store.LoadRun (or
// journal.Read) of the same path unaffected: IterEvents' own isNotAFile
// check treats a directory at the journal's path as "no journal" — the
// same harmless reading a missing file gets — so this fixture isolates a
// WRITE failure without also breaking the read loadOnce already did.
func makeJournalPathADirectory(t *testing.T, s *store.Store, runID string) {
	t.Helper()
	p := s.JournalPath(runID)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", p, err)
	}
}

// TestLoadOnceUnreadableJournalCoolsDownThisTickWithoutTypingIntoThePane
// proves loadOnce's own documented fallback: "an unreadable journal leaves
// the cooldown looking unstarted, which is the one wrong answer that can
// reset a pane twice, so a failure is reported and treated as 'cooling
// down' for this tick." A bead is closed and on_bead_closed is on — under
// a readable (empty) journal this would reset and type into the pane, so
// "nothing was typed" is the discriminating signal that the forced cooldown
// actually held, not merely that AfterTick returned nil for some other
// reason.
//
// It also asserts c.loaded directly: loadOnce leaves c.loaded false on a
// read failure, on purpose — "only this process
// writes them, so after the first read memory is authoritative" holds only
// once a read has actually SUCCEEDED. A `c.loaded = true` mutant in the
// failure branch would still cool this tick down (the forced lastAt does
// that on its own) and would still pass every other assertion here, so the
// field has to be checked directly rather than inferred from behaviour a
// single tick cannot distinguish it from.
func TestLoadOnceUnreadableJournalCoolsDownThisTickWithoutTypingIntoThePane(t *testing.T) {
	cfg, s := unreadableJournalCompactStore(t)
	settings := compactConfig(cfg, nil)
	f := zellij.NewFake()
	var notes []string
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{
		Notify: func(m string) { notes = append(notes, m) },
	})

	if got := c.AfterTick(tickReport("tevel-a1")); got != nil {
		t.Fatalf("AfterTick = %+v, want nil (an unreadable journal forces cooldown this tick)", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none — a reset must not go through on an unreadable journal", got)
	}
	found := false
	for _, n := range notes {
		if strings.Contains(n, "could not read the scheduler journal") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes = %v, want one containing 'could not read the scheduler journal'", notes)
	}
	if c.loaded {
		t.Error("c.loaded = true after a failed load, want false so a later tick retries the read")
	}
}

// TestResetStoreRecordFailureIsNotifiedButTheResetStillLands proves reset's
// own documented degrade: the reset (and its brief) already landed in the
// pane before the SCHEDULER_COMPACTED write is attempted, so a failure
// there must not retract or hide that — "the reset already landed either
// way, so this is a durability failure, not a decision any caller could
// read as a domain answer." Both halves: Sent stays true and the pane was
// actually typed into (the operation continued), and notify fired.
//
// It then runs TWO MORE ticks, each with a fresh closed bead, and asserts
// nothing new was typed. That is load-bearing, not a nice-to-have: a
// mutant that returns early right after the failed store.Record call
// passes every assertion above unchanged — Sent, the typed count, the
// notify text and the empty compactEvents are all set before that return
// point — while skipping closed.Clear()/c.nonce/c.lastAt+hasLastAt, so the
// pane would be reset on EVERY tick from then on, which is exactly the
// failure the cooldown exists to prevent. One tick cannot see that,
// because a cooldown that never engaged is indistinguishable from one that
// engaged and simply was not tested again.
func TestResetStoreRecordFailureIsNotifiedButTheResetStillLands(t *testing.T) {
	cfg, s := newFixture(t)
	// journal.Read's isNotAFile check reads a directory at the journal's
	// path as "no journal" (empty state, no error), so loadOnce succeeds
	// fine here — only the WRITE this tick's reset attempts will fail.
	makeJournalPathADirectory(t, s, config.SchedulerRunID)
	settings := compactConfig(cfg, nil)
	f := zellij.NewFake()
	var notes []string
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{
		Notify: func(m string) { notes = append(notes, m) },
	})

	outcome := c.AfterTick(tickReport("tevel-a1"))

	if outcome == nil {
		t.Fatal("AfterTick = nil, want an Outcome")
	}
	if !outcome.Sent {
		t.Error("Sent = false, want true — the reset landed before the journal write was attempted")
	}
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count = %d, want 2 (reset + brief) — the tick must not abort on the journal failure", got)
	}
	found := false
	for _, n := range notes {
		if strings.Contains(n, "could not journal it") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes = %v, want one containing 'could not journal it'", notes)
	}
	// No phantom record: journal.Read treats the directory as "no journal",
	// so this also proves the failed write left nothing behind to misread
	// as a successful one.
	if got := compactEvents(t, s); len(got) != 0 {
		t.Errorf("compact events = %v, want none (the write never landed)", got)
	}

	// THE COOLDOWN MUST STILL ENGAGE despite the failed journal write. Two
	// more ticks, each closing a DIFFERENT bead (so a real trigger fires
	// every time — nothing here is refused for lack of something to reset
	// over), and the pane must stay untouched.
	c.AfterTick(tickReport("tevel-b1"))
	c.AfterTick(tickReport("tevel-b2"))
	if got := len(typedInto(f, homePane)); got != 2 {
		t.Errorf("typed count after 3 ticks = %d, want still 2 — the cooldown must engage even "+
			"though the journal write failed (closed.Clear/nonce/lastAt are unconditional, not "+
			"gated on the store.Record error)", got)
	}
}

// TestAdoptPromptsStoreRecordFailureIsNotifiedButTheReadingIsStillAdopted
// proves adoptPrompts' own documented degrade: "the in-memory reading is
// still adopted regardless... only a re-exec would lose an unwritten
// journal entry." Isolated from reset's own store.Record failure by
// picking a scenario reset never runs in at all — the first-reading-seeds-
// a-baseline path, which is the ONLY store.Record call this tick makes.
//
// The discriminating signal for "still adopted in memory": a SECOND tick
// carrying the identical reading must NOT attempt to seed (and therefore
// fail) a second time — if adoption had NOT happened in memory, seedPrompts
// would retry every tick and notify every time. Asserting exactly one
// "could not journal" note after two ticks is what a broken
// "notify but don't actually set c.promptsSupervisor" mutant would fail.
func TestAdoptPromptsStoreRecordFailureIsNotifiedButTheReadingIsStillAdopted(t *testing.T) {
	cfg, s := newFixture(t)
	makeJournalPathADirectory(t, s, config.SchedulerRunID)
	settings := compactConfig(cfg, nil)
	f := zellij.NewFake()
	var notes []string
	c := mustNewCompactor(t, settings, zellij.Adapt(f), s, Options{
		Notify: func(m string) { notes = append(notes, m) },
	})

	r1 := tickReport()
	r1.PromptsSupervisor = "v1"
	if got := c.AfterTick(r1); got != nil {
		t.Fatalf("first AfterTick = %+v, want nil (seeding a baseline never resets)", got)
	}
	r2 := tickReport()
	r2.PromptsSupervisor = "v1"
	if got := c.AfterTick(r2); got != nil {
		t.Fatalf("second AfterTick = %+v, want nil (same reading, nothing to seed again)", got)
	}
	if got := typedInto(f, homePane); len(got) != 0 {
		t.Errorf("typed = %v, want none — seeding a baseline never types into the pane", got)
	}

	journalNotes := 0
	for _, n := range notes {
		if strings.Contains(n, "could not journal the runbook reading") {
			journalNotes++
		}
	}
	if journalNotes != 1 {
		t.Errorf("'could not journal the runbook reading' notes = %d, want exactly 1 (adopted in "+
			"memory after the first failure, so the second identical tick never re-seeds)", journalNotes)
	}
}

// -- Describe quoting -----------------------------------------------------

// containsNonPrint reports whether s has a rune that fails unicode.IsPrint —
// used as a positive control that a control-sequence-bearing input actually
// carries something Describe's output must not.
func containsNonPrint(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return true
		}
	}
	return false
}

// assertPrintableUTF8 fails the test unless s is valid UTF-8 with every rune
// satisfying unicode.IsPrint.
func assertPrintableUTF8(t *testing.T, s string) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Errorf("Describe() = %q, want valid UTF-8", s)
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			t.Errorf("Describe() = %q, contains non-printable rune %U", s, r)
		}
	}
}

// TestDescribeQuotesTextThatDidNotOriginateHere: reason, the joined error
// list and the joined finished list come from outside this process
// (tracker beads, pane ids, zellij/subprocess error text) and are rendered
// %q so a control sequence embedded in any of them cannot corrupt the
// line's structure. The fixed prose and the settled suffix are compile-time
// literals and stay bare.
func TestDescribeQuotesTextThatDidNotOriginateHere(t *testing.T) {
	t.Run("unsent: reason and errors both carry control sequences", func(t *testing.T) {
		reason := "bead tevel-a1 \x1b[31mfailed\x1b[0m"
		errs := []string{"first \x1b[2Kerror", "second error"}
		if !containsNonPrint(reason) || !containsNonPrint(strings.Join(errs, "; ")) {
			t.Fatal("fixture reason/errors do not actually carry a non-printable rune")
		}
		outcome := Outcome{Sent: false, Reason: reason, Errors: errs}

		got := outcome.Describe()
		want := fmt.Sprintf("home pane NOT reset (%q): %q", reason, strings.Join(errs, "; "))
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})

	// This subtest's inputs and expected output are transcribed verbatim
	// from spec.md's Requirement "Outcome.Describe escapes its untrusted
	// operands but not its prose", Scenario "The not-sent branch quotes
	// reason and errors" — the one subtest in this test that is pinned
	// independently of the implementation, so it cannot merely agree with
	// whatever %q happens to do (the idiom internal/process/process_test.go
	// uses for its ESC/BEL row). The `want` literal below is typed with Go
	// escapes for the raw ESC/BEL bytes in the *inputs*, but is a backtick
	// raw string for the *expected* output, so its backslash-x-1-b and
	// backslash-a are literal characters — exactly what %q itself would
	// print, not a second call to %q.
	t.Run("unsent: transcribed verbatim from spec.md (OSC reason, CSI-carrying error)", func(t *testing.T) {
		reason := "budget\x1b]0;x\a"        // an OSC sequence: ESC ] 0 ; x BEL
		errs := []string{"e1\x1b[2J", "e2"} // first entry carries CSI 2 J
		outcome := Outcome{Sent: false, Reason: reason, Errors: errs}

		got := outcome.Describe()
		want := `home pane NOT reset ("budget\x1b]0;x\a"): "e1\x1b[2J; e2"`
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})

	t.Run("sent, settled: closed-bead list carries a control sequence", func(t *testing.T) {
		reason := "token ceiling"
		closed := []string{"tevel-a1\x1b[0m", "tevel-b2"}
		if !containsNonPrint(strings.Join(closed, ", ")) {
			t.Fatal("fixture closed list does not actually carry a non-printable rune")
		}
		outcome := Outcome{Sent: true, Settled: true, Reason: reason, Closed: closed}

		got := outcome.Describe()
		finished := strings.Join(closed, ", ")
		want := fmt.Sprintf(
			"home pane reset and briefed (%q) — finished since the last reset: %q",
			reason, finished,
		)
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})

	// This subtest's expected output is not given verbatim by spec.md: its
	// Scenario "The sent branch quotes reason and the finished list" only
	// says, in prose, that "the reason and the joined list are each quoted
	// with the control bytes escaped, and the surrounding prose is
	// unchanged". The `want` literal below is hand-derived from those
	// words — the reason and the closed-bead join are escaped by typing
	// their %q form directly (backslash-x-1-b for the CSI's ESC byte), not
	// by calling %q on the inputs — so it is an independent transcription
	// of the same spec.md Requirement, not a second computation with the
	// implementation's own format string.
	t.Run("sent, settled: derived from spec.md's prose (reason and finished list both quoted, prose unchanged)", func(t *testing.T) {
		reason := "manual reset"
		closed := []string{"tevel-c3\x1b[2K", "tevel-d4"} // one id carries CSI 2 K
		outcome := Outcome{Sent: true, Settled: true, Reason: reason, Closed: closed}

		got := outcome.Describe()
		want := `home pane reset and briefed ("manual reset") — finished since the last reset: "tevel-c3\x1b[2K, tevel-d4"`
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})

	t.Run("sent, unsettled, nothing closed: finished is quoted nothing, settled suffix bare", func(t *testing.T) {
		reason := "edited runbook"
		outcome := Outcome{Sent: true, Settled: false, Reason: reason, Closed: nil}

		got := outcome.Describe()
		want := fmt.Sprintf(
			"home pane reset and briefed (%q) — finished since the last reset: %q%s",
			reason, "nothing", " (pane never settled; briefed anyway)",
		)
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})

	// The subtest above has no spec-independent oracle: its `want` is built
	// with the IDENTICAL fmt.Sprintf format string and the IDENTICAL literal
	// text ("nothing", the settled suffix) that Outcome.Describe itself
	// hardcodes, so a wording bug in either literal — copied faithfully into
	// both places — would be invisible to it. This subtest is the
	// independent anchor: its `want` is HAND-TYPED (a backtick raw string,
	// the idiom the two transcribed subtests above use), transcribed from
	// spec.md's Requirement "Outcome.Describe escapes its untrusted operands
	// but not its prose", Scenario "An empty finished list is still quoted".
	// The finished-list literal `"nothing"` and the fact that the settled
	// suffix follows it UNQUOTED are given verbatim by that scenario's own
	// words; the reason's quoted form is not given as a literal there, so it
	// is derived instead from the Requirement's prose one paragraph up ("the
	// same quoted form... on both the sent and the not-sent branch") — typed
	// by hand as its %q form, not produced by calling %q on the input here.
	// Unlike the subtest above, this fixture's reason carries a control byte
	// (CSI 2K) so the quoting is actually exercised on this branch rather
	// than only the bare "nothing" fallback and the bare suffix — which also
	// makes assertPrintableUTF8 meaningful here for the first time.
	t.Run("sent, unsettled, nothing closed: hand-typed from spec.md, reason carries a control byte", func(t *testing.T) {
		reason := "edited runbook\x1b[2K" // CSI 2K (erase line): exercises the quoting
		if !containsNonPrint(reason) {
			t.Fatal("fixture reason does not actually carry a non-printable rune")
		}
		outcome := Outcome{Sent: true, Settled: false, Reason: reason, Closed: nil}

		got := outcome.Describe()
		want := `home pane reset and briefed ("edited runbook\x1b[2K") — finished since the last reset: "nothing" (pane never settled; briefed anyway)`
		if got != want {
			t.Errorf("Describe() = %q, want %q", got, want)
		}
		assertPrintableUTF8(t, got)
	})
}

// TestDescribeAppliesNoCapToItsOperands pins the decision that
// Outcome.Describe quotes but does NOT cap its three operands (reason, the
// joined error list, the joined finished list), which Describe's own doc
// comment and .agents/docs/gotchas/scheduler.md both state as current fact.
// The quoting fixtures above are all far shorter than internal/process's
// 200-code-point describeLimit, so a drive-by cap of that size would pass
// them untouched; these operands are each well past it, in multi-byte
// runes so a byte cap and a code-point cap are both caught, and the line
// must carry each one whole, closing quote included.
func TestDescribeAppliesNoCapToItsOperands(t *testing.T) {
	const over = 1000                // code points per operand, far past any plausible cap
	const processDescribeLimit = 200 // mirrors internal/process's unexported describeLimit
	long := func(r rune) string { return strings.Repeat(string(r), over) }
	reason := long('é')
	if utf8.RuneCountInString(reason) <= processDescribeLimit {
		t.Fatal("fixture reason is not longer than describeLimit code points")
	}

	cases := []struct {
		name     string
		outcome  Outcome
		operands []string
	}{
		{
			name:     "unsent: reason and joined errors",
			outcome:  Outcome{Sent: false, Reason: reason, Errors: []string{long('ß'), long('ø')}},
			operands: []string{reason, long('ß') + "; " + long('ø')},
		},
		{
			name:     "sent: reason and joined finished list",
			outcome:  Outcome{Sent: true, Settled: true, Reason: reason, Closed: []string{long('ñ'), long('å')}},
			operands: []string{reason, long('ñ') + ", " + long('å')},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.outcome.Describe()
			for _, operand := range tc.operands {
				if quoted := fmt.Sprintf("%q", operand); !strings.Contains(got, quoted) {
					t.Errorf("Describe() does not carry the whole %d-code-point operand %.20q…; got %d code points",
						utf8.RuneCountInString(operand), operand, utf8.RuneCountInString(got))
				}
			}
		})
	}
}
