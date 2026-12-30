package evalcore

import (
	"context"
	"encoding/json"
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
// directory (home, work seeded with the case fixtures or a single-commit
// checkout, agent, tmp, prompt, gocache, skills and XDG dirs) and a minimal
// environment: a PATH of resolved tool directories (never a mise shim),
// LANG, PI_OFFLINE, the scratch dirs, an offline Go environment and the
// Keys. A TrialSpec's optional system-prompt file (copied into the scratch),
// excluded tools and thinking level become --append-system-prompt,
// --exclude-tools and --thinking. Pi leads its own process group; on the
// deadline the group gets SIGTERM, then SIGKILL after TermGrace. pi's
// stdout and stderr and the grader inputs sit beside the scratch, never in
// it, and everything the host does in the scratch after pi ran refuses to
// follow a symlink the agent planted out of it.
//
// Unless UnsafeNoSandbox is set, pi and every code grader run inside the OS
// sandbox (bwrap on Linux, sandbox-exec on macOS; see sandbox.go), which
// only lets them write the scratch directory and never read the real
// $HOME, the host repository or TrialSpec.BlockedReadPaths; graders also
// lose the network. Where the sandbox cannot run, Run and Preflight refuse
// (ErrRefused) before pi starts.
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
	// UnsafeNoSandbox runs pi and the code graders directly, unconfined.
	// Only an explicit operator opt-out (or a test's fake pi) sets it.
	UnsafeNoSandbox bool
	// SandboxBin overrides the sandbox binary (bwrap or sandbox-exec, found
	// on PATH); empty uses the platform's.
	SandboxBin string

	once         sync.Once
	subreaperErr error

	mu                 sync.Mutex
	sandbox            string // the probed sandbox binary, "" until probed
	harnessVer         string
	defaultModel       string
	defaultModelProbed bool
}

// Run implements Runner.
func (r *PiRunner) Run(ctx context.Context, spec TrialSpec) (TrialOutput, error) {
	optional, sysPrompt, err := optionalFlags(spec)
	if err != nil {
		return TrialOutput{}, err
	}
	if err := validateWorktree(spec.Worktree); err != nil {
		return TrialOutput{}, err
	}
	sandboxBin, err := r.sandboxReady(ctx)
	if err != nil {
		return TrialOutput{}, err
	}
	pi, tools, err := r.trialTools(spec)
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
	// The trial directory holds the scratch (the only tree the agent may
	// write) beside the host-only pi output and grader inputs, which the
	// agent can neither reach nor replace with a symlink.
	trial, err := os.MkdirTemp("", "shachar-eval-")
	if err != nil {
		return TrialOutput{}, err
	}
	defer func() { _ = os.RemoveAll(trial) }()
	defer leave() // reap a parallel run's leftovers before the scratch goes
	if trial, err = filepath.EvalSymlinks(trial); err != nil {
		return TrialOutput{}, err
	}
	scratch := filepath.Join(trial, "scratch")
	if err := errors.Join(MkdirPrivate(scratch), MkdirPrivate(filepath.Join(trial, "grader"))); err != nil {
		return TrialOutput{}, err
	}
	s, err := newScratch(scratch, spec, tools)
	if err != nil {
		return TrialOutput{}, err
	}
	s.grader = filepath.Join(trial, "grader")
	if sysPrompt != "" {
		dest, err := copySystemPrompt(s, sysPrompt)
		if err != nil {
			return TrialOutput{}, err
		}
		optional = append(optional, "--append-system-prompt", dest)
	}
	if spec.Worktree != nil {
		if err := materializeArchive(s, spec); err != nil {
			return TrialOutput{}, err
		}
	}
	if sandboxBin != "" {
		if s.box, err = trialConfiner(sandboxBin, s, spec, tools); err != nil {
			return TrialOutput{}, err
		}
	}
	login, err := r.seedHostLogin(ctx, s, spec)
	if err != nil {
		return TrialOutput{}, err
	}
	mask := newMasker(r.keyValues(), login.secrets, spec.Secrets)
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
	argv, err := s.box.wrap(append([]string{pi}, args...), true)
	if err != nil {
		return TrialOutput{}, err
	}
	// pi's output files live outside the scratch and are read back through
	// these handles, never re-opened by path.
	stdout, err := createPrivate(filepath.Join(trial, "stdout"))
	if err != nil {
		return TrialOutput{}, err
	}
	defer func() { _ = stdout.Close() }()
	stderr, err := createPrivate(filepath.Join(trial, "stderr"))
	if err != nil {
		return TrialOutput{}, err
	}
	defer func() { _ = stderr.Close() }()
	status, reason, code, wall, err := r.exec(ctx, spec.Timeout, argv, s.work, env, stdout, stderr)
	// The login goes before any output is read or a grader runs.
	if login.path != "" {
		if rerr := removeInScratch(s.root, login.path); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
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
		Turns: tr.turns, StopReason: tr.stopReason, RawStopReason: tr.rawStopReason, Settled: tr.settled, SkillRead: tr.skillRead,
		SkillFilesRead: tr.filesRead, Usage: tr.usage, Trajectory: tr.steps, Events: raw,
	}
	if tr.finalText != nil {
		out.FinalText = truncate(*tr.finalText, maxTextBytes)
	}
	if status == StatusOK {
		switch {
		case over:
			out.Status, out.InvalidReason = StatusInvalid, "output-cap"
		case tr.providerRefused:
			out.Status = StatusProviderRefused
			out.RefusalReason = truncate(mask.String(tr.refusalReason), maxErrorText)
		case code == nil || *code != 0:
			out.Status, out.InvalidReason = StatusInvalid, "nonzero-exit"
		case tr.truncated:
			out.Status, out.InvalidReason = StatusInvalid, "truncated:"+tr.stopReason
		case tr.finalText == nil || strings.TrimSpace(*tr.finalText) == "":
			out.Status, out.InvalidReason = StatusInvalid, "no-final-text"
		}
	}
	if out.Status != StatusOK {
		const maxStderrRead = 1 << 20
		// Read maxStderrRead plus the longest secret length so a secret
		// straddling maxStderrRead is captured whole and masked; if stderr
		// still exceeds the cap, drop the trailing maxLen bytes after masking
		// so a partial secret prefix at the cut cannot leak.
		tail, truncated := readCapped(stderr, maxStderrRead+int64(mask.maxLen))
		tail = []byte(mask.String(string(tail)))
		if truncated && mask.maxLen > 0 {
			if len(tail) > mask.maxLen {
				tail = tail[:len(tail)-mask.maxLen]
			} else {
				tail = nil
			}
		}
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

// HarnessVersion implements VersionedHarnessRunner: the first line of
// pi --version as captured by Preflight, empty before it.
func (r *PiRunner) HarnessVersion() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.harnessVer
}

// DefaultModel implements DefaultModelHarnessRunner: the "<provider>/<model>"
// Pi selects in a trial's isolated environment when TrialSpec.Model is empty.
// Probed lazily once offline and cached; returns "" if unresolved.
func (r *PiRunner) DefaultModel(ctx context.Context) string {
	r.mu.Lock()
	if r.defaultModelProbed {
		v := r.defaultModel
		r.mu.Unlock()
		return v
	}
	r.mu.Unlock()
	pi, err := ResolveTool(r.Pi)
	var def string
	if err == nil {
		def = r.probeDefaultModel(ctx, pi)
	}
	r.mu.Lock()
	r.defaultModel = def
	r.defaultModelProbed = true
	r.mu.Unlock()
	return def
}

var (
	_ VersionedHarnessRunner    = (*PiRunner)(nil)
	_ DefaultModelHarnessRunner = (*PiRunner)(nil)
	_ PreflightRunner           = (*PiRunner)(nil)
)

const versionTimeout = 10 * time.Second

// Preflight implements PreflightRunner. It probes the OS sandbox (unless
// UnsafeNoSandbox), resolves pi to its concrete executable and records
// pi --version, and resolves every code grader tool named in
// graderTools, refusing (ErrRefused) before a model call is spent when any
// is missing. A tool given as a relative path is a package-relative grader
// script, checked per trial instead.
func (r *PiRunner) Preflight(ctx context.Context, graderTools []string) error {
	if _, err := r.sandboxReady(ctx); err != nil {
		return err
	}
	pi, err := ResolveTool(r.Pi)
	if err != nil {
		return Refusef("harness pi %q not found: %v", r.Pi, err)
	}
	v, err := piVersion(ctx, pi)
	if err != nil {
		return Refusef("harness pi %q: --version: %v", r.Pi, err)
	}
	r.mu.Lock()
	r.harnessVer = v
	r.mu.Unlock()
	seen := map[string]bool{}
	for _, t := range graderTools {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		if strings.ContainsRune(t, filepath.Separator) {
			if !filepath.IsAbs(t) {
				continue
			}
			if info, err := os.Stat(t); err != nil || info.IsDir() {
				return Refusef("code grader tool %q not found", t)
			}
			continue
		}
		if _, err := ResolveTool(t); err != nil {
			return Refusef("code grader tool %q not found: %v", t, err)
		}
	}
	resolveTools(helperTools...) // warm the cache before the trials
	return nil
}

// piVersion is the first line of pi --version, run under a shim-free PATH.
func piVersion(ctx context.Context, pi ResolvedTool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, pi.Path, "--version")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+toolset{tools: []ResolvedTool{pi}}.resolvedPATH(os.Getenv("PATH")))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(out)) {
		if v := strings.TrimSpace(line); v != "" {
			return truncate(v, 200), nil
		}
	}
	return "", errors.New("no version printed")
}

// probeDefaultModel queries pi --mode rpc offline (get_state) in the same
// minimal environment and provider set a trial sees, returning
// "<provider>/<model>" or "" if it cannot be resolved unambiguously.
func (r *PiRunner) probeDefaultModel(ctx context.Context, pi ResolvedTool) string {
	tmp, err := os.MkdirTemp("", "shachar-eval-probe-")
	if err != nil {
		return ""
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, d := range []string{"home", "agent", "tmp", "xdg", "xdg/config", "xdg/cache", "xdg/data", "xdg/state"} {
		if err := MkdirPrivate(filepath.Join(tmp, d)); err != nil {
			return ""
		}
	}
	if r.HostAgentDir != "" {
		if store, present, err := readHostStore(r.HostAgentDir); err == nil && present {
			if data := probeAuthCopy(store); data != nil {
				_ = os.WriteFile(filepath.Join(tmp, "agent", authFileName), data, 0o600)
			}
		}
	}
	args := []string{"--mode", "rpc"}
	for i := 0; i < len(PiFlags); i++ {
		switch PiFlags[i] {
		case "-p":
			continue
		case "--mode":
			i++ // skip "json"
			continue
		default:
			args = append(args, PiFlags[i])
		}
	}
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, pi.Path, args...)
	cmd.Dir = tmp
	cmd.Stdin = strings.NewReader("{\"type\":\"get_state\"}\n")
	cmd.Env = []string{
		"PATH=" + toolset{tools: []ResolvedTool{pi}}.resolvedPATH(os.Getenv("PATH")),
		"LANG=C.UTF-8",
		"PI_OFFLINE=1",
		"HOME=" + filepath.Join(tmp, "home"),
		"TMPDIR=" + filepath.Join(tmp, "tmp"),
		"PI_CODING_AGENT_DIR=" + filepath.Join(tmp, "agent"),
		"XDG_CONFIG_HOME=" + filepath.Join(tmp, "xdg", "config"),
		"XDG_CACHE_HOME=" + filepath.Join(tmp, "xdg", "cache"),
		"XDG_DATA_HOME=" + filepath.Join(tmp, "xdg", "data"),
		"XDG_STATE_HOME=" + filepath.Join(tmp, "xdg", "state"),
	}
	for k := range r.Keys {
		cmd.Env = append(cmd.Env, k+"=probe")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var resp struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Success bool   `json:"success"`
			Data    struct {
				Model struct {
					Provider string `json:"provider"`
					ID       string `json:"id"`
				} `json:"model"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(line), &resp) != nil {
			continue
		}
		if resp.Type != "response" || resp.Command != "get_state" || !resp.Success {
			continue
		}
		p, id := strings.TrimSpace(resp.Data.Model.Provider), strings.TrimSpace(resp.Data.Model.ID)
		if p == "" || id == "" || p == "unknown" || id == "unknown" {
			return ""
		}
		return p + "/" + id
	}
	return ""
}

// sandboxReady probes the OS sandbox once per runner (UnsafeNoSandbox
// skips it) and returns its binary; a failure is a refusal.
func (r *PiRunner) sandboxReady(ctx context.Context) (string, error) {
	if r.UnsafeNoSandbox {
		return "", nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sandbox != "" {
		return r.sandbox, nil
	}
	bin, err := probeSandbox(ctx, r.SandboxBin)
	if err != nil {
		return "", errSandboxUnavailable(err)
	}
	r.sandbox = bin
	return bin, nil
}

// trialTools resolves pi and the tools a trial's agent and graders need.
// Sandboxed, an unresolvable pi is a refusal; unsandboxed, pi runs as
// given so a missing one fails as it always did.
func (r *PiRunner) trialTools(spec TrialSpec) (string, toolset, error) {
	names := slices.Clone(helperTools)
	for _, g := range spec.Graders {
		// A bare name or an absolute path (which Preflight checks); a
		// relative path is a package-relative script under the grader root.
		if len(g.Command) > 0 && (!strings.ContainsRune(g.Command[0], filepath.Separator) || filepath.IsAbs(g.Command[0])) {
			names = append(names, g.Command[0])
		}
	}
	tools := resolveTools(names...)
	pi, err := ResolveTool(r.Pi)
	if err != nil {
		if !r.UnsafeNoSandbox {
			return "", tools, Refusef("harness pi %q not found: %v", r.Pi, err)
		}
		return r.Pi, tools, nil
	}
	tools.tools = append([]ResolvedTool{pi}, tools.tools...)
	return pi.Path, tools, nil
}

// trialConfiner is the sandbox for one trial: the scratch writable, the
// tool roots and the Go module cache readable, the real home, the host
// repository and the spec's blocked paths unreadable.
func trialConfiner(bin string, s scratch, spec TrialSpec, tools toolset) (*confiner, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil, Refusef("eval sandbox: the home directory to block is unknown: %v", err)
	}
	ro := tools.mounts()
	if m := hostGoModCache(); m != "" {
		if info, err := os.Stat(m); err == nil && info.IsDir() {
			ro = append(ro, m)
		}
	}
	blocked := slices.Clone(spec.BlockedReadPaths)
	if spec.Worktree != nil {
		blocked = append(blocked, spec.Worktree.RepoRoot)
	}
	for i, b := range blocked {
		if abs, err := filepath.Abs(b); err == nil {
			blocked[i] = abs
		}
	}
	return &confiner{bin: bin, base: sandboxPolicy{
		Scratch: s.root, Work: s.work, ReadOnly: ro, Home: home, Blocked: blocked}}, nil
}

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

// optionalFlags renders the optional tool and thinking flags and validates
// the system-prompt file, returning its absolute path (Run copies it into
// the scratch). Unset fields add nothing, so a trial that sets none of them
// runs exactly the argv it always did.
func optionalFlags(spec TrialSpec) ([]string, string, error) {
	var sysPrompt string
	var args []string
	if spec.Thinking != "" {
		args = append(args, "--thinking", spec.Thinking)
	}
	if p := spec.AppendSystemPromptFile; p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, "", Refusef("--append-system-prompt %s: %v", p, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, "", Refusef("--append-system-prompt %s: %v", p, trimPathError(err))
		}
		if !info.Mode().IsRegular() {
			return nil, "", Refusef("--append-system-prompt %s: not a regular file", p)
		}
		sysPrompt = abs
	}
	if len(spec.ExcludeTools) > 0 {
		for _, t := range spec.ExcludeTools {
			if t == "" || strings.ContainsAny(t, ", \t\n") {
				return nil, "", Refusef("--exclude-tools: malformed tool name %q", t)
			}
		}
		args = append(args, "--exclude-tools", strings.Join(spec.ExcludeTools, ","))
	}
	return args, sysPrompt, nil
}

// copySystemPrompt copies the system-prompt file to <scratch>/prompt/
// system.md (0600), so no host path enters the trial's argv or sandbox.
func copySystemPrompt(s scratch, src string) (string, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return "", Refusef("--append-system-prompt %s: %v", src, trimPathError(err))
	}
	dest := filepath.Join(s.root, "prompt", "system.md")
	return dest, os.WriteFile(dest, data, 0o600)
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
func (r *PiRunner) exec(ctx context.Context, timeout time.Duration, argv []string, work string, env []string, stdout, stderr *os.File) (string, string, *int, time.Duration, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = work, env, stdout, stderr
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
// environment with the resolved, shim-free host PATH: code graders run under
// it, so a fixture shim never shadows the sh, python3 or jq a grader relies
// on.
type scratch struct {
	root, work, tmp string
	// grader is the host-only directory, outside root, of the grader
	// inputs; graders see it read-only.
	grader  string
	skill   string
	catalog []string
	env     []string
	// shims are the copied fixture bin directories the trial, never a grader,
	// finds first on PATH.
	shims []string
	// box confines pi and the graders; nil runs them unconfined.
	box *confiner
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

func newScratch(root string, spec TrialSpec, tools toolset) (scratch, error) {
	s := scratch{root: root, work: filepath.Join(root, "work"), tmp: filepath.Join(root, "tmp")}
	if err := os.Chmod(root, 0o700); err != nil {
		return s, err
	}
	dirs := []string{"home", "work", "agent", "tmp", "skills", "xdg", "prompt", "gocache",
		"xdg/config", "xdg/cache", "xdg/data", "xdg/state"}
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
		"PATH=" + tools.resolvedPATH(path), "LANG=C.UTF-8", "PI_OFFLINE=1",
		"HOME=" + filepath.Join(root, "home"), "TMPDIR=" + s.tmp,
		"PI_CODING_AGENT_DIR=" + filepath.Join(root, "agent"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "xdg", "config"),
		"XDG_CACHE_HOME=" + filepath.Join(root, "xdg", "cache"),
		"XDG_DATA_HOME=" + filepath.Join(root, "xdg", "data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "xdg", "state"),
	}
	s.env = append(s.env, goEnv(filepath.Join(root, "gocache"))...)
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

// createPrivate creates path (which must not exist) 0600 for reading and
// writing.
func createPrivate(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

// removeInScratch removes path, inside root, without following a symlink
// out of root: the agent may have replaced any directory on the way.
func removeInScratch(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	rt, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = rt.Close() }()
	return rt.Remove(rel)
}

// readCapped reads up to limit bytes of f from its start and reports
// whether it was longer.
func readCapped(f *os.File, limit int64) ([]byte, bool) {
	data, err := io.ReadAll(io.NewSectionReader(f, 0, limit+1))
	if err != nil && !errors.Is(err, io.EOF) {
		return data, false
	}
	if int64(len(data)) > limit {
		return data[:limit], true
	}
	return data, false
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

// goEnv lets go test run offline in any trial: the host module cache
// (never fetched into, as the proxy and checksum database are off) and a
// scratch-local build cache.
func goEnv(gocache string) []string {
	env := []string{"GOCACHE=" + gocache, "GOPROXY=off", "GOSUMDB=off"}
	if m := hostGoModCache(); m != "" {
		env = append(env, "GOMODCACHE="+m)
	}
	return env
}
