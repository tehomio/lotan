package trackerbridge

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
)

// GitHubRefPrefix prefixes the external_ref of an imported GitHub issue:
// issue 42 becomes "gh-42".
const GitHubRefPrefix = "gh-"

// DefaultGitHubLimit is how many issues a list import reads unless the
// caller says otherwise.
const DefaultGitHubLimit = 100

// issueFields is the gh --json field list both issue queries request.
const issueFields = "number,title,body,labels,url"

// GitHubImporter reads GitHub (or GitHub Enterprise Server) issues with gh.
type GitHubImporter struct {
	// Runner runs gh; nil means process.Default.
	Runner process.Runner
	// Dir is the working directory gh resolves the repository from.
	Dir string
	// Repo is an optional [HOST/]OWNER/REPO naming the repository instead of
	// the one Dir's git remote names.
	Repo string
	// Host is [forge] host: the GitHub Enterprise Server host a Repo without
	// its own host belongs to. Empty leaves the repository's host to gh.
	Host string
}

// repoArgs is the -R selection, or nothing when gh should read the remote.
func (g GitHubImporter) repoArgs() []string {
	repo := strings.TrimSpace(g.Repo)
	if repo == "" {
		return nil
	}
	if g.Host != "" && strings.Count(repo, "/") == 1 {
		repo = g.Host + "/" + repo
	}
	return []string{"--repo=" + repo}
}

type ghIssue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (i ghIssue) ticket() Ticket {
	t := Ticket{Ref: GitHubRefPrefix + strconv.Itoa(i.Number), Title: i.Title, Description: i.Body, URL: i.URL}
	for _, label := range i.Labels {
		t.Labels = append(t.Labels, label.Name)
	}
	return t
}

func (g GitHubImporter) gh(args ...string) ([]byte, error) {
	runner := g.Runner
	if runner == nil {
		runner = process.Default
	}
	result, err := runner.Run(append([]string{github.Bin}, args...), process.Options{Cwd: g.Dir})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return nil, fmt.Errorf("gh %s: %s", args[0]+" "+args[1], failed.Result.Describe())
		}
		return nil, err
	}
	return []byte(result.Stdout), nil
}

// Issue reads issue number n.
func (g GitHubImporter) Issue(n int) (Ticket, error) {
	if n <= 0 {
		return Ticket{}, fmt.Errorf("issue number %d is not positive", n)
	}
	args := append([]string{"issue", "view", strconv.Itoa(n), "--json", issueFields}, g.repoArgs()...)
	out, err := g.gh(args...)
	if err != nil {
		return Ticket{}, err
	}
	var issue ghIssue
	if err := decodeJSON("gh issue view", out, &issue); err != nil {
		return Ticket{}, err
	}
	if issue.Number != n {
		return Ticket{}, fmt.Errorf("gh issue view %d returned issue %d", n, issue.Number)
	}
	return issue.ticket(), nil
}

// List reads the open issues carrying label (when non-empty) and matching
// search (a GitHub issue search query, when non-empty), at most limit of them
// (DefaultGitHubLimit when limit <= 0).
func (g GitHubImporter) List(label, search string, limit int) ([]Ticket, error) {
	if limit <= 0 {
		limit = DefaultGitHubLimit
	}
	args := []string{"issue", "list", "--json", issueFields, "--state=open", "--limit=" + strconv.Itoa(limit)}
	if label != "" {
		args = append(args, "--label="+label)
	}
	if search != "" {
		args = append(args, "--search="+search)
	}
	out, err := g.gh(append(args, g.repoArgs()...)...)
	if err != nil {
		return nil, err
	}
	var issues []ghIssue
	if err := decodeJSON("gh issue list", out, &issues); err != nil {
		return nil, err
	}
	tickets := make([]Ticket, 0, len(issues))
	for _, issue := range issues {
		tickets = append(tickets, issue.ticket())
	}
	return tickets, nil
}
