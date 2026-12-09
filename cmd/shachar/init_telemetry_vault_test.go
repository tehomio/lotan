package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/telemetry"
)

func TestInitTelemetryVaultStdinClosed(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	fakeVault(t, "ok", telSentinel)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("parent-stdin-data\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("I/O: %v", err)
	}
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = old
		if err := r.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	})
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK || !d.Telemetry.Configured {
		t.Fatalf("exit %d telemetry %+v stderr %q", code, d.Telemetry, errs)
	}
	if _, err := os.Stat(otlp); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(os.Getenv("FAKE_VAULT_STDIN"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("vault child saw stdin data %q; want immediate EOF", got)
	}
}

func TestInitTelemetryVaultStderrDiscarded(t *testing.T) {
	for _, mode := range []string{"ok", "fail"} {
		t.Run(mode, func(t *testing.T) {
			if _, err := os.Stat("/proc/self/fd"); err != nil {
				t.Skip("/proc/self/fd unavailable")
			}
			repo, _, cfg := telEnv(t)
			fakeVault(t, mode, "plain-token")
			t.Setenv("FAKE_VAULT_ERR", "stderr-"+telSentinel)
			// Swap the real process stdout/stderr for temp files so a child
			// leaking to fd 1/2 is observable.
			realOut, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			realErr, err := os.CreateTemp(t.TempDir(), "stderr")
			if err != nil {
				t.Fatal(err)
			}
			oldOut, oldErr := os.Stdout, os.Stderr
			os.Stdout, os.Stderr = realOut, realErr
			restore := func() { os.Stdout, os.Stderr = oldOut, oldErr }
			t.Cleanup(restore)
			code, d, out, errs := telInit(t, repo, cfg, "--yes")
			restore()
			for _, f := range []*os.File{realOut, realErr} {
				b, _ := os.ReadFile(f.Name())
				if strings.Contains(string(b), "SENTINEL") {
					t.Fatalf("vault stderr leaked to real %s: %q", f.Name(), b)
				}
			}
			fd2, err := os.ReadFile(os.Getenv("FAKE_VAULT_FD2"))
			if err != nil {
				t.Fatalf("fake vault did not record fd 2: %v", err)
			}
			if got := strings.TrimSpace(string(fd2)); got != os.DevNull {
				t.Fatalf("vault child fd 2 -> %q; want %s", got, os.DevNull)
			}
			if code != exitOK {
				t.Fatalf("exit %d stderr %q", code, errs)
			}
			raw, _ := json.Marshal(d)
			if strings.Contains(out+errs+string(raw), "SENTINEL") {
				t.Fatalf("vault stderr leaked: out %q err %q", out, errs)
			}
		})
	}
}

// The timeout proof times only the vault child (readVaultToken): init's wall
// clock also covers git, asset and record writes that stall under a loaded
// runner and say nothing about whether the vault read is bounded.
func TestInitTelemetryVaultTimeout(t *testing.T) {
	old := vaultReadTimeout
	vaultReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { vaultReadTimeout = old })
	repo, otlp, cfg := telEnv(t)
	fakeVault(t, "hang", "")
	bin, err := exec.LookPath(vaultCommand)
	if err != nil {
		t.Fatal(err)
	}
	src := config.Telemetry{
		OTLPEndpoint: "https://otlp.example.invalid/otlp", OTLPProtocol: "http/protobuf",
		VaultAddress: "https://vault.example.invalid", VaultSecret: "kv/otlp-gateway", VaultField: "ingest_token",
	}
	// The fake hangs for 30s, so a read that ignores the timeout overshoots
	// this bound by far; the slack absorbs process-spawn jitter under load.
	bound := vaultReadTimeout + vaultWaitDelay + 5*time.Second
	start := time.Now()
	_, ok := readVaultToken(bin, src)
	if el := time.Since(start); el > bound {
		t.Fatalf("vault read took %v (bound %v); timeout not enforced", el, bound)
	}
	if ok {
		t.Fatal("hung vault read reported success")
	}
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if d.Telemetry != (initTelemetry{Path: otlp, Source: "none", Reason: "vault-read-failed", CredentialSource: "vault"}) {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
}

func TestInitTelemetryTokenExactlyMax(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	value := strings.Repeat("a", 4096)
	fakeVault(t, "ok", value)
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	if d.Telemetry != (initTelemetry{Configured: true, Path: otlp, Endpoint: "otlp.example.invalid", Source: "vault", CredentialSource: "vault"}) {
		t.Fatalf("telemetry = %+v", d.Telemetry)
	}
	assertOTLPFile(t, otlp, value)
}

// A real write failure: the config dir is a symlink, which WriteOTLPFile
// refuses (root-proof: no chmod, no euid guard), and the follow-up read finds
// nothing, so the reason stays write-failed.
func TestInitTelemetryWriteFailedSymlinkedParent(t *testing.T) {
	repo, _, cfg := telEnv(t)
	xdg := filepath.Join(t.TempDir(), "xdg")
	target := t.TempDir()
	if err := os.MkdirAll(xdg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(xdg, "shachar")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	fakeVault(t, "ok", telSentinel)
	code, d, out, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	want := initTelemetry{Path: filepath.Join(xdg, "shachar", "otlp.env"), Source: "none", Reason: "write-failed", CredentialSource: "vault"}
	if d.Telemetry != want {
		t.Fatalf("telemetry = %+v, want %+v", d.Telemetry, want)
	}
	if es, _ := os.ReadDir(target); len(es) != 0 {
		t.Fatalf("symlink target not empty: %v", es)
	}
	if tokenLeaked(out + errs) {
		t.Fatal("token leaked")
	}
}

// No absolute home resolves the OTLP path: the path is "" and the step reports
// write-failed before it runs the vault.
func TestInitTelemetryWriteFailedEmptyPath(t *testing.T) {
	repo, _, cfg := telEnv(t)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "relative-home")
	if p := telemetry.OTLPFilePath(os.Getenv); p != "" {
		t.Fatalf("OTLPFilePath = %q, want empty", p)
	}
	log := fakeVault(t, "ok", telSentinel)
	src := config.Telemetry{
		OTLPEndpoint: "https://otlp.example.invalid/otlp", OTLPProtocol: "http/protobuf",
		VaultAddress: "https://vault.example.invalid", VaultSecret: "kv/otlp-gateway", VaultField: "ingest_token",
	}
	if got := configureTelemetry("", src); got != "write-failed" {
		t.Fatalf("configureTelemetry = %q", got)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran without a path")
	}
	// CLI level: the home layout needs an absolute home, so the pending-migration guard cannot
	// run and init refuses (fail closed) before any asset, record, Vault or telemetry write.
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	initSeams(t, false, initFailReader{t})
	code, out, errs := runCapture(t, "--repo", repo, "--config", cfg, "--json", "init", "--yes")
	if code != exitError || out != "" || !strings.Contains(errs, "nothing was written") {
		t.Fatalf("exit %d stdout %q stderr %q; want the fail-closed refusal", code, out, errs)
	}
	if len(vaultCalls(t, log)) != 0 {
		t.Fatal("vault ran although the configuration did not resolve")
	}
	if es, err := os.ReadDir(repo); err != nil || len(es) != 0 {
		t.Fatalf("repo written: %v %v", es, err)
	}
}

func TestInitTelemetryDropsVaultAgentAddr(t *testing.T) {
	repo, _, cfg := telEnv(t)
	t.Setenv("VAULT_AGENT_ADDR", "https://agent.example.invalid")
	fakeVault(t, "ok", telSentinel)
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK || !d.Telemetry.Configured {
		t.Fatalf("exit %d telemetry %+v stderr %q", code, d.Telemetry, errs)
	}
	got, err := os.ReadFile(os.Getenv("FAKE_VAULT_AGENT_ADDR"))
	if err != nil || string(got) != "<unset>" {
		t.Fatalf("vault child VAULT_AGENT_ADDR = %q, %v", got, err)
	}
}

func TestVaultChildEnv(t *testing.T) {
	in := []string{"A=1", "VAULT_AGENT_ADDR=x", "VAULT_AGENT_ADDRX=keep", "VAULT_AGENT_ADDR=y", "B=2"}
	want := []string{"A=1", "VAULT_AGENT_ADDRX=keep", "B=2"}
	if got := vaultChildEnv(in); !reflect.DeepEqual(got, want) {
		t.Fatalf("vaultChildEnv = %q, want %q", got, want)
	}
}

func TestInitTelemetryVaultFormatEnvIgnored(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	t.Setenv("VAULT_FORMAT", "json")
	log := fakeVault(t, "honorformat", telSentinel)
	code, d, _, errs := telInit(t, repo, cfg, "--yes")
	if code != exitOK || !d.Telemetry.Configured {
		t.Fatalf("exit %d telemetry %+v stderr %q", code, d.Telemetry, errs)
	}
	assertOTLPFile(t, otlp, telSentinel)
	if calls := vaultCalls(t, log); len(calls) != 1 || calls[0] != telCall {
		t.Fatalf("calls = %q", calls)
	}
}

func TestEndpointHostScrubsBidi(t *testing.T) {
	if got := endpointHost("https://a\u2066b.example/x"); got != "ab.example" {
		t.Fatalf("endpointHost = %q", got)
	}
}

// TestEndpointHostScrubsFormatChars pins the Cf and separator strip
// (tevel-k1swsz.31): percent-encoded, as probed, and literal.
func TestEndpointHostScrubsFormatChars(t *testing.T) {
	for _, raw := range []string{
		"https://a%E2%80%8Bb.example/x", // U+200B zero-width space
		"https://a%EF%BB%BFb.example/x", // U+FEFF BOM
		"https://a%E2%80%A8b.example/x", // U+2028 line separator
		"https://a%E2%80%A9b.example/x", // U+2029 paragraph separator
		"https://a%C2%ADb.example/x",    // U+00AD soft hyphen
		"https://a\u2060b.example/x",    // U+2060 word joiner, literal
	} {
		if got := endpointHost(raw); got != "ab.example" {
			t.Errorf("endpointHost(%q) = %q, want %q", raw, got, "ab.example")
		}
	}
	if got := endpointHost("https://a\xffb.example/x"); got != "a\xffb.example" {
		t.Errorf("endpointHost re-encoded an invalid byte: %q", got)
	}
	// Deleting U+200B joins the bytes around it into U+202E, which the next
	// pass deletes.
	if got := endpointHost("https://a%E2\u200b%80%AEb.example/x"); strings.Contains(got, "\u202e") {
		t.Errorf("endpointHost left a joined bidi control: %q", got)
	}
}

func TestInitTelemetryExistingFileBidiHostScrubbed(t *testing.T) {
	repo, otlp, cfg := telEnv(t)
	content := "OTEL_EXPORTER_OTLP_ENDPOINT=https://ev\u202elive.example.invalid/otlp\nOTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\nOTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20old\n"
	if err := telemetry.WriteOTLPFile(otlp, []byte(content)); err != nil {
		t.Fatal(err)
	}
	fakeVault(t, "fail", "")
	code, d, out, _ := telInit(t, repo, cfg, "--yes")
	want := initTelemetry{Configured: true, Path: otlp, Endpoint: "evlive.example.invalid", Source: "existing", Reason: "vault-read-failed", CredentialSource: "vault"}
	if code != exitOK || d.Telemetry != want {
		t.Fatalf("%d %+v", code, d.Telemetry)
	}
	if strings.Contains(out, "\u202e") || strings.Contains(out, `\u202e`) {
		t.Errorf("json output carries the bidi control: %q", out)
	}
	initSeams(t, false, initFailReader{t})
	_, tout, _ := runCapture(t, "--repo", repo, "--config", cfg, "init", "--yes")
	if strings.Contains(tout, "\u202e") || !strings.Contains(tout, "evlive.example.invalid") {
		t.Errorf("text output = %q", tout)
	}
}
