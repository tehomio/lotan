package archive

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteRecordWritesRecordJSONAtomically(t *testing.T) {
	dir := t.TempDir()
	body := []byte("{\"schema_version\": 1}\n")
	path, err := WriteRecord(dir, body)
	if err != nil {
		t.Fatalf("WriteRecord: %v", err)
	}
	if want := filepath.Join(dir, "record.json"); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(body) {
		t.Fatalf("record.json = %q, %v; want %q", got, err, body)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("record.json mode = %v, %v; want 0644", info, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("run dir holds %v, %v; want only record.json (no temp file left)", entries, err)
	}
}

func TestWriteRecordRefusesToOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "record.json")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteRecord(dir, []byte("replacement")); !errors.Is(err, ErrRecordExists) {
		t.Fatalf("WriteRecord over an existing record = %v, want ErrRecordExists", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "original" {
		t.Fatalf("record.json = %q after a refused write, want it unchanged", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("run dir holds %v after a refused write, want only record.json", entries)
	}
}

func TestWriteRecordIntoMissingDirectoryFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	if _, err := WriteRecord(missing, []byte("{}")); err == nil {
		t.Fatal("WriteRecord into a missing directory succeeded")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("WriteRecord created the directory (stat err %v)", err)
	}
}
