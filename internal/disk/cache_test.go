package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

type recordedCmd struct {
	dir  string
	env  []string
	name string
	args []string
}

type fakeCmdRunner struct {
	available map[string]bool
	failOn    map[string]error
	onRun     func(name string, args []string)
	calls     []recordedCmd
}

func (f *fakeCmdRunner) LookPath(file string) (string, error) {
	if f.available != nil && f.available[file] {
		return "/usr/bin/" + file, nil
	}
	return "", errors.New("not found")
}

func (f *fakeCmdRunner) Run(_ context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, recordedCmd{dir: dir, env: env, name: name, args: slices.Clone(args)})
	if f.onRun != nil {
		f.onRun(name, args)
	}
	key := name + " " + strings.Join(args, " ")
	if err, ok := f.failOn[key]; ok {
		return nil, []byte("failed"), err
	}
	return nil, nil, nil
}

func writeSizedFile(t *testing.T, path string, size int, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimGoCache75PercentWatermarkPreservesBookkeeping(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()

	// Bookkeeping and non-shard files must never be touched.
	writeSizedFile(t, filepath.Join(root, "trim.txt"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "testexpire.txt"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "README"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "zz", "not-hex"), 1000, now.Add(-30*24*time.Hour))

	// 10 shard files x 1000 bytes = 10000 bytes (plus 1096 non-shard = 11096).
	// Cap = 10000 bytes -> 75% target = 7500 bytes -> oldest 4 shard files evicted (remaining 7096 <= 7500).
	for i := range 10 {
		shard := filepath.Join(root, []string{"00", "0a", "1f", "2b", "3c", "4d", "5e", "6f", "aa", "ff"}[i])
		writeSizedFile(t, filepath.Join(shard, "entry"), 1000, now.Add(-time.Duration(10-i)*time.Hour))
	}

	cfg := config.DefaultDisk()
	cfg.CacheMaxAgeDays = 0
	cfg.GoCacheMaxGiB = 10000.0 / float64(GiB)

	findGoReport := func(t *testing.T, reps []CategoryReport) CategoryReport {
		t.Helper()
		for _, r := range reps {
			if r.Category == CategoryGoCache {
				return r
			}
		}
		t.Fatalf("missing %s report in %+v", CategoryGoCache, reps)
		return CategoryReport{}
	}

	// Dry-run plans without deleting.
	dryReps, err := TrimCaches(context.Background(), CacheOptions{
		Paths:  CachePaths{GoCache: root},
		Disk:   cfg,
		DryRun: true,
		Now:    now,
		Runner: &fakeCmdRunner{},
	})
	if err != nil {
		t.Fatalf("dry-run TrimCaches: %v", err)
	}
	dryRep := findGoReport(t, dryReps)
	if dryRep.ItemsRemoved != 4 || dryRep.ReclaimedBytes != 4000 {
		t.Fatalf("dry-run = items:%d bytes:%d, want 4 and 4000", dryRep.ItemsRemoved, dryRep.ReclaimedBytes)
	}
	if _, err := os.Stat(filepath.Join(root, "00", "entry")); err != nil {
		t.Fatalf("dry-run deleted oldest shard file")
	}

	// Apply evicts oldest 4 shard files and preserves bookkeeping + newest 6.
	reps, err := TrimCaches(context.Background(), CacheOptions{
		Paths:  CachePaths{GoCache: root},
		Disk:   cfg,
		DryRun: false,
		Now:    now,
		Runner: &fakeCmdRunner{},
	})
	if err != nil {
		t.Fatalf("apply TrimCaches: %v", err)
	}
	rep := findGoReport(t, reps)
	if rep.ItemsRemoved != 4 || rep.ReclaimedBytes != 4000 {
		t.Fatalf("apply = items:%d bytes:%d, want 4 and 4000", rep.ItemsRemoved, rep.ReclaimedBytes)
	}
	if rep.BytesAfter > 7500 {
		t.Errorf("BytesAfter = %d, want <= 7500 (75%% watermark)", rep.BytesAfter)
	}

	for _, keep := range []string{"trim.txt", "testexpire.txt", "README", filepath.Join("zz", "not-hex"), filepath.Join("ff", "entry")} {
		if _, err := os.Stat(filepath.Join(root, keep)); err != nil {
			t.Errorf("expected %s to be preserved: %v", keep, err)
		}
	}
	for _, gone := range []string{filepath.Join("00", "entry"), filepath.Join("0a", "entry"), filepath.Join("1f", "entry"), filepath.Join("2b", "entry")} {
		if _, err := os.Stat(filepath.Join(root, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected oldest shard %s to be evicted, err=%v", gone, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimCachesUVAndNPMPreserveRecentEntriesAndCargoInScheduledPass(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	uvDir := filepath.Join(home, ".cache", "uv")
	npmDir := filepath.Join(home, ".npm")
	cargoDir := filepath.Join(home, ".cargo")

	// uv: one aged entry (>1h) and one active entry (<1h).
	writeSizedFile(t, filepath.Join(uvDir, "archive-v0", "old-pkg", "a.whl"), 4000, now.Add(-3*time.Hour))
	writeSizedFile(t, filepath.Join(uvDir, "archive-v0", "fresh-pkg", "b.whl"), 4000, now.Add(-15*time.Minute))
	// Ensure directory mtimes match their files.
	_ = os.Chtimes(filepath.Join(uvDir, "archive-v0", "old-pkg"), now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(filepath.Join(uvDir, "archive-v0", "fresh-pkg"), now.Add(-15*time.Minute), now.Add(-15*time.Minute))

	// npm: one aged file (>1h) and one active file (<1h).
	writeSizedFile(t, filepath.Join(npmDir, "_cacache", "content-v2", "old"), 4000, now.Add(-3*time.Hour))
	writeSizedFile(t, filepath.Join(npmDir, "_cacache", "content-v2", "fresh"), 4000, now.Add(-15*time.Minute))

	// cargo: aged crate must NOT be touched in scheduled/soft pass.
	cargoCrate := filepath.Join(cargoDir, "registry", "cache", "index", "foo.crate")
	writeSizedFile(t, cargoCrate, 4000, now.Add(-48*time.Hour))

	runner := &fakeCmdRunner{available: map[string]bool{"uv": true}}
	cfg := config.DefaultDisk()
	cfg.CacheMaxAgeDays = 0
	cfg.UVCacheMaxGiB = 5000.0 / float64(GiB)
	cfg.NPMCacheMaxGiB = 5000.0 / float64(GiB)

	reps, err := TrimCaches(context.Background(), CacheOptions{
		Paths:     CachePaths{UV: uvDir, NPM: npmDir, Cargo: cargoDir},
		Disk:      cfg,
		Emergency: false,
		DryRun:    false,
		Now:       now,
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("TrimCaches: %v", err)
	}

	// Verify `uv cache prune` was invoked.
	if len(runner.calls) != 1 || runner.calls[0].name != "uv" || !slices.Equal(runner.calls[0].args, []string{"cache", "prune"}) {
		t.Errorf("runner calls = %+v, want [uv cache prune]", runner.calls)
	}

	// Verify aged uv/npm entries evicted while <1h entries and cargo preserved.
	if _, err := os.Stat(filepath.Join(uvDir, "archive-v0", "old-pkg")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aged uv entry should be evicted")
	}
	if _, err := os.Stat(filepath.Join(uvDir, "archive-v0", "fresh-pkg")); err != nil {
		t.Errorf("fresh uv entry should be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(npmDir, "_cacache", "content-v2", "old")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aged npm entry should be evicted")
	}
	if _, err := os.Stat(filepath.Join(npmDir, "_cacache", "content-v2", "fresh")); err != nil {
		t.Errorf("fresh npm entry should be preserved: %v", err)
	}
	if _, err := os.Stat(cargoCrate); err != nil {
		t.Errorf("cargo crate should be untouched during scheduled pass: %v", err)
	}

	var cargoSkipped bool
	for _, r := range reps {
		if r.Category == CategoryCargo && r.Skipped {
			cargoSkipped = true
		}
	}
	if !cargoSkipped {
		t.Errorf("expected cargo report to be marked Skipped in scheduled pass: %+v", reps)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimCachesEmergencyEscalationProtectsCargoCredentials(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	goDir := filepath.Join(home, ".cache", "go-build")
	uvDir := filepath.Join(home, ".cache", "uv")
	npmDir := filepath.Join(home, ".npm")
	cargoDir := filepath.Join(home, ".cargo")

	writeSizedFile(t, filepath.Join(goDir, "00", "a"), 1000, now.Add(-2*time.Hour))
	writeSizedFile(t, filepath.Join(uvDir, "a"), 1000, now.Add(-2*time.Hour))
	writeSizedFile(t, filepath.Join(npmDir, "_cacache", "a"), 1000, now.Add(-2*time.Hour))

	// Cargo: credentials, config, bin, and <1h cache must survive; >1h registry/{cache,src} evicted.
	creds := filepath.Join(cargoDir, "credentials.toml")
	cfgFile := filepath.Join(cargoDir, "config.toml")
	binFile := filepath.Join(cargoDir, "bin", "cargo-nextest")
	oldCrate := filepath.Join(cargoDir, "registry", "cache", "idx", "old.crate")
	freshCrate := filepath.Join(cargoDir, "registry", "cache", "idx", "fresh.crate")
	oldSrc := filepath.Join(cargoDir, "registry", "src", "idx", "old-1.0", "lib.rs")

	writeSizedFile(t, creds, 100, now.Add(-100*time.Hour))
	writeSizedFile(t, cfgFile, 100, now.Add(-100*time.Hour))
	writeSizedFile(t, binFile, 100, now.Add(-100*time.Hour))
	writeSizedFile(t, oldCrate, 2000, now.Add(-3*time.Hour))
	writeSizedFile(t, freshCrate, 2000, now.Add(-20*time.Minute))
	writeSizedFile(t, oldSrc, 3000, now.Add(-3*time.Hour))
	_ = os.Chtimes(filepath.Join(cargoDir, "registry", "src", "idx", "old-1.0"), now.Add(-3*time.Hour), now.Add(-3*time.Hour))

	runner := &fakeCmdRunner{
		available: map[string]bool{"go": true, "uv": true, "npm": true},
	}

	_, err := TrimCaches(context.Background(), CacheOptions{
		Paths: CachePaths{
			GoCache: goDir,
			UV:      uvDir,
			NPM:     npmDir,
			Cargo:   cargoDir,
		},
		Disk:      config.DefaultDisk(),
		Emergency: true,
		DryRun:    false,
		Now:       now,
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("emergency TrimCaches: %v", err)
	}

	var cmds []string
	for _, c := range runner.calls {
		cmds = append(cmds, c.name+" "+strings.Join(c.args, " "))
	}
	for _, want := range []string{"go clean -cache", "uv cache clean", "npm cache clean --force"} {
		if !slices.Contains(cmds, want) {
			t.Errorf("emergency commands %v missing %q", cmds, want)
		}
	}

	for _, keep := range []string{creds, cfgFile, binFile, freshCrate} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected %s to be preserved in emergency clean: %v", keep, err)
		}
	}
	for _, gone := range []string{oldCrate, filepath.Join(cargoDir, "registry", "src", "idx", "old-1.0")} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected aged cargo cache %s to be evicted, err=%v", gone, err)
		}
	}
}
