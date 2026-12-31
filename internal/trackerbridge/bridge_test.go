package trackerbridge

import (
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#External issue tracker import (`lotan import`) and `external_ref` propagation
func TestImportIsIdempotentByExternalRef(t *testing.T) {
	store := newFakeStore(map[string]string{"PROJ-1": "t-old"})
	batch := []Ticket{{Ref: "PROJ-1", Title: "Old"}, {Ref: "PROJ-2", Title: "New"}, {Ref: "PROJ-2", Title: "New again"}}

	first, err := Import(store, batch)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	want := []Outcome{
		{ExternalRef: "PROJ-1", Bead: "t-old", Title: "Old", Action: ActionExists},
		{ExternalRef: "PROJ-2", Bead: "t-a", Title: "New", Action: ActionCreated},
		{ExternalRef: "PROJ-2", Bead: "t-a", Title: "New again", Action: ActionExists},
	}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("first import = %+v, want %+v", first, want)
	}
	second, err := Import(store, batch)
	if err != nil {
		t.Fatalf("second Import: %v", err)
	}
	for _, o := range second {
		if o.Action != ActionExists {
			t.Errorf("second import %s = %s, want exists", o.ExternalRef, o.Action)
		}
	}
	if len(store.created) != 1 {
		t.Errorf("created %d beads across two imports, want 1", len(store.created))
	}
}

func TestImportStopsAtAnUnimportableTicketKeepingEarlierOutcomes(t *testing.T) {
	store := newFakeStore(nil)
	store.failOn = "PROJ-2"
	out, err := Import(store, []Ticket{{Ref: "PROJ-1", Title: "ok"}, {Ref: "PROJ-2", Title: "boom"}, {Ref: "PROJ-3", Title: "never"}})
	if err == nil || !strings.Contains(err.Error(), "PROJ-2") {
		t.Fatalf("err = %v, want one naming PROJ-2", err)
	}
	if len(out) != 1 || out[0].ExternalRef != "PROJ-1" || len(store.created) != 1 {
		t.Errorf("outcomes = %+v, created = %d; want only PROJ-1", out, len(store.created))
	}
}

func TestImportRefusesTicketsItCannotStoreSafely(t *testing.T) {
	for name, ticket := range map[string]Ticket{
		"option-shaped ref": {Ref: "--force", Title: "t"},
		"empty ref":         {Ref: " ", Title: "t"},
		"spaced ref":        {Ref: "A B", Title: "t"},
		"blank title":       {Ref: "PROJ-1", Title: " \n\t"},
		"bad priority":      {Ref: "PROJ-1", Title: "t", Priority: intp(9)},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore(nil)
			if _, err := Import(store, []Ticket{ticket}); err == nil {
				t.Errorf("Import accepted %+v", ticket)
			}
			if len(store.created) != 0 {
				t.Errorf("created %d beads for a refused ticket", len(store.created))
			}
		})
	}
}

func TestImportNormalizesUntrustedText(t *testing.T) {
	store := newFakeStore(nil)
	_, err := Import(store, []Ticket{{
		Ref: "PROJ-1", Title: "Fix\nthe\x1b[31m bug", Description: "line1\r\nline2\x00\x1b[2J",
		Labels: []string{"a,b", " a-b ", "-flag", "", "ok"}, URL: "https://x.test/1",
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := store.created[0]
	if got.Title != "Fix the [31m bug" {
		t.Errorf("Title = %q", got.Title)
	}
	if got.Description != "line1\nline2[2J\n\nSource: https://x.test/1" {
		t.Errorf("Description = %q", got.Description)
	}
	if !reflect.DeepEqual(got.Labels, []string{"a-b", "ok"}) {
		t.Errorf("Labels = %q", got.Labels)
	}
}

func TestImportBDStoreCreatesBeadsThroughBDWithValuesBoundToFlags(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "list"}, `{"issues":[{"id":"t-1","external_ref":"gh-1"},{"id":"t-2","external_ref":""}]}`, 0)
	runner.Register([]string{"bd", "create"}, "t-9\n", 0)
	store := BDStore{Runner: runner, Dir: "/tracker"}

	out, err := Import(store, []Ticket{
		{Ref: "gh-1", Title: "already here"},
		{Ref: "gh-2", Title: "--force", Description: "-d", Labels: []string{"auto"}, Priority: intp(1)},
	})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if out[0].Action != ActionExists || out[0].Bead != "t-1" || out[1].Action != ActionCreated || out[1].Bead != "t-9" {
		t.Errorf("outcomes = %+v", out)
	}
	creates := runner.CallsMatching("bd", "create")
	want := []string{"bd", "create", "--silent", "--title=--force", "--external-ref=gh-2", "--description=-d", "--labels=auto", "--priority=1"}
	if len(creates) != 1 || !reflect.DeepEqual(creates[0], want) {
		t.Errorf("bd create calls = %q, want [%q]", creates, want)
	}
	if got := runner.CallOptions[0].Cwd; got != "/tracker" {
		t.Errorf("bd ran in %q, want /tracker", got)
	}
}

func TestImportGitHubIssueAndListUseGhWithoutShell(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "issue", "view"},
		`{"number":42,"title":"Crash","body":"it dies","url":"https://github.com/o/r/issues/42","labels":[{"name":"bug"}]}`, 0)
	runner.Register([]string{"gh", "issue", "list"},
		`[{"number":7,"title":"Seven","body":"","url":"u","labels":[]},{"number":8,"title":"Eight","body":"","url":"u","labels":[]}]`, 0)
	importer := GitHubImporter{Runner: runner, Dir: "/repo", Repo: "o/r", Host: "ghe.corp"}

	ticket, err := importer.Issue(42)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if ticket.Ref != "gh-42" || ticket.Title != "Crash" || !reflect.DeepEqual(ticket.Labels, []string{"bug"}) {
		t.Errorf("ticket = %+v", ticket)
	}
	wantView := []string{"gh", "issue", "view", "42", "--json", issueFields, "--repo=ghe.corp/o/r"}
	if got := runner.CallsMatching("gh", "issue", "view"); len(got) != 1 || !reflect.DeepEqual(got[0], wantView) {
		t.Errorf("gh view = %q, want %q", got, wantView)
	}

	tickets, err := importer.List("ready", "is:open -label:x", 5)
	if err != nil || len(tickets) != 2 || tickets[1].Ref != "gh-8" {
		t.Fatalf("List = %+v, %v", tickets, err)
	}
	wantList := []string{"gh", "issue", "list", "--json", issueFields, "--state=open", "--limit=5",
		"--label=ready", "--search=is:open -label:x", "--repo=ghe.corp/o/r"}
	if got := runner.CallsMatching("gh", "issue", "list"); len(got) != 1 || !reflect.DeepEqual(got[0], wantList) {
		t.Errorf("gh list = %q, want %q", got, wantList)
	}
}

func TestImportGitHubRefusesAnIssueThatIsNotTheOneAsked(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "issue", "view"}, `{"number":43,"title":"Other"}`, 0)
	if _, err := (GitHubImporter{Runner: runner}).Issue(42); err == nil {
		t.Error("Issue(42) accepted issue 43")
	}
}

func TestImportExternalCommandExpandsRefIntoArgvOnly(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"jira-cli"}, `{"title":"Login broken","description":"d","labels":["auto"],"priority":1}`, 0)
	importer := CommandImporter{Runner: runner, Dir: "/repo", Fetch: []string{"jira-cli", "show", "--key={ref}", "{ref}", "--filter={{x}}"}}

	ticket, err := importer.Ticket("PROJ-123")
	if err != nil {
		t.Fatalf("Ticket: %v", err)
	}
	if ticket.Ref != "PROJ-123" || ticket.Title != "Login broken" || *ticket.Priority != 1 {
		t.Errorf("ticket = %+v", ticket)
	}
	want := []string{"jira-cli", "show", "--key=PROJ-123", "PROJ-123", "--filter={x}"}
	if got := runner.Calls[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}
	if got := runner.CallOptions[0].Cwd; got != "/repo" {
		t.Errorf("fetch_command ran in %q, want /repo", got)
	}
}

func TestImportExternalCommandRefusesUnsafeInput(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"jira-cli"}, `{"ref":"OTHER-1","title":"x"}`, 0)
	good := []string{"jira-cli", "{ref}"}
	for name, tc := range map[string]struct {
		fetch []string
		ref   string
	}{
		"option-shaped ref":   {good, "-rf"},
		"shell-ish ref":       {good, "A;rm"},
		"templated exec":      {[]string{"{ref}", "x"}, "PROJ-1"},
		"unknown placeholder": {[]string{"jira-cli", "{title}"}, "PROJ-1"},
		"empty command":       {nil, "PROJ-1"},
		"ref mismatch":        {good, "PROJ-1"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := (CommandImporter{Runner: runner, Fetch: tc.fetch}).Ticket(tc.ref); err == nil {
				t.Errorf("Ticket(%q) with %q succeeded", tc.ref, tc.fetch)
			}
		})
	}
	if len(runner.Calls) != 1 {
		t.Errorf("ran %d commands, want only the mismatch case to execute: %q", len(runner.Calls), runner.Calls)
	}
}

func TestImportExternalCommandErrorsDoNotEchoPayload(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"jira-cli"}, "secret-token-abc not json", 0)
	_, err := (CommandImporter{Runner: runner, Fetch: []string{"jira-cli", "{ref}"}}).Ticket("PROJ-1")
	if err == nil || strings.Contains(err.Error(), "secret-token-abc") {
		t.Errorf("err = %v, want a failure that does not echo the payload", err)
	}
}

func intp(n int) *int { return &n }
