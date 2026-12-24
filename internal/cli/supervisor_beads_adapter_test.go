package cli

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

const unfinishedJSON = `[
 {"id":"t-1","title":"alert: disk full","description":"disk on db-1","status":"open","priority":1,"labels":["source:grafana","alert-fp:abc"]},
 {"id":"t-2","title":"alert: cpu","description":"","status":"in_progress","priority":2,"labels":["source:pagerduty"]},
 {"id":"t-3","title":"fix(deps): repair PR #7","description":"PR: https://x/7","status":"blocked","labels":["no-spec","renovate-fix"]},
 {"id":"t-4","title":"unrelated","status":"open","labels":["source:grafana-extra","renovate-fixer"]},
 {"id":"t-5","title":"no labels","status":"open"},
 {"id":"t-6","title":"Reboot greenboi","status":"open","labels":["human-chore"],"metadata":{"due_at":"2026-12-20T00:00:00Z"}},
 {"id":"t-7","title":"Undated chore","status":"open","labels":["human-chore"],"metadata":"junk"}
]`

func bdRunner(t *testing.T) *process.RecordingRunner {
	t.Helper()
	r := &process.RecordingRunner{}
	r.Register([]string{"bd", "list"}, unfinishedJSON, 0)
	return r
}

func beadsOver(r process.Runner) repoBeads {
	return repoBeads{Runner: r, Tracker: func(repo string) (string, error) {
		if repo == "/broken" {
			return "", errors.New("config unreadable")
		}
		return "/trackers" + repo, nil
	}}
}

func TestAlertBeadsAdapterFiltersOnTheSourceLabel(t *testing.T) {
	r := bdRunner(t)
	b := &bdAlertBeads{beadsOver(r)}
	got, err := b.OpenAlertBeads(context.Background(), "/repo", "grafana")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "t-1" || got[0].Title != "alert: disk full" || got[0].Description != "disk on db-1" ||
		got[0].Priority != 1 || !slices.Equal(got[0].Labels, []string{"source:grafana", "alert-fp:abc"}) {
		t.Errorf("beads = %+v, want only t-1 (source:grafana exactly, not a prefix match)", got)
	}
	if got, _ := b.OpenAlertBeads(context.Background(), "/repo", "nobody"); len(got) != 0 {
		t.Errorf("beads = %+v, want none for an unknown source", got)
	}
	if c := r.CallsMatching("bd", "list"); len(c) != 2 || r.CallOptions[0].Cwd != "/trackers/repo" {
		t.Errorf("bd calls = %v in %q, want bd list in the repo's tracker dir", c, r.CallOptions[0].Cwd)
	}
}

func TestAlertBeadsAdapterCommentsInTheRepoTracker(t *testing.T) {
	r := bdRunner(t)
	b := &bdAlertBeads{beadsOver(r)}
	if err := b.CommentBead(context.Background(), "/repo", "t-1", "- leading hyphen stays text"); err != nil {
		t.Fatal(err)
	}
	want := []string{"bd", "comments", "add", "--", "t-1", "- leading hyphen stays text"}
	calls := r.CallsMatching("bd", "comments")
	if len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	if r.CallOptions[0].Cwd != "/trackers/repo" {
		t.Errorf("ran in %q", r.CallOptions[0].Cwd)
	}
	if err := b.CommentBead(context.Background(), "/repo", "--force", "x"); err == nil {
		t.Error("an id that reads as an option was commented on")
	}
	if len(r.Calls) != 1 {
		t.Errorf("bd calls = %v, want just the one comment", r.Calls)
	}
}

func TestAlertBeadsAdapterReportsFailures(t *testing.T) {
	r := bdRunner(t)
	b := &bdAlertBeads{beadsOver(r)}
	if _, err := b.OpenAlertBeads(context.Background(), "/broken", "grafana"); err == nil || !strings.Contains(err.Error(), "config unreadable") {
		t.Errorf("err = %v, want the tracker resolution failure", err)
	}
	if _, err := b.OpenAlertBeads(context.Background(), "/repo", ""); err == nil {
		t.Error("want an error for an empty source")
	}
	bad := &process.RecordingRunner{}
	bad.Register([]string{"bd", "list"}, "", 1)
	if _, err := (&bdAlertBeads{beadsOver(bad)}).OpenAlertBeads(context.Background(), "/repo", "grafana"); err == nil {
		t.Error("a failing bd list was read as no beads")
	}
}

func TestFixBeadsAdapterFiltersOnTheRenovateFixLabel(t *testing.T) {
	r := bdRunner(t)
	b := &bdFixBeads{beadsOver(r)}
	got, err := b.OpenFixBeads(context.Background(), "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "t-3" || got[0].Title != "fix(deps): repair PR #7" || got[0].Description != "PR: https://x/7" {
		t.Errorf("beads = %+v, want only t-3 (renovate-fix exactly)", got)
	}
}

func TestChoreBeadsAdapterReadsTheDueDateOfHumanChores(t *testing.T) {
	got, err := (&bdChoreBeads{beadsOver(bdRunner(t))}).OpenChores(context.Background(), "/repo")
	if err != nil {
		t.Fatal(err)
	}
	want := []supervisorflows.ChoreBead{
		{ID: "t-6", Title: "Reboot greenboi", DueAt: "2026-12-20T00:00:00Z"},
		{ID: "t-7", Title: "Undated chore"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("chores = %+v, want %+v (human-chore label only; junk metadata is no due date)", got, want)
	}
}

func TestFixBeadsAdapterFilesWithBdCreateJSONAndParsesTheID(t *testing.T) {
	spec := supervisorflows.FixBeadSpec{
		Title: "fix(deps): repair failing checks on Renovate PR #7", Description: "PR: https://x/7\nline two",
		Labels: []string{"no-spec", "renovate-fix"}, Type: "bug", Priority: 2,
	}
	for _, tc := range []struct{ name, stdout, want string }{
		{"object", `{"id":"lotan-abc.1","title":"x"}`, "lotan-abc.1"},
		{"array", "[{\"id\":\"lotan-abc.2\"}]\n", "lotan-abc.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			r.Register([]string{"bd", "create"}, tc.stdout, 0)
			id, err := (&bdFixBeads{beadsOver(r)}).FileFixBead(context.Background(), "/repo", spec)
			if err != nil {
				t.Fatal(err)
			}
			if id != tc.want {
				t.Errorf("id = %q, want %q", id, tc.want)
			}
			want := []string{"bd", "create", "--json", "--title=" + spec.Title, "--description=" + spec.Description,
				"--type=bug", "--priority=2", "--labels=no-spec,renovate-fix"}
			if len(r.Calls) != 1 || !slices.Equal(r.Calls[0], want) {
				t.Errorf("argv = %q, want %q", r.Calls, want)
			}
			if r.CallOptions[0].Cwd != "/trackers/repo" {
				t.Errorf("ran in %q, want the repo's tracker dir", r.CallOptions[0].Cwd)
			}
		})
	}
}

func TestFixBeadsAdapterRefusesAnUnreadableCreateReply(t *testing.T) {
	spec := supervisorflows.FixBeadSpec{Title: "t", Priority: 2}
	for name, stdout := range map[string]string{
		"empty": "", "not json": "created it", "no id": `{"title":"x"}`, "option-shaped id": `{"id":"--force"}`,
		"two beads": `[{"id":"a-1"},{"id":"a-2"}]`, "scalar": `7`,
	} {
		t.Run(name, func(t *testing.T) {
			r := &process.RecordingRunner{}
			r.Register([]string{"bd", "create"}, stdout, 0)
			if id, err := (&bdFixBeads{beadsOver(r)}).FileFixBead(context.Background(), "/repo", spec); err == nil {
				t.Errorf("id = %q, want an error", id)
			}
		})
	}
	failing := &process.RecordingRunner{}
	failing.Register([]string{"bd", "create"}, "", 1)
	if _, err := (&bdFixBeads{beadsOver(failing)}).FileFixBead(context.Background(), "/repo", spec); err == nil {
		t.Error("a failing bd create returned an id")
	}
	if _, err := (&bdFixBeads{beadsOver(&process.RecordingRunner{})}).FileFixBead(context.Background(), "/repo", supervisorflows.FixBeadSpec{}); err == nil {
		t.Error("a fix bead without a title was filed")
	}
}

func TestTrackerOfRepoExpandsHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(home+"/repo", 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, home+"/repo", "init", "-q")
	want, err := trackerOfRepo(home + "/repo")
	if err != nil {
		t.Fatal(err)
	}
	got, err := trackerOfRepo("~/repo")
	if err != nil || got != want {
		t.Errorf("tracker of ~/repo = %q, %v; want %q", got, err, want)
	}
	if _, err := trackerOfRepo("~nobody/repo"); err == nil {
		t.Error("an unexpandable ~user path resolved a tracker")
	}
}
