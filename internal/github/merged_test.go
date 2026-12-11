package github

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

const (
	mergedTip   = "0123456789abcdef0123456789abcdef01234567"
	otherTip    = "fedcba9876543210fedcba9876543210fedcba98"
	mergedCwd   = "/work/tevel-sched-a1"
	mergedBr    = "sched/a1"
	httpsOrigin = "https://github.com/tehomio/tevel.git\n"
)

// mergedRunner scripts the origin lookup and the gh answer.
func mergedRunner(origin, ghStdout string, ghCode int) *process.RecordingRunner {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "-C", mergedCwd, "remote", "get-url", "origin"}, origin, 0)
	runner.Register([]string{"gh", "pr", "list"}, ghStdout, ghCode)
	return runner
}

func mergedJSON(oids ...string) string {
	parts := make([]string, 0, len(oids))
	for i, oid := range oids {
		parts = append(parts, `{"number":`+string(rune('1'+i))+`,"headRefOid":"`+oid+`"}`)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func TestBranchMergedVerdicts(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		want   bool
	}{
		{"merged PR head equals tip", mergedJSON(mergedTip), true},
		{"no merged PR", "[]", false},
		{"merged PR head differs from tip", mergedJSON(otherTip), false},
		{"two records, one matching", mergedJSON(otherTip, mergedTip), true},
		{"surrounding whitespace", "\n " + mergedJSON(mergedTip) + " \n", true},
		{"tip only a prefix of the head", mergedJSON(mergedTip + "0"), false},
		{"record without headRefOid", `[{"number":1}]`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := mergedRunner(httpsOrigin, tc.stdout, 0)
			got, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip)
			if err != nil {
				t.Fatalf("BranchMerged error = %v, want nil", err)
			}
			if got != tc.want {
				t.Fatalf("BranchMerged = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBranchMergedAcceptsMainAndEpicBases pins which merge targets count: a
// child squash-merged into epic/<id> is landed, one merged into any other
// branch is not, and a wrong tip never counts whatever the base.
func TestBranchMergedAcceptsMainAndEpicBases(t *testing.T) {
	record := func(base, oid string) string {
		return `[{"number":1,"headRefOid":"` + oid + `","baseRefName":"` + base + `"}]`
	}
	cases := []struct {
		name   string
		stdout string
		want   bool
	}{
		{"main", record("main", mergedTip), true},
		{"epic branch", record("epic/tevel-7j8", mergedTip), true},
		{"unrelated base", record("release/1.x", mergedTip), false},
		{"epic prefix must lead", record("feature/epic/x", mergedTip), false},
		{"epic base wrong tip", record("epic/tevel-7j8", otherTip), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BranchMerged(mergedRunner(httpsOrigin, tc.stdout, 0), mergedCwd, mergedBr, mergedTip)
			if err != nil || got != tc.want {
				t.Fatalf("BranchMerged = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

func TestBranchMergedFailedReadsAreErrors(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		code   int
	}{
		{"non-zero exit", mergedJSON(mergedTip), 1},
		{"empty stdout", "", 0},
		{"whitespace stdout", " \n", 0},
		{"garbage JSON", "not json", 0},
		{"truncated JSON", `[{"number":1`, 0},
		{"object top level", "{}", 0},
		{"scalar top level", "7", 0},
		{"null top level", "null", 0},
		{"trailing data", mergedJSON(mergedTip) + " []", 0},
		{"trailing garbage", mergedJSON(mergedTip) + "x", 0},
		{"wrong-typed headRefOid", `[{"headRefOid":5}]`, 0},
		{"non-object element", `[7]`, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runner := mergedRunner(httpsOrigin, tc.stdout, tc.code)
			got, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip)
			if err == nil {
				t.Fatal("BranchMerged error = nil, want an error")
			}
			if got {
				t.Fatal("BranchMerged = true alongside an error")
			}
		})
	}
}

func TestBranchMergedNonZeroExitWrapsDescribe(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git"}, httpsOrigin, 0)
	runner.Responses = append(runner.Responses, process.Response{
		Prefix: []string{"gh", "pr", "list"},
		Result: process.CommandResult{ReturnCode: 4, Stderr: "gh: HTTP 401 bad credentials"},
	})
	_, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip)
	if err == nil {
		t.Fatal("BranchMerged error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "bad credentials") {
		t.Fatalf("error %q does not carry the gh failure text", err)
	}
}

func TestBranchMergedArgvAndCwd(t *testing.T) {
	origins := map[string]string{
		"https":          "https://github.com/tehomio/tevel.git\n",
		"https no .git":  "https://github.com/tehomio/tevel\n",
		"ssh scp-like":   "git@github.com:tehomio/tevel.git\n",
		"ssh url":        "ssh://git@github.com/tehomio/tevel.git\n",
		"https userinfo": "https://x-access-token:tok@github.com/tehomio/tevel.git\n",
	}
	want := []string{
		"gh", "pr", "list", "--repo", "tehomio/tevel", "--head", mergedBr,
		"--state", "merged", "--json", "number,headRefOid,baseRefName",
	}
	for name, origin := range origins {
		t.Run(name, func(t *testing.T) {
			runner := mergedRunner(origin, "[]", 0)
			if _, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip); err != nil {
				t.Fatalf("BranchMerged error = %v", err)
			}
			calls := runner.CallsMatching("gh")
			if len(calls) != 1 {
				t.Fatalf("gh calls = %v, want exactly one", calls)
			}
			if !reflect.DeepEqual(calls[0], want) {
				t.Fatalf("gh argv = %v, want %v", calls[0], want)
			}
			gitCalls := runner.CallsMatching("git")
			wantGit := []string{"git", "-C", mergedCwd, "remote", "get-url", "origin"}
			if len(gitCalls) != 1 || !reflect.DeepEqual(gitCalls[0], wantGit) {
				t.Fatalf("git calls = %v, want exactly %v", gitCalls, wantGit)
			}
			pinned := 0
			for _, opts := range runner.CallOptions {
				if opts.Cwd == mergedCwd {
					pinned++
				}
			}
			if pinned != 1 {
				t.Fatalf("calls with Cwd %q = %d, want exactly 1", mergedCwd, pinned)
			}
			if got := runner.OptionsMatching("gh")[0].Cwd; got != mergedCwd {
				t.Fatalf("gh Cwd = %q, want %q", got, mergedCwd)
			}
		})
	}
}

func TestBranchMergedRefusesAnOriginThatIsNotGitHub(t *testing.T) {
	origins := []string{
		"https://gitlab.com/tehomio/tevel.git",
		"https://github.com.evil.example/tehomio/tevel.git",
		"https://evil.example/github.com/tehomio/tevel.git",
		"git@gitlab.com:tehomio/tevel.git",
		"git@github.com.evil.example:tehomio/tevel.git",
		"http://github.com/tehomio/tevel.git",
		"/srv/git/tevel.git",
		"",
		"https://github.com/tehomio",
		"https://github.com/tehomio/tevel/extra",
		"https://github.com/tehomio/tevel.git?x=1",
		"git@github.com:../tevel.git",
	}
	for _, origin := range origins {
		t.Run(origin, func(t *testing.T) {
			runner := mergedRunner(origin+"\n", mergedJSON(mergedTip), 0)
			got, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip)
			if err == nil || got {
				t.Fatalf("BranchMerged = (%v, %v), want (false, error)", got, err)
			}
			if calls := runner.CallsMatching("gh"); len(calls) != 0 {
				t.Fatalf("gh was called for origin %q: %v", origin, calls)
			}
		})
	}
}

// errRunner fails every call with a runner-level error.
type errRunner struct{ calls int }

func (r *errRunner) Run([]string, process.Options) (process.CommandResult, error) {
	r.calls++
	return process.CommandResult{}, errors.New("spawn failed")
}

func TestBranchMergedRunnerErrorsAreErrors(t *testing.T) {
	r := &errRunner{}
	got, err := BranchMerged(r, mergedCwd, mergedBr, mergedTip)
	if err == nil || got {
		t.Fatalf("BranchMerged = (%v, %v), want (false, error)", got, err)
	}

	// The origin resolves but gh itself fails to run.
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git"}, httpsOrigin, 0)
	gh := &ghErrRunner{RecordingRunner: runner}
	got, err = BranchMerged(gh, mergedCwd, mergedBr, mergedTip)
	if err == nil || got {
		t.Fatalf("BranchMerged = (%v, %v), want (false, error)", got, err)
	}
	if !errors.Is(err, errSpawn) {
		t.Fatalf("error %v does not wrap the runner error", err)
	}
}

var errSpawn = errors.New("gh not found")

// ghErrRunner scripts git but fails the gh call at the runner level.
type ghErrRunner struct{ *process.RecordingRunner }

func (r *ghErrRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) > 0 && argv[0] == Bin {
		return process.CommandResult{}, errSpawn
	}
	return r.RecordingRunner.Run(argv, opts)
}

func TestBranchMergedOriginNonZeroExitIsAnErrorAndNoGhCall(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git"}, "", 128)
	got, err := BranchMerged(runner, mergedCwd, mergedBr, mergedTip)
	if err == nil || got {
		t.Fatalf("BranchMerged = (%v, %v), want (false, error)", got, err)
	}
	if calls := runner.CallsMatching("gh"); len(calls) != 0 {
		t.Fatalf("gh was called: %v", calls)
	}
}

func TestBranchMergedRefusesAnEmptyBranchOrTip(t *testing.T) {
	for _, args := range [][2]string{{"", mergedTip}, {mergedBr, ""}} {
		runner := mergedRunner(httpsOrigin, `[{"number":1}]`, 0)
		got, err := BranchMerged(runner, mergedCwd, args[0], args[1])
		if err == nil || got {
			t.Fatalf("BranchMerged(%q, %q) = (%v, %v), want (false, error)", args[0], args[1], got, err)
		}
		if len(runner.Calls) != 0 {
			t.Fatalf("runner called: %v", runner.Calls)
		}
	}
}
