package evalcore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// sandboxHost is a fake host for policy construction: a real home holding
// a toolchain install and a host repository, a scratch, and an /etc whose
// resolv.conf links out of it (systemd-resolved's stub under /run).
type sandboxHost struct {
	home, tool, repo, scratch, work, etc, stub, usr string
}

func newSandboxHost(t *testing.T) sandboxHost {
	t.Helper()
	base := evalPath(t, t.TempDir())
	h := sandboxHost{
		home:    filepath.Join(base, "home"),
		scratch: filepath.Join(base, "scratch"),
		etc:     filepath.Join(base, "etc"),
		stub:    filepath.Join(base, "run", "systemd", "resolve", "stub-resolv.conf"),
		usr:     filepath.Join(base, "usr"),
	}
	h.tool = filepath.Join(h.home, ".local", "share", "mise", "installs", "go", "1.26.0")
	h.repo = filepath.Join(h.home, "src", "repo")
	h.work = filepath.Join(h.scratch, "work")
	for _, d := range []string{h.tool, h.repo, h.work, h.etc, h.usr, filepath.Dir(h.stub)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(h.stub, []byte("nameserver 127.0.0.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.stub, filepath.Join(h.etc, "resolv.conf")); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h sandboxHost) policy(network bool) sandboxPolicy {
	return sandboxPolicy{
		Scratch: h.scratch, Work: h.work, Home: h.home, Blocked: []string{h.repo}, Network: network,
		// The home itself, an ancestor of the repository and "/" are never
		// exposed, whatever asks for them.
		ReadOnly: []string{h.tool, h.home, filepath.Dir(h.repo), "/"},
		layout:   &hostLayout{system: []string{h.usr}, etc: h.etc},
	}
}

// mounts is each (flag, source, destination) of a bwrap argv.
func mounts(args []string) [][3]string {
	var out [][3]string
	for i := 0; i+2 < len(args) && args[i] != "--"; i++ {
		switch args[i] {
		case "--ro-bind", "--bind":
			out = append(out, [3]string{args[i], args[i+1], args[i+2]})
			i += 2
		}
	}
	return out
}

func TestBwrapArgsExposeOnlyScratchToolchainAndOS(t *testing.T) {
	h := newSandboxHost(t)
	for _, network := range []bool{true, false} {
		args := bwrapArgs(h.policy(network), []string{"pi", "-p"})
		if got := slices.Contains(args, "--unshare-net"); got == network {
			t.Errorf("network %v: --unshare-net present = %v", network, got)
		}
		var writable []string
		ro := map[string]string{}
		for _, m := range mounts(args) {
			if m[0] == "--bind" {
				writable = append(writable, m[1])
				continue
			}
			ro[m[2]] = m[1]
			if within(h.home, m[1]) || within(h.repo, m[1]) {
				t.Errorf("mount %v exposes the real home or the host repository", m)
			}
		}
		if !slices.Equal(writable, []string{h.scratch}) {
			t.Errorf("writable mounts %v, want only the scratch %s", writable, h.scratch)
		}
		for dest, src := range map[string]string{"/etc": h.etc, h.stub: h.stub, h.tool: h.tool, h.usr: h.usr} {
			if ro[dest] != src {
				t.Errorf("read-only mounts %v lack %s at %s", ro, src, dest)
			}
		}
		// The scratch is bound after the /tmp tmpfs, so a scratch under /tmp
		// survives it; the command follows the working directory.
		tmpfs, bind := slices.Index(args, "--tmpfs"), slices.Index(args, "--bind")
		if tmpfs < 0 || bind < tmpfs {
			t.Errorf("scratch bind at %d precedes the /tmp tmpfs at %d: %v", bind, tmpfs, args)
		}
		if tail := strings.Join(args[len(args)-5:], " "); tail != "--chdir "+h.work+" -- pi -p" {
			t.Errorf("argv tail = %q", tail)
		}
	}
}

func TestSeatbeltProfileDeniesHomeAndRepoButKeepsToolchainAndScratch(t *testing.T) {
	h := newSandboxHost(t)
	agent, grader := seatbeltProfile(h.policy(true)), seatbeltProfile(h.policy(false))
	if strings.Contains(agent, "(deny network*)") || !strings.Contains(grader, "(deny network*)") {
		t.Errorf("only the grader profile may deny the network:\nagent:\n%s\ngrader:\n%s", agent, grader)
	}
	at := func(rule string) int {
		i := strings.Index(agent, rule)
		if i < 0 {
			t.Errorf("profile lacks %s:\n%s", rule, agent)
		}
		return i
	}
	denyHome := at("(deny file-read* file-write*\n  (subpath " + sbString(h.home) + ")")
	_ = at("  (subpath " + sbString(h.repo) + ")")
	meta := at("(allow file-read-metadata\n")
	allowTool := at("(allow file-read*\n  (subpath " + sbString(h.tool) + ")")
	allowScratch := at("(allow file-read* file-write*\n  (subpath " + sbString(h.scratch) + ")")
	// Seatbelt is last-match-wins: the toolchain is re-allowed after the
	// home is denied, and the scratch last of all.
	if denyHome > meta || meta > allowTool || allowTool > allowScratch {
		t.Errorf("rule order deny-home %d, metadata %d, tool %d, scratch %d:\n%s", denyHome, meta, allowTool, allowScratch, agent)
	}
	if strings.Contains(agent[allowTool:], "(subpath "+sbString(h.home)+")") ||
		strings.Contains(agent[allowTool:], "(subpath "+sbString(filepath.Dir(h.repo))+")") {
		t.Errorf("an allow rule re-exposes the home or the repository's parent:\n%s", agent)
	}
	if !strings.Contains(agent, "(literal "+sbString(h.home)+")") {
		t.Errorf("metadata rules lack the home, an ancestor of the toolchain:\n%s", agent)
	}
}

func TestPiRunnerRefusesWithoutAWorkingSandbox(t *testing.T) {
	dir := t.TempDir()
	failing := filepath.Join(dir, "failing-sandbox")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'no user namespaces' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, bin := range map[string]string{"missing": filepath.Join(dir, "no-sandbox"), "failing": failing} {
		t.Run(name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "started")
			r := &PiRunner{Pi: fakePiEnv(t, "echo", "EVALCORE_START_MARKER", marker), SandboxBin: bin}
			_, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p"})
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "--unsafe-no-sandbox") {
				t.Errorf("Run: err = %v, want a refusal naming --unsafe-no-sandbox", err)
			}
			if err := r.Preflight(context.Background(), nil); !errors.Is(err, ErrRefused) {
				t.Errorf("Preflight: err = %v, want ErrRefused", err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Error("pi ran a trial without a sandbox")
			}
		})
	}
}

func TestPiRunnerConfinesTheAgentAndGraders(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no supported eval sandbox on " + runtime.GOOS)
	}
	repo := t.TempDir()
	var leaks []string
	if runtime.GOOS == "linux" { // a Seatbelt profile names what it denies
		leaks = append(leaks, repo)
	}
	bin, log := fakeSandbox(t, leaks...)
	r := &PiRunner{Pi: fakePi(t, "echo"), SandboxBin: bin}
	out, err := r.Run(context.Background(), TrialSpec{ID: "t", Prompt: "p", BlockedReadPaths: []string{repo},
		Graders: []CodeGrader{{ID: "g", Command: []string{"true"}, TimeoutS: 10}}})
	if err != nil || out.Status != StatusOK || len(out.Graders) != 1 || !out.Graders[0].Passed {
		t.Fatalf("Run = %+v, %v", out, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	// The probe, then the agent with the network, then the grader without;
	// no invocation exposes the blocked repository.
	if got := string(data); got != "net\nnet\nnonet\n" {
		t.Errorf("sandbox invocations = %q, want probe, networked agent, offline grader", got)
	}
}
