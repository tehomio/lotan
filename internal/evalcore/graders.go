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
// and EVAL_TRAJECTORY_FILE, and its own timeout; it passes on exit 0. In a
// sandboxed trial each grader is confined like the agent, without network,
// with its package root readable.
func runGraders(ctx context.Context, s scratch, spec TrialSpec, final string, steps []Step) []GraderResult {
	dir := filepath.Join(s.root, "grader")
	// The agent could write the scratch: start the grader inputs afresh so
	// no planted symlink redirects them.
	errDir := errors.Join(os.RemoveAll(dir), MkdirPrivate(dir))
	finalFile, trajFile := filepath.Join(dir, "final.txt"), filepath.Join(dir, "trajectory.json")
	traj, _ := json.Marshal(steps)
	errFinal := errors.Join(errDir, os.WriteFile(finalFile, []byte(final), 0o600))
	errTraj := os.WriteFile(trajFile, traj, 0o600)
	env := append(append([]string(nil), s.env...), "EVAL_FINAL_TEXT_FILE="+finalFile, "EVAL_TRAJECTORY_FILE="+trajFile)
	out := make([]GraderResult, 0, len(spec.Graders))
	for _, g := range spec.Graders {
		if err := errors.Join(errFinal, errTraj); err != nil {
			out = append(out, GraderResult{ID: g.ID, ExitCode: -1, Output: err.Error()})
			continue
		}
		out = append(out, runGrader(ctx, s.box, g, spec.GraderRoot, s.work, env))
	}
	return out
}

// runGrader runs one grader in work. With a root, its package-relative path
// arguments resolve under root; without one, argv runs verbatim, so a
// workdir-relative command such as go test ./internal/x keeps its ./ form.
func runGrader(ctx context.Context, box *confiner, g CodeGrader, root, work string, env []string) GraderResult {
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
	var extraRO []string
	if root != "" {
		if abs, err := filepath.Abs(root); err == nil {
			extraRO = append(extraRO, abs)
		}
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
