package disk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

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
	runFn     func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error)
	calls     []recordedCmd
}

func (f *fakeCmdRunner) LookPath(file string) (string, error) {
	if f.available != nil && f.available[file] {
		return "/usr/bin/" + file, nil
	}
	return "", errors.New("not found")
}

func (f *fakeCmdRunner) Run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	f.calls = append(f.calls, recordedCmd{dir: dir, env: env, name: name, args: slices.Clone(args)})
	if f.onRun != nil {
		f.onRun(name, args)
	}
	if f.runFn != nil {
		return f.runFn(ctx, dir, env, name, args...)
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

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimGoCache75PercentWatermarkPreservesBookkeeping(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()

	// Bookkeeping and non-shard files must never be touched.
	writeSizedFile(t, filepath.Join(root, "trim.txt"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "testexpire.txt"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "README"), 32, now.Add(-30*24*time.Hour))
	writeSizedFile(t, filepath.Join(root, "zz", "not-hex"), 1000, now.Add(-30*24*time.Hour))

	// 10 aged shard files x 1000 bytes = 10000 bytes (plus 1096 non-shard = 11096).
	// Cap = 10000 bytes -> 75% target = 7500 bytes -> oldest 4 shard files evicted (remaining 7096 <= 7500).
	for i := range 10 {
		shard := filepath.Join(root, []string{"00", "0a", "1f", "2b", "3c", "4d", "5e", "6f", "aa", "ff"}[i])
		writeSizedFile(t, filepath.Join(shard, "entry"), 1000, now.Add(-48*time.Hour-time.Duration(10-i)*time.Hour))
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

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimGoCachePreservesActiveEntriesOlderThanOneHourOverCap(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()

	// Go refreshes a cache entry's mtime at most once per hour (mtimeInterval=1h),
	// so an entry actively read by a running compile or link can already appear
	// just over 1h old. Even when the cache exceeds gocache_max_gib, entries
	// modified within the 24h active-entry floor must survive while older entries
	// are evicted.
	stale := filepath.Join(root, "00", "stale-d")
	justOverHour := filepath.Join(root, "33", "33fe-d")
	withinDay := filepath.Join(root, "44", "44ab-d")

	writeSizedFile(t, stale, 1500, now.Add(-48*time.Hour))
	writeSizedFile(t, justOverHour, 2000, now.Add(-65*time.Minute))
	writeSizedFile(t, withinDay, 1500, now.Add(-23*time.Hour))

	cfg := config.DefaultDisk()
	cfg.CacheMaxAgeDays = 0
	cfg.GoCacheMaxGiB = 2000.0 / float64(GiB) // 5000 total > 2000 cap

	reps, err := TrimCaches(context.Background(), CacheOptions{
		Paths:  CachePaths{GoCache: root},
		Disk:   cfg,
		DryRun: false,
		Now:    now,
		Runner: &fakeCmdRunner{},
	})
	if err != nil {
		t.Fatalf("TrimCaches: %v", err)
	}
	var rep CategoryReport
	for _, r := range reps {
		if r.Category == CategoryGoCache {
			rep = r
			break
		}
	}
	if rep.ItemsRemoved != 1 || rep.ReclaimedBytes != 1500 || rep.BytesAfter != 3500 {
		t.Fatalf("gocache report = %+v, want ItemsRemoved=1 ReclaimedBytes=1500 BytesAfter=3500", rep)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected >24h shard %s to be evicted, err=%v", stale, err)
	}
	for _, keep := range []string{justOverHour, withinDay} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected active shard %s to survive over-cap trim: %v", keep, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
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

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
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

func envLookup(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

func holdSharedLock(t *testing.T, lockPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		_ = f.Close()
		t.Fatalf("acquire shared lock on %s: %v", lockPath, err)
	}
	t.Cleanup(func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	})
}

func TestTrimUVCacheSkipsHeldLockAndStillTrimsByAgeAndSize(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	uvDir := filepath.Join(t.TempDir(), ".cache", "uv")

	// Hold a real shared flock on .lock, as a live uvx process does.
	lockPath := filepath.Join(uvDir, ".lock")
	holdSharedLock(t, lockPath)

	writeSizedFile(t, filepath.Join(uvDir, "archive-v0", "old-pkg", "a.whl"), 4000, now.Add(-3*time.Hour))
	writeSizedFile(t, filepath.Join(uvDir, "archive-v0", "fresh-pkg", "b.whl"), 4000, now.Add(-15*time.Minute))
	_ = os.Chtimes(filepath.Join(uvDir, "archive-v0", "old-pkg"), now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	_ = os.Chtimes(filepath.Join(uvDir, "archive-v0", "fresh-pkg"), now.Add(-15*time.Minute), now.Add(-15*time.Minute))

	var sawLockBusy bool
	runner := &fakeCmdRunner{
		available: map[string]bool{"uv": true},
		runFn: func(ctx context.Context, _ string, env []string, name string, args ...string) ([]byte, []byte, error) {
			if name != "uv" || !slices.Equal(args, []string{"cache", "prune"}) {
				t.Fatalf("unexpected command: %s %v", name, args)
			}
			if _, hasDeadline := ctx.Deadline(); !hasDeadline {
				t.Error("uv cache prune context has no deadline")
			}
			rawTimeout, ok := envLookup(env, "UV_LOCK_TIMEOUT")
			if !ok {
				t.Error("uv cache prune missing UV_LOCK_TIMEOUT env")
			} else if secs, err := strconv.Atoi(rawTimeout); err != nil || secs <= 0 || secs > 5 {
				t.Errorf("UV_LOCK_TIMEOUT = %q, want small positive integer seconds (1..5)", rawTimeout)
			}
			// Simulate uv trying to acquire an exclusive lock on $UV_CACHE_DIR/.lock.
			cacheDir, _ := envLookup(env, "UV_CACHE_DIR")
			f, err := os.OpenFile(filepath.Join(cacheDir, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
			if err != nil {
				return nil, nil, err
			}
			defer func() { _ = f.Close() }()
			if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
				sawLockBusy = true
				return nil, []byte("error: Timeout when waiting for lock"), errors.New("exit status 2")
			}
			return nil, nil, nil
		},
	}

	cfg := config.DefaultDisk()
	cfg.CacheMaxAgeDays = 0
	cfg.UVCacheMaxGiB = 5000.0 / float64(GiB)

	_, err := TrimCaches(context.Background(), CacheOptions{
		Paths:  CachePaths{UV: uvDir},
		Disk:   cfg,
		Now:    now,
		Runner: runner,
	})
	if err != nil {
		t.Fatalf("TrimCaches failed when uv lock was held: %v", err)
	}
	if !sawLockBusy {
		t.Fatal("fake uv did not observe held shared lock on .lock")
	}
	if _, err := os.Stat(filepath.Join(uvDir, "archive-v0", "old-pkg")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aged uv entry should still be evicted when uv cache prune skips on held lock")
	}
	if _, err := os.Stat(filepath.Join(uvDir, "archive-v0", "fresh-pkg")); err != nil {
		t.Errorf("fresh uv entry should be preserved: %v", err)
	}
}

func TestTrimCachesBoundsStalledUVAndEmergencyCommands(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("stalled uv cache prune hits hard timeout and still trims", func(t *testing.T) {
		uvDir := filepath.Join(t.TempDir(), ".cache", "uv")
		writeSizedFile(t, filepath.Join(uvDir, "archive-v0", "old-pkg", "a.whl"), 4000, now.Add(-3*time.Hour))
		_ = os.Chtimes(filepath.Join(uvDir, "archive-v0", "old-pkg"), now.Add(-3*time.Hour), now.Add(-3*time.Hour))

		runner := &fakeCmdRunner{
			available: map[string]bool{"uv": true},
			runFn: func(ctx context.Context, _ string, _ []string, _ string, _ ...string) ([]byte, []byte, error) {
				select {
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				case <-time.After(5 * time.Second):
					t.Error("stalled uv cache prune did not receive context cancellation within 5s")
					return nil, nil, errors.New("timed out waiting for ctx.Done")
				}
			},
		}
		cfg := config.DefaultDisk()
		cfg.CacheMaxAgeDays = 0
		cfg.UVCacheMaxGiB = 1000.0 / float64(GiB)

		_, err := TrimCaches(context.Background(), CacheOptions{
			Paths:        CachePaths{UV: uvDir},
			Disk:         cfg,
			Now:          now,
			Runner:       runner,
			UVCmdTimeout: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("TrimCaches returned error after uv prune timeout: %v", err)
		}
		if _, err := os.Stat(filepath.Join(uvDir, "archive-v0", "old-pkg")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("aged uv entry should still be evicted after uv prune hard timeout")
		}
	})

	t.Run("emergency toolchain commands carry deadlines and UV_LOCK_TIMEOUT", func(t *testing.T) {
		home := t.TempDir()
		goDir := filepath.Join(home, ".cache", "go-build")
		uvDir := filepath.Join(home, ".cache", "uv")
		npmDir := filepath.Join(home, ".npm")
		writeSizedFile(t, filepath.Join(goDir, "00", "a"), 1000, now.Add(-2*time.Hour))
		writeSizedFile(t, filepath.Join(uvDir, "a"), 1000, now.Add(-2*time.Hour))
		writeSizedFile(t, filepath.Join(npmDir, "_cacache", "a"), 1000, now.Add(-2*time.Hour))

		var sawUVLockTimeout bool
		deadlines := map[string]bool{}
		runner := &fakeCmdRunner{
			available: map[string]bool{"go": true, "uv": true, "npm": true},
			runFn: func(ctx context.Context, _ string, env []string, name string, _ ...string) ([]byte, []byte, error) {
				_, ok := ctx.Deadline()
				deadlines[name] = ok
				if name == "go" {
					// Simulate a stalled go clean -cache; later commands must still run.
					select {
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					case <-time.After(5 * time.Second):
						t.Error("stalled go clean did not receive context cancellation within 5s")
						return nil, nil, errors.New("timed out waiting for ctx.Done")
					}
				}
				if name == "uv" {
					if v, ok := envLookup(env, "UV_LOCK_TIMEOUT"); ok && v != "" {
						sawUVLockTimeout = true
					}
				}
				return nil, nil, nil
			},
		}

		_, err := TrimCaches(context.Background(), CacheOptions{
			Paths:               CachePaths{GoCache: goDir, UV: uvDir, NPM: npmDir},
			Disk:                config.DefaultDisk(),
			Emergency:           true,
			Now:                 now,
			Runner:              runner,
			UVCmdTimeout:        20 * time.Millisecond,
			ToolchainCmdTimeout: 20 * time.Millisecond,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("emergency TrimCaches err = %v, want DeadlineExceeded from stalled go clean", err)
		}
		for _, tool := range []string{"go", "uv", "npm"} {
			if !deadlines[tool] {
				t.Errorf("emergency %s command ran without a deadline (deadlines=%v)", tool, deadlines)
			}
		}
		if !sawUVLockTimeout {
			t.Error("emergency uv cache clean missing UV_LOCK_TIMEOUT")
		}
	})
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Proactive ambient toolchain cache bounding and emergency escalation
func TestTrimCachesEmergencyUVCacheLockContentionFallsBackWithoutError(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	uvDir := filepath.Join(t.TempDir(), ".cache", "uv")

	// Hold a real shared flock on .lock, as long-lived uvx processes do.
	holdSharedLock(t, filepath.Join(uvDir, ".lock"))

	oldArchive := filepath.Join(uvDir, "archive-v0", "old-pkg")
	oldWheel := filepath.Join(uvDir, "wheels-v8", "old-whl")
	freshArchive := filepath.Join(uvDir, "archive-v0", "fresh-pkg")
	liveEnv := filepath.Join(uvDir, "environments-v2", "active-env")

	writeSizedFile(t, filepath.Join(oldArchive, "a.whl"), 4000, now.Add(-3*time.Hour))
	writeSizedFile(t, filepath.Join(oldWheel, "b.whl"), 3000, now.Add(-3*time.Hour))
	writeSizedFile(t, filepath.Join(freshArchive, "c.whl"), 2000, now.Add(-15*time.Minute))
	writeSizedFile(t, filepath.Join(liveEnv, "pyvenv.cfg"), 500, now.Add(-5*time.Hour))
	for _, p := range []string{oldArchive, oldWheel} {
		_ = os.Chtimes(p, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	}
	_ = os.Chtimes(freshArchive, now.Add(-15*time.Minute), now.Add(-15*time.Minute))
	_ = os.Chtimes(liveEnv, now.Add(-5*time.Hour), now.Add(-5*time.Hour))

	runner := &fakeCmdRunner{
		available: map[string]bool{"uv": true},
		runFn: func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, []byte, error) {
			if name != "uv" || !slices.Equal(args, []string{"cache", "clean"}) {
				t.Fatalf("unexpected command: %s %v", name, args)
			}
			return nil, []byte("Cache is currently in-use, waiting for other uv processes to finish\nerror: Timeout (2s) when waiting for lock"), errors.New("exit status 2")
		},
	}

	reports, err := TrimCaches(context.Background(), CacheOptions{
		Paths:     CachePaths{UV: uvDir},
		Disk:      config.DefaultDisk(),
		Emergency: true,
		Now:       now,
		Runner:    runner,
	})
	if err != nil {
		t.Fatalf("emergency TrimCaches returned error on held uv lock: %v", err)
	}

	var uvRep CategoryReport
	for _, r := range reports {
		if r.Category == CategoryUV {
			uvRep = r
		}
	}
	if uvRep.Error != "" {
		t.Errorf("uv report Error = %q, want empty on lock-contention fallback", uvRep.Error)
	}
	if uvRep.ItemsRemoved != 2 || uvRep.ReclaimedBytes != 7000 {
		t.Errorf("uv report = items:%d reclaimed:%d, want 2 and 7000", uvRep.ItemsRemoved, uvRep.ReclaimedBytes)
	}

	for _, gone := range []string{oldArchive, oldWheel} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected aged uv entry %s to be evicted, err=%v", gone, err)
		}
	}
	for _, keep := range []string{freshArchive, liveEnv} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("expected active/env uv entry %s to be preserved: %v", keep, err)
		}
	}
}

func TestDefaultCmdRunnerCancelsWithCatchableSIGTERM(t *testing.T) {
	dir := t.TempDir()
	readyPath := filepath.Join(dir, "ready")
	markerPath := filepath.Join(dir, "caught-term")

	// Install a TERM trap, signal readiness, then wait on a background sleep so
	// POSIX sh interrupts `wait` immediately upon receiving SIGTERM.
	script := `trap 'kill "$pid" 2>/dev/null; printf caught > "$2"; exit 0' TERM
printf ready > "$1"
sleep 30 >/dev/null 2>&1 &
pid=$!
wait "$pid"`

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, _, err := DefaultCmdRunner().Run(ctx, "", nil, "sh", "-c", script, "_", readyPath, markerPath)
		done <- err
	}()

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	readyDeadline := time.After(5 * time.Second)
waitReady:
	for {
		select {
		case err := <-done:
			t.Fatalf("command exited before signaling readiness: %v", err)
		case <-readyDeadline:
			cancel()
			t.Fatal("timed out waiting for shell trap script to signal readiness")
		case <-ticker.C:
			if _, err := os.Stat(readyPath); err == nil {
				break waitReady
			}
		}
	}

	cancel()

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("DefaultCmdRunner.Run returned unexpected error after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DefaultCmdRunner.Run did not return after context cancellation")
	}

	got, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatalf("TERM trap marker %s not written (process likely received SIGKILL instead of SIGTERM): %v", markerPath, err)
	}
	if string(got) != "caught" {
		t.Errorf("TERM trap marker = %q, want %q", string(got), "caught")
	}
}
