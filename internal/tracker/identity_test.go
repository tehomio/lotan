package tracker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

const (
	cfgServerBody = "[tracker]\nshape = \"server\"\nserver_host = \"db.example.test\"\nserver_port = 3307\nserver_database = \"beads\"\n"
	cfgLocalBody  = "[tracker]\nshape = \"local\"\n"
	cfgDirty      = `[{"table_name":"issues"}]`
	cfgEmbedded   = `{"mode":"embedded"}`
)

// cfgHome gives the test a private temporary HOME, so the home-local config
// layer CommitConfigured also reads is never the real ~/.shachar.
func cfgHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// cfgRepo makes a temp repository whose .agents/scheduler.toml holds body
// (no file when body is empty) and returns its directory.
func cfgRepo(t *testing.T, body string) string {
	t.Helper()
	cfgHome(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, ".agents", "scheduler.toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func cfgRequest(p Point, repo string) Request {
	return Request{Point: p, Message: "msg", Repo: repo}
}

// cfgExternal is an external-mode probe naming host, a raw JSON port and database.
func cfgExternal(host, port, database string) string {
	return fmt.Sprintf(`{"mode":"external","running":true,"host":%q,"port":%s,"database":%q}`, host, port, database)
}

// cfgServerRunner answers the probe with status and the dirty gate with gate.
func cfgServerRunner(status, gate string) *seqRunner {
	return newRunner().on(status, 0, "bd", "dolt", "status").on(gate, 0, "bd", "sql")
}

func cfgMatching(host, port string) string { return cfgExternal(host, port, "beads") }

func cfgStubAbsent(t *testing.T) *[]Request {
	t.Helper()
	var got []Request
	prev := commitAbsent
	commitAbsent = func(_ process.Runner, req Request) Result {
		got = append(got, req)
		return cfgSentinel
	}
	t.Cleanup(func() { commitAbsent = prev })
	return &got
}

var cfgSentinel = Result{Point: PointInterval, Mode: "sentinel", Reason: "sentinel", Attempts: []string{"s"}}

func TestCfgAbsentDelegatesToCommit(t *testing.T) {
	for name, body := range map[string]string{
		"no file":        "",
		"no identity":    "[tracker]\ncommit_interval_seconds = 300\n",
		"other table":    "[scheduler]\nname = \"x\"\n",
		"unrelated only": "# nothing\n",
	} {
		got := cfgStubAbsent(t)
		repo := cfgRepo(t, body)
		r := newRunner()
		req := cfgRequest(PointClaim, repo)
		res := CommitConfigured(r, req)
		if len(*got) != 1 || (*got)[0] != req || res.Reason != cfgSentinel.Reason || res.Mode != cfgSentinel.Mode || len(r.Calls) != 0 {
			t.Errorf("%s: got=%v res=%+v calls=%v", name, *got, res, r.Calls)
		}
	}
}

func TestCfgAbsentResolvesRepoFromWorkingDirectory(t *testing.T) {
	got := cfgStubAbsent(t)
	t.Chdir(cfgRepo(t, ""))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	CommitConfigured(newRunner(), Request{Point: PointClaim, Message: "m"})
	if len(*got) != 1 || (*got)[0].Repo != wd {
		t.Errorf("request %v, want Repo %q", *got, wd)
	}
}

func TestCfgInvalidIdentityHaltsWithoutCommands(t *testing.T) {
	for name, body := range map[string]string{
		"host without shape": "[tracker]\nserver_host = \"h\"\n",
		"malformed":          "[tracker\n",
		"case variant key":   "[tracker]\nShape = \"local\"\n",
		"upper host key":     "[tracker]\nshape = \"server\"\nSERVER_HOST = \"h\"\nserver_port = 1\nserver_database = \"d\"\n",
	} {
		got := cfgStubAbsent(t)
		r := newRunner()
		res := CommitConfigured(r, cfgRequest(PointHandoff, cfgRepo(t, body)))
		if res.Durable || res.Committed || res.Reason != "identity-invalid" || res.Mode != "" || len(r.Calls) != 0 || len(*got) != 0 {
			t.Errorf("%s: %+v calls=%v", name, res, r.Calls)
		}
		if len(res.Attempts) == 0 || !strings.Contains(res.Attempts[0], ".agents/scheduler.toml") {
			t.Errorf("%s: attempts %v", name, res.Attempts)
		}
	}
}

func TestCfgUnknownShapeIsInvalid(t *testing.T) {
	r := newRunner()
	res := commitIdentity(r, cfgRequest(PointClaim, "/repo"), config.TrackerIdentity{Shape: "bogus"})
	if res.Durable || res.Reason != "identity-invalid" || len(r.Calls) != 0 || len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0], `"bogus"`) {
		t.Errorf("%+v calls=%v", res, r.Calls)
	}
}

func TestCfgProbeFailedUnderBothShapes(t *testing.T) {
	probes := map[string]*seqRunner{
		"nonzero":    newRunner().on("boom", 1, "bd", "dolt", "status"),
		"unparse":    newRunner().on("not json", 0, "bd", "dolt", "status"),
		"null":       newRunner().on("null", 0, "bd", "dolt", "status"),
		"other mode": newRunner().on(`{"mode":"weird"}`, 0, "bd", "dolt", "status"),
	}
	for _, body := range []string{cfgServerBody, cfgLocalBody} {
		repo := cfgRepo(t, body)
		for name, answers := range probes {
			r := newRunner()
			r.Responses = slices.Clone(answers.Responses)
			res := CommitConfigured(r, cfgRequest(PointClaim, repo))
			if res.Durable || res.Committed || res.Reason != "mode-probe-failed" || called(r, "bd", "dolt", "commit") != 0 {
				t.Errorf("%s: %+v", name, res)
			}
		}
	}
}

func TestCfgServerShapeCommitsOnce(t *testing.T) {
	r := cfgServerRunner(cfgMatching("db.example.test", "3307"), cfgDirty)
	res := CommitConfigured(r, cfgRequest(PointHandoff, cfgRepo(t, cfgServerBody)))
	if !res.Durable || !res.Committed || res.Pushed || res.Reason != "" || res.Mode != ModeServer {
		t.Errorf("%+v", res)
	}
	commit := r.CallsMatching("bd", "dolt", "commit", "-m")
	if len(commit) != 1 || commit[0][len(commit[0])-1] != "shachar handoff: msg" {
		t.Errorf("commit calls %v", commit)
	}
	for _, verb := range []string{"push", "pull", "remote"} {
		if called(r, "bd", "dolt", verb) != 0 {
			t.Errorf("ran bd dolt %s", verb)
		}
	}
}

func TestCfgLoopbackAliasing(t *testing.T) {
	for _, tc := range []struct {
		configured, probed string
		match              bool
	}{
		{"localhost", "127.0.0.1", true},
		{"127.0.0.1", "::1", true},
		{"::1", "localhost", true},
		{"localhost", "localhost", true},
		{"db.example.test", "db.example.test", true},
		{"db.example.test", "DB.example.test", false},
		{"localhost", "db.example.test", false},
		{"db.example.test", "localhost", false},
		{"127.0.0.2", "127.0.0.1", false},
		{"[::1]", "::1", false},
		{"::1", "[::1]", false},
		{"LOCALHOST", "localhost", false},
	} {
		body := strings.Replace(cfgServerBody, "db.example.test", tc.configured, 1)
		r := cfgServerRunner(cfgMatching(tc.probed, "3307"), cfgDirty)
		res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, body)))
		commits := called(r, "bd", "dolt", "commit")
		if tc.match && (!res.Durable || !res.Committed || commits != 1) {
			t.Errorf("%s vs %s: want commit, got %+v", tc.configured, tc.probed, res)
		}
		if !tc.match && (res.Durable || res.Reason != "server-mismatch" || commits != 0 || called(r, "bd", "sql") != 0) {
			t.Errorf("%s vs %s: want server-mismatch, got %+v", tc.configured, tc.probed, res)
		}
	}
}

func TestCfgServerMismatch(t *testing.T) {
	for name, status := range map[string]string{
		"other port":     cfgMatching("db.example.test", "3306"),
		"other database": cfgExternal("db.example.test", "3307", "tevel"),
		"not running":    `{"mode":"external","running":false,"host":"db.example.test","port":3307,"database":"beads"}`,
		"string port":    cfgMatching("db.example.test", `"3307"`),
		"no port":        `{"mode":"external","running":true,"host":"db.example.test","database":"beads"}`,
		"no database":    `{"mode":"external","running":true,"host":"db.example.test","port":3307}`,
		"no host":        `{"mode":"external","running":true,"port":3307,"database":"beads"}`,
		"running string": `{"mode":"external","running":"true","host":"db.example.test","port":3307,"database":"beads"}`,
	} {
		r := cfgServerRunner(status, cfgDirty)
		res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgServerBody)))
		if res.Durable || res.Committed || res.Reason != "server-mismatch" || res.Mode != ModeServer || called(r, "bd", "dolt", "commit") != 0 || called(r, "bd", "sql") != 0 {
			t.Errorf("%s: %+v", name, res)
		}
	}
}

func TestCfgProbePortRule(t *testing.T) {
	for port, match := range map[string]bool{
		"3307":    true,
		"3307.0":  true,
		"3.307e3": true,
		"33.07e2": true,
		`"3307"`:  false,
		"true":    false,
		"false":   false,
		"3307.5":  false,
		"3306":    false,
		"null":    false,
		"[3307]":  false,
	} {
		r := cfgServerRunner(cfgMatching("db.example.test", port), cfgDirty)
		res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgServerBody)))
		if match && (!res.Durable || !res.Committed || res.Reason != "") {
			t.Errorf("port %s: want commit, got %+v", port, res)
		}
		if !match && (res.Durable || res.Reason != "server-mismatch" || called(r, "bd", "dolt", "commit") != 0) {
			t.Errorf("port %s: want server-mismatch, got %+v", port, res)
		}
	}
}

// cfgMatchingRunner answers a probe matching the fixture identity.
func cfgMatchingRunner(gate string) *seqRunner {
	return cfgServerRunner(cfgMatching("db.example.test", "3307"), gate)
}

func TestCfgServerNothingToCommit(t *testing.T) {
	repo := cfgRepo(t, cfgServerBody)
	for _, gate := range []string{"[]", "null"} {
		r := cfgMatchingRunner(gate)
		res := CommitConfigured(r, cfgRequest(PointClaim, repo))
		if !res.Durable || res.Committed || res.Reason != "nothing-to-commit" || called(r, "bd", "dolt", "commit") != 0 {
			t.Errorf("%s: %+v", gate, res)
		}
		sql := r.CallsMatching("bd", "sql")[0]
		if !strings.Contains(sql[len(sql)-1], "<> 'config'") {
			t.Errorf("gate does not exclude config: %v", sql)
		}
	}
}

func TestCfgServerUnknownGateStillCommits(t *testing.T) {
	repo := cfgRepo(t, cfgServerBody)
	r := newRunner().on(cfgMatching("db.example.test", "3307"), 0, "bd", "dolt", "status").on("err", 1, "bd", "sql")
	if res := CommitConfigured(r, cfgRequest(PointClaim, repo)); !res.Durable || !res.Committed || called(r, "bd", "dolt", "commit") != 1 {
		t.Errorf("exit 1: %+v", res)
	}
	r = cfgMatchingRunner("not json")
	if res := CommitConfigured(r, cfgRequest(PointClaim, repo)); !res.Durable || !res.Committed || called(r, "bd", "dolt", "commit") != 1 {
		t.Errorf("unparseable: %+v", res)
	}
}

func TestCfgServerTransportErrorIsReread(t *testing.T) {
	repo := cfgRepo(t, cfgServerBody)
	for _, tc := range []struct {
		reread  string
		durable bool
		reason  string
	}{
		{"[]", true, "committed-despite-error"},
		{cfgDirty, false, "commit-failed"},
		{"oops", false, "commit-failed"},
	} {
		r := newRunner().on(cfgMatching("db.example.test", "3307"), 0, "bd", "dolt", "status").
			queue("bd sql", out(cfgDirty, 0), out(tc.reread, 0)).
			queue("bd dolt commit", errOut("driver: Invalid Connection", 1))
		res := CommitConfigured(r, cfgRequest(PointClaim, repo))
		if res.Durable != tc.durable || res.Reason != tc.reason || res.Committed != tc.durable || called(r, "bd", "sql") != 2 {
			t.Errorf("%s: %+v sql=%d", tc.reread, res, called(r, "bd", "sql"))
		}
	}
}

func TestCfgServerNonTransportFailureIsNotReread(t *testing.T) {
	r := cfgMatchingRunner(cfgDirty).queue("bd dolt commit", errOut("syntax error", 1))
	res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgServerBody)))
	if res.Durable || res.Committed || res.Reason != "commit-failed" || called(r, "bd", "sql") != 1 {
		t.Errorf("%+v", res)
	}
}

func TestCfgServerEveryTransportMarkerIsReread(t *testing.T) {
	repo := cfgRepo(t, cfgServerBody)
	for _, m := range transportMarkers {
		r := newRunner().on(cfgMatching("db.example.test", "3307"), 0, "bd", "dolt", "status").
			queue("bd sql", out(cfgDirty, 0), out("[]", 0)).
			queue("bd dolt commit", errOut("x: "+m, 1))
		res := CommitConfigured(r, cfgRequest(PointClaim, repo))
		if !res.Durable || !res.Committed || res.Reason != "committed-despite-error" || called(r, "bd", "sql") != 2 {
			t.Errorf("%s: %+v", m, res)
		}
	}
}

func TestCfgServerRunnerExit127IsReread(t *testing.T) {
	r := newRunner().on(cfgMatching("db.example.test", "3307"), 0, "bd", "dolt", "status").
		queue("bd sql", out(cfgDirty, 0), out("[]", 0)).
		queue("bd dolt commit", out("", 127))
	res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgServerBody)))
	if !res.Durable || res.Reason != "committed-despite-error" || called(r, "bd", "sql") != 2 {
		t.Errorf("%+v", res)
	}
}

func TestCfgShapeMismatch(t *testing.T) {
	r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgServerBody)))
	if res.Durable || res.Committed || res.Reason != "shape-mismatch" || res.Mode != ModeEmbedded || called(r, "bd", "dolt", "commit") != 0 {
		t.Errorf("server shape on embedded: %+v", res)
	}
	if len(res.Attempts) != 2 || !strings.Contains(res.Attempts[1], "db.example.test:3307, database beads") {
		t.Errorf("attempts %v", res.Attempts)
	}
	r = cfgServerRunner(cfgMatching("db.example.test", "3307"), cfgDirty)
	res = CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, cfgLocalBody)))
	if res.Durable || res.Committed || res.Reason != "shape-mismatch" || res.Mode != ModeServer || called(r, "bd", "dolt", "commit") != 0 || called(r, "bd", "sql") != 0 {
		t.Errorf("local shape on external: %+v", res)
	}
}

func TestCfgLocalShapeCommitsBestEffort(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	repo := cfgRepo(t, cfgLocalBody)
	for _, p := range []Point{PointClaim, PointHandoff, PointInterval} {
		r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
		res := CommitConfigured(r, cfgRequest(p, repo))
		if !res.Durable || !res.Committed || res.Pushed || res.Reason != "" || res.Mode != ModeEmbedded {
			t.Errorf("%s ok: %+v", p, res)
		}
		want := [][]string{{"bd", "dolt", "status", "--json"}, {"bd", "dolt", "commit", "-m", "shachar " + string(p) + ": msg"}}
		if !slices.EqualFunc(r.Calls, want, slices.Equal[[]string]) {
			t.Errorf("%s ok: calls %v", p, r.Calls)
		}

		r = newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status").on("", 1, "bd", "dolt", "commit")
		res = CommitConfigured(r, cfgRequest(p, repo))
		if !res.Durable || res.Committed || res.Pushed || res.Reason != "commit-failed" {
			t.Errorf("%s failed: %+v", p, res)
		}
		if len(r.Calls) != 2 {
			t.Errorf("%s failed: calls %v", p, r.Calls)
		}
	}
}

func TestCfgLocalClaimCarriesTheBead(t *testing.T) {
	r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	CommitConfigured(r, Request{Point: PointClaim, Message: "msg", Bead: "tevel-x1", Repo: cfgRepo(t, cfgLocalBody)})
	commit := r.CallsMatching("bd", "dolt", "commit")
	if len(commit) != 1 || !slices.Equal(commit[0], []string{"bd", "dolt", "commit", "-m", "shachar claim tevel-x1: msg"}) {
		t.Errorf("commit calls %v", commit)
	}
}

func TestCfgEmptyRepoUsesWorkingDirectory(t *testing.T) {
	t.Chdir(cfgRepo(t, cfgLocalBody))
	r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	res := CommitConfigured(r, Request{Point: PointClaim, Message: "msg"})
	if !res.Durable || !res.Committed || res.Mode != ModeEmbedded || called(r, "bd", "dolt", "commit") != 1 {
		t.Errorf("%+v", res)
	}
}

// cfgGitWorktree makes a committed Git repository and a linked worktree of it,
// writes homeBody into the repository's home-local config layer (shared by
// both) and returns the linked worktree.
func cfgGitWorktree(t *testing.T, homeBody string) string {
	t.Helper()
	cfgHome(t)
	gitIn := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t.test", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	primary := t.TempDir()
	gitIn(primary, "init", "-q")
	gitIn(primary, "commit", "-q", "--allow-empty", "-m", "init")
	linked := filepath.Join(t.TempDir(), "linked")
	gitIn(primary, "worktree", "add", "-q", linked, "-b", "side")
	layout, err := config.ResolveLayout(primary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(layout.LocalConfigPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.LocalConfigPath, []byte(homeBody), 0o600); err != nil {
		t.Fatal(err)
	}
	return linked
}

// With nothing committed, a claim in a linked worktree follows the identity in
// the repository's home-local config layer, without --repo naming the primary.
func TestCfgHomeLocalIdentityWhenNoneCommitted(t *testing.T) {
	linked := cfgGitWorktree(t, cfgServerBody)
	r := cfgServerRunner(cfgMatching("db.example.test", "3307"), cfgDirty)
	res := CommitConfigured(r, cfgRequest(PointClaim, linked))
	if !res.Durable || !res.Committed || res.Pushed || res.Reason != "" || called(r, "bd", "dolt", "commit") != 1 {
		t.Errorf("server: %+v calls=%v", res, r.Calls)
	}

	linked = cfgGitWorktree(t, cfgLocalBody)
	r = newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	res = CommitConfigured(r, cfgRequest(PointClaim, linked))
	if !res.Durable || !res.Committed || res.Mode != ModeEmbedded {
		t.Errorf("local: %+v calls=%v", res, r.Calls)
	}
}

// A committed identity wins: a home-local one contradicting it halts with
// identity-invalid before any bd command, and the committed probe rule applies.
func TestCfgCommittedIdentityWinsOverHomeLocal(t *testing.T) {
	linked := cfgGitWorktree(t, cfgLocalBody)
	if err := os.MkdirAll(filepath.Join(linked, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".agents", "scheduler.toml"), []byte(cfgServerBody), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	res := CommitConfigured(r, cfgRequest(PointClaim, linked))
	if res.Durable || res.Committed || res.Reason != "identity-invalid" || len(r.Calls) != 0 ||
		len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0], "contradicts") {
		t.Errorf("%+v calls=%v", res, r.Calls)
	}
}
