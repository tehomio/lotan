package conductor

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/usage"
)

func TestAgyProbeUsesLiveQuotaWithOrWithoutMixedCache(t *testing.T) {
	root, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const cli = `#!/bin/sh
printf '%s\n' '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[{"id":"gemini-5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},{"id":"gemini-weekly","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}'
`
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	pi := usage.Snapshot{PublishedAt: now, Rotations: []usage.RotationObservation{
		{Provider: usage.Anthropic, Members: []usage.Observation{}}, {Provider: usage.Codex, Members: []usage.Observation{}},
	}}
	if err := usage.WriteSnapshot(filepath.Dir(layout.UsageSnapshotPath), pi, now); err != nil {
		t.Fatal(err)
	}
	legacy, err := os.ReadFile(layout.UsageSnapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{RepoRoot: root, Usage: config.DefaultUsage()}
	for _, publish := range []bool{false, true} {
		cfg.Antigravity.PublishMixedCache = publish
		agy := NewAgyUsage(cfg, func(msg string) { t.Errorf("unexpected cache warning: %s", msg) })
		if !agy.Probe(t.Context()) {
			t.Fatal("stock-format probe was not readable")
		}
		quota, _ := agy.Current()
		if room, why := quota.Allowance("gemini", 4, 0); room != 4 {
			t.Fatalf("publish=%t: live headroom %d, want 4 (%s)", publish, room, why)
		}
		if !publish {
			if raw, err := os.ReadFile(layout.UsageSnapshotPath); err != nil || !bytes.Equal(raw, legacy) {
				t.Fatalf("default probe changed the Pi-only wire file: %v", err)
			}
		}
		snapshot, err := usage.ReadSnapshot(filepath.Dir(layout.UsageSnapshotPath), time.Now())
		if err != nil || (snapshot.Antigravity != nil) != publish {
			t.Fatalf("publish=%t: cache extension = %v, read error = %v", publish, snapshot.Antigravity, err)
		}
	}
}

func writeFakeAgyCLI(t *testing.T, bin, bucketsJSON string) {
	t.Helper()
	cli := "#!/bin/sh\nprintf '%s\\n' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"usage\",\"data\":{\"groups\":[{\"buckets\":" + bucketsJSON + "}]}}}'\n"
	if err := os.WriteFile(filepath.Join(bin, "agy"), []byte(cli), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestAgyStartSeedsCrossFamilyAndFailsClosed(t *testing.T) {
	root, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := config.Config{RepoRoot: root, Usage: config.DefaultUsage()}
	cfg.Usage.PollSeconds = 3600
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)

	t.Run("Start seeds synchronously and ignores 3p buckets", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[{"id":"gemini-5h","remaining_fraction":0.06,"reset_time":"`+future+`"},{"id":"gemini-weekly","remaining_fraction":0.5,"reset_time":"`+future+`"},{"id":"3p-5h","remaining_fraction":0,"reset_time":"`+future+`"}]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Start()
		defer agy.Stop()
		if !agy.CrossFamily() {
			t.Fatal("CrossFamily() = false immediately after Start(), want true")
		}
		now := time.Now()
		agy.now = func() time.Time { return now.Add(agy.stale + time.Second) }
		if agy.CrossFamily() {
			t.Fatal("CrossFamily() = true after sample went stale, want false")
		}
	})

	t.Run("missing gemini-weekly bucket", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[{"id":"gemini-5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"}]`)
		agy := NewAgyUsage(cfg, nil)
		if !agy.Probe(t.Context()) {
			t.Fatal("Probe returned false, want readable")
		}
		if agy.CrossFamily() {
			t.Fatal("CrossFamily() = true, want false")
		}
	})
}

func TestAgyObservationDrivesAntigravityGeminiProvider(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Config{RepoRoot: t.TempDir(), Usage: config.DefaultUsage()}
	soon, later := time.Now().Add(time.Hour).UTC().Truncate(time.Second), time.Now().Add(48*time.Hour).UTC().Truncate(time.Second)
	bucket := func(id string, remaining float64, reset time.Time) string {
		return `{"id":"` + id + `","remaining_fraction":` + strconv.FormatFloat(remaining, 'f', -1, 64) + `,"reset_time":"` + reset.Format(time.RFC3339) + `"}`
	}

	t.Run("no gemini window is unobserved and unknown", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[`+bucket("3p-5h", 0.5, soon)+`]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Probe(t.Context())
		if agy.Observed() {
			t.Fatal("Observed() = true with only a 3p bucket, want false")
		}
		if obs := agy.Observation(time.Now()); obs.Known {
			t.Fatalf("Observation = %+v, want Known false", obs)
		}
	})

	t.Run("both windows fresh bind at the larger usage", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[`+bucket("gemini-5h", 0.7, soon)+`,`+bucket("gemini-weekly", 0.1, later)+`]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Probe(t.Context())
		if !agy.Observed() {
			t.Fatal("Observed() = false after reading gemini windows")
		}
		obs := agy.Observation(time.Now())
		if !obs.Known || !obs.Detected || !obs.Fresh || obs.FreshPct < 89.9 || obs.FreshPct > 90.1 || obs.AnyPct != obs.FreshPct {
			t.Fatalf("Observation = %+v, want fresh at 90%%", obs)
		}
		if !obs.FreshReset.Equal(later) || !obs.AnyReset.Equal(later) {
			t.Fatalf("reset = %v/%v, want the binding weekly reset %v", obs.FreshReset, obs.AnyReset, later)
		}
	})

	t.Run("a missing or stale window is known but undetected", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[`+bucket("gemini-5h", 0.9, soon)+`]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Probe(t.Context())
		if obs := agy.Observation(time.Now()); !obs.Known || obs.Detected {
			t.Fatalf("missing weekly: Observation = %+v, want Known and not Detected", obs)
		}
		writeFakeAgyCLI(t, bin, `[`+bucket("gemini-5h", 0.9, soon)+`,`+bucket("gemini-weekly", 0.9, later)+`]`)
		agy.Probe(t.Context())
		if obs := agy.Observation(time.Now().Add(agy.stale + time.Second)); !obs.Known || obs.Detected {
			t.Fatalf("stale: Observation = %+v, want Known and not Detected", obs)
		}
	})
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestAgyObservationForFamilyIsIndependentPerFamily(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Config{RepoRoot: t.TempDir(), Usage: config.DefaultUsage()}
	soon, later := time.Now().Add(time.Hour).UTC().Truncate(time.Second), time.Now().Add(48*time.Hour).UTC().Truncate(time.Second)
	bucket := func(id string, remaining float64, reset time.Time) string {
		return `{"id":"` + id + `","remaining_fraction":` + strconv.FormatFloat(remaining, 'f', -1, 64) + `,"reset_time":"` + reset.Format(time.RFC3339) + `"}`
	}

	t.Run("claude windows alone leave gemini unobserved", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[`+bucket("3p-5h", 0.04, soon)+`,`+bucket("3p-weekly", 0.5, later)+`]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Probe(t.Context())
		if agy.ObservedFamily("gemini") || agy.Observed() || agy.Observation(time.Now()).Known {
			t.Fatal("gemini observed from 3p windows only")
		}
		if !agy.ObservedFamily("claude") {
			t.Fatal("claude not observed after reading 3p windows")
		}
		obs := agy.ObservationForFamily("claude", time.Now())
		if !obs.Detected || !obs.Fresh || obs.FreshPct < 95.9 || obs.FreshPct > 96.1 || !obs.FreshReset.Equal(soon) {
			t.Fatalf("claude observation = %+v, want fresh at 96%% resetting %v", obs, soon)
		}
	})

	t.Run("a missing 3p window leaves claude undetected without touching gemini", func(t *testing.T) {
		writeFakeAgyCLI(t, bin, `[`+bucket("gemini-5h", 0.7, soon)+`,`+bucket("gemini-weekly", 0.7, later)+`,`+bucket("3p-5h", 0.5, soon)+`]`)
		agy := NewAgyUsage(cfg, nil)
		agy.Probe(t.Context())
		if obs := agy.ObservationForFamily("claude", time.Now()); !obs.Known || obs.Detected {
			t.Fatalf("claude = %+v, want Known and not Detected", obs)
		}
		if obs := agy.Observation(time.Now()); !obs.Detected || obs.FreshPct < 29.9 || obs.FreshPct > 30.1 {
			t.Fatalf("gemini = %+v, want fresh at 30%%", obs)
		}
	})
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestAgyObservationLatchesFamilyAcrossPartialProbes(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Config{RepoRoot: t.TempDir(), Usage: config.DefaultUsage()}
	soon, later := time.Now().Add(time.Hour).UTC().Truncate(time.Second), time.Now().Add(48*time.Hour).UTC().Truncate(time.Second)
	bucket := func(id string, remaining float64, reset time.Time) string {
		return `{"id":"` + id + `","remaining_fraction":` + strconv.FormatFloat(remaining, 'f', -1, 64) + `,"reset_time":"` + reset.Format(time.RFC3339) + `"}`
	}
	gemini := bucket("gemini-5h", 0.7, soon) + `,` + bucket("gemini-weekly", 0.7, later)
	claude := bucket("3p-5h", 0.5, soon) + `,` + bucket("3p-weekly", 0.5, later)

	for _, tc := range []struct{ name, family, full, partial string }{
		{"claude stays observed after a gemini-only probe", "claude", gemini + `,` + claude, gemini},
		{"gemini stays observed after a claude-only probe", "gemini", gemini + `,` + claude, claude},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeAgyCLI(t, bin, `[`+tc.full+`]`)
			agy := NewAgyUsage(cfg, nil)
			agy.Probe(t.Context())
			if !agy.ObservedFamily(tc.family) {
				t.Fatalf("%s not observed after a full probe", tc.family)
			}
			writeFakeAgyCLI(t, bin, `[`+tc.partial+`]`)
			agy.Probe(t.Context())
			if !agy.ObservedFamily(tc.family) {
				t.Fatalf("%s unobserved after a partial probe omitting it", tc.family)
			}
			if obs := agy.ObservationForFamily(tc.family, time.Now()); !obs.Known || obs.Detected {
				t.Fatalf("%s = %+v, want Known and not Detected", tc.family, obs)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Dual-family Agy subscription quota throttling and forced handoff
func TestAgyHarnessPublishesBothFamiliesWithoutMixedCache(t *testing.T) {
	root, home, bin := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var buckets []string
	for _, id := range []string{"gemini-5h", "gemini-weekly", "3p-5h", "3p-weekly"} {
		buckets = append(buckets, `{"id":"`+id+`","remaining_fraction":0.5,"reset_time":"`+future+`"}`)
	}
	writeFakeAgyCLI(t, bin, "["+strings.Join(buckets, ",")+"]")
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{RepoRoot: root, Usage: config.DefaultUsage(), Worker: config.Worker{Harnesses: []string{config.WorkerHarnessAgy}}}
	cfg.Antigravity.PublishMixedCache = false
	if !NewAgyUsage(cfg, nil).Probe(t.Context()) {
		t.Fatal("probe was not readable")
	}
	snapshot, err := usage.ReadSnapshot(filepath.Dir(layout.UsageSnapshotPath), time.Now())
	if err != nil || snapshot.Antigravity == nil || len(snapshot.Antigravity.Buckets) != int(usage.AgyBucketCount) {
		t.Fatalf("agy harness cache extension = %+v, read error = %v", snapshot.Antigravity, err)
	}
}
