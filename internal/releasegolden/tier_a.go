package releasegolden

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
)

const (
	// RunSchema is the schema tag of a golden regression run report.
	RunSchema = "lotan.release.golden.run/v1"

	// DefaultTierATimeout is the default aggregate wall-clock cap for Tier A.
	DefaultTierATimeout = 5 * time.Minute
	// MaxTierATimeout is the hard aggregate wall-clock ceiling for Tier A.
	MaxTierATimeout = 5 * time.Minute

	// RunStatusPassed indicates all executed tasks passed.
	RunStatusPassed = "passed"
	// RunStatusFailed indicates one or more executed tasks failed.
	RunStatusFailed = "failed"
	// RunStatusSkipped indicates zero active tasks were selected so no trials ran.
	RunStatusSkipped = "skipped"

	maxTaskOutputBytes = 8 << 10
)

// RunReport is the lotan.release.golden.run/v1 document returned by RunTierA and RunTierB.
type RunReport struct {
	Schema     string       `json:"schema"`
	Tier       string       `json:"tier"`
	DatasetID  string       `json:"dataset_id"`
	RunID      string       `json:"run_id,omitempty"`
	Status     string       `json:"status"`
	TasksTotal int          `json:"tasks_total"`
	Passed     int          `json:"passed"`
	Failed     int          `json:"failed"`
	WallMS     int64        `json:"wall_ms"`
	CostUSD    float64      `json:"cost_usd"`
	Results    []TaskResult `json:"results"`
}

// TaskResult records the outcome of one regression task execution.
type TaskResult struct {
	TaskID   string         `json:"task_id"`
	BeadID   string         `json:"bead_id,omitempty"`
	Passed   bool           `json:"passed"`
	ExitCode int            `json:"exit_code,omitempty"`
	TimedOut bool           `json:"timed_out,omitempty"`
	WallMS   int64          `json:"wall_ms"`
	CostUSD  float64        `json:"cost_usd,omitempty"`
	Output   string         `json:"output,omitempty"`
	Error    string         `json:"error,omitempty"`
	Graders  []GraderResult `json:"graders,omitempty"`
}

// GraderResult records one deterministic code grader outcome for a task.
type GraderResult struct {
	ID       string `json:"id"`
	Passed   bool   `json:"passed"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Output   string `json:"output,omitempty"`
}

// TierAOptions configures RunTierA.
type TierAOptions struct {
	// RepoRoot is the host git repository used to check out repo-worktree
	// fixture refs. Required when any selected Tier A task uses repo-worktree.
	RepoRoot string
	// RCBin is the path to the RC lotan CLI binary (exported as LOTAN_RC_BIN).
	RCBin string
	// RCServerBin is the path to the RC lotan-server binary (exported as LOTAN_RC_SERVER_BIN).
	RCServerBin string
	// RCVersion is the RC version string (exported as LOTAN_RC_VERSION).
	RCVersion string
	// RCSHA is the RC commit SHA (exported as LOTAN_RC_SHA).
	RCSHA string
	// Timeout bounds the aggregate Tier A run (must be <= MaxTierATimeout = 5m;
	// zero uses DefaultTierATimeout).
	Timeout time.Duration
	// Progress, when set, receives one line per finished task.
	Progress io.Writer
}

// RunTierA executes every active deterministic regression task in d with zero
// LLM calls under an aggregate <=5m wall-clock cap. Graduated tasks are skipped.
// Any replay failure, grader failure, or timeout fails the task closed.
func RunTierA(ctx context.Context, d *bench.Dataset, opts TierAOptions) (RunReport, error) {
	if d == nil {
		return RunReport{}, evalcore.Refusef("dataset is required")
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = DefaultTierATimeout
	}
	if timeout < 0 || timeout > MaxTierATimeout {
		return RunReport{}, evalcore.Refusef("tier A timeout %v must be within (0, %v]", timeout, MaxTierATimeout)
	}
	absDataset, err := filepath.Abs(d.Root)
	if err != nil {
		return RunReport{}, evalcore.Refusef("dataset root %s: %v", d.Root, err)
	}
	realDataset, err := filepath.EvalSymlinks(absDataset)
	if err != nil {
		return RunReport{}, evalcore.Refusef("dataset root %s: %v", d.Root, err)
	}

	var selected []bench.Task
	for _, t := range d.Tasks {
		if t.Regression == nil {
			continue
		}
		if t.Regression.RegressionTier != bench.RegressionTierDeterministic {
			continue
		}
		if t.Regression.Status != bench.RegressionStatusActive {
			continue
		}
		selected = append(selected, t)
	}

	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	report := RunReport{
		Schema:     RunSchema,
		Tier:       bench.RegressionTierDeterministic,
		DatasetID:  d.Manifest.DatasetID,
		Status:     RunStatusPassed,
		TasksTotal: len(selected),
		CostUSD:    0,
		Results:    make([]TaskResult, 0, len(selected)),
	}

	for _, t := range selected {
		res := runTierATask(runCtx, realDataset, t, opts)
		report.Results = append(report.Results, res)
		if res.Passed {
			report.Passed++
		} else {
			report.Failed++
		}
		if opts.Progress != nil {
			status := "pass"
			if !res.Passed {
				status = "fail"
			}
			_, _ = fmt.Fprintf(opts.Progress, "%s %s (%dms)\n", res.TaskID, status, res.WallMS)
		}
	}

	report.WallMS = time.Since(start).Milliseconds()
	if report.Failed > 0 {
		report.Status = RunStatusFailed
	}
	return report, nil
}

func runTierATask(ctx context.Context, datasetRoot string, t bench.Task, opts TierAOptions) TaskResult {
	start := time.Now()
	res := TaskResult{
		TaskID: t.ID,
		BeadID: t.Regression.BeadID,
	}
	defer func() { res.WallMS = time.Since(start).Milliseconds() }()

	if err := ctx.Err(); err != nil {
		res.TimedOut = errors.Is(err, context.DeadlineExceeded)
		res.ExitCode = -1
		res.Error = err.Error()
		return res
	}

	if len(t.Regression.ReplayCommand) == 0 || strings.TrimSpace(t.Regression.ReplayCommand[0]) == "" {
		res.ExitCode = -1
		res.Error = "regression.replay_command is empty"
		return res
	}
	replayBin, err := resolveDatasetFile(datasetRoot, t.Regression.ReplayCommand[0])
	if err != nil {
		res.ExitCode = -1
		res.Error = err.Error()
		return res
	}

	scratch, err := os.MkdirTemp("", "lotan-golden-tiera-*")
	if err != nil {
		res.ExitCode = -1
		res.Error = fmt.Sprintf("create temp dir: %v", err)
		return res
	}
	defer func() { _ = os.RemoveAll(scratch) }()

	workdir := filepath.Join(scratch, "work")
	homeDir := filepath.Join(scratch, "home")
	tmpDir := filepath.Join(scratch, "tmp")
	for _, dir := range []string{workdir, homeDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			res.ExitCode = -1
			res.Error = fmt.Sprintf("create scratch dir: %v", err)
			return res
		}
	}

	cleanupWorktree, err := prepareTierAWorkdir(ctx, datasetRoot, workdir, t, opts.RepoRoot)
	if cleanupWorktree != nil {
		defer cleanupWorktree()
	}
	if err != nil {
		res.ExitCode = -1
		res.Error = err.Error()
		return res
	}

	env := scrubbedTierAEnv(homeDir, tmpDir, opts)
	taskTimeout := time.Duration(t.TimeoutS) * time.Second
	if taskTimeout <= 0 {
		taskTimeout = 60 * time.Second
	}
	taskCtx, cancel := context.WithTimeout(ctx, taskTimeout)
	defer cancel()

	argv := append([]string{replayBin}, t.Regression.ReplayCommand[1:]...)
	exitCode, timedOut, output, runErr := runIsolatedCommand(taskCtx, workdir, env, argv)
	res.ExitCode = exitCode
	res.TimedOut = timedOut
	res.Output = output
	if runErr != nil || timedOut || exitCode != 0 {
		if runErr != nil {
			res.Error = runErr.Error()
		} else if timedOut {
			res.Error = "replay command timed out"
		} else {
			res.Error = fmt.Sprintf("replay command exited with status %d", exitCode)
		}
		return res
	}

	if o := t.Expect.Outcome; o != nil {
		if err := checkOutputAssertions(output, o); err != nil {
			res.Error = err.Error()
			return res
		}
		for _, g := range o.CodeGraders {
			gTimeout := time.Duration(g.TimeoutS) * time.Second
			if gTimeout <= 0 {
				gTimeout = 60 * time.Second
			}
			gCtx, gCancel := context.WithTimeout(taskCtx, gTimeout)
			gExit, gTimedOut, gOut, gErr := runIsolatedCommand(gCtx, workdir, env, g.Command)
			gCancel()
			gr := GraderResult{
				ID:       g.ID,
				Passed:   gErr == nil && !gTimedOut && gExit == 0,
				ExitCode: gExit,
				TimedOut: gTimedOut,
				Output:   gOut,
			}
			if !gr.Passed && gr.Output == "" && gErr != nil {
				gr.Output = gErr.Error()
			}
			res.Graders = append(res.Graders, gr)
			if !gr.Passed {
				res.Error = fmt.Sprintf("code grader %q failed (exit %d)", g.ID, gExit)
				return res
			}
		}
	}

	res.Passed = true
	return res
}

func resolveDatasetFile(datasetRoot, rel string) (string, error) {
	if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("replay_command[0] %q must be a relative path inside the dataset", rel)
	}
	p, err := filepath.EvalSymlinks(filepath.Join(datasetRoot, filepath.FromSlash(rel)))
	if err != nil {
		return "", fmt.Errorf("replay_command[0] %q does not exist: %v", rel, err)
	}
	if r, err := filepath.Rel(datasetRoot, p); err != nil || !filepath.IsLocal(r) {
		return "", fmt.Errorf("replay_command[0] %q resolves outside the dataset", rel)
	}
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("replay_command[0] %q is not a regular file", rel)
	}
	return p, nil
}

func prepareTierAWorkdir(ctx context.Context, datasetRoot, workdir string, t bench.Task, repoRoot string) (func(), error) {
	switch t.Tier {
	case bench.TierMicro:
		if t.Fixture.Dir == "" {
			return nil, nil
		}
		srcRoot, err := filepath.EvalSymlinks(filepath.Join(datasetRoot, filepath.FromSlash(t.Fixture.Dir)))
		if err != nil {
			return nil, fmt.Errorf("fixture.dir %q: %v", t.Fixture.Dir, err)
		}
		if r, err := filepath.Rel(datasetRoot, srcRoot); err != nil || !filepath.IsLocal(r) {
			return nil, fmt.Errorf("fixture.dir %q resolves outside the dataset", t.Fixture.Dir)
		}
		return nil, copyTree(srcRoot, workdir)
	case bench.TierWorktree:
		if strings.TrimSpace(repoRoot) == "" {
			return nil, errors.New("repo root is required for repo-worktree Tier A task")
		}
		absRepo, err := filepath.Abs(repoRoot)
		if err != nil {
			return nil, fmt.Errorf("repo root %s: %v", repoRoot, err)
		}
		if err := os.Remove(workdir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, "git", "-C", absRepo, "worktree", "add", "--detach", workdir, t.Fixture.Ref)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("git worktree add %s: %s", t.Fixture.Ref, strings.TrimSpace(stderr.String()))
		}
		cleanup := func() {
			rmCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = exec.CommandContext(rmCtx, "git", "-C", absRepo, "worktree", "remove", "--force", workdir).Run()
		}
		return cleanup, nil
	default:
		return nil, fmt.Errorf("unsupported task tier %q", t.Tier)
	}
}

func copyTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstRoot, rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("fixture contains unsupported symlink %q", rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

func scrubbedTierAEnv(homeDir, tmpDir string, opts TierAOptions) []string {
	env := []string{
		"HOME=" + homeDir,
		"TMPDIR=" + tmpDir,
		"LOTAN_RC_BIN=" + opts.RCBin,
		"LOTAN_RC_SERVER_BIN=" + opts.RCServerBin,
		"LOTAN_RC_VERSION=" + opts.RCVersion,
		"LOTAN_RC_SHA=" + opts.RCSHA,
	}
	for _, key := range []string{"PATH", "LANG", "LC_ALL", "TZ", "GOPATH", "GOMODCACHE", "GOCACHE"} {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

func runIsolatedCommand(ctx context.Context, workdir string, env []string, argv []string) (exitCode int, timedOut bool, output string, err error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return -1, false, "", errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = workdir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	buf := &cappedBuffer{limit: maxTaskOutputBytes}
	cmd.Stdout, cmd.Stderr = buf, buf
	runErr := cmd.Run()
	exitCode = -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	timedOut = ctx.Err() != nil
	return exitCode, timedOut, string(buf.b), runErr
}

func checkOutputAssertions(output string, o *bench.Outcome) error {
	for _, want := range o.Contains {
		if !strings.Contains(output, want) {
			return fmt.Errorf("output missing required substring %q", want)
		}
	}
	for _, bad := range o.NotContains {
		if strings.Contains(output, bad) {
			return fmt.Errorf("output contains forbidden substring %q", bad)
		}
	}
	for _, expr := range o.Regex {
		re, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("invalid regex %q: %v", expr, err)
		}
		if !re.MatchString(output) {
			return fmt.Errorf("output did not match regex %q", expr)
		}
	}
	return nil
}

type cappedBuffer struct {
	b     []byte
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.limit - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
