package update

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/process"
)

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func pinLinux(t *testing.T) {
	t.Helper()
	pg, pa := goos, goarch
	goos, goarch = "linux", "amd64"
	t.Cleanup(func() { goos, goarch = pg, pa })
}

const oldExe = "#!/bin/sh\necho 1.2.0\n"

func newExe(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "lotan")
	if err := os.WriteFile(exe, []byte(oldExe), 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(exe, 0o751); err != nil {
		t.Fatal(err)
	}
	return exe
}

func script(v string, marker string) string {
	s := "#!/bin/sh\n"
	if marker != "" {
		s += "touch " + marker + "\n"
	}
	return s + "echo " + v + "\n"
}

func releasesJSON(tags ...string) string {
	var parts []string
	for _, tg := range tags {
		parts = append(parts, `{"tagName":"v`+tg+`","isDraft":false,"isPrerelease":false}`)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func assertUnchanged(t *testing.T, exe string) {
	t.Helper()
	b, err := os.ReadFile(exe)
	if err != nil || string(b) != oldExe {
		t.Fatalf("exe changed: %q %v", b, err)
	}
	assertNoStage(t, exe)
}

func assertNoStage(t *testing.T, exe string) {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Dir(exe))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".lotan-update-") {
			t.Fatalf("stage dir left: %s", e.Name())
		}
	}
}

func TestApplyNoNewer(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.2.0")}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err != nil || res.Swapped || res.To != "1.2.0" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download") != 0 {
		t.Error("downloaded")
	}
	assertUnchanged(t, exe)
}

func TestApplyNeverDowngrades(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.3.0")}
	res, err := Apply(Request{Current: "1.4.0", Exe: exe, Runner: s})
	if err != nil || res.Swapped || res.To != "1.4.0" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download") != 0 {
		t.Error("downloaded")
	}
	assertUnchanged(t, exe)
}

func TestApplyProbeNonZeroExit(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: "#!/bin/sh\necho 1.3.0\nexit 3\n"}
	_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err == nil || !strings.Contains(err.Error(), "does not report version") || !strings.Contains(err.Error(), "exit 3") {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
}

func TestApplyDownloadFailure(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.3.0"), dlErr: errors.New("gh down")}
	_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err == nil || !strings.Contains(err.Error(), "gh down") {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
}

func TestApplyChildCannotRun(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script("1.3.0", "")
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: cand, childErr: errors.New("exec boom")}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Targets: []install.Target{{Scope: install.ScopeRepo, Root: "/r"}}, Runner: s})
	if err != nil || !res.Swapped || res.AssetsOK() || res.Assets[0].ExitCode != -1 || !strings.Contains(res.Assets[0].Stderr, "exec boom") {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != cand {
		t.Error("exe not swapped")
	}
}

func TestApplySwaps(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script("1.3.0", "")
	s := &scriptRunner{releases: releasesJSON("1.2.0", "1.3.0"), asset: cand}
	targets := []install.Target{{Scope: install.ScopeRepo, Root: "/r"}, {Scope: install.ScopeUser, Root: "/h"}}
	// children are "lotan update --assets-only" run against the new exe: they are
	// the candidate script itself, which just echoes the version.
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, RepoRoot: "/r", Targets: targets, JSON: true, Runner: s})
	if err != nil || !res.Swapped || res.From != "1.2.0" || res.To != "1.3.0" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	b, _ := os.ReadFile(exe)
	if string(b) != cand {
		t.Errorf("exe = %q", b)
	}
	fi, _ := os.Stat(exe)
	if fi.Mode().Perm() != 0o751 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
	assertNoStage(t, exe)
	if len(res.Assets) != 2 || !res.AssetsOK() {
		t.Fatalf("assets = %+v", res.Assets)
	}
	for i, tg := range targets {
		if !reflect.DeepEqual(res.Assets[i].Argv, AssetsArgv(exe, "/r", tg, true)) {
			t.Errorf("argv %d = %v", i, res.Assets[i].Argv)
		}
	}
	// This release publishes no lotan-server: lotan is installed alone.
	if res.Server != "" {
		t.Errorf("server = %q, want none installed", res.Server)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), ServerBinary)); !os.IsNotExist(err) {
		t.Errorf("a lotan-server appeared beside lotan: %v", err)
	}
}

func TestApplyInstallsTheServerBesideLotan(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand, srv := script("1.3.0", ""), script("1.3.0", "")+"# server\n"
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: cand, server: srv}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	want := filepath.Join(filepath.Dir(exe), ServerBinary)
	if err != nil || !res.Swapped || res.Server != want {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	for path, body := range map[string]string{exe: cand, want: srv} {
		b, _ := os.ReadFile(path)
		fi, _ := os.Stat(path)
		if string(b) != body || fi.Mode().Perm() != 0o751 {
			t.Errorf("%s = %q mode %v", path, b, fi.Mode().Perm())
		}
	}
	assertNoStage(t, exe)
}

func TestApplyServerChecksumMismatchReplacesNothing(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{
		releases: releasesJSON("1.3.0"), asset: script("1.3.0", ""), server: script("1.3.0", ""),
		serverSidecar: func(name, _ string) string { return sha("other") + "  " + name + "\n" },
	}
	_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch for "+ServerAssetName("1.3.0")) {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), ServerBinary)); !os.IsNotExist(err) {
		t.Errorf("a lotan-server was installed: %v", err)
	}
}

// Decision A2: a running prerelease updates only to a newer STABLE release
// on the stable (default) channel, never to a (higher) prerelease.
func TestApplyPrereleaseUpdatesToStableOnly(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script("1.0.0", "")
	s := &scriptRunner{asset: cand, releases: `[` +
		`{"tagName":"v1.0.0-rc.2","isDraft":false,"isPrerelease":true},` +
		`{"tagName":"v1.0.0","isDraft":false,"isPrerelease":false}]`}
	res, err := Apply(Request{Current: "1.0.0-rc.1", Exe: exe, Runner: s})
	if err != nil || !res.Swapped || res.From != "1.0.0-rc.1" || res.To != "1.0.0" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("v1.0.0-rc.2") != 0 || s.count("release download v1.0.0 ") != 1 {
		t.Errorf("calls = %v", s.calls)
	}
	if b, _ := os.ReadFile(exe); string(b) != cand {
		t.Errorf("exe = %q", b)
	}
}

// A running nightly on the stable channel stays until a newer stable ships.
func TestApplyStableChannelRunningNightly(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cur := "0.4.1-nightly.20261010031500.def5678"
	stable := func(v string) string {
		return `{"tagName":"v` + v + `","isDraft":false,"isPrerelease":false}`
	}
	s := &scriptRunner{releases: `[` + stable("0.4.0") + `]`}
	res, err := Apply(Request{Current: cur, Exe: exe, Runner: s, Channel: ChannelStable})
	if err != nil || res.Swapped || res.To != cur {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	assertUnchanged(t, exe)
	cand := script("0.4.1", "")
	s = &scriptRunner{asset: cand, releases: `[` + stable("0.4.0") + `,` + stable("0.4.1") + `]`}
	res, err = Apply(Request{Current: cur, Exe: exe, Runner: s, Channel: ChannelStable})
	if err != nil || !res.Swapped || res.To != "0.4.1" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != cand {
		t.Errorf("exe = %q", b)
	}
}

func TestApplyRejectsBadChecksums(t *testing.T) {
	pinLinux(t)
	cases := map[string]struct {
		sidecar func(name, sum string) string
		symlink bool
		want    string
	}{
		"mismatch":  {func(n, _ string) string { return sha("other") + "  " + n + "\n" }, false, "checksum mismatch"},
		"wrongname": {func(_, s string) string { return s + "  other\n" }, false, "malformed checksum sidecar"},
		"twolines":  {func(n, s string) string { return s + "  " + n + "\n" + s + "  " + n + "\n" }, false, "malformed"},
		"nonhex":    {func(n, _ string) string { return strings.Repeat("z", 64) + "  " + n + "\n" }, false, "malformed"},
		"oversized": {func(n, s string) string { return s + "  " + n + strings.Repeat(" ", 5000) + "\n" }, false, "malformed"},
		"symlink":   {nil, true, "not a regular file"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			exe := newExe(t)
			marker := filepath.Join(t.TempDir(), "ran")
			s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: script("1.3.0", marker), sidecar: c.sidecar, symlink: c.symlink}
			_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Error("candidate was executed")
			}
			if s.count("--version") != 0 {
				t.Error("probe ran")
			}
			assertUnchanged(t, exe)
		})
	}
}

func TestApplyProbeMismatch(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: script("1.2.9", "")}
	_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err == nil || !strings.Contains(err.Error(), "does not report version") {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
}

func TestApplyRefusals(t *testing.T) {
	s := &scriptRunner{}
	if _, err := Apply(Request{Current: "dev", Exe: "/x", Runner: s}); !errors.Is(err, ErrDevBuild) || len(s.calls) != 0 {
		t.Errorf("dev: %v, calls %d", err, len(s.calls))
	}
	pg, pa := goos, goarch
	goos, goarch = "darwin", "amd64"
	t.Cleanup(func() { goos, goarch = pg, pa })
	_, err := Apply(Request{Current: "1.2.0", Exe: "/x", Runner: s})
	if err == nil || !strings.Contains(err.Error(), "darwin/amd64") || len(s.calls) != 0 {
		t.Errorf("darwin: %v, calls %d", err, len(s.calls))
	}
}

func TestApplyUnsupportedPlatformMessage(t *testing.T) {
	s := &scriptRunner{}
	pg, pa := goos, goarch
	goos, goarch = "darwin", "arm64"
	t.Cleanup(func() { goos, goarch = pg, pa })
	_, err := Apply(Request{Current: "1.2.0", Exe: "/x", Runner: s})
	if err == nil || !strings.Contains(err.Error(), "self-update is not supported on darwin/arm64") || len(s.calls) != 0 {
		t.Errorf("darwin/arm64: %v, calls %d", err, len(s.calls))
	}
}

func TestApplyStagingFailure(t *testing.T) {
	pinLinux(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: script("1.3.0", "")}
	_, err := Apply(Request{Current: "1.2.0", Exe: filepath.Join(file, "lotan"), Runner: s})
	if err == nil || !strings.Contains(err.Error(), "cannot stage the new binary") {
		t.Fatalf("err = %v", err)
	}
	if s.count("release download") != 0 {
		t.Error("downloaded")
	}
}

func TestApplyChildFailureIsNotAnError(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	// The candidate answers --version but exits 1 for anything else.
	cand := "#!/bin/sh\n[ \"$1\" = --version ] && { echo 1.3.0; exit 0; }\necho nope >&2\nexit 1\n"
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: cand}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Targets: []install.Target{{Scope: install.ScopeRepo, Root: "/r"}}, Runner: s})
	if err != nil || !res.Swapped || res.AssetsOK() || res.Assets[0].ExitCode != 1 || !strings.Contains(res.Assets[0].Stderr, "nope") {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestAssetsArgv(t *testing.T) {
	user := install.Target{Scope: install.ScopeUser, Root: "/h"}
	if got := AssetsArgv("x", "R", user, false); !reflect.DeepEqual(got, []string{"x", "--repo", "R", "update", "--assets-only"}) {
		t.Errorf("plain = %v", got)
	}
	if got := AssetsArgv("x", "R", user, true); !reflect.DeepEqual(got, []string{"x", "--repo", "R", "--json", "update", "--assets-only"}) {
		t.Errorf("json = %v", got)
	}
	if got := AssetsArgv("x", "", user, false); !reflect.DeepEqual(got, []string{"x", "update", "--assets-only"}) {
		t.Errorf("no repo = %v", got)
	}
}

var _ process.Runner = (*scriptRunner)(nil)

const (
	nightlyV   = "0.4.1-nightly.20261010031500.def5678"
	nightlyRel = `[{"tagName":"v` + nightlyV + `","isDraft":false,"isPrerelease":true},` +
		`{"tagName":"v0.4.0","isDraft":false,"isPrerelease":false}]`
)

func TestApplyStableChannelIgnoresNightlies(t *testing.T) {
	for _, ch := range []Channel{ChannelStable, ""} {
		pinLinux(t)
		exe := newExe(t)
		s := &scriptRunner{releases: nightlyRel}
		res, err := Apply(Request{Current: "0.4.0", Exe: exe, Runner: s, Channel: ch})
		if err != nil || res.Swapped || res.To != "0.4.0" {
			t.Fatalf("channel %q: res = %+v, err = %v", ch, res, err)
		}
		if s.count("release download") != 0 {
			t.Errorf("channel %q: downloaded", ch)
		}
		assertUnchanged(t, exe)
	}
}

func TestApplyNightlyChannelSwaps(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script(nightlyV, "")
	s := &scriptRunner{releases: nightlyRel, asset: cand}
	res, err := Apply(Request{Current: "0.4.0", Exe: exe, Runner: s, Channel: ChannelNightly})
	if err != nil || !res.Swapped || res.To != nightlyV {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download v"+nightlyV+" ") != 1 || s.count("lotan-"+nightlyV+"-linux-amd64") == 0 {
		t.Errorf("calls = %v", s.calls)
	}
	if b, _ := os.ReadFile(exe); string(b) != cand {
		t.Errorf("exe = %q", b)
	}
}

func TestApplyNightlyChannelNeverDowngrades(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("0.4.0")}
	res, err := Apply(Request{Current: nightlyV, Exe: exe, Runner: s, Channel: ChannelNightly})
	if err != nil || res.Swapped || res.To != nightlyV {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download") != 0 {
		t.Error("downloaded")
	}
	assertUnchanged(t, exe)
}

// TestApplyInstallsLotanBesideAnotherNamedBinary: a binary not named lotan
// that takes a release downloads the lotan + lotan-server assets, verifies and
// probes them, installs the sibling lotan and lotan-server, and swaps exe
// itself so a reloading loop re-execs onto the new release.
func TestApplyInstallsLotanBesideAnotherNamedBinary(t *testing.T) {
	pinLinux(t)
	dir := t.TempDir()
	exe := filepath.Join(dir, "loop")
	if err := os.WriteFile(exe, []byte(oldExe), 0o751); err != nil {
		t.Fatal(err)
	}
	cand, srv := script("1.3.0", ""), script("1.3.0", "")+"# server\n"
	s := &scriptRunner{asset: cand, server: srv, releases: releasesJSON("1.2.1", "1.3.0")}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	lotan, lotanServer := filepath.Join(dir, Binary), filepath.Join(dir, ServerBinary)
	if err != nil || !res.Swapped || res.To != "1.3.0" || res.Server != lotanServer {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download v1.3.0") != 1 || s.count("--pattern lotan-1.3.0-linux-amd64") != 1 {
		t.Fatalf("download calls = %v", s.calls)
	}
	if want := []string{lotan}; !reflect.DeepEqual(res.Siblings, want) {
		t.Errorf("siblings = %v, want %v", res.Siblings, want)
	}
	for path, body := range map[string]string{exe: cand, lotan: cand, lotanServer: srv} {
		b, _ := os.ReadFile(path)
		fi, err := os.Stat(path)
		if err != nil || string(b) != body || fi.Mode().Perm() != 0o751 {
			t.Errorf("%s = %q (%v)", path, b, err)
		}
	}
	assertNoStage(t, exe)
}

// A lotan binary taking a v<version> release installs no siblings, and a
// probe failure of the lotan candidate installs nothing at all.
func TestApplyLotanBinaryAndRefusedCrossing(t *testing.T) {
	pinLinux(t)
	dir := t.TempDir()
	exe := filepath.Join(dir, Binary)
	if err := os.WriteFile(exe, []byte(oldExe), 0o751); err != nil {
		t.Fatal(err)
	}
	releases := `[{"tagName":"v1.3.0","isDraft":false,"isPrerelease":false}]`
	bad := &scriptRunner{asset: script("9.9.9", ""), server: script("1.3.0", ""), releases: releases}
	if _, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: bad}); err == nil || !strings.Contains(err.Error(), "lotan 1.3.0 does not report version") {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("a refused crossing installed something: %v", ents)
	}
	cand := script("1.3.0", "")
	s := &scriptRunner{asset: cand, server: script("1.3.0", ""), releases: releases}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s})
	if err != nil || !res.Swapped || len(res.Siblings) != 0 || res.Server != filepath.Join(dir, ServerBinary) {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if b, _ := os.ReadFile(exe); string(b) != cand {
		t.Errorf("exe = %q", b)
	}
}

// A pinned version installs exactly that release, not the newest one, and a
// version that was never published installs nothing.
func TestApplyPinnedVersion(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	cand := script("1.3.0", "")
	s := &scriptRunner{releases: releasesJSON("1.3.0", "1.4.0"), asset: cand}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s, Version: "1.3.0", SkipSnapshot: true})
	if err != nil || !res.Swapped || res.To != "1.3.0" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if s.count("release download v1.3.0 ") != 1 || s.count("v1.4.0") != 0 {
		t.Errorf("calls = %v", s.calls)
	}

	exe = newExe(t)
	s = &scriptRunner{releases: releasesJSON("1.3.0")}
	_, err = Apply(Request{Current: "1.2.0", Exe: exe, Runner: s, Version: "1.5.0"})
	if err == nil || !strings.Contains(err.Error(), "not a published release") {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, exe)
}

// A pinned version stays subject to hold.json: the version a rollback blocked
// is refused, a higher one is not.
func TestApplyPinnedVersionHonoursTheHold(t *testing.T) {
	pinLinux(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := WriteHold(RollbackHold{BlockedVersion: "1.3.0"}); err != nil {
		t.Fatal(err)
	}
	exe := newExe(t)
	s := &scriptRunner{releases: releasesJSON("1.3.0", "1.3.1"), asset: script("1.3.1", "")}
	_, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s, Version: "1.3.0"})
	if !errors.Is(err, ErrRollbackHold) {
		t.Fatalf("err = %v, want the rollback hold", err)
	}
	assertUnchanged(t, exe)
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s, Version: "1.3.1", SkipSnapshot: true})
	if err != nil || !res.Swapped || res.To != "1.3.1" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

// TestApplyUserScopeReconcileIgnoresTheCallerRepository pins that the
// post-swap `update --assets-only` child of a user-scope update (no RepoRoot)
// runs outside the caller's working directory and without repository
// selectors, so it can never resolve the caller's checkout.
func TestApplyUserScopeReconcileIgnoresTheCallerRepository(t *testing.T) {
	pinLinux(t)
	exe := newExe(t)
	consumer := t.TempDir()
	t.Chdir(consumer)
	t.Setenv("LOTAN_REPO", consumer)
	cand := "#!/bin/sh\ncase \"$*\" in *--assets-only*) pwd; echo \"repo=$LOTAN_REPO\";; esac\necho 1.3.0\n"
	s := &scriptRunner{releases: releasesJSON("1.3.0"), asset: cand}
	res, err := Apply(Request{Current: "1.2.0", Exe: exe, Targets: []install.Target{{Scope: install.ScopeUser, Root: "/h"}}, Runner: s})
	if err != nil || !res.Swapped || len(res.Assets) != 1 || !res.AssetsOK() {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	lines := strings.Split(strings.TrimSpace(res.Assets[0].Stdout), "\n")
	if len(lines) < 2 || lines[0] == consumer || lines[1] != "repo=" {
		t.Errorf("child ran in %q with %q; want an isolated cwd and no LOTAN_REPO (caller repo %q)", lines[0], lines[1:], consumer)
	}
}
