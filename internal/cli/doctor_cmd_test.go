package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/sandbox"
)

func runDoctorJSON(t *testing.T, argv ...string) (int, doctorPayload, string) {
	t.Helper()
	code, out, errs := runCapture(t, argv...)
	var p doctorPayload
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("decode %v: %q (stderr %q): %v", argv, out, errs, err)
	}
	return code, p, errs
}

func withDoctorSandboxHost(t *testing.T, host sandbox.Host) {
	t.Helper()
	prev := doctorSandboxHost
	doctorSandboxHost = host
	t.Cleanup(func() { doctorSandboxHost = prev })
}

func doctorWarningsFor(p doctorPayload, check string) []doctorWarning {
	var out []doctorWarning
	for _, w := range p.Warnings {
		if w.Check == check {
			out = append(out, w)
		}
	}
	return out
}

func doctorChecksFor(p doctorPayload, check string) []doctorCheck {
	var out []doctorCheck
	for _, c := range p.Checks {
		if c.Check == check {
			out = append(out, c)
		}
	}
	return out
}

func TestDoctorUsageAndArgv(t *testing.T) {
	repo, _ := verifyEnv(t)
	code, out, errs := runCapture(t, "--repo", repo, "doctor", "extra")
	if code != exitUsage || out != "" || errs == "" {
		t.Errorf("doctor extra: code=%d out=%q err=%q, want exit %d with stderr", code, out, errs, exitUsage)
	}
}

func TestDoctorVaultTokenNotCheckedCases(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, home string)
	}{
		{
			name:  "absent",
			setup: func(*testing.T, string) {},
		},
		{
			name: "empty",
			setup: func(t *testing.T, home string) {
				if err := os.WriteFile(filepath.Join(home, ".vault-token"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "whitespace only",
			setup: func(t *testing.T, home string) {
				if err := os.WriteFile(filepath.Join(home, ".vault-token"), []byte("  \n\t \n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink to bad token",
			setup: func(t *testing.T, home string) {
				target := filepath.Join(home, "target-token")
				if err := os.WriteFile(target, []byte("root\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(home, ".vault-token")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory non-regular",
			setup: func(t *testing.T, home string) {
				if err := os.Mkdir(filepath.Join(home, ".vault-token"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))
			tc.setup(t, home)

			code, p, errs := runDoctorJSON(t, "--repo", repo, "--json", "doctor")
			if code != exitOK || errs != "" {
				t.Fatalf("code=%d stderr=%q", code, errs)
			}
			if ws := doctorWarningsFor(p, vaultTokenCheckName); len(ws) != 0 {
				t.Errorf("got vault-token warnings %+v, want none", ws)
			}
			chks := doctorChecksFor(p, vaultTokenCheckName)
			if len(chks) != 1 || chks[0].Status != "ok" {
				t.Errorf("checks = %+v, want single ok check", chks)
			}
		})
	}
}

func TestDoctorVaultTokenValidShapes(t *testing.T) {
	tokens := []struct {
		name  string
		value string
	}{
		{"hvs", "hvs.CAESIJ0123456789abcdef_.-Z"},
		{"hvb", "hvb.AAAAAQ0123456789abcdef\n"},
		{"hvr", "hvr.0123456789abcdef"},
		{"s", "s.0123456789abcdef"},
		{"b", "b.0123456789abcdef"},
		{"r", "r.0123456789abcdef\n"},
		{"uuid", "123e4567-e89b-12d3-a456-426614174000\n"},
	}

	for _, tc := range tokens {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))
			if err := os.WriteFile(filepath.Join(home, ".vault-token"), []byte(tc.value), 0o600); err != nil {
				t.Fatal(err)
			}
			code, out, errs := runCapture(t, "--repo", repo, "doctor")
			if code != exitOK || errs != "" {
				t.Fatalf("code=%d stderr=%q out=%q", code, errs, out)
			}
			trimmed := strings.TrimSpace(tc.value)
			if strings.Contains(out, trimmed) || strings.Contains(errs, trimmed) {
				t.Fatalf("token value leaked in output: stdout=%q stderr=%q", out, errs)
			}
			if !strings.Contains(out, "ok [vault-token]: ") {
				t.Errorf("missing ok [vault-token] line:\n%s", out)
			}

			code, p, errs := runDoctorJSON(t, "--repo", repo, "doctor", "--json")
			if code != exitOK || errs != "" {
				t.Fatalf("json code=%d stderr=%q", code, errs)
			}
			if ws := doctorWarningsFor(p, vaultTokenCheckName); len(ws) != 0 {
				t.Errorf("got warnings %+v, want none", ws)
			}
		})
	}
}

func TestDoctorVaultTokenBadShapesWarnWithoutEcho(t *testing.T) {
	const sentinel = "SENTINEL_NEVER_ECHO_987654"
	cases := []struct {
		name    string
		content string
		wantLen string
	}{
		{"root", "root", "length 4"},
		{"root newline", "root\n", "length 4"},
		{"multiline", "hvs.0123456789abcdef\n" + sentinel + "\n", "length 47"},
		{"over 4KiB regular", sentinel + strings.Repeat("A", 5000), "length 5026"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, home := verifyEnv(t)
			withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))
			tokenPath := filepath.Join(home, ".vault-token")
			if err := os.WriteFile(tokenPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			code, out, errs := runCapture(t, "--repo", repo, "doctor")
			if code != exitOK || errs != "" {
				t.Fatalf("code=%d stderr=%q", code, errs)
			}
			if strings.Contains(out, sentinel) || strings.Contains(errs, sentinel) {
				t.Fatalf("sentinel echoed in text output: stdout=%q stderr=%q", out, errs)
			}
			if tc.name == "root" || tc.name == "root newline" {
				if strings.Contains(out, "root") {
					t.Fatalf("literal 'root' echoed in text output: %q", out)
				}
			}
			if !strings.Contains(out, "warning [vault-token]: ") || !strings.Contains(out, tc.wantLen) || !strings.Contains(out, tokenPath) {
				t.Errorf("text output missing warning with %q and %q:\n%s", tc.wantLen, tokenPath, out)
			}

			jcode, jraw, jerrs := runCapture(t, "--repo", repo, "--json", "doctor")
			if jcode != exitOK || jerrs != "" {
				t.Fatalf("json code=%d stderr=%q", jcode, jerrs)
			}
			if strings.Contains(jraw, sentinel) {
				t.Fatalf("sentinel echoed in JSON output: %q", jraw)
			}
			var p doctorPayload
			if err := json.Unmarshal([]byte(jraw), &p); err != nil {
				t.Fatalf("decode json: %v", err)
			}
			if p.OK {
				t.Errorf("json ok = true, want false when warnings are present")
			}
			chks := doctorChecksFor(p, vaultTokenCheckName)
			if len(chks) != 1 || chks[0].Status != "warning" || !strings.Contains(chks[0].Detail, tc.wantLen) || !strings.Contains(chks[0].Detail, tokenPath) {
				t.Errorf("checks = %+v, want one warning containing %q and %q", chks, tc.wantLen, tokenPath)
			}
			ws := doctorWarningsFor(p, vaultTokenCheckName)
			if len(ws) != 1 || !strings.Contains(ws[0].Detail, tc.wantLen) || !strings.Contains(ws[0].Detail, tokenPath) {
				t.Errorf("warnings = %+v, want one containing %q and %q", ws, tc.wantLen, tokenPath)
			}
		})
	}
}

func TestDoctorChecksSupervisorVaultTokenFile(t *testing.T) {
	repo, home := verifyEnv(t)
	withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))

	// Valid ~/.vault-token, but [supervisor.vault] token_file holds "root".
	if err := os.WriteFile(filepath.Join(home, ".vault-token"), []byte("hvs.0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	supToken := filepath.Join(home, ".vault-token-supervisor")
	if err := os.WriteFile(supToken, []byte("root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(t.TempDir(), "local.toml")
	cfgTOML := "[supervisor.vault]\ntoken_file = \"~/.vault-token-supervisor\"\n"
	if err := os.WriteFile(cfgFile, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.ConfigPathEnv, cfgFile)

	code, p, errs := runDoctorJSON(t, "--repo", repo, "--json", "doctor")
	if code != exitOK || errs != "" {
		t.Fatalf("code=%d stderr=%q", code, errs)
	}
	chks := doctorChecksFor(p, vaultTokenCheckName)
	if len(chks) != 2 {
		t.Fatalf("vault-token checks = %+v, want 2 (~/.vault-token and supervisor token_file)", chks)
	}
	ws := doctorWarningsFor(p, vaultTokenCheckName)
	if len(ws) != 1 || !strings.Contains(ws[0].Detail, ".vault-token-supervisor") || !strings.Contains(ws[0].Detail, "length 4") {
		t.Errorf("vault-token warnings = %+v, want one naming .vault-token-supervisor with length 4", ws)
	}
}

func TestDoctorSandboxAdvisory(t *testing.T) {
	t.Run("backend none warns recommending auto", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))

		code, p, errs := runDoctorJSON(t, "--repo", repo, "--json", "doctor")
		if code != exitOK || errs != "" {
			t.Fatalf("code=%d stderr=%q", code, errs)
		}
		ws := doctorWarningsFor(p, sandboxCheckName)
		if len(ws) != 1 || !strings.Contains(ws[0].Detail, `backend = "auto"`) {
			t.Errorf("sandbox warnings = %+v, want recommendation for backend = \"auto\"", ws)
		}
	})

	t.Run("backend auto ready is ok", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))

		cfgFile := filepath.Join(t.TempDir(), "local.toml")
		if err := os.WriteFile(cfgFile, []byte("[worker.sandbox]\nbackend = \"auto\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.ConfigPathEnv, cfgFile)

		code, p, errs := runDoctorJSON(t, "--repo", repo, "--json", "doctor")
		if code != exitOK || errs != "" {
			t.Fatalf("code=%d stderr=%q", code, errs)
		}
		if !p.OK || len(p.Warnings) != 0 {
			t.Errorf("ok=%v warnings=%+v, want ok=true with no warnings", p.OK, p.Warnings)
		}
		chks := doctorChecksFor(p, sandboxCheckName)
		if len(chks) != 1 || chks[0].Status != "ok" || !strings.Contains(chks[0].Detail, "bwrap") {
			t.Errorf("sandbox checks = %+v, want ok naming bwrap", chks)
		}
	})

	t.Run("backend auto missing binary warns", func(t *testing.T) {
		repo, _ := verifyEnv(t)
		withDoctorSandboxHost(t, fakeSandboxHost("linux"))

		cfgFile := filepath.Join(t.TempDir(), "local.toml")
		if err := os.WriteFile(cfgFile, []byte("[worker.sandbox]\nbackend = \"auto\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.ConfigPathEnv, cfgFile)

		code, p, errs := runDoctorJSON(t, "--repo", repo, "--json", "doctor")
		if code != exitOK || errs != "" {
			t.Fatalf("code=%d stderr=%q", code, errs)
		}
		ws := doctorWarningsFor(p, sandboxCheckName)
		if len(ws) != 1 || !strings.Contains(ws[0].Detail, "bwrap") {
			t.Errorf("sandbox warnings = %+v, want warning naming missing bwrap", ws)
		}
	})
}

func TestDoctorIOErrorExits2(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: chmod 000 does not deny read access")
	}
	repo, home := verifyEnv(t)
	withDoctorSandboxHost(t, fakeSandboxHost("linux", "bwrap"))

	tokenPath := filepath.Join(home, ".vault-token")
	if err := os.WriteFile(tokenPath, []byte("root\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tokenPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tokenPath, 0o600) })

	code, out, errs := runCapture(t, "--repo", repo, "doctor")
	if code != exitError || out != "" || !strings.Contains(errs, "permission denied") {
		t.Fatalf("code=%d stdout=%q stderr=%q, want exit %d with permission denied", code, out, errs, exitError)
	}
}
