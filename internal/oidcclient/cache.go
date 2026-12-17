package oidcclient

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

const (
	cacheSchemaVersion = 1
	cacheMaxBytes      = 1 << 20
	cacheLockName      = "oidc-tokens.lock"
	cacheLockTimeout   = 5 * time.Second
	cacheLockPoll      = 10 * time.Millisecond
)

// errUntrustedCacheDir reports that the cache's parent directory or lock file
// cannot be trusted with secrets; callers keep the token in memory only.
var errUntrustedCacheDir = errors.New("oidc: token cache location is not private")

// cacheEntry is one cached access token. It is the on-disk shape.
type cacheEntry struct {
	AccessToken string    `json:"access_token"`
	ExpiresAt   time.Time `json:"expires_at"`
	TTLSeconds  int64     `json:"ttl_seconds"`
}

// fresh reports whether the entry is usable at now: it must not be within the
// refresh skew min(60s, ttl/2) of its expiry.
func (e cacheEntry) fresh(now time.Time) bool {
	if e.AccessToken == "" || e.TTLSeconds <= 0 {
		return false
	}
	skew := min(60*time.Second, time.Duration(e.TTLSeconds)*time.Second/2)
	return now.Add(skew).Before(e.ExpiresAt)
}

type cacheFile struct {
	SchemaVersion int                   `json:"schema_version"`
	Entries       map[string]cacheEntry `json:"entries"`
}

// tokenCache is the 0600 atomic JSON token cache. A zero path disables it.
type tokenCache struct{ path string }

// cacheKey is the SHA-256 hex digest over the length-prefixed tuple
// (source_name, endpoint_or_issuer, client_id, scopes..., audience), so the
// raw client_id never appears in the cache file.
func cacheKey(sourceName, endpointOrIssuer, clientID string, scopes []string, audience string) string {
	h := sha256.New()
	field := func(s string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	field(sourceName)
	field(endpointOrIssuer)
	field(clientID)
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(scopes)))
	h.Write(n[:])
	for _, s := range scopes {
		field(s)
	}
	field(audience)
	return hex.EncodeToString(h.Sum(nil))
}

func openDirNoFollow(dir string) (int, error) {
	return unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// checkDir verifies fd is a directory owned by the effective user with no
// group or other access. The explicit casts keep darwin/arm64 vet clean.
func checkDir(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFDIR || st.Uid != uint32(os.Geteuid()) || uint32(st.Mode)&0o077 != 0 {
		return errUntrustedCacheDir
	}
	return nil
}

// checkRegular verifies fd is a single-link regular file owned by the
// effective user; wantExact0600 additionally demands mode 0600, otherwise only
// the absence of group/other access.
func checkRegular(fd int, wantExact0600 bool, maxSize int64) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	mode := uint32(st.Mode)
	switch {
	case mode&unix.S_IFMT != unix.S_IFREG,
		uint64(st.Nlink) != 1,
		st.Uid != uint32(os.Geteuid()),
		wantExact0600 && mode&0o777 != 0o600,
		!wantExact0600 && mode&0o077 != 0,
		maxSize > 0 && int64(st.Size) > maxSize:
		return errUntrustedCacheDir
	}
	return nil
}

// readAt reads the cache file base from dirFd; any problem (missing,
// symlinked, insecure, oversized, corrupt, wrong schema) yields an empty map.
func readAt(dirFd int, base string) map[string]cacheEntry {
	fd, err := unix.Openat(dirFd, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return map[string]cacheEntry{}
	}
	f := os.NewFile(uintptr(fd), base)
	defer func() { _ = f.Close() }()
	if checkRegular(fd, true, cacheMaxBytes) != nil {
		return map[string]cacheEntry{}
	}
	var doc cacheFile
	dec := json.NewDecoder(io.LimitReader(f, cacheMaxBytes))
	if dec.Decode(&doc) != nil || doc.SchemaVersion != cacheSchemaVersion || doc.Entries == nil {
		return map[string]cacheEntry{}
	}
	return doc.Entries
}

// load returns the entry for key. Every failure is a miss.
func (c tokenCache) load(key string) (cacheEntry, bool) {
	if c.path == "" {
		return cacheEntry{}, false
	}
	dirFd, err := openDirNoFollow(filepath.Dir(c.path))
	if err != nil {
		return cacheEntry{}, false
	}
	defer func() { _ = unix.Close(dirFd) }()
	if checkDir(dirFd) != nil {
		return cacheEntry{}, false
	}
	e, ok := readAt(dirFd, filepath.Base(c.path))[key]
	return e, ok
}

// store upserts the entry for key under the sibling flock, pruning entries
// expired at now. It returns errUntrustedCacheDir (or another error) without
// writing when the location cannot be trusted; callers treat any error as
// "keep the token in memory only".
func (c tokenCache) store(key string, e cacheEntry, now time.Time) error {
	if c.path == "" {
		return nil
	}
	dir, base := filepath.Dir(c.path), filepath.Base(c.path)
	dirFd, err := openDirNoFollow(dir)
	if errors.Is(err, unix.ENOENT) {
		if err = os.MkdirAll(dir, 0o700); err == nil {
			dirFd, err = openDirNoFollow(dir)
		}
	}
	if err != nil {
		return fmt.Errorf("oidc: open token cache dir: %w", err)
	}
	defer func() { _ = unix.Close(dirFd) }()
	if err := checkDir(dirFd); err != nil {
		return err
	}
	lockFd, err := unix.Openat(dirFd, cacheLockName, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return errUntrustedCacheDir
	}
	defer func() { _ = unix.Close(lockFd) }()
	if checkRegular(lockFd, false, 0) != nil {
		return errUntrustedCacheDir
	}
	deadline := time.Now().Add(cacheLockTimeout)
	for {
		err := unix.Flock(lockFd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("oidc: lock token cache: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("oidc: lock token cache: timed out")
		}
		time.Sleep(cacheLockPoll)
	}
	defer func() { _ = unix.Flock(lockFd, unix.LOCK_UN) }()

	entries := readAt(dirFd, base)
	for k, old := range entries {
		if !old.ExpiresAt.After(now) {
			delete(entries, k)
		}
	}
	entries[key] = e
	payload, err := json.Marshal(cacheFile{SchemaVersion: cacheSchemaVersion, Entries: entries})
	if err != nil {
		return fmt.Errorf("oidc: encode token cache: %w", err)
	}
	return fspath.WriteFileAt(dirFd, base, payload, fspath.WriteOptions{
		Perm: 0o600,
		Temp: fspath.TempName{Infix: ".tmp-"},
	})
}
