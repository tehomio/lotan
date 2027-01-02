// The GitHub and GitHub Enterprise Server adapter.
//
// The blank line below keeps this header out of package-doc position:
// forge.go owns this package's doc comment.

package forge

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
)

// GitHubType is the [forge] type GitHub serves.
const GitHubType = "github"

// ErrNoCommandLine is returned by the GitHub operations that need gh itself
// when the adapter was built from a bare client (FromClient).
var ErrNoCommandLine = errors.New("forge: this GitHub adapter has no gh runner")

// MetadataError is CreatePullRequest's error when the pull request WAS opened
// but its reviewers, teams or labels could not all be applied. The pull
// request is returned alongside it; a caller treats it as a warning.
type MetadataError struct{ Err error }

func (e *MetadataError) Error() string {
	return "pull request opened, but its review metadata was not applied: " + e.Err.Error()
}

func (e *MetadataError) Unwrap() error { return e.Err }

// GitHub is the Forge over gh, for github.com and GitHub Enterprise Server.
// Pull-request reads and the create go through internal/github's Client; the
// operations that client lacks (required-check filtering, review metadata,
// review feedback) shell out to gh through the same runner.
type GitHub struct {
	client github.Client
	// runner is nil for an adapter built from a bare client: it reads pull
	// requests through that client and finds no review feedback.
	runner process.Runner
	cwd    string
	// actions is the Layer 1 Actions polling state (actions.go).
	actions actionsPoll
}

var _ Forge = (*GitHub)(nil)

// NewGitHub builds the GitHub adapter for cfg, running gh in cwd through
// runner (nil means process.Default).
//
// With neither [forge] host nor a set [forge] token_env, gh inherits this
// process's environment. Otherwise gh runs with an EXPLICIT environment: the
// variables gh needs from this one (ghPassthrough, read one by one, so the
// whole environment never reaches a process.Options), plus GH_HOST=<host> so a
// GitHub Enterprise Server repository is read from its own host
// (internal/update stays pinned to github.com), plus — when local-only
// [forge] token_env names a set variable — its value as GH_TOKEN and
// GH_ENTERPRISE_TOKEN.
func NewGitHub(cfg config.ForgeConfig, runner process.Runner, cwd string) *GitHub {
	runner = NewGHRunner(cfg, runner)
	return &GitHub{client: github.NewCLI(runner, cwd), runner: runner, cwd: cwd}
}

// NewGHRunner is runner (nil means process.Default) wrapped so every command
// runs with the gh environment [forge] calls for (see NewGitHub): GH_HOST for a
// GitHub Enterprise Server host and the local-only token_env token. With
// neither set it is runner itself and gh inherits this process's environment.
// internal/supervisorforge builds its own gh calls on the same routing.
func NewGHRunner(cfg config.ForgeConfig, runner process.Runner) process.Runner {
	if runner == nil {
		runner = process.Default
	}
	if env := ghEnv(cfg, os.LookupEnv); env != nil {
		runner = envRunner{inner: runner, env: env}
	}
	return runner
}

// FromClient adapts a bare github.Client: pull-request reads, CI and creates
// go through it, required checks are not filtered, review feedback is never
// found, and the metadata, ready and reply writes fail with ErrNoCommandLine.
func FromClient(client github.Client) *GitHub {
	return &GitHub{client: client}
}

// ghPassthrough is what gh needs from this process's environment when it runs
// with an explicit one: where it lives and keeps its config and credentials
// (the keyring is reached over D-Bus), the locale, and the proxy and CA
// settings a corporate network needs.
var ghPassthrough = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "TZ",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS", "GH_CONFIG_DIR", "GH_PROMPT_DISABLED", "GH_NO_UPDATE_NOTIFIER", "NO_COLOR",
	"GH_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR",
}

// ghEnv is the explicit gh environment [forge] calls for, or nil (inherit)
// when it calls for none.
func ghEnv(cfg config.ForgeConfig, lookup func(string) (string, bool)) map[string]string {
	token := ""
	if cfg.TokenEnv != "" {
		token, _ = lookup(cfg.TokenEnv)
	}
	if cfg.Host == "" && token == "" {
		return nil
	}
	env := map[string]string{}
	for _, name := range ghPassthrough {
		if value, ok := lookup(name); ok {
			env[name] = value
		}
	}
	if cfg.Host != "" {
		env["GH_HOST"] = cfg.Host
	}
	if token != "" {
		env["GH_TOKEN"] = token
		env["GH_ENTERPRISE_TOKEN"] = token
	}
	return env
}

// envRunner runs every command with env, laid over the caller's own explicit
// Env when it passed one.
type envRunner struct {
	inner process.Runner
	env   map[string]string
}

func (r envRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	merged := make(map[string]string, len(opts.Env)+len(r.env))
	maps.Copy(merged, opts.Env)
	maps.Copy(merged, r.env)
	opts.Env = merged
	return r.inner.Run(argv, opts)
}

// Name is GitHubType.
func (g *GitHub) Name() string { return GitHubType }

// PullRequestForBranch delegates to the client.
func (g *GitHub) PullRequestForBranch(branch string) *model.PullRequest {
	if g.client == nil {
		return nil
	}
	return g.client.PullRequestForBranch(branch)
}

// Refresh re-reads pr through the client. When it is still open and
// requiredChecks names checks (NamedChecks), its CI verdict is replaced by the
// verdict of those checks alone: a named check that has not reported yet is
// pending, and when none has reported the verdict is unknown — never green.
func (g *GitHub) Refresh(pr model.PullRequest, branch string, requiredChecks []string) model.PullRequest {
	if g.client == nil {
		return pr
	}
	current := g.client.Refresh(pr, branch)
	if current.State != model.PrOpen || !NamedChecks(requiredChecks) || g.runner == nil {
		return current
	}
	current.CI = g.requiredCI(current.HeadSHA, requiredChecks)
	return current
}

// requiredCI judges headSHA by the named checks only. A check is an Actions
// workflow (by name; the newest run of it for headSHA counts) or a commit
// status context; one reported by both takes the worse verdict.
func (g *GitHub) requiredCI(headSHA string, required []string) model.CiState {
	if headSHA == "" {
		return model.CiUnknown
	}
	found := map[string][]model.CiState{}
	var runs []struct {
		HeadSha      string `json:"headSha"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		DatabaseID   int64  `json:"databaseId"`
		WorkflowName string `json:"workflowName"`
	}
	if g.ghJSON([]string{"run", "list", "--limit", "400", "--json", "headSha,status,conclusion,databaseId,workflowName"}, &runs) == nil {
		newest := map[string]int{}
		for i, run := range runs {
			if run.HeadSha != headSHA || !slices.Contains(required, run.WorkflowName) {
				continue
			}
			if j, ok := newest[run.WorkflowName]; !ok || run.DatabaseID > runs[j].DatabaseID {
				newest[run.WorkflowName] = i
			}
		}
		for name, i := range newest {
			found[name] = append(found[name], actionsState(runs[i].Status, runs[i].Conclusion))
		}
	}
	if isCommitSHA(headSHA) {
		var combined struct {
			Statuses []struct {
				Context string `json:"context"`
				State   string `json:"state"`
			} `json:"statuses"`
		}
		path := fmt.Sprintf("repos/{owner}/{repo}/commits/%s/status", headSHA)
		if g.ghJSON([]string{"api", path}, &combined) == nil {
			for _, status := range combined.Statuses {
				if slices.Contains(required, status.Context) {
					found[status.Context] = append(found[status.Context], statusState(status.State))
				}
			}
		}
	}
	if len(found) == 0 {
		return model.CiUnknown
	}
	states := []model.CiState{}
	for _, name := range required {
		reported, ok := found[name]
		if !ok {
			states = append(states, model.CiPending)
			continue
		}
		states = append(states, reported...)
	}
	return github.WorstCIState(states)
}

// actionsState maps one Actions run as internal/github does: not completed is
// pending, success/skipped/neutral is success, anything else is failure.
func actionsState(status, conclusion string) model.CiState {
	if status != "completed" {
		return model.CiPending
	}
	switch conclusion {
	case "success", "skipped", "neutral":
		return model.CiSuccess
	default:
		return model.CiFailure
	}
}

// statusState maps one commit status state; an unknown state is pending.
func statusState(state string) model.CiState {
	switch state {
	case "success":
		return model.CiSuccess
	case "failure", "error":
		return model.CiFailure
	default:
		return model.CiPending
	}
}

// isCommitSHA reports whether s is a hex object id, the only thing allowed
// into the middle of an API path.
func isCommitSHA(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// CreatePullRequest opens the pull request (as a draft when opts.Draft) and
// then applies its reviewers, teams and labels. A metadata failure returns the
// opened pull request with a *MetadataError.
func (g *GitHub) CreatePullRequest(opts CreatePROptions) (*model.PullRequest, error) {
	var (
		pr  *model.PullRequest
		err error
	)
	switch {
	case opts.Draft && g.runner != nil:
		argv := []string{github.Bin, "pr", "create", "--draft",
			"--head", opts.Head, "--base", opts.Base, "--title", opts.Title, "--body", opts.Body}
		if _, err = g.runner.Run(argv, process.Options{Cwd: g.cwd}); err != nil {
			return nil, err
		}
		if pr = g.PullRequestForBranch(opts.Head); pr == nil {
			return nil, fmt.Errorf("gh pr create %s -> %s succeeded but the pull request could not be read back", opts.Head, opts.Base)
		}
	case g.client == nil:
		return nil, ErrNoCommandLine
	default:
		if pr, err = g.client.CreatePullRequest(opts.Head, opts.Base, opts.Title, opts.Body); err != nil {
			return nil, err
		}
	}
	if err := g.ApplyReviewMetadata(pr.Number, opts.Reviewers, opts.Teams, opts.Labels); err != nil {
		return pr, &MetadataError{Err: err}
	}
	return pr, nil
}

// MarkReady runs `gh pr ready <number>`.
func (g *GitHub) MarkReady(number int64) error {
	if g.runner == nil {
		return ErrNoCommandLine
	}
	_, err := g.runner.Run([]string{github.Bin, "pr", "ready", strconv.FormatInt(number, 10)}, process.Options{Cwd: g.cwd})
	return err
}

// ApplyReviewMetadata runs one `gh pr edit` requesting reviewers and teams
// (teams as org/team slugs, which gh accepts as reviewers) and adding labels.
// Nothing to apply is no call. Values ride as --flag=value, so none can be
// read as a flag.
func (g *GitHub) ApplyReviewMetadata(number int64, reviewers, teams, labels []string) error {
	who := slices.Concat(reviewers, teams)
	if len(who) == 0 && len(labels) == 0 {
		return nil
	}
	if g.runner == nil {
		return ErrNoCommandLine
	}
	argv := []string{github.Bin, "pr", "edit", strconv.FormatInt(number, 10)}
	if len(who) > 0 {
		argv = append(argv, "--add-reviewer="+strings.Join(who, ","))
	}
	if len(labels) > 0 {
		argv = append(argv, "--add-label="+strings.Join(labels, ","))
	}
	_, err := g.runner.Run(argv, process.Options{Cwd: g.cwd})
	return err
}

// ghUser is a GitHub account as the REST API prints it.
type ghUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// ListReviewFeedback reads the pull request's reviews and inline review
// comments through the REST API and returns the human feedback created after
// since, oldest first: a review that requests changes or comments with a body,
// and every inline comment. Feedback by the pull request's own author and by
// bot accounts is dropped. Any failed or unreadable read is an error.
func (g *GitHub) ListReviewFeedback(number int64, since time.Time) ([]ReviewComment, error) {
	if g.runner == nil {
		return nil, nil
	}
	base := fmt.Sprintf("repos/{owner}/{repo}/pulls/%d", number)
	var pull struct {
		User ghUser `json:"user"`
	}
	if err := g.ghJSON([]string{"api", base}, &pull); err != nil {
		return nil, err
	}
	var reviews []struct {
		ID          int64  `json:"id"`
		User        ghUser `json:"user"`
		Body        string `json:"body"`
		State       string `json:"state"`
		SubmittedAt string `json:"submitted_at"`
	}
	if err := g.ghJSON([]string{"api", base + "/reviews?per_page=100"}, &reviews); err != nil {
		return nil, err
	}
	var comments []struct {
		ID        int64  `json:"id"`
		User      ghUser `json:"user"`
		Body      string `json:"body"`
		Path      string `json:"path"`
		Line      int    `json:"line"`
		CreatedAt string `json:"created_at"`
	}
	if err := g.ghJSON([]string{"api", base + "/comments?per_page=100"}, &comments); err != nil {
		return nil, err
	}
	human := func(u ghUser) bool { return u.Login != "" && u.Login != pull.User.Login && u.Type != "Bot" }
	out := []ReviewComment{}
	for _, r := range reviews {
		at, err := time.Parse(time.RFC3339, r.SubmittedAt)
		if err != nil || !at.After(since) || !human(r.User) {
			continue
		}
		if r.State != ReviewChangesRequested && (r.State != "COMMENTED" || strings.TrimSpace(r.Body) == "") {
			continue
		}
		out = append(out, ReviewComment{
			ID: "review-" + strconv.FormatInt(r.ID, 10), Author: r.User.Login, Body: r.Body, State: r.State, CreatedAt: at,
		})
	}
	for _, c := range comments {
		at, err := time.Parse(time.RFC3339, c.CreatedAt)
		if err != nil || !at.After(since) || !human(c.User) {
			continue
		}
		out = append(out, ReviewComment{
			ID: strconv.FormatInt(c.ID, 10), Author: c.User.Login, Body: c.Body, Path: c.Path, Line: c.Line,
			State: "COMMENTED", CreatedAt: at,
		})
	}
	slices.SortStableFunc(out, func(a, b ReviewComment) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// ReplyToReviewComment answers inline review comment commentID (a numeric
// id) on pull request number.
func (g *GitHub) ReplyToReviewComment(number int64, commentID, body string) error {
	if g.runner == nil {
		return ErrNoCommandLine
	}
	if _, err := strconv.ParseUint(commentID, 10, 64); err != nil {
		return fmt.Errorf("forge: review comment id %q is not numeric", commentID)
	}
	path := fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/comments/%s/replies", number, commentID)
	_, err := g.runner.Run([]string{github.Bin, "api", path, "--method", "POST", "-f", "body=" + body}, process.Options{Cwd: g.cwd})
	return err
}

// CIState delegates to the client.
func (g *GitHub) CIState(headSHA, branch string) model.CiState {
	if g.client == nil {
		return model.CiUnknown
	}
	return g.client.CIState(headSHA, branch)
}

// WorkflowRunsForSHA delegates to the client.
func (g *GitHub) WorkflowRunsForSHA(headSHA string) ([]github.WorkflowRun, bool) {
	if g.client == nil {
		return nil, false
	}
	return g.client.WorkflowRunsForSHA(headSHA)
}

// WorkflowRunsForBranch delegates to the client.
func (g *GitHub) WorkflowRunsForBranch(branch string, limit int) ([]github.WorkflowRun, bool) {
	if g.client == nil {
		return nil, false
	}
	return g.client.WorkflowRunsForBranch(branch, limit)
}

// PullRequestsForBase delegates to the client.
func (g *GitHub) PullRequestsForBase(base, state string, limit int) ([]github.PullRequestRef, bool) {
	if g.client == nil {
		return nil, false
	}
	return g.client.PullRequestsForBase(base, state, limit)
}

// ghJSON runs `gh <args...>` and decodes its stdout into out.
func (g *GitHub) ghJSON(args []string, out any) error {
	result, err := g.runner.Run(append([]string{github.Bin}, args...), process.Options{Cwd: g.cwd})
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(result.Stdout)), out); err != nil {
		return fmt.Errorf("gh %s: unreadable output: %w", args[0], err)
	}
	return nil
}
