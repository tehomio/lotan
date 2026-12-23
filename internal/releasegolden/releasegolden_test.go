package releasegolden_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/releasegolden"
)

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func writeFile(t *testing.T, root, rel, body string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func initGitRepo(t *testing.T) (repo string, headSHA string) {
	t.Helper()
	repo = t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	writeFile(t, repo, "README.md", "hello\n", 0o644)
	run("add", ".")
	run("commit", "-q", "-m", "init")
	return repo, run("rev-parse", "HEAD")
}

func TestRunTierADeterministicReplayAndScrubbedEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-must-not-leak")

	root := t.TempDir()
	writeFile(t, root, "bench.toml", `schema_version = 1
dataset_id = "release-regression"
dataset_version = "1"
kind = "release-regression"
`, 0o644)

	writeFile(t, root, "fixtures/pass-task/data.txt", "fixture-ok\n", 0o644)
	writeFile(t, root, "fixtures/pass-task/replay.sh", `#!/bin/sh
set -eu
test -f data.txt
test "${LOTAN_RC_BIN}" = "/rc/lotan"
test "${LOTAN_RC_SERVER_BIN}" = "/rc/lotan-server"
test "${LOTAN_RC_VERSION}" = "v0.19.0-rc.1"
test "${LOTAN_RC_SHA}" = "0123456789abcdef0123456789abcdef01234567"
if [ -n "${ANTHROPIC_API_KEY:-}" ]; then
  echo "LEAKED_KEY" >&2
  exit 9
fi
echo "marker" > graded.txt
echo "replay-pass"
`, 0o755)
	writeFile(t, root, "tasks/pass-task.toml", `id = "pass-task"
title = "passing deterministic replay"
surface = "cross-surface"
tier = "micro"
prompt = "replay"
timeout_s = 30
[fixture]
dir = "fixtures/pass-task"
[regression]
bead_id = "pass-task"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
replay_command = ["fixtures/pass-task/replay.sh"]
[expect.outcome]
contains = ["replay-pass"]
[[expect.outcome.code_graders]]
id = "check-marker"
command = ["test", "-f", "graded.txt"]
timeout_s = 10
`, 0o644)

	writeFile(t, root, "fixtures/grad-task/replay.sh", "#!/bin/sh\nexit 1\n", 0o755)
	writeFile(t, root, "tasks/grad-task.toml", `id = "grad-task"
title = "graduated task must be skipped"
surface = "cross-surface"
tier = "micro"
prompt = "replay"
timeout_s = 30
[fixture]
dir = "fixtures/grad-task"
[regression]
bead_id = "grad-task"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "graduated"
graduated_test = "internal/foo.TestBar"
replay_command = ["fixtures/grad-task/replay.sh"]
[expect.outcome]
contains = ["ok"]
`, 0o644)

	d, err := bench.Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Timeout > 5m is refused fail-closed.
	if _, err := releasegolden.RunTierA(context.Background(), d, releasegolden.TierAOptions{
		Timeout: 6 * time.Minute,
	}); !errors.Is(err, evalcore.ErrRefused) {
		t.Fatalf("Timeout > 5m err = %v, want ErrRefused", err)
	}

	rep, err := releasegolden.RunTierA(context.Background(), d, releasegolden.TierAOptions{
		RCBin:       "/rc/lotan",
		RCServerBin: "/rc/lotan-server",
		RCVersion:   "v0.19.0-rc.1",
		RCSHA:       testSHA,
		Timeout:     time.Minute,
	})
	if err != nil {
		t.Fatalf("RunTierA: %v", err)
	}
	if rep.Schema != releasegolden.RunSchema || rep.Tier != bench.RegressionTierDeterministic {
		t.Fatalf("schema/tier = %q/%q", rep.Schema, rep.Tier)
	}
	if rep.Status != releasegolden.RunStatusPassed || rep.TasksTotal != 1 || rep.Passed != 1 || rep.Failed != 0 || rep.CostUSD != 0 {
		t.Fatalf("report = %+v, want 1/1 passed with 0 cost", rep)
	}
	if len(rep.Results) != 1 || len(rep.Results[0].Graders) != 1 || !rep.Results[0].Graders[0].Passed {
		t.Fatalf("results = %+v, want passing grader", rep.Results)
	}

	// Failing replay fails closed.
	writeFile(t, root, "fixtures/fail-task/replay.sh", "#!/bin/sh\necho boom >&2\nexit 7\n", 0o755)
	writeFile(t, root, "tasks/fail-task.toml", `id = "fail-task"
title = "failing deterministic replay"
surface = "cross-surface"
tier = "micro"
prompt = "replay"
timeout_s = 30
[fixture]
dir = "fixtures/fail-task"
[regression]
bead_id = "fail-task"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
replay_command = ["fixtures/fail-task/replay.sh"]
[expect.outcome]
contains = ["ok"]
`, 0o644)
	d2, err := bench.Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	rep2, err := releasegolden.RunTierA(context.Background(), d2, releasegolden.TierAOptions{
		RCBin: "/rc/lotan", RCServerBin: "/rc/lotan-server", RCVersion: "v0.19.0-rc.1", RCSHA: testSHA,
	})
	if err != nil {
		t.Fatalf("RunTierA with failure: %v", err)
	}
	if rep2.Status != releasegolden.RunStatusFailed || rep2.TasksTotal != 2 || rep2.Passed != 1 || rep2.Failed != 1 {
		t.Fatalf("rep2 = %+v, want 1 pass 1 fail", rep2)
	}
}

func TestRunTierARepoWorktree(t *testing.T) {
	repo, headSHA := initGitRepo(t)
	root := t.TempDir()
	writeFile(t, root, "bench.toml", `schema_version = 1
dataset_id = "release-regression"
dataset_version = "1"
kind = "release-regression"
`, 0o644)
	writeFile(t, root, "fixtures/wt-task/replay.sh", "#!/bin/sh\ntest -f README.md\n", 0o755)
	writeFile(t, root, "tasks/wt-task.toml", `id = "wt-task"
title = "worktree deterministic replay"
surface = "cross-surface"
tier = "repo-worktree"
prompt = "replay"
timeout_s = 30
[fixture]
ref = "`+headSHA+`"
[regression]
bead_id = "wt-task"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
replay_command = ["fixtures/wt-task/replay.sh"]
[expect.outcome]
[[expect.outcome.code_graders]]
id = "readme-present"
command = ["test", "-f", "README.md"]
timeout_s = 10
`, 0o644)

	d, err := bench.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := releasegolden.RunTierA(context.Background(), d, releasegolden.TierAOptions{RepoRoot: repo})
	if err != nil {
		t.Fatalf("RunTierA worktree: %v", err)
	}
	if rep.Status != releasegolden.RunStatusPassed || rep.Passed != 1 {
		t.Fatalf("rep = %+v, want passed", rep)
	}
}

func TestSelectTierBSliceDeterministicRanking(t *testing.T) {
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	mkTask := func(id, tier, status string, risk int, comps []string, created string) bench.Task {
		return bench.Task{
			ID: id,
			Regression: &bench.RegressionMeta{
				BeadID:         id,
				RegressionTier: tier,
				Status:         status,
				RiskWeight:     risk,
				Components:     comps,
				CreatedAt:      created,
			},
		}
	}

	tasks := []bench.Task{
		// Excluded: deterministic and graduated.
		mkTask("det-1", bench.RegressionTierDeterministic, bench.RegressionStatusActive, 10, []string{"bench"}, "2026-12-22T00:00:00Z"),
		mkTask("grad-1", bench.RegressionTierAgentic, bench.RegressionStatusGraduated, 10, []string{"bench"}, "2026-12-22T00:00:00Z"),
		// High risk (9*10=90), no component match, old (>90d => 0) => 90.
		mkTask("old-high", bench.RegressionTierAgentic, bench.RegressionStatusActive, 9, []string{"other"}, "2026-01-01T00:00:00Z"),
		// Medium risk (7*10=70) + component match (20) + today recency (15) => 105.
		mkTask("matched-new", bench.RegressionTierAgentic, bench.RegressionStatusActive, 7, []string{"hubsupervisor"}, "2026-12-22T00:00:00Z"),
		// Tie on priority (8*10=80, old => 0): newer created_at wins; same created_at -> ID ASC.
		mkTask("tie-b", bench.RegressionTierAgentic, bench.RegressionStatusActive, 8, nil, "2026-06-01T00:00:00Z"),
		mkTask("tie-a", bench.RegressionTierAgentic, bench.RegressionStatusActive, 8, nil, "2026-06-01T00:00:00Z"),
		mkTask("tie-newer", bench.RegressionTierAgentic, bench.RegressionStatusActive, 8, nil, "2026-07-01T00:00:00Z"),
	}

	changed := []string{"internal/hubsupervisor/release_pipeline.go"}
	all := releasegolden.SelectTierBSlice(tasks, changed, 0, now)
	wantOrder := []string{"matched-new", "old-high", "tie-newer", "tie-a", "tie-b"}
	if len(all) != len(wantOrder) {
		t.Fatalf("len = %d, want %d: %+v", len(all), len(wantOrder), all)
	}
	for i, wantID := range wantOrder {
		if all[i].TaskID != wantID {
			t.Errorf("pos %d = %q (prio %d), want %q", i, all[i].TaskID, all[i].Priority, wantID)
		}
	}
	if all[0].Priority != 105 || !all[0].ComponentMatch || all[0].RecencyBonus != 15 {
		t.Errorf("top task breakdown = %+v, want prio=105 match=true recency=15", all[0])
	}

	capped := releasegolden.SelectTierBSlice(tasks, changed, 2, now)
	if len(capped) != 2 || capped[0].TaskID != "matched-new" || capped[1].TaskID != "old-high" {
		t.Fatalf("capped slice = %+v, want [matched-new, old-high]", capped)
	}
}

func TestRunTierBApprovalSlicingPersistenceAndCostCap(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()
	writeFile(t, repo, "AGENTS.md", "# test\n", 0o644)
	writeFile(t, root, "bench.toml", `schema_version = 1
dataset_id = "release-regression"
dataset_version = "1"
kind = "release-regression"
`, 0o644)
	for _, id := range []string{"ag-1", "ag-2", "ag-3"} {
		writeFile(t, root, "tasks/"+id+".toml", `id = "`+id+`"
title = "agentic `+id+`"
surface = "cross-surface"
tier = "repo-worktree"
prompt = "fix `+id+`"
timeout_s = 60
[fixture]
ref = "`+testSHA+`"
[regression]
bead_id = "`+id+`"
commit_sha = "`+testSHA+`"
escaped_version = "v0.14.7"
regression_tier = "agentic"
status = "active"
components = ["bench"]
risk_weight = 7
created_at = "2026-12-20T00:00:00Z"
[expect.outcome]
[[expect.outcome.code_graders]]
id = "g"
command = ["true"]
timeout_s = 10
`, 0o644)
	}
	d, err := bench.Load(root)
	if err != nil {
		t.Fatal(err)
	}

	prices := pricing.PriceTable{Version: "test", Currency: "USD", Prices: []pricing.Price{
		{Provider: "anthropic", Model: "anthropic/claude-sonnet-5-5", Input: 1000, Output: 1000},
	}}
	binding := bench.ModelBinding{Tier: "balanced", Provider: "anthropic", Model: "anthropic/claude-sonnet-5-5"}

	t.Run("refuses without ApproveModelRun", func(t *testing.T) {
		r := &fakeRunner{pass: true}
		_, err := releasegolden.RunTierB(context.Background(), d, releasegolden.TierBOptions{
			ApproveModelRun: false,
			Runner:          r,
			Binding:         binding,
			RepoRoot:        repo,
			Prices:          &prices,
		})
		if !errors.Is(err, evalcore.ErrRefused) {
			t.Fatalf("err = %v, want ErrRefused", err)
		}
		if r.count() != 0 {
			t.Fatalf("started %d trials without approval", r.count())
		}
	})

	t.Run("slices to MaxTasks and persists to bench.Store", func(t *testing.T) {
		store, err := bench.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()

		r := &fakeRunner{pass: true, usage: evalcore.Usage{Input: 100, Output: 50, TotalTokens: 150}}
		rep, err := releasegolden.RunTierB(context.Background(), d, releasegolden.TierBOptions{
			ApproveModelRun: true,
			Runner:          r,
			Binding:         binding,
			RepoRoot:        repo,
			MaxTasks:        2,
			MaxCostUSD:      5.0,
			Repeats:         1,
			Parallel:        1,
			Prices:          &prices,
			Store:           store,
			RunID:           "golden-run-1",
		})
		if err != nil {
			t.Fatalf("RunTierB: %v", err)
		}
		if rep.Schema != releasegolden.RunSchema || rep.Status != releasegolden.RunStatusPassed || rep.TasksTotal != 2 || rep.Passed != 2 {
			t.Fatalf("report = %+v, want 2/2 passed", rep)
		}
		if _, err := store.GetRun(context.Background(), "golden-run-1"); err != nil {
			t.Fatalf("GetRun: %v", err)
		}
	})

	t.Run("halts unstarted trials when MaxCostUSD is reached", func(t *testing.T) {
		r := &fakeRunner{pass: true, usage: evalcore.Usage{Input: 1000, Output: 500, TotalTokens: 1500}}
		// At $1000/M tokens, 1500 tokens = $1.50 per trial. MaxCostUSD = $1.00 trips after trial 1.
		rep, err := releasegolden.RunTierB(context.Background(), d, releasegolden.TierBOptions{
			ApproveModelRun: true,
			Runner:          r,
			Binding:         binding,
			RepoRoot:        repo,
			MaxTasks:        3,
			MaxCostUSD:      1.0,
			Repeats:         1,
			Parallel:        1,
			Prices:          &prices,
		})
		if err != nil {
			t.Fatalf("RunTierB: %v", err)
		}
		if rep.Status != bench.RunBudgetExceeded {
			t.Fatalf("status = %q, want %q", rep.Status, bench.RunBudgetExceeded)
		}
		if r.count() >= 6 {
			t.Fatalf("started %d trials, expected budget cap to halt unstarted trials", r.count())
		}
	})

	t.Run("empty active Tier B selection returns skipped, not passed", func(t *testing.T) {
		emptyRoot := t.TempDir()
		writeFile(t, emptyRoot, "bench.toml", `schema_version = 1
dataset_id = "release-regression"
dataset_version = "1"
kind = "release-regression"
`, 0o644)
		writeFile(t, emptyRoot, "fixtures/det-only/replay.sh", "#!/bin/sh\nexit 0\n", 0o755)
		writeFile(t, emptyRoot, "tasks/det-only.toml", `id = "det-only"
title = "deterministic only"
surface = "cross-surface"
tier = "micro"
prompt = "replay"
timeout_s = 30
[fixture]
dir = "fixtures/det-only"
[regression]
bead_id = "det-only"
escaped_version = "v0.14.7"
regression_tier = "deterministic"
status = "active"
replay_command = ["fixtures/det-only/replay.sh"]
[expect.outcome]
contains = [""]
`, 0o644)
		emptyDS, err := bench.Load(emptyRoot)
		if err != nil {
			t.Fatalf("Load empty Tier B dataset: %v", err)
		}
		r := &fakeRunner{pass: true}
		rep, err := releasegolden.RunTierB(context.Background(), emptyDS, releasegolden.TierBOptions{
			ApproveModelRun: true,
			Runner:          r,
			Binding:         binding,
			RepoRoot:        repo,
			Prices:          &prices,
		})
		if err != nil {
			t.Fatalf("RunTierB empty: %v", err)
		}
		if rep.Status != releasegolden.RunStatusSkipped || rep.TasksTotal != 0 || rep.Passed != 0 {
			t.Fatalf("empty Tier B report = %+v, want status=%q tasks_total=0", rep, releasegolden.RunStatusSkipped)
		}
		if r.count() != 0 {
			t.Fatalf("started %d trials on empty Tier B selection", r.count())
		}
	})
}

func TestScaffoldAndGraduateTaskLifecycle(t *testing.T) {
	datasetRoot := t.TempDir()
	now := func() time.Time { return time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC) }

	// Scaffold a deterministic task into a fresh directory.
	detRes, err := releasegolden.ScaffoldTask(releasegolden.ScaffoldOptions{
		DatasetRoot:    datasetRoot,
		BeadID:         "lotan-ymbx",
		CommitSHA:      testSHA,
		EscapedVersion: "v0.14.7",
		Tier:           bench.RegressionTierDeterministic,
		Title:          "Duplicate defect filing race",
		Components:     []string{"hubsupervisor", "defects"},
		RiskWeight:     8,
		Now:            now,
	})
	if err != nil {
		t.Fatalf("ScaffoldTask deterministic: %v", err)
	}
	if detRes.TaskID != "lotan-ymbx" || detRes.TaskFile != "tasks/lotan-ymbx.toml" {
		t.Fatalf("detRes = %+v", detRes)
	}

	// Duplicate scaffold without Force is refused.
	if _, err := releasegolden.ScaffoldTask(releasegolden.ScaffoldOptions{
		DatasetRoot:    datasetRoot,
		BeadID:         "lotan-ymbx",
		EscapedVersion: "v0.14.7",
		Tier:           bench.RegressionTierDeterministic,
		Title:          "Duplicate",
		Now:            now,
	}); err == nil {
		t.Fatal("expected error scaffolding existing task without Force")
	}

	// Scaffold an agentic task.
	if _, err := releasegolden.ScaffoldTask(releasegolden.ScaffoldOptions{
		DatasetRoot:    datasetRoot,
		BeadID:         "lotan-kaln",
		CommitSHA:      testSHA,
		EscapedVersion: "v0.14.7",
		Tier:           bench.RegressionTierAgentic,
		Title:          "Agentic regression replay",
		Components:     []string{"cli"},
		Now:            now,
	}); err != nil {
		t.Fatalf("ScaffoldTask agentic: %v", err)
	}

	// Graduate the deterministic task and confirm validation passes and Tier A skips it.
	gradRes, err := releasegolden.GraduateTask(releasegolden.GraduateOptions{
		DatasetRoot:   datasetRoot,
		TaskID:        "lotan-ymbx",
		GraduatedTest: "internal/hubsupervisor.TestDefectsNoDuplicate",
	})
	if err != nil {
		t.Fatalf("GraduateTask: %v", err)
	}
	if gradRes.Status != bench.RegressionStatusGraduated || gradRes.GraduatedTest != "internal/hubsupervisor.TestDefectsNoDuplicate" {
		t.Fatalf("gradRes = %+v", gradRes)
	}

	d, err := bench.Load(datasetRoot)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tierARep, err := releasegolden.RunTierA(context.Background(), d, releasegolden.TierAOptions{})
	if err != nil {
		t.Fatalf("RunTierA: %v", err)
	}
	if tierARep.TasksTotal != 0 {
		t.Fatalf("graduated task should be skipped by Tier A, got TasksTotal=%d", tierARep.TasksTotal)
	}
}
