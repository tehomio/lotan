package usage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
)

// lotanHome points HOME at a fresh 0755 directory and returns the (absent)
// ~/.lotan path.
func lotanHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return filepath.Join(home, fspath.AppDirName)
}

func mustMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestSnapshotFileRoundTrip(t *testing.T) {
	dir := lotanHome(t)
	snap, raw, now := loadCanonical(t)
	if _, err := ReadSnapshot(dir, now); err != ErrSnapshotMissing {
		t.Fatalf("absent directory: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("ReadSnapshot created the directory")
	}
	if err := WriteSnapshot(dir, snap, now); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, SnapshotFileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", info, err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode = %v", st.Mode().Perm())
	}
	onDisk, _ := os.ReadFile(filepath.Join(dir, SnapshotFileName))
	if !bytes.Equal(onDisk, raw) {
		t.Fatal("the published bytes are not the canonical encoding")
	}
	got, err := ReadSnapshot(dir, now)
	if err != nil || got.PublishedAt != snap.PublishedAt {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Credentials stay read-only
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#An unusable or unmatched snapshot yields no fresh readings
func TestReadSnapshotRefusesUnsafeLocationsWithoutRepairing(t *testing.T) {
	_, raw, now := loadCanonical(t)
	setup := func(t *testing.T) (dir, file string) {
		dir = lotanHome(t)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file = filepath.Join(dir, SnapshotFileName)
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, file
	}
	t.Run("directory broader than 0700", func(t *testing.T) {
		dir, _ := setup(t)
		mustMode(t, dir, 0o750)
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
		if st, _ := os.Stat(dir); st.Mode().Perm() != 0o750 {
			t.Fatal("the reader repaired the mode")
		}
	})
	t.Run("file broader than 0600", func(t *testing.T) {
		dir, file := setup(t)
		mustMode(t, file, 0o644)
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
		if st, _ := os.Stat(file); st.Mode().Perm() != 0o644 {
			t.Fatal("the reader repaired the mode")
		}
	})
	t.Run("file narrower than 0600", func(t *testing.T) {
		dir, file := setup(t)
		mustMode(t, file, 0o400)
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("symlinked file", func(t *testing.T) {
		dir, file := setup(t)
		real := filepath.Join(t.TempDir(), "real.json")
		if err := os.WriteFile(real, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(file)
		if err := os.Symlink(real, file); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("symlinked directory", func(t *testing.T) {
		dir, _ := setup(t)
		moved := dir + ".real"
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, dir); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("hard-linked file", func(t *testing.T) {
		dir, file := setup(t)
		if err := os.Link(file, filepath.Join(dir, "alias")); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("fifo does not block", func(t *testing.T) {
		dir, file := setup(t)
		_ = os.Remove(file)
		if err := syscall.Mkfifo(file, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("outside the private home", func(t *testing.T) {
		lotanHome(t)
		if _, err := ReadSnapshot(t.TempDir(), now); err != ErrSnapshotUnsafe {
			t.Fatalf("err = %v", err)
		}
		if _, err := ReadSnapshot("relative/dir", now); err != ErrSnapshotUnsafe {
			t.Fatalf("relative err = %v", err)
		}
	})
	t.Run("directory without a snapshot", func(t *testing.T) {
		dir, file := setup(t)
		_ = os.Remove(file)
		if _, err := ReadSnapshot(dir, now); err != ErrSnapshotMissing {
			t.Fatalf("err = %v", err)
		}
	})
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#An unusable or unmatched snapshot yields no fresh readings
func TestReadSnapshotGrantsNothingForBadContent(t *testing.T) {
	_, raw, now := loadCanonical(t)
	dir := lotanHome(t)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, SnapshotFileName)
	cases := []struct {
		name string
		body []byte
		want error
	}{
		{"corrupt", []byte("{"), ErrSnapshotInvalid},
		{"oversize", bytes.Repeat([]byte(" "), MaxSnapshotBytes+1), ErrSnapshotInvalid},
		{"other version", []byte(strings.Replace(string(raw), `"version":1`, `"version":2`, 1)), ErrSnapshotVersion},
		{"from the future", []byte(strings.Replace(string(raw), `"publishedAtMs":1760000000000`, `"publishedAtMs":1760000900000`, 1)), ErrSnapshotInvalid},
		{"empty", nil, ErrSnapshotInvalid},
	}
	for _, c := range cases {
		if err := os.WriteFile(file, c.body, 0o600); err != nil {
			t.Fatal(err)
		}
		snap, err := ReadSnapshot(dir, now)
		if err != c.want || snap.PublishedAt != (time.Time{}) || snap.Rotations != nil {
			t.Errorf("%s: %v %+v", c.name, err, snap)
		}
		if err != nil && strings.Contains(err.Error(), dir) {
			t.Errorf("%s: the error names the path: %v", c.name, err)
		}
	}
}

func TestWriteSnapshotRefusesBeforeTouchingDisk(t *testing.T) {
	snap, _, now := loadCanonical(t)
	dir := lotanHome(t)
	bad := snap
	bad.FreshFor = -1
	if err := WriteSnapshot(dir, bad, now); err != ErrSnapshotInvalid {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("an invalid snapshot created the directory")
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteSnapshot(dir, snap, now); err != ErrSnapshotUnsafe {
		t.Fatalf("a 0755 publication directory: %v", err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o755 {
		t.Fatal("the writer repaired the mode")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files written into an unsafe directory: %v", entries)
	}
}

func TestWriteSnapshotRefusesAnUnsafeExistingFile(t *testing.T) {
	snap, raw, now := loadCanonical(t)
	dir := lotanHome(t)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, SnapshotFileName)); err != nil {
		t.Fatal(err)
	}
	// A symlink at the name is replaced by the rename, never followed.
	if err := WriteSnapshot(dir, snap, now); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(target); string(body) != "keep" {
		t.Fatal("the writer wrote through a symlink")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, SnapshotFileName)); !bytes.Equal(got, raw) {
		t.Fatal("the link was not replaced by the snapshot")
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#One designated writer samples subscriptions and publishes usage snapshot v1
func TestWriteSnapshotFailureBeforeRenameKeepsThePreviousBytes(t *testing.T) {
	snap, raw, now := loadCanonical(t)
	dir := lotanHome(t)
	if err := WriteSnapshot(dir, snap, now); err != nil {
		t.Fatal(err)
	}
	next := snap
	next.PublishedAt = snap.PublishedAt.Add(time.Second)
	for name, opts := range map[string]fspath.WriteOptions{
		"short write":  {Write: func(int, []byte) (int, error) { return 0, nil }},
		"write error":  {Write: func(int, []byte) (int, error) { return 0, unix.EIO }},
		"fsync failed": {Fsync: func(int) error { return unix.EIO }},
	} {
		if err := writeSnapshot(dir, next, now.Add(time.Second), opts); err != ErrSnapshotIO {
			t.Fatalf("%s: err = %v", name, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, SnapshotFileName)); !bytes.Equal(got, raw) {
			t.Fatalf("%s: the previous bytes changed", name)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Fatalf("%s: temp file left: %v", name, entries)
		}
	}
}

func TestWriteSnapshotFailureAfterRenameIsADurabilityErrorNotARollback(t *testing.T) {
	snap, _, now := loadCanonical(t)
	dir := lotanHome(t)
	next := snap
	next.PublishedAt = snap.PublishedAt.Add(time.Second)
	err := writeSnapshot(dir, next, now.Add(time.Second), fspath.WriteOptions{DirFsync: func(int) error { return unix.EIO }})
	if !errors.Is(err, ErrSnapshotNotDurable) || !errors.Is(err, ErrSnapshotIO) {
		t.Fatalf("err = %v", err)
	}
	got, rerr := ReadSnapshot(dir, now.Add(time.Second))
	if rerr != nil || !got.PublishedAt.Equal(next.PublishedAt) {
		t.Fatalf("the complete replacement must stay in place: %v", rerr)
	}
}

func TestWriteSnapshotStagesAPrivateSameDirectoryTempFile(t *testing.T) {
	snap, _, now := loadCanonical(t)
	dir := lotanHome(t)
	var mode uint32
	var staged []string
	opts := fspath.WriteOptions{Fsync: func(fd int) error {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		mode = uint32(st.Mode) & 0o777
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			staged = append(staged, e.Name())
		}
		return unix.Fsync(fd)
	}}
	if err := writeSnapshot(dir, snap, now, opts); err != nil {
		t.Fatal(err)
	}
	if mode != 0o600 {
		t.Fatalf("temp mode = %04o", mode)
	}
	if len(staged) != 1 || !strings.HasPrefix(staged[0], "."+SnapshotFileName+".tmp-") {
		t.Fatalf("while staging the directory held %v, want one same-directory dotfile", staged)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != SnapshotFileName {
		t.Fatalf("temp file left behind: %v", entries)
	}
}
