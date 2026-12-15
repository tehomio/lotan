package telemetry

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// writeRepoOTLP writes a private otlp.env outside the user config directory.
func writeRepoOTLP(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "otlp.env")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func installWith(t *testing.T, opts Options) *Providers {
	t.Helper()
	opts.Mode, opts.Version = ShortLived, "1"
	p, err := Install(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	emitAll(t, p)
	_ = p.Shutdown(context.Background())
	return p
}

func TestInstallDisabledOptionSendsNothingEvenWithGlobalFileAndEnv(t *testing.T) {
	isolate(t)
	sink, srv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(srv.URL), 0o600)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	p := installWith(t, Options{Disabled: true})
	if p.Enabled() {
		t.Fatal("Options.Disabled must yield disabled providers")
	}
	if n := sink.total(); n != 0 {
		t.Fatalf("collector received %d exports, want 0", n)
	}
}

func TestInstallOTLPFileOverrideReplacesTheGlobalFile(t *testing.T) {
	isolate(t)
	global, globalSrv := newAuthSink(t)
	repo, repoSrv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(globalSrv.URL), 0o600)
	override := writeRepoOTLP(t, fileContent(repoSrv.URL))
	p := installWith(t, Options{OTLPFileOverride: override})
	if !p.Enabled() {
		t.Fatal("the override file must configure an export")
	}
	if global.total() != 0 {
		t.Fatalf("global collector received %d exports, want 0", global.total())
	}
	if repo.total() == 0 {
		t.Fatal("the override collector received nothing")
	}
}

func TestInstallOTLPFileOverrideIsHeldToTheSameChecks(t *testing.T) {
	buf := isolate(t)
	global, globalSrv := newAuthSink(t)
	writeOTLPConfig(t, fileContent(globalSrv.URL), 0o600)
	override := writeRepoOTLP(t, fileContent(globalSrv.URL))
	if err := os.Chmod(override, 0o644); err != nil {
		t.Fatal(err)
	}
	p := installWith(t, Options{OTLPFileOverride: override})
	if p.Enabled() || global.total() != 0 {
		t.Fatal("a group-readable override must be refused and must not fall back to the global file")
	}
	if buf.String() == "" {
		t.Fatal("a refused override must be reported on stderr")
	}
}

func TestWorkerPolicyEnv(t *testing.T) {
	base := map[string]string{
		"TRACEPARENT":                 "00-x",
		"OTEL_RESOURCE_ATTRIBUTES":    "a=b",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://c",
		OTLPConfigFileEnv:             "/stale",
		LotanOTLPConfigFileEnv:        "/stale",
	}
	off := WorkerPolicyEnv(false, "/repo/otlp.env", base)
	if off["OTEL_SDK_DISABLED"] != "true" || off["OTEL_RESOURCE_ATTRIBUTES"] != "a=b" || off[NamespaceEnv] != NamespaceTevel || len(off) != 3 {
		t.Fatalf("disabled env = %v", off)
	}
	on := WorkerPolicyEnv(true, "/repo/otlp.env", base)
	if on[OTLPConfigFileEnv] != "/repo/otlp.env" || on[LotanOTLPConfigFileEnv] != "/repo/otlp.env" || on["TRACEPARENT"] == "" || on["OTEL_SDK_DISABLED"] != "" {
		t.Fatalf("enabled env = %v", on)
	}
	if plain := WorkerPolicyEnv(true, "", map[string]string{"A": "1"}); len(plain) != 2 || plain["A"] != "1" || plain[NamespaceEnv] != NamespaceTevel {
		t.Fatalf("enabled without a repo file must pass base through plus the namespace, got %v", plain)
	}
	if base[OTLPConfigFileEnv] != "/stale" || base["OTEL_SDK_DISABLED"] != "" || base[NamespaceEnv] != "" {
		t.Fatal("base must not be modified")
	}
}

// Under the lotan namespace a worker is told so, and its identity resource
// attributes are spelled lotan.*, replacing any inherited tevel.* spelling.
func TestWorkerEnvFollowsLotanNamespace(t *testing.T) {
	t.Setenv("OTEL_SDK_DISABLED", "true")
	if _, err := Install(t.Context(), Options{Namespace: NamespaceLotan}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = Install(t.Context(), Options{}) })

	env := WorkerPolicyEnv(true, "", WorkerEnv(Session{}, false, "sp", "B", "R", "", "", "", "V", "tevel.bead.id=old,keep=1"))
	if env[NamespaceEnv] != NamespaceLotan {
		t.Fatalf("namespace = %q", env[NamespaceEnv])
	}
	want := "keep=1,lotan.bead.id=B,lotan.run.id=R,lotan.version=V,lotan.component=agent"
	if got := env["OTEL_RESOURCE_ATTRIBUTES"]; got != want {
		t.Fatalf("attrs = %q, want %q", got, want)
	}
}
