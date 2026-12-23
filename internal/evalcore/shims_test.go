package evalcore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func evalPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestResolveToolFollowsMiseShimsAndInterpreters(t *testing.T) {
	root, log := fakeMise(t, map[string]string{
		"tool":   "#!/usr/bin/env interp\n",
		"interp": "#!/bin/sh\necho interp-ran \"$@\"\n",
	})
	t.Setenv("PATH", strings.Join([]string{filepath.Join(root, "bin"), filepath.Join(root, "mise", "shims"), "/usr/bin", "/bin"},
		string(os.PathListSeparator)))
	for range 2 {
		tool, err := ResolveTool("tool")
		if err != nil {
			t.Fatal(err)
		}
		install := evalPath(t, filepath.Join(root, "installs", "tool", "1.0"))
		if tool.Path != filepath.Join(install, "bin", "tool") || tool.InstallRoot != install ||
			tool.BinDir != filepath.Join(root, "installs", "tool", "1.0", "bin") {
			t.Errorf("tool = %+v, want the concrete install behind the shim", tool)
		}
		if it := tool.Interpreter; it == nil || it.Path != evalPath(t, filepath.Join(root, "installs", "interp", "1.0", "bin", "interp")) {
			t.Errorf("interpreter = %+v, want the concrete interp install", it)
		}
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "which tool\n"); got != 1 {
		t.Errorf("mise which tool ran %d times, want once:\n%s", got, data)
	}
}

func TestTrialGradersRunMiseShimmedToolsConcretely(t *testing.T) {
	root, _ := fakeMise(t, map[string]string{
		"tool":   "#!/usr/bin/env interp\n",
		"interp": "#!/bin/sh\necho interp-ran \"$2\"\n",
	})
	shims := filepath.Join(root, "mise", "shims")
	t.Setenv("PATH", strings.Join([]string{filepath.Join(root, "bin"), shims, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	spec := TrialSpec{ID: "t", Prompt: "p", Graders: []CodeGrader{
		{ID: "shimmed", Command: []string{"tool", "arg"}, TimeoutS: 10},
		{ID: "path", Command: []string{"sh", "-c", `printf %s "$PATH"`}, TimeoutS: 10},
	}}
	out, err := (&PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "echo")}).Run(context.Background(), spec)
	if err != nil || out.Status != StatusOK || len(out.Graders) != 2 {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	if got := out.Graders[0].Output; got != "interp-ran arg\n" {
		t.Errorf("shimmed grader output = %q, want the concrete tool run through its interpreter", got)
	}
	for _, d := range filepath.SplitList(out.Graders[1].Output) {
		if d == shims {
			t.Errorf("grader PATH %q keeps the mise shims", out.Graders[1].Output)
		}
	}
}

func TestPreflightRecordsVersionAndRefusesMissingGraderTools(t *testing.T) {
	r := &PiRunner{UnsafeNoSandbox: true, Pi: fakePi(t, "echo")}
	if v := r.HarnessVersion(); v != "" {
		t.Errorf("HarnessVersion before Preflight = %q, want empty", v)
	}
	if err := r.Preflight(context.Background(), []string{"sh", "sh", "evals/check.sh"}); err != nil {
		t.Fatalf("Preflight = %v", err)
	}
	if v := r.HarnessVersion(); v != "0.99.0-fake" {
		t.Errorf("HarnessVersion = %q, want the first line of pi --version", v)
	}
	err := r.Preflight(context.Background(), []string{"sh", "no-such-grader-tool-xyz"})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no-such-grader-tool-xyz") {
		t.Errorf("missing grader tool: err = %v, want a refusal naming it", err)
	}
	missing := &PiRunner{UnsafeNoSandbox: true, Pi: filepath.Join(t.TempDir(), "no-pi")}
	if err := missing.Preflight(context.Background(), nil); !errors.Is(err, ErrRefused) {
		t.Errorf("missing pi: err = %v, want ErrRefused", err)
	}
}
