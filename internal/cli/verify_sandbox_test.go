package cli

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/sandbox"
)

func fakeSandboxHost(goos string, binaries ...string) sandbox.Host {
	return sandbox.Host{GOOS: goos, LookPath: func(file string) (string, error) {
		if slices.Contains(binaries, file) {
			return "/usr/bin/" + file, nil
		}
		return "", exec.ErrNotFound
	}}
}

// consumerSandboxRepo runs `init --yes` in a consumer git repo against a host
// with the given sandbox binaries and returns the repo.
func consumerSandboxRepo(t *testing.T, binaries ...string) string {
	t.Helper()
	repo, home := verifyEnv(t)
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	oldRunner, oldHost := initRunner, initSandboxHost
	initRunner, initSandboxHost = &install.FakeBDInit{}, fakeSandboxHost("linux", binaries...)
	t.Cleanup(func() { initRunner, initSandboxHost = oldRunner, oldHost })
	if code, out, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
		t.Fatalf("init: code=%d out=%q stderr=%q", code, out, errs)
	}
	return repo
}

func setVerifySandboxHost(t *testing.T, h sandbox.Host) {
	t.Helper()
	old := verifySandboxHost
	verifySandboxHost = h
	t.Cleanup(func() { verifySandboxHost = old })
}

// TestVerifyWarnsOnUnsandboxedConsumerWithoutFailing: consumer mode with no
// sandbox backend verifies clean (exit 0) but carries a warning, in JSON and
// text.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Sandbox posture verification and unsandboxed consumer warnings
func TestVerifyWarnsOnUnsandboxedConsumerWithoutFailing(t *testing.T) {
	repo := consumerSandboxRepo(t) // no bwrap: init leaves backend unset
	setVerifySandboxHost(t, fakeSandboxHost("linux"))
	code, p := runVerifyJSON(t, repo, false)
	if code != exitOK || !p.OK || len(p.Findings) != 0 || len(p.Warnings) != 1 || p.Warnings[0].Check != "sandbox" {
		t.Fatalf("verify = %d ok=%v findings=%v warnings=%v", code, p.OK, p.Findings, p.Warnings)
	}
	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitOK || !strings.Contains(out, "warning [sandbox]: consumer repository is running with") {
		t.Fatalf("text verify = %d %q", code, out)
	}
}

// TestVerifyRefusesAConfiguredSandboxTheHostCannotProvide: a backend the host
// cannot provide is a fatal finding; a provisioned one is silent.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Sandbox posture verification and unsandboxed consumer warnings
func TestVerifyRefusesAConfiguredSandboxTheHostCannotProvide(t *testing.T) {
	repo := consumerSandboxRepo(t, "bwrap") // init writes backend = "auto"
	setVerifySandboxHost(t, fakeSandboxHost("linux"))
	code, p := runVerifyJSON(t, repo, false)
	if code != exitDrift || p.OK || len(p.Findings) != 1 || p.Findings[0].Check != "sandbox" || len(p.Warnings) != 0 {
		t.Fatalf("verify = %d ok=%v findings=%v warnings=%v", code, p.OK, p.Findings, p.Warnings)
	}
	if code, out, _ := runCapture(t, "--repo", repo, "verify"); code != exitDrift || !strings.Contains(out, "refused [sandbox]: ") {
		t.Fatalf("text verify = %d %q", code, out)
	}

	setVerifySandboxHost(t, fakeSandboxHost("linux", "bwrap"))
	code, p = runVerifyJSON(t, repo, false)
	if code != exitOK || !p.OK || len(p.Findings) != 0 || len(p.Warnings) != 0 {
		t.Fatalf("provisioned verify = %d ok=%v findings=%v warnings=%v", code, p.OK, p.Findings, p.Warnings)
	}
}

// TestVerifyStaysSilentOutsideConsumerWithoutASandbox: outside any repository
// (user scope) and in the source repository without a configured sandbox,
// verify reports no sandbox warning or finding.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Sandbox posture verification and unsandboxed consumer warnings
func TestVerifyStaysSilentOutsideConsumerWithoutASandbox(t *testing.T) {
	setVerifySandboxHost(t, fakeSandboxHost("linux"))
	outside, _ := verifyEnv(t)
	source, _ := verifyEnv(t)
	makeSourceRepo(t, source)
	for _, tc := range []struct {
		name string
		repo string
	}{
		{"outside", outside},
		{"source", source},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, p := runVerifyJSON(t, tc.repo, false); len(p.Warnings) != 0 || slicesHasCheck(p.Findings, "sandbox") {
				t.Fatalf("warnings=%v findings=%v", p.Warnings, p.Findings)
			}
		})
	}
}

func slicesHasCheck(fs []verifyFinding, check string) bool {
	return slices.ContainsFunc(fs, func(f verifyFinding) bool { return f.Check == check })
}

// TestVerifyPassesTheConfiguredServerAddressIntoSandboxValidation: the host
// rules themselves are pinned by sandbox.TestSandboxValidateHost; this pins
// the CLI-owned wiring. allow_host_ports = [7555] is refused only when
// [server] address names that port.
func TestVerifyPassesTheConfiguredServerAddressIntoSandboxValidation(t *testing.T) {
	repo := consumerSandboxRepo(t, "bwrap", "pasta")
	setVerifySandboxHost(t, fakeSandboxHost("linux", "bwrap", "pasta"))
	const sandboxCfg = "[repo]\nmode = \"stealth\"\n[tracker]\nshape = \"local\"\n" +
		"[worker.sandbox]\nbackend = \"auto\"\nnetwork = \"isolated\"\nallow_host_ports = [7555]\n"
	layout := homeLayoutOf(t, repo)

	writeHomeLocal(t, layout, sandboxCfg)
	if code, p := runVerifyJSON(t, repo, false); code != exitOK || !p.OK {
		t.Fatalf("default server address verify = %d ok=%v findings=%v", code, p.OK, p.Findings)
	}

	writeHomeLocal(t, layout, sandboxCfg+"[server]\naddress = \"127.0.0.1:7555\"\n")
	if code, out, _ := runCapture(t, "--repo", repo, "verify"); code != exitDrift || !strings.Contains(out, "refused [sandbox]: ") {
		t.Fatalf("configured server address verify = %d %q", code, out)
	}
}
