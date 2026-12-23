package evalcore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

const maxGraderOutput = 4 << 10

// runGraders runs the case's code graders in the trial's work directory,
// after the agent and before the scratch directory goes. Each grader gets the
// scratch environment without provider keys and with the resolved host PATH
// (never a fixture shim directory, see trialEnv), plus EVAL_FINAL_TEXT_FILE
// and EVAL_TRAJECTORY_FILE in the host-only grader directory, and its own
// timeout; it passes on exit 0. In a sandboxed trial each grader is confined
// like the agent, without network, with its package root and the grader
// directory readable. A work directory the agent replaced (with a symlink,
// say) fails every grader.
func runGraders(ctx context.Context, s scratch, spec TrialSpec, final string, steps []Step) []GraderResult {
	finalFile, trajFile := filepath.Join(s.grader, "final.txt"), filepath.Join(s.grader, "trajectory.json")
	traj, _ := json.Marshal(steps)
	errInputs := errors.Join(os.WriteFile(finalFile, []byte(final), 0o600), os.WriteFile(trajFile, traj, 0o600))
	if info, err := os.Lstat(s.work); err != nil || !info.IsDir() {
		errInputs = errors.Join(errInputs, errors.New("the trial work directory is no longer a directory"))
	}
	env := append(append([]string(nil), s.env...), "EVAL_FINAL_TEXT_FILE="+finalFile, "EVAL_TRAJECTORY_FILE="+trajFile)
	out := make([]GraderResult, 0, len(spec.Graders))
	for _, g := range spec.Graders {
		if errInputs != nil {
			out = append(out, GraderResult{ID: g.ID, ExitCode: -1, Output: errInputs.Error()})
			continue
		}
		out = append(out, runGrader(ctx, s.box, g, spec.GraderRoot, s.work, s.grader, env))
	}
	return out
}

// runGrader runs one grader in work, with inputs (the grader directory)
// readable. With a root, its package-relative path arguments resolve under
// root; without one, argv runs verbatim, so a workdir-relative command such
// as go test ./internal/x keeps its ./ form.
func runGrader(ctx context.Context, box *confiner, g CodeGrader, root, work, inputs string, env []string) GraderResult {
	if root != "" {
		abs, err := filepath.Abs(root)
		if err != nil {
			return GraderResult{ID: g.ID, ExitCode: -1, Output: err.Error()}
		}
		root = abs
	}
	pkgPaths := map[string]bool{}
	for _, p := range g.GraderPaths() {
		pkgPaths[p] = true
	}
	argv := make([]string, len(g.Command))
	for i, a := range g.Command {
		if root != "" && pkgPaths[a] {
			a = filepath.Join(root, filepath.FromSlash(a))
		}
		argv[i] = a
	}
	extraRO := []string{inputs}
	if root != "" {
		extraRO = append(extraRO, root)
	}
	if box == nil {
		argv[0] = lookPathEnv(argv[0], env)
	}
	argv, err := box.wrap(argv, false, extraRO...)
	if err != nil {
		return GraderResult{ID: g.ID, ExitCode: -1, Output: err.Error()}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(g.TimeoutS)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = work, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	buf := &capped{limit: maxGraderOutput}
	cmd.Stdout, cmd.Stderr = buf, buf
	err = cmd.Run()
	res := GraderResult{ID: g.ID, Output: string(buf.b)}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	} else {
		res.ExitCode = -1
	}
	if ctx.Err() != nil {
		res.TimedOut = true
	} else if cmd.ProcessState == nil && err != nil {
		res.Output = err.Error()
	}
	res.Passed = err == nil && !res.TimedOut && res.ExitCode == 0
	return res
}

// capped keeps the first limit bytes written and discards the rest.
type capped struct {
	b     []byte
	limit int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.limit - len(c.b); room > 0 {
		c.b = append(c.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
