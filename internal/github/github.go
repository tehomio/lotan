// Package github reads pull-request and CI state via gh.
//
// NO MERGE BY DESIGN. There is no merge method here, and that is the point:
// the pane that wrote a change is the one that lands it, once CI is green.
// The scheduler only needs to know which pull requests are open so it can
// title panes and report; giving it the ability to merge would make it
// possible for a supervisor acting on a summary to land work it never read.
// The one write is CreatePullRequest, which only OPENS the epic integration
// pull request (epic/<id> into the default branch) for a person to merge.
//
// CI status is read the awkward way on purpose. "gh pr checks" needs the
// checks:read scope, which GitHub only grants to Apps — a fine-grained PAT
// gets a 403 no matter how it is configured. The combined statuses endpoint
// does work for the external reporters (Snyk), and GitHub
// Actions is read separately through "gh run list". The two are merged
// pessimistically: any failure is a failure, any pending is pending, and
// "no reporter has said anything yet" is UNKNOWN rather than green — a run
// must never be merged because nothing had started yet.
//
// gh output is decoded straight into private typed wire structs (prRecord,
// runRecord, combinedStatus); a record whose fields have the wrong JSON type
// is dropped rather than coerced — except a wrong-typed gh run whose headSha
// is the commit being asked about, which counts as pending (see actionsStatus).
package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// Bin is the binary this package shells out to.
const Bin = "gh"

// PRFields is the exact --json field list the "gh pr" lookups of
// PullRequestForBranch and Refresh request, in this order — its only two call
// sites. BranchMerged is separate: it requests its own narrower mergedFields. Changing the order or membership changes the argv
// this package's tests assert on. Every poll reads everything — the
// createdAt, author, commits, reviews and mergeCommit quality fields
// included — in the one call it already makes: no second gh call, no gh api,
// no GraphQL. actionsStatus is a separate "gh run list"
// lookup with its own hardcoded field list
// (headSha,status,conclusion,databaseId,workflowDatabaseId) and
// does not use PRFields.
const PRFields = "number,url,state,isDraft,mergeable,mergeStateStatus,reviewDecision,headRefOid,headRefName,createdAt,author,commits,reviews,mergeCommit"

// prRecord is the subset of one "gh pr" JSON object this package reads.
// Number is a pointer so an absent or null number is distinguishable from 0.
type prRecord struct {
	Number         *int64 `json:"number"`
	URL            string `json:"url"`
	State          string `json:"state"`
	HeadRefOid     string `json:"headRefOid"`
	ReviewDecision string `json:"reviewDecision"`
	IsDraft        bool   `json:"isDraft"`
	// CreatedAt is RFC 3339, as gh prints it.
	CreatedAt string `json:"createdAt"`
	// Author is null for a deleted account.
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
	Commits []struct {
		Oid     string `json:"oid"`
		Authors []struct {
			Login string `json:"login"`
			Email string `json:"email"`
		} `json:"authors"`
	} `json:"commits"`
	Reviews []struct {
		State string `json:"state"`
	} `json:"reviews"`
	// MergeCommit is null while the pull request is open.
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
}

// runRecord is one element of "gh run list" output.
type runRecord struct {
	HeadSha            string `json:"headSha"`
	Status             string `json:"status"`
	Conclusion         string `json:"conclusion"`
	DatabaseID         int64  `json:"databaseId"`
	WorkflowDatabaseID int64  `json:"workflowDatabaseId"`
}

// combinedStatus is the commit-statuses endpoint payload.
type combinedStatus struct {
	State    string            `json:"state"`
	Statuses []json.RawMessage `json:"statuses"`
}

// Client is the two operations the scheduler needs from GitHub.
//
// THE SIGNATURES CARRY NO ERROR, AND THAT IS DELIBERATE. Every method on the
// concrete CLI swallows a failing gh call and degrades — to nil, to an empty
// slice, to model.CiUnknown — rather than propagating it. Adding a Go error
// return here would let a caller treat a swallowed gh failure as an
// exceptional path instead of the pessimistic "unknown" verdict it is meant
// to be, which would invert the whole point of this package: a CI verdict
// must never read green because the call to ask about it failed.
//
// That same contract is why a pull-request record with no usable "number"
// answers "no pull request" (nil) rather than a fabricated one: the
// raise-point rule's refusal, for a signature that carries no error, is this
// package's own absence sentinel — nil is exactly the pessimistic answer
// this contract already requires elsewhere.
type Client interface {
	// PullRequestForBranch returns the most recent pull request whose head
	// is branch, open or not, or nil. nil is the whole of the negative
	// answer: it means there is no such pull request OR that the record
	// found carries no usable number, per the refusal described above — a
	// caller cannot distinguish the two and must not need to.
	PullRequestForBranch(branch string) *model.PullRequest
	// Refresh re-reads a known pull request and attaches a merged CI
	// verdict, when the PR is still open.
	Refresh(pr model.PullRequest, branch string) model.PullRequest
	// CreatePullRequest opens a pull request from head into base and returns
	// it. Unlike the reads it carries an error: a create that failed must
	// never read as a pull request that exists.
	CreatePullRequest(head, base, title, body string) (*model.PullRequest, error)
	// CIState reports the pessimistic merge of the commit-status and Actions
	// verdicts for headSHA; model.CiUnknown when nothing can be read.
	CIState(headSHA, branch string) model.CiState
	// WorkflowRunsForSHA returns every Actions run whose head commit is
	// exactly headSHA. ok is false when the runs could not be read (gh
	// failure, bad output, or a headSHA that is not a commit id): the caller
	// must fail closed and retry, never mistake an outage for "no runs".
	WorkflowRunsForSHA(headSHA string) (runs []WorkflowRun, ok bool)
	// WorkflowRunsForBranch returns up to limit Actions runs whose head branch
	// is exactly branch, newest first. ok is false when branch is empty, limit
	// is not positive, or the runs could not be read; the caller must fail
	// closed.
	WorkflowRunsForBranch(branch string, limit int) (runs []WorkflowRun, ok bool)
	// PullRequestsForBase lists up to limit pull requests into base in state
	// ("open", "closed", "merged" or "all"). ok is false when the list could
	// not be read; the caller must fail closed.
	PullRequestsForBase(base, state string, limit int) (prs []PullRequestRef, ok bool)
}

var (
	_ Client = (*CLI)(nil)
	_ Client = (*Fake)(nil)
)

// CLI is the real Client: it shells out to gh through a process.Runner.
type CLI struct {
	runner process.Runner
	cwd    string
}

// NewCLI builds a CLI. A nil runner means process.Default.
func NewCLI(runner process.Runner, cwd string) *CLI {
	if runner == nil {
		runner = process.Default
	}
	return &CLI{runner: runner, cwd: cwd}
}

// PullRequestForBranch runs:
//
//	gh pr list --head <branch> --state all --limit 1 --json <PRFields>
//
// and returns the most recent pull request whose head is branch, open or
// not. nil means either that gh returned no records at all, or that the one
// record it returned carries no usable pull-request number.
func (c *CLI) PullRequestForBranch(branch string) *model.PullRequest {
	records := c.jsonObjects([]string{
		"pr", "list",
		"--head", branch,
		"--state", "all",
		"--limit", "1",
		"--json", PRFields,
	})
	if len(records) == 0 {
		return nil
	}
	return toPullRequest(records[0])
}

// Refresh runs:
//
//	gh pr view <pr.Number> --json <PRFields>
//
// and re-reads pr. When gh returned nothing, pr itself is used as the
// current record. An unusable-numbered record takes the same path:
// toPullRequest answers nil for it rather than a PR numbered 0, and this keeps
// the pr it was given instead of dereferencing that nil. A pull request that is no
// longer open (merged or closed) needs NO CI lookup and is returned
// unchanged: a merged or closed PR's checks cannot change the scheduler's
// decision about it, so this deliberately skips the gh api call that
// CIState would otherwise make.
func (c *CLI) Refresh(pr model.PullRequest, branch string) model.PullRequest {
	records := c.jsonObjects([]string{
		"pr", "view", strconv.FormatInt(pr.Number, 10),
		"--json", PRFields,
	})
	current := pr
	if len(records) > 0 {
		if refreshed := toPullRequest(records[0]); refreshed != nil {
			current = *refreshed
		}
	}
	if current.State != model.PrOpen {
		return current
	}
	current.CI = c.CIState(current.HeadSHA, branch)
	return current
}

// CreatePullRequest runs:
//
//	gh pr create --head <head> --base <base> --title <title> --body <body>
//
// and then reads the new pull request back through PullRequestForBranch. A
// failed create, or one whose pull request cannot be read back, is an error.
func (c *CLI) CreatePullRequest(head, base, title, body string) (*model.PullRequest, error) {
	argv := []string{Bin, "pr", "create", "--head", head, "--base", base, "--title", title, "--body", body}
	if _, err := c.runner.Run(argv, process.Options{Cwd: c.cwd}); err != nil {
		return nil, err
	}
	pr := c.PullRequestForBranch(head)
	if pr == nil {
		return nil, fmt.Errorf("gh pr create %s -> %s succeeded but the pull request could not be read back", head, base)
	}
	return pr, nil
}

// REJECTED REFACTOR, recorded here because this is where it would be made:
// hoisting the isCommitSHA guard out of combinedStatus and into CIState
// below, so the subprocess is skipped and one validation point covers the
// value. It looks verdict-identical on the argument that actionsStatus
// matches a run by plain string equality and so could never match a non-hex
// value. THAT ARGUMENT IS FALSE: an injection-shaped headSHA must still let
// actionsStatus resolve its verdict — the guard is required to be
// verdict-NEUTRAL, not merely silent.
//
// A row asserts exactly that by calling CIState with a non-hex headSHA and
// requiring a real verdict; it goes red the moment the guard
// moves up. The guard stays in combinedStatus, the only source that puts
// headSHA on a command path.

// CIState reports the pessimistic merge of the two CI sources this package
// reads. An empty headSHA is model.CiUnknown outright — an empty head sha
// cannot be green, because there is nothing for either source to report on.
func (c *CLI) CIState(headSHA, branch string) model.CiState {
	if headSHA == "" {
		return model.CiUnknown
	}
	combined := c.combinedStatus(headSHA)
	actions, held := c.actionsStatus(headSHA, branch)
	merged := WorstCIState([]model.CiState{combined, actions})
	// A red verdict that comes only from Actions runs the forge holds for
	// approval (action_required, no job ran) is not a failure: nothing has
	// run, so the verdict is unknown, never red. A failing commit status or
	// a genuinely failed run still reads as failure.
	if merged == model.CiFailure && held && combined != model.CiFailure {
		return model.CiUnknown
	}
	return merged
}

// maxCommitSHALen is the longest git object id isCommitSHA accepts: a
// SHA-256 object id is 64 hex characters, and a SHA-1's 40 fits under the
// same ceiling, so one bound covers both hash functions.
const maxCommitSHALen = 64

// isCommitSHA reports whether s is shaped like a git object id: hex, and
// nothing else. It exists so a caller-supplied headSHA is validated before
// it can reach a command path — an unvalidated headSHA flowing into
// combinedStatus's API path is finding L4 of the security review on
// tevel-m9zu6.3; this guard is how that finding is closed. It is applied
// only in combinedStatus — actionsStatus never puts headSHA on its gh argv
// at all (it only compares headSHA as a plain string; see its own doc
// comment), so there is no command path there for this guard to reach, and
// hoisting it to their shared caller would break the verdict-neutrality
// documented on CIState.
// A string that fails this check is refused, never sanitized or
// escaped, because there is no safe rewrite of a value that was never
// supposed to be anything but a commit id.
//
// Bytes, not runes, ON PURPOSE - hex is ASCII, and a byte scan cannot be
// fooled by a multi-byte rune whose bytes look hex.
func isCommitSHA(s string) bool {
	if s == "" || len(s) > maxCommitSHALen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// combinedStatus reads the commit-statuses endpoint: the external CI
// reporters a fine-grained PAT CAN read.
//
// The path is built with headSHA interpolated and {owner}/{repo} left as
// LITERAL braces for gh itself to expand. Building this with fmt.Sprintf's %s (or concatenation)
// keeps those braces literal; a Go text/template would try to resolve them
// as its own placeholders and must not be used here.
func (c *CLI) combinedStatus(headSHA string) model.CiState {
	// Same shape as the empty-headSHA refusal already in CIState: a head
	// sha that cannot name a commit has nothing to report on, so
	// CiUnknown. WorstCIState discards CiUnknown before merging, so this
	// stays verdict-neutral whenever actionsStatus yields a known state —
	// but when actionsStatus is ALSO CiUnknown (e.g. no run matches
	// headSHA), combinedStatus's value is the verdict, and refusing here
	// then means the guard is what turns that verdict CiUnknown rather
	// than leaving whatever actionsStatus produced. That is the
	// package's pessimistic direction on purpose: it can turn a real
	// verdict unknown, never green. Refusing HERE and not in CIState is
	// what keeps that damage to the one source that has a command path;
	// CIState's doc comment records the refutation of the hoist.
	// It closes finding L4 of the security review on tevel-m9zu6.3: the
	// value is interpolated into the MIDDLE of an API path, where a "/"
	// or "?" would change the endpoint. A leading hyphen was never the
	// risk here, since the path always begins with the literal "repos/".
	//
	// This guard is DELIBERATE and
	// UNREACHABLE in practice with real data (headSHA normally
	// comes from gh's own JSON, and CIState's only non-test caller is
	// Refresh in this package — nothing outside internal/github calls
	// either yet). It is not unreachable by
	// construction, though: model.PullRequest.HeadSHA can also be
	// populated from a run.pr_state worker-event payload (see
	// internal/model/wrapper.go), i.e. agent-supplied text
	// rather than something gh minted — which is exactly why this guard
	// earns its keep and should not be read as dead code to delete once
	// Refresh is wired to folded state.
	if !isCommitSHA(headSHA) {
		return model.CiUnknown
	}
	body := c.api(fmt.Sprintf("repos/{owner}/{repo}/commits/%s/status", headSHA))
	if body == nil {
		return model.CiUnknown
	}
	var payload combinedStatus
	if err := json.Unmarshal(body, &payload); err != nil {
		return model.CiUnknown
	}
	// No statuses (absent, null or empty) is the guard that stops a PR
	// merging before CI has even started: no reporter having said anything
	// yet is UNKNOWN, never green.
	if len(payload.Statuses) == 0 {
		return model.CiUnknown
	}
	switch payload.State {
	case "success":
		return model.CiSuccess
	case "pending":
		return model.CiPending
	case "failure", "error":
		return model.CiFailure
	default:
		return model.CiUnknown
	}
}

// actionsStatus reads GitHub Actions runs for branch via:
//
//	gh run list --limit 400 --json headSha,status,conclusion,databaseId,workflowDatabaseId
//
// and keeps only the runs whose headSha matches headSHA — runs for other
// commits are ignored entirely, not merged into the verdict. The limit is 100
// because a dozen pull_request workflows dual-run per push, so a smaller page
// covers barely two pushes.
//
// Each workflow is judged by its newest run for this commit: among the runs
// sharing a workflowDatabaseId only the one with the highest databaseId counts,
// so a run cancelled by a concurrency group and superseded by a newer run of
// the same workflow no longer turns the verdict red. The kept run maps as
// follows: not completed is pending; success, skipped and neutral are success;
// anything else (cancelled, action_required, startup_failure, a null
// conclusion) is failure — except that CIState reads a verdict made red only
// by action_required runs (held for approval, no job ran) as unknown. A run with no workflowDatabaseId (absent, null or 0)
// cannot be attributed to a workflow, so it is never collapsed into another —
// it is judged on its own.
//
// A run that fails typed decoding (including wrong-typed ids) is not silently
// skipped: if its headSha can still be read and equals headSHA, a run for this
// commit exists but cannot be judged, so it counts as pending (never green,
// per the package's pessimistic merge). One for another commit, or with no
// readable headSha, is ignored.
//
// held is true when the verdict is failure and every failing run is an
// action_required run (held for approval, no job ran): nothing has failed.
func (c *CLI) actionsStatus(headSHA, _ string) (verdict model.CiState, held bool) {
	runs := c.jsonObjects([]string{
		"run", "list",
		"--limit", "400",
		"--json", "headSha,status,conclusion,databaseId,workflowDatabaseId",
	})
	states := []model.CiState{}
	failed, heldRuns := 0, 0
	judge := func(run runRecord) {
		st := runState(run)
		states = append(states, st)
		if st == model.CiFailure {
			failed++
			if run.Conclusion == "action_required" {
				heldRuns++
			}
		}
	}
	newest := map[int64]runRecord{}
	for _, raw := range runs {
		var run runRecord
		if err := json.Unmarshal(raw, &run); err != nil {
			var head struct {
				HeadSha string `json:"headSha"`
			}
			if json.Unmarshal(raw, &head) == nil && head.HeadSha == headSHA {
				states = append(states, model.CiPending)
			}
			continue
		}
		if run.HeadSha != headSHA {
			continue
		}
		if run.WorkflowDatabaseID == 0 {
			judge(run)
			continue
		}
		if prev, ok := newest[run.WorkflowDatabaseID]; !ok || run.DatabaseID > prev.DatabaseID {
			newest[run.WorkflowDatabaseID] = run
		}
	}
	for _, run := range newest {
		judge(run)
	}
	if len(states) == 0 {
		return model.CiUnknown, false
	}
	return WorstCIState(states), heldRuns > 0 && heldRuns == failed
}

// runState maps one Actions run onto a CiState: not completed is pending,
// success/skipped/neutral is success, and any other conclusion is failure.
func runState(run runRecord) model.CiState {
	if run.Status != "completed" {
		return model.CiPending
	}
	switch run.Conclusion {
	case "success", "skipped", "neutral":
		return model.CiSuccess
	default:
		return model.CiFailure
	}
}

// toPullRequest builds a model.PullRequest out of one gh record.
//
// It starts from model.NewPullRequest so the enum fields carry the defaults
// (state open, ci unknown). It answers nil when the record does not decode or
// carries no "number" (absent or null): a fabricated PR numbered 0 is not a
// value any caller can safely act on. A wrong-typed field drops the record.
func toPullRequest(raw json.RawMessage) *model.PullRequest {
	var rec prRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Number == nil {
		return nil
	}
	pr := model.NewPullRequest(*rec.Number)
	pr.URL = rec.URL
	pr.State = prStateFromRaw(rec.State)
	pr.HeadSHA = rec.HeadRefOid
	pr.ReviewDecision = rec.ReviewDecision
	pr.IsDraft = rec.IsDraft
	if created, err := time.Parse(time.RFC3339, rec.CreatedAt); err == nil {
		pr.CreatedAt = created
	}
	pr.Commits = int64(len(rec.Commits))
	pr.ForeignCommits = foreignCommits(rec)
	for _, review := range rec.Reviews {
		if review.State == "CHANGES_REQUESTED" {
			pr.ChangesRequested++
		}
	}
	// The merge commit, never headRefOid, and only once merged: gh prints
	// mergeCommit null while the pull request is open.
	if pr.State == model.PrMerged && rec.MergeCommit != nil {
		pr.MergeSHA = rec.MergeCommit.Oid
	}
	return &pr
}

// foreignCommits counts the commits on rec none of whose authors is the pull
// request's own author. A commit whose authors carry no login at all (an
// unlinked email) is not counted, and neither is anything when the pull
// request has no author login to compare against.
func foreignCommits(rec prRecord) int64 {
	if rec.Author == nil || rec.Author.Login == "" {
		return 0
	}
	var foreign int64
	for _, commit := range rec.Commits {
		hasLogin, own := false, false
		for _, author := range commit.Authors {
			if author.Login == "" {
				continue
			}
			hasLogin = true
			if author.Login == rec.Author.Login {
				own = true
			}
		}
		if hasLogin && !own {
			foreign++
		}
	}
	return foreign
}

// prStateFromRaw maps gh's state onto model.PrState: anything that is not
// exactly one of open/merged/closed (case-insensitively), including an
// absent state, reads as open.
func prStateFromRaw(s string) model.PrState {
	switch strings.ToLower(s) {
	case "open":
		return model.PrOpen
	case "merged":
		return model.PrMerged
	case "closed":
		return model.PrClosed
	default:
		return model.PrOpen
	}
}

// firstByte returns the first non-space byte of b, or 0 when there is none.
func firstByte(b []byte) byte {
	t := bytes.TrimSpace(b)
	if len(t) == 0 {
		return 0
	}
	return t[0]
}

// jsonObjects runs `gh <args...>` and returns its stdout as raw JSON objects.
//
// A failing gh call, empty stdout, invalid JSON or trailing data degrades to
// no records rather than an error (see Client's doc comment). A top-level
// object is one record; a top-level array yields its object elements. A bare
// scalar degrades to no records.
func (c *CLI) jsonObjects(args []string) []json.RawMessage {
	argv := append([]string{Bin}, args...)
	result, err := c.runner.Run(argv, process.Options{Cwd: c.cwd})
	if err != nil {
		return []json.RawMessage{}
	}
	stdout := strings.TrimSpace(result.Stdout)
	if stdout == "" {
		return []json.RawMessage{}
	}
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		return []json.RawMessage{}
	}
	switch firstByte(raw) {
	case '{':
		return []json.RawMessage{raw}
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return []json.RawMessage{}
		}
		out := []json.RawMessage{}
		for _, item := range items {
			if firstByte(item) == '{' {
				out = append(out, item)
			}
		}
		return out
	default:
		return []json.RawMessage{}
	}
}

// api runs `gh api <path>` and returns its stdout bytes, or nil when the
// call fails. Decoding is the caller's job.
func (c *CLI) api(path string) []byte {
	result, err := c.runner.Run([]string{Bin, "api", path}, process.Options{Cwd: c.cwd})
	if err != nil {
		return nil
	}
	return []byte(result.Stdout)
}

// WorstCIState merges CI verdicts pessimistically: all-unknown stays
// unknown, any failure beats everything, any pending beats a bare success,
// and only when nothing known disagrees does it come back success.
//
// Exported so PRs
// .4/.6 reuse it directly rather than reimplementing the merge.
func WorstCIState(states []model.CiState) model.CiState {
	known := make([]model.CiState, 0, len(states))
	for _, s := range states {
		if s != model.CiUnknown {
			known = append(known, s)
		}
	}
	if len(known) == 0 {
		return model.CiUnknown
	}
	for _, s := range known {
		if s == model.CiFailure {
			return model.CiFailure
		}
	}
	for _, s := range known {
		if s == model.CiPending {
			return model.CiPending
		}
	}
	return model.CiSuccess
}

// WorkflowRun is one GitHub Actions run as "gh run list" reports it.
type WorkflowRun struct {
	DatabaseID   int64
	WorkflowName string
	HeadSHA      string
	HeadBranch   string
	Event        string
	Status       string
	Conclusion   string
	RunAttempt   int
	URL          string
	// CreatedAt and UpdatedAt are zero when the forge reported nothing parseable.
	CreatedAt time.Time
	UpdatedAt time.Time
}

// PullRequestRef is one pull request as PullRequestsForBase reports it:
// enough to match an epic integration or release pull request.
type PullRequestRef struct {
	Number      int64
	URL         string
	State       model.PrState
	HeadRefName string
	BaseRefName string
	HeadSHA     string
	// MergeSHA is the merge commit, empty until the pull request is merged.
	MergeSHA string
	Title    string
	Labels   []string
	// CreatedAt and MergedAt are zero when gh printed nothing parseable.
	CreatedAt time.Time
	MergedAt  time.Time
}

// runListFields is the --json field list WorkflowRunsForSHA requests.
const runListFields = "databaseId,workflowName,headSha,headBranch,event,status,conclusion,url,createdAt"

// baseListFields is the --json field list PullRequestsForBase requests.
const baseListFields = "number,url,state,headRefName,baseRefName,headRefOid,mergeCommit,title,labels,createdAt,mergedAt"

// workflowRunWire is the wire form of one "gh run list" element read by
// WorkflowRunsForSHA.
type workflowRunWire struct {
	DatabaseID   int64  `json:"databaseId"`
	WorkflowName string `json:"workflowName"`
	HeadSha      string `json:"headSha"`
	HeadBranch   string `json:"headBranch"`
	Event        string `json:"event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	URL          string `json:"url"`
	CreatedAt    string `json:"createdAt"`
}

// pullRefWire is the wire form of one "gh pr list" element read by
// PullRequestsForBase.
type pullRefWire struct {
	Number      *int64 `json:"number"`
	URL         string `json:"url"`
	State       string `json:"state"`
	HeadRefName string `json:"headRefName"`
	BaseRefName string `json:"baseRefName"`
	HeadRefOid  string `json:"headRefOid"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	Title  string `json:"title"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	CreatedAt string `json:"createdAt"`
	MergedAt  string `json:"mergedAt"`
}

// WorkflowRunsForSHA runs:
//
//	gh run list --limit 400 --json <runListFields>
//
// (the same --limit as actionsStatus, so runs are not paged out on a busy
// repository) and keeps the runs whose headSha is exactly headSHA. Unlike
// the other reads it does NOT degrade to "no records": ok is false when
// headSHA is not a commit id, gh fails, or the output is not exactly one JSON
// array of well-typed run objects, so the caller can tell an outage from a
// commit that genuinely has no runs.
func (c *CLI) WorkflowRunsForSHA(headSHA string) ([]WorkflowRun, bool) {
	if !isCommitSHA(headSHA) {
		return nil, false
	}
	var wire []workflowRunWire
	if !c.strictList([]string{"run", "list", "--limit", "400", "--json", runListFields}, &wire) {
		return nil, false
	}
	runs := []WorkflowRun{}
	for _, w := range wire {
		if w.HeadSha != headSHA {
			continue
		}
		runs = append(runs, decodeWorkflowRun(w))
	}
	return runs, true
}

// WorkflowRunsForBranch runs:
//
//	gh run list --branch <branch> --limit <limit> --json <runListFields>
//
// and keeps the runs whose headBranch is exactly branch, up to limit. ok is
// false when branch is empty, limit is not positive, gh fails, or the output
// is not exactly one JSON array of well-typed run objects.
func (c *CLI) WorkflowRunsForBranch(branch string, limit int) ([]WorkflowRun, bool) {
	if branch == "" || limit <= 0 {
		return nil, false
	}
	var wire []workflowRunWire
	if !c.strictList([]string{"run", "list", "--branch", branch, "--limit", strconv.Itoa(limit), "--json", runListFields}, &wire) {
		return nil, false
	}
	runs := []WorkflowRun{}
	for _, w := range wire {
		if w.HeadBranch != branch {
			continue
		}
		if len(runs) >= limit {
			break
		}
		runs = append(runs, decodeWorkflowRun(w))
	}
	return runs, true
}

func decodeWorkflowRun(w workflowRunWire) WorkflowRun {
	created, _ := time.Parse(time.RFC3339, w.CreatedAt)
	return WorkflowRun{
		DatabaseID: w.DatabaseID, WorkflowName: w.WorkflowName, HeadSHA: w.HeadSha,
		HeadBranch: w.HeadBranch, Event: w.Event, Status: w.Status,
		Conclusion: w.Conclusion, URL: w.URL, CreatedAt: created,
	}
}

// PullRequestsForBase runs:
//
//	gh pr list --base <base> --state <state> --limit <limit> --json <baseListFields>
//
// and returns the pull requests it lists. ok is false when base or state is
// empty, limit is not positive, gh fails, or the output is not exactly one
// JSON array of well-typed objects each with a usable number.
func (c *CLI) PullRequestsForBase(base, state string, limit int) ([]PullRequestRef, bool) {
	if base == "" || state == "" || limit <= 0 {
		return nil, false
	}
	var wire []pullRefWire
	argv := []string{
		"pr", "list",
		"--base", base,
		"--state", state,
		"--limit", strconv.Itoa(limit),
		"--json", baseListFields,
	}
	if !c.strictList(argv, &wire) {
		return nil, false
	}
	prs := make([]PullRequestRef, 0, len(wire))
	for _, w := range wire {
		if w.Number == nil {
			return nil, false
		}
		ref := PullRequestRef{
			Number: *w.Number, URL: w.URL, State: prStateFromRaw(w.State),
			HeadRefName: w.HeadRefName, BaseRefName: w.BaseRefName, HeadSHA: w.HeadRefOid,
			Title: w.Title,
		}
		if ref.State == model.PrMerged && w.MergeCommit != nil {
			ref.MergeSHA = w.MergeCommit.Oid
		}
		for _, label := range w.Labels {
			ref.Labels = append(ref.Labels, label.Name)
		}
		ref.CreatedAt, _ = time.Parse(time.RFC3339, w.CreatedAt)
		ref.MergedAt, _ = time.Parse(time.RFC3339, w.MergedAt)
		prs = append(prs, ref)
	}
	return prs, true
}

// strictList runs `gh <args...>` and decodes its stdout, which must be
// exactly one JSON array, into out. It reports false on a runner error, a
// non-zero exit, empty or malformed output, trailing data, or a wrong-typed
// element — never a partial result.
func (c *CLI) strictList(args []string, out any) bool {
	argv := append([]string{Bin}, args...)
	result, err := c.runner.Run(argv, process.Options{Cwd: c.cwd, NoCheck: true})
	if err != nil || !result.OK() {
		return false
	}
	stdout := strings.TrimSpace(result.Stdout)
	if firstByte([]byte(stdout)) != '[' {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(out); err != nil {
		return false
	}
	_, err = dec.Token()
	return errors.Is(err, io.EOF)
}
