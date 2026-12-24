package hubforge

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// ruleWire is one entry of GET /repos/{owner}/{repo}/rules/branches/{branch}:
// a rule GitHub applies to the branch and the ruleset it comes from.
type ruleWire struct {
	Type          string `json:"type"`
	RulesetID     int64  `json:"ruleset_id"`
	RulesetSource string `json:"ruleset_source"`
	Parameters    struct {
		RequiredApprovingReviewCount   int  `json:"required_approving_review_count"`
		RequireCodeOwnerReview         bool `json:"require_code_owner_review"`
		RequireLastPushApproval        bool `json:"require_last_push_approval"`
		RequiredReviewThreadResolution bool `json:"required_review_thread_resolution"`
		RequiredStatusChecks           []struct {
			Context string `json:"context"`
		} `json:"required_status_checks"`
		RequiredDeploymentEnvironments []string `json:"required_deployment_environments"`
	} `json:"parameters"`
}

type checkRunWire struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type approvalWire struct {
	User     userWire `json:"user"`
	State    string   `json:"state"`
	CommitID string   `json:"commit_id"`
}

// MergeBlockers names, one line each, what GitHub reports as unmet for
// merging pr into its base, read with the hub's own credential: every
// ruleset rule on the base branch (GET /rules/branches/{base}) whose
// requirement the pull request does not meet, judged from its reviews,
// check runs and commit statuses at pr.HeadSHA. A requirement the hub cannot
// read (code-owner review, review thread resolution, deployments, merge
// queue, signatures and every other rule type that can block a merge; see
// mergeIrrelevantRules) is named as such. An empty answer means every
// applicable ruleset rule was judged met, so none explains a "blocked"
// mergeable_state (classic branch protection, which an App needs
// Administration access to read, is not consulted). A read failure is an
// error; the caller keeps its refusal either way.
func (c *Client) MergeBlockers(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) ([]string, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	if err := checkNumber(pr.Number); err != nil {
		return nil, err
	}
	if err := checkBranch(pr.BaseRef); err != nil {
		return nil, err
	}
	rules, err := listInto[ruleWire](c, ctx, c.endpoint(c.repoPath(ref, "/rules/branches/"+escapeBranch(pr.BaseRef)), url.Values{"per_page": {strconv.Itoa(perPage)}}), 10)
	if err != nil {
		return nil, err
	}
	var out []string
	var errs []error
	for _, r := range rules {
		src := "ruleset " + strconv.FormatInt(r.RulesetID, 10)
		if r.RulesetSource != "" {
			src += " (" + scrubText(r.RulesetSource) + ")"
		}
		switch r.Type {
		case "pull_request":
			lines, err := c.reviewBlockers(ctx, ref, pr, r, src)
			out = append(out, lines...)
			errs = append(errs, err)
		case "required_status_checks":
			lines, err := c.checkBlockers(ctx, ref, pr.HeadSHA, r, src)
			out = append(out, lines...)
			errs = append(errs, err)
		case "required_deployments":
			out = append(out, fmt.Sprintf("%s requires successful deployments to %s (not checked by the hub)", src, scrubText(strings.Join(r.Parameters.RequiredDeploymentEnvironments, ", "))))
		case "merge_queue":
			out = append(out, src+" requires merging through the merge queue")
		case "required_signatures":
			out = append(out, src+" requires signed commits (not checked by the hub)")
		case "update":
			out = append(out, src+" restricts updates of the branch to bypass actors (not checked by the hub)")
		default:
			if !mergeIrrelevantRules[r.Type] {
				out = append(out, fmt.Sprintf("%s has a %q rule (not checked by the hub)", src, scrubText(r.Type)))
			}
		}
	}
	return out, errors.Join(errs...)
}

// mergeIrrelevantRules are the ruleset rule types that cannot block merging
// an existing pull request into its base: creation and the name patterns
// govern refs being created, deletion governs removing the base, a merge
// into the base is never a force push (non_fast_forward), linear history
// refuses only a merge-commit merge at merge time rather than making the pull
// request "blocked", and copilot_code_review only requests a review. Every
// other type, including ones GitHub adds later, is named as unchecked, so an
// empty MergeBlockers answer means every rule that applies was judged met.
var mergeIrrelevantRules = map[string]bool{
	"creation":                true,
	"deletion":                true,
	"non_fast_forward":        true,
	"required_linear_history": true,
	"branch_name_pattern":     true,
	"tag_name_pattern":        true,
	"copilot_code_review":     true,
}

// reviewBlockers judges a pull_request rule against the pull request's
// reviews: each reviewer's latest APPROVED or CHANGES_REQUESTED standing
// counts, and with require_last_push_approval only approvals of the head.
func (c *Client) reviewBlockers(ctx context.Context, ref repoRef, pr supervisorforge.PRSummary, r ruleWire, src string) ([]string, error) {
	var out []string
	p := r.Parameters
	if p.RequireCodeOwnerReview {
		out = append(out, src+" requires a code-owner approval (not checked by the hub)")
	}
	if p.RequiredReviewThreadResolution {
		out = append(out, src+" requires every review thread resolved (not checked by the hub)")
	}
	if p.RequiredApprovingReviewCount <= 0 {
		return out, nil
	}
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	reviews, err := listInto[approvalWire](c, ctx, c.endpoint(c.repoPath(ref, "/pulls/"+strconv.Itoa(pr.Number)+"/reviews"), q), 10)
	if err != nil {
		return out, err
	}
	latest := map[string]approvalWire{}
	for _, rv := range reviews {
		switch rv.State {
		case "APPROVED", "CHANGES_REQUESTED":
			latest[loginKey(rv.User.Login)] = rv
		case "DISMISSED":
			delete(latest, loginKey(rv.User.Login))
		}
	}
	approvals, changes := 0, 0
	for _, rv := range latest {
		switch {
		case rv.State == "CHANGES_REQUESTED":
			changes++
		case p.RequireLastPushApproval && !strings.EqualFold(rv.CommitID, pr.HeadSHA):
		default:
			approvals++
		}
	}
	if approvals < p.RequiredApprovingReviewCount {
		of := ""
		if p.RequireLastPushApproval {
			of = " of the latest push"
		}
		out = append(out, fmt.Sprintf("%s requires %d approving review(s)%s; the pull request has %d", src, p.RequiredApprovingReviewCount, of, approvals))
	}
	if changes > 0 {
		out = append(out, fmt.Sprintf("%s: %d reviewer(s) request changes", src, changes))
	}
	return out, nil
}

// checkBlockers judges a required_status_checks rule against the newest check
// run of each name and the commit statuses at sha.
func (c *Client) checkBlockers(ctx context.Context, ref repoRef, sha string, r ruleWire, src string) ([]string, error) {
	if !isHexSHA(sha) {
		return []string{src + " requires status checks, but the head commit is unknown"}, nil
	}
	short := sha[:min(len(sha), 7)]
	q := url.Values{"per_page": {strconv.Itoa(perPage)}}
	var runs []checkRunWire
	runsErr := c.pages(ctx, c.endpoint(c.repoPath(ref, "/commits/"+sha+"/check-runs"), q), 10, func(body []byte) error {
		var page struct {
			CheckRuns []checkRunWire `json:"check_runs"`
		}
		if err := decode(body, &page); err != nil {
			return err
		}
		runs = append(runs, page.CheckRuns...)
		return nil
	})
	combined, statusErr := c.combinedStatus(ctx, ref, sha)
	if runsErr != nil && statusErr != nil {
		return nil, errors.Join(runsErr, statusErr)
	}
	newest := map[string]checkRunWire{}
	for _, cr := range runs {
		if prev, ok := newest[cr.Name]; !ok || cr.ID > prev.ID {
			newest[cr.Name] = cr
		}
	}
	statuses := map[string]string{}
	for _, s := range combined.Statuses {
		statuses[s.Context] = s.State
	}
	var out []string
	for _, rc := range r.Parameters.RequiredStatusChecks {
		name := scrubText(rc.Context)
		if cr, ok := newest[rc.Context]; ok {
			switch runState(cr.Status, cr.Conclusion) {
			case "SUCCESS":
				continue
			case "FAILURE":
				out = append(out, fmt.Sprintf("%s: required check %q concluded %s on %s", src, name, scrubText(cr.Conclusion), short))
			default:
				out = append(out, fmt.Sprintf("%s: required check %q is %s on %s", src, name, scrubText(cmp.Or(cr.Conclusion, cr.Status)), short))
			}
			continue
		}
		if st, ok := statuses[rc.Context]; ok {
			if statusVerdict(st) != "SUCCESS" {
				out = append(out, fmt.Sprintf("%s: required status %q is %s on %s", src, name, scrubText(st), short))
			}
			continue
		}
		if runsErr != nil || statusErr != nil {
			out = append(out, fmt.Sprintf("%s: required check %q could not be read on %s", src, name, short))
			continue
		}
		out = append(out, fmt.Sprintf("%s: required check %q has not reported on %s", src, name, short))
	}
	return out, errors.Join(runsErr, statusErr)
}

// MergeBlockers is Client.MergeBlockers (hubserver.MergeBlockerExplainer).
func (a *PullRequestsAdapter) MergeBlockers(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) ([]string, error) {
	return a.c.MergeBlockers(ctx, repo, pr)
}
