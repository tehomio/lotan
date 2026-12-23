package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
)

// danglingPi points PI_CODING_AGENT_DIR below a dangling symlink, so the pi
// harness directory cannot be resolved while the home directory still can.
func danglingPi(t *testing.T) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "pi-link")
	if err := os.Symlink(filepath.Join(tmp, "nowhere"), link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(link, "agent"))
}

func assertNoHarnessAssets(t *testing.T, p verifyPayload) {
	t.Helper()
	for _, a := range p.Assets {
		if strings.Contains(a.Path, ".lotan/harness/") {
			t.Errorf("harness asset %s at repo scope", a.Path)
		}
	}
	if p.Harness == nil || len(p.Harness) != 0 {
		t.Errorf("harness = %#v, want empty non-nil", p.Harness)
	}
}

func repoVerifyWithNote(t *testing.T, repo string) {
	t.Helper()
	code, out, errs := runCapture(t, "--repo", repo, "verify")
	if code != exitOK {
		t.Fatalf("verify exit %d %q %q", code, out, errs)
	}
	if n := strings.Count(out, verifyNote); n != 1 {
		t.Fatalf("verify note count %d in %q", n, out)
	}
	if strings.Contains(out, ".lotan/harness/") {
		t.Fatalf("harness row in %q", out)
	}
	code, p := runVerifyJSON(t, repo, false)
	if code != exitOK {
		t.Fatalf("verify --json exit %d", code)
	}
	assertNoHarnessAssets(t, p)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify judges harness assets at their destination
func TestVerifyRepoScopeWithDeletedHarnessBundleExitsZeroWithNote(t *testing.T) {
	repo, _ := initBare(t)
	pi := repoPiDir(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	_ = os.Remove(filepath.Join(pi, "extensions", "lotan", "index.js"))
	repoVerifyWithNote(t, repo)
}

func TestVerifyRepoScopeWithUnresolvableHarnessDirExitsZeroWithNote(t *testing.T) {
	repo, _ := initBare(t)
	repoPiDir(t)
	initSeams(t, false, initFailReader{t})
	if code, _, errs := runCapture(t, initArgv(repo, false, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	danglingPi(t)
	repoVerifyWithNote(t, repo)
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#verify judges harness assets at their destination
func TestVerifyUserScopeWithDeletedHarnessBundleFails(t *testing.T) {
	repo, dest := harnessSetup(t)
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	if err := os.Remove(filepath.Join(dest, "index.js")); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCapture(t, "--repo", repo, "verify", "--user")
	if code != exitDrift || strings.Count(out, verifyNote) != 0 {
		t.Fatalf("exit %d out %q", code, out)
	}
	_, p := runVerifyJSON(t, repo, true)
	found := false
	for _, a := range p.Assets {
		if a.Path == harnessRoot+"/index.js" {
			found = a.State == "missing"
		}
	}
	if !found {
		t.Fatalf("bundle not reported missing: %+v", p.Assets)
	}
}

func TestVerifyUserScopeWithUnresolvableHarnessDirReportsNotResolved(t *testing.T) {
	repo, _ := harnessSetup(t)
	if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
		t.Fatalf("init %d %q", code, errs)
	}
	danglingPi(t)
	code, p := runVerifyJSON(t, repo, true)
	if code != exitDrift {
		t.Fatalf("exit %d", code)
	}
	found := false
	for _, a := range p.Assets {
		if a.Path == harnessRoot+"/index.js" {
			found = a.State == "missing" && a.Detail == "harness directory not resolved"
		}
	}
	if !found {
		t.Fatalf("not-resolved row absent: %+v", p.Assets)
	}
}

func TestVerifyUserScopeNeverInstalledDespitePresentHarnessAsset(t *testing.T) {
	repo, dest := harnessSetup(t)
	es, err := payload.Entries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.Path == harnessRoot+"/index.js" {
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dest, "index.js"), e.Content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	code, out, errs := runCapture(t, "--repo", repo, "verify", "--user")
	if code != exitDrift {
		t.Fatalf("exit %d %q", code, errs)
	}
	if !strings.Contains(out, "this scope may never have been installed") {
		t.Fatalf("no never-installed note in %q", out)
	}
}

// plantLegacyTelemetry installs the genuine legacy bundle, optionally with a
// one-byte mutation, at the pi directory's retired extension path.
func plantLegacyTelemetry(t *testing.T, pi string, mutate bool) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "internal", "install", "testdata", "legacy-tevel-telemetry-index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if mutate {
		body = append(body, '\n')
	}
	dir := filepath.Join(pi, "extensions", "tevel-telemetry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.js"), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func snapshotTouches(names []string) []string {
	var hits []string
	for _, n := range names {
		if n == "usage.json" {
			hits = append(hits, n)
		}
	}
	return hits
}

// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan replaces the user telemetry extension
func TestVerifyUserScopeReportsLegacyTelemetryWithoutReadingUsageSnapshot(t *testing.T) {
	const sentinel = "usage-snapshot-sentinel-7f3a"
	cases := map[string]struct {
		mutate bool
		remedy string
	}{
		"approved legacy bytes": {false, "approved legacy bundle; recoverable retirement required"},
		"one-byte mutation":     {true, "legacy conflict; stopped-session manual backup or relocation required"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			repo, dest := harnessSetup(t)
			pi := filepath.Dir(filepath.Dir(dest))
			home := os.Getenv("HOME")
			if code, _, errs := runCapture(t, initArgv(repo, true, nil, "--yes")...); code != exitOK {
				t.Fatalf("init %d %q", code, errs)
			}
			plantLegacyTelemetry(t, pi, c.mutate)
			shachar := filepath.Join(home, ".lotan")
			if err := os.MkdirAll(shachar, 0o700); err != nil {
				t.Fatal(err)
			}
			usage := filepath.Join(shachar, "usage.json")
			if err := os.WriteFile(usage, []byte(`{"version":1,"decoy":"`+sentinel+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			drain := watchUsageOpens(t, shachar)

			code, out, errs := runCapture(t, "--repo", repo, "verify", "--user")
			if code != exitDrift {
				t.Fatalf("exit %d, want %d: %q %q", code, exitDrift, out, errs)
			}
			want := "modified    .lotan/harness/pi/extensions/tevel-telemetry (" + c.remedy + ")"
			if !strings.Contains(out, want) {
				t.Fatalf("remedy line %q absent from %q", want, out)
			}
			for _, r := range out + errs {
				if r < ' ' && r != '\n' || r == 0x7f {
					t.Fatalf("unscrubbed control %U in %q", r, out)
				}
			}
			code, p := runVerifyJSON(t, repo, true)
			if code != exitDrift {
				t.Fatalf("json exit %d", code)
			}
			if strings.Contains(out+errs, sentinel) {
				t.Fatalf("usage snapshot content reached the report: %q", out)
			}
			if drain != nil {
				// The scope root is the snapshot directory, so verify legitimately
				// opens its sibling assets; only the snapshot itself is off limits.
				if seen := snapshotTouches(drain()); len(seen) != 0 {
					t.Fatalf("verify touched the usage snapshot %d times", len(seen))
				}
				if _, err := os.ReadFile(usage); err != nil {
					t.Fatal(err)
				}
				if seen := snapshotTouches(drain()); len(seen) == 0 {
					t.Fatal("watcher did not observe a read of the snapshot: the check is vacuous")
				}
			}
			found := false
			for _, a := range p.Assets {
				found = found || (a.Path == ".lotan/harness/pi/extensions/tevel-telemetry" && a.State == "modified" && a.Detail == c.remedy)
			}
			if !found {
				t.Fatalf("legacy row absent: %+v", p.Assets)
			}
		})
	}
}
