package worker

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestWorkerSandboxCargoTargetDirBinding(t *testing.T) {
	t.Run("safe path created and bound RW in bwrap and seatbelt", func(t *testing.T) {
		home := t.TempDir()
		safeDir := filepath.Join(t.TempDir(), "cargo-shared")
		t.Setenv("CARGO_TARGET_DIR", safeDir)

		// bwrap
		bwrapDir := t.TempDir()
		bwrapRecord := filepath.Join(bwrapDir, "bwrap.args")
		fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapRecord, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
		envOut := filepath.Join(bwrapDir, "env")
		code := Run(Options{
			RunID:       "run-cargo-bwrap",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", "env > " + envOut},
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
		rawEnv, err := os.ReadFile(envOut)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawEnv), "CARGO_TARGET_DIR="+safeDir+"\n") {
			t.Errorf("child env missing CARGO_TARGET_DIR=%s", safeDir)
		}

		// seatbelt
		sbDir := t.TempDir()
		sbProfile := filepath.Join(sbDir, "captured.sb")
		fakeSB := fakeSandboxBinary(t, "sandbox-exec", filepath.Join(sbDir, "sb.args"), `cp "$2" `+sbProfile+`; shift 2; exec "$@"`)
		code = Run(Options{
			RunID:       "run-cargo-sb",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", "true"},
			Clock:       frozen,
			Sandbox:     &config.Sandbox{Backend: "sandbox-exec"},
			SandboxSpec: sandbox.Spec{HomeDir: home},
			SandboxHost: sandbox.Host{GOOS: "darwin", TempDir: t.TempDir(), LookPath: func(string) (string, error) { return fakeSB, nil }},
			stdout:      &bytes.Buffer{},
			stderr:      &bytes.Buffer{},
		})
		if code != 0 {
			t.Fatalf("seatbelt exit = %d, want 0", code)
		}
		profile, err := os.ReadFile(sbProfile)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(profile), `(subpath "`+safeDir+`")`) {
			t.Errorf("seatbelt profile lacks RW subpath for %s:\n%s", safeDir, profile)
		}
	})

	t.Run("unsafe paths are never auto-bound", func(t *testing.T) {
		home := t.TempDir()
		for _, sub := range []string{".lotan/target", ".shachar/target", ".ssh"} {
			if err := os.MkdirAll(filepath.Join(home, sub), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			name, raw, expanded string
		}{
			{"root", "/", "/"},
			{"home", "~", home},
			{"lotan", "~/.lotan/target", filepath.Join(home, ".lotan/target")},
			{"shachar", "~/.shachar/target", filepath.Join(home, ".shachar/target")},
			{"ssh", "~/.ssh", filepath.Join(home, ".ssh")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bwrapDir := t.TempDir()
				bwrapRecord := filepath.Join(bwrapDir, "bwrap.args")
				fakeBwrap := fakeSandboxBinary(t, "bwrap", bwrapRecord, `while [ "$1" != "--" ]; do shift; done; shift; exec "$@"`)
				code := Run(Options{
					RunID:       "run-cargo-unsafe-" + tc.name,
					JournalFile: journalPath(t),
					Argv:        []string{"sh", "-c", "true"},
					ExtraEnv:    map[string]string{"CARGO_TARGET_DIR": tc.raw},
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
				if strings.Contains(string(args), "--bind\n"+tc.expanded+"\n"+tc.expanded+"\n") {
					t.Errorf("unsafe CARGO_TARGET_DIR %q was bound RW in bwrap:\n%s", tc.raw, args)
				}
			})
		}
	})

	t.Run("unset CARGO_TARGET_DIR is not injected", func(t *testing.T) {
		t.Setenv("CARGO_TARGET_DIR", "")
		_ = os.Unsetenv("CARGO_TARGET_DIR")
		dir := t.TempDir()
		out := filepath.Join(dir, "env")
		code := Run(Options{
			RunID:       "run-cargo-unset",
			JournalFile: journalPath(t),
			Argv:        []string{"sh", "-c", "env > " + out},
			Clock:       frozen,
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
	})
}
