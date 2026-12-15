// Spawn-time provenance: the sha256 of each bundled formula and persona file
// a worker can load from its working directory at the moment it is spawned or
// revived, journalled on run.spawned and run.revived so a later fold can name
// asset drift. Only digests are ever kept, never content.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/telemetry"
)

var (
	assetPathsOnce sync.Once
	assetPaths     []string
)

// hashedAssetPaths returns the payload-relative formula and persona paths
// hashed at spawn, computed once per process. A payload decode error leaves
// the list empty.
func hashedAssetPaths() []string {
	assetPathsOnce.Do(func() {
		entries, err := payload.Entries()
		if err != nil {
			return
		}
		for _, e := range entries {
			formula := strings.HasPrefix(e.Path, ".beads/formulas/") && strings.HasSuffix(e.Path, ".toml")
			persona := (strings.HasPrefix(e.Path, ".lotan/personas/") || strings.HasPrefix(e.Path, ".shachar/personas/")) && strings.HasSuffix(e.Path, ".md")
			if formula || persona {
				assetPaths = append(assetPaths, e.Path)
			}
		}
	})
	return assetPaths
}

// assetHashes maps each payload formula and persona path to the lowercase hex
// sha256 of the file of that name under cwd. A missing file, a symlink, a
// non-regular file and a read error are skipped. It returns nil when no file
// was hashed.
func assetHashes(cwd string) map[string]string {
	var hashes map[string]string
	for _, rel := range hashedAssetPaths() {
		sum, ok := hashRegularFile(filepath.Join(cwd, filepath.FromSlash(rel)))
		if !ok {
			continue
		}
		if hashes == nil {
			hashes = map[string]string{}
		}
		hashes[rel] = sum
	}
	return hashes
}

// hashRegularFile is the hex sha256 of the regular file at path, opened
// without following a final symlink or blocking on a FIFO.
func hashRegularFile(path string) (string, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// journalProvenanceInto adds the spawn-time provenance keys to a run.spawned
// or run.revived payload: the build version and the asset hashes under cwd,
// each only when it has a value.
func journalProvenanceInto(data map[string]any, cwd string) {
	if v := telemetry.BuildVersion(); v != "" {
		data[events.RunSpawnedShacharVersionKey] = v
	}
	if hashes := assetHashes(cwd); hashes != nil {
		data[events.RunSpawnedAssetHashesKey] = hashes
	}
}
