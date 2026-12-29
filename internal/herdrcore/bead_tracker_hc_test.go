package herdrcore

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func findBeadTrackerScript(t *testing.T) string {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", ".lotan", "scripts", "bead_tracker.py"))
	if err != nil {
		t.Fatalf("resolve bead_tracker.py path: %v", err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("stat bead_tracker.py: %v", err)
	}
	return script
}

func writeExecutableStub(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", name, err)
	}
	return path
}

func readArgvLog(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read argv log %s: %v", path, err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if line == "" {
			continue
		}
		calls = append(calls, strings.Split(line, "\x1f"))
	}
	return calls
}

type beadTrackerStubs struct {
	python   string
	script   string
	repoDir  string
	binDir   string
	hcLog    string
	herdrLog string
}

func setupBeadTrackerStubs(t *testing.T) beadTrackerStubs {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available on PATH")
	}
	binDir := t.TempDir()
	repoDir := t.TempDir()
	hcLog := filepath.Join(t.TempDir(), "hc.log")
	herdrLog := filepath.Join(t.TempDir(), "herdr.log")

	writeExecutableStub(t, binDir, "bd", `
case "$1" in
  show)
    printf '[{"id":"%s","status":"open","labels":[]}]\n' "$2"
    exit 0
    ;;
  config)
    printf '{"value":"tester"}\n'
    exit 0
    ;;
  update)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`)
	writeExecutableStub(t, binDir, "lotan", `
printf '{"durable":true,"reason":"ok","attempts":[]}\n'
exit 0
`)

	t.Setenv("PATH", binDir)
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_BIN_PATH", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("LOTAN_BIN", "")
	t.Setenv("TEVEL_SHACHAR_BIN", "")
	t.Setenv("LOTAN_HUB_LEASE", "")
	t.Setenv("LOTAN_RUN", "")
	t.Setenv("BEADS_ACTOR", "")

	return beadTrackerStubs{
		python:   python,
		script:   findBeadTrackerScript(t),
		repoDir:  repoDir,
		binDir:   binDir,
		hcLog:    hcLog,
		herdrLog: herdrLog,
	}
}

func (s beadTrackerStubs) installArgvStub(t *testing.T, name, logPath string, exitCode int) {
	t.Helper()
	body := `
first=1
for arg in "$@"; do
  if [ "$first" -eq 0 ]; then
    printf '\037' >> "` + logPath + `"
  fi
  printf '%s' "$arg" >> "` + logPath + `"
  first=0
done
printf '\n' >> "` + logPath + `"
exit ` + strconv.Itoa(exitCode) + `
`
	writeExecutableStub(t, s.binDir, name, body)
}

func (s beadTrackerStubs) runClaim(t *testing.T, extraArgs ...string) (int, map[string]any) {
	t.Helper()
	args := append([]string{s.script, "--repo", s.repoDir, "claim"}, extraArgs...)
	cmd := exec.Command(s.python, args...)
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run bead_tracker.py: %v\noutput:\n%s", err, string(out))
		}
		exitCode = exitErr.ExitCode()
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("parse bead_tracker.py JSON: %v\noutput:\n%s", err, string(out))
	}
	return exitCode, parsed
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Workflow claim labels the hc terminal
func TestBeadTrackerClaimLabelsHCTerminal(t *testing.T) {
	t.Run("claim inside hc terminal sets task label", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 0)
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (res=%v)", code, res)
		}
		if got := res["hc_label"]; got != "build: tevel-1" {
			t.Fatalf("hc_label = %v, want %q", got, "build: tevel-1")
		}
		wantCalls := [][]string{{"label", "t7", "task=build: tevel-1"}}
		if got := readArgvLog(t, s.hcLog); !reflect.DeepEqual(got, wantCalls) {
			t.Fatalf("hc calls = %#v, want %#v", got, wantCalls)
		}
	})

	t.Run("hc label failure does not fail claim", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 1)
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if res["replicated"] != true {
			t.Fatalf("replicated = %v, want true", res["replicated"])
		}
		if got := res["hc_label"]; got != "failed" {
			t.Fatalf("hc_label = %v, want %q", got, "failed")
		}
	})

	t.Run("missing hc binary does not fail claim", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if res["replicated"] != true {
			t.Fatalf("replicated = %v, want true", res["replicated"])
		}
		if got := res["hc_label"]; got != "failed" {
			t.Fatalf("hc_label = %v, want %q", got, "failed")
		}
	})

	t.Run("outside hc terminal or without workflow skips hc", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 0)

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if _, ok := res["hc_label"]; ok {
			t.Fatalf("unexpected hc_label when HC_TERMINAL_ID unset: %v", res["hc_label"])
		}
		if got := readArgvLog(t, s.hcLog); len(got) != 0 {
			t.Fatalf("expected no hc calls without HC_TERMINAL_ID, got %#v", got)
		}

		t.Setenv("HC_TERMINAL_ID", "t7")
		code, res = s.runClaim(t, "--bead", "tevel-1")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if _, ok := res["hc_label"]; ok {
			t.Fatalf("unexpected hc_label without --workflow: %v", res["hc_label"])
		}
		if got := readArgvLog(t, s.hcLog); len(got) != 0 {
			t.Fatalf("expected no hc calls without --workflow, got %#v", got)
		}
	})
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Workflow claim hc label is independent of herdr
func TestBeadTrackerClaimHCLabelIndependentOfHerdr(t *testing.T) {
	t.Run("both herdr and hc succeed independently", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 0)
		s.installArgvStub(t, "herdr", s.herdrLog, 0)
		t.Setenv("HERDR_PANE_ID", "p9")
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if got := res["pane_label"]; got != "build: tevel-1" {
			t.Fatalf("pane_label = %v, want %q", got, "build: tevel-1")
		}
		if got := res["hc_label"]; got != "build: tevel-1" {
			t.Fatalf("hc_label = %v, want %q", got, "build: tevel-1")
		}
		wantHerdr := [][]string{{"pane", "rename", "p9", "build: tevel-1"}}
		if got := readArgvLog(t, s.herdrLog); !reflect.DeepEqual(got, wantHerdr) {
			t.Fatalf("herdr calls = %#v, want %#v", got, wantHerdr)
		}
		wantHC := [][]string{{"label", "t7", "task=build: tevel-1"}}
		if got := readArgvLog(t, s.hcLog); !reflect.DeepEqual(got, wantHC) {
			t.Fatalf("hc calls = %#v, want %#v", got, wantHC)
		}
	})

	t.Run("herdr failure does not prevent hc label", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 0)
		s.installArgvStub(t, "herdr", s.herdrLog, 1)
		t.Setenv("HERDR_PANE_ID", "p9")
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if got := res["pane_label"]; got != "failed" {
			t.Fatalf("pane_label = %v, want %q", got, "failed")
		}
		if got := res["hc_label"]; got != "build: tevel-1" {
			t.Fatalf("hc_label = %v, want %q", got, "build: tevel-1")
		}
	})

	t.Run("hc failure does not prevent herdr rename", func(t *testing.T) {
		s := setupBeadTrackerStubs(t)
		s.installArgvStub(t, "hc", s.hcLog, 1)
		s.installArgvStub(t, "herdr", s.herdrLog, 0)
		t.Setenv("HERDR_PANE_ID", "p9")
		t.Setenv("HC_TERMINAL_ID", "t7")

		code, res := s.runClaim(t, "--bead", "tevel-1", "--workflow", "build")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
		if got := res["pane_label"]; got != "build: tevel-1" {
			t.Fatalf("pane_label = %v, want %q", got, "build: tevel-1")
		}
		if got := res["hc_label"]; got != "failed" {
			t.Fatalf("hc_label = %v, want %q", got, "failed")
		}
	})
}
