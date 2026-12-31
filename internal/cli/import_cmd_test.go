package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

// importFixture swaps the runner every import tool call goes through for a
// scripted one and returns it.
func importFixture(t *testing.T) *process.RecordingRunner {
	t.Helper()
	runner := &process.RecordingRunner{}
	previous := importRunner
	importRunner = runner
	t.Cleanup(func() { importRunner = previous })
	return runner
}

func importResults(t *testing.T, stdout string) importDocument {
	t.Helper()
	var doc importDocument
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("import --json is not JSON: %v\n%s", err, stdout)
	}
	return doc
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#External issue tracker import (`lotan import`) and `external_ref` propagation
func TestImportGitHubIssueTwiceCreatesOneBead(t *testing.T) {
	runner := importFixture(t)
	opts := admissionOptions(t)
	opts.json = true
	runner.Register([]string{"gh", "issue", "view", "42"},
		`{"number":42,"title":"Crash on save","body":"steps","url":"https://github.com/o/r/issues/42","labels":[{"name":"bug"}]}`, 0)
	runner.Register([]string{"bd", "list"}, `[]`, 0)
	runner.Register([]string{"bd", "create"}, "t-1\n", 0)

	code, out, errOut := drainRun(opts, "import", "github", "--issue", "42")
	if code != exitOK {
		t.Fatalf("first import = %d: %q", code, errOut)
	}
	first := importResults(t, out)
	if first.Schema != "lotan.import/v1" || first.Source != "github" || first.Created != 1 || first.Existing != 0 {
		t.Fatalf("first document = %+v", first)
	}
	if r := first.Results[0]; r.ExternalRef != "gh-42" || r.Bead != "t-1" || r.Action != "created" {
		t.Errorf("first result = %+v", r)
	}

	runner.Register([]string{"bd", "list"}, `[{"id":"t-1","external_ref":"gh-42"}]`, 0)
	code, out, errOut = drainRun(opts, "import", "github", "--issue", "42")
	if code != exitOK {
		t.Fatalf("second import = %d: %q", code, errOut)
	}
	second := importResults(t, out)
	if second.Created != 0 || second.Existing != 1 || second.Results[0].Bead != "t-1" || second.Results[0].Action != "exists" {
		t.Errorf("second document = %+v", second)
	}
	if n := len(runner.CallsMatching("bd", "create")); n != 1 {
		t.Errorf("bd create ran %d times across two imports, want 1", n)
	}
}

func TestImportGitHubRejectsAContradictorySelector(t *testing.T) {
	importFixture(t)
	code, _, errOut := drainRun(admissionOptions(t), "import", "github", "--issue", "4", "--label", "x")
	if code != exitUsage || !strings.Contains(errOut, "--issue") {
		t.Errorf("exit = %d, stderr = %q, want a usage refusal naming --issue", code, errOut)
	}
}

func writeImportConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "import.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestImportExternalNeedsTheCommandAdapter(t *testing.T) {
	runner := importFixture(t)
	opts := admissionOptions(t)
	code, _, errOut := drainRun(opts, "import", "external", "PROJ-123")
	if code != exitError || !strings.Contains(errOut, "fetch_command") {
		t.Errorf("without [tracker.external] exit = %d, stderr = %q", code, errOut)
	}
	if len(runner.Calls) != 0 {
		t.Errorf("ran %q without a configured adapter", runner.Calls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#External issue tracker import (`lotan import`) and `external_ref` propagation
func TestImportExternalRunsFetchCommandAndCreatesBead(t *testing.T) {
	runner := importFixture(t)
	opts := admissionOptions(t)
	opts.json = true
	opts.config = writeImportConfig(t, "[tracker.external]\nadapter = \"command\"\nfetch_command = [\"jira-cli\", \"show\", \"{ref}\"]\n")
	runner.Register([]string{"jira-cli", "show", "PROJ-123"}, `{"title":"Login broken","labels":["auto"]}`, 0)
	runner.Register([]string{"bd", "list"}, `[]`, 0)
	runner.Register([]string{"bd", "create"}, "t-7\n", 0)

	code, out, errOut := drainRun(opts, "import", "external", "PROJ-123")
	if code != exitOK {
		t.Fatalf("import external = %d: %q", code, errOut)
	}
	doc := importResults(t, out)
	if doc.Source != "external" || len(doc.Results) != 1 || doc.Results[0].ExternalRef != "PROJ-123" || doc.Results[0].Bead != "t-7" {
		t.Errorf("document = %+v", doc)
	}
	creates := runner.CallsMatching("bd", "create")
	if len(creates) != 1 || !argvHas(creates[0], "--external-ref=PROJ-123") || !argvHas(creates[0], "--labels=auto") {
		t.Errorf("bd create = %q", creates)
	}
}

func TestImportDrainAdmitsTheImportedBead(t *testing.T) {
	runner := importFixture(t)
	opts := drainOptions(t, "drains")
	opts.json = true
	fake := beads.NewFake()
	fake.Records["t-1"] = beads.Bead("t-1", "Crash on save")
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
	runner.Register([]string{"gh", "issue", "view", "42"}, `{"number":42,"title":"Crash on save","body":"","url":"u","labels":[]}`, 0)
	runner.Register([]string{"bd", "list"}, `[]`, 0)
	runner.Register([]string{"bd", "create"}, "t-1\n", 0)

	code, out, errOut := drainRun(opts, "import", "github", "--issue", "42", "--drain")
	if code != exitOK {
		t.Fatalf("import --drain = %d: %q", code, errOut)
	}
	if doc := importResults(t, out); doc.Results[0].Drain != "added" {
		t.Errorf("drain outcome = %q, want added", doc.Results[0].Drain)
	}
	if ids := drainEntryIDs(drainEntries(t, opts)); len(ids) != 1 || ids[0] != "t-1" {
		t.Errorf("drains = %v, want [t-1]", ids)
	}
}

func argvHas(argv []string, word string) bool {
	for _, w := range argv {
		if w == word {
			return true
		}
	}
	return false
}
