package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeStore(t *testing.T, name, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDiscoverAccountsListsBaseThenNumberedKeys(t *testing.T) {
	p := writeStore(t, "auth.json", `{"anthropic-account-10":{},"anthropic":{},"anthropic-account-2":{},
		"anthropic-account-0":{},"anthropic-account-x":{},"anthropic-account-2-old":{},
		"anthropic-account-01":{},"anthropic-account-1234567890":{},"openai-codex":{}}`, 0o600)
	got, ok := DiscoverAccounts(p, "anthropic")
	want := []string{"anthropic", "anthropic-account-2", "anthropic-account-10"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, ok)
	}
	p = writeStore(t, "auth.json", `{"anthropic-account-3":{}}`, 0o600)
	got, ok = DiscoverAccounts(p, "anthropic")
	want = []string{"anthropic", "anthropic-account-3"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("absent base: got %v, %v", got, ok)
	}
}

func TestDiscoverAccountsCapsAtMaxAccounts(t *testing.T) {
	var parts []string
	for i := 30; i >= 1; i-- {
		parts = append(parts, fmt.Sprintf(`"anthropic-account-%d":{}`, i))
	}
	p := writeStore(t, "auth.json", "{"+strings.Join(parts, ",")+"}", 0o600)
	got, ok := DiscoverAccounts(p, "anthropic")
	if !ok || len(got) != MaxAccounts || got[0] != "anthropic" {
		t.Fatalf("got %v, %v", got, ok)
	}
	for i := 1; i < MaxAccounts; i++ {
		if want := fmt.Sprintf("anthropic-account-%d", i); got[i] != want {
			t.Fatalf("got[%d]=%q want %q", i, got[i], want)
		}
	}
}

func TestDiscoverAccountsUnreadableStoreIsNotOK(t *testing.T) {
	cases := map[string]string{"non-json": "{{{", "array": `[]`, "null": `null`, "scalar": `3`}
	for name, body := range cases {
		got, ok := DiscoverAccounts(writeStore(t, "a.json", body, 0o600), "anthropic")
		if ok || got != nil {
			t.Errorf("%s: got %v, %v", name, got, ok)
		}
	}
	if got, ok := DiscoverAccounts(filepath.Join(t.TempDir(), "absent.json"), "anthropic"); ok || got != nil {
		t.Errorf("missing: got %v, %v", got, ok)
	}
}

func TestDiscoverAccountsReadsKeysOnly(t *testing.T) {
	p := writeStore(t, "auth.json", `{"anthropic-account-1":"s","anthropic-account-2":7,"anthropic-account-3":[1],"anthropic-account-4":null}`, 0o600)
	got, ok := DiscoverAccounts(p, "anthropic")
	want := []string{"anthropic", "anthropic-account-1", "anthropic-account-2", "anthropic-account-3", "anthropic-account-4"}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, ok)
	}
}

func TestDiscoverAccountsCapBoundary(t *testing.T) {
	for _, n := range []int{15, 16} {
		var parts []string
		for i := 1; i <= n; i++ {
			parts = append(parts, fmt.Sprintf(`"anthropic-account-%d":{}`, i))
		}
		p := writeStore(t, "auth.json", "{"+strings.Join(parts, ",")+"}", 0o600)
		got, ok := DiscoverAccounts(p, "anthropic")
		if !ok || len(got) != 16 || got[0] != "anthropic" || got[15] != "anthropic-account-15" {
			t.Fatalf("%d numbered: got %v, %v", n, got, ok)
		}
		for _, k := range got {
			if k == "anthropic-account-16" {
				t.Fatalf("%d numbered: account-16 must be excluded: %v", n, got)
			}
		}
	}
}

// paddedStore is a valid auth store holding an empty "k" entry, padded with
// trailing whitespace to exactly size bytes, so only the size cap can refuse it.
func paddedStore(t *testing.T, size int) []byte {
	t.Helper()
	body := `{"k":{}}`
	if len(body) > size {
		t.Fatalf("store body %d bytes exceeds size %d", len(body), size)
	}
	return []byte(body + strings.Repeat(" ", size-len(body)))
}

func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unsupported here: %v", err)
	}
}

// within fails the test when f does not return within a few seconds: a FIFO
// opened without O_NONBLOCK blocks forever waiting for a writer.
func within(t *testing.T, name string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: blocked reading a non-regular file", name)
	}
}

func TestDiscoverAccountsRefusesNonRegularOrOversizedStore(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.json")
	mkfifo(t, fifo)
	within(t, "fifo store", func() {
		if keys, ok := DiscoverAccounts(fifo, "k"); ok || keys != nil {
			t.Errorf("fifo store: got %q, %v", keys, ok)
		}
	})
	over := writeStore(t, "over.json", string(paddedStore(t, maxAuthStoreBytes+1)), 0o600)
	if keys, ok := DiscoverAccounts(over, "k"); ok || keys != nil {
		t.Fatalf("oversized store: got %q, %v", keys, ok)
	}
	atCap := writeStore(t, "cap.json", string(paddedStore(t, maxAuthStoreBytes)), 0o600)
	if keys, ok := DiscoverAccounts(atCap, "k"); !ok || len(keys) != 1 {
		t.Fatalf("store of exactly the cap: got %q, %v", keys, ok)
	}
}
