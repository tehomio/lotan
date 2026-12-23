package releasegolden

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

var (
	taskIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	sha40RE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ScaffoldOptions configures ScaffoldTask.
type ScaffoldOptions struct {
	// DatasetRoot is the release-regression dataset directory
	// (e.g. ".agents/benchmarks/release-regression").
	DatasetRoot string
	// BeadID is the confirmed bug bead ID (also the task ID and file stem).
	BeadID string
	// CommitSHA is a 40-char lowercase hex commit SHA (required for agentic
	// tasks; optional provenance for deterministic micro tasks).
	CommitSHA string
	// EscapedVersion is the version in which the bug escaped (e.g. "v0.14.7").
	EscapedVersion string
	// Tier is "deterministic" (Tier A) or "agentic" (Tier B).
	Tier string
	// Title is the human-readable regression summary.
	Title string
	// Components are optional subsystem tags for Tier B slicing.
	Components []string
	// RiskWeight is 1..10 (0 defaults to bench.DefaultRegressionRiskWeight = 5).
	RiskWeight int
	// RepoRoot, when non-empty, is passed to bench.Validate to verify git refs.
	RepoRoot string
	// Now stamps created_at; nil uses time.Now.
	Now func() time.Time
	// Force overwrites an existing task file and starter fixture.
	Force bool
}

// ScaffoldResult reports the files created by ScaffoldTask.
type ScaffoldResult struct {
	TaskID   string   `json:"task_id"`
	TaskFile string   `json:"task_file"`
	Files    []string `json:"files"`
}

// ScaffoldTask writes a validated regression task TOML (and starter Tier A
// replay script when Tier == "deterministic") under opts.DatasetRoot and
// immediately runs bench.Validate.
func ScaffoldTask(opts ScaffoldOptions) (ScaffoldResult, error) {
	if strings.TrimSpace(opts.DatasetRoot) == "" {
		return ScaffoldResult{}, errors.New("dataset root is required")
	}
	if !taskIDRE.MatchString(opts.BeadID) {
		return ScaffoldResult{}, fmt.Errorf("bead_id %q must match %s", opts.BeadID, taskIDRE)
	}
	if strings.TrimSpace(opts.EscapedVersion) == "" {
		return ScaffoldResult{}, errors.New("escaped_version is required")
	}
	if strings.TrimSpace(opts.Title) == "" {
		return ScaffoldResult{}, errors.New("title is required")
	}
	if opts.Tier != bench.RegressionTierDeterministic && opts.Tier != bench.RegressionTierAgentic {
		return ScaffoldResult{}, fmt.Errorf("tier %q must be %q or %q", opts.Tier, bench.RegressionTierDeterministic, bench.RegressionTierAgentic)
	}
	riskWeight := opts.RiskWeight
	if riskWeight == 0 {
		riskWeight = bench.DefaultRegressionRiskWeight
	}
	if riskWeight < bench.MinRegressionRiskWeight || riskWeight > bench.MaxRegressionRiskWeight {
		return ScaffoldResult{}, fmt.Errorf("risk_weight %d must be within [%d, %d]", riskWeight, bench.MinRegressionRiskWeight, bench.MaxRegressionRiskWeight)
	}
	if opts.Tier == bench.RegressionTierAgentic {
		if !sha40RE.MatchString(opts.CommitSHA) {
			return ScaffoldResult{}, fmt.Errorf("commit_sha %q must be a 40-character lowercase hex SHA for agentic tasks", opts.CommitSHA)
		}
	} else if opts.CommitSHA != "" && !sha40RE.MatchString(opts.CommitSHA) {
		return ScaffoldResult{}, fmt.Errorf("commit_sha %q must be a 40-character lowercase hex SHA", opts.CommitSHA)
	}

	var components []string
	for _, c := range opts.Components {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			components = append(components, trimmed)
		}
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	createdAt := nowFn().UTC().Format(time.RFC3339)

	taskRel := filepath.ToSlash(filepath.Join("tasks", opts.BeadID+".toml"))
	taskPath := filepath.Join(opts.DatasetRoot, "tasks", opts.BeadID+".toml")
	if !opts.Force {
		if _, err := os.Stat(taskPath); err == nil {
			return ScaffoldResult{}, fmt.Errorf("task %s already exists at %s (pass --force to overwrite)", opts.BeadID, taskPath)
		}
	}

	var createdFiles []string
	var createdPaths []string
	rollback := func() {
		if opts.Force {
			return
		}
		for i := len(createdPaths) - 1; i >= 0; i-- {
			_ = os.Remove(createdPaths[i])
		}
	}

	manifestPath := filepath.Join(opts.DatasetRoot, "bench.toml")
	if _, err := os.Stat(manifestPath); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(opts.DatasetRoot, 0o755); err != nil {
			return ScaffoldResult{}, err
		}
		manifestBody := "schema_version = 1\n" +
			"dataset_id = \"release-regression\"\n" +
			"dataset_version = \"1\"\n" +
			"kind = \"release-regression\"\n" +
			"default_repeats = 1\n"
		if err := os.WriteFile(manifestPath, []byte(manifestBody), 0o644); err != nil {
			return ScaffoldResult{}, err
		}
		createdFiles = append(createdFiles, "bench.toml")
		createdPaths = append(createdPaths, manifestPath)
	}

	if err := os.MkdirAll(filepath.Dir(taskPath), 0o755); err != nil {
		rollback()
		return ScaffoldResult{}, err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "id = %s\n", strconv.Quote(opts.BeadID))
	fmt.Fprintf(&b, "title = %s\n", strconv.Quote(opts.Title))
	b.WriteString("surface = \"cross-surface\"\n")

	if opts.Tier == bench.RegressionTierDeterministic {
		fixtureDirRel := filepath.ToSlash(filepath.Join("fixtures", opts.BeadID))
		replayRel := filepath.ToSlash(filepath.Join("fixtures", opts.BeadID, "replay.sh"))
		replayPath := filepath.Join(opts.DatasetRoot, "fixtures", opts.BeadID, "replay.sh")
		if err := os.MkdirAll(filepath.Dir(replayPath), 0o755); err != nil {
			rollback()
			return ScaffoldResult{}, err
		}
		replayBody := fmt.Sprintf("#!/usr/bin/env bash\nset -euo pipefail\n# Deterministic regression replay for %s (%s)\n# Available env: LOTAN_RC_BIN, LOTAN_RC_SERVER_BIN, LOTAN_RC_VERSION, LOTAN_RC_SHA\necho \"replaying %s\"\n",
			opts.BeadID, opts.EscapedVersion, opts.BeadID)
		if err := os.WriteFile(replayPath, []byte(replayBody), 0o755); err != nil {
			rollback()
			return ScaffoldResult{}, err
		}
		createdFiles = append(createdFiles, replayRel)
		createdPaths = append(createdPaths, replayPath)

		b.WriteString("tier = \"micro\"\n")
		fmt.Fprintf(&b, "prompt = %s\n", strconv.Quote("Deterministic regression replay for "+opts.BeadID+": "+opts.Title))
		b.WriteString("timeout_s = 60\n\n")
		b.WriteString("[fixture]\n")
		fmt.Fprintf(&b, "dir = %s\n\n", strconv.Quote(fixtureDirRel))
		b.WriteString("[regression]\n")
		fmt.Fprintf(&b, "bead_id = %s\n", strconv.Quote(opts.BeadID))
		if opts.CommitSHA != "" {
			fmt.Fprintf(&b, "commit_sha = %s\n", strconv.Quote(opts.CommitSHA))
		}
		fmt.Fprintf(&b, "escaped_version = %s\n", strconv.Quote(opts.EscapedVersion))
		b.WriteString("regression_tier = \"deterministic\"\n")
		b.WriteString("status = \"active\"\n")
		b.WriteString("graduated_test = \"\"\n")
		fmt.Fprintf(&b, "components = %s\n", formatTOMLStringArray(components))
		fmt.Fprintf(&b, "risk_weight = %d\n", riskWeight)
		fmt.Fprintf(&b, "created_at = %s\n", strconv.Quote(createdAt))
		fmt.Fprintf(&b, "replay_command = [%s]\n\n", strconv.Quote(replayRel))
		b.WriteString("[expect.outcome]\n")
		b.WriteString("[[expect.outcome.code_graders]]\n")
		b.WriteString("id = \"replay-ok\"\n")
		b.WriteString("command = [\"true\"]\n")
		b.WriteString("timeout_s = 30\n")
	} else {
		b.WriteString("tier = \"repo-worktree\"\n")
		fmt.Fprintf(&b, "prompt = %s\n", strconv.Quote("Reproduce and fix regression "+opts.BeadID+": "+opts.Title))
		b.WriteString("timeout_s = 300\n\n")
		b.WriteString("[fixture]\n")
		fmt.Fprintf(&b, "ref = %s\n\n", strconv.Quote(opts.CommitSHA))
		b.WriteString("[regression]\n")
		fmt.Fprintf(&b, "bead_id = %s\n", strconv.Quote(opts.BeadID))
		fmt.Fprintf(&b, "commit_sha = %s\n", strconv.Quote(opts.CommitSHA))
		fmt.Fprintf(&b, "escaped_version = %s\n", strconv.Quote(opts.EscapedVersion))
		b.WriteString("regression_tier = \"agentic\"\n")
		b.WriteString("status = \"active\"\n")
		b.WriteString("graduated_test = \"\"\n")
		fmt.Fprintf(&b, "components = %s\n", formatTOMLStringArray(components))
		fmt.Fprintf(&b, "risk_weight = %d\n", riskWeight)
		fmt.Fprintf(&b, "created_at = %s\n\n", strconv.Quote(createdAt))
		b.WriteString("[expect.outcome]\n")
		b.WriteString("[[expect.outcome.code_graders]]\n")
		b.WriteString("id = \"verify-fix\"\n")
		b.WriteString("command = [\"go\", \"test\", \"./...\"]\n")
		b.WriteString("timeout_s = 120\n")
	}

	if err := os.WriteFile(taskPath, []byte(b.String()), 0o644); err != nil {
		rollback()
		return ScaffoldResult{}, err
	}
	createdFiles = append(createdFiles, taskRel)
	createdPaths = append(createdPaths, taskPath)

	rep, err := bench.Validate(opts.DatasetRoot, bench.ValidateOptions{RepoRoot: opts.RepoRoot})
	if err != nil {
		rollback()
		return ScaffoldResult{}, fmt.Errorf("validate scaffolded task: %w", err)
	}
	if !rep.OK() {
		rollback()
		msgs := make([]string, len(rep.Issues))
		for i, iss := range rep.Issues {
			msgs[i] = iss.String()
		}
		return ScaffoldResult{}, fmt.Errorf("scaffolded task failed validation: %s", strings.Join(msgs, "; "))
	}

	return ScaffoldResult{
		TaskID:   opts.BeadID,
		TaskFile: taskRel,
		Files:    createdFiles,
	}, nil
}

func formatTOMLStringArray(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
