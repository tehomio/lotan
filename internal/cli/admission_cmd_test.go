package cli

import (
	"bytes"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/worker"
)

func admissionOptions(t *testing.T) options {
	t.Helper()
	repo := t.TempDir()
	return options{repo: repo, stateDir: repo + "/state"}
}

func admissionJournal(t *testing.T, opts options) []events.Event {
	t.Helper()
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	records, err := journal.Read(journal.Path(cfg.RunDir(config.SchedulerRunID)))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	return records
}

func TestMoleculeRankedFlagsAndPayloadRun(t *testing.T) {
	opts := admissionOptions(t)
	t.Setenv("LOTAN_RUN", "pane-run")
	var out, errOut bytes.Buffer
	if got := runMoleculeSubcommand([]string{"--root", "root", "--bead", "one", "--run", "_scheduler"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("molecule exit = %d, stderr = %q", got, errOut.String())
	}
	records := admissionJournal(t, opts)
	if len(records) != 1 || records[0].Event != events.MoleculePoured {
		t.Fatalf("records = %#v", records)
	}
	if got, _ := records[0].Data["poured_by"].(string); got != "_scheduler" {
		t.Fatalf("poured_by = %q", got)
	}
	if got := runMoleculeSubcommand([]string{"--forget", "root", "--list", "--root", "ignored"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("ranked forget exit = %d", got)
	}
	records = admissionJournal(t, opts)
	if got := records[len(records)-1].Event; got != events.MoleculeForgotten {
		t.Fatalf("ranked event = %q", got)
	}
}

func TestMoleculeListEmptyAndRequiredRoot(t *testing.T) {
	opts := admissionOptions(t)
	var out, errOut bytes.Buffer
	if got := runMoleculeSubcommand([]string{"--list"}, opts, &out, &errOut); got != exitOK || out.String() != "(nothing ignored)\n" || errOut.Len() != 0 {
		t.Fatalf("empty list = exit %d stdout %q stderr %q", got, out.String(), errOut.String())
	}
	out.Reset()
	if got := runMoleculeSubcommand(nil, opts, &out, &errOut); got != exitError || errOut.String() == "" {
		t.Fatalf("missing root = %d, %q", got, errOut.String())
	}
}

func TestDrainAddAndRemoveRecordTheNamedActor(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "An epic", beads.WithField("issue_type", "epic"))
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	t.Setenv("BEADS_ACTOR", "named-human")
	var out, errOut bytes.Buffer
	if got := runDrainSubcommand([]string{"add", "--note", "why", "epic"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("add = %d: %q", got, errOut.String())
	}
	if got := runDrainSubcommand([]string{"remove", "epic"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("remove = %d: %q", got, errOut.String())
	}
	records := admissionJournal(t, opts)
	if len(records) != 2 || records[0].Event != events.FocusSet || records[1].Event != events.FocusCleared {
		t.Fatalf("events = %#v", records)
	}
	if got, _ := records[0].Data["set_by"].(string); got != "named-human" {
		t.Fatalf("set actor = %q", got)
	}
}

func TestDrainAddValidatesAndWithholdsConsentLabels(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "An epic", beads.WithField("issue_type", " EPIC "))
	fake.ChildrenByParent = map[string][]beads.Record{}
	fake.ChildrenByParent["epic"] = []beads.Record{
		beads.Bead("child", "child", beads.WithLabels([]string{"state:no-auto"})),
		beads.Bead("other", "other"),
	}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	var out, errOut bytes.Buffer
	if got := runDrainSubcommand([]string{"add", "epic"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("drain add = %d: %q", got, errOut.String())
	}
	if want := "added drain epic: An epic"; !bytes.Contains(out.Bytes(), []byte(want)) {
		t.Fatalf("stdout = %q, want %q", out.String(), want)
	}
	// The consent hint names the allow verb that clears the withheld bead.
	if want := "    " + config.Program + " drain allow child\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("stdout = %q, want consent hint %q", out.String(), want)
	}
	records := admissionJournal(t, opts)
	if len(records) != 1 || records[0].Event != events.FocusSet {
		t.Fatalf("events = %#v", records)
	}
	out.Reset()
	if got := runDrainSubcommand([]string{"allow", "child"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("allow = %d: %q", got, errOut.String())
	}
	records = admissionJournal(t, opts)
	if got := records[len(records)-1].Event; got != events.FocusBeadAllowed {
		t.Fatalf("allow event = %q", got)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`drain allow` releases a `no-auto` bead inside an epic drain
func TestDrainAllowWithNoDrainIsRefused(t *testing.T) {
	opts := admissionOptions(t)
	expectDrainRefusalText(t, opts, "no drain is active — there is nothing for an allowance to apply to\n", "allow", "x")
	jsonOpts := opts
	jsonOpts.json = true
	expectDrainRefusalText(t, jsonOpts, "no drain is active — there is nothing for an allowance to apply to\n", "allow", "x")
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#`lotan focus` is removed
func TestFocusCommandIsRemoved(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["epic"] = beads.Bead("epic", "An epic", beads.WithField("issue_type", "epic"))
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	const want = "lotan: focus was removed; use lotan drain (add|remove|list|status|allow)\n"
	for _, argv := range [][]string{nil, {"epic"}, {"--allow", "child"}, {"--clear"}, {"--note", "why", "epic"}, {"--definitely-not-a-flag"}} {
		var stdout, stderr bytes.Buffer
		if got := runFocusSubcommand(argv, opts, &stdout, &stderr); got != exitUsage || stdout.Len() != 0 || stderr.String() != want {
			t.Fatalf("focus %v = %d stdout=%q stderr=%q, want exit %d and stderr %q", argv, got, stdout.String(), stderr.String(), exitUsage, want)
		}
	}
	if records := admissionJournal(t, opts); len(records) != 0 {
		t.Fatalf("focus appended events: %#v", records)
	}
}

func TestMoleculeParserPriorityHelpResidueAndRepeatables(t *testing.T) {
	opts := admissionOptions(t)
	for _, testCase := range []struct {
		name   string
		argv   []string
		code   int
		stream string
	}{
		{"help", []string{"--help"}, exitOK, "stdout"},
		{"unknown flag", []string{"--unknown"}, exitUsage, "stderr"},
		{"residue", []string{"--root", "root", "extra"}, exitUsage, "stderr"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := runMoleculeSubcommand(testCase.argv, opts, &stdout, &stderr); got != testCase.code {
				t.Fatalf("exit = %d, want %d; stderr = %q", got, testCase.code, stderr.String())
			}
			if testCase.stream == "stdout" && (stdout.Len() == 0 || stderr.Len() != 0) {
				t.Fatalf("help streams stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
			if testCase.stream == "stderr" && (stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:")) {
				t.Fatalf("error streams stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}

	t.Setenv(worker.EnvRun, "pane-default")
	var stdout, stderr bytes.Buffer
	if got := runMoleculeSubcommand([]string{"--root", "unvalidated root", "--bead", "a", "--bead", "a", "--bead", "b"}, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("report = %d: %q", got, stderr.String())
	}
	records := admissionJournal(t, opts)
	if len(records) != 1 || records[0].Event != events.MoleculePoured {
		t.Fatalf("records = %#v", records)
	}
	if got, _ := records[0].Data["poured_by"].(string); got != "pane-default" {
		t.Fatalf("default run = %q", got)
	}
	if got, _ := records[0].Data["root"].(string); got != "unvalidated root" {
		t.Fatalf("root = %q", got)
	}
	beadsValue, ok := records[0].Data["beads"].([]any)
	if !ok || !reflect.DeepEqual(beadsValue, []any{"a", "a", "b"}) {
		t.Fatalf("repeatable beads = %#v", records[0].Data["beads"])
	}
	if !strings.Contains(stdout.String(), "declared 3 bead(s)") {
		t.Fatalf("duplicate summary = %q", stdout.String())
	}
}

func TestMoleculeBranchesPersistListAndForget(t *testing.T) {
	opts := admissionOptions(t)
	var stdout, stderr bytes.Buffer
	if got := runMoleculeSubcommand([]string{"--root", "root", "--bead", "child", "--run", "pane"}, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("pour = %d: %q", got, stderr.String())
	}
	stdout.Reset()
	if got := runMoleculeSubcommand([]string{"--list"}, options{repo: opts.repo, stateDir: opts.stateDir, json: true}, &stdout, &stderr); got != exitOK {
		t.Fatalf("list = %d: %q", got, stderr.String())
	}
	if got, want := stdout.String(), "[\n  \"root\",\n  \"child\"\n]\n"; got != want {
		t.Fatalf("raw list JSON = %q, want %q", got, want)
	}
	// Forget is ranked over list and a malformed root: only the release event
	// may be appended, proving no accidental report/list branch ran first.
	stdout.Reset()
	if got := runMoleculeSubcommand([]string{"--forget", "root", "--list", "--root", "ignored"}, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("forget = %d: %q", got, stderr.String())
	}
	records := admissionJournal(t, opts)
	if got := records[len(records)-1].Event; got != events.MoleculeForgotten {
		t.Fatalf("last event = %q", got)
	}
	stdout.Reset()
	if got := runMoleculeSubcommand([]string{"--list"}, opts, &stdout, &stderr); got != exitOK || stdout.String() != "(nothing ignored)\n" {
		t.Fatalf("post-forget list = exit %d stdout %q stderr %q", got, stdout.String(), stderr.String())
	}
}

func TestDrainValidationSubtreeAllowanceAndEventOrdering(t *testing.T) {
	opts := admissionOptions(t)
	fake := beads.NewFake()
	fake.Records["task"] = beads.Bead("task", "Task", beads.WithField("issue_type", "task"))
	fake.Records["closed"] = beads.Bead("closed", "Closed", beads.WithField("issue_type", "epic"))
	fake.Statuses["closed"] = beads.StatusClosed
	fake.Records["epic"] = beads.Bead("epic", "<Epic>", beads.WithField("issue_type", " EPIC "))
	fake.ChildrenByParent["epic"] = []beads.Record{
		beads.Bead("direct", "Direct", beads.WithLabels([]string{"policy:no-auto"})),
		beads.Bead("sub", "Sub", beads.WithField("issue_type", "epic")),
	}
	fake.ChildrenByParent["sub"] = []beads.Record{beads.Bead("deep", "Deep", beads.WithLabels([]string{"state:no-auto"}))}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	var stdout, stderr bytes.Buffer
	// drain add routes a non-epic to the one-bead path, so the epic path's own
	// type check is driven through focusContext.set.
	ctx, code, ok := drainContext(opts, &stdout, &stderr)
	if !ok {
		t.Fatalf("drainContext = %d: %q", code, stderr.String())
	}
	if got := ctx.set("task", "", nil); got != exitError || stdout.Len() != 0 || !strings.Contains(stderr.String(), "task is a task, not an epic") {
		t.Fatalf("non-epic task = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if got := runDrainSubcommand([]string{"add", "closed"}, opts, &stdout, &stderr); got != exitError || stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("closed epic = %d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if got := runDrainSubcommand([]string{"add", "--note", "why", "epic"}, options{repo: opts.repo, stateDir: opts.stateDir, json: true}, &stdout, &stderr); got != exitOK {
		t.Fatalf("set = %d: %q", got, stderr.String())
	}
	if got, want := stdout.String(), "{\n  \"epic\": \"epic\",\n  \"unfinished\": 3,\n  \"awaiting_consent\": [\n    \"direct\",\n    \"deep\"\n  ],\n  \"focuses\": [\n    \"epic\"\n  ],\n  \"max_priority\": null,\n  \"above_ceiling\": 0,\n  \"pulled_in\": [],\n  \"updated\": false\n}\n"; got != want {
		t.Fatalf("raw set JSON = %q, want %q", got, want)
	}
	stdout.Reset()
	if got := runDrainSubcommand([]string{"allow", "direct", "deep", "--note", "approved"}, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("allow = %d: %q", got, stderr.String())
	}
	shown := boardDrains(t, opts)
	if len(shown) != 1 || shown[0].Epic != "epic" || shown[0].Note != "why" || !reflect.DeepEqual(shown[0].Allowed, []string{"direct", "deep"}) {
		t.Fatalf("shown drain = %#v", shown)
	}
	records := admissionJournal(t, opts)
	gotEvents := []string{records[0].Event, records[1].Event, records[2].Event}
	if want := []string{events.FocusSet, events.FocusBeadAllowed, events.FocusBeadAllowed}; !reflect.DeepEqual(gotEvents, want) {
		t.Fatalf("event order = %#v, want %#v", gotEvents, want)
	}
}

func TestAdmissionResidueAndMissingValueDiagnostics(t *testing.T) {
	opts := admissionOptions(t)
	const prefix = "lotan: error: unrecognized arguments: "
	for _, tc := range []struct {
		name string
		run  func(argv []string, opts options, stdout, stderr io.Writer) int
		argv []string
		want string
	}{
		{"molecule --nope", runMoleculeSubcommand, []string{"--nope"}, admissionRootUsage + prefix + "--nope\n"},
		{"molecule -x=1", runMoleculeSubcommand, []string{"-x=1"}, admissionRootUsage + prefix + "-x=1\n"},
		{"molecule list extra -x", runMoleculeSubcommand, []string{"--list", "extra", "-x"}, admissionRootUsage + prefix + "-x\n"},
		{"molecule list marker", runMoleculeSubcommand, []string{"--list", "--"}, admissionRootUsage + prefix + "--\n"},
		{"molecule extra marker list", runMoleculeSubcommand, []string{"extra", "--", "--list"}, admissionRootUsage + prefix + "extra -- --list\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitUsage {
				t.Fatalf("exit = %d, want %d; stderr=%q", got, exitUsage, stderr.String())
			}
			if stdout.Len() != 0 || stderr.String() != tc.want {
				t.Fatalf("streams stdout=%q stderr=%q, want stderr %q", stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}
