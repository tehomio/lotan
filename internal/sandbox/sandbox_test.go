package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
)

func TestSandboxNoneRunsUnwrapped(t *testing.T) {
	for _, backend := range []string{"none", ""} {
		w, err := Select(config.Sandbox{Backend: backend}, fakeHost("linux"))
		if err != nil || w != nil {
			t.Errorf("backend %q: Select = %v, %v; want nil, nil", backend, w, err)
		}
	}
}

func TestSandboxFailsClosedWhenTheBinaryIsAbsent(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Sandbox
		host Host
	}{
		{"explicit bwrap", config.Sandbox{Backend: "bwrap"}, fakeHost("linux")},
		{"explicit sandbox-exec", config.Sandbox{Backend: "sandbox-exec"}, fakeHost("darwin")},
		{"auto on linux", config.Sandbox{Backend: "auto"}, fakeHost("linux")},
		{"auto on darwin", config.Sandbox{Backend: "auto"}, fakeHost("darwin")},
		{"auto with no backend for the OS", config.Sandbox{Backend: "auto"}, fakeHost("windows", "bwrap")},
		{"command program", config.Sandbox{Backend: "command", Command: []string{"jail", "--x"}}, fakeHost("linux")},
		{"command empty", config.Sandbox{Backend: "command"}, fakeHost("linux")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := Select(tc.cfg, tc.host)
			if err == nil || w != nil {
				t.Fatalf("Select = %v, %v; want a refusal and no wrapper", w, err)
			}
			if !errors.Is(err, errs.Configf("")) {
				t.Errorf("error %v is not a config error", err)
			}
		})
	}
}

func TestSandboxAutoPicksTheHostBackend(t *testing.T) {
	for goos, want := range map[string]string{"darwin": "sandbox-exec", "linux": "bwrap"} {
		w, err := Select(config.Sandbox{Backend: "auto"}, fakeHost(goos, "sandbox-exec", "bwrap"))
		if err != nil || w.Name() != want {
			t.Errorf("auto on %s = %v, %v; want %s", goos, w, err, want)
		}
	}
}

func TestSandboxBwrapArgv(t *testing.T) {
	home := fakeHome(t, ".ssh/", ".aws/", ".netrc")
	extra := t.TempDir()
	w, err := Select(config.Sandbox{Backend: "bwrap"}, fakeHost("linux", "bwrap"))
	if err != nil {
		t.Fatal(err)
	}
	worktree, common, run := t.TempDir(), t.TempDir(), t.TempDir()
	argv, cleanup, err := w.Wrap([]string{"agent", "--flag"}, Spec{
		WorktreeDir: worktree, GitCommonDir: common, StateRunDir: run, HomeDir: home,
		ExtraRW: []string{extra, filepath.Join(extra, "absent")}, Network: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	joined := " " + strings.Join(argv, " ") + " "
	for _, want := range []string{
		"/fake/bin/bwrap --die-with-parent --ro-bind / / --dev /dev --proc /proc --tmpfs /tmp",
		" --unshare-net ",
		" --tmpfs " + filepath.Join(home, ".ssh") + " ",
		" --tmpfs " + filepath.Join(home, ".aws") + " ",
		" --ro-bind /dev/null " + filepath.Join(home, ".netrc") + " ",
		" --bind " + worktree + " " + worktree + " ",
		" --bind " + common + " " + common + " ",
		" --bind " + run + " " + run + " ",
		" --bind " + extra + " " + extra + " ",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv missing %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, filepath.Join(home, ".kube")) {
		t.Errorf("masked a credential directory that does not exist: %s", joined)
	}
	if strings.Contains(joined, "absent") {
		t.Errorf("bound a path that does not exist: %s", joined)
	}
	if !strings.HasSuffix(joined, " -- agent --flag ") {
		t.Errorf("agent argv must come last, after --: %s", joined)
	}
}

func TestSandboxBwrapMasksComeAfterExtraBinds(t *testing.T) {
	home := fakeHome(t, ".ssh/", ".config/gcloud/")
	w := bwrap{bin: "bwrap"}
	argv, _, err := w.Wrap([]string{"a"}, Spec{
		WorktreeDir: t.TempDir(), HomeDir: home, Network: "full",
		ExtraRO: []string{home}, ExtraRW: []string{filepath.Join(home, ".config")},
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := " " + strings.Join(argv, " ") + " "
	for _, c := range []struct{ bind, mask string }{
		{" --ro-bind " + home + " " + home + " ", " --tmpfs " + filepath.Join(home, ".ssh") + " "},
		{" --bind " + filepath.Join(home, ".config") + " ", " --tmpfs " + filepath.Join(home, ".config/gcloud") + " "},
	} {
		b, m := strings.Index(joined, c.bind), strings.Index(joined, c.mask)
		if b < 0 || m < 0 || m < b {
			t.Errorf("mask %q must follow bind %q (bwrap applies mounts in order): %s", c.mask, c.bind, joined)
		}
	}
}

func TestSandboxBwrapNetworkPostures(t *testing.T) {
	home := fakeHome(t)
	w := bwrap{bin: "bwrap"}
	spec := Spec{WorktreeDir: t.TempDir(), HomeDir: home}
	argv, _, err := w.Wrap([]string{"a"}, spec)
	if err != nil || slices.Contains(argv, "--unshare-net") {
		t.Errorf("full network: %v, %v; want no --unshare-net", argv, err)
	}
	spec.Network = "proxy-only"
	if _, _, err := w.Wrap([]string{"a"}, spec); err == nil {
		t.Error("proxy-only must be refused, not silently granted full network")
	}
	spec.Network, spec.HomeDir = "full", ""
	if _, _, err := w.Wrap([]string{"a"}, spec); err == nil {
		t.Error("an unknown home must be refused: credentials could not be hidden")
	}
}

func TestSandboxSeatbeltProfile(t *testing.T) {
	tmp := t.TempDir()
	home := fakeHome(t)
	w, err := Select(config.Sandbox{Backend: "sandbox-exec"},
		Host{GOOS: "darwin", LookPath: fakeHost("darwin", "sandbox-exec").LookPath, TempDir: tmp})
	if err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	argv, cleanup, err := w.Wrap([]string{"agent"}, Spec{
		WorktreeDir: worktree, StateRunDir: "/state/run", HomeDir: home,
		ExtraRW: []string{"~/scratch"}, Network: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(argv) != 4 || argv[0] != "/fake/bin/sandbox-exec" || argv[1] != "-f" || argv[3] != "agent" {
		t.Fatalf("argv = %v", argv)
	}
	profilePath := argv[2]
	info, err := os.Stat(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("profile mode = %v, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	profile := string(raw)
	for _, want := range []string{
		"(deny file-write*)",
		`(subpath "` + worktree + `")`,
		`(subpath "/state/run")`,
		`(subpath "` + filepath.Join(home, "scratch") + `")`,
		`(subpath "` + tmp + `")`,
		`(deny file-read* (subpath "` + filepath.Join(home, ".ssh") + `"))`,
		`(deny file-read* (subpath "` + filepath.Join(home, ".aws") + `"))`,
		`(deny file-read* (subpath "` + filepath.Join(home, ".gnupg") + `"))`,
		`(deny file-read* (subpath "` + filepath.Join(home, ".kube") + `"))`,
		"(deny network*)",
	} {
		if !strings.Contains(profile, want) {
			t.Errorf("profile missing %q:\n%s", want, profile)
		}
	}
	// Seatbelt is last-match-wins: the credential denies must follow the
	// write allows, and the writes-deny must precede them.
	if strings.Index(profile, "(deny file-write*)") > strings.Index(profile, "(allow file-write*") {
		t.Errorf("write allow precedes the blanket write deny:\n%s", profile)
	}
	cleanup()
	if _, err := os.Stat(profilePath); !os.IsNotExist(err) {
		t.Errorf("cleanup left the profile behind: %v", err)
	}
}

func TestSandboxSeatbeltQuotesPaths(t *testing.T) {
	profile := seatbeltProfile([]string{`/w/"x"\y`}, Spec{HomeDir: "/h"})
	if !strings.Contains(profile, `(subpath "/w/\"x\"\\y")`) {
		t.Errorf("path not escaped:\n%s", profile)
	}
	if strings.Contains(profile, "(deny network*)") {
		t.Errorf("network denied under the default posture:\n%s", profile)
	}
}

func TestSandboxCommandTemplateSubstitutes(t *testing.T) {
	w, err := Select(config.Sandbox{Backend: "command",
		Command: []string{"jail", "--rw={worktree}", "--run", "{run_dir}", "{repo}", "--"}}, fakeHost("linux", "jail"))
	if err != nil {
		t.Fatal(err)
	}
	argv, cleanup, err := w.Wrap([]string{"agent", "{worktree}"},
		Spec{WorktreeDir: "/wt", StateRunDir: "/run", RepoDir: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	want := []string{"jail", "--rw=/wt", "--run", "/run", "/repo", "--", "agent", "{worktree}"}
	if !slices.Equal(argv, want) {
		t.Errorf("argv = %v, want %v (the agent argv is not templated)", argv, want)
	}
}
