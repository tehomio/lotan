package github

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// Every test drives a process.RecordingRunner rather than a real gh — this
// package's contract is that it never shells out unscripted.

// wantPRFields is the --json field list spelled out as a LITERAL, so the
// argv assertions below do not build their expectation out of the very
// constant they are meant to pin. Asserting `want := []string{..., PRFields}`
// alone is self-referential: `const PRFields = ""` satisfies it. This mirrors
// how the run-list field list is already pinned — as a literal written out at
// the assertion — and TestPRFieldsIsTheExactDocumentedFieldList below anchors
// the constant itself against it.
const wantPRFields = "number,url,state,isDraft,mergeable,mergeStateStatus,reviewDecision,headRefOid,headRefName,createdAt,author,commits,reviews,mergeCommit"

const prJSON = `[{"number":531,"url":"https://example/531","state":"OPEN",` +
	`"isDraft":false,"reviewDecision":"","headRefOid":"abc123","headRefName":"sched/a1"}]`

const mergedPRJSON = `[{"number":531,"url":"https://example/531","state":"MERGED",` +
	`"isDraft":false,"reviewDecision":"","headRefOid":"abc123","headRefName":"sched/a1"}]`

// draftPRJSON, unlike prJSON, carries isDraft:true and a non-empty
// reviewDecision — prJSON's own isDraft:false/reviewDecision:"" values are
// indistinguishable from toPullRequest always producing false/"", so this
// fixture is what actually discriminates those two mutants.
const draftPRJSON = `[{"number":531,"url":"https://example/531","state":"OPEN",` +
	`"isDraft":true,"reviewDecision":"CHANGES_REQUESTED","headRefOid":"abc123","headRefName":"sched/a1"}]`

// barePRObjectJSON is prJSON's single element with no enclosing array —
// jsonObjects's documented "a top-level JSON object decodes to one record" arm.
const barePRObjectJSON = `{"number":531,"url":"https://example/531","state":"OPEN",` +
	`"isDraft":false,"reviewDecision":"","headRefOid":"abc123","headRefName":"sched/a1"}`

// statusesJSON builds a combined-status api payload with one status entry in
// the given state.
func statusesJSON(state string) string {
	return `{"state":"` + state + `","statuses":[{"state":"` + state + `"}]}`
}

// runsJSON builds a single-run `gh run list` payload for head sha "abc123".
func runsJSON(status, conclusion string) string {
	return `[{"headSha":"abc123","status":"` + status + `","conclusion":"` + conclusion + `"}]`
}

func TestPullRequestForBranchWithNoPullRequestYieldsNil(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if pr := client.PullRequestForBranch("sched/a1"); pr != nil {
		t.Fatalf("PullRequestForBranch = %+v, want nil", pr)
	}
}

func TestPullRequestFieldsAreNormalised(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, prJSON, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request")
	}
	if got, want := pr.Number, int64(531); got != want {
		t.Errorf("Number = %d, want %d", got, want)
	}
	if got, want := pr.State, model.PrOpen; got != want {
		t.Errorf("State = %s, want %s", got, want)
	}
	if got, want := pr.HeadSHA, "abc123"; got != want {
		t.Errorf("HeadSHA = %q, want %q", got, want)
	}
	if got, want := pr.URL, "https://example/531"; got != want {
		t.Errorf("URL = %q, want %q", got, want)
	}
	// The FALSE half of IsDraft, paired with draftPRJSON's true half in
	// TestDraftAndReviewDecisionAreNormalised. Pinning only one direction
	// just moves which mutant survives: with only the true case asserted,
	// `pr.IsDraft = true` passes everywhere; with only this one,
	// `pr.IsDraft = false` does. Both are needed, and neither is redundant.
	if pr.IsDraft {
		t.Errorf("IsDraft = true, want false — isDraft:false must not read as a draft")
	}
	// CI is never touched by toPullRequest's own field assignments — it can
	// only be model.CiUnknown here if toPullRequest builds off
	// model.NewPullRequest, as its doc comment requires, rather than a bare
	// model.PullRequest{Number: n} literal (whose zero-valued CI is "", not
	// "unknown").
	if got, want := pr.CI, model.CiUnknown; got != want {
		t.Errorf("CI = %s, want %s — toPullRequest must start from model.NewPullRequest's defaults", got, want)
	}
}

// TestDraftAndReviewDecisionAreNormalised is TestPullRequestFieldsAreNormalised's
// counterpart for the two fields prJSON's own isDraft:false/reviewDecision:""
// values can't discriminate: a mutant that always answers IsDraft=false or
// ReviewDecision="" would still pass against prJSON, since that's what
// prJSON's own record already carries.
func TestDraftAndReviewDecisionAreNormalised(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, draftPRJSON, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request")
	}
	if got, want := pr.IsDraft, true; got != want {
		t.Errorf("IsDraft = %v, want %v", got, want)
	}
	if got, want := pr.ReviewDecision, "CHANGES_REQUESTED"; got != want {
		t.Errorf("ReviewDecision = %q, want %q", got, want)
	}
}

// TestUnrecognisedPRStateDefaultsToOpen pins prStateFromRaw's own default
// arm: an unrecognised (or absent) "state" value must read as PrOpen, —
// not as PrClosed, which no existing fixture (all of them use exactly
// "OPEN" or "MERGED") ever exercised.
func TestUnrecognisedPRStateDefaultsToOpen(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"},
		`[{"number":531,"url":"","state":"DELETED","isDraft":false,"reviewDecision":"","headRefOid":"abc123","headRefName":"sched/a1"}]`, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request")
	}
	if got, want := pr.State, model.PrOpen; got != want {
		t.Errorf("State = %s, want %s — an unrecognised state string must default to open", got, want)
	}
}

// TestClosedPRStateIsRecognised is the same sweep's other find: prJSON and
// mergedPRJSON cover "OPEN" and "MERGED", but no fixture anywhere used
// "CLOSED" — prStateFromRaw's own third named case had never actually run.
func TestClosedPRStateIsRecognised(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"},
		`[{"number":531,"url":"","state":"CLOSED","isDraft":false,"reviewDecision":"","headRefOid":"abc123","headRefName":"sched/a1"}]`, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request")
	}
	if got, want := pr.State, model.PrClosed; got != want {
		t.Errorf("State = %s, want %s", got, want)
	}
}

func TestAMergedPullRequestNeedsNoCILookup(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"}, mergedPRJSON, 0)
	runner.Register([]string{"gh", "pr", "list"}, prJSON, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request")
	}
	current := client.Refresh(*pr, "sched/a1")

	if current.State != model.PrMerged {
		t.Errorf("State = %s, want %s", current.State, model.PrMerged)
	}
	if calls := runner.CallsMatching("gh", "api"); len(calls) != 0 {
		t.Errorf("gh api calls = %v, want none — a merged PR needs no CI lookup", calls)
	}
}

// TestRefreshFallsBackToTheGivenPRWhenViewReturnsNothing pins Refresh's own
// `if len(records) > 0` guard: found by the same sweep that found F3 — every
// other Refresh test registers a real "gh pr view" response, so records is
// always non-empty and this fallback had never actually run. No "gh pr view" is registered
// here on purpose.
func TestRefreshFallsBackToTheGivenPRWhenViewReturnsNothing(t *testing.T) {
	runner := &process.RecordingRunner{}
	given := model.NewPullRequest(531)
	client := NewCLI(runner, "")

	if got := client.Refresh(given, "sched/a1"); got != given {
		t.Fatalf("Refresh = %+v, want the given pr %+v unchanged", got, given)
	}
}

func TestCIIsGreenOnlyWhenBothSourcesAgree(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiSuccess {
		t.Fatalf("CIState = %s, want %s", got, model.CiSuccess)
	}
}

func TestAFailingActionsRunBeatsGreenStatuses(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "failure"), 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiFailure {
		t.Fatalf("CIState = %s, want %s", got, model.CiFailure)
	}
}

// A run the forge holds for approval (action_required, no job ran) is not a
// red CI: with nothing else failing the verdict is unknown, so the closeout
// nudges instead of escalating. A genuine failure beside it, or a failing
// commit status, still reads as failure.
func TestHeldActionRequiredRunsAreUnknownNotFailure(t *testing.T) {
	held := `{"headSha":"abc123","status":"completed","conclusion":"action_required","databaseId":%d,"workflowDatabaseId":%d}`
	failed := `{"headSha":"abc123","status":"completed","conclusion":"failure","databaseId":%d,"workflowDatabaseId":%d}`
	cases := []struct {
		name     string
		statuses string
		runs     string
		want     model.CiState
	}{
		{"held only", `{"state":"pending","statuses":[]}`, "[" + fmt.Sprintf(held, 1, 1) + "," + fmt.Sprintf(held, 2, 2) + "]", model.CiUnknown},
		{"held with green status", statusesJSON("success"), "[" + fmt.Sprintf(held, 1, 1) + "]", model.CiUnknown},
		{"held with real failure", `{"state":"pending","statuses":[]}`, "[" + fmt.Sprintf(held, 1, 1) + "," + fmt.Sprintf(failed, 2, 2) + "]", model.CiFailure},
		{"held with failing status", statusesJSON("failure"), "[" + fmt.Sprintf(held, 1, 1) + "]", model.CiFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "api"}, tc.statuses, 0)
			runner.Register([]string{"gh", "run", "list"}, tc.runs, 0)
			client := NewCLI(runner, "")
			if got := client.CIState("abc123", "sched/a1"); got != tc.want {
				t.Fatalf("CIState = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestNoReporterAtAllIsUnknownNotGreen(t *testing.T) {
	// The guard that stops a PR merging before CI has even started.
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, `{"state":"pending","statuses":[]}`, 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s", got, model.CiUnknown)
	}
}

// TestCombinedStatusPendingIsPending, TestCombinedStatusErrorIsFailureEvenWithGreenActions
// and TestCombinedStatusUnrecognisedStateIsUnknown close combinedStatus's own
// switch, which no prior test ever reached: every existing test supplying a
// non-empty statuses array used state "success", and every other state was
// paired with an empty statuses array, so the switch's non-success arms were
// shadowed by the empty-statuses guard returning first.
// Each of these pairs a non-empty, non-empty statuses array with a state other
// than "success" to actually exercise the switch.
func TestCombinedStatusPendingIsPending(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("pending"), 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiPending {
		t.Fatalf("CIState = %s, want %s", got, model.CiPending)
	}
}

func TestCombinedStatusErrorIsFailureEvenWithGreenActions(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("error"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiFailure {
		t.Fatalf("CIState = %s, want %s — an \"error\" combined status must beat a green Actions run", got, model.CiFailure)
	}
}

func TestCombinedStatusUnrecognisedStateIsUnknown(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("garbage"), 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s — an unrecognised combined-status state must not read green", got, model.CiUnknown)
	}
}

func TestRunsForOtherCommitsAreIgnored(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, `{"state":"pending","statuses":[]}`, 0)
	runner.Register([]string{"gh", "run", "list"},
		`[{"headSha":"other","status":"completed","conclusion":"failure"}]`, 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s — a run for a different commit must not count", got, model.CiUnknown)
	}
}

func TestAnInFlightActionsRunIsPending(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("in_progress", ""), 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiPending {
		t.Fatalf("CIState = %s, want %s", got, model.CiPending)
	}
}

func TestSkippedChecksCountAsSuccess(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, `{"state":"pending","statuses":[]}`, 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "skipped"), 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiSuccess {
		t.Fatalf("CIState = %s, want %s", got, model.CiSuccess)
	}
}

// TestAnEmptyHeadShaCannotBeGreen registers responses that WOULD read green
// if CIState's own `headSHA == ""` guard were deleted — an empty
// RecordingRunner can't tell "the guard returned early" from "nothing was
// registered, so an unmatched call politely returned exit 0 with empty
// stdout, which degrades to unknown anyway." Registering a genuinely green
// pair here means the guard's absence would flip the verdict to success,
// which is what actually pins that the guard runs.
func TestAnEmptyHeadShaCannotBeGreen(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, `[{"headSha":"","status":"completed","conclusion":"success"}]`, 0)
	client := NewCLI(runner, "")

	if got := client.CIState("", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState(\"\", ...) = %s, want %s", got, model.CiUnknown)
	}
}

// TestAFailedGhCallDegradesToUnknownRatherThanRaising registers the FAILING
// calls with a green body on purpose: with an empty body, a mutant that
// stopped checking c.runner.Run's error (`result, _ := ...`) would still see
// empty stdout and degrade to no records — indistinguishable from the
// error path actually firing. A green body under a non-zero return code
// means that mutant would report success instead of unknown, which is what
// actually pins that the error return is checked.
func TestAFailedGhCallDegradesToUnknownRatherThanRaising(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 1)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 1)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s", got, model.CiUnknown)
	}
}

// TestTheClientCannotMergeAtAll asserts the client is read-only by design, the pane that wrote
// the change is the one that lands it, never the scheduler.
func TestTheClientCannotMergeAtAll(t *testing.T) {
	assertNoMergeMethod(t, reflect.TypeOf(&CLI{}))
	assertNoMergeMethod(t, reflect.TypeOf(&Fake{}))
}

func assertNoMergeMethod(t *testing.T, typ reflect.Type) {
	t.Helper()
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		if strings.Contains(strings.ToLower(name), "merge") {
			t.Fatalf("%s has an exported method containing \"merge\": %s", typ, name)
		}
	}
}

func TestWorstCIStateMergesPessimistically(t *testing.T) {
	cases := []struct {
		name  string
		given []model.CiState
		want  model.CiState
	}{
		{"empty", nil, model.CiUnknown},
		{"unknown+unknown", []model.CiState{model.CiUnknown, model.CiUnknown}, model.CiUnknown},
		{"unknown+success", []model.CiState{model.CiUnknown, model.CiSuccess}, model.CiSuccess},
		{"success+pending", []model.CiState{model.CiSuccess, model.CiPending}, model.CiPending},
		{"pending+failure", []model.CiState{model.CiPending, model.CiFailure}, model.CiFailure},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := WorstCIState(c.given); got != c.want {
				t.Errorf("WorstCIState(%v) = %s, want %s", c.given, got, c.want)
			}
		})
	}
}

func TestPRListArgvIsAssertedExactly(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, prJSON, 0)
	client := NewCLI(runner, "")

	client.PullRequestForBranch("sched/a1")

	want := []string{"gh", "pr", "list", "--head", "sched/a1", "--state", "all", "--limit", "1", "--json", wantPRFields}
	if len(runner.Calls) != 1 {
		t.Fatalf("Calls = %v, want exactly one call", runner.Calls)
	}
	if !reflect.DeepEqual(runner.Calls[0], want) {
		t.Fatalf("argv = %v, want %v", runner.Calls[0], want)
	}
}

func TestAPIArgvIsAssertedExactlyWithLiteralOwnerRepoBraces(t *testing.T) {
	runner := &process.RecordingRunner{}
	client := NewCLI(runner, "")

	client.CIState("abc123", "sched/a1")

	want := []string{"gh", "api", "repos/{owner}/{repo}/commits/abc123/status"}
	calls := runner.CallsMatching("gh", "api")
	if len(calls) != 1 {
		t.Fatalf("gh api calls = %v, want exactly one", calls)
	}
	if !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("argv = %v, want %v — {owner}/{repo} must stay literal for gh to expand", calls[0], want)
	}
}

// TestWrongTypedRunForThisCommitIsPendingNotSkipped: a gh run for the asked
// commit that fails typed decoding (a numeric status) cannot be judged, so it
// must hold the verdict at pending rather than letting a green sibling and a
// green combined status read success. A wrong-typed run for ANOTHER commit is
// still ignored.
func TestWrongTypedRunForThisCommitIsPendingNotSkipped(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs string
		want model.CiState
	}{
		{"same sha", `[{"headSha":"abc123","status":"completed","conclusion":"success"},` +
			`{"headSha":"abc123","status":7,"conclusion":"success"}]`, model.CiPending},
		{"different sha", `[{"headSha":"abc123","status":"completed","conclusion":"success"},` +
			`{"headSha":"other99","status":7,"conclusion":"failure"}]`, model.CiSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "api"}, `{"state":"success","statuses":[{"state":"success"}]}`, 0)
			runner.Register([]string{"gh", "run", "list"}, tc.runs, 0)
			client := NewCLI(runner, "")
			if got := client.CIState("abc123", "sched/a1"); got != tc.want {
				t.Fatalf("CIState = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestJSONWithTrailingContentDegradesToEmpty pins jsonObjects against Go's
// json.Decoder.Decode consuming only ONE JSON value and silently ignoring
// whatever follows it — which json.Unmarshal rejects. The input here parses a complete `gh pr list` array as its first
// value and then keeps going; a decoder that stops checking after that first
// value (the pre-fix behaviour) accepts it and returns a real record, which
// this test would not catch if the input failed at byte zero instead. The
// pessimistic contract (github.go's package doc, "gh reads the awkward way
// on purpose") demands refusal: degrade to no
// records at all, not a truncated read.
func TestJSONWithTrailingContentDegradesToEmpty(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, prJSON+` {"trailing":true}`, 0)
	client := NewCLI(runner, "")

	if pr := client.PullRequestForBranch("sched/a1"); pr != nil {
		t.Fatalf("PullRequestForBranch = %+v, want nil — trailing JSON after the array must not be silently accepted", pr)
	}
}

// TestAPIWithTrailingContentDegradesToUnknown is TestJSONWithTrailingContentDegradesToEmpty's
// counterpart for CLI.api (the combined-status path). The `gh api` payload
// parses a complete, CI-green status object and then keeps going; the
// pre-fix decoder ignores the trailing garbage and reports success anyway.
// Trailing content makes api's payload undecodable, which
// combinedStatus turns into model.CiUnknown — matched here by
// pairing it with an empty Actions run list so the merged CIState verdict
// isolates the api call's own degrade rather than being masked by Actions.
func TestAPIWithTrailingContentDegradesToUnknown(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success")+` {"trailing":true}`, 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s — trailing JSON after the status object must not be silently accepted", got, model.CiUnknown)
	}
}

// TestATopLevelJSONObjectDecodesToOneRecord pins jsonObjects's documented
// object arm: a bare top-level JSON object (not wrapped in an array) decodes
// to a single-element []Record, per the spec's own item 2.
func TestATopLevelJSONObjectDecodesToOneRecord(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, barePRObjectJSON, 0)
	client := NewCLI(runner, "")

	pr := client.PullRequestForBranch("sched/a1")
	if pr == nil {
		t.Fatal("PullRequestForBranch = nil, want a pull request decoded from a bare JSON object")
	}
	if got, want := pr.Number, int64(531); got != want {
		t.Errorf("Number = %d, want %d", got, want)
	}
}

// TestGreenCombinedStatusAloneReadsGreen closes the last arm of
// combinedStatus's switch. Its siblings above pin "pending", "error" and the
// default; the "success" arm survived every one of them because every test
// that registered green statuses ALSO registered a green Actions run, so the
// merged verdict came out green whichever branch produced it. Pairing green
// statuses with an EMPTY run list (Actions contributes unknown) makes the
// combined status the sole source of the green, so a mutant returning
// anything but CiSuccess here flips the verdict.
//
// The arm fails toward red, so leaving it unpinned was never a charter
// break — but this adapter decides when work may be merged, and a regression
// that stopped RECOGNISING green CI would strand every pane forever while
// looking, from the outside, exactly like CI being slow.
func TestGreenCombinedStatusAloneReadsGreen(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiSuccess {
		t.Fatalf("CIState = %s, want %s — a green combined status with no Actions runs must read green", got, model.CiSuccess)
	}
}

// TestRefreshAttachesTheCIVerdictToAnOpenPullRequest pins the one line of
// Refresh that no test reached: the CI assignment on the still-open path.
// Every other Refresh test either returns before it (the merged PR, the
// empty-records fallback) or never inspects the CI field afterwards, so
// deleting `current.CI = c.CIState(...)` outright left the suite green — a
// Refresh that silently stopped reporting CI at all would ship.
//
// model.NewPullRequest's default CI is CiUnknown, so a Refresh that never
// attaches anything answers unknown; registering a green pair makes the
// assignment the only way to reach CiSuccess.
func TestRefreshAttachesTheCIVerdictToAnOpenPullRequest(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"}, prJSON, 0)
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 0)
	client := NewCLI(runner, "")

	current := client.Refresh(model.NewPullRequest(531), "sched/a1")

	if current.State != model.PrOpen {
		t.Fatalf("State = %s, want %s", current.State, model.PrOpen)
	}
	if got, want := current.CI, model.CiSuccess; got != want {
		t.Fatalf("CI = %s, want %s — Refresh must attach a CI verdict to an open pull request", got, want)
	}
}

// TestRefreshAttachesAFailingCIVerdictToo is the same line from the other
// side: an assignment that hard-coded CiSuccess (rather than calling CIState)
// would pass the test above. Here the same open PR gets a red Actions run and
// must come back CiFailure, so only a real CIState call satisfies both.
func TestRefreshAttachesAFailingCIVerdictToo(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"}, prJSON, 0)
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "failure"), 0)
	client := NewCLI(runner, "")

	if got := client.Refresh(model.NewPullRequest(531), "sched/a1").CI; got != model.CiFailure {
		t.Fatalf("CI = %s, want %s", got, model.CiFailure)
	}
}

// TestNullPRFieldsRenderEmptyAndCannotSlipPastTheHeadShaGuard: null string
// fields decode to "". A null headRefOid must stay empty so it stops at
// CIState's empty-head-sha guard instead of asking GitHub about a bogus
// commit; the green combined status registered here must not leak through.
func TestNullPRFieldsRenderEmptyAndCannotSlipPastTheHeadShaGuard(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"},
		`[{"number":531,"state":"OPEN","isDraft":false,"url":null,"reviewDecision":null,"headRefOid":null}]`, 0)
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 0)
	client := NewCLI(runner, "")

	current := client.Refresh(model.NewPullRequest(531), "sched/a1")

	if got := current.HeadSHA; got != "" {
		t.Errorf("HeadSHA = %q, want \"\" — a null headRefOid must not render as \"None\"", got)
	}
	if got := current.URL; got != "" {
		t.Errorf("URL = %q, want \"\" — a null url must not render as \"None\"", got)
	}
	if got := current.ReviewDecision; got != "" {
		t.Errorf("ReviewDecision = %q, want \"\" — a null reviewDecision must not render as \"None\"", got)
	}
	if got, want := current.CI, model.CiUnknown; got != want {
		t.Errorf("CI = %s, want %s — an empty head sha cannot be green", got, want)
	}
	if calls := runner.CallsMatching("gh", "api"); len(calls) != 0 {
		t.Errorf("gh api calls = %v, want none — a null headRefOid must stop at the empty-head-sha guard", calls)
	}
}

// TestAPIDoesNotStripItsStdout is the opposite-direction twin of
// TestASpecialWhitespaceCodePointAfterJSONIsStrippedNotRejected. jsonObjects
// strips; CLI.api does NOT. Nothing
// pinned the absence, so "tidying up" api with the same strings.TrimSpace call
// survived the suite.
//
// It is not a tidy-up. A trailing \v makes the payload undecodable, so
// combinedStatus answers UNKNOWN. A stripping api would parse the same
// payload clean and answer SUCCESS — a trailing byte on the wire turning an
// un-mergeable PR mergeable, which is the green direction this package's
// charter forbids.
//
// U+000B (VERTICAL TAB) is the discriminator on purpose: it is
// whitespace to strings.TrimSpace but not to JSON, so a stripping
// implementation and a non-stripping one disagree on exactly this input.
func TestAPIDoesNotStripItsStdout(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success")+"\v", 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	if got := client.CIState("abc123", "sched/a1"); got != model.CiUnknown {
		t.Fatalf("CIState = %s, want %s — CLI.api must not strip its stdout", got, model.CiUnknown)
	}
}

// TestBareTopLevelScalarsDecodeToNoRecords pins jsonObjects's `default:` arm,
// the third branch in this package found to be shadowed by an earlier one:
// every fixture anywhere decodes to an object or an array, so the scalar arm
// had no input at all and a mutant returning a fabricated record from it
// survived — producing a phantom open pull request numbered 0, which the
// scheduler would then treat as a real PR to poll and title panes after.
// This is a DEGRADE: "no records" is not a
// plausible-but-wrong domain value, so this arm is left as-is rather than
// refusing.
//
// A bare scalar of any shape degrades to no records.
func TestBareTopLevelScalarsDecodeToNoRecords(t *testing.T) {
	for _, stdout := range []string{"null", "42", "-1.5e3", "true", "false", `"a string"`} {
		t.Run(stdout, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "pr", "list"}, stdout, 0)
			client := NewCLI(runner, "")

			if pr := client.PullRequestForBranch("sched/a1"); pr != nil {
				t.Fatalf("PullRequestForBranch = %+v, want nil — a bare top-level scalar must yield no records", pr)
			}
		})
	}
}

// TestPRNumberAbsentOrNullYieldsNoPRZeroYieldsPRZero pins the typed number:
// absent or null is no pull request; an explicit 0 is PR 0.
func TestPRNumberAbsentOrNullYieldsNoPRZeroYieldsPRZero(t *testing.T) {
	cases := map[string]struct {
		stdout string
		wantNP bool
	}{
		"absent": {`[{"url":"","state":"OPEN","headRefOid":"abc123"}]`, true},
		"null":   {`[{"number":null,"url":"","state":"OPEN","headRefOid":"abc123"}]`, true},
		"zero":   {`[{"number":0,"url":"","state":"OPEN","headRefOid":"abc123"}]`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "pr", "list"}, tc.stdout, 0)
			client := NewCLI(runner, "")

			pr := client.PullRequestForBranch("sched/a1")
			if tc.wantNP {
				if pr != nil {
					t.Fatalf("PullRequestForBranch = %+v, want nil", pr)
				}
				return
			}
			if pr == nil || pr.Number != 0 {
				t.Fatalf("PullRequestForBranch = %+v, want PR 0", pr)
			}
		})
	}
}

// TestAnUnparseablePRNumberYieldsNoPullRequest: a wrong-typed number (string,
// numeric string, beyond int64) drops the record.
func TestAnUnparseablePRNumberYieldsNoPullRequest(t *testing.T) {
	cases := map[string]string{
		"numeric-string": `[{"number":"5","url":"","state":"OPEN","headRefOid":"abc123"}]`,
		"non-numeric":    `[{"number":"abc","url":"","state":"OPEN","headRefOid":"abc123"}]`,
		"beyond-int64":   `[{"number":99999999999999999999,"url":"","state":"OPEN","headRefOid":"abc123"}]`,
	}
	for name, stdout := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "pr", "list"}, stdout, 0)
			client := NewCLI(runner, "")

			if pr := client.PullRequestForBranch("sched/a1"); pr != nil {
				t.Fatalf("PullRequestForBranch = %+v, want nil — a fabricated PR 0 is a pull request the scheduler would poll and report on", pr)
			}
		})
	}
}

// TestRefreshKeepsTheKnownPullRequestWhenTheRefreshedNumberIsUnusable pins
// Refresh's guard against dereferencing toPullRequest's new nil arm. When
// "gh pr view" returns a record with an unusable "number", toPullRequest
// answers nil for it — Refresh must not deref that nil, and per the
// raise-point rule it takes the same path as "gh returned nothing": the pr
// it was given stays current, rather than becoming 0 or panicking.
//
// The CI assertion is the half that matters operationally: falling through
// to the given pr does NOT skip the verdict. Asserting only Number leaves
// that survivable by a mutant that returns early instead.
func TestRefreshKeepsTheKnownPullRequestWhenTheRefreshedNumberIsUnusable(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "view"},
		`[{"number":"abc","url":"","state":"OPEN","headRefOid":"abc123"}]`, 0)
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, runsJSON("completed", "success"), 0)
	client := NewCLI(runner, "")

	given := model.NewPullRequest(531)
	given.HeadSHA = "abc123"

	current := client.Refresh(given, "sched/a1")

	if current.Number != 531 {
		t.Fatalf("Number = %d, want 531 — an unusable refreshed number must not replace the known pull request", current.Number)
	}
	if current.State != model.PrOpen {
		t.Fatalf("State = %s, want %s — the given pr's own state must survive the fallthrough", current.State, model.PrOpen)
	}
	if current.CI != model.CiSuccess {
		t.Fatalf("CI = %s, want %s — the fallthrough still attaches a freshly computed verdict, the fallthrough does not skip the verdict", current.CI, model.CiSuccess)
	}
}

// TestTheConfiguredCwdReachesEveryCall pins that CLI.cwd is passed through on
// BOTH subprocess paths — jsonObjects and CLI.api build their own
// process.Options independently, so a cwd dropped from one of them would go
// unnoticed while the other still carried it. gh resolves {owner}/{repo} from
// the working directory's git remote, so a dropped cwd does not fail loudly:
// it silently answers about whatever repository the scheduler process itself
// happens to be sitting in.
func TestTheConfiguredCwdReachesEveryCall(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	runner.Register([]string{"gh", "pr", "list"}, prJSON, 0)
	client := NewCLI(runner, "/work/tevel-sched-a1")

	client.PullRequestForBranch("sched/a1")
	client.CIState("abc123", "sched/a1")

	if len(runner.CallOptions) != 3 {
		t.Fatalf("recorded %d calls, want 3 (pr list, api, run list)", len(runner.CallOptions))
	}
	for i, opts := range runner.CallOptions {
		if got, want := opts.Cwd, "/work/tevel-sched-a1"; got != want {
			t.Errorf("call %d (%v) Cwd = %q, want %q", i, runner.Calls[i], got, want)
		}
	}
}

// --- github-headsha-guard: combinedStatus refuses a non-commit-shaped headSHA ---

// TestCombinedStatusRefusesAPathTraversingHeadSHA registers a GREEN gh api
// response and then proves combinedStatus never issues the call at all when
// headSHA is not commit-shaped. Registering a green body (not leaving the
// call unregistered) is what makes this row meaningful — an unregistered
// call would degrade to CiUnknown anyway and the row would pass even with
// the guard deleted. Mirrors the reasoning in
// TestAnEmptyHeadShaCannotBeGreen above.
func TestCombinedStatusRefusesAPathTraversingHeadSHA(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	client := NewCLI(runner, "")

	client.CIState("abc/../../user", "sched/a1")

	if calls := runner.CallsMatching("gh", "api"); len(calls) != 0 {
		t.Errorf("gh api calls = %v, want none — a non-commit-shaped headSHA must never be interpolated", calls)
	}
}

// TestIsCommitSHA table-tests the guard directly: hex-only strings of valid
// length are accepted, everything else — including a multi-byte rune whose
// UTF-8 bytes happen to look hex-ish under naive casting — is refused.
func TestIsCommitSHA(t *testing.T) {
	sixty4Hex := strings.Repeat("a", 64)
	sixty5Hex := strings.Repeat("a", 65)
	forty4Hex := strings.Repeat("a", 40)

	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"short mixed-case hex", "abc123", true},
		{"40 chars of hex", forty4Hex, true},
		{"64 chars of hex", sixty4Hex, true},
		{"empty string", "", false},
		{"the literal string None", "None", false},
		{"path traversal", "abc/../x", false},
		{"query string injection", "abc?x", false},
		{"leading hyphen", "-abc", false},
		{"65 chars of hex, one over the limit", sixty5Hex, false},
		{"multi-byte rune", "abcé123", false},
		// The four bytes immediately OUTSIDE the three accepted ranges,
		// one on each open edge. Without these a mutation that widened a
		// bound by one ('f'->'g', '9'->':', or 'a'/'A' down one to '`'/'@')
		// would pass every other row in this table: the accepted rows are
		// all interior to their ranges and the rejected rows are all far
		// outside them.
		{"g, one past the lower-hex range", "abcg", false},
		{"G, one past the upper-hex range", "abcG", false},
		{"colon, one past the digit range", "abc:", false},
		{"backtick, one below the lower-hex range", "abc`", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCommitSHA(tc.in); got != tc.want {
				t.Errorf("isCommitSHA(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestCIStateResolvesRealVerdictForInjectionShapedHeadSHA proves the guard
// is verdict-NEUTRAL, not merely silent: at the CIState() level, an
// injection-shaped headSHA still resolves to a real, non-Unknown verdict
// when actionsStatus has data for it. combinedStatus discards to
// model.CiUnknown for this headSHA (WorstCIState then drops that CiUnknown
// entirely), but actionsStatus does its own unguarded string match against
// the run records and finds one — so the overall CIState must come back
// CiSuccess, not CiUnknown. This is the property that makes putting the
// guard in combinedStatus (rather than in CIState itself, where it would
// short-circuit both sources) the correct placement: existing tests only
// assert "gh api was not called" (TestCombinedStatusRefusesAPathTraversingHeadSHA)
// and the pre-existing "None" tests only prove combinedStatus's own
// discard incidentally — neither pins the resulting overall verdict.
func TestCIStateResolvesRealVerdictForInjectionShapedHeadSHA(t *testing.T) {
	const injected = "abc/../../user"
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "api"}, statusesJSON("success"), 0)
	runner.Register([]string{"gh", "run", "list"}, `[{"headSha":"`+injected+`","status":"completed","conclusion":"success"}]`, 0)
	client := NewCLI(runner, "")

	got := client.CIState(injected, "sched/a1")

	if got == model.CiUnknown {
		t.Fatalf("CIState(%q, ...) = %s, want a real verdict — the guard must be verdict-neutral, not just silent", injected, got)
	}
	if got != model.CiSuccess {
		t.Fatalf("CIState(%q, ...) = %s, want %s", injected, got, model.CiSuccess)
	}
	if calls := runner.CallsMatching("gh", "api"); len(calls) != 0 {
		t.Errorf("gh api calls = %v, want none — combinedStatus must still refuse the injection-shaped headSHA", calls)
	}
}

func TestAbsentOrNullStatusesAreUnknown(t *testing.T) {
	for name, body := range map[string]string{
		"absent": `{"state":"success"}`,
		"empty":  `{"state":"success","statuses":[]}`,
		"null":   `{"state":"success","statuses":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "api"}, body, 0)
			runner.Register([]string{"gh", "run", "list"}, "[]", 0)
			if got := NewCLI(runner, "").CIState("abc123", "b"); got != model.CiUnknown {
				t.Fatalf("CIState = %s, want %s", got, model.CiUnknown)
			}
		})
	}
}

func TestAnAbsentRunStatusIsPendingAndANullConclusionIsFailure(t *testing.T) {
	cases := map[string]struct {
		runs string
		want model.CiState
	}{
		"absent status":   {`[{"headSha":"abc123"}]`, model.CiPending},
		"null conclusion": {`[{"headSha":"abc123","status":"completed","conclusion":null}]`, model.CiFailure},
		"absent headSha":  {`[{"status":"completed","conclusion":"success"}]`, model.CiUnknown},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "api"}, `{"state":"","statuses":[]}`, 0)
			runner.Register([]string{"gh", "run", "list"}, tc.runs, 0)
			if got := NewCLI(runner, "").CIState("abc123", "b"); got != tc.want {
				t.Fatalf("CIState = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestATopLevelArraySkipsNonObjectElements(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, `[1,"x",null,[2],{"number":7,"state":"OPEN"}]`, 0)
	pr := NewCLI(runner, "").PullRequestForBranch("b")
	if pr == nil || pr.Number != 7 {
		t.Fatalf("PullRequestForBranch = %+v, want PR 7", pr)
	}
}

// run builds one `gh run list` record for head sha "abc123".
func run(id, workflow int, status, conclusion string) string {
	return `{"headSha":"abc123","status":"` + status + `","conclusion":"` + conclusion +
		`","databaseId":` + strconv.Itoa(id) + `,"workflowDatabaseId":` + strconv.Itoa(workflow) + `}`
}

// TestActionsStatusJudgesEachWorkflowByItsNewestRunForTheCommit: among the
// runs for the asked commit only the highest databaseId per workflow counts,
// so a cancelled run superseded by a newer run of the same workflow is not a
// failure, while the newest run being cancelled still is.
func TestActionsStatusJudgesEachWorkflowByItsNewestRunForTheCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		runs string
		want model.CiState
	}{
		{"superseded cancelled run plus newer green run",
			`[` + run(10, 1, "completed", "cancelled") + `,` + run(11, 1, "completed", "success") + `]`, model.CiSuccess},
		{"order of the list does not matter",
			`[` + run(11, 1, "completed", "success") + `,` + run(10, 1, "completed", "cancelled") + `]`, model.CiSuccess},
		{"newest run of a workflow cancelled",
			`[` + run(10, 1, "completed", "success") + `,` + run(11, 1, "completed", "cancelled") + `]`, model.CiFailure},
		{"older failure superseded by a newer held run is held, not failed",
			`[` + run(10, 1, "completed", "failure") + `,` + run(11, 1, "completed", "action_required") + `]`, model.CiUnknown},
		{"newest run startup_failure",
			`[` + run(11, 1, "completed", "startup_failure") + `]`, model.CiFailure},
		{"newer run in progress supersedes an older green one",
			`[` + run(10, 1, "completed", "success") + `,` + run(11, 1, "in_progress", "") + `]`, model.CiPending},
		{"two workflows, one pending",
			`[` + run(10, 1, "completed", "success") + `,` + run(20, 2, "queued", "") + `]`, model.CiPending},
		{"two workflows, one failed, one pending",
			`[` + run(10, 1, "completed", "failure") + `,` + run(20, 2, "queued", "") + `]`, model.CiFailure},
		{"two green workflows",
			`[` + run(10, 1, "completed", "success") + `,` + run(20, 2, "completed", "neutral") + `]`, model.CiSuccess},
		{"a cancelled run in another workflow is not superseded",
			`[` + run(10, 1, "completed", "cancelled") + `,` + run(20, 2, "completed", "success") + `]`, model.CiFailure},
		{"runs for other shas are ignored",
			`[` + run(10, 1, "completed", "success") + `,` +
				`{"headSha":"other","status":"completed","conclusion":"failure","databaseId":99,"workflowDatabaseId":1}]`, model.CiSuccess},
		{"a newer run for another sha does not supersede this commit's run",
			`[` + run(10, 1, "completed", "failure") + `,` +
				`{"headSha":"other","status":"completed","conclusion":"success","databaseId":99,"workflowDatabaseId":1}]`, model.CiFailure},
		{"wrong-typed record for the sha",
			`[` + run(10, 1, "completed", "success") + `,{"headSha":"abc123","status":7,"databaseId":11,"workflowDatabaseId":1}]`, model.CiPending},
		{"wrong-typed id for the sha",
			`[` + run(10, 1, "completed", "success") + `,{"headSha":"abc123","status":"completed","conclusion":"success","databaseId":"11","workflowDatabaseId":1}]`, model.CiPending},
		{"runs without a workflow id are never collapsed",
			`[{"headSha":"abc123","status":"completed","conclusion":"success"},` +
				`{"headSha":"abc123","status":"completed","conclusion":"failure"}]`, model.CiFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "api"}, `{"state":"success","statuses":[{"state":"success"}]}`, 0)
			runner.Register([]string{"gh", "run", "list"}, tc.runs, 0)
			if got := NewCLI(runner, "").CIState("abc123", "sched/a1"); got != tc.want {
				t.Fatalf("CIState = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRunListArgvIsAssertedExactly(t *testing.T) {
	runner := &process.RecordingRunner{}
	NewCLI(runner, "").CIState("abc123", "sched/a1")

	want := []string{"gh", "run", "list", "--limit", "400",
		"--json", "headSha,status,conclusion,databaseId,workflowDatabaseId"}
	calls := runner.CallsMatching("gh", "run", "list")
	if len(calls) != 1 {
		t.Fatalf("gh run list calls = %v, want exactly one", calls)
	}
	if !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("argv = %v, want %v", calls[0], want)
	}
}

const (
	runsSHA   = "0123456789abcdef0123456789abcdef01234567"
	runsOther = "fedcba9876543210fedcba9876543210fedcba98"
)

func TestWorkflowRunsForSHAKeepsOnlyThatCommit(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "run", "list"}, `[
		{"databaseId":7,"workflowName":"release-please","headSha":"`+runsSHA+`","headBranch":"main","event":"push","status":"completed","conclusion":"success","url":"https://x/7","createdAt":"2026-05-01T10:00:00Z"},
		{"databaseId":8,"workflowName":"ci","headSha":"`+runsOther+`","status":"completed","conclusion":"failure"}
	]`, 0)
	client := NewCLI(runner, "")

	runs, ok := client.WorkflowRunsForSHA(runsSHA)
	if !ok || len(runs) != 1 {
		t.Fatalf("WorkflowRunsForSHA = (%+v, %v), want one run and ok", runs, ok)
	}
	got := runs[0]
	if got.DatabaseID != 7 || got.WorkflowName != "release-please" || got.Conclusion != "success" ||
		got.URL != "https://x/7" || got.CreatedAt.IsZero() {
		t.Errorf("run = %+v", got)
	}
	call := runner.CallsMatching("gh")[0]
	if !reflect.DeepEqual(call[:5], []string{"gh", "run", "list", "--limit", "400"}) {
		t.Errorf("argv = %v, want --limit 400", call)
	}

	runner = &process.RecordingRunner{}
	runner.Register([]string{"gh", "run", "list"}, "[]", 0)
	if runs, ok := NewCLI(runner, "").WorkflowRunsForSHA(runsSHA); !ok || len(runs) != 0 {
		t.Errorf("no runs = (%+v, %v), want empty and ok", runs, ok)
	}
}

func TestWorkflowRunsForSHAFailsClosed(t *testing.T) {
	cases := map[string]struct {
		sha, stdout string
		code        int
	}{
		"gh failure":      {runsSHA, "[]", 1},
		"empty output":    {runsSHA, "", 0},
		"bad json":        {runsSHA, "[", 0},
		"not an array":    {runsSHA, "{}", 0},
		"trailing":        {runsSHA, "[] []", 0},
		"wrong type":      {runsSHA, `[{"databaseId":"x","headSha":"` + runsSHA + `"}]`, 0},
		"not a commit id": {"--evil", "[]", 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "run", "list"}, tc.stdout, tc.code)
			if runs, ok := NewCLI(runner, "").WorkflowRunsForSHA(tc.sha); ok || runs != nil {
				t.Fatalf("WorkflowRunsForSHA = (%+v, %v), want (nil, false)", runs, ok)
			}
		})
	}
	if runs, ok := NewCLI(&errRunner{}, "").WorkflowRunsForSHA(runsSHA); ok || runs != nil {
		t.Errorf("runner error = (%+v, %v), want (nil, false)", runs, ok)
	}
}

func TestWorkflowRunsForBranchKeepsOnlyThatBranchAndFailsClosed(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "run", "list"}, `[
		{"databaseId":10,"workflowName":"release-please","headSha":"`+runsSHA+`","headBranch":"main","event":"push","status":"completed","conclusion":"success","url":"https://x/10","createdAt":"2026-05-02T10:00:00Z"},
		{"databaseId":9,"workflowName":"release-please","headSha":"`+runsOther+`","headBranch":"feat/other","event":"push","status":"completed","conclusion":"success","url":"https://x/9"},
		{"databaseId":8,"workflowName":"release-please","headSha":"`+runsOther+`","headBranch":"main","event":"push","status":"completed","conclusion":"startup_failure","url":"https://x/8"}
	]`, 0)
	client := NewCLI(runner, "")

	runs, ok := client.WorkflowRunsForBranch("main", 10)
	if !ok || len(runs) != 2 || runs[0].DatabaseID != 10 || runs[1].DatabaseID != 8 {
		t.Fatalf("WorkflowRunsForBranch = (%+v, %v), want runs [10, 8] for branch main", runs, ok)
	}
	call := runner.CallsMatching("gh")[0]
	if !reflect.DeepEqual(call[:7], []string{"gh", "run", "list", "--branch", "main", "--limit", "10"}) {
		t.Errorf("argv = %v, want --branch main --limit 10", call)
	}
	limited, ok := client.WorkflowRunsForBranch("main", 1)
	if !ok || len(limited) != 1 || limited[0].DatabaseID != 10 {
		t.Fatalf("WorkflowRunsForBranch(limit=1) = (%+v, %v), want only run 10", limited, ok)
	}
	if runs, ok := client.WorkflowRunsForBranch("", 10); ok || runs != nil {
		t.Errorf("empty branch = (%+v, %v), want (nil, false)", runs, ok)
	}
	if runs, ok := client.WorkflowRunsForBranch("main", 0); ok || runs != nil {
		t.Errorf("zero limit = (%+v, %v), want (nil, false)", runs, ok)
	}
	if runs, ok := NewCLI(&errRunner{}, "").WorkflowRunsForBranch("main", 10); ok || runs != nil {
		t.Errorf("runner error = (%+v, %v), want (nil, false)", runs, ok)
	}
}

func TestPullRequestsForBaseDecodesRecords(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, `[
		{"number":12,"url":"https://x/12","state":"MERGED","headRefName":"release-please--branches--main","baseRefName":"main","headRefOid":"abc","mergeCommit":{"oid":"def"},"title":"chore: release","labels":[{"name":"autorelease: tagged"}],"createdAt":"2026-05-01T10:00:00Z","mergedAt":"2026-05-02T10:00:00Z"},
		{"number":13,"url":"https://x/13","state":"OPEN","headRefName":"h","baseRefName":"main","headRefOid":"123","mergeCommit":null,"title":"t","labels":[],"createdAt":"","mergedAt":null}
	]`, 0)
	client := NewCLI(runner, "/repo")

	prs, ok := client.PullRequestsForBase("main", "all", 30)
	if !ok || len(prs) != 2 {
		t.Fatalf("PullRequestsForBase = (%+v, %v)", prs, ok)
	}
	merged, open := prs[0], prs[1]
	if merged.Number != 12 || merged.State != model.PrMerged || merged.MergeSHA != "def" || merged.HeadSHA != "abc" ||
		merged.BaseRefName != "main" || !reflect.DeepEqual(merged.Labels, []string{"autorelease: tagged"}) ||
		merged.CreatedAt.IsZero() || merged.MergedAt.IsZero() {
		t.Errorf("merged = %+v", merged)
	}
	if open.State != model.PrOpen || open.MergeSHA != "" || !open.CreatedAt.IsZero() || !open.MergedAt.IsZero() {
		t.Errorf("open = %+v", open)
	}
	want := []string{
		"gh", "pr", "list", "--base", "main", "--state", "all", "--limit", "30",
		"--json", "number,url,state,headRefName,baseRefName,headRefOid,mergeCommit,title,labels,createdAt,mergedAt",
	}
	if got := runner.CallsMatching("gh")[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
}

func TestPullRequestsForBaseFailsClosed(t *testing.T) {
	cases := map[string]struct {
		stdout string
		code   int
		limit  int
	}{
		"gh failure":     {"[]", 1, 30},
		"empty output":   {"", 0, 30},
		"bad json":       {"[{", 0, 30},
		"not an array":   {"{}", 0, 30},
		"wrong type":     {`[{"number":"x"}]`, 0, 30},
		"missing number": {`[{"url":"u"}]`, 0, 30},
		"bad limit":      {"[]", 0, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &process.RecordingRunner{}
			runner.Register([]string{"gh", "pr", "list"}, tc.stdout, tc.code)
			if prs, ok := NewCLI(runner, "").PullRequestsForBase("main", "all", tc.limit); ok || prs != nil {
				t.Fatalf("PullRequestsForBase = (%+v, %v), want (nil, false)", prs, ok)
			}
		})
	}
}
