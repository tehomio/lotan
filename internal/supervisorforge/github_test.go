package supervisorforge

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

const sha = "0123456789abcdef0123456789abcdef01234567"

func TestSupervisorForgeMergeRefusesAnUnpinnedHeadWithoutRunningGh(t *testing.T) {
	runner := &process.RecordingRunner{}
	g := NewGH(config.DefaultForge(), runner)

	for _, head := range []string{"", "--admin", "not-a-sha"} {
		if err := g.MergePR(context.Background(), "/repo", 7, head, MergeSquash); err == nil {
			t.Errorf("MergePR(head=%q) succeeded, want a refusal", head)
		}
	}
	if err := g.MergePR(context.Background(), "/repo", 7, sha, "fast-forward"); err == nil {
		t.Error("MergePR with an unknown merge method succeeded")
	}
	if len(runner.Calls) != 0 {
		t.Fatalf("refused merges still ran gh: %v", runner.Calls)
	}
}

func TestSupervisorForgeMergePinsTheHeadCommitAndKeepsTheBranch(t *testing.T) {
	runner := &process.RecordingRunner{}
	g := NewGH(config.DefaultForge(), runner)

	if err := g.MergePR(context.Background(), "/repo", 7, sha, MergeRebase); err != nil {
		t.Fatal(err)
	}
	want := []string{"gh", "pr", "merge", "7", "--rebase", "--match-head-commit=" + sha}
	if calls := runner.CallsMatching("gh", "pr", "merge"); len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Errorf("gh merge calls = %v, want [%v]", calls, want)
	}
	if cwd := runner.CallOptions[0].Cwd; cwd != "/repo" {
		t.Errorf("gh ran in %q, want /repo", cwd)
	}
	if slices.Contains(runner.Calls[0], "--delete-branch") {
		t.Error("MergePR passed --delete-branch")
	}
}

func TestSupervisorForgeRoutesGhToTheConfiguredHostAndScrubsTheToken(t *testing.T) {
	t.Setenv("CORP_GH_TOKEN", "s3cretvalue")
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "reopen"}, "", 1)
	cfg := config.DefaultForge()
	cfg.Host, cfg.TokenEnv = "github.corp.internal", "CORP_GH_TOKEN"
	g := NewGH(cfg, runner)

	err := g.ReopenPR(context.Background(), "/repo", 7)
	if err == nil {
		t.Fatal("a failing gh returned no error")
	}
	env := runner.CallOptions[0].Env
	if env["GH_HOST"] != "github.corp.internal" || env["GH_TOKEN"] != "s3cretvalue" {
		t.Errorf("gh env GH_HOST=%q GH_TOKEN=%q; want the host and the token", env["GH_HOST"], env["GH_TOKEN"])
	}

	// A failure that echoes the token, in any shape, never leaves the package.
	leaky := &process.RecordingRunner{}
	leaky.Responses = append(leaky.Responses, process.Response{
		Prefix: []string{"gh"},
		Result: process.CommandResult{ReturnCode: 1, Stderr: "bad credentials s3cretvalue ghp_" + strings.Repeat("a", 36)},
	})
	err = NewGH(cfg, leaky).ClosePR(context.Background(), "/repo", 7, "")
	if err == nil || strings.Contains(err.Error(), "s3cretvalue") || strings.Contains(err.Error(), "ghp_") {
		t.Errorf("error = %v, want a failure free of the token", err)
	}
}

func TestSupervisorForgeListsOnlyThePullRequestsByTheWantedAuthorsAndLabels(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "pr", "list"}, `[
		{"number":1,"headRefName":"renovate/a","baseRefName":"main","headRefOid":"`+sha+`","title":"a","author":{"login":"app/renovate"},"labels":[{"name":"deps"}],"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN"},
		{"number":2,"headRefName":"feat","baseRefName":"main","headRefOid":"`+sha+`","title":"b","author":{"login":"alice"},"labels":[]},
		{"number":3,"headRefName":"renovate/c","baseRefName":"main","headRefOid":"`+sha+`","title":"c","author":{"login":"renovate[bot]"},"labels":[{"name":"other"}],"isDraft":true}]`, 0)
	g := NewGH(config.DefaultForge(), runner)

	numbers := func(authors, labels []string) []int {
		prs, err := g.ListOpenPRs(context.Background(), "/repo", authors, labels)
		if err != nil {
			t.Fatal(err)
		}
		var out []int
		for _, pr := range prs {
			out = append(out, pr.Number)
		}
		return out
	}
	if got := numbers([]string{"renovate[bot]"}, nil); !slices.Equal(got, []int{1, 3}) {
		t.Errorf("by author = %v, want [1 3]", got)
	}
	if got := numbers([]string{"renovate[bot]"}, []string{"deps"}); !slices.Equal(got, []int{1}) {
		t.Errorf("by author and label = %v, want [1]", got)
	}
	if got := numbers(nil, nil); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("unfiltered = %v, want [1 2 3]", got)
	}
}

// bodyReader is a Runner that reads the --body-file gh would, at call time.
type bodyReader struct {
	process.RecordingRunner
	body string
}

func (r *bodyReader) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if i := slices.Index(argv, "--body-file"); i >= 0 {
		data, err := os.ReadFile(argv[i+1])
		if err != nil {
			return process.CommandResult{}, err
		}
		r.body = string(data)
	}
	return r.RecordingRunner.Run(argv, opts)
}

func TestSupervisorForgeEditPRBodyHandsGhTheBodyInAFileNotOnTheCommandLine(t *testing.T) {
	runner := &bodyReader{}
	body := "- [x] <!-- rebase-check -->\n'quoted' \"text\" $(not run)"

	if err := NewGH(config.DefaultForge(), runner).EditPRBody(context.Background(), "/repo", 7, body); err != nil {
		t.Fatal(err)
	}
	if runner.body != body {
		t.Errorf("gh read body %q, want %q", runner.body, body)
	}
	if strings.Contains(strings.Join(runner.Calls[0], " "), "rebase-check") {
		t.Errorf("the body reached argv: %v", runner.Calls[0])
	}
	if _, err := os.Stat(runner.Calls[0][slices.Index(runner.Calls[0], "--body-file")+1]); !os.IsNotExist(err) {
		t.Errorf("the staged body file outlived the call: %v", err)
	}
}

func TestSupervisorForgeReadsReleaseAssetsAndPRFiles(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"gh", "release", "view"}, `{"tagName":"v1.2.3","isDraft":false,"isPrerelease":false,"assets":[{"name":"checksums.txt","url":"https://x/c","digest":"sha256:ab"}]}`, 0)
	runner.Register([]string{"gh", "pr", "view"}, `{"files":[{"path":"go.mod"},{"path":"a/b.go"}]}`, 0)
	g := NewGH(config.DefaultForge(), runner)

	view, err := g.ViewRelease(context.Background(), "/repo", "v1.2.3")
	if err != nil || view.TagName != "v1.2.3" || len(view.Assets) != 1 || view.Assets[0].Digest != "sha256:ab" {
		t.Errorf("ViewRelease = %+v, %v", view, err)
	}
	files, err := g.PRFiles(context.Background(), "/repo", 7)
	if err != nil || !slices.Equal(files, []string{"go.mod", "a/b.go"}) {
		t.Errorf("PRFiles = %v, %v", files, err)
	}
}

func TestSupervisorForgeFakeClientRefusesAStaleOrEmptyMergeHead(t *testing.T) {
	f := NewFakeClient()
	f.PRs = []PRSummary{{Number: 7, HeadSHA: sha}}

	if err := f.MergePR(context.Background(), "/repo", 7, "", MergeSquash); err == nil {
		t.Error("fake merged with an empty head SHA")
	}
	if err := f.MergePR(context.Background(), "/repo", 7, "fedcba9876543210", MergeSquash); err == nil {
		t.Error("fake merged a pull request whose head moved")
	}
	if err := f.MergePR(context.Background(), "/repo", 7, sha, MergeSquash); err != nil || len(f.PRs) != 0 || len(f.Merges) != 1 {
		t.Errorf("fake merge = %v, open=%d merges=%d", err, len(f.PRs), len(f.Merges))
	}
}
