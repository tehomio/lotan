package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// ReleaseRepo is the GitHub repository lotan releases are published to.
const ReleaseRepo = "tehomio/lotan"

// ReleaseHost is the host ReleaseRepo lives on. It is pinned into the --repo
// value gh receives ([HOST/]OWNER/REPO) so a GH_HOST in the environment cannot
// redirect the updater to another host.
const ReleaseHost = "github.com"

// ghRepo is the host-pinned --repo value passed to every gh call.
const ghRepo = ReleaseHost + "/" + ReleaseRepo

// TagPrefix is the release tag prefix: lotan releases are tagged v<version>.
const TagPrefix = "v"

const ghBin = "gh"

// maxSidecar bounds the checksum sidecar we are willing to read.
const maxSidecar = 4096

// goos and goarch are test seams for the platform the asset is chosen for.
var goos, goarch = runtime.GOOS, runtime.GOARCH

// Installed executable names: lotan and the lotan-server hub, the pair a
// v<version> release publishes.
const (
	Binary       = "lotan"
	ServerBinary = "lotan-server"
)

func assetName(binary, version string) string {
	return fmt.Sprintf("%s-%s-%s-%s", binary, version, goos, goarch)
}

// AssetName is the lotan release asset published for version on this
// platform (a v<version> release).
func AssetName(version string) string { return assetName(Binary, version) }

// ServerAssetName is the lotan-server release asset published for version
// on this platform (a v<version> release).
func ServerAssetName(version string) string { return assetName(ServerBinary, version) }

// ResolvedRelease is a release the updater chose: its exact tag
// (v<version>) and the version parsed from it.
type ResolvedRelease struct {
	Tag     string
	Version Version
}

// parseTag returns the version a release tag names, for a v<version> tag;
// false for any other tag.
func parseTag(tag string) (Version, bool) {
	rest, ok := strings.CutPrefix(tag, TagPrefix)
	if !ok {
		return Version{}, false
	}
	v, err := ParseVersion(rest)
	return v, err == nil
}

// Release is one published GitHub release.
type Release struct {
	Tag               string
	Draft, Prerelease bool
}

// ListReleases lists the repository's non-draft releases through gh.
func ListReleases(r process.Runner) ([]Release, error) {
	res, err := r.Run([]string{ghBin,
		"release", "list", "--repo", ghRepo, "--exclude-drafts", "--limit", "1000",
		"--json", "tagName,isDraft,isPrerelease"}, process.Options{})
	if err != nil {
		return nil, fmt.Errorf("list releases: %w", err)
	}
	var raw []struct {
		TagName      string `json:"tagName"`
		IsDraft      bool   `json:"isDraft"`
		IsPrerelease bool   `json:"isPrerelease"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &raw); err != nil {
		return nil, fmt.Errorf("list releases: decode gh output: %w", err)
	}
	out := make([]Release, 0, len(raw))
	for _, x := range raw {
		out = append(out, Release{Tag: x.TagName, Draft: x.IsDraft, Prerelease: x.IsPrerelease})
	}
	return out, nil
}

// Newest returns the highest stable release version, if any. It is
// NewestIn on ChannelStable.
func Newest(releases []Release) (Version, bool) {
	return NewestIn(releases, ChannelStable)
}

// NewestIn returns the highest release version visible on ch; it is
// NewestReleaseIn's version.
func NewestIn(releases []Release, ch Channel) (Version, bool) {
	rel, ok := NewestReleaseIn(releases, ch)
	return rel.Version, ok
}

// NewestReleaseIn returns the highest release visible on ch among the
// v<version> tags, compared by version. Stable releases (non-draft,
// non-prerelease, no suffix) count on every channel; nightly-shaped GitHub
// prereleases count only on ChannelNightly. Any other prerelease, or a
// nightly-shaped version not flagged prerelease, is skipped. A ch other than
// ChannelNightly behaves as ChannelStable.
func NewestReleaseIn(releases []Release, ch Channel) (ResolvedRelease, bool) {
	var best ResolvedRelease
	found := false
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		v, ok := parseTag(rel.Tag)
		if !ok || !visibleOn(rel, v, ch) {
			continue
		}
		cand := ResolvedRelease{Tag: rel.Tag, Version: v}
		if !found || Compare(v, best.Version) > 0 {
			best, found = cand, true
		}
	}
	return best, found
}

// visibleOn reports whether rel (parsed as v) counts on channel ch.
func visibleOn(rel Release, v Version, ch Channel) bool {
	stable := !rel.Prerelease && !v.Prerelease()
	nightly := ch == ChannelNightly && rel.Prerelease && IsNightly(v)
	return stable || nightly
}

// download fetches rel's CLI asset, its server asset and their sidecars into
// dir in one gh call (gh fails only when no pattern matches): lotan and
// lotan-server for a v<version> tag. It returns the CLI candidate path and the server
// candidate path, "" when the release carries no server asset.
func download(r process.Runner, rel ResolvedRelease, dir string) (candidate, server string, err error) {
	version := rel.Version.String()
	name, srv := assetName(Binary, version), assetName(ServerBinary, version)
	_, err = r.Run([]string{ghBin, "release", "download", rel.Tag, "--repo", ghRepo,
		"--pattern", name, "--pattern", name + ".sha256",
		"--pattern", srv, "--pattern", srv + ".sha256", "--dir", dir},
		process.Options{Timeout: 10 * time.Minute})
	if err != nil {
		return "", "", fmt.Errorf("download %s %s: %w", Binary, version, err)
	}
	present := func(n string) (bool, error) {
		fi, err := os.Lstat(filepath.Join(dir, n))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil || !fi.Mode().IsRegular() {
			return false, fmt.Errorf("download %s %s: %s is not a regular file", Binary, version, n)
		}
		return true, nil
	}
	for _, n := range []string{name, name + ".sha256"} {
		ok, err := present(n)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return "", "", fmt.Errorf("download %s %s: %s is missing or not a regular file", Binary, version, n)
		}
	}
	hasSrv, err := present(srv)
	if err != nil {
		return "", "", err
	}
	hasSidecar, err := present(srv + ".sha256")
	if err != nil {
		return "", "", err
	}
	switch {
	case hasSrv && hasSidecar:
		server = filepath.Join(dir, srv)
	case hasSrv || hasSidecar:
		return "", "", fmt.Errorf("download %s %s: %s and its .sha256 sidecar are not both published", Binary, version, srv)
	}
	return filepath.Join(dir, name), server, nil
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// parseSidecar reads a sha256sum-format sidecar naming assetName and returns
// its lowercase hex digest, refusing anything but exactly one well-formed line.
func parseSidecar(sidecar, assetName string) (string, error) {
	base := filepath.Base(sidecar)
	malformed := fmt.Errorf("malformed checksum sidecar %s", base)
	f, err := os.Open(sidecar)
	if err != nil {
		return "", fmt.Errorf("read checksum sidecar %s: %w", base, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSidecar+1))
	_ = f.Close()
	if err != nil {
		return "", fmt.Errorf("read checksum sidecar %s: %w", base, err)
	}
	if len(data) > maxSidecar {
		return "", malformed
	}
	text := strings.TrimRight(string(data), "\n")
	if strings.Contains(text, "\n") {
		return "", malformed
	}
	fields := strings.Fields(text)
	if len(fields) != 2 || (fields[1] != assetName && fields[1] != "*"+assetName) || !sha256RE.MatchString(fields[0]) {
		return "", malformed
	}
	return fields[0], nil
}

// VerifyChecksum checks the downloaded asset candidate, named assetName,
// against its sha256sum-format sidecar; it is the check Apply runs before it
// executes or installs anything, for callers that install a release themselves.
func VerifyChecksum(candidate, sidecar, assetName string) error {
	return verifyChecksum(candidate, sidecar, assetName)
}

// verifyChecksum checks candidate against the sha256sum-format sidecar.
// Transport integrity only: the sidecar proves the bytes match what was
// uploaded, not who uploaded them.
func verifyChecksum(candidate, sidecar, assetName string) error {
	want, err := parseSidecar(sidecar, assetName)
	if err != nil {
		return err
	}
	c, err := os.Open(candidate)
	if err != nil {
		return fmt.Errorf("read %s: %w", assetName, err)
	}
	defer func() { _ = c.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, c); err != nil {
		return fmt.Errorf("read %s: %w", assetName, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != want {
		return fmt.Errorf("checksum mismatch for %s: sidecar %s, downloaded %s", assetName, want, got)
	}
	return nil
}
