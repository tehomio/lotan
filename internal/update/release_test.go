package update

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/process"
)

// scriptRunner answers gh argv itself and delegates everything else to
// process.Default, so the probe really executes the candidate.
type scriptRunner struct {
	releases string // JSON for "release list"
	listErr  error
	asset    string // candidate bytes
	// server is the lotan-server asset's bytes; "" publishes none.
	server        string
	serverSidecar func(name, sum string) string
	sidecar       func(name, sum string) string
	symlink       bool  // make the downloaded asset a symlink
	dlErr         error // gh release download fails
	childErr      error // running the swapped binary's --assets-only child fails
	calls         [][]string
}

func (s *scriptRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	s.calls = append(s.calls, append([]string(nil), argv...))
	if argv[0] != "gh" {
		if s.childErr != nil && strings.Contains(strings.Join(argv, " "), "--assets-only") {
			return process.CommandResult{}, s.childErr
		}
		return process.Default.Run(argv, opts)
	}
	switch argv[2] {
	case "list":
		if s.listErr != nil {
			return process.CommandResult{}, s.listErr
		}
		return process.CommandResult{Stdout: s.releases}, nil
	case "download":
		if s.dlErr != nil {
			return process.CommandResult{}, s.dlErr
		}
		var dir string
		var pats []string
		for i, a := range argv {
			if a == "--dir" {
				dir = argv[i+1]
			}
			if a == "--pattern" {
				pats = append(pats, argv[i+1])
			}
		}
		name := pats[0]
		path := filepath.Join(dir, name)
		if s.symlink {
			outside := filepath.Join(dir, "..", "outside-"+filepath.Base(dir))
			_ = os.WriteFile(outside, []byte(s.asset), 0o755)
			_ = os.Symlink(outside, path)
		} else {
			_ = os.WriteFile(path, []byte(s.asset), 0o644)
		}
		sum := sha(s.asset)
		text := sum + "  " + name + "\n"
		if s.sidecar != nil {
			text = s.sidecar(name, sum)
		}
		_ = os.WriteFile(path+".sha256", []byte(text), 0o644)
		if s.server != "" && len(pats) > 2 {
			srv := pats[2]
			_ = os.WriteFile(filepath.Join(dir, srv), []byte(s.server), 0o644)
			text := sha(s.server) + "  " + srv + "\n"
			if s.serverSidecar != nil {
				text = s.serverSidecar(srv, sha(s.server))
			}
			_ = os.WriteFile(filepath.Join(dir, srv+".sha256"), []byte(text), 0o644)
		}
		return process.CommandResult{}, nil
	}
	return process.CommandResult{}, errors.New("unexpected gh call")
}

func (s *scriptRunner) count(sub string) int {
	n := 0
	for _, c := range s.calls {
		if strings.Contains(strings.Join(c, " "), sub) {
			n++
		}
	}
	return n
}

func TestListReleasesArgvAndDecode(t *testing.T) {
	s := &scriptRunner{releases: `[{"tagName":"v1.0.0","isDraft":false,"isPrerelease":true}]`}
	rels, err := ListReleases(s)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"gh", "release", "list", "--repo", "github.com/tehomio/lotan", "--exclude-drafts", "--limit", "1000",
		"--json", "tagName,isDraft,isPrerelease"}
	if !reflect.DeepEqual(s.calls[0], want) {
		t.Fatalf("argv = %v", s.calls[0])
	}
	if len(rels) != 1 || rels[0] != (Release{Tag: "v1.0.0", Prerelease: true}) {
		t.Fatalf("rels = %+v", rels)
	}
	if _, err := ListReleases(&scriptRunner{listErr: errors.New("boom")}); err == nil {
		t.Error("want gh failure error")
	}
	if _, err := ListReleases(&scriptRunner{releases: "{nope"}); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("err = %v", err)
	}
}

func TestDownloadArgvPinsHost(t *testing.T) {
	pinLinux(t)
	s := &scriptRunner{asset: "x"}
	dir := t.TempDir()
	if _, _, err := download(s, lotanRelease(t, "1.3.0"), dir); err != nil {
		t.Fatal(err)
	}
	name, srv := AssetName("1.3.0"), ServerAssetName("1.3.0")
	want := []string{"gh", "release", "download", "v1.3.0", "--repo", "github.com/tehomio/lotan",
		"--pattern", name, "--pattern", name + ".sha256", "--pattern", srv, "--pattern", srv + ".sha256", "--dir", dir}
	if !reflect.DeepEqual(s.calls[0], want) {
		t.Fatalf("argv = %v", s.calls[0])
	}
}

func TestParseSidecarAcceptsTextAndBinaryMode(t *testing.T) {
	sum := sha("payload")
	for name, line := range map[string]string{
		"text":   sum + "  asset\n",
		"binary": sum + " *asset\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "asset.sha256")
			if err := os.WriteFile(p, []byte(line), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := parseSidecar(p, "asset")
			if err != nil || got != sum {
				t.Fatalf("parseSidecar = %q, %v; want %q", got, err, sum)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Canonical `lotan` binary and `vX.Y.Z` self-updater
func TestNewest(t *testing.T) {
	rels := []Release{
		{Tag: "v1.9.0"}, {Tag: "v1.10.0"}, {Tag: "v99.0.0", Draft: true},
		{Tag: "v98.0.0", Prerelease: true}, {Tag: "v97.0.0-rc.1"},
		{Tag: "tevel/9.9.9"}, {Tag: "shachar/9.9.9"}, {Tag: "lotan-9.9.9"}, {Tag: "vjunk"},
	}
	v, ok := Newest(rels)
	if !ok || v.String() != "1.10.0" {
		t.Fatalf("Newest = %v, %v", v, ok)
	}
	rev := []Release{
		{Tag: "vjunk"}, {Tag: "lotan-9.9.9"}, {Tag: "shachar/9.9.9"}, {Tag: "tevel/9.9.9"}, {Tag: "v97.0.0-rc.1"},
		{Tag: "v98.0.0", Prerelease: true}, {Tag: "v99.0.0", Draft: true},
		{Tag: "v1.10.0"}, {Tag: "v1.9.0"},
	}
	if v, ok := Newest(rev); !ok || v.String() != "1.10.0" {
		t.Fatalf("Newest(reversed) = %v, %v", v, ok)
	}
	if _, ok := Newest(rels[2:]); ok {
		t.Error("want none")
	}
	if _, ok := Newest(nil); ok {
		t.Error("want none")
	}
}

func TestNewestIn(t *testing.T) {
	const n1 = "v0.4.1-nightly.20261009031500.abc1234"
	const n2 = "v0.4.1-nightly.20261010031500.def5678"
	rels := []Release{
		{Tag: "v0.4.0"},
		{Tag: n1, Prerelease: true},
		{Tag: n2, Prerelease: true},
		{Tag: "v0.5.0-rc.1", Prerelease: true},
		{Tag: "v0.6.0-nightly.20261011031500.aaaaaaa", Draft: true, Prerelease: true},
		{Tag: "v0.7.0-nightly.20261012031500.bbbbbbb"},
		{Tag: "hostdns-abc1234"},
		{Tag: "vgarbage"},
	}
	check := func(label string, rs []Release, ch Channel, want string) {
		t.Helper()
		got, ok := NewestIn(rs, ch)
		if !ok || got.String() != want {
			t.Errorf("%s: NewestIn(%q) = %v, %v; want %s", label, ch, got, ok, want)
		}
		if ch != ChannelNightly && got.Prerelease() {
			t.Errorf("%s: %q channel returned prerelease %v", label, ch, got)
		}
	}
	rev := func(rs []Release) []Release {
		out := make([]Release, len(rs))
		for i, r := range rs {
			out[len(rs)-1-i] = r
		}
		return out
	}
	run := func(label string, rs []Release, stable, nightly string) {
		check(label, rs, ChannelStable, stable)
		check(label, rs, ChannelNightly, nightly)
		check(label, rs, "", stable)
	}
	nn := strings.TrimPrefix(n2, TagPrefix)
	run("mixed", rels, "0.4.0", nn)
	run("mixed reversed", rev(rels), "0.4.0", nn)
	with := append(append([]Release(nil), rels...), Release{Tag: "v0.4.1"})
	run("with stable", with, "0.4.1", "0.4.1")
	run("with stable reversed", rev(with), "0.4.1", "0.4.1")
}

func TestNewestInIgnoresRCReleases(t *testing.T) {
	const nightly = "v0.19.1-nightly.20261223010203.abc1234"
	rcOnly := []Release{
		{Tag: "v0.19.1-rc.1.deadbee", Prerelease: true},
		{Tag: "v0.20.0-rc.2.cafebab", Prerelease: true},
		{Tag: "v9.0.0-rc.1.1234567", Prerelease: false},
	}
	for _, ch := range []Channel{ChannelStable, ChannelNightly, ""} {
		if got, ok := NewestIn(rcOnly, ch); ok {
			t.Errorf("NewestIn(rcOnly, %q) = %v, true; want none", ch, got)
		}
	}

	mixed := append([]Release{
		{Tag: "v0.19.0"},
		{Tag: nightly, Prerelease: true},
	}, rcOnly...)
	if got, ok := NewestIn(mixed, ChannelStable); !ok || got.String() != "0.19.0" {
		t.Errorf("NewestIn(mixed, stable) = %v, %v; want 0.19.0", got, ok)
	}
	wantNightly := strings.TrimPrefix(nightly, TagPrefix)
	if got, ok := NewestIn(mixed, ChannelNightly); !ok || got.String() != wantNightly {
		t.Errorf("NewestIn(mixed, nightly) = %v, %v; want %s", got, ok, wantNightly)
	}
}

func lotanRelease(t *testing.T, version string) ResolvedRelease {
	t.Helper()
	v, err := ParseVersion(version)
	if err != nil {
		t.Fatal(err)
	}
	return ResolvedRelease{Tag: TagPrefix + version, Version: v}
}
