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
)

const (
	cfgServerBody = "[tracker]\nshape = \"server\"\nserver_host = \"db.example.test\"\nserver_port = 3307\n"
	cfgMetadata   = `{"backend":"dolt","dolt_database":"beads"}`
	cfgLocalBody  = "[tracker]\nshape = \"local\"\n"
	cfgDirty      = `[{"table_name":"issues"}]`
	cfgEmbedded   = `{"mode":"embedded"}`
)

// cfgHome gives the test a private temporary HOME, so the user config layers
// CommitConfigured reads are never the real ~/.lotan.
func cfgHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// cfgWritePrivate writes body at path (0600) under 0700 directories, as the
// user-layer validator requires.
func cfgWritePrivate(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cfgUserLayer writes body into repo's user-wide layer,
// ~/.lotan/overlay/config.toml.
func cfgUserLayer(t *testing.T, repo, body string) {
	t.Helper()
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	cfgWritePrivate(t, filepath.Join(layout.UserLayerDir, "config.toml"), body)
}

// cfgMetadataIn writes bd's .beads/metadata.json into dir.
func cfgMetadataIn(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.TrackerMetadataRelPath), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cfgRepo makes a temp repository under a fresh HOME whose user layer
// (~/.lotan/overlay/config.toml) holds body (none when body is empty) and
// whose .beads/metadata.json names the database "beads"; it returns the
// repository's directory.
func cfgRepo(t *testing.T, body string) string {
	t.Helper()
	cfgHome(t)
	dir := t.TempDir()
	if body != "" {
		cfgUserLayer(t, dir, body)
	}
	cfgMetadataIn(t, dir, cfgMetadata)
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

// With no user layer setting a shape the identity is the built-in local one:
// an embedded bd commits best-effort and nothing touches a remote.
func TestCfgDefaultShapeIsLocal(t *testing.T) {
	for name, body := range map[string]string{
		"no user layer":      "",
		"interval only":      "[tracker]\ncommit_interval_seconds = 300\n",
		"host without shape": "[tracker]\nserver_host = \"h\"\n",
	} {
		r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
		res := CommitConfigured(r, cfgRequest(PointClaim, cfgRepo(t, body)))
		if !res.Durable || !res.Committed || res.Pushed || res.Reason != "" || res.Mode != ModeEmbedded {
			t.Errorf("%s: %+v", name, res)
		}
		for _, verb := range []string{"push", "pull", "remote"} {
			if called(r, "bd", "dolt", verb) != 0 {
				t.Errorf("%s: ran bd dolt %s", name, verb)
			}
		}
	}
}

func TestCfgInvalidIdentityHaltsWithoutCommands(t *testing.T) {
	for name, body := range map[string]string{
		"server without host": "[tracker]\nshape = \"server\"\nserver_port = 1\n",
		"malformed":           "[tracker\n",
		"case variant key":    "[tracker]\nShape = \"local\"\n",
		"upper host key":      "[tracker]\nshape = \"server\"\nSERVER_HOST = \"h\"\nserver_port = 1\n",
	} {
		r := newRunner()
		res := CommitConfigured(r, cfgRequest(PointHandoff, cfgRepo(t, body)))
		if res.Durable || res.Committed || res.Reason != "identity-invalid" || res.Mode != "" || len(r.Calls) != 0 {
			t.Errorf("%s: %+v calls=%v", name, res, r.Calls)
		}
		if len(res.Attempts) == 0 || !strings.Contains(res.Attempts[0], config.UserTrackerConfigHint) {
			t.Errorf("%s: attempts %v", name, res.Attempts)
		}
	}
}

// A server shape without bd's metadata cannot name its database: the claim
// halts identity-invalid, naming .beads/metadata.json, before any bd command.
func TestCfgServerShapeWithoutMetadataIsInvalid(t *testing.T) {
	repo := cfgRepo(t, cfgServerBody)
	if err := os.Remove(filepath.Join(repo, config.TrackerMetadataRelPath)); err != nil {
		t.Fatal(err)
	}
	r := newRunner()
	res := CommitConfigured(r, cfgRequest(PointClaim, repo))
	if res.Durable || res.Committed || res.Reason != "identity-invalid" || len(r.Calls) != 0 {
		t.Errorf("%+v calls=%v", res, r.Calls)
	}
	if len(res.Attempts) != 1 || !strings.Contains(res.Attempts[0], filepath.Join(repo, config.TrackerMetadataRelPath)) {
		t.Errorf("attempts %v, want them to name the missing metadata file", res.Attempts)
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
	if len(commit) != 1 || commit[0][len(commit[0])-1] != "lotan handoff: msg" {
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
	if len(res.Attempts) != 2 || !strings.Contains(res.Attempts[1], "db.example.test:3307, database beads") || !strings.Contains(res.Attempts[1], config.UserTrackerConfigHint) {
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
		want := [][]string{{"bd", "dolt", "status", "--json"}, {"bd", "dolt", "commit", "-m", "lotan " + string(p) + ": msg"}}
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
	if len(commit) != 1 || !slices.Equal(commit[0], []string{"bd", "dolt", "commit", "-m", "lotan claim tevel-x1: msg"}) {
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

// cfgGitWorktree makes a committed Git repository and a linked worktree of it
// under a fresh HOME, writes userBody into the user layer and metadata into the
// primary checkout's .beads/metadata.json, and returns the linked worktree.
func cfgGitWorktree(t *testing.T, userBody, metadata string) string {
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
	cfgUserLayer(t, primary, userBody)
	cfgMetadataIn(t, primary, metadata)
	return linked
}

// A claim in a linked worktree follows the user-level identity and takes the
// database from the primary checkout's untracked .beads/metadata.json.
func TestCfgLinkedWorktreeUsesThePrimaryCheckoutMetadata(t *testing.T) {
	linked := cfgGitWorktree(t, cfgServerBody, cfgMetadata)
	r := cfgServerRunner(cfgMatching("db.example.test", "3307"), cfgDirty)
	res := CommitConfigured(r, cfgRequest(PointClaim, linked))
	if !res.Durable || !res.Committed || res.Pushed || res.Reason != "" || called(r, "bd", "dolt", "commit") != 1 {
		t.Errorf("matching: %+v calls=%v", res, r.Calls)
	}

	linked = cfgGitWorktree(t, cfgServerBody, `{"dolt_database":"zaphon"}`)
	r = cfgServerRunner(cfgMatching("db.example.test", "3307"), cfgDirty)
	res = CommitConfigured(r, cfgRequest(PointClaim, linked))
	if res.Durable || res.Reason != "server-mismatch" || called(r, "bd", "dolt", "commit") != 0 {
		t.Errorf("another repository's database: %+v calls=%v", res, r.Calls)
	}
}

// A committed identity is retired: it neither applies nor halts, and the
// user layers' identity (here the built-in local one) does.
func TestCfgCommittedIdentityIsIgnored(t *testing.T) {
	repo := cfgRepo(t, "")
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lotan.toml"), []byte(cfgServerBody+"server_database = \"beads\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRunner().on(cfgEmbedded, 0, "bd", "dolt", "status")
	res := CommitConfigured(r, cfgRequest(PointClaim, repo))
	if !res.Durable || !res.Committed || res.Mode != ModeEmbedded || res.Reason != "" {
		t.Errorf("%+v calls=%v", res, r.Calls)
	}
}
