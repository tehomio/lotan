package telemetry

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Formula steps report workflow position (R9)
func TestReportPositionHelperBranches(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", "..", ".lotan", "scripts", "report_position.py"))
	if err != nil {
		t.Fatal(err)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}

	const phase = "build.verify"
	const detail = "step=s1 mol=m1 parent= domain= bead=b1"

	t.Run("scheduler pane invokes lotan report and always exits 0", func(t *testing.T) {
		dir := t.TempDir()
		argsLog := filepath.Join(dir, "args.txt")
		fakeLotan := filepath.Join(dir, "lotan")
		body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsLog + "\nexit 1\n"
		if err := os.WriteFile(fakeLotan, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(py, script, phase, detail)
		cmd.Env = []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"LOTAN_RUN=run-123",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("report_position.py failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatalf("fake lotan was not invoked: %v", err)
		}
		want := "report\n--phase\n" + phase + "\n--detail\n" + detail + "\n"
		if string(got) != want {
			t.Errorf("argv = %q, want %q", string(got), want)
		}
	})

	t.Run("manual session appends to position file without invoking lotan", func(t *testing.T) {
		dir := t.TempDir()
		called := filepath.Join(dir, "called")
		fakeLotan := filepath.Join(dir, "lotan")
		if err := os.WriteFile(fakeLotan, []byte("#!/bin/sh\ntouch "+called+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		posFile := filepath.Join(dir, "pos.log")
		cmd := exec.Command(py, script, phase, detail)
		cmd.Env = []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"LOTAN_TELEMETRY_POSITION_FILE=" + posFile,
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("report_position.py failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(called); err == nil {
			t.Fatalf("lotan CLI must not be invoked in manual mode")
		}
		got, err := os.ReadFile(posFile)
		if err != nil {
			t.Fatalf("position file not written: %v", err)
		}
		line := strings.TrimSpace(string(got))
		prefix := phase + " " + detail
		if !strings.HasPrefix(line, prefix) {
			t.Errorf("position line = %q, want prefix %q", line, prefix)
		}
	})

	t.Run("unset env is a silent no-op", func(t *testing.T) {
		cmd := exec.Command(py, script, phase, detail)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("report_position.py failed: %v\n%s", err, out)
		}
		if len(out) != 0 {
			t.Errorf("expected empty output, got %q", out)
		}
	})
}
