package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

func TestDrainOperandErrorsDoNotAppendEvents(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "Epic", beads.WithField("issue_type", "epic"))
	fake.Records["epic2"] = beads.Bead("epic2", "Epic 2", beads.WithField("issue_type", "epic"))
	fake.ChildrenByParent["epic"] = []beads.Record{beads.Bead("one", "One")}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })

	if code, out, errOut := drainCmd(opts, "add", "epic", "extra"); code != exitUsage || out != "" {
		t.Fatalf("extra operand = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if records := admissionJournal(t, opts); len(records) != 0 {
		t.Fatalf("extra operand appended events: %#v", records)
	}
	mustDrain(t, opts, "add", "epic")
	if records := admissionJournal(t, opts); len(records) != 1 {
		t.Fatalf("set events = %#v", records)
	}
	if code, _, errOut := drainCmd(opts, "remove", "epic", "extra"); code != exitUsage {
		t.Fatalf("remove with extra operand = %d: %q", code, errOut)
	}
	if records := admissionJournal(t, opts); len(records) != 1 {
		t.Fatalf("invalid remove appended events: %#v", records)
	}
	mustDrain(t, opts, "allow", "one")
	if records := admissionJournal(t, opts); len(records) != 2 || records[1].Event != events.FocusBeadAllowed {
		t.Fatalf("allow events = %#v", records)
	}
	mustDrain(t, opts, "add", "epic2", "--")
	if records := admissionJournal(t, opts); len(records) != 3 || records[2].Event != events.FocusSet {
		t.Fatalf("terminator events = %#v", records)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain allow` releases a `no-auto` bead inside an epic drain
func TestDrainAllowAcceptsSeveralOperandsAfterTheEpicDrain(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "Epic", beads.WithField("issue_type", "epic"))
	fake.ChildrenByParent["epic"] = []beads.Record{beads.Bead("child", "Child"), beads.Bead("second", "Second"), beads.Bead("third", "Third")}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })

	mustDrain(t, opts, "add", "epic")
	mustDrain(t, opts, "allow", "child")
	out := mustDrain(t, opts, "allow", "second", "third")
	if want := "cleared second for unattended work under epic; the allowance ends with that drain\ncleared third for unattended work under epic; the allowance ends with that drain\n"; out != want {
		t.Fatalf("several-operand allow output = %q, want %q", out, want)
	}
	records := admissionJournal(t, opts)
	if len(records) != 4 {
		t.Fatalf("records = %#v", records)
	}
	for i, want := range []string{"child", "second", "third"} {
		record := records[i+1]
		bead, _ := record.Data["bead"].(string)
		if record.Event != events.FocusBeadAllowed || bead != want {
			t.Fatalf("allow record %d = %#v, want bead %q", i, record, want)
		}
	}
}

func TestAdmissionMutationsIgnoreJSONAndAreInvocationIsolated(t *testing.T) {
	// A fleet pane exports LOTAN_STATE_DIR, which outranks the config
	// file's state_dir; isolateEnvironment clears it so the assertion below sees
	// the config layer.
	isolateEnvironment(t)
	repo := t.TempDir()
	configuredState := filepath.Join(repo, "configured-state")
	configPath := filepath.Join(repo, "admission.toml")
	if err := os.WriteFile(configPath, []byte("state_dir = \""+configuredState+"\"\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	// Admission commands must take their state directory from the config layer,
	// not a test-only --state-dir override. A closed PATH catches any accidental
	// tracker subprocess use in either direct command seam.
	opts := options{repo: repo}
	t.Setenv("PATH", t.TempDir())
	t.Setenv(repoEnv, t.TempDir())
	t.Setenv(config.ConfigPathEnv, configPath)
	t.Setenv(worker.EnvRun, "synthetic-run")

	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("build config: %v", err)
	}
	if cfg.RepoRoot != repo || cfg.StateDir != configuredState {
		t.Fatalf("resolved config = repo %q state %q", cfg.RepoRoot, cfg.StateDir)
	}
	if _, err := journal.Append(journal.Path(cfg.RunDir("synthetic-run")), journal.Entry{Run: "synthetic-run", Event: events.RunClaimed}, nil); err != nil {
		t.Fatalf("seed synthetic run: %v", err)
	}

	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "Epic", beads.WithField("issue_type", "epic"))
	fake.ChildrenByParent["epic"] = []beads.Record{beads.Bead("child", "Child")}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })

	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%t", asJSON), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			invocationOpts := opts
			invocationOpts.json = asJSON
			if got := runMoleculeSubcommand([]string{"--root", "root", "--bead", "child"}, invocationOpts, &stdout, &stderr); got != exitOK {
				t.Fatalf("molecule report = %d: %q", got, stderr.String())
			}
			stdout.Reset()
			stderr.Reset()
			if got := runMoleculeSubcommand([]string{"--list"}, invocationOpts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("molecule list = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			stdout.Reset()
			if got := runMoleculeSubcommand([]string{"--forget", "root"}, invocationOpts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("molecule forget = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			stdout.Reset()
			stderr.Reset()
			if got := runDrainSubcommand([]string{"add", "epic"}, invocationOpts, &stdout, &stderr); got != exitOK {
				t.Fatalf("drain add = %d: %q", got, stderr.String())
			}
			stdout.Reset()
			stderr.Reset()
			if got := runDrainSubcommand([]string{"allow", "child"}, invocationOpts, &stdout, &stderr); got != exitOK || stdout.String() != "cleared child for unattended work under epic; the allowance ends with that drain\n" || stderr.Len() != 0 {
				t.Fatalf("drain allow = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			stdout.Reset()
			stderr.Reset()
			if got := runDrainSubcommand([]string{"remove", "epic"}, invocationOpts, &stdout, &stderr); got != exitOK || stdout.String() != "cleared the drain on epic\n" || stderr.Len() != 0 {
				t.Fatalf("drain remove = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
		})
	}
	records, err := journal.Read(journal.Path(cfg.RunDir(config.SchedulerRunID)))
	if err != nil || len(records) != 10 {
		t.Fatalf("scheduler journal = %#v, %v", records, err)
	}
	for _, record := range records {
		pouredBy, _ := record.Data["poured_by"].(string)
		if record.Event == events.MoleculePoured && pouredBy != "synthetic-run" {
			t.Fatalf("molecule default run = %#v", record)
		}
	}
	if records, err := journal.Read(journal.Path(cfg.RunDir("synthetic-run"))); err != nil || len(records) != 1 || records[0].Event != events.RunClaimed {
		t.Fatalf("synthetic run = %#v, %v", records, err)
	}
}

func TestFocusActorFallsBackToUserThenUnknown(t *testing.T) {
	oldActor, actorSet := os.LookupEnv("BEADS_ACTOR")
	oldUser, userSet := os.LookupEnv("USER")
	t.Cleanup(func() {
		if actorSet {
			_ = os.Setenv("BEADS_ACTOR", oldActor)
		} else {
			_ = os.Unsetenv("BEADS_ACTOR")
		}
		if userSet {
			_ = os.Setenv("USER", oldUser)
		} else {
			_ = os.Unsetenv("USER")
		}
	})
	_ = os.Unsetenv("BEADS_ACTOR")
	_ = os.Setenv("USER", "fallback")
	if got := admissionActor(); got != "fallback" {
		t.Fatalf("actor = %q", got)
	}
	_ = os.Unsetenv("USER")
	if got := admissionActor(); got != "unknown" {
		t.Fatalf("actor = %q", got)
	}
}

// focusDrainFake seeds the epics (parents optional via "child:parent") and
// children under the first epic of each pair.
func focusDrainFake(t *testing.T) *beads.Fake {
	t.Helper()
	fake := beads.NewFake()
	for _, e := range []string{"A", "B", "P"} {
		fake.Records[e] = beads.Bead(e, "Epic "+e, beads.WithField("issue_type", "epic"))
	}
	fake.Records["C"] = beads.Bead("C", "Epic C", beads.WithField("issue_type", "epic"), beads.WithField("parent", "P"))
	fake.ChildrenByParent["A"] = []beads.Record{beads.Bead("inA", "In A")}
	fake.ChildrenByParent["B"] = []beads.Record{beads.Bead("inB", "In B")}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	return fake
}

// drainCmd runs one `drain` family invocation (argv starts at the verb).
func drainCmd(opts options, argv ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runDrainSubcommand(argv, opts, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// expectDrainRefusalText runs a drain command that has to exit 1 with exactly
// want on stderr and change nothing in the journal.
func expectDrainRefusalText(t *testing.T, opts options, want string, argv ...string) {
	t.Helper()
	before := admissionJournal(t, opts)
	code, out, errOut := drainCmd(opts, argv...)
	if code != exitError || out != "" || errOut != want {
		t.Fatalf("drain %v = %d stdout=%q stderr=%q, want stderr %q", argv, code, out, errOut, want)
	}
	if after := admissionJournal(t, opts); !reflect.DeepEqual(before, after) {
		t.Fatalf("journal changed on refusal: %#v -> %#v", before, after)
	}
}

// clearDrains ends the drain on epic, or every active drain at once when epic
// is empty. No drain verb ends every drain, so it drives the survivor
// focusContext.clear directly.
func clearDrains(t *testing.T, opts options, epic string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	ctx, code, ok := drainContext(opts, &stdout, &stderr)
	if !ok {
		t.Fatalf("drainContext = %d: %q", code, stderr.String())
	}
	code = ctx.clear(epic, "")
	return code, stdout.String(), stderr.String()
}

func TestFocusSetAddsASecondDrain(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "A")
	jsonOpts := opts
	jsonOpts.json = true
	var doc struct {
		Focuses []string `json:"focuses"`
	}
	if err := json.Unmarshal([]byte(mustDrain(t, jsonOpts, "add", "B")), &doc); err != nil || !reflect.DeepEqual(doc.Focuses, []string{"A", "B"}) {
		t.Fatalf("focuses = %#v, %v", doc.Focuses, err)
	}
	records := admissionJournal(t, opts)
	if len(records) != 2 || records[1].Data["mode"] != "add" {
		t.Fatalf("records = %#v", records)
	}
}

// boardDrains folds the scheduler journal into the board's drains, which carry
// each drain's allowances (drain list does not print them).
func boardDrains(t *testing.T, opts options) []model.Focus {
	t.Helper()
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	board, err := store.New(cfg, nil).LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	return board.Focuses
}

func TestDrainRemoveOneLeavesTheOther(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "A")
	mustDrain(t, opts, "add", "B")
	mustDrain(t, opts, "allow", "inA")
	mustDrain(t, opts, "allow", "inB")
	if out := mustDrain(t, opts, "remove", "A"); out != "cleared the drain on A; 1 drain(s) remain (B)\n" {
		t.Fatalf("remove = %q", out)
	}
	if shown := boardDrains(t, opts); len(shown) != 1 || shown[0].Epic != "B" || !reflect.DeepEqual(shown[0].Allowed, []string{"inB"}) {
		t.Fatalf("after remove = %#v", shown)
	}
	expectDrainRefusalText(t, opts, "A is not a drain (active: B)\n", "remove", "A")
	if out := mustDrain(t, opts, "remove", "B"); out != "cleared the drain on B\n" {
		t.Fatalf("remove last = %q", out)
	}
	// A's allowance ended with A's drain: a fresh drain on A carries none.
	mustDrain(t, opts, "add", "A")
	if shown := boardDrains(t, opts); len(shown) != 1 || shown[0].Epic != "A" || len(shown[0].Allowed) != 0 {
		t.Fatalf("re-added A = %#v", shown)
	}
}

const overlapTail = " — a bead belongs to exactly one drain, so overlapping drains are refused\n"

func TestFocusRefusesADescendantOfAnActiveDrain(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "P")
	expectDrainRefusalText(t, opts, "C is beneath drain P"+overlapTail, "add", "C")
}

func TestFocusRefusesAnAncestorOfAnActiveDrain(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "C")
	expectDrainRefusalText(t, opts, "P contains drain C"+overlapTail, "add", "P")
}

func TestFocusRefusesAnEpicAlreadyFocused(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "A")
	rec := admissionJournal(t, opts)[0]
	want := "A is already a drain (set by " + rec.Data["set_by"].(string) + " at " + rec.TS + "); `lotan drain remove A` ends it\n"
	expectDrainRefusalText(t, opts, want, "add", "A")
}

// TestFocusSetCanonicalizesAShortEpicID pins that focus journals and checks
// the id the tracker resolved, not the raw operand: `bd show` resolves a
// short id to its canonical record, so a short alias must not open a second
// drain on the same epic or slip past the overlap walks.
func TestFocusSetCanonicalizesAShortEpicID(t *testing.T) {
	alias := func(fake *beads.Fake, short, canonical string) {
		fake.Records[short] = fake.Records[canonical]
	}
	t.Run("journals the canonical id", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		alias(fake, "a", "A")
		jsonOpts := opts
		jsonOpts.json = true
		var doc focusSetPayload
		if err := json.Unmarshal([]byte(mustDrain(t, jsonOpts, "add", "a")), &doc); err != nil || doc.Epic != "A" || !reflect.DeepEqual(doc.Focuses, []string{"A"}) || doc.Unfinished != 1 {
			t.Fatalf("set payload = %#v, %v", doc, err)
		}
		records := admissionJournal(t, opts)
		if len(records) != 1 || records[0].Data["epic"] != "A" {
			t.Fatalf("records = %#v", records)
		}
	})
	t.Run("refuses a short alias of an active drain", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		alias(fake, "a", "A")
		mustDrain(t, opts, "add", "A")
		rec := admissionJournal(t, opts)[0]
		want := "A is already a drain (set by " + rec.Data["set_by"].(string) + " at " + rec.TS + "); `lotan drain remove A` ends it\n"
		expectDrainRefusalText(t, opts, want, "add", "a")
	})
	t.Run("an alias drain does not blind the overlap check", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		alias(fake, "p", "P")
		mustDrain(t, opts, "add", "p")
		expectDrainRefusalText(t, opts, "C is beneath drain P"+overlapTail, "add", "C")
	})
	t.Run("a short alias of an ancestor is refused", func(t *testing.T) {
		opts := admissionOptions(t)
		fake := focusDrainFake(t)
		alias(fake, "p", "P")
		mustDrain(t, opts, "add", "C")
		expectDrainRefusalText(t, opts, "P contains drain C"+overlapTail, "add", "p")
	})
}

func TestFocusAllowAttachesToTheContainingDrain(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "A")
	mustDrain(t, opts, "add", "B")
	out := mustDrain(t, opts, "allow", "inB", "--note", "ok")
	if out != "cleared inB for unattended work under B; the allowance ends with that drain\n" {
		t.Fatalf("stdout = %q", out)
	}
	records := admissionJournal(t, opts)
	last := records[len(records)-1]
	if len(records) != 3 || last.Event != events.FocusBeadAllowed || last.Data["epic"] != "B" || last.Data["bead"] != "inB" {
		t.Fatalf("records = %#v", records)
	}
}

func TestFocusAllowRefusesABeadOutsideEveryDrain(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	mustDrain(t, opts, "add", "A")
	mustDrain(t, opts, "add", "B")
	expectDrainRefusalText(t, opts, "stray is not inside any active drain (A, B)\n", "allow", "inA", "stray")
}

func TestClearWithNoDrainSaysSoAndWritesNothing(t *testing.T) {
	for _, epic := range []string{"", "A"} {
		opts := admissionOptions(t)
		focusDrainFake(t)
		before := admissionJournal(t, opts)
		code, out, errOut := clearDrains(t, opts, epic)
		if code != exitOK || out != "no drain is active\n" || errOut != "" {
			t.Fatalf("clear %q = %d stdout=%q stderr=%q", epic, code, out, errOut)
		}
		if after := admissionJournal(t, opts); !reflect.DeepEqual(before, after) {
			t.Fatalf("journal changed: %#v -> %#v", before, after)
		}
	}
}

func TestFocusMultiDrainTextLines(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	if out := mustDrain(t, opts, "add", "A"); !strings.HasPrefix(out, "added drain A: Epic A\n  1 unfinished bead(s) beneath it join the queue; 1 epic drain(s) are now active (A)\n") {
		t.Fatalf("first focus = %q", out)
	}
	want := "added drain B: Epic B\n  1 unfinished bead(s) beneath it join the queue; 2 epic drain(s) are now active (A, B)\n"
	if out := mustDrain(t, opts, "add", "B"); out != want {
		t.Fatalf("second focus = %q, want %q", out, want)
	}
	if code, out, errOut := clearDrains(t, opts, ""); code != exitOK || out != "cleared 2 drain(s) (A, B)\n" || errOut != "" {
		t.Fatalf("bare clear = %d stdout=%q stderr=%q", code, out, errOut)
	}
	if out := mustDrain(t, opts, "list"); out != "no drain is active\n" {
		t.Fatalf("after clear = %q", out)
	}
}

// walkClient counts Show calls per id, can fail Show for chosen ids and
// Unfinished outright, and counts Unfinished and Subtree calls. Fake.Subtree
// lists through the Fake's own Unfinished, so it does not bump unfinishedCalls.
type walkClient struct {
	*beads.Fake
	shows           map[string]int
	showErrors      map[string]error
	unfinishedErr   error
	unfinishedCalls int
	subtreeCalls    int
}

func (w *walkClient) Show(id string) (beads.Record, error) {
	w.shows[id]++
	if err, ok := w.showErrors[id]; ok {
		return beads.Record{}, err
	}
	return w.Fake.Show(id)
}

func (w *walkClient) Unfinished() ([]beads.Record, error) {
	w.unfinishedCalls++
	if w.unfinishedErr != nil {
		return nil, w.unfinishedErr
	}
	return w.Fake.Unfinished()
}

func (w *walkClient) Subtree(root string) ([]beads.Record, error) {
	w.subtreeCalls++
	return w.Fake.Subtree(root)
}

func (w *walkClient) totalShows() int {
	total := 0
	for _, n := range w.shows {
		total += n
	}
	return total
}

func walkClientFake(t *testing.T) *walkClient {
	t.Helper()
	fake := focusDrainFake(t)
	w := &walkClient{Fake: fake, shows: map[string]int{}, showErrors: map[string]error{}}
	newAdmissionBeads = func(config.Config) beads.Client { return w }
	return w
}

// addChain registers epics prefix1..prefixN where prefixI's parent is
// prefix(I+1); the last has no parent.
func addChain(fake *beads.Fake, prefix string, n int) {
	for i := 1; i <= n; i++ {
		opts := []beads.BeadOption{beads.WithField("issue_type", "epic")}
		if i < n {
			opts = append(opts, beads.WithField("parent", fmt.Sprintf("%s%d", prefix, i+1)))
		}
		id := fmt.Sprintf("%s%d", prefix, i)
		fake.Records[id] = beads.Bead(id, "Epic "+id, opts...)
	}
}

// listChain registers the addChain chain in fake.ChildrenByParent too
// (prefixI is a child of prefix(I+1)), so Unfinished and Subtree see it.
func listChain(fake *beads.Fake, prefix string, n int) {
	for i := 1; i < n; i++ {
		parent := fmt.Sprintf("%s%d", prefix, i+1)
		id := fmt.Sprintf("%s%d", prefix, i)
		fake.ChildrenByParent[parent] = append(fake.ChildrenByParent[parent], fake.Records[id])
	}
}

// TestFocusWalkBoundIsSixteenAncestors pins maxFocusParentLevels: the overlap
// walk Shows at most that many ancestors, hit-checks the next one for free, and
// decides by unfinished-subtree membership when the chain runs on past it with
// a drain active. NEW's ancestors are a1 (its parent) upward. drain add Shows
// its operand once to route it before the admission path Shows it again, so
// the operand's own count is 2 and every total is one above the walk's.
func TestFocusWalkBoundIsSixteenAncestors(t *testing.T) {
	newEpic := func(t *testing.T, chain int) (options, *walkClient) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "a", chain)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"), beads.WithField("parent", "a1"))
		return opts, w
	}
	showedOnce := func(t *testing.T, w *walkClient, prefix string, from, to int) {
		t.Helper()
		for i := from; i <= to; i++ {
			if id := fmt.Sprintf("%s%d", prefix, i); w.shows[id] != 1 {
				t.Fatalf("Show(%s) = %d, want 1; shows = %v", id, w.shows[id], w.shows)
			}
		}
	}
	t.Run("drain at the sixteenth ancestor is refused", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		mustDrain(t, opts, "add", "a16")
		w.shows = map[string]int{}
		expectDrainRefusalText(t, opts, "NEW is beneath drain a16"+overlapTail, "add", "NEW")
		if w.shows["NEW"] != 2 || w.shows["a16"] != 0 || w.totalShows() != 17 {
			t.Fatalf("shows = %v", w.shows)
		}
		showedOnce(t, w, "a", 1, 15)
	})
	t.Run("drain at the seventeenth ancestor is hit without a Show", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		mustDrain(t, opts, "add", "a17")
		w.shows = map[string]int{}
		expectDrainRefusalText(t, opts, "NEW is beneath drain a17"+overlapTail, "add", "NEW")
		if w.shows["a17"] != 0 || w.totalShows() != 18 {
			t.Fatalf("shows = %v", w.shows)
		}
		showedOnce(t, w, "a", 1, 16)
	})
	t.Run("drain past the bound is refused by subtree membership", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		listChain(w.Fake, "a", 40)
		w.ChildrenByParent["a1"] = append(w.ChildrenByParent["a1"], w.Records["NEW"])
		mustDrain(t, opts, "add", "a18")
		w.shows = map[string]int{}
		w.unfinishedCalls = 0
		expectDrainRefusalText(t, opts, "NEW is beneath drain a18"+overlapTail, "add", "NEW")
		if w.shows["a17"] != 0 || w.totalShows() != 18 {
			t.Fatalf("shows = %v", w.shows)
		}
		if w.unfinishedCalls != 1 {
			t.Fatalf("unfinishedCalls = %d, want 1", w.unfinishedCalls)
		}
	})
	t.Run("a chain ending exactly at the bound is complete", func(t *testing.T) {
		opts, w := newEpic(t, 16)
		mustDrain(t, opts, "add", "B")
		w.shows = map[string]int{}
		if w.Records["a16"].Parent != "" {
			t.Fatalf("fixture: a16 has parent %q", w.Records["a16"].Parent)
		}
		out := mustDrain(t, opts, "add", "NEW")
		if !strings.Contains(out, "2 epic drain(s) are now active (B, NEW)") {
			t.Fatalf("stdout = %q", out)
		}
		if w.shows["a16"] != 1 {
			t.Fatalf("a16 not walked: shows = %v", w.shows)
		}
	})
	t.Run("a chain one past the bound with an unrelated drain is admitted", func(t *testing.T) {
		opts, w := newEpic(t, 17)
		mustDrain(t, opts, "add", "B")
		w.shows = map[string]int{}
		if w.Records["a17"].Parent != "" {
			t.Fatalf("fixture: a17 has parent %q", w.Records["a17"].Parent)
		}
		out := mustDrain(t, opts, "add", "NEW")
		if !strings.Contains(out, "2 epic drain(s) are now active (B, NEW)") {
			t.Fatalf("stdout = %q", out)
		}
	})
	t.Run("the first focus never refuses on depth", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		w.shows = map[string]int{}
		mustDrain(t, opts, "add", "NEW")
		if w.totalShows() != 18 {
			t.Fatalf("shows = %v", w.shows)
		}
	})
	t.Run("an active drain at the bound is seen from above", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "c", 17)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"))
		w.Records["c17"] = beads.Bead("c17", "Epic c17", beads.WithField("issue_type", "epic"), beads.WithField("parent", "NEW"))
		mustDrain(t, opts, "add", "c1")
		expectDrainRefusalText(t, opts, "NEW contains drain c1"+overlapTail, "add", "NEW")
	})
	// deepDrainUnderNew focuses c1, whose chain c1..c18 runs past the bound
	// up to NEW, with the whole chain listed so Unfinished sees it. Callers
	// may close an intermediate to drop it from that listing.
	deepDrainUnderNew := func(t *testing.T, closed ...string) (options, *walkClient) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "c", 18)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"))
		w.Records["c18"] = beads.Bead("c18", "Epic c18", beads.WithField("issue_type", "epic"), beads.WithField("parent", "NEW"))
		listChain(w.Fake, "c", 18)
		w.ChildrenByParent["NEW"] = append(w.ChildrenByParent["NEW"], w.Records["c18"])
		for _, id := range closed {
			w.Statuses[id] = beads.StatusClosed
		}
		mustDrain(t, opts, "add", "c1")
		w.unfinishedCalls = 0
		return opts, w
	}
	t.Run("an active drain past the bound is refused from above", func(t *testing.T) {
		opts, w := deepDrainUnderNew(t)
		expectDrainRefusalText(t, opts, "NEW contains drain c1"+overlapTail, "add", "NEW")
		if w.unfinishedCalls != 1 {
			t.Fatalf("unfinishedCalls = %d, want 1", w.unfinishedCalls)
		}
	})
	t.Run("a deep drain does not block an unrelated focus", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "c", 18)
		mustDrain(t, opts, "add", "c1")
		mustDrain(t, opts, "add", "B")
		out := mustDrain(t, opts, "add", "A")
		if !strings.Contains(out, "3 epic drain(s) are now active") {
			t.Fatalf("stdout = %q", out)
		}
	})
	t.Run("a relation past the bound through an unlisted (closed) intermediate is admitted", func(t *testing.T) {
		// Accepted residual: past the bound only the unfinished listing
		// decides, and a closed bead in the chain is absent from it. Same
		// fixture as "an active drain past the bound is refused from above",
		// except c10 is closed, so the
		// listing does decide (one call) but cannot link c1 to NEW.
		opts, w := deepDrainUnderNew(t, "c10")
		out := mustDrain(t, opts, "add", "NEW")
		if !strings.Contains(out, "2 epic drain(s) are now active (c1, NEW)") {
			t.Fatalf("stdout = %q", out)
		}
		if w.unfinishedCalls != 1 {
			t.Fatalf("unfinishedCalls = %d, want 1", w.unfinishedCalls)
		}
	})
	t.Run("a listing failure past the bound is exit two", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		mustDrain(t, opts, "add", "B")
		w.unfinishedErr = errors.New("boom")
		expectDrainRefusalText(t, opts, "NEW: boom\n", "add", "NEW")
	})
	t.Run("shallow focuses list the tracker once, for the member count only", func(t *testing.T) {
		opts, w := newEpic(t, 3)
		mustDrain(t, opts, "add", "B")
		w.unfinishedCalls, w.subtreeCalls = 0, 0
		mustDrain(t, opts, "add", "NEW")
		if w.unfinishedCalls != 1 || w.subtreeCalls != 0 {
			t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", w.unfinishedCalls, w.subtreeCalls)
		}
	})
	t.Run("both walks past the bound and the member count share one listing", func(t *testing.T) {
		opts, w := newEpic(t, 40)
		addChain(w.Fake, "c", 18)
		mustDrain(t, opts, "add", "c1")
		w.unfinishedCalls, w.subtreeCalls = 0, 0
		out := mustDrain(t, opts, "add", "NEW")
		if !strings.Contains(out, "2 epic drain(s) are now active (c1, NEW)") {
			t.Fatalf("stdout = %q", out)
		}
		if w.unfinishedCalls != 1 || w.subtreeCalls != 0 {
			t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", w.unfinishedCalls, w.subtreeCalls)
		}
	})
	t.Run("two deep drains share one listing and the later one is contained", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "c", 18)
		addChain(w.Fake, "d", 18)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"))
		w.Records["d18"] = beads.Bead("d18", "Epic d18", beads.WithField("issue_type", "epic"), beads.WithField("parent", "NEW"))
		listChain(w.Fake, "c", 18)
		listChain(w.Fake, "d", 18)
		w.ChildrenByParent["NEW"] = append(w.ChildrenByParent["NEW"], w.Records["d18"])
		mustDrain(t, opts, "add", "c1")
		mustDrain(t, opts, "add", "d1")
		w.unfinishedCalls = 0
		expectDrainRefusalText(t, opts, "NEW contains drain d1"+overlapTail, "add", "NEW")
		if w.unfinishedCalls != 1 {
			t.Fatalf("unfinishedCalls = %d, want 1", w.unfinishedCalls)
		}
	})
	t.Run("a listing failure while checking containment is exit two", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		addChain(w.Fake, "c", 18)
		w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"))
		mustDrain(t, opts, "add", "c1")
		w.unfinishedErr = errors.New("boom")
		expectDrainRefusalText(t, opts, "NEW: boom\n", "add", "NEW")
	})
	t.Run("a parent cycle terminates without re-Showing", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		for id, parent := range map[string]string{"X": "Y", "Y": "X", "NEW": "X"} {
			w.Records[id] = beads.Bead(id, "Epic "+id, beads.WithField("issue_type", "epic"), beads.WithField("parent", parent))
		}
		// drain add shows the operand once to route it, and the admission path
		// shows it again before walking its ancestors.
		step := func(want map[string]int, epic string) {
			t.Helper()
			w.shows = map[string]int{}
			mustDrain(t, opts, "add", epic)
			if !reflect.DeepEqual(w.shows, want) {
				t.Fatalf("drain add %s shows = %v, want %v", epic, w.shows, want)
			}
		}
		clearAll := func() {
			t.Helper()
			w.shows = map[string]int{}
			if code, _, errOut := clearDrains(t, opts, ""); code != exitOK || len(w.shows) != 0 {
				t.Fatalf("clear = %d, shows = %v, stderr = %q", code, w.shows, errOut)
			}
		}
		step(map[string]int{"NEW": 2, "X": 1, "Y": 1}, "NEW")
		step(map[string]int{"B": 2, "NEW": 1, "X": 1, "Y": 1}, "B")
		clearAll()
		w.Records["X2"] = beads.Bead("X2", "Epic X2", beads.WithField("issue_type", "epic"), beads.WithField("parent", "X"))
		step(map[string]int{"X2": 2, "X": 1, "Y": 1}, "X2")
		clearAll()
		step(map[string]int{"X": 2, "Y": 1}, "X")
		sets := 0
		for _, e := range admissionJournal(t, opts) {
			if e.Event == events.FocusSet && e.Data["epic"] == "X" {
				sets++
			}
		}
		if sets != 1 {
			t.Fatalf("focus.set for X = %d, want 1", sets)
		}
	})
}

func TestFocusShowFailureDuringAWalkIsExitTwo(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		// setup runs before the failure is armed; focus is the epic being set.
		setup []string
		fail  string
		focus string
	}{
		{"new epic itself", nil, "NEW", "NEW"},
		{"new epic ancestor", nil, "P1", "NEW"},
		{"intermediate ancestor of the new epic", nil, "P2", "NEW"},
		{"existing drain epic", []string{"A"}, "A", "NEW"},
		{"intermediate ancestor of an existing drain", []string{"D"}, "Q2", "NEW"},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s json=%v", tc.name, asJSON), func(t *testing.T) {
				opts := admissionOptions(t)
				w := walkClientFake(t)
				addChain(w.Fake, "P", 3)
				addChain(w.Fake, "Q", 3)
				w.Records["NEW"] = beads.Bead("NEW", "Epic NEW", beads.WithField("issue_type", "epic"), beads.WithField("parent", "P1"))
				w.Records["D"] = beads.Bead("D", "Epic D", beads.WithField("issue_type", "epic"), beads.WithField("parent", "Q1"))
				for _, e := range tc.setup {
					mustDrain(t, opts, "add", e)
				}
				w.showErrors[tc.fail] = boom
				opts.json = asJSON
				expectDrainRefusalText(t, opts, tc.fail+": boom\n", "add", tc.focus)
			})
		}
	}
}

// The failure names the FIRST drain (A) even though inB is under B. --allow
// prints no JSON document, so the json=true run pins that JSON mode leaves the
// refusal unchanged: the same text on stderr and nothing on stdout.
func TestFocusTrackerFailureDuringAllowIsExitTwo(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(fmt.Sprintf("json=%v", asJSON), func(t *testing.T) {
			opts := admissionOptions(t)
			opts.json = asJSON
			w := walkClientFake(t)
			mustDrain(t, opts, "add", "A")
			mustDrain(t, opts, "add", "B")
			w.unfinishedErr = errors.New("boom")
			expectDrainRefusalText(t, opts, "A: boom\n", "allow", "inB")
		})
	}
}

func TestFocusAllowOneCommandSpansTwoDrains(t *testing.T) {
	opts := admissionOptions(t)
	w := walkClientFake(t)
	mustDrain(t, opts, "add", "A")
	mustDrain(t, opts, "add", "B")
	w.unfinishedCalls, w.subtreeCalls = 0, 0
	out := mustDrain(t, opts, "allow", "inB", "inA", "--note", "both")
	want := "cleared inB for unattended work under B; the allowance ends with that drain\n" +
		"cleared inA for unattended work under A; the allowance ends with that drain\n"
	if out != want {
		t.Fatalf("stdout = %q, want %q", out, want)
	}
	records := admissionJournal(t, opts)
	if len(records) != 4 {
		t.Fatalf("records = %#v", records)
	}
	for i, pair := range [][2]string{{"inB", "B"}, {"inA", "A"}} {
		r := records[2+i]
		if r.Event != events.FocusBeadAllowed {
			t.Fatalf("record %d = %#v", 2+i, r)
		}
		if r.Data["bead"] != pair[0] || r.Data[events.FocusAllowedEpicKey] != pair[1] || r.Data["note"] != "both" {
			t.Fatalf("record %d data = %#v", 2+i, r.Data)
		}
		if by, _ := r.Data["set_by"].(string); by == "" {
			t.Fatalf("record %d set_by empty: %#v", 2+i, r.Data)
		}
		keys := map[string]bool{}
		for k := range r.Data {
			keys[k] = true
		}
		if !reflect.DeepEqual(keys, map[string]bool{"bead": true, "epic": true, "set_by": true, "note": true}) {
			t.Fatalf("record %d keys = %v", 2+i, keys)
		}
	}
	if w.unfinishedCalls != 1 || w.subtreeCalls != 0 {
		t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", w.unfinishedCalls, w.subtreeCalls)
	}
	// One unresolved operand refuses the whole command although the others resolve.
	expectDrainRefusalText(t, opts, "stray is not inside any active drain (A, B)\n", "allow", "inB", "inA", "stray")
}

// The single tracker listing also holds when one drain is focused, and when
// several operands resolve to the same drain.
func TestFocusAllowListsOnceWithinOneDrain(t *testing.T) {
	t.Run("single drain, single operand", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		mustDrain(t, opts, "add", "A")
		w.unfinishedCalls, w.subtreeCalls = 0, 0
		if out := mustDrain(t, opts, "allow", "inA"); out != "cleared inA for unattended work under A; the allowance ends with that drain\n" {
			t.Fatalf("stdout = %q", out)
		}
		if w.unfinishedCalls != 1 || w.subtreeCalls != 0 {
			t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", w.unfinishedCalls, w.subtreeCalls)
		}
	})
	t.Run("two operands in one drain", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		w.ChildrenByParent["A"] = append(w.ChildrenByParent["A"], beads.Bead("inA2", "In A 2"))
		mustDrain(t, opts, "add", "A")
		mustDrain(t, opts, "add", "B")
		w.unfinishedCalls, w.subtreeCalls = 0, 0
		out := mustDrain(t, opts, "allow", "inA", "inA2")
		want := "cleared inA for unattended work under A; the allowance ends with that drain\n" +
			"cleared inA2 for unattended work under A; the allowance ends with that drain\n"
		if out != want {
			t.Fatalf("stdout = %q, want %q", out, want)
		}
		if w.unfinishedCalls != 1 || w.subtreeCalls != 0 {
			t.Fatalf("unfinished=%d subtree=%d, want 1 and 0", w.unfinishedCalls, w.subtreeCalls)
		}
	})
	// The subtree walk returns descendants only, so a focused epic's own id is
	// not an operand any drain owns.
	t.Run("the focused epic root is refused", func(t *testing.T) {
		opts := admissionOptions(t)
		w := walkClientFake(t)
		mustDrain(t, opts, "add", "A")
		w.unfinishedCalls = 0
		expectDrainRefusalText(t, opts, "A is not inside any active drain (A)\n", "allow", "A")
		if w.unfinishedCalls != 1 {
			t.Fatalf("unfinished=%d, want 1", w.unfinishedCalls)
		}
	})
}

// drainOwner walks each epic once per command: a cached member set is used
// as-is, without consulting the listing again.
func TestDrainOwnerReusesTheCachedMemberSet(t *testing.T) {
	focuses := []model.Focus{{Epic: "A"}}
	cache := map[string]map[string]bool{}
	unfinished := []beads.Record{beads.Bead("inA", "In A", beads.WithField("parent", "A"))}
	if got := drainOwner(unfinished, focuses, cache, "inA"); got != "A" {
		t.Fatalf("first lookup = %q, want A", got)
	}
	if !reflect.DeepEqual(cache, map[string]map[string]bool{"A": {"inA": true}}) {
		t.Fatalf("cache = %v", cache)
	}
	// An empty listing would own nothing; the cached set still answers.
	if got := drainOwner(nil, focuses, cache, "inA"); got != "A" {
		t.Fatalf("cached lookup = %q, want A", got)
	}
	cache["A"]["planted"] = true
	if got := drainOwner(nil, focuses, cache, "planted"); got != "A" {
		t.Fatalf("planted lookup = %q, want A", got)
	}
}
