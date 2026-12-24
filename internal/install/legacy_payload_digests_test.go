package install

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var (
	stableReleaseTagRE = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)
	legacyCoreTreeRE   = regexp.MustCompile(`^\.lotan/(adapters/[^/]+\.toml|(adapters/templates|personas|schemas|scripts|skills|workflows)/)`)
	legacyCoreSkipRE   = regexp.MustCompile(`^\.lotan/(skills|workflows)/[^/]+/(evals|tests)/`)
)

type semverTag struct {
	name                string
	major, minor, patch int
}

// lastHomeRootRelease is the last stable release whose user install wrote the
// legacy home-root core (~/.lotan/{personas,skills,...}); from v0.22.0 on the
// user core lives in ~/.lotan/user-assets. legacy_payload_sha256.txt is frozen
// at this release, so later tags are not checked against it.
var lastHomeRootRelease = semverTag{name: "v0.21.0", major: 0, minor: 21, patch: 0}

func compareSemver(a, b semverTag) int {
	if c := cmp.Compare(a.major, b.major); c != 0 {
		return c
	}
	if c := cmp.Compare(a.minor, b.minor); c != 0 {
		return c
	}
	return cmp.Compare(a.patch, b.patch)
}

// stableReleaseTags returns the stable vX.Y.Z tags up to and including
// lastHomeRootRelease, oldest first.
func stableReleaseTags(tags []string) []string {
	var parsed []semverTag
	for _, raw := range tags {
		t := strings.TrimSpace(raw)
		m := stableReleaseTagRE.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		maj, err1 := strconv.Atoi(m[1])
		min, err2 := strconv.Atoi(m[2])
		pat, err3 := strconv.Atoi(m[3])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		tag := semverTag{name: t, major: maj, minor: min, patch: pat}
		if compareSemver(tag, lastHomeRootRelease) > 0 {
			continue
		}
		parsed = append(parsed, tag)
	}
	slices.SortFunc(parsed, compareSemver)
	out := make([]string, len(parsed))
	for i, p := range parsed {
		out[i] = p.name
	}
	return out
}

type missingLegacyDigest struct {
	path   string
	sha256 string
}

// missingReleaseDigests returns every legacy core file in tag whose SHA-256 is
// absent from digests.
func missingReleaseDigests(repoRoot, tag string, digests map[string]bool) ([]missingLegacyDigest, error) {
	out, err := exec.Command("git", "-C", repoRoot, "ls-tree", "-r", tag, "--", ".lotan").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree -r %s -- .lotan: %w", tag, err)
	}
	type treeEntry struct {
		oid  string
		path string
	}
	var entries []treeEntry
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if !legacyCoreTreeRE.MatchString(path) || legacyCoreSkipRE.MatchString(path) {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 || fields[1] != "blob" {
			continue
		}
		entries = append(entries, treeEntry{oid: fields[2], path: path})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("release tag %s has no legacy core files under .lotan/", tag)
	}

	var stdinBuf bytes.Buffer
	for _, e := range entries {
		stdinBuf.WriteString(e.oid)
		stdinBuf.WriteByte('\n')
	}
	cmd := exec.Command("git", "-C", repoRoot, "cat-file", "--batch")
	cmd.Stdin = &stdinBuf
	batchOut, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch for %s: %w", tag, err)
	}

	r := bufio.NewReader(bytes.NewReader(batchOut))
	var missing []missingLegacyDigest
	for _, e := range entries {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read cat-file header for %s (%s): %w", e.path, e.oid, err)
		}
		parts := strings.Fields(hdr)
		if len(parts) < 3 || parts[1] != "blob" {
			return nil, fmt.Errorf("unexpected cat-file header for %s (%s): %q", e.path, e.oid, strings.TrimSpace(hdr))
		}
		size, err := strconv.Atoi(parts[2])
		if err != nil {
			return nil, fmt.Errorf("parse blob size for %s: %w", e.path, err)
		}
		blob := make([]byte, size)
		if _, err := io.ReadFull(r, blob); err != nil {
			return nil, fmt.Errorf("read blob %s: %w", e.path, err)
		}
		if _, err := r.ReadByte(); err != nil { // trailing newline
			return nil, fmt.Errorf("read blob separator for %s: %w", e.path, err)
		}
		sum := sha256.Sum256(blob)
		hexSum := hex.EncodeToString(sum[:])
		if !digests[hexSum] {
			missing = append(missing, missingLegacyDigest{path: e.path, sha256: hexSum})
		}
	}
	return missing, nil
}

func repoRootAndStableTags(t *testing.T) (repoRoot string, tags []string, ok bool) {
	t.Helper()
	inCI := os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") != ""
	rootOut, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		if inCI {
			t.Fatalf("git rev-parse --show-toplevel failed in CI: %v", err)
		}
		t.Skipf("not in a git checkout: %v", err)
		return "", nil, false
	}
	repoRoot = strings.TrimSpace(string(rootOut))
	tagsOut, err := exec.Command("git", "-C", repoRoot, "tag", "-l", "v*").Output()
	if err != nil {
		if inCI {
			t.Fatalf("git tag -l v* failed in CI: %v", err)
		}
		t.Skipf("git tag -l v* failed: %v", err)
		return "", nil, false
	}
	tags = stableReleaseTags(strings.Split(string(tagsOut), "\n"))
	if len(tags) == 0 {
		if inCI {
			t.Fatalf("no stable v* git tags up to %s found in CI checkout; fetch tags (fetch-depth: 0 and fetch-tags: true) so legacy_payload_sha256.txt coverage is verified", lastHomeRootRelease.name)
		}
		t.Skipf("no stable v* git tags up to %s present in checkout; run `git fetch --tags origin` to check legacy_payload_sha256.txt", lastHomeRootRelease.name)
		return "", nil, false
	}
	return repoRoot, tags, true
}

func TestLegacyPayloadDigestsCoverAllStableReleases(t *testing.T) {
	repoRoot, tags, ok := repoRootAndStableTags(t)
	if !ok {
		return
	}
	digests := releasedLegacyDigests()
	type tagMissing struct {
		tag     string
		missing []missingLegacyDigest
	}
	var gaps []tagMissing
	for _, tag := range tags {
		missing, err := missingReleaseDigests(repoRoot, tag, digests)
		if err != nil {
			t.Fatalf("check %s against legacy_payload_sha256.txt: %v", tag, err)
		}
		if len(missing) > 0 {
			gaps = append(gaps, tagMissing{tag: tag, missing: missing})
		}
	}
	if len(gaps) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "internal/install/legacy_payload_sha256.txt is missing core file digest(s) from %d stable release(s):\n", len(gaps))
		for _, g := range gaps {
			fmt.Fprintf(&b, "%s (%d missing):\n", g.tag, len(g.missing))
			for _, m := range g.missing {
				fmt.Fprintf(&b, "  %s  %s\n", m.sha256, m.path)
			}
		}
		b.WriteString("Regenerate internal/install/legacy_payload_sha256.txt using the command in its header after `git fetch --tags origin`.")
		t.Fatal(b.String())
	}
}

func TestMissingReleaseDigestsDetectsMissingRelease(t *testing.T) {
	repoRoot, tags, ok := repoRootAndStableTags(t)
	if !ok {
		return
	}
	newestTag := tags[len(tags)-1]
	missing, err := missingReleaseDigests(repoRoot, newestTag, map[string]bool{})
	if err != nil {
		t.Fatalf("missingReleaseDigests(%s, empty): %v", newestTag, err)
	}
	if len(missing) == 0 {
		t.Fatalf("expected missing digests for %s when digest set is empty, got 0", newestTag)
	}
}
