package statemigration

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/config"
)

const seedTable = `[telemetry]
otlp_endpoint = "https://otlp.example.invalid/otlp"
otlp_protocol = "http/protobuf"
vault_address = "https://vault.example.invalid"
vault_secret = "kv/otlp-gateway"
vault_field = "ingest_token"
`

func seedSource(t *testing.T) config.Telemetry {
	t.Helper()
	src, err := ParseSeed([]byte(seedTable))
	if err != nil {
		t.Fatalf("ParseSeed: %v", err)
	}
	return src
}

func seedLayout(t *testing.T) config.Layout {
	t.Helper()
	isolate(t)
	return layoutFor(t, newRepo(t))
}

func writeLocal(t *testing.T, l config.Layout, body string) {
	t.Helper()
	if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.LocalConfigPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodedTelemetry(t *testing.T, path string) config.Telemetry {
	t.Helper()
	var doc struct {
		Telemetry config.Telemetry `toml:"telemetry"`
	}
	if _, err := toml.DecodeFile(path, &doc); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return doc.Telemetry
}

func requireNoTemporaries(t *testing.T, l config.Layout) {
	t.Helper()
	if matches, _ := filepath.Glob(filepath.Join(l.RepoDir, ".config.toml.*")); len(matches) != 0 {
		t.Errorf("temporary files left: %v", matches)
	}
}

func TestInitHomeSeedCreatesAPrivateConfigAndIsIdempotent(t *testing.T) {
	l := seedLayout(t)
	src := seedSource(t)

	outcome, err := Seed(l, src)

	if err != nil || outcome != SeedCreated {
		t.Fatalf("Seed = %v, %v; want created", outcome, err)
	}
	requireMode(t, l.LocalConfigPath, 0o600)
	requireMode(t, l.RepoDir, 0o700)
	if got := decodedTelemetry(t, l.LocalConfigPath); !reflect.DeepEqual(got, src) {
		t.Fatalf("telemetry = %+v", got)
	}
	cfg, err := config.Load(l.RepoRoot, "")
	want := config.DefaultTelemetry()
	want.OTLPEndpoint, want.OTLPProtocol = src.OTLPEndpoint, src.OTLPProtocol
	want.VaultAddress, want.VaultSecret, want.VaultField = src.VaultAddress, src.VaultSecret, src.VaultField
	if err != nil || !reflect.DeepEqual(cfg.Telemetry, want) {
		t.Fatalf("Load = %+v, %v; want the seeded source", cfg.Telemetry, err)
	}
	before := snapshot(t, l.RepoDir)
	var st1 syscall.Stat_t
	_ = syscall.Stat(l.LocalConfigPath, &st1)

	outcome, err = Seed(l, src)

	if err != nil || outcome != SeedAlreadyConfigured {
		t.Fatalf("repeat = %v, %v; want already configured", outcome, err)
	}
	requireSameSnapshot(t, before, snapshot(t, l.RepoDir))
	var st2 syscall.Stat_t
	_ = syscall.Stat(l.LocalConfigPath, &st2)
	if st1.Ino != st2.Ino {
		t.Error("the repeat replaced the file")
	}
	requireNoTemporaries(t, l)
}

func TestInitHomeSeedAppendsWithoutNormalisingUnrelatedTOML(t *testing.T) {
	for name, original := range map[string]string{
		"trailing newline":    "# operator notes\n[zellij]\nsession   =   'fleet'   # spaced\n\n[compact]\nenabled = true\n",
		"no trailing newline": "state_dir = \"~/elsewhere\"\n[worker]\ncommand = [\"pi\", \"--x\"]",
		"telemetry in a comment only": "# [telemetry] is set by init\n" +
			"[zellij]\nsession = \"fleet\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			l := seedLayout(t)
			src := seedSource(t)
			writeLocal(t, l, original)

			outcome, err := Seed(l, src)

			if err != nil || outcome != SeedAppended {
				t.Fatalf("Seed = %v, %v; want appended", outcome, err)
			}
			text := readFile(t, l.LocalConfigPath)
			if !strings.HasPrefix(text, original) {
				t.Fatalf("the existing content was rewritten:\n%s", text)
			}
			if got := decodedTelemetry(t, l.LocalConfigPath); !reflect.DeepEqual(got, src) {
				t.Fatalf("telemetry = %+v", got)
			}
			var before, after map[string]any
			if _, err := toml.Decode(original, &before); err != nil {
				t.Fatal(err)
			}
			if _, err := toml.Decode(text, &after); err != nil {
				t.Fatal(err)
			}
			delete(after, "telemetry")
			if len(before) != len(after) {
				t.Errorf("unrelated keys changed: %v -> %v", before, after)
			}
			requireMode(t, l.LocalConfigPath, 0o600)
			requireNoTemporaries(t, l)
		})
	}
}

func TestInitHomeSeedLeavesConfiguredTelemetryByteForByte(t *testing.T) {
	for name, existing := range map[string]string{
		"table":       "[telemetry]\notlp_endpoint = \"https://mine.invalid\"\n",
		"dotted":      "telemetry.vault_field = \"mine\"\n",
		"inline":      "telemetry = { vault_secret = \"kv/mine\" }\n",
		"empty table": "[zellij]\nsession = \"x\"\n[telemetry]\n",
	} {
		t.Run(name, func(t *testing.T) {
			l := seedLayout(t)
			writeLocal(t, l, existing)
			before := snapshot(t, l.RepoDir)
			outcome, err := Seed(l, seedSource(t))
			if err != nil || outcome != SeedAlreadyConfigured {
				t.Fatalf("Seed = %v, %v; want already configured", outcome, err)
			}
			requireSameSnapshot(t, before, snapshot(t, l.RepoDir))
		})
	}
}

func TestInitHomeSeedRefusesAnythingButTheSourceTable(t *testing.T) {
	for name, input := range map[string]string{
		"another table":        seedTable + "[zellij]\nsession = \"x-value\"\n",
		"a top-level key":      "state_dir = \"x-value\"\n" + seedTable,
		"an unknown key":       seedTable + "token = \"x-value\"\n",
		"a non-string value":   strings.Replace(seedTable, `"ingest_token"`, "7", 1),
		"a partial source":     "[telemetry]\nvault_field = \"x-value\"\n",
		"an http endpoint":     strings.Replace(seedTable, "https://otlp", "http://otlp", 1),
		"a flag-like secret":   strings.Replace(seedTable, `"kv/otlp-gateway"`, `"-x-value"`, 1),
		"invalid toml":         "[telemetry\nx-value",
		"empty":                "",
		"larger than the cap":  seedTable + "# " + strings.Repeat("x", MaxSeedInput) + "\n",
		"a byte-order mark":    "\uFEFF" + seedTable,
		"an empty table":       "[telemetry]\n",
		"an unknown protocol":  strings.Replace(seedTable, "http/protobuf", "http/json", 1),
		"user info in the url": strings.Replace(seedTable, "https://vault.", "https://x-value@vault.", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSeed([]byte(input))
			if err == nil {
				t.Fatal("ParseSeed accepted it")
			}
			if strings.Contains(err.Error(), "x-value") {
				t.Errorf("the refusal echoes a value: %v", err)
			}
		})
	}
}

func TestInitHomeSeedRefusesASourceWithoutTheEndpointAndVaultKeys(t *testing.T) {
	for name, tc := range map[string]struct {
		input   string
		missing []string
	}{
		"endpoint only": {
			input:   "[telemetry]\notlp_endpoint = \"https://otlp.example.invalid/otlp\"\n",
			missing: []string{"telemetry.vault_address", "telemetry.vault_secret", "telemetry.vault_field"},
		},
		"endpoint and a partial vault source": {
			input:   strings.Replace(seedTable, "vault_field = \"ingest_token\"\n", "", 1),
			missing: []string{"telemetry.vault_field"},
		},
		"vault source without the endpoint": {
			input:   strings.Replace(seedTable, "otlp_endpoint = \"https://otlp.example.invalid/otlp\"\n", "", 1),
			missing: []string{"telemetry.otlp_endpoint"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSeed([]byte(tc.input))
			if err == nil {
				t.Fatal("ParseSeed accepted it")
			}
			for _, key := range tc.missing {
				if !strings.Contains(err.Error(), key) {
					t.Errorf("the refusal does not name %s: %v", key, err)
				}
			}
			for _, value := range []string{"example.invalid", "kv/otlp-gateway", "ingest_token"} {
				if strings.Contains(err.Error(), value) {
					t.Errorf("the refusal echoes a value: %v", err)
				}
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Attended migration of legacy Lotan configuration and state
func TestInitHomeSeedRefusesAPendingMigrationBeforeWriting(t *testing.T) {
	home := isolate(t)
	root := newRepo(t)
	putLegacy(t, root, map[string]string{"journal.jsonl": "x\n"})
	l := layoutFor(t, root)
	before := snapshot(t, home, root)
	if _, err := Seed(l, seedSource(t)); err == nil || !strings.Contains(err.Error(), "init --migrate-state") {
		t.Fatalf("Seed = %v; want the pending-migration refusal", err)
	}
	requireSameSnapshot(t, before, snapshot(t, home, root))
}

func TestInitHomeSeedRefusesAnUnsafeOrInvalidExistingConfig(t *testing.T) {
	cases := map[string]func(t *testing.T, l config.Layout){
		"group readable": func(t *testing.T, l config.Layout) {
			writeLocal(t, l, "[zellij]\n")
			if err := os.Chmod(l.LocalConfigPath, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a symlink": func(t *testing.T, l config.Layout) {
			if err := os.MkdirAll(l.RepoDir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "elsewhere.toml")
			if err := os.WriteFile(target, []byte("[zellij]\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, l.LocalConfigPath); err != nil {
				t.Fatal(err)
			}
		},
		"a hardlink": func(t *testing.T, l config.Layout) {
			writeLocal(t, l, "[zellij]\n")
			if err := os.Link(l.LocalConfigPath, filepath.Join(l.RepoDir, "alias")); err != nil {
				t.Fatal(err)
			}
		},
		"invalid toml": func(t *testing.T, l config.Layout) { writeLocal(t, l, "[zellij\n") },
		"a non-private directory": func(t *testing.T, l config.Layout) {
			writeLocal(t, l, "[zellij]\n")
			if err := os.Chmod(l.RepoDir, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			l := seedLayout(t)
			setup(t, l)
			before := snapshot(t, l.RepoDir)
			if _, err := Seed(l, seedSource(t)); err == nil {
				t.Fatal("Seed accepted it")
			}
			requireSameSnapshot(t, before, snapshot(t, l.RepoDir))
		})
	}
}

func TestInitHomeSeedRefusesAConcurrentModification(t *testing.T) {
	for name, original := range map[string]string{"existing": "[zellij]\n", "absent": ""} {
		t.Run(name, func(t *testing.T) {
			l := seedLayout(t)
			if original != "" {
				writeLocal(t, l, original)
			}
			faultHook = func(point string) error {
				if point == "seed-recheck" {
					writeLocal(t, l, "[compact]\nenabled = true\n")
				}
				return nil
			}
			if _, err := Seed(l, seedSource(t)); err == nil || !strings.Contains(err.Error(), "changed while") {
				t.Fatalf("Seed = %v; want the concurrent-modification refusal", err)
			}
			if got := readFile(t, l.LocalConfigPath); got != "[compact]\nenabled = true\n" {
				t.Errorf("the concurrent write was replaced: %q", got)
			}
			requireNoTemporaries(t, l)
		})
	}
}

func TestInitHomeSeedWaitsForNoOneHoldingTheMigrationLock(t *testing.T) {
	l := seedLayout(t)
	lock, err := acquireLock(l)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	if _, err := Seed(l, seedSource(t)); err == nil || !strings.Contains(err.Error(), "another migration") {
		t.Fatalf("Seed = %v; want the lock refusal", err)
	}
	if _, err := os.Lstat(l.LocalConfigPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("config written under a held lock: %v", err)
	}
}

// Legacy state that appears after the first check but before the lock is caught by the recheck
// under the lock: nothing is written.
func TestInitHomeSeedRechecksPendingStateUnderTheLock(t *testing.T) {
	l := seedLayout(t)
	faultHook = func(point string) error {
		if point == "seed-locking" {
			putLegacy(t, l.RepoRoot, map[string]string{"journal.jsonl": "x\n"})
		}
		return nil
	}
	if _, err := Seed(l, seedSource(t)); err == nil || !strings.Contains(err.Error(), "legacy shachar state exists") {
		t.Fatalf("Seed = %v; want the pending-migration refusal", err)
	}
	if _, err := os.Lstat(l.LocalConfigPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a config was written: %v", err)
	}
}

func TestInitHomeSeedInputCapIsExactly8KiB(t *testing.T) {
	pad := func(n int) []byte {
		body := seedTable + "#"
		return []byte(body + strings.Repeat("x", n-len(body)-1) + "\n")
	}
	if in := pad(MaxSeedInput); len(in) != 8192 {
		t.Fatalf("fixture is %d bytes", len(in))
	} else if _, err := ParseSeed(in); err != nil {
		t.Fatalf("8192 bytes refused: %v", err)
	}
	if _, err := ParseSeed(pad(MaxSeedInput + 1)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("8193 bytes = %v; want the size refusal", err)
	}
}
