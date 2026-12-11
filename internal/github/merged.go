package github

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/tehomio/lotan/internal/process"
)

// mergedFields is the --json field list BranchMerged requests.
const mergedFields = "number,headRefOid,baseRefName"

// BranchMerged reports whether branch has a merged pull request into main or
// an epic/* integration branch whose head commit is exactly tip (a full SHA).
//
// It is a standalone function, not a Client method: Client's signatures carry
// no error by design (see Client), and BranchMerged exists precisely because a
// caller must tell "not merged" from "could not read". The result is:
//
//   - (true, nil) only when gh lists at least one merged PR whose headRefOid
//     equals tip;
//   - (false, nil) when gh answers and no merged PR's head equals tip — no PR
//     at all, a reused branch name, or a branch advanced after its merge;
//   - (false, err) for every failure to read: an origin that is not a
//     github.com repository (no gh call is made), a runner error or non-zero
//     exit, empty stdout, invalid JSON, a non-array top level or trailing data.
//
// A nil runner means process.Default. The repository is resolved from
// `git -C cwd remote get-url origin`, and gh runs with Cwd cwd.
func BranchMerged(runner process.Runner, cwd, branch, tip string) (bool, error) {
	if runner == nil {
		runner = process.Default
	}
	if branch == "" || tip == "" {
		return false, errors.New("github: BranchMerged needs a branch and a tip commit")
	}

	repo, err := originRepo(runner, cwd)
	if err != nil {
		return false, err
	}

	argv := []string{
		Bin, "pr", "list",
		"--repo", repo,
		"--head", branch,
		"--state", "merged",
		"--json", mergedFields,
	}
	result, err := runner.Run(argv, process.Options{Cwd: cwd, NoCheck: true})
	if err != nil {
		return false, fmt.Errorf("github: listing merged PRs of %s: %w", branch, err)
	}
	if !result.OK() {
		return false, fmt.Errorf("github: listing merged PRs of %s: %s", branch, result.Describe())
	}
	records, err := decodeMergedRecords(branch, result.Stdout)
	if err != nil {
		return false, err
	}
	for _, rec := range records {
		if rec.HeadRefOid == tip && mergeTargetOK(rec.BaseRefName) {
			return true, nil
		}
	}
	return false, nil
}

// mergedRecord is the subset of one merged-PR JSON object BranchMerged reads.
type mergedRecord struct {
	HeadRefOid  string `json:"headRefOid"`
	BaseRefName string `json:"baseRefName"`
}

// mergeTargetOK reports whether a merged pull request into base counts as
// landing its head: the default branch or an epic integration branch. An
// empty base (gh printed none) is accepted as before.
func mergeTargetOK(base string) bool {
	return base == "" || base == "main" || strings.HasPrefix(base, "epic/")
}

// originRepo resolves the "<owner>/<name>" github.com repository of cwd's
// origin remote.
func originRepo(runner process.Runner, cwd string) (string, error) {
	originResult, err := runner.Run(
		[]string{"git", "-C", cwd, "remote", "get-url", "origin"},
		process.Options{NoCheck: true},
	)
	if err != nil {
		return "", fmt.Errorf("github: resolving origin of %s: %w", cwd, err)
	}
	if !originResult.OK() {
		return "", fmt.Errorf("github: resolving origin of %s: %s", cwd, originResult.Describe())
	}
	return repoFromOrigin(strings.TrimSpace(originResult.Stdout))
}

// decodeMergedRecords parses the stdout of the merged-PR listing for branch:
// exactly one JSON array and nothing after it.
func decodeMergedRecords(branch, stdout string) ([]mergedRecord, error) {
	stdout = strings.TrimSpace(stdout)
	if stdout == "" {
		return nil, fmt.Errorf("github: listing merged PRs of %s: empty output", branch)
	}

	dec := json.NewDecoder(strings.NewReader(stdout))
	var top json.RawMessage
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("github: listing merged PRs of %s: invalid JSON: %w", branch, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("github: listing merged PRs of %s: trailing data after JSON", branch)
	}
	if firstByte(top) != '[' {
		return nil, fmt.Errorf("github: listing merged PRs of %s: output is not a JSON array", branch)
	}
	var records []mergedRecord
	if err := json.Unmarshal(top, &records); err != nil {
		return nil, fmt.Errorf("github: listing merged PRs of %s: malformed records: %w", branch, err)
	}
	return records, nil
}

// repoFromOrigin parses a github.com remote URL into "<owner>/<name>". It
// accepts https://github.com/o/n[.git], ssh://git@github.com/o/n[.git] and
// the scp-like git@github.com:o/n[.git]; anything else is an error.
func repoFromOrigin(origin string) (string, error) {
	var path string
	var ok bool
	if strings.Contains(origin, "://") {
		path, ok = pathFromURLOrigin(origin)
	} else {
		path, ok = pathFromSCPOrigin(origin)
	}
	if !ok {
		return "", fmt.Errorf("github: origin %q is not a github.com repository", origin)
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	owner, name, ok := strings.Cut(path, "/")
	if !ok || !repoSegment(owner) || !repoSegment(name) {
		return "", fmt.Errorf("github: origin %q is not an <owner>/<name> github.com repository", origin)
	}
	return owner + "/" + name, nil
}

// pathFromURLOrigin extracts the repository path of an https:// or ssh://
// github.com origin URL; ok is false for any other scheme, host or a URL
// carrying a query or fragment.
func pathFromURLOrigin(origin string) (string, bool) {
	u, err := url.Parse(origin)
	if err != nil {
		return "", false
	}
	if (u.Scheme != "https" && u.Scheme != "ssh") || !strings.EqualFold(u.Hostname(), "github.com") ||
		u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return strings.TrimPrefix(u.Path, "/"), true
}

// pathFromSCPOrigin extracts the repository path of a scp-like
// [user@]github.com:path origin; ok is false for any other host.
func pathFromSCPOrigin(origin string) (string, bool) {
	hostPart, rest, ok := strings.Cut(origin, ":")
	if !ok {
		return "", false
	}
	host := hostPart
	if at := strings.LastIndex(hostPart, "@"); at >= 0 {
		host = hostPart[at+1:]
	}
	if !strings.EqualFold(host, "github.com") {
		return "", false
	}
	return rest, true
}

// repoSegment reports whether s is a plausible owner or repository name:
// non-empty, not "." or "..", and only letters, digits, '.', '_' and '-'.
func repoSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}
