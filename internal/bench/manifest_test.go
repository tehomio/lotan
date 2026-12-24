package bench_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/bench"
)

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const manifest = `schema_version = 1
dataset_id = "demo"
dataset_version = "1"
`

func task(id, tier, fixture, expect string) string {
	return `id = "` + id + `"
title = "t"
surface = "context"
tier = "` + tier + `"
prompt = "p"
timeout_s = 60
[fixture]
` + fixture + `
` + expect
}

const okExpect = "[expect.outcome]\ncontains = [\"x\"]\n"

func newDataset(t *testing.T, tasks map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write(t, root, "bench.toml", manifest)
	for id, body := range tasks {
		write(t, root, "tasks/"+id+".toml", body)
	}
	return root
}

func issuesOf(t *testing.T, root string, opts bench.ValidateOptions) []string {
	t.Helper()
	rep, err := bench.Validate(root, opts)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	var out []string
	for _, i := range rep.Issues {
		out = append(out, i.String())
	}
	return out
}

func wantIssue(t *testing.T, issues []string, task, substr string) {
	t.Helper()
	for _, s := range issues {
		if strings.Contains(s, task) && strings.Contains(s, substr) {
			return
		}
	}
	t.Fatalf("no issue naming %q containing %q in %q", task, substr, issues)
}

func TestInitScaffoldsDatasetThatValidates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My Bench")
	res, err := bench.Init(dir, bench.InitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) == 0 {
		t.Fatal("Init reported no files")
	}
	rep, err := bench.Validate(dir, bench.ValidateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("scaffold has issues: %v", rep.Issues)
	}
	if got := rep.Dataset.Manifest.DatasetID; got != "my-bench" {
		t.Fatalf("dataset id = %q, want my-bench", got)
	}
}

func TestInitRefusesToOverwriteUnlessForced(t *testing.T) {
	dir := t.TempDir()
	if _, err := bench.Init(dir, bench.InitOptions{DatasetID: "one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := bench.Init(dir, bench.InitOptions{DatasetID: "two"}); err == nil {
		t.Fatal("second Init without Force succeeded")
	}
	if _, err := bench.Init(dir, bench.InitOptions{DatasetID: "two", Force: true}); err != nil {
		t.Fatal(err)
	}
	d, err := bench.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d.Manifest.DatasetID != "two" {
		t.Fatalf("dataset id = %q, want two", d.Manifest.DatasetID)
	}
}

func TestLoadRefusesMalformedDatasets(t *testing.T) {
	cases := map[string]string{
		"bad toml":       "schema_version = ",
		"unknown key":    manifest + "surprise = true\n",
		"wrong schema":   strings.Replace(manifest, "= 1", "= 2", 1),
		"unknown guards": manifest + "[guardrails]\nmax_usd = 1\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			write(t, root, "bench.toml", body)
			if _, err := bench.Load(root); !errors.Is(err, bench.ErrInvalid) {
				t.Fatalf("Load err = %v, want ErrInvalid", err)
			}
		})
	}
	t.Run("malformed task", func(t *testing.T) {
		root := newDataset(t, map[string]string{"a": "id = ["})
		if _, err := bench.Validate(root, bench.ValidateOptions{}); !errors.Is(err, bench.ErrInvalid) {
			t.Fatalf("Validate err = %v, want ErrInvalid", err)
		}
	})
	t.Run("missing manifest", func(t *testing.T) {
		if _, err := bench.Load(t.TempDir()); !errors.Is(err, bench.ErrInvalid) {
			t.Fatalf("Load err = %v, want ErrInvalid", err)
		}
	})
}

func TestLoadAppliesDefaultsAndPartialGuardrails(t *testing.T) {
	root := newDataset(t, nil)
	write(t, root, "bench.toml", manifest+"[guardrails]\nmax_usd_delta_pct = 10.0\n")
	d, err := bench.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	m := d.Manifest
	if m.DefaultMatrix != bench.MatrixAblation4 || m.DefaultRepeats != 3 {
		t.Fatalf("defaults = %q/%d", m.DefaultMatrix, m.DefaultRepeats)
	}
	if m.Guardrails.MaxUSDDeltaPct != 10 || m.Guardrails.MaxTokenTaxPct != 30 || m.Guardrails.MinCacheHitRatio != 0.25 {
		t.Fatalf("guardrails = %+v", m.Guardrails)
	}
}

func TestValidateReportsFixtureDefectsByTask(t *testing.T) {
	root := newDataset(t, map[string]string{
		"ok":      task("ok", "micro", `dir = "fixtures/ok"`, okExpect),
		"escape":  task("escape", "micro", `dir = "../outside"`, okExpect),
		"missing": task("missing", "micro", `dir = "fixtures/nope"`, okExpect),
		"link":    task("link", "micro", `dir = "fixtures/link"`, okExpect),
		"file":    task("file", "micro", `dir = "fixtures/afile"`, okExpect),
	})
	write(t, root, "fixtures/ok/a.txt", "x")
	write(t, root, "fixtures/afile", "x")
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "fixtures", "link")); err != nil {
		t.Fatal(err)
	}
	issues := issuesOf(t, root, bench.ValidateOptions{})
	wantIssue(t, issues, "escape", "inside the dataset")
	wantIssue(t, issues, "missing", "does not exist")
	wantIssue(t, issues, "link", "outside the dataset")
	wantIssue(t, issues, "file", "not a directory")
	for _, s := range issues {
		if strings.Contains(s, "task ok ") {
			t.Fatalf("valid task flagged: %s", s)
		}
	}
}

func gitRepo(t *testing.T) (dir, sha string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir = t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	write(t, dir, "f.txt", "x")
	run("add", "f.txt")
	run("commit", "-q", "-m", "init")
	return dir, run("rev-parse", "HEAD")
}

func TestValidateChecksPinnedGitRefs(t *testing.T) {
	repo, sha := gitRepo(t)
	absent := strings.Repeat("a", 40)
	root := newDataset(t, map[string]string{
		"pinned":   task("pinned", "repo-worktree", `ref = "`+sha+`"`, okExpect),
		"short":    task("short", "repo-worktree", `ref = "`+sha[:12]+`"`, okExpect),
		"branch":   task("branch", "repo-worktree", `ref = "main"`, okExpect),
		"upper":    task("upper", "repo-worktree", `ref = "`+strings.ToUpper(sha)+`"`, okExpect),
		"unknown":  task("unknown", "repo-worktree", `ref = "`+absent+`"`, okExpect),
		"noref":    task("noref", "repo-worktree", ``, okExpect),
		"microref": task("microref", "micro", `ref = "`+sha+`"`, okExpect),
	})

	offline := issuesOf(t, root, bench.ValidateOptions{})
	for _, id := range []string{"short", "branch", "upper", "noref"} {
		wantIssue(t, offline, "task "+id+" ", "40-character")
	}
	wantIssue(t, offline, "microref", "only valid for tier")
	for _, s := range offline {
		if strings.Contains(s, "task pinned ") || strings.Contains(s, "task unknown ") {
			t.Fatalf("format-valid ref flagged without a repo: %s", s)
		}
	}

	withRepo := issuesOf(t, root, bench.ValidateOptions{RepoRoot: repo})
	wantIssue(t, withRepo, "task unknown ", "not a commit")
	for _, s := range withRepo {
		if strings.Contains(s, "task pinned ") {
			t.Fatalf("existing commit flagged: %s", s)
		}
	}
}

func rubricTask(digest string, weight string) string {
	d := ""
	if digest != "" {
		d = `digest = "` + digest + `"` + "\n"
	}
	return task("rub", "micro", ``, `[expect.rubric]
pass_threshold = 0.75
`+d+`[[expect.rubric.criteria]]
id = "c1"
pillar = "outcome"
description = "does the thing"
weight = `+weight+"\n")
}

func TestValidateChecksRubricDigest(t *testing.T) {
	root := newDataset(t, map[string]string{"rub": rubricTask("", "1.0")})
	rep, err := bench.Validate(root, bench.ValidateOptions{})
	if err != nil || !rep.OK() {
		t.Fatalf("unpinned rubric: err=%v issues=%v", err, rep.Issues)
	}
	digest := rep.Dataset.Tasks[0].Expect.Rubric.ComputeDigest()

	write(t, root, "tasks/rub.toml", rubricTask(digest, "1.0"))
	if issues := issuesOf(t, root, bench.ValidateOptions{}); len(issues) != 0 {
		t.Fatalf("matching digest flagged: %v", issues)
	}

	// Editing the rubric after pinning is drift.
	write(t, root, "tasks/rub.toml", rubricTask(digest, "2.0"))
	wantIssue(t, issuesOf(t, root, bench.ValidateOptions{}), "rub", "digest")
}

func TestValidateRejectsBadRubricAndExpectations(t *testing.T) {
	bad := task("bad", "micro", ``, `[expect.outcome]
regex = ["("]
[[expect.outcome.code_graders]]
id = "g"
command = []
timeout_s = 0
[expect.rubric]
pass_threshold = 0
`)
	empty := task("empty", "micro", ``, ``)
	root := newDataset(t, map[string]string{"bad": bad, "empty": empty})
	issues := issuesOf(t, root, bench.ValidateOptions{})
	wantIssue(t, issues, "bad", "does not compile")
	wantIssue(t, issues, "bad", "needs a command")
	wantIssue(t, issues, "bad", "pass_threshold")
	wantIssue(t, issues, "bad", "at least one criterion")
	wantIssue(t, issues, "empty", "at least one assertion")
}

func TestValidateChecksTaskIdentity(t *testing.T) {
	root := newDataset(t, map[string]string{
		"wrongname": task("other", "micro", ``, okExpect),
		"persona":   strings.Replace(task("persona", "micro", ``, okExpect), `"context"`, `"persona"`, 1),
	})
	issues := issuesOf(t, root, bench.ValidateOptions{})
	wantIssue(t, issues, "other", "file name")
	wantIssue(t, issues, "persona", "[persona]")
}

func TestValidateChecksSnapshots(t *testing.T) {
	root := newDataset(t, map[string]string{"a": task("a", "micro", ``, okExpect)})
	write(t, root, "snapshots/good.json", `{"schema":"lotan.bench.snapshot/v1","snapshot_id":"good","dataset_id":"demo"}`)
	write(t, root, "snapshots/legacy.json", `{"schema":"shachar.bench.snapshot/v1","snapshot_id":"legacy","dataset_id":"demo"}`)
	write(t, root, "snapshots/junk.json", `{`)
	write(t, root, "snapshots/old.json", `{"schema":"v0","snapshot_id":"old","dataset_id":"demo"}`)
	write(t, root, "snapshots/renamed.json", `{"schema":"lotan.bench.snapshot/v1","snapshot_id":"x","dataset_id":"demo"}`)
	write(t, root, "snapshots/foreign.json", `{"schema":"lotan.bench.snapshot/v1","snapshot_id":"foreign","dataset_id":"other"}`)
	issues := issuesOf(t, root, bench.ValidateOptions{})
	if len(issues) != 5 {
		t.Fatalf("issues = %q, want 5 (everything but the good snapshot)", issues)
	}
	for _, f := range []string{"junk", "old", "legacy", "renamed", "foreign"} {
		wantIssue(t, issues, "snapshots/"+f+".json", "")
	}
}

func TestValidateChecksManifestMatrices(t *testing.T) {
	root := newDataset(t, map[string]string{"a": task("a", "micro", ``, okExpect)})
	write(t, root, "bench.toml", manifest+`default_matrix = "ghost"
[[matrices]]
name = "ablation-4"
[[matrices.arms]]
name = "x"
[[matrices.arms]]
name = "y"
[[matrices]]
name = "solo"
[[matrices.arms]]
name = "only"
`)
	issues := issuesOf(t, root, bench.ValidateOptions{})
	wantIssue(t, issues, "bench.toml", "built in")
	wantIssue(t, issues, "bench.toml", "at least 2 arms")
	wantIssue(t, issues, "bench.toml", "ghost")
}

func TestManifestSignTestGuardrailAndJudgeModel(t *testing.T) {
	root := newDataset(t, map[string]string{"a": task("a", "micro", `dir = "fixtures/a"`, okExpect)})
	write(t, root, "fixtures/a/f.txt", "x")
	d, err := bench.Load(root)
	if err != nil || d.Manifest.Guardrails.MaxSignTestP != 0.10 || d.Manifest.DefaultJudgeModel != "" {
		t.Fatalf("defaults = %+v, %v", d.Manifest, err)
	}
	write(t, root, "bench.toml", manifest+"default_judge_model = \"anthropic/claude-sonnet-5-5\"\n[guardrails]\nmax_sign_test_p = 1.0\n")
	if d, err = bench.Load(root); err != nil || d.Manifest.DefaultJudgeModel != "anthropic/claude-sonnet-5-5" || d.Manifest.Guardrails.MaxSignTestP != 1 {
		t.Fatalf("parsed = %+v, %v", d.Manifest, err)
	}
	for _, bad := range []string{"0", "-0.1", "1.5"} {
		write(t, root, "bench.toml", manifest+"[guardrails]\nmax_sign_test_p = "+bad+"\n")
		wantIssue(t, issuesOf(t, root, bench.ValidateOptions{}), "", "guardrails.max_sign_test_p")
	}
}

func TestValidateManifestKindAndRegressionMeta(t *testing.T) {
	t.Run("valid release-regression dataset with deterministic, agentic, and graduated tasks", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "bench.toml", manifest+"kind = \"release-regression\"\n")
		write(t, root, "fixtures/lotan-a/replay.sh", "#!/bin/sh\nexit 0\n")
		write(t, root, "tasks/lotan-a.toml", task("lotan-a", "micro", `dir = "fixtures/lotan-a"`, okExpect)+`
[regression]
bead_id = "lotan-a"
commit_sha = "0123456789abcdef0123456789abcdef01234567"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
components = ["hubsupervisor", "defects"]
created_at = "2026-12-22T00:00:00Z"
replay_command = ["fixtures/lotan-a/replay.sh"]
`)
		write(t, root, "tasks/lotan-b.toml", task("lotan-b", "repo-worktree", `ref = "0123456789abcdef0123456789abcdef01234567"`, okExpect)+`
[regression]
bead_id = "lotan-b"
escaped_version = "v0.14.7"
regression_tier = "agentic"
status = "graduated"
graduated_test = "internal/bench.TestExample"
risk_weight = 9
`)
		rep, err := bench.Validate(root, bench.ValidateOptions{})
		if err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if !rep.OK() {
			t.Fatalf("unexpected issues: %v", rep.Issues)
		}
		if rep.Dataset.Manifest.Kind != bench.KindReleaseRegression {
			t.Fatalf("kind = %q, want %q", rep.Dataset.Manifest.Kind, bench.KindReleaseRegression)
		}
		if got := rep.Dataset.Tasks[0].Regression.RiskWeight; got != bench.DefaultRegressionRiskWeight {
			t.Fatalf("default risk_weight = %d, want %d", got, bench.DefaultRegressionRiskWeight)
		}
	})

	t.Run("rejects invalid kind and regression metadata defects", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "bench.toml", manifest+"kind = \"unknown-kind\"\n")
		write(t, root, "tasks/bad.toml", task("bad", "micro", ``, okExpect)+`
[regression]
bead_id = "BAD ID"
commit_sha = "not-a-sha"
escaped_version = ""
regression_tier = "deterministic"
status = "graduated"
graduated_test = ""
risk_weight = 0
created_at = "not-rfc3339"
components = [""]
replay_command = ["../escape.sh"]
`)
		issues := issuesOf(t, root, bench.ValidateOptions{})
		wantIssue(t, issues, "bench.toml", "kind")
		wantIssue(t, issues, "bad", "regression.bead_id")
		wantIssue(t, issues, "bad", "regression.commit_sha")
		wantIssue(t, issues, "bad", "regression.escaped_version")
		wantIssue(t, issues, "bad", "regression.graduated_test")
		wantIssue(t, issues, "bad", "regression.risk_weight")
		wantIssue(t, issues, "bad", "regression.created_at")
		wantIssue(t, issues, "bad", "regression.components")
		wantIssue(t, issues, "bad", "regression.replay_command[0]")
	})

	t.Run("release-regression dataset requires [regression] and tier-a replay_command", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "bench.toml", manifest+"kind = \"release-regression\"\n")
		write(t, root, "tasks/missing-reg.toml", task("missing-reg", "micro", ``, okExpect))
		write(t, root, "tasks/missing-replay.toml", task("missing-replay", "micro", ``, okExpect)+`
[regression]
bead_id = "missing-replay"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
`)
		issues := issuesOf(t, root, bench.ValidateOptions{})
		wantIssue(t, issues, "missing-reg", "requires a [regression] table")
		wantIssue(t, issues, "missing-replay", "regression.replay_command is required")
	})
}
