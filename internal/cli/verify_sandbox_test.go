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

// stealthSandboxRepo runs `init --stealth --yes` against a host with the given
// sandbox binaries and returns the repo.
func stealthSandboxRepo(t *testing.T, binaries ...string) string {
	t.Helper()
	repo, home := verifyEnv(t)
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	oldRunner, oldHost := initStealthRunner, initStealthSandboxHost
	initStealthRunner, initStealthSandboxHost = &install.FakeBDInit{}, fakeSandboxHost("linux", binaries...)
	t.Cleanup(func() { initStealthRunner, initStealthSandboxHost = oldRunner, oldHost })
	if code, out, errs := runCapture(t, "--repo", repo, "init", "--stealth", "--yes"); code != exitOK {
		t.Fatalf("init --stealth: code=%d out=%q stderr=%q", code, out, errs)
	}
	return repo
}

func setVerifySandboxHost(t *testing.T, h sandbox.Host) {
	t.Helper()
	old := verifySandboxHost
	verifySandboxHost = h
	t.Cleanup(func() { verifySandboxHost = old })
}

// TestVerifyWarnsOnUnsandboxedStealthWithoutFailing: stealth mode with no
// sandbox backend verifies clean (exit 0) but carries a warning, in JSON and
// text.
func TestVerifyWarnsOnUnsandboxedStealthWithoutFailing(t *testing.T) {
	repo := stealthSandboxRepo(t) // no bwrap: init leaves backend unset
	setVerifySandboxHost(t, fakeSandboxHost("linux"))
	code, p := runVerifyJSON(t, repo, false)
	if code != exitOK || !p.OK || len(p.Findings) != 0 || len(p.Warnings) != 1 || p.Warnings[0].Check != "sandbox" {
		t.Fatalf("verify = %d ok=%v findings=%v warnings=%v", code, p.OK, p.Findings, p.Warnings)
	}
	code, out, _ := runCapture(t, "--repo", repo, "verify")
	if code != exitOK || !strings.Contains(out, "warning [sandbox]: stealth mode is running with") {
		t.Fatalf("text verify = %d %q", code, out)
	}
}

// TestVerifyRefusesAConfiguredSandboxTheHostCannotProvide: a backend the host
// cannot provide is a fatal finding; a provisioned one is silent.
func TestVerifyRefusesAConfiguredSandboxTheHostCannotProvide(t *testing.T) {
	repo := stealthSandboxRepo(t, "bwrap") // init writes backend = "auto"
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

// TestVerifyStaysSilentOutsideStealthWithoutASandbox: an uninitialized repo
// (repo.mode "auto") reports nothing about the sandbox, and neither does the
// --user scope even when the repo configures a backend the host lacks.
func TestVerifyStaysSilentOutsideStealthWithoutASandbox(t *testing.T) {
	setVerifySandboxHost(t, fakeSandboxHost("linux"))
	uninit, _ := verifyEnv(t)
	configured := stealthSandboxRepo(t, "bwrap")
	for _, tc := range []struct {
		name string
		repo string
		user bool
	}{
		{"user=false", uninit, false},
		{"user=true", configured, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, p := runVerifyJSON(t, tc.repo, tc.user); len(p.Warnings) != 0 || slicesHasCheck(p.Findings, "sandbox") {
				t.Fatalf("warnings=%v findings=%v", p.Warnings, p.Findings)
			}
		})
	}
}

func slicesHasCheck(fs []verifyFinding, check string) bool {
	return slices.ContainsFunc(fs, func(f verifyFinding) bool { return f.Check == check })
}

// TestVerifyRefusesAnIsolatedNetworkTheHostCannotHonour: init --stealth on a
// bwrap+pasta host configures network = "isolated"; verify then refuses
// (exit 1, "refused [sandbox]") on a Linux host that lost pasta, on macOS
// sandbox-exec, and when allow_host_ports names the lotan-server port, and is
// clean where pasta is present.
func TestVerifyRefusesAnIsolatedNetworkTheHostCannotHonour(t *testing.T) {
	repo := stealthSandboxRepo(t, "bwrap", "pasta")
	setVerifySandboxHost(t, fakeSandboxHost("linux", "bwrap", "pasta"))
	if code, p := runVerifyJSON(t, repo, false); code != exitOK || !p.OK {
		t.Fatalf("provisioned verify = %d ok=%v findings=%v", code, p.OK, p.Findings)
	}
	for _, tc := range []struct {
		name  string
		host  sandbox.Host
		ports string
	}{
		{"linux without pasta", fakeSandboxHost("linux", "bwrap"), ""},
		{"macOS sandbox-exec", fakeSandboxHost("darwin", "sandbox-exec", "pasta"), ""},
		{"allow_host_ports targets lotan-server", fakeSandboxHost("linux", "bwrap", "pasta"), "allow_host_ports = [7420]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeHomeLocal(t, homeLayoutOf(t, repo), "[repo]\nmode = \"stealth\"\n[tracker]\nshape = \"local\"\n"+
				"[worker.sandbox]\nbackend = \"auto\"\nnetwork = \"isolated\"\n"+tc.ports)
			setVerifySandboxHost(t, tc.host)
			code, p := runVerifyJSON(t, repo, false)
			if code != exitDrift || p.OK || len(p.Findings) != 1 || p.Findings[0].Check != "sandbox" {
				t.Fatalf("verify = %d ok=%v findings=%v", code, p.OK, p.Findings)
			}
			if code, out, _ := runCapture(t, "--repo", repo, "verify"); code != exitDrift || !strings.Contains(out, "refused [sandbox]: ") {
				t.Fatalf("text verify = %d %q", code, out)
			}
		})
	}
}
