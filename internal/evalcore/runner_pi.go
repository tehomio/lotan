package evalcore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// PiFlags are the stock Pi flags of every trial: one-shot JSON mode with no
// session, no discovery of skills, context files, prompt templates, themes,
// extensions or MCP, no approval of project-local files and no startup
// network. Skills arrive only as explicit --skill paths.
var PiFlags = []string{
	"-p", "--mode", "json", "--no-session", "--no-extensions", "--no-mcp", "--no-skills",
	"--no-context-files", "--no-prompt-templates", "--no-themes", "--no-approve", "--offline",
}

const (
	maxStdout        = 8 << 20
	defaultTermGrace = 3 * time.Second
	maxStderrTail    = 2000
)

// PiRunner runs trials with stock Pi. Each trial gets a fresh 0700 scratch
// directory (home, work seeded with the case fixtures, agent, tmp, skills and
// XDG dirs) and a minimal environment: PATH, LANG, PI_OFFLINE, the scratch
// dirs and the Keys. A TrialSpec's optional system-prompt file, excluded
// tools and thinking level become --append-system-prompt, --exclude-tools and
// --thinking. Pi leads its own process group; on the deadline the
// group gets SIGTERM, then SIGKILL after TermGrace. It is not a sandbox: Pi
// runs as the operator, with network.
type PiRunner struct {
	// Pi is the pi executable.
	Pi string
	// Keys are provider key environment variables passed to Pi (and never to
	// a code grader). Every value is masked as *** in what Run returns.
	Keys map[string]string
	// EnableSubreaper makes this process the Linux child subreaper so a
	// trial's detached descendants reparent to it and are killed and reaped
	// before the scratch directory goes. It changes process-wide state, so
	// only a CLI eval-run entrypoint sets it, never an in-process test.
	EnableSubreaper bool
	// TermGrace is the SIGTERM-to-SIGKILL grace; zero is 3s.
	TermGrace time.Duration
	// HostAgentDir is the operator's Pi agent directory. When set and it
	// holds an auth.json, each trial gets an access-only copy of that login
	// (refresh tokens blanked, "!command" keys dropped) as its own auth.json,
	// removed as soon as pi exits, and every secret in the host store is
	// masked in what Run returns. Empty seeds nothing. Run must not be called
	// concurrently when this and EnableSubreaper are both set: the host-side
	// refresh would be reaped by another trial's teardown.
	HostAgentDir string

	once         sync.Once
	subreaperErr error
}

// Run implements Runner.
func (r *PiRunner) Run(ctx context.Context, spec TrialSpec) (TrialOutput, error) {
	optional, err := optionalFlags(spec)
	if err != nil {
		return TrialOutput{}, err
	}
	if r.EnableSubreaper {
		r.once.Do(func() { r.subreaperErr = becomeSubreaper() })
		if r.subreaperErr != nil {
			return TrialOutput{}, fmt.Errorf("become child subreaper: %w", r.subreaperErr)
		}
	}
	procEnter()
	leave := sync.OnceFunc(func() { procLeave(r.EnableSubreaper) })
	defer leave()
	if err := validateWorktree(spec.Worktree); err != nil {
		return TrialOutput{}, err
	}
	scratch, err := os.MkdirTemp("", "shachar-eval-")
	if err != nil {
		return TrialOutput{}, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	defer leave() // reap a parallel run's leftovers before the scratch goes
	if scratch, err = filepath.EvalSymlinks(scratch); err != nil {
		return TrialOutput{}, err
	}
	s, err := newScratch(scratch, spec)
	if err != nil {
		return TrialOutput{}, err
	}
	if wt := spec.Worktree; wt != nil {
		// Registered after the RemoveAll defer, so it runs first.
		defer removeWorktree(wt.RepoRoot, s.work)
		if err := materializeWorktree(s, spec); err != nil {
			return TrialOutput{}, err
		}
	}
	login, err := r.seedHostLogin(ctx, s, spec)
	if err != nil {
		return TrialOutput{}, err
	}
	mask := newMasker(r.keyValues(), login.secrets)
	args := piArgs(spec.Mount)
	if s.skill != "" {
		args = append(args, "--skill", s.skill)
	}
	for _, c := range s.catalog {
		args = append(args, "--skill", c)
	}
	if spec.Model != "" {
		args = append(args, "--model", spec.Model)
	}
	args = append(args, optional...)
	args = append(args, "--", spec.Prompt)
	env := trialEnv(s)
	for k, v := range r.Keys {
		env = append(env, k+"="+v)
	}
	stdout, stderr := filepath.Join(scratch, "stdout"), filepath.Join(scratch, "stderr")
	status, reason, code, wall, err := r.exec(ctx, spec.Timeout, args, s.work, env, stdout, stderr)
	// The login goes before any output is read or a grader runs.
	if login.path != "" {
		if rerr := os.Remove(login.path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return TrialOutput{}, rerr
		}
	}
	if err != nil {
		return TrialOutput{}, err
	}
	raw, over := readCapped(stdout, maxStdout)
	raw = []byte(mask.String(string(raw)))
	tr := parseTranscript(raw, s.work, s.skill)
	// Defense in depth: a secret that only matches once JSON is decoded
	// (a multiline key) is masked in the parsed fields too.
	if tr.finalText != nil {
		masked := mask.String(*tr.finalText)
		tr.finalText = &masked
	}
	for i := range tr.steps {
		tr.steps[i].ArgsSummary = mask.String(tr.steps[i].ArgsSummary)
		tr.steps[i].ErrorText = mask.String(tr.steps[i].ErrorText)
	}
	out := TrialOutput{
		Status: status, InvalidReason: reason, ExitCode: code, WallMS: wall.Milliseconds(),
		Turns: tr.turns, StopReason: tr.stopReason, Settled: tr.settled, SkillRead: tr.skillRead,
		SkillFilesRead: tr.filesRead, Usage: tr.usage, Trajectory: tr.steps, Events: raw,
	}
	if tr.finalText != nil {
		out.FinalText = truncate(*tr.finalText, maxTextBytes)
	}
	if status == StatusOK {
		switch {
		case code == nil || *code != 0:
			out.Status, out.InvalidReason = StatusInvalid, "nonzero-exit"
		case over:
			out.Status, out.InvalidReason = StatusInvalid, "output-cap"
		case tr.truncated:
			out.Status, out.InvalidReason = StatusInvalid, "truncated:"+tr.stopReason
		case tr.finalText == nil || strings.TrimSpace(*tr.finalText) == "":
			out.Status, out.InvalidReason = StatusInvalid, "no-final-text"
		}
	}
	if out.Status != StatusOK {
		tail, _ := readCapped(stderr, 1<<20)
		// Masked before the tail is cut, so a cut cannot split a secret.
		tail = []byte(mask.String(string(tail)))
		if len(tail) > maxStderrTail {
			tail = tail[len(tail)-maxStderrTail:]
		}
		out.Error = string(tail)
	}
	if out.Status == StatusOK && len(spec.Graders) > 0 {
		out.Graders = runGraders(ctx, s, spec, out.FinalText, out.Trajectory)
		for i := range out.Graders {
			out.Graders[i].Output = mask.String(out.Graders[i].Output)
		}
	}
	return out, nil
}

// Name implements HarnessRunner.
func (r *PiRunner) Name() string { return "pi" }

var _ HarnessRunner = (*PiRunner)(nil)

// piArgs is PiFlags, less --no-context-files when the mount allows context
// discovery.
func piArgs(m *MountSpec) []string {
	args := make([]string, 0, len(PiFlags))
	for _, f := range PiFlags {
		if f == "--no-context-files" && m != nil && m.AllowContextDiscovery {
			continue
		}
		args = append(args, f)
	}
	return args
}

// optionalFlags renders the optional system-prompt, tool and thinking flags.
// Unset fields add nothing, so a trial that sets none of them runs exactly
// the argv it always did.
func optionalFlags(spec TrialSpec) ([]string, error) {
	var args []string
	if spec.Thinking != "" {
		args = append(args, "--thinking", spec.Thinking)
	}
	if p := spec.AppendSystemPromptFile; p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, Refusef("--append-system-prompt %s: %v", p, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, Refusef("--append-system-prompt %s: %v", p, trimPathError(err))
		}
		if !info.Mode().IsRegular() {
			return nil, Refusef("--append-system-prompt %s: not a regular file", p)
		}
		args = append(args, "--append-system-prompt", abs)
	}
	if len(spec.ExcludeTools) > 0 {
		for _, t := range spec.ExcludeTools {
			if t == "" || strings.ContainsAny(t, ", \t\n") {
				return nil, Refusef("--exclude-tools: malformed tool name %q", t)
			}
		}
		args = append(args, "--exclude-tools", strings.Join(spec.ExcludeTools, ","))
	}
	return args, nil
}

func trimPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// keyValues are the provider key values to mask.
func (r *PiRunner) keyValues() []string {
	out := make([]string, 0, len(r.Keys))
	for _, v := range r.Keys {
		out = append(out, v)
	}
	return out
}

// exec runs pi to completion or deadline and tears its process tree down.
func (r *PiRunner) exec(ctx context.Context, timeout time.Duration, args []string, work string, env []string, stdout, stderr string) (string, string, *int, time.Duration, error) {
	out, err := os.OpenFile(stdout, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", nil, 0, err
	}
	defer func() { _ = out.Close() }()
	errf, err := os.OpenFile(stderr, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", "", nil, 0, err
	}
	defer func() { _ = errf.Close() }()
	cmd := exec.Command(r.Pi, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, out, errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return "", "", nil, 0, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // the exit status is read from ProcessState
		close(done)
	}()
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	status, reason := StatusOK, ""
	select {
	case <-done:
	case <-timer.C:
		status, reason = StatusTimeout, "timeout"
		r.terminate(cmd.Process.Pid, done)
	case <-ctx.Done():
		status, reason = StatusInvalid, "cancelled"
		r.terminate(cmd.Process.Pid, done)
	}
	wall := time.Since(start)
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // leftovers still in the group
	if r.EnableSubreaper {
		reapIfAlone()
	}
	var code *int
	if status == StatusOK && cmd.ProcessState != nil {
		c := cmd.ProcessState.ExitCode()
		code = &c
	}
	return status, reason, code, wall, nil
}

// procs counts the PiRunner runs in flight in this process. reapOrphans
// kills every child of the process, so it runs only while no other run
// (and so no sibling trial's pi, grader or git) is live: right after pi
// when this run is the only one, else when the last concurrent run leaves.
// Holding the lock across a reap keeps a new run from starting a process
// mid-sweep.
var procs struct {
	sync.Mutex
	n int
}

func procEnter() {
	procs.Lock()
	defer procs.Unlock()
	procs.n++
}

// procLeave ends a run, reaping orphans when reap is set and it was the last.
func procLeave(reap bool) {
	procs.Lock()
	defer procs.Unlock()
	procs.n--
	if procs.n == 0 && reap {
		reapOrphans()
	}
}

// reapIfAlone reaps orphans now when the calling run is the only one live.
func reapIfAlone() {
	procs.Lock()
	defer procs.Unlock()
	if procs.n == 1 {
		reapOrphans()
	}
}

// terminate sends the group SIGTERM (Pi then stops its own tool children),
// then SIGKILL after the grace, and waits for pi.
func (r *PiRunner) terminate(pid int, done <-chan struct{}) {
	grace := r.TermGrace
	if grace <= 0 {
		grace = defaultTermGrace
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(grace):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-done
	}
}

// scratch is one trial's private directory tree. env is the scratch
// environment with the host PATH: code graders run under it, so a fixture
// shim never shadows the sh, python3 or jq a grader relies on.
type scratch struct {
	root, work, tmp string
	skill           string
	catalog         []string
	env             []string
	// shims are the copied fixture bin directories the trial, never a grader,
	// finds first on PATH.
	shims []string
}

// trialEnv is the agent's environment: s.env with the fixture bin directories
// prepended to PATH. Graders keep s.env, so they see the host PATH only.
func trialEnv(s scratch) []string {
	env := append([]string(nil), s.env...)
	if len(s.shims) == 0 {
		return env
	}
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			env[i] = "PATH=" + strings.Join(append(slices.Clone(s.shims), v), string(os.PathListSeparator))
		}
	}
	return env
}

// fixtureShims returns the copied fixture bin directories under work: work/bin
// and each fixture's own bin. A bin directory holding pi is refused, so a
// fixture cannot hijack the runner.
func fixtureShims(work string, fixtures []Fixture) ([]string, error) {
	cands := []string{filepath.Join(work, "bin")}
	for _, f := range fixtures {
		dest := filepath.Join(work, filepath.FromSlash(f.Rel))
		if filepath.Base(dest) == "bin" {
			cands = append(cands, dest)
		}
		cands = append(cands, filepath.Join(dest, "bin"))
	}
	var out []string
	for _, c := range cands {
		if info, err := os.Stat(c); err != nil || !info.IsDir() || slices.Contains(out, c) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(c, "pi")); err == nil {
			return nil, Refusef("fixture %s must not provide pi", filepath.Join(filepath.Base(filepath.Dir(c)), "bin"))
		}
		out = append(out, c)
	}
	return out, nil
}

func newScratch(root string, spec TrialSpec) (scratch, error) {
	s := scratch{root: root, work: filepath.Join(root, "work"), tmp: filepath.Join(root, "tmp")}
	if err := os.Chmod(root, 0o700); err != nil {
		return s, err
	}
	dirs := []string{"home", "work", "agent", "tmp", "skills", "xdg", "grader",
		"xdg/config", "xdg/cache", "xdg/data", "xdg/state"}
	if spec.Worktree != nil {
		// git worktree add creates work itself; Go builds get a private cache.
		dirs = append(slices.DeleteFunc(dirs, func(d string) bool { return d == "work" }), "gocache")
	}
	for _, d := range dirs {
		if err := MkdirPrivate(filepath.Join(root, d)); err != nil {
			return s, err
		}
	}
	if spec.Skill != nil {
		s.skill = filepath.Join(root, "skills", spec.Skill.Name)
		if err := copyTree(spec.Skill.Dir, s.skill); err != nil {
			return s, err
		}
	}
	for _, c := range spec.Catalog {
		dest := filepath.Join(root, "skills", c.Name)
		if err := copyTree(c.Dir, dest); err != nil {
			return s, err
		}
		s.catalog = append(s.catalog, dest)
	}
	if spec.Worktree == nil {
		if err := copyFixtures(s.work, spec.Fixtures); err != nil {
			return s, err
		}
		var err error
		if s.shims, err = fixtureShims(s.work, spec.Fixtures); err != nil {
			return s, err
		}
	}
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/bin:/bin"
	}
	s.env = []string{
		"PATH=" + path, "LANG=C.UTF-8", "PI_OFFLINE=1",
		"HOME=" + filepath.Join(root, "home"), "TMPDIR=" + s.tmp,
		"PI_CODING_AGENT_DIR=" + filepath.Join(root, "agent"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "xdg", "config"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "xdg", "cache"),
		"XDG_DATA_HOME=" + filepath.Join(root, "xdg", "data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "xdg", "state"),
	}
	if spec.Worktree != nil {
		s.env = append(s.env, goEnv(filepath.Join(root, "gocache"))...)
	}
	return s, nil
}

func copyFixtures(work string, fixtures []Fixture) error {
	for _, f := range fixtures {
		if err := copyTree(f.Src, filepath.Join(work, filepath.FromSlash(f.Rel))); err != nil {
			return err
		}
	}
	return nil
}

// copyTree copies a regular file or a directory of regular files, refusing
// symlinks and special files.
func copyTree(src, dest string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dest, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is not a regular file", path)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm()&0o700)
	})
}

// readCapped reads up to limit bytes and reports whether the file was longer.
func readCapped(path string, limit int64) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil && !errors.Is(err, io.EOF) {
		return data, false
	}
	if int64(len(data)) > limit {
		return data[:limit], true
	}
	return data, false
}

// worktreeMu serializes git worktree add/remove: concurrent trials of one
// repository otherwise race on its worktree metadata and index lock.
var worktreeMu sync.Mutex

// validateWorktree refuses a worktree fixture that cannot be checked out
// safely, before any scratch directory exists.
func validateWorktree(wt *WorktreeFixture) error {
	if wt == nil {
		return nil
	}
	if wt.RepoRoot == "" {
		return Refusef("worktree: empty repository root")
	}
	if wt.Ref == "" || strings.HasPrefix(wt.Ref, "-") {
		return Refusef("worktree: malformed ref %q", wt.Ref)
	}
	for _, p := range wt.StripPaths {
		if _, err := cleanStripPath(p); err != nil {
			return err
		}
	}
	return nil
}

// cleanStripPath is p as a clean relative path strictly inside the worktree.
func cleanStripPath(p string) (string, error) {
	c := filepath.Clean(filepath.FromSlash(p))
	if p == "" || filepath.IsAbs(c) || strings.HasPrefix(p, "/") || c == "." || c == ".." ||
		strings.HasPrefix(c, ".."+string(filepath.Separator)) {
		return "", Refusef("worktree: strip path %q is not strictly inside the worktree", p)
	}
	return c, nil
}

// materializeWorktree checks the fixture's commit out as a detached worktree
// at s.work, removes StripPaths, then copies the Overlays and the spec's
// Fixtures in.
func materializeWorktree(s scratch, spec TrialSpec) error {
	wt := spec.Worktree
	worktreeMu.Lock()
	out, err := git(wt.RepoRoot, "worktree", "add", "--detach", s.work, wt.Ref)
	worktreeMu.Unlock()
	if err != nil {
		return fmt.Errorf("git worktree add %s: %w: %s", wt.Ref, err, strings.TrimSpace(string(out)))
	}
	for _, p := range wt.StripPaths {
		if err := stripPath(s.work, p); err != nil {
			return err
		}
	}
	if err := copyFixtures(s.work, wt.Overlays); err != nil {
		return err
	}
	return copyFixtures(s.work, spec.Fixtures)
}

// stripPath removes p inside work, refusing one whose parent resolves
// (through a symlink) outside work. A path that does not exist is a no-op.
func stripPath(work, p string) error {
	c, err := cleanStripPath(p)
	if err != nil {
		return err
	}
	target := filepath.Join(work, c)
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(work, parent); err != nil || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return Refusef("worktree: strip path %q escapes the worktree", p)
	}
	return os.RemoveAll(filepath.Join(parent, filepath.Base(target)))
}

// removeWorktree unregisters and deletes the trial worktree. When git cannot
// remove it (the add failed, or the checkout was damaged) the directory goes
// and stale registrations are pruned.
func removeWorktree(repo, work string) {
	worktreeMu.Lock()
	defer worktreeMu.Unlock()
	if _, err := git(repo, "worktree", "remove", "--force", work); err != nil {
		_ = os.RemoveAll(work)
		_, _ = git(repo, "worktree", "prune")
	}
}

// git runs git in repo with hooks disabled and without inherited GIT_*
// variables (a hook's GIT_DIR would otherwise redirect it).
func git(repo string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd.CombinedOutput()
}

// hostGoModCache is the host's module cache: go env GOMODCACHE, else the
// GOMODCACHE or GOPATH variables, else ~/go/pkg/mod.
var hostGoModCache = sync.OnceValue(func() string {
	if out, err := exec.Command("go", "env", "GOMODCACHE").Output(); err == nil {
		if p := strings.TrimSpace(string(out)); p != "" {
			return p
		}
	}
	if p := os.Getenv("GOMODCACHE"); p != "" {
		return p
	}
	if gp := filepath.SplitList(os.Getenv("GOPATH")); len(gp) > 0 && gp[0] != "" {
		return filepath.Join(gp[0], "pkg", "mod")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "go", "pkg", "mod")
	}
	return ""
})

// goEnv lets go test run offline in a worktree trial: the host module cache
// (never fetched into, as the proxy and checksum database are off) and a
// scratch-local build cache.
func goEnv(gocache string) []string {
	env := []string{"GOCACHE=" + gocache, "GOPROXY=off", "GOSUMDB=off"}
	if m := hostGoModCache(); m != "" {
		env = append(env, "GOMODCACHE="+m)
	}
	return env
}
