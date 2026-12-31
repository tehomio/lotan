package usagewriter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

var recordKey = strings.Repeat("ab", 32)

// writeRecordFile writes content to root's record file and sets exactly mode.
func writeRecordFile(t *testing.T, root, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, RecordFileName)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// statRecord is the record file's stat, not following a link.
func statRecord(t *testing.T, root string) unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, RecordFileName), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordAbsentReadsEmpty(t *testing.T) {
	root := privateHome(t)
	check := func(what string) {
		t.Helper()
		before := snapshotTree(t, filepath.Dir(root))
		if got, err := ReadRecord(root); got != "" || err != nil {
			t.Fatalf("ReadRecord %s = (%q, %v), want (\"\", nil)", what, got, err)
		}
		if after := snapshotTree(t, filepath.Dir(root)); after != before {
			t.Fatalf("ReadRecord %s changed the tree:\nbefore %s\nafter  %s", what, before, after)
		}
	}
	check("without a record")
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	check("without a home")
}

func TestUsageRecordReadsAValidKey(t *testing.T) {
	for name, content := range map[string]string{"with LF": recordKey + "\n", "without LF": recordKey} {
		t.Run(name, func(t *testing.T) {
			root := privateHome(t)
			writeRecordFile(t, root, content, 0o600)
			if got, err := ReadRecord(root); got != recordKey || err != nil {
				t.Fatalf("ReadRecord = (%q, %v), want the key", got, err)
			}
		})
	}
}

// The installer's ~/.lotan may be 0755; fspath accepts it as an ancestor of
// a private file, so a valid record under it reads.
func TestUsageRecordReadsUnderAnInstallerRoot(t *testing.T) {
	root := privateHome(t)
	writeRecordFile(t, root, recordKey+"\n", 0o600)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadRecord(root); got != recordKey || err != nil {
		t.Fatalf("ReadRecord under a 0755 root = (%q, %v), want the key", got, err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordRefusesMalformedContents(t *testing.T) {
	cases := map[string]string{
		"empty":            "",
		"too short":        recordKey[:63],
		"too long":         recordKey + "a",
		"uppercase":        strings.ToUpper(recordKey),
		"crlf":             recordKey + "\r\n",
		"two newlines":     recordKey + "\n\n",
		"leading space":    " " + recordKey,
		"not hex":          recordKey[:63] + "g",
		"two keys":         recordKey + "\n" + recordKey,
		"oversize payload": strings.Repeat("ab", 4096),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			root := privateHome(t)
			writeRecordFile(t, root, content, 0o600)
			got, err := ReadRecord(root)
			if got != "" || !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("ReadRecord = (%q, %v), want (\"\", ErrRecordInvalid)", got, err)
			}
			if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), recordKey[:16]) {
				t.Fatalf("error %q embeds the path or the contents", err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordRefusesAnUntrustedFile(t *testing.T) {
	record := func(root string) string { return filepath.Join(root, RecordFileName) }
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{"mode 0644", func(t *testing.T, root string) { writeRecordFile(t, root, recordKey+"\n", 0o644) }},
		{"mode 0640", func(t *testing.T, root string) { writeRecordFile(t, root, recordKey+"\n", 0o640) }},
		{"symlink to a valid file", func(t *testing.T, root string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.WriteFile(target, []byte(recordKey+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, record(root)); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory", func(t *testing.T, root string) {
			if err := os.Mkdir(record(root), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"fifo", func(t *testing.T, root string) {
			if err := unix.Mkfifo(record(root), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"hard-linked", func(t *testing.T, root string) {
			writeRecordFile(t, root, recordKey+"\n", 0o600)
			if err := os.Link(record(root), filepath.Join(root, "alias")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := privateHome(t)
			c.setup(t, root)
			before := snapshotTree(t, filepath.Dir(root))
			got, err := ReadRecord(root)
			if got != "" || !errors.Is(err, ErrRecordInvalid) {
				t.Fatalf("ReadRecord = (%q, %v), want (\"\", ErrRecordInvalid)", got, err)
			}
			if strings.Contains(err.Error(), root) {
				t.Fatalf("error %q embeds the path", err)
			}
			if after := snapshotTree(t, filepath.Dir(root)); after != before {
				t.Fatalf("a refused read changed the tree:\nbefore %s\nafter  %s", before, after)
			}
		})
	}
}

// A record owned by another user is refused. fspath owns the owner check and
// its seam is private to that package, so the fixture is a real foreign owner,
// which only root can make; the refusal itself is covered unprivileged by
// fspath's own tests.
//
// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordRefusesAForeignOwnedFile(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("a foreign-owned fixture needs root; fspath tests the owner check through its own seam")
	}
	root := privateHome(t)
	writeRecordFile(t, root, recordKey+"\n", 0o600)
	if err := os.Chown(filepath.Join(root, RecordFileName), os.Geteuid()+1, -1); err != nil {
		t.Skipf("cannot chown to a foreign uid here: %v", err)
	}
	got, err := ReadRecord(root)
	if got != "" || !errors.Is(err, ErrRecordInvalid) {
		t.Fatalf("ReadRecord = (%q, %v), want (\"\", ErrRecordInvalid)", got, err)
	}
	if strings.Contains(err.Error(), root) {
		t.Fatalf("error %q embeds the path", err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordReadNeverTouchesTheLease(t *testing.T) {
	root := privateHome(t)
	writeRecordFile(t, root, recordKey+"\n", 0o600)
	if got, err := ReadRecord(root); got != recordKey || err != nil {
		t.Fatalf("ReadRecord = (%q, %v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, LockFileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadRecord created or touched the lock file: %v", err)
	}

	holder := mustAcquire(t, root)
	ino := lockInode(t, root)
	if got, err := ReadRecord(root); got != recordKey || err != nil {
		t.Fatalf("ReadRecord under a held lease = (%q, %v)", got, err)
	}
	if got := lockInode(t, root); got != ino {
		t.Fatalf("ReadRecord replaced the lock file: inode %d -> %d", ino, got)
	}
	if _, err := Acquire(root); !errors.Is(err, ErrContended) {
		t.Fatalf("Acquire after ReadRecord = %v, want ErrContended", err)
	}
	runtime.KeepAlive(holder)
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordWriteRoundTrips(t *testing.T) {
	root := privateHome(t)
	if err := WriteRecord(root, recordKey); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, RecordFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != recordKey+"\n" {
		t.Fatalf("record bytes %q, want the key and one newline", raw)
	}
	st := statRecord(t, root)
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0o7777 != 0o600 || st.Nlink != 1 {
		t.Fatalf("record mode %o nlink %d, want a regular single-link 0600 file", st.Mode, st.Nlink)
	}
	if got, err := ReadRecord(root); got != recordKey || err != nil {
		t.Fatalf("ReadRecord = (%q, %v), want the key", got, err)
	}
	assertOnlyRecord(t, root)
}

func assertOnlyRecord(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != RecordFileName {
		t.Fatalf("home holds %v, want only %s (no temp leftover)", entries, RecordFileName)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordWriteReplacesAtomically(t *testing.T) {
	root := privateHome(t)
	writeRecordFile(t, root, strings.Repeat("cd", 32)+"\n", 0o644)
	before := statRecord(t, root)
	if err := WriteRecord(root, recordKey); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	after := statRecord(t, root)
	if after.Ino == before.Ino {
		t.Fatal("the record was rewritten in place, not replaced by rename")
	}
	if after.Mode&0o7777 != 0o600 {
		t.Fatalf("record mode %o, want 0600", after.Mode&0o7777)
	}
	if got, err := ReadRecord(root); got != recordKey || err != nil {
		t.Fatalf("ReadRecord = (%q, %v), want the new key", got, err)
	}
	assertOnlyRecord(t, root)
}

func TestUsageRecordWriteRefusesABadKey(t *testing.T) {
	for _, key := range []string{"", recordKey[:63], strings.ToUpper(recordKey), recordKey + "\n", "../" + recordKey[:61]} {
		root := privateHome(t)
		before := snapshotTree(t, filepath.Dir(root))
		if err := WriteRecord(root, key); !errors.Is(err, ErrRecordInvalid) {
			t.Fatalf("WriteRecord(%q) = %v, want ErrRecordInvalid", key, err)
		}
		if after := snapshotTree(t, filepath.Dir(root)); after != before {
			t.Fatalf("a refused key changed the tree:\nbefore %s\nafter  %s", before, after)
		}
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#The usage-writer record names the last lease holder
func TestUsageRecordWriteNeverCreatesTheHome(t *testing.T) {
	root := privateHome(t)
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	err := WriteRecord(root, recordKey)
	if !errors.Is(err, ErrMissing) {
		t.Fatalf("WriteRecord without a home = %v, want ErrMissing", err)
	}
	if strings.Contains(err.Error(), root) {
		t.Fatalf("error %q embeds the path", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("WriteRecord created the home: %v", err)
	}

	root = privateHome(t)
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, filepath.Dir(root))
	err = WriteRecord(root, recordKey)
	if !errors.Is(err, ErrUnsafe) {
		t.Fatalf("WriteRecord into a 0755 home = %v, want ErrUnsafe", err)
	}
	if strings.Contains(err.Error(), root) {
		t.Fatalf("error %q embeds the path", err)
	}
	if after := snapshotTree(t, filepath.Dir(root)); after != before {
		t.Fatalf("a refused write changed the tree:\nbefore %s\nafter  %s", before, after)
	}
}

func TestUsageRecordWriteLeavesTheLeaseAlone(t *testing.T) {
	root := privateHome(t)
	holder := mustAcquire(t, root)
	ino := lockInode(t, root)
	if err := WriteRecord(root, recordKey); err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	if got := lockInode(t, root); got != ino {
		t.Fatalf("WriteRecord replaced the lock file: inode %d -> %d", ino, got)
	}
	if _, err := Acquire(root); !errors.Is(err, ErrContended) {
		t.Fatalf("Acquire after WriteRecord = %v, want ErrContended", err)
	}
	runtime.KeepAlive(holder)
}
