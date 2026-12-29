package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// usageRoleEnv is a subscription-mode (or otherwise configured) scratch
// repository under a scratch HOME. shachar is the private ~/.lotan and
// usageRoleEnv.key is this repository's key.
type usageRoleEnv struct {
	repo, home, shachar, key string
}

func newUsageRoleEnv(t *testing.T, schedulerTOML string) usageRoleEnv {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	// schedulerTOML is local-only ([usage] mode): it goes in the home-local layer.
	repo := writeTempRepo(t, "")
	if schedulerTOML != "" {
		repo = writeTempRepoLocal(t, "", schedulerTOML)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return usageRoleEnv{repo: repo, home: home, shachar: filepath.Dir(layout.UsageWriterPath), key: layout.RepoKey}
}

func (e usageRoleEnv) makeHome(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(e.shachar, 0o700); err != nil {
		t.Fatal(err)
	}
}

func (e usageRoleEnv) record() string { return filepath.Join(e.shachar, usagewriter.RecordFileName) }

// status runs `status` and requires exit 0 with an empty stderr.
func (e usageRoleEnv) status(t *testing.T, asJSON bool) string {
	t.Helper()
	argv := []string{"--repo", e.repo, "--state-dir", filepath.Join(t.TempDir(), "state")}
	if asJSON {
		argv = append(argv, "--json")
	}
	code, out, errs := runCapture(t, append(argv, "status")...)
	if code != exitOK || errs != "" {
		t.Fatalf("status code=%d stderr=%q stdout=%q", code, errs, out)
	}
	if strings.Contains(out, e.home) {
		t.Fatalf("status output names the scratch HOME:\n%s", out)
	}
	return out
}

// usageRoleSecondLine is the text status output's second line (the usage line).
func usageRoleSecondLine(t *testing.T, text string) string {
	t.Helper()
	lines := strings.Split(text, "\n")
	if len(lines) < 2 {
		t.Fatalf("status text has no second line: %q", text)
	}
	return lines[1]
}

// usageRoleJSON decodes the usage_role object of a JSON status; ok is false
// when the key is absent.
func usageRoleJSON(t *testing.T, doc string) (obj map[string]any, ok bool) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(doc), &top); err != nil {
		t.Fatal(err)
	}
	raw, ok := top["usage_role"]
	if !ok {
		return nil, false
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	return obj, true
}

func usageRoleExpect(t *testing.T, e usageRoleEnv, wantLine, wantRole, wantWriter string) {
	t.Helper()
	if got := usageRoleSecondLine(t, e.status(t, false)); got != wantLine {
		t.Fatalf("usage line = %q, want %q", got, wantLine)
	}
	obj, ok := usageRoleJSON(t, e.status(t, true))
	if !ok || obj["role"] != wantRole {
		t.Fatalf("usage_role = %v (present %v), want role %q", obj, ok, wantRole)
	}
	got, has := obj["writer_repo"]
	if wantWriter == "" && has || wantWriter != "" && got != wantWriter {
		t.Fatalf("usage_role writer_repo = %v (present %v), want %q", got, has, wantWriter)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status states the usage role
func TestUsageRoleStatusWriter(t *testing.T) {
	e := newUsageRoleEnv(t, "")
	e.makeHome(t)
	if err := usagewriter.WriteRecord(e.shachar, e.key); err != nil {
		t.Fatal(err)
	}
	usageRoleExpect(t, e, "usage: writer", "writer", e.key)
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status states the usage role
func TestUsageRoleStatusFollowerNamesTheWriter(t *testing.T) {
	e := newUsageRoleEnv(t, "")
	e.makeHome(t)
	other := strings.Repeat("a", 64)
	if err := usagewriter.WriteRecord(e.shachar, other); err != nil {
		t.Fatal(err)
	}
	usageRoleExpect(t, e, "usage: follower (writer repo "+other+")", "follower", other)
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status states the usage role
func TestUsageRoleStatusWithoutAUsableRecordIsAFollower(t *testing.T) {
	const want = "usage: follower (no writer record)"
	writeRaw := func(t *testing.T, e usageRoleEnv, content string, mode os.FileMode) {
		t.Helper()
		e.makeHome(t)
		if err := os.WriteFile(e.record(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(e.record(), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		name  string
		setup func(*testing.T, usageRoleEnv)
	}{
		{"home absent", func(*testing.T, usageRoleEnv) {}},
		{"home without a record", func(t *testing.T, e usageRoleEnv) { e.makeHome(t) }},
		{"garbage record", func(t *testing.T, e usageRoleEnv) { writeRaw(t, e, "not a key\n", 0o600) }},
		{"group-readable record", func(t *testing.T, e usageRoleEnv) {
			writeRaw(t, e, strings.Repeat("b", 64)+"\n", 0o644)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			e := newUsageRoleEnv(t, "")
			row.setup(t, e)
			usageRoleExpect(t, e, want, "follower", "")
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status states the usage role
func TestUsageRoleStatusLeavesTheLeaseAndRecordUntouched(t *testing.T) {
	e := newUsageRoleEnv(t, "")
	e.makeHome(t)
	if err := usagewriter.WriteRecord(e.shachar, e.key); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(e.record())
	if err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(e.shachar, usagewriter.LockFileName)

	e.status(t, false)
	if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status created or touched the lock file (lstat err = %v)", err)
	}
	if after, err := os.ReadFile(e.record()); err != nil || string(after) != string(before) {
		t.Fatalf("record changed: %q (err %v), want %q", after, err, before)
	}

	lease, err := usagewriter.Acquire(e.shachar)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	if got := usageRoleSecondLine(t, e.status(t, false)); got != "usage: writer" {
		t.Fatalf("usage line with the lease held = %q", got)
	}
	if _, err := usagewriter.Acquire(e.shachar); !errors.Is(err, usagewriter.ErrContended) {
		t.Fatalf("a second Acquire = %v, want ErrContended: status released the lease", err)
	}
}

// usageRoleCountReads swaps the record reader for a counting wrapper of the
// real one and returns the count.
func usageRoleCountReads(t *testing.T) *int {
	t.Helper()
	calls := 0
	real := usageRoleReadRecord
	usageRoleReadRecord = func(home string) (string, error) {
		calls++
		return real(home)
	}
	t.Cleanup(func() { usageRoleReadRecord = real })
	return &calls
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#Status states the usage role
func TestUsageRoleStatusAPIModeNeverReadsTheRecord(t *testing.T) {
	t.Run("api mode", func(t *testing.T) {
		e := newUsageRoleEnv(t, "[usage]\nmode = \"api\"\n")
		e.makeHome(t)
		if err := usagewriter.WriteRecord(e.shachar, e.key); err != nil {
			t.Fatal(err)
		}
		calls := usageRoleCountReads(t)
		text := e.status(t, false)
		if strings.Contains(text, "usage:") {
			t.Fatalf("API mode prints a usage line:\n%s", text)
		}
		if _, ok := usageRoleJSON(t, e.status(t, true)); ok {
			t.Fatal("API mode JSON carries usage_role")
		}
		if *calls != 0 {
			t.Fatalf("record reader called %d times in API mode, want 0", *calls)
		}
	})
	t.Run("subscription mode control", func(t *testing.T) {
		e := newUsageRoleEnv(t, "")
		e.makeHome(t)
		if err := usagewriter.WriteRecord(e.shachar, e.key); err != nil {
			t.Fatal(err)
		}
		calls := usageRoleCountReads(t)
		e.status(t, false)
		if *calls != 1 {
			t.Fatalf("record reader called %d times in subscription mode, want 1", *calls)
		}
	})
}

// TestUsageRoleStatusFollowsTheElectionRecordContract plays the election's
// record contract on a scratch private home: the lease holder writes its key,
// and a takeover by another repository rewrites it.
func TestUsageRoleStatusFollowsTheElectionRecordContract(t *testing.T) {
	e := newUsageRoleEnv(t, "")
	e.makeHome(t)
	lease, err := usagewriter.Acquire(e.shachar)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	if err := usagewriter.WriteRecord(e.shachar, e.key); err != nil {
		t.Fatal(err)
	}
	usageRoleExpect(t, e, "usage: writer", "writer", e.key)

	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := usagewriter.Acquire(e.shachar)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	secondKey := strings.Repeat("c", 64)
	if err := usagewriter.WriteRecord(e.shachar, secondKey); err != nil {
		t.Fatal(err)
	}
	usageRoleExpect(t, e, "usage: follower (writer repo "+secondKey+")", "follower", secondKey)
}
