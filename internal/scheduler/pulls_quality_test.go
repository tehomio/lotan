package scheduler

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// The pull-request quality facts (first push CI, foreign commits, requested
// changes, merge SHA) are driven end to end here: gh's own JSON, as
// `gh pr list` and `gh pr view --json <PRFields>` print it, goes through the
// real github.CLI into refreshPullRequests, and the assertions read what was
// journaled on run.pr_state.

const (
	qualityBranch = "sched/a1"
	qualityRun    = "tevel-a1"
)

// qualityRig is a scheduler whose Github is the real CLI over a scripted gh.
type qualityRig struct {
	t      *testing.T
	s      *Scheduler
	st     *store.Store
	runner *process.RecordingRunner
}

func newQualityRig(t *testing.T) *qualityRig {
	t.Helper()
	s, st, zf, _, _, _ := newWatchScheduler(t)
	s.Config.PollIntervalSeconds = 30
	runner := &process.RecordingRunner{}
	s.Forge = forge.FromClient(github.NewCLI(runner, ""))
	tabID, _ := zf.NewTab("rust-slaves", "")
	paneID := zf.AddPane(tabID, qualityRun)
	seedSpawned(t, st, qualityRun, "rust", paneID, tabID)
	mustRecord(t, st, qualityRun, events.RunWorktreeReady,
		map[string]any{"path": "/w", "branch": qualityBranch}, events.ActorScheduler)
	return &qualityRig{t: t, s: s, st: st, runner: runner}
}

// prJSON is one gh pr record. commits and reviews are raw JSON arrays.
func prJSON(state, head, createdAt, commits, reviews, mergeCommit string) string {
	return `{"number":531,"url":"https://example/531","state":"` + state + `",` +
		`"isDraft":false,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","reviewDecision":"",` +
		`"headRefOid":"` + head + `","headRefName":"` + qualityBranch + `","createdAt":"` + createdAt + `",` +
		`"author":{"login":"run-bot"},"commits":` + commits + `,"reviews":` + reviews + `,` +
		`"mergeCommit":` + mergeCommit + `}`
}

const (
	oneCommit = `[{"oid":"c1","authors":[{"login":"run-bot","email":"bot@example.com"}]}]`
	// twoCommits is a PR that already carries a second push.
	twoCommits = `[{"oid":"c1","authors":[{"login":"run-bot","email":"bot@example.com"}]},` +
		`{"oid":"c2","authors":[{"login":"run-bot","email":"bot@example.com"}]}]`
	// foreignAndOwn has a commit by somebody who is not the PR author.
	foreignAndOwn = `[{"oid":"c1","authors":[{"login":"run-bot","email":"bot@example.com"}]},` +
		`{"oid":"c2","authors":[{"login":"a-human","email":"human@example.com"}]}]`
	justCreated = "2025-12-31T23:59:30Z" // 30s before the watch clock's start (2026-01-01T00:00:00Z, see newWatchScheduler): inside one poll interval
	longAgo     = "2025-12-31T23:00:00Z" // an hour before it: well outside it
)

// serve scripts what gh answers from now on: the pr record for both the list
// and the view lookup, and the CI verdict of every head ("success", "failure"
// or "pending") through the combined-status endpoint.
func (r *qualityRig) serve(record, ci string) {
	r.t.Helper()
	r.runner.Register([]string{"gh", "pr", "list"}, "["+record+"]", 0)
	r.runner.Register([]string{"gh", "pr", "view"}, record, 0)
	r.runner.Register([]string{"gh", "api"},
		`{"state":"`+ci+`","statuses":[{"state":"`+ci+`"}]}`, 0)
	r.runner.Register([]string{"gh", "run", "list"}, "[]", 0)
}

// poll runs one refreshPullRequests pass over the board as the journal now
// folds it.
func (r *qualityRig) poll() {
	r.t.Helper()
	if err := r.s.refreshPullRequests(loadBoard(r.t, r.st), &TickReport{}); err != nil {
		r.t.Fatalf("refreshPullRequests: %v", err)
	}
}

// prStates is every run.pr_state event journaled so far.
func (r *qualityRig) prStates() []events.Event {
	r.t.Helper()
	var out []events.Event
	for _, record := range readJournal(r.t, r.s, qualityRun) {
		if record.Event == events.RunPRState {
			out = append(out, record)
		}
	}
	return out
}

func (r *qualityRig) last() map[string]any {
	r.t.Helper()
	states := r.prStates()
	if len(states) == 0 {
		r.t.Fatal("no run.pr_state journaled")
	}
	return states[len(states)-1].Data
}

func TestFirstPushCIIsProvenOnceAndSurvivesLaterPushes(t *testing.T) {
	r := newQualityRig(t)

	// First sight: created 30s ago (exactly one poll interval), one commit.
	r.serve(prJSON("OPEN", "aaa111", justCreated, oneCommit, `[]`, `null`), "pending")
	r.poll()
	first := r.last()
	if first[events.RunPRStateFirstHeadSHAKey] != "aaa111" {
		t.Fatalf("first_head_sha = %v, want aaa111 proven on the first sight: %v", first[events.RunPRStateFirstHeadSHAKey], first)
	}
	if _, has := first[events.RunPRStateFirstPushCIKey]; has {
		t.Errorf("first_push_ci journaled before any verdict: %v", first)
	}

	// The first head goes red: that verdict is the first push's.
	r.serve(prJSON("OPEN", "aaa111", justCreated, oneCommit, `[]`, `null`), "failure")
	r.poll()
	if got := r.last()[events.RunPRStateFirstPushCIKey]; got != "failure" {
		t.Fatalf("first_push_ci = %v, want failure", got)
	}

	// A second push goes green; the first push's verdict must not move.
	r.serve(prJSON("OPEN", "bbb222", justCreated, twoCommits, `[]`, `null`), "success")
	r.poll()
	later := r.last()
	if later["ci"] != "success" || later["head_sha"] != "bbb222" {
		t.Fatalf("the later push was not journaled: %v", later)
	}
	if later[events.RunPRStateFirstPushCIKey] != "failure" || later[events.RunPRStateFirstHeadSHAKey] != "aaa111" {
		t.Errorf("first push facts = %v/%v, want aaa111/failure kept through the second push",
			later[events.RunPRStateFirstHeadSHAKey], later[events.RunPRStateFirstPushCIKey])
	}

	// The folded board agrees with the journal.
	pr := loadBoard(t, r.st).Runs[qualityRun].PR
	if pr == nil || pr.FirstHeadSHA != "aaa111" || pr.FirstPushCI != model.CiFailure {
		t.Errorf("board pr = %+v, want first head aaa111 with first push CI failure", pr)
	}
}

func TestAHeadThatMovedBeforeAVerdictNeverGetsAFirstPushCI(t *testing.T) {
	r := newQualityRig(t)

	r.serve(prJSON("OPEN", "aaa111", justCreated, oneCommit, `[]`, `null`), "pending")
	r.poll()
	// Pushed again before the first head ever went terminal.
	r.serve(prJSON("OPEN", "bbb222", justCreated, twoCommits, `[]`, `null`), "success")
	r.poll()
	r.serve(prJSON("OPEN", "bbb222", justCreated, twoCommits, `[]`, `null`), "failure")
	r.poll()

	if got := r.last(); got["head_sha"] != "bbb222" || got["ci"] != "failure" {
		t.Fatalf("the later pushes were not journaled: %v", got)
	}
	for i, state := range r.prStates() {
		if _, has := state.Data[events.RunPRStateFirstPushCIKey]; has {
			t.Errorf("run.pr_state #%d journaled first_push_ci although the head had moved: %v", i, state.Data)
		}
	}
}

func TestAFirstSightPastOnePollIntervalProvesNothing(t *testing.T) {
	r := newQualityRig(t)

	// createdAt is an hour old: the first head was pushed long before this poll
	// could have seen it, so it cannot be named.
	r.serve(prJSON("OPEN", "aaa111", longAgo, oneCommit, `[]`, `null`), "pending")
	r.poll()
	r.serve(prJSON("OPEN", "aaa111", longAgo, oneCommit, `[]`, `null`), "failure")
	r.poll()
	r.serve(prJSON("OPEN", "aaa111", longAgo, oneCommit, `[]`, `null`), "success")
	r.poll()

	states := r.prStates()
	if len(states) < 2 {
		t.Fatalf("pr_state events = %d, want the CI moves journaled", len(states))
	}
	for i, state := range states {
		for _, key := range []string{events.RunPRStateFirstHeadSHAKey, events.RunPRStateFirstPushCIKey} {
			if _, has := state.Data[key]; has {
				t.Errorf("run.pr_state #%d carries %s for a missed first head: %v", i, key, state.Data)
			}
		}
	}
}

func TestAFirstSightWithTwoCommitsProvesNothing(t *testing.T) {
	r := newQualityRig(t)

	// Fresh, but already two commits: the head seen is not the first push.
	r.serve(prJSON("OPEN", "bbb222", justCreated, twoCommits, `[]`, `null`), "pending")
	r.poll()
	r.serve(prJSON("OPEN", "bbb222", justCreated, twoCommits, `[]`, `null`), "failure")
	r.poll()

	states := r.prStates()
	if len(states) < 2 {
		t.Fatalf("pr_state events = %d, want the CI move journaled", len(states))
	}
	for i, state := range states {
		for _, key := range []string{events.RunPRStateFirstHeadSHAKey, events.RunPRStateFirstPushCIKey} {
			if _, has := state.Data[key]; has {
				t.Errorf("run.pr_state #%d carries %s for a two-commit first sight: %v", i, key, state.Data)
			}
		}
	}
}

func TestAMergedPullRequestJournalsLowerCaseStateAndTheMergeCommit(t *testing.T) {
	r := newQualityRig(t)

	r.serve(prJSON("OPEN", "headh", justCreated, oneCommit, `[]`, `null`), "success")
	r.poll()
	if _, has := r.last()[events.RunPRStateMergeSHAKey]; has {
		t.Fatalf("an open PR journaled merge_sha: %v", r.last())
	}

	r.serve(prJSON("MERGED", "headh", justCreated, oneCommit, `[]`, `{"oid":"mergem"}`), "success")
	r.poll()
	merged := r.last()
	if merged["state"] != "merged" {
		t.Errorf("state = %v, want merged (lower case)", merged["state"])
	}
	if merged[events.RunPRStateMergeSHAKey] != "mergem" || merged["head_sha"] != "headh" {
		t.Errorf("merge_sha = %v head_sha = %v, want mergem and headh kept apart",
			merged[events.RunPRStateMergeSHAKey], merged["head_sha"])
	}
}

func TestRequestedChangesAndForeignCommitsAreJournaledAsIntegers(t *testing.T) {
	r := newQualityRig(t)

	reviews := `[{"state":"CHANGES_REQUESTED"},{"state":"APPROVED"},{"state":"CHANGES_REQUESTED"}]`
	r.serve(prJSON("OPEN", "aaa111", longAgo, foreignAndOwn, reviews, `null`), "pending")
	r.poll()

	// The journal line itself, not a decoded view of it: a JSON integer, not a
	// string and not a boolean.
	raw, err := os.ReadFile(r.s.Store.JournalPath(qualityRun))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	for _, want := range []string{`"changes_requested":2`, `"foreign_commits":1`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("journal lacks %s:\n%s", want, raw)
		}
	}
	pr := loadBoard(t, r.st).Runs[qualityRun].PR
	if pr == nil || pr.ChangesRequested != 2 || pr.ForeignCommits != 1 {
		t.Errorf("board pr = %+v, want changes_requested 2 and foreign_commits 1", pr)
	}
}

func TestAnUnchangedPollJournalsNothing(t *testing.T) {
	r := newQualityRig(t)

	r.serve(prJSON("OPEN", "aaa111", justCreated, oneCommit, `[]`, `null`), "failure")
	r.poll()
	r.poll()
	r.poll()
	// The first poll already proved first_push_ci; from then on nothing moves — even
	// though the polled record keeps carrying createdAt and commits, which the
	// journal never stores.
	before := len(r.prStates())
	r.poll()
	r.poll()
	if after := len(r.prStates()); after != before {
		t.Errorf("run.pr_state events grew from %d to %d across unchanged polls", before, after)
	}
}

func TestPullsUnchangedComparesTheJournaledFieldsOnly(t *testing.T) {
	base := model.NewPullRequest(1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	pollOnly := base
	pollOnly.CreatedAt, pollOnly.Commits = now, 3
	if !pullsUnchanged(pollOnly, &base) {
		t.Error("a poll that only moved CreatedAt and Commits counted as a change")
	}

	for name, mutate := range map[string]func(*model.PullRequest){
		"first_head_sha":    func(p *model.PullRequest) { p.FirstHeadSHA = "a" },
		"first_push_ci":     func(p *model.PullRequest) { p.FirstPushCI = model.CiFailure },
		"foreign_commits":   func(p *model.PullRequest) { p.ForeignCommits = 1 },
		"changes_requested": func(p *model.PullRequest) { p.ChangesRequested = 1 },
		"merge_sha":         func(p *model.PullRequest) { p.MergeSHA = "m" },
	} {
		changed := base
		mutate(&changed)
		if pullsUnchanged(changed, &base) {
			t.Errorf("a change in %s was treated as unchanged", name)
		}
	}
}
