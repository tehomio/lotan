// The gh implementation of Client.

package supervisorforge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

// listLimit is how many open pull requests ListOpenPRs reads.
const listLimit = "200"

// prFields is the --json field list ListOpenPRs requests.
const prFields = "number,headRefName,baseRefName,headRefOid,title,body,author,labels,mergeable,mergeStateStatus,isDraft,url,statusCheckRollup"

// tokenPattern matches the token shapes GitHub issues, for text that carries
// one the configured token_env does not name.
var tokenPattern = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`)

// GH is the Client over gh, for github.com and GitHub Enterprise Server.
type GH struct {
	runner process.Runner
	// token is the [forge] token_env value, held only to scrub it from errors.
	token string
}

var _ Client = (*GH)(nil)

// NewGH builds the gh Client for cfg. It routes gh to [forge] host and
// token_env as internal/forge does; runner nil means process.Default.
func NewGH(cfg config.ForgeConfig, runner process.Runner) *GH {
	g := &GH{runner: forge.NewGHRunner(cfg, runner)}
	if cfg.TokenEnv != "" {
		g.token = os.Getenv(cfg.TokenEnv)
	}
	return g
}

// run runs gh in repoRoot and returns stdout. A failure is returned scrubbed.
func (g *GH) run(ctx context.Context, repoRoot string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	result, err := g.runner.Run(append([]string{github.Bin}, args...), process.Options{Cwd: repoRoot})
	if err != nil {
		return "", g.scrub(err)
	}
	return result.Stdout, nil
}

// scrubbedError is a gh failure whose text has been cleaned. It deliberately
// does not unwrap: the wrapped error's text is the unscrubbed one.
type scrubbedError string

func (e scrubbedError) Error() string { return string(e) }

// scrub is err's text without control sequences or the forge token.
func (g *GH) scrub(err error) error {
	text := term.ScrubTerminalText(err.Error())
	if g.token != "" {
		text = strings.ReplaceAll(text, g.token, "[redacted]")
	}
	return scrubbedError("supervisorforge: " + tokenPattern.ReplaceAllString(text, "[redacted]"))
}

func checkNumber(number int) error {
	if number <= 0 {
		return fmt.Errorf("supervisorforge: pull request number %d is not positive", number)
	}
	return nil
}

// ListOpenPRs runs `gh pr list --state open --json ...` and filters the
// result by authors and labels.
func (g *GH) ListOpenPRs(ctx context.Context, repoRoot string, authors, labels []string) ([]PRSummary, error) {
	out, err := g.run(ctx, repoRoot, "pr", "list", "--state", "open", "--limit", listLimit, "--json", prFields)
	if err != nil {
		return nil, err
	}
	var records []struct {
		Number           int    `json:"number"`
		HeadRefName      string `json:"headRefName"`
		BaseRefName      string `json:"baseRefName"`
		HeadRefOid       string `json:"headRefOid"`
		Title            string `json:"title"`
		Body             string `json:"body"`
		Mergeable        string `json:"mergeable"`
		MergeStateStatus string `json:"mergeStateStatus"`
		IsDraft          bool   `json:"isDraft"`
		URL              string `json:"url"`
		Checks           []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			State      string `json:"state"`
		} `json:"statusCheckRollup"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &records); err != nil {
		return nil, errors.New("supervisorforge: gh pr list: unreadable output")
	}
	prs := []PRSummary{}
	for _, r := range records {
		pr := PRSummary{
			Number: r.Number, HeadRef: r.HeadRefName, BaseRef: r.BaseRefName, HeadSHA: r.HeadRefOid,
			Title: r.Title, Body: r.Body, Mergeable: r.Mergeable, MergeStateStatus: r.MergeStateStatus,
			Draft: r.IsDraft, URL: r.URL, Labels: []string{},
		}
		pr.ChecksState = checksState(r.Checks)
		if r.Author != nil {
			pr.Author = r.Author.Login
		}
		for _, l := range r.Labels {
			pr.Labels = append(pr.Labels, l.Name)
		}
		if matchesAuthor(pr.Author, authors) && matchesLabel(pr.Labels, labels) {
			prs = append(prs, pr)
		}
	}
	return prs, nil
}

// checksState folds a statusCheckRollup into one verdict: "FAILURE" when any
// check failed or errored, "PENDING" when one is still running (a cancelled
// check counts as pending, never red), "SUCCESS" when all passed or were
// neutral or skipped, and "" when no check reports.
func checksState(checks []struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}) string {
	verdict := ""
	for _, c := range checks {
		switch {
		case slices.Contains([]string{"FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED", "ERROR"}, c.Conclusion),
			slices.Contains([]string{"FAILURE", "ERROR"}, c.State):
			return "FAILURE"
		case c.Conclusion == "CANCELLED", c.State == "PENDING", c.State == "EXPECTED",
			c.Status != "" && c.Status != "COMPLETED":
			verdict = "PENDING"
		case verdict == "":
			verdict = "SUCCESS"
		}
	}
	return verdict
}

// loginKey folds a login so "renovate[bot]", "app/renovate" and "Renovate"
// name one account: gh prints a bot's login in different shapes by version.
func loginKey(login string) string {
	login = strings.ToLower(strings.TrimSpace(login))
	return strings.TrimSuffix(strings.TrimPrefix(login, "app/"), "[bot]")
}

func matchesAuthor(author string, authors []string) bool {
	if len(authors) == 0 {
		return true
	}
	for _, a := range authors {
		if loginKey(a) == loginKey(author) {
			return true
		}
	}
	return false
}

func matchesLabel(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		for _, h := range have {
			if strings.EqualFold(w, h) {
				return true
			}
		}
	}
	return false
}

// PRFiles runs `gh pr view <n> --json files`.
func (g *GH) PRFiles(ctx context.Context, repoRoot string, number int) ([]string, error) {
	if err := checkNumber(number); err != nil {
		return nil, err
	}
	out, err := g.run(ctx, repoRoot, "pr", "view", strconv.Itoa(number), "--json", "files")
	if err != nil {
		return nil, err
	}
	var view struct {
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &view); err != nil {
		return nil, errors.New("supervisorforge: gh pr view: unreadable output")
	}
	files := make([]string, 0, len(view.Files))
	for _, f := range view.Files {
		files = append(files, f.Path)
	}
	return files, nil
}

// EditPRTitle runs `gh pr edit <n> --title=<title>`.
func (g *GH) EditPRTitle(ctx context.Context, repoRoot string, number int, title string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	if strings.TrimSpace(title) == "" {
		return errors.New("supervisorforge: pull request title is empty")
	}
	_, err := g.run(ctx, repoRoot, "pr", "edit", strconv.Itoa(number), "--title="+title)
	return err
}

// EditPRBody runs `gh pr edit <n> --body-file <file>` with the body in a
// private temporary file, so the body never meets a command line or a shell.
// (internal/process has no stdin, hence a file rather than --body-file -.)
func (g *GH) EditPRBody(ctx context.Context, repoRoot string, number int, body string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "lotan-pr-body-")
	if err != nil {
		return fmt.Errorf("supervisorforge: stage pull request body: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "body.md")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		return fmt.Errorf("supervisorforge: stage pull request body: %w", err)
	}
	_, err = g.run(ctx, repoRoot, "pr", "edit", strconv.Itoa(number), "--body-file", file)
	return err
}

// isHexSHA reports whether s is a 7..64 character hex object id.
func isHexSHA(s string) bool {
	if len(s) < 7 || len(s) > 64 {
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

// mergeFlag is the gh flag for method, or an error for an unknown one.
func mergeFlag(method MergeMethod) (string, error) {
	switch method {
	case MergeSquash, MergeMerge, MergeRebase:
		return "--" + string(method), nil
	}
	return "", fmt.Errorf("supervisorforge: merge method %q is not squash, merge or rebase", string(method))
}

// validateMerge is MergePR's refusal rules, shared with FakeClient: a pull
// request is never merged without the head commit the caller verified.
func validateMerge(number int, headSHA string, method MergeMethod) (flag string, err error) {
	if err := checkNumber(number); err != nil {
		return "", err
	}
	if headSHA == "" {
		return "", errors.New("supervisorforge: merge refused: head SHA is empty")
	}
	if !isHexSHA(headSHA) {
		return "", errors.New("supervisorforge: merge refused: head SHA is not a commit id")
	}
	return mergeFlag(method)
}

// MergePR runs `gh pr merge <n> --<method> --match-head-commit=<sha>`. It
// never passes --delete-branch.
func (g *GH) MergePR(ctx context.Context, repoRoot string, number int, headSHA string, method MergeMethod) error {
	flag, err := validateMerge(number, headSHA, method)
	if err != nil {
		return err
	}
	_, err = g.run(ctx, repoRoot, "pr", "merge", strconv.Itoa(number), flag, "--match-head-commit="+headSHA)
	return err
}

// ClosePR runs `gh pr close <n>`, with --comment when comment is non-empty.
func (g *GH) ClosePR(ctx context.Context, repoRoot string, number int, comment string) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	args := []string{"pr", "close", strconv.Itoa(number)}
	if comment != "" {
		args = append(args, "--comment="+comment)
	}
	_, err := g.run(ctx, repoRoot, args...)
	return err
}

// ReopenPR runs `gh pr reopen <n>`.
func (g *GH) ReopenPR(ctx context.Context, repoRoot string, number int) error {
	if err := checkNumber(number); err != nil {
		return err
	}
	_, err := g.run(ctx, repoRoot, "pr", "reopen", strconv.Itoa(number))
	return err
}

// checkTag refuses an empty tag or one that gh would read as a flag.
func checkTag(tag string) error {
	if tag == "" || strings.HasPrefix(tag, "-") {
		return fmt.Errorf("supervisorforge: release tag %q is not usable", tag)
	}
	return nil
}

// ViewRelease runs `gh release view <tag> --json ...`.
func (g *GH) ViewRelease(ctx context.Context, repoRoot string, tag string) (*ReleaseView, error) {
	if err := checkTag(tag); err != nil {
		return nil, err
	}
	out, err := g.run(ctx, repoRoot, "release", "view", tag, "--json", "tagName,isDraft,isPrerelease,assets")
	if err != nil {
		return nil, err
	}
	var rec struct {
		TagName      string `json:"tagName"`
		IsDraft      bool   `json:"isDraft"`
		IsPrerelease bool   `json:"isPrerelease"`
		Assets       []struct {
			Name   string `json:"name"`
			URL    string `json:"url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rec); err != nil {
		return nil, errors.New("supervisorforge: gh release view: unreadable output")
	}
	view := &ReleaseView{TagName: rec.TagName, Draft: rec.IsDraft, Prerelease: rec.IsPrerelease, Assets: []ReleaseAsset{}}
	for _, a := range rec.Assets {
		view.Assets = append(view.Assets, ReleaseAsset{Name: a.Name, URL: a.URL, Digest: a.Digest})
	}
	return view, nil
}

// DownloadReleaseAsset runs `gh release download <tag> --pattern <glob> --dir
// <destDir>`. It does not overwrite an existing file.
func (g *GH) DownloadReleaseAsset(ctx context.Context, repoRoot string, tag, pattern, destDir string) error {
	if err := checkTag(tag); err != nil {
		return err
	}
	if pattern == "" || destDir == "" {
		return errors.New("supervisorforge: release download needs a pattern and a destination directory")
	}
	_, err := g.run(ctx, repoRoot, "release", "download", tag, "--pattern="+pattern, "--dir", destDir)
	return err
}
