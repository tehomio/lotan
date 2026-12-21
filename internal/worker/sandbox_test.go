package worker

import (
	"bytes"
	"os"
	"path/filepath"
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
