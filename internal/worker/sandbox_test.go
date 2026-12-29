package worker

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/sandbox"
)

func TestWorkerSandboxWrapsTheAgentAndJournalsIt(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "bwrap.args")
	fake := fakeSandboxBinary(t, "bwrap", record, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
	marker := filepath.Join(dir, "ran")
	path := journalPath(t)
	seams := &fakeSeams{which: "/usr/bin/systemd-run"}
	platform := fakePlatform(seams)
	code := Run(Options{
		RunID:       "run-sbx",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "touch " + marker},
		Clock:       frozen,
		SpawnToken:  "tok",
		Sandbox:     &config.Sandbox{Backend: "bwrap", Network: "none", ExtraRWPaths: []string{dir}},
		SandboxSpec: sandbox.Spec{HomeDir: t.TempDir()},
		SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return fake, nil }},
		Limits:      &config.Limits{Cpu: true, ReserveCores: 1},
		Platform:    &platform,
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the agent did not run through the sandbox: %v", err)
	}
	args, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--unshare-net", "--bind", dir, filepath.Dir(path)} {
		if !strings.Contains(string(args), want+"\n") {
			t.Errorf("sandbox argv lacks %q:\n%s", want, args)
		}
	}
	records := readJournal(t, path)
	names := eventNames(records)
	if len(names) != 4 || names[0] != events.WorkerStarted || names[1] != events.WorkerSandbox ||
		names[2] != events.WorkerLimits || names[3] != events.WorkerFinished {
		t.Fatalf("journalled %v, want started, sandbox, limits, finished", names)
	}
	data := recordNamed(t, records, events.WorkerSandbox).Data
	if data["backend"] != "bwrap" || data["network"] != "none" || data["active"] != true || data["spawn"] != "tok" {
		t.Errorf("worker.sandbox data = %v", data)
	}
}

func TestWorkerSandboxFailsClosedWhenTheBackendIsMissing(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	path := journalPath(t)
	code := Run(Options{
		RunID:       "run-sbx-missing",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "touch " + marker},
		Clock:       frozen,
		Sandbox:     &config.Sandbox{Backend: "auto"},
		SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return "", os.ErrNotExist }},
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != exitCouldNotStart {
		t.Errorf("exit = %d, want %d", code, exitCouldNotStart)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the agent ran unsandboxed although the sandbox binary is missing")
	}
	records := readJournal(t, path)
	if got := eventNames(records); len(got) != 2 || got[1] != events.WorkerFailed {
		t.Fatalf("journalled %v, want started then failed (and no worker.sandbox)", got)
	}
	if msg, _ := recordNamed(t, records, events.WorkerFailed).Data["error"].(string); !strings.Contains(msg, "not on PATH") {
		t.Errorf("worker.failed error = %q, want it to name the missing binary", msg)
	}
}

func TestWorkerSandboxNoneJournalsNothing(t *testing.T) {
	path := journalPath(t)
	Run(Options{
		RunID:       "run-sbx-none",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Sandbox:     &config.Sandbox{Backend: "none"},
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if got := eventNames(readJournal(t, path)); len(got) != 2 {
		t.Fatalf("journalled %v, want only started and finished", got)
	}
}

func TestWorkerSandboxRemovesTheSeatbeltProfileOnExit(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "sandbox-exec.args")
	fake := fakeSandboxBinary(t, "sandbox-exec", record, `shift 2; exec "$@"`)
	tmp := t.TempDir()
	path := journalPath(t)
	code := Run(Options{
		RunID:       "run-sbx-sb",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Sandbox:     &config.Sandbox{Backend: "sandbox-exec"},
		SandboxSpec: sandbox.Spec{HomeDir: t.TempDir()},
		SandboxHost: sandbox.Host{GOOS: "darwin", TempDir: tmp, LookPath: func(string) (string, error) { return fake, nil }},
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	args, err := os.ReadFile(record)
	if err != nil || !strings.HasPrefix(string(args), "-f\n"+tmp) {
		t.Fatalf("sandbox-exec argv = %q, %v; want -f <profile under %s>", args, err, tmp)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "shachar-sandbox-*.sb")); len(left) != 0 {
		t.Errorf("profile left behind after the agent exited: %v", left)
	}
}

func TestWorkerSandboxPreparesPrivateDirectoriesBeforeWrapping(t *testing.T) {
	dir := t.TempDir()
	record := filepath.Join(dir, "bwrap.args")
	fake := fakeSandboxBinary(t, "bwrap", record, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
	state := filepath.Join(dir, "state")
	openspec := filepath.Join(dir, "stealth", "openspec")
	code := Run(Options{
		RunID:       "run-sbx-dirs",
		JournalFile: journalPath(t),
		StateDir:    state,
		Argv:        []string{"sh", "-c", "true"},
		Clock:       frozen,
		Sandbox:     &config.Sandbox{Backend: "bwrap"},
		SandboxSpec: sandbox.Spec{HomeDir: t.TempDir(), OpenSpecRoot: openspec},
		SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return fake, nil }},
		stdout:      &bytes.Buffer{},
		stderr:      &bytes.Buffer{},
	})
	if code != 0 {
		t.Fatalf("exit = %d, want 0", code)
	}
	args, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(state, "runs", config.SchedulerRunID), openspec} {
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v; want a 0700 directory created before the sandbox started", d, info, err)
		}
		if !strings.Contains(string(args), "--bind\n"+d+"\n"+d+"\n") {
			t.Errorf("%s is not bound read-write into the sandbox:\n%s", d, args)
		}
	}
	hubState := filepath.Join(state, "hub-state")
	if info, err := os.Stat(hubState); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("%s: %v, %v; want a 0700 directory created before the sandbox started", hubState, info, err)
	}
	if !strings.Contains(string(args), "--ro-bind\n"+hubState+"\n"+hubState+"\n") {
		t.Errorf("%s is not bound read-only into the sandbox:\n%s", hubState, args)
	}
	if strings.Contains(string(args), "--bind\n"+hubState+"\n"+hubState+"\n") {
		t.Errorf("%s must never be bound read-write into the sandbox:\n%s", hubState, args)
	}
}

func TestWorkerSandboxAppliesTheEnvironmentDelta(t *testing.T) {
	cases := []struct {
		backend, goos, body string
		want                map[string]string
	}{
		{"bwrap", "linux", `while [ "$1" != "--" ]; do shift; done; shift; while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`,
			map[string]string{sandbox.ProxyUserinfoEnv: "u:p"}},
		{"sandbox-exec", "darwin", `shift 2; exec "$@"`,
			map[string]string{"HTTPS_PROXY": "http://u:p@127.0.0.1:", "http_proxy": "http://u:p@127.0.0.1:"}},
	}
	for _, tc := range cases {
		t.Run(tc.backend, func(t *testing.T) {
			t.Setenv("NO_PROXY", "internal.example")
			t.Setenv("no_proxy", "internal.example")
			dir := t.TempDir()
			fake := fakeSandboxBinary(t, tc.backend, filepath.Join(dir, "args"), tc.body)
			out := filepath.Join(dir, "env")
			code := Run(Options{
				RunID:       "run-sbx-env",
				JournalFile: journalPath(t),
				Argv:        []string{"sh", "-c", "env > " + out},
				Clock:       frozen,
				Sandbox:     &config.Sandbox{Backend: tc.backend, Network: "proxy-only", Proxy: "http://u:p@proxy.example:3128"},
				SandboxSpec: sandbox.Spec{HomeDir: t.TempDir()},
				SandboxHost: sandbox.Host{GOOS: tc.goos, TempDir: t.TempDir(),
					LookPath:   func(string) (string, error) { return fake, nil },
					Executable: func() (string, error) { return "/opt/shachar", nil }},
				stdout: &bytes.Buffer{},
				stderr: &bytes.Buffer{},
			})
			if code != 0 {
				t.Fatalf("exit = %d, want 0", code)
			}
			raw, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			env := map[string]string{}
			for _, line := range strings.Split(string(raw), "\n") {
				if k, v, ok := strings.Cut(line, "="); ok {
					env[k] = v
				}
			}
			for k, prefix := range tc.want {
				if !strings.HasPrefix(env[k], prefix) {
					t.Errorf("%s = %q, want prefix %q", k, env[k], prefix)
				}
			}
			for _, k := range []string{"NO_PROXY", "no_proxy"} {
				if v, ok := env[k]; ok {
					t.Errorf("%s=%q reached the agent; proxy-only must clear it", k, v)
				}
			}
		})
	}
}

// @spec-drift-reviewed: lotan-3yyzy.18
// @spec-ref: openspec/specs/lotan/worker/spec.md#Worker environment scrubbing
func TestWorkerSandboxCargoTargetDirBinding(t *testing.T) {
	t.Run("safe path created and bound RW in bwrap", func(t *testing.T) {
		home := t.TempDir()
		safeDir := filepath.Join(t.TempDir(), "cargo-shared")
		t.Setenv("CARGO_TARGET_DIR", safeDir)

		bwrapDir := t.TempDir()
		bwrapRecord := filepath.Join(bwrapDir, "bwrap.args")
		fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapRecord, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
		code := Run(Options{
			RunID:       "run-cargo-bwrap",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", "true"},
			Clock:       frozen,
			Sandbox:     &config.Sandbox{Backend: "bwrap"},
			SandboxSpec: sandbox.Spec{HomeDir: home},
			SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return fakeBwrap, nil }},
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("bwrap exit = %d, want 0", code)
		}
		if info, err := os.Stat(safeDir); err != nil || !info.IsDir() {
			t.Fatalf("safe CARGO_TARGET_DIR %s was not created: %v", safeDir, err)
		}
		args, err := os.ReadFile(bwrapRecord)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(args), "--bind\n"+safeDir+"\n"+safeDir+"\n") {
			t.Errorf("bwrap argv lacks RW bind for %s:\n%s", safeDir, args)
		}
	})

	t.Run("unsafe path is never auto-bound", func(t *testing.T) {
		home := t.TempDir()
		unsafeDir := filepath.Join(home, ".ssh")
		if err := os.MkdirAll(unsafeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		bwrapDir := t.TempDir()
		bwrapRecord := filepath.Join(bwrapDir, "bwrap.args")
		fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapRecord, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
		code := Run(Options{
			RunID:       "run-cargo-unsafe",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", "true"},
			ExtraEnv:    map[string]string{"CARGO_TARGET_DIR": "~/.ssh"},
			Clock:       frozen,
			Sandbox:     &config.Sandbox{Backend: "bwrap"},
			SandboxSpec: sandbox.Spec{HomeDir: home},
			SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return fakeBwrap, nil }},
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("bwrap exit = %d, want 0", code)
		}
		args, err := os.ReadFile(bwrapRecord)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(args), "--bind\n"+unsafeDir+"\n"+unsafeDir+"\n") {
			t.Errorf("unsafe CARGO_TARGET_DIR was bound RW in bwrap:\n%s", args)
		}
	})

	t.Run("unset CARGO_TARGET_DIR is not injected or bound", func(t *testing.T) {
		t.Setenv("CARGO_TARGET_DIR", "")
		_ = os.Unsetenv("CARGO_TARGET_DIR")
		home := t.TempDir()
		worktree := t.TempDir()
		bwrapDir := t.TempDir()
		bwrapRecord := filepath.Join(bwrapDir, "bwrap.args")
		fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapRecord, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
		jpath := journalPath(t)
		out := filepath.Join(worktree, "env")
		code := Run(Options{
			RunID:       "run-cargo-unset",
			JournalFile: jpath,
			Argv:        []string{"sh", "-c", "env > " + out},
			Clock:       frozen,
			Sandbox:     &config.Sandbox{Backend: "bwrap"},
			SandboxSpec: sandbox.Spec{HomeDir: home, WorktreeDir: worktree},
			SandboxHost: sandbox.Host{GOOS: "linux", LookPath: func(string) (string, error) { return fakeBwrap, nil }},
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		rawEnv, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawEnv), "CARGO_TARGET_DIR=") {
			t.Errorf("unset CARGO_TARGET_DIR was injected into child env:\n%s", rawEnv)
		}
		args, err := os.ReadFile(bwrapRecord)
		if err != nil {
			t.Fatal(err)
		}
		allowed := map[string]bool{worktree: true, filepath.Dir(jpath): true}
		lines := strings.Split(strings.TrimSpace(string(args)), "\n")
		for i := 0; i+2 < len(lines); i++ {
			if lines[i] == "--bind" && !allowed[lines[i+1]] {
				t.Errorf("unexpected RW bind %q in bwrap argv when CARGO_TARGET_DIR is unset:\n%s", lines[i+1], args)
			}
		}
	})
}

func nonLoopbackResolv(name string) ([]byte, error) {
	if name == "/etc/resolv.conf" {
		return []byte("nameserver 192.0.2.53\n"), nil
	}
	return nil, os.ErrNotExist
}

func TestWorkerSandboxIsolatedForwardsAllowHostPorts(t *testing.T) {
	dir := t.TempDir()
	pastaArgs := filepath.Join(dir, "pasta.args")
	bwrapArgs := filepath.Join(dir, "bwrap.args")
	fakePasta := fakeSandboxBinary(t, "pasta", pastaArgs, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
	fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapArgs, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
	path := journalPath(t)
	code := Run(Options{
		RunID:       "run-sbx-iso",
		JournalFile: path,
		Argv:        []string{"sh", "-c", "exit 42"},
		Clock:       frozen,
		SpawnToken:  "tok",
		Sandbox: &config.Sandbox{
			Backend:        "bwrap",
			Network:        "isolated",
			AllowHostPorts: []int{5432, 4318},
		},
		SandboxSpec: sandbox.Spec{HomeDir: t.TempDir()},
		SandboxHost: sandbox.Host{
			GOOS:     "linux",
			ReadFile: nonLoopbackResolv,
			LookPath: func(name string) (string, error) {
				switch name {
				case "pasta":
					return fakePasta, nil
				case "bwrap":
					return fakeBwrap, nil
				default:
					return "", os.ErrNotExist
				}
			},
		},
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	})
	if code != 42 {
		t.Fatalf("exit = %d, want 42 (natural exit code preserved)", code)
	}
	args, err := os.ReadFile(pastaArgs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), "-T\n4318,5432\n") {
		t.Errorf("pasta argv did not receive sorted allow_host_ports:\n%s", args)
	}
	records := readJournal(t, path)
	sbxData := recordNamed(t, records, events.WorkerSandbox).Data
	if sbxData["backend"] != "bwrap" || sbxData["network"] != "isolated" || sbxData["active"] != true {
		t.Errorf("worker.sandbox = %v", sbxData)
	}
	fin := recordNamed(t, records, events.WorkerFinished)
	if got := numberField(t, fin, "exit_code"); got != "42" {
		t.Errorf("worker.finished exit_code = %s, want 42", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/spec.md#Process-group termination for wrapped network-isolated sandboxes
func TestWorkerSandboxProcessGroupReapsOrphansAndRecordsSignalExit(t *testing.T) {
	dir := t.TempDir()
	childPIDFile := filepath.Join(dir, "child.pid")
	// Fake pasta mimics real pasta: traps SIGTERM and exits 0 after starting a
	// background child in the same process group. Process-group signalling
	// (-pgid) must reap the background child and record exit_code -15.
	pastaScript := `trap 'exit 0' TERM
sleep 60 &
echo $! > '` + childPIDFile + `'
wait`
	fakePasta := fakeSandboxBinary(t, "pasta", filepath.Join(dir, "pasta.args"), pastaScript)
	fakeBwrap := fakeSandboxBinary(t, "bwrap", filepath.Join(dir, "bwrap.args"), `true`)
	path := journalPath(t)

	published := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "run-sbx-pgid",
			JournalFile: path,
			Argv:        []string{"true"},
			Clock:       frozen,
			Sandbox:     &config.Sandbox{Backend: "bwrap", Network: "isolated"},
			SandboxSpec: sandbox.Spec{HomeDir: t.TempDir()},
			SandboxHost: sandbox.Host{
				GOOS:     "linux",
				ReadFile: nonLoopbackResolv,
				LookPath: func(name string) (string, error) {
					switch name {
					case "pasta":
						return fakePasta, nil
					case "bwrap":
						return fakeBwrap, nil
					default:
						return "", os.ErrNotExist
					}
				},
			},
			afterStart: func(term *terminating) {
				go func() {
					awaitPublished(t, term)
					close(published)
				}()
			},
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
		})
	}()

	<-published
	deadline := time.Now().Add(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var childPID int
	for {
		if raw, err := os.ReadFile(childPIDFile); err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
				childPID = pid
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for background child PID")
		}
		<-tick.C
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	code := <-done
	if code != -int(syscall.SIGTERM) {
		t.Errorf("exit = %d, want %d", code, -int(syscall.SIGTERM))
	}
	fin := recordNamed(t, readJournal(t, path), events.WorkerFinished)
	if got := numberField(t, fin, "exit_code"); got != strconv.Itoa(-int(syscall.SIGTERM)) {
		t.Errorf("worker.finished exit_code = %s, want %d", got, -int(syscall.SIGTERM))
	}
	// Verify the background child in the same process group was reaped (no orphan).
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if err == syscall.ESRCH {
			break
		}
		if time.Now().After(reapDeadline) {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("background child pid %d survived process-group SIGTERM (err=%v)", childPID, err)
		}
		<-tick.C
	}
}

func findHostPIDsByCmdline(needle string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	needleBytes := []byte(needle)
	var pids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if bytes.Contains(raw, needleBytes) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func TestWorkerSandboxLiveIsolatedReapsDescendants(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("live pasta + bwrap test requires Linux")
	}
	host := sandbox.DefaultHost()
	host.TempDir = t.TempDir()
	if err := sandbox.ValidateHost(config.Sandbox{Backend: sandbox.BackendBwrap, Network: sandbox.NetworkIsolated}, "", "", nil, t.TempDir(), host); err != nil {
		t.Skipf("pasta + bwrap unavailable: %v", err)
	}
	pastaBin, _ := host.LookPath("pasta")
	bwrapBin, _ := host.LookPath("bwrap")
	probe := exec.Command(pastaBin, "--quiet", "--config-net", "-t", "none", "-u", "none", "-T", "none", "-U", "none", "--no-map-gw", //nolint:gosec // fixed probe
		"--", bwrapBin, "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--", "true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("pasta + bwrap cannot run here: %v: %s", err, out)
	}

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	path := journalPath(t)

	t.Cleanup(func() {
		for _, pid := range findHostPIDsByCmdline(readyFile) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	published := make(chan struct{})
	done := make(chan int, 1)
	// Use *os.File for stdout/stderr to match production (os.Stdout/os.Stderr):
	// non-*os.File writers make os/exec create pipe copiers that block cmd.Wait
	// until every descendant closes the pipe, before worker's post-Wait SIGKILL
	// can run.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()
	stderrPath := filepath.Join(dir, "stderr.log")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stderrFile.Close() }()
	readStderr := func() string {
		raw, _ := os.ReadFile(stderrPath)
		return string(raw)
	}
	go func() {
		done <- Run(Options{
			RunID:       "run-sbx-live-reap",
			JournalFile: path,
			Argv:        []string{"sh", "-c", `touch "$1"; sleep 300`, "_", readyFile},
			Clock:       frozen,
			Sandbox: &config.Sandbox{
				Backend:      sandbox.BackendBwrap,
				Network:      sandbox.NetworkIsolated,
				ExtraRWPaths: []string{dir},
			},
			SandboxSpec: sandbox.Spec{
				WorktreeDir: t.TempDir(),
				HomeDir:     t.TempDir(),
			},
			SandboxHost: host,
			afterStart: func(term *terminating) {
				go func() {
					awaitPublished(t, term)
					close(published)
				}()
			},
			stdout: devNull,
			stderr: stderrFile,
		})
	}()

	<-published
	deadline := time.Now().Add(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			t.Fatalf("timed out waiting for isolated agent to start (stderr=%s)", readStderr())
		}
		<-tick.C
	}

	beforePIDs := findHostPIDsByCmdline(readyFile)
	if len(beforePIDs) < 2 {
		t.Fatalf("expected pasta + bwrap/agent host processes matching %s before SIGTERM, found %v", readyFile, beforePIDs)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for worker.Run to return after SIGTERM")
	}
	if code != -int(syscall.SIGTERM) {
		t.Errorf("exit = %d, want %d (stderr=%s)", code, -int(syscall.SIGTERM), readStderr())
	}
	fin := recordNamed(t, readJournal(t, path), events.WorkerFinished)
	if got := numberField(t, fin, "exit_code"); got != strconv.Itoa(-int(syscall.SIGTERM)) {
		t.Errorf("worker.finished exit_code = %s, want %d", got, -int(syscall.SIGTERM))
	}

	// Verify zero surviving descendant processes remain after worker.Run returns.
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		survivors := findHostPIDsByCmdline(readyFile)
		if len(survivors) == 0 {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("isolated pasta+bwrap descendants survived SIGTERM (before=%v, survivors=%v)", beforePIDs, survivors)
		}
		<-tick.C
	}
}

func TestWrapSandboxEmptyJournalAndAgyAppDataDir(t *testing.T) {
	host := sandbox.Host{
		GOOS:     "linux",
		LookPath: func(string) (string, error) { return "/usr/bin/bwrap", nil },
	}
	t.Run("empty journal does not default StateRunDir to dot", func(t *testing.T) {
		res, w, err := wrapSandbox(Options{
			Sandbox:     &config.Sandbox{Backend: sandbox.BackendBwrap, Network: sandbox.NetworkFull},
			SandboxSpec: sandbox.Spec{HomeDir: t.TempDir(), WorktreeDir: t.TempDir()},
			SandboxHost: host,
		}, []string{"true"}, nil)
		if err != nil || w == nil {
			t.Fatalf("wrapSandbox: w=%v err=%v", w, err)
		}
		defer res.Cleanup()
		for i := 0; i+2 < len(res.Argv); i++ {
			if res.Argv[i] == "--bind" && (res.Argv[i+1] == "." || res.Argv[i+2] == ".") {
				t.Fatalf("wrapSandbox with empty JournalFile bound dot: %v", res.Argv)
			}
		}
	})

	t.Run("agy with absolute StateRunDir defaults AgyAppDataDir", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o700); err != nil {
			t.Fatal(err)
		}
		runDir := filepath.Join(t.TempDir(), "runs", "run-agy")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		res, w, err := wrapSandbox(Options{
			JournalFile: filepath.Join(runDir, "journal.jsonl"),
			Sandbox:     &config.Sandbox{Backend: sandbox.BackendBwrap, Network: sandbox.NetworkFull},
			SandboxSpec: sandbox.Spec{HomeDir: home, WorktreeDir: t.TempDir(), Harness: config.WorkerHarnessAgy},
			SandboxHost: host,
		}, []string{"agy", "acp"}, nil)
		if err != nil || w == nil {
			t.Fatalf("wrapSandbox(agy): w=%v err=%v", w, err)
		}
		defer res.Cleanup()
		wantSrc := filepath.Join(runDir, "agy-data")
		wantDst := filepath.Join(home, ".gemini", "antigravity-cli")
		found := false
		for i := 0; i+2 < len(res.Argv); i++ {
			if res.Argv[i] == "--bind" && res.Argv[i+1] == wantSrc && res.Argv[i+2] == wantDst {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("wrapSandbox(agy) argv missing --bind %s %s:\n%v", wantSrc, wantDst, res.Argv)
		}
	})
}
