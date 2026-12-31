package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// localLogStderr captures the package's stderr and re-arms the once-per-process report for one
// test.
func localLogStderr(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := stderr
	stderr = buf
	localLogReportOnce = sync.Once{}
	t.Cleanup(func() {
		localLogIO <- struct{}{}
		<-localLogIO
		if localLogReportDone != nil {
			<-localLogReportDone
		}
		localLogReportDone = nil
		stderr = prev
		localLogReportOnce = sync.Once{}
	})
	return buf
}

// localLogUmask sets the process umask to 022 for one test, so modes are predictable.
func localLogUmask(t *testing.T) {
	t.Helper()
	old := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(old) })
}

// localLogRecord returns a record that becomes a line of exactly n bytes (newline included).
func localLogRecord(t *testing.T, n int, tag string) []byte {
	t.Helper()
	head := fmt.Sprintf(`{"tag":%q,"pad":"`, tag)
	pad := n - 1 - len(head) - len(`"}`)
	if pad < 0 {
		t.Fatalf("line of %d bytes too short for tag %q", n, tag)
	}
	return []byte(head + strings.Repeat("x", pad) + `"}`)
}

// localLogTotal sums the size of every regular *.jsonl in dir.
func localLogTotal(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var total int64
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		total += fi.Size()
	}
	return total
}

// localLogNames lists dir's entry names, sorted.
func localLogNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// localLogLines reads every line of every *.jsonl in dir.
func localLogLines(t *testing.T, dir string) []string {
	t.Helper()
	var lines []string
	for _, name := range localLogNames(t, dir) {
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		s := bufio.NewScanner(bytes.NewReader(b))
		for s.Scan() {
			lines = append(lines, s.Text())
		}
	}
	return lines
}

func localLogRule(t *testing.T, err error) string {
	t.Helper()
	var le *LocalLogError
	if !errors.As(err, &le) {
		t.Fatalf("err = %v, want a *LocalLogError", err)
	}
	return le.Rule
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log location (R13)
// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#XDG telemetry paths and `otlp.env` keys
func TestLocalLogDirResolvesStateHome(t *testing.T) {
	home := t.TempDir()
	resolvedHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"absolute XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "/xdg/state", "HOME": home}, "/xdg/state/lotan/telemetry"},
		{"relative XDG_STATE_HOME falls back to home", map[string]string{"XDG_STATE_HOME": "rel/state", "HOME": home}, filepath.Join(resolvedHome, ".local/state/lotan/telemetry")},
		{"no XDG_STATE_HOME", map[string]string{"HOME": home}, filepath.Join(resolvedHome, ".local/state/lotan/telemetry")},
		{"relative HOME", map[string]string{"HOME": "relative"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := LocalLogDir(func(k string) string { return c.env[k] }); got != c.want {
				t.Fatalf("LocalLogDir = %q, want %q", got, c.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log rotation and cap (R13)
func TestLocalLogSegmentLimitIsAnEighthOfTheCapAtMostFourMiB(t *testing.T) {
	cases := map[int64]int64{
		LocalLogDefaultMaxBytes: 4194304,
		33554432:                4194304,
		1048576:                 131072,
		8:                       1,
		7:                       1,
	}
	for capBytes, want := range cases {
		if got := LocalLogSegmentLimit(capBytes); got != want {
			t.Errorf("LocalLogSegmentLimit(%d) = %d, want %d", capBytes, got, want)
		}
		if got := NewLocalLog("/x", capBytes).SegmentLimit(); got != want {
			t.Errorf("NewLocalLog(%d).SegmentLimit() = %d, want %d", capBytes, got, want)
		}
	}
}

func TestLocalLogCreatesPrivateDirectoryAndFiles(t *testing.T) {
	localLogUmask(t)
	buf := localLogStderr(t)
	state := t.TempDir()
	dir := LocalLogDir(func(k string) string {
		if k == "XDG_STATE_HOME" {
			return state
		}
		return ""
	})
	l := NewLocalLog(dir, LocalLogDefaultMaxBytes)
	for _, sig := range []string{LocalLogTraces, LocalLogMetrics, LocalLogLogs} {
		if err := l.Append(context.Background(), sig, []byte(`{"a":1}`)); err != nil {
			t.Fatalf("Append(%s): %v", sig, err)
		}
	}
	for _, d := range []string{filepath.Join(state, "lotan"), dir} {
		fi, err := os.Lstat(d)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode = %v, want a 0700 directory", d, fi.Mode())
		}
	}
	for _, name := range []string{"traces.jsonl", "metrics.jsonl", "logs.jsonl"} {
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want a 0600 regular file", name, fi.Mode())
		}
		if b, _ := os.ReadFile(p); string(b) != "{\"a\":1}\n" {
			t.Fatalf("%s = %q, want one newline-terminated line", name, b)
		}
	}
	if buf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", buf)
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log format (R13)
func TestLocalLogAppendsEachLineWithOneOAppendWrite(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	var calls []string
	prev := localLogWrite
	localLogWrite = func(fd int, b []byte) (int, error) {
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_APPEND == 0 {
			t.Errorf("write on a descriptor without O_APPEND (flags %#x, err %v)", flags, err)
		}
		calls = append(calls, string(b))
		return prev(fd, b)
	}
	t.Cleanup(func() { localLogWrite = prev })

	l := NewLocalLog(dir, LocalLogDefaultMaxBytes)
	for _, rec := range []string{`{"n":1}`, `{"n":2}`} {
		if err := l.Append(context.Background(), LocalLogTraces, []byte(rec)); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"{\"n\":1}\n", "{\"n\":2}\n"}; !slices.Equal(calls, want) {
		t.Fatalf("writes = %q, want exactly one write per line %q", calls, want)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "traces.jsonl")); string(b) != "{\"n\":1}\n{\"n\":2}\n" {
		t.Fatalf("traces.jsonl = %q", b)
	}
}

func TestLocalLogRefusesSymlinks(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string) (dir, target string)
	}{
		{"directory is a symlink", func(t *testing.T, root string) (string, string) {
			target := filepath.Join(root, "real")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "telemetry")
			if err := os.Symlink(target, dir); err != nil {
				t.Fatal(err)
			}
			return dir, target
		}},
		{"parent is a symlink", func(t *testing.T, root string) (string, string) {
			target := filepath.Join(root, "real")
			if err := os.MkdirAll(filepath.Join(target, "telemetry"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, "state")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, "state", "telemetry"), filepath.Join(target, "telemetry")
		}},
		{"active file is a symlink", func(t *testing.T, root string) (string, string) {
			dir := filepath.Join(root, "telemetry")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "elsewhere")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(target, "victim"), filepath.Join(dir, "traces.jsonl")); err != nil {
				t.Fatal(err)
			}
			return dir, target
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := localLogStderr(t)
			dir, target := c.setup(t, t.TempDir())
			err := NewLocalLog(dir, LocalLogDefaultMaxBytes).Append(context.Background(), LocalLogTraces, []byte(`{"secret":"s3cr3t"}`))
			if rule := localLogRule(t, err); rule != LocalLogRuleSymlink {
				t.Fatalf("rule = %q, want %q", rule, LocalLogRuleSymlink)
			}
			if names := localLogNames(t, target); len(names) != 0 {
				t.Fatalf("symlink target gained %v, want nothing written through the link", names)
			}
			if s := buf.String(); strings.Contains(s, "s3cr3t") || !strings.Contains(s, LocalLogRuleSymlink) {
				t.Fatalf("stderr = %q, want the rule and no content", s)
			}
		})
	}
}

func TestLocalLogRefusesForeignOwnedTargets(t *testing.T) {
	uid := os.Getuid()
	cases := []struct {
		name string
		// foreignAt is the localLogUID call (0: directory, 1: active file) that sees another user.
		foreignAt int
	}{
		{"directory owned by another user", 0},
		{"active file owned by another user", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			localLogStderr(t)
			dir := filepath.Join(t.TempDir(), "telemetry")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "traces.jsonl"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var n int
			prev := localLogUID
			localLogUID = func() int {
				defer func() { n++ }()
				if n == c.foreignAt {
					return uid + 1
				}
				return uid
			}
			t.Cleanup(func() { localLogUID = prev })
			err := NewLocalLog(dir, LocalLogDefaultMaxBytes).Append(context.Background(), LocalLogTraces, []byte(`{}`))
			if rule := localLogRule(t, err); rule != LocalLogRuleOwner {
				t.Fatalf("rule = %q, want %q", rule, LocalLogRuleOwner)
			}
			if fi, _ := os.Stat(filepath.Join(dir, "traces.jsonl")); fi.Size() != 0 {
				t.Fatalf("traces.jsonl has %d bytes, want nothing written", fi.Size())
			}
		})
	}
}

func TestLocalLogRefusesPermissiveTargets(t *testing.T) {
	cases := []struct {
		name             string
		dirMode, fileMod os.FileMode
	}{
		{"group-readable directory", 0o750, 0o600},
		{"world-searchable directory", 0o701, 0o600},
		{"group-readable active file", 0o700, 0o640},
		{"world-writable active file", 0o700, 0o602},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			localLogStderr(t)
			dir := filepath.Join(t.TempDir(), "telemetry")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			active := filepath.Join(dir, "logs.jsonl")
			if err := os.WriteFile(active, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(active, c.fileMod); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, c.dirMode); err != nil {
				t.Fatal(err)
			}
			err := NewLocalLog(dir, LocalLogDefaultMaxBytes).Append(context.Background(), LocalLogLogs, []byte(`{}`))
			if rule := localLogRule(t, err); rule != LocalLogRuleMode {
				t.Fatalf("rule = %q, want %q", rule, LocalLogRuleMode)
			}
			if fi, _ := os.Stat(active); fi.Size() != 0 {
				t.Fatalf("logs.jsonl has %d bytes, want nothing written", fi.Size())
			}
		})
	}
}

func TestLocalLogRefusesANonRegularActiveFile(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.MkdirAll(filepath.Join(dir, "metrics.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := NewLocalLog(dir, LocalLogDefaultMaxBytes).Append(context.Background(), LocalLogMetrics, []byte(`{}`))
	if err == nil {
		t.Fatal("Append into a directory named metrics.jsonl succeeded, want a refusal")
	}
}

func TestLocalLogRotatesBeforeAnAppendPastTheSegmentLimit(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	prevNow := localLogNow
	localLogNow = func() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.FixedZone("x", 3600)) }
	t.Cleanup(func() { localLogNow = prevNow })

	l := NewLocalLog(dir, 800) // S = 100
	ctx := context.Background()
	// Two 50-byte lines fill the segment exactly: no rotation.
	for _, tag := range []string{"a", "b"} {
		if err := l.Append(ctx, LocalLogTraces, localLogRecord(t, 50, tag)); err != nil {
			t.Fatal(err)
		}
	}
	if names := localLogNames(t, dir); !slices.Equal(names, []string{"traces.jsonl"}) {
		t.Fatalf("after filling the segment exactly: %v, want only traces.jsonl", names)
	}
	// The next line would take it past S: the active file is rotated first.
	if err := l.Append(ctx, LocalLogTraces, localLogRecord(t, 50, "c")); err != nil {
		t.Fatal(err)
	}
	names := localLogNames(t, dir)
	rotated := regexp.MustCompile(`^traces-20260304T040607Z-[0-9a-f]{8}\.jsonl$`)
	if len(names) != 2 || !rotated.MatchString(names[0]) || names[1] != "traces.jsonl" {
		t.Fatalf("names = %v, want traces-<UTC stamp>-<8 hex>.jsonl and traces.jsonl", names)
	}
	old, _ := os.ReadFile(filepath.Join(dir, names[0]))
	if want := string(localLogRecord(t, 50, "a")) + "\n" + string(localLogRecord(t, 50, "b")) + "\n"; string(old) != want {
		t.Fatalf("rotated file = %q, want the two earlier lines", old)
	}
	cur, _ := os.ReadFile(filepath.Join(dir, "traces.jsonl"))
	if want := string(localLogRecord(t, 50, "c")) + "\n"; string(cur) != want {
		t.Fatalf("active file = %q, want only the new line", cur)
	}
	if fi, _ := os.Stat(filepath.Join(dir, names[0])); fi.Mode().Perm() != 0o600 {
		t.Fatalf("rotated file mode = %v, want 0600", fi.Mode())
	}
}

func TestLocalLogDeletesOldestRotatedFilesByNameTimestampThenName(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Seven rotated files and one foreign *.jsonl, 100 bytes each: 800 bytes, the whole cap.
	seed := []string{
		"traces-20250101T000000Z-00000000.jsonl",
		"traces-20240101T000000Z-aaaaaaaa.jsonl",
		"metrics-20240101T000000Z-bbbbbbbb.jsonl",
		"logs-20230101T000000Z-ffffffff.jsonl",
		"logs-20250601T000000Z-11111111.jsonl",
		"metrics-20250701T000000Z-22222222.jsonl",
		"traces-20250801T000000Z-33333333.jsonl",
		"foreign.jsonl",
	}
	for _, name := range seed {
		if err := os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte("x"), 100), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := NewLocalLog(dir, 800)
	ctx := context.Background()
	appendLine := func(tag string) {
		t.Helper()
		if err := l.Append(ctx, LocalLogLogs, localLogRecord(t, 50, tag)); err != nil {
			t.Fatal(err)
		}
		if total := localLogTotal(t, dir); total > 800 {
			t.Fatalf("directory holds %d bytes, over the 800-byte cap", total)
		}
	}
	gone := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return errors.Is(err, os.ErrNotExist)
	}

	appendLine("a") // 800 + 50: the 2023 file goes.
	if !gone("logs-20230101T000000Z-ffffffff.jsonl") || gone("metrics-20240101T000000Z-bbbbbbbb.jsonl") {
		t.Fatalf("after one line: %v, want only the 2023 file deleted", localLogNames(t, dir))
	}
	appendLine("b") // 700 + 50 + 50 = 800: fits, nothing goes.
	if gone("metrics-20240101T000000Z-bbbbbbbb.jsonl") {
		t.Fatalf("a line that fits deleted a rotated file: %v", localLogNames(t, dir))
	}
	appendLine("c") // 850: of the two 2024 files the name metrics-... sorts first.
	if !gone("metrics-20240101T000000Z-bbbbbbbb.jsonl") || gone("traces-20240101T000000Z-aaaaaaaa.jsonl") {
		t.Fatalf("after the tie: %v, want metrics-2024 deleted before traces-2024", localLogNames(t, dir))
	}
	if gone("foreign.jsonl") || gone("logs.jsonl") {
		t.Fatalf("an active or foreign file was deleted: %v", localLogNames(t, dir))
	}
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Local telemetry log failures are contained (R13)
func TestLocalLogNeverDeletesAnActiveFileAndDropsWhatCannotFit(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A foreign *.jsonl fills most of the cap; it counts but is never deleted.
	if err := os.WriteFile(filepath.Join(dir, "foreign.jsonl"), bytes.Repeat([]byte("x"), 760), 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewLocalLog(dir, 800)
	if err := l.Append(context.Background(), LocalLogTraces, localLogRecord(t, 30, "a")); err != nil {
		t.Fatal(err)
	}
	err := l.Append(context.Background(), LocalLogTraces, localLogRecord(t, 30, "b"))
	if rule := localLogRule(t, err); rule != LocalLogRuleCap {
		t.Fatalf("rule = %q, want %q", rule, LocalLogRuleCap)
	}
	if total := localLogTotal(t, dir); total != 790 {
		t.Fatalf("directory holds %d bytes, want 790 (the line that did not fit dropped)", total)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "traces.jsonl")); len(b) != 30 {
		t.Fatalf("traces.jsonl holds %d bytes, want the first line kept", len(b))
	}
}

func TestLocalLogStaysWithinTheCapWritingSeveralSegments(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	const capBytes = 4096 // S = 512
	l := NewLocalLog(dir, capBytes)
	signals := []string{LocalLogTraces, LocalLogMetrics, LocalLogLogs}
	for i := range 600 {
		if err := l.Append(context.Background(), signals[i%3], localLogRecord(t, 40+i%37, fmt.Sprint(i))); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		if total := localLogTotal(t, dir); total > capBytes {
			t.Fatalf("after append %d the directory holds %d bytes, over the cap", i, total)
		}
	}
	for _, name := range []string{"traces.jsonl", "metrics.jsonl", "logs.jsonl"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("active file %s lost: %v", name, err)
		}
		if fi.Size() > 512 {
			t.Fatalf("%s holds %d bytes, past the segment limit", name, fi.Size())
		}
	}
}

func TestLocalLogDropsALineLongerThanTheSegmentLimit(t *testing.T) {
	buf := localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	l := NewLocalLog(dir, 800) // S = 100
	if err := l.Append(context.Background(), LocalLogTraces, localLogRecord(t, 100, "fits")); err != nil {
		t.Fatalf("a line of exactly S bytes: %v", err)
	}
	err := l.Append(context.Background(), LocalLogTraces, localLogRecord(t, 101, "s3cr3t"))
	if rule := localLogRule(t, err); rule != LocalLogRuleSegment {
		t.Fatalf("rule = %q, want %q", rule, LocalLogRuleSegment)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "traces.jsonl")); len(b) != 100 {
		t.Fatalf("traces.jsonl holds %d bytes, want only the line that fits", len(b))
	}
	if names := localLogNames(t, dir); len(names) != 1 {
		t.Fatalf("names = %v, want no rotation for a dropped line", names)
	}
	if strings.Contains(buf.String(), "s3cr3t") {
		t.Fatalf("stderr = %q carries content", buf)
	}
}

func TestLocalLogToleratesVanishedFiles(t *testing.T) {
	buf := localLogStderr(t)
	root := t.TempDir()
	dir := filepath.Join(root, "telemetry")
	l := NewLocalLog(dir, 800)
	ctx := context.Background()
	mustAppend := func(tag string) {
		t.Helper()
		if err := l.Append(ctx, LocalLogTraces, localLogRecord(t, 60, tag)); err != nil {
			t.Fatalf("append %s: %v", tag, err)
		}
	}
	mustAppend("a")
	mustAppend("b") // rotates "a" away
	for _, name := range localLogNames(t, dir) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	mustAppend("c") // active and rotated files vanished
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	mustAppend("d") // the whole directory vanished
	if b, _ := os.ReadFile(filepath.Join(dir, "traces.jsonl")); string(b) != string(localLogRecord(t, 60, "d"))+"\n" {
		t.Fatalf("traces.jsonl = %q, want the line written after the directory vanished", b)
	}
	if buf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", buf)
	}
}

func TestLocalLogReportsAFailureAtMostOnceWithoutContent(t *testing.T) {
	buf := localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l := NewLocalLog(dir, LocalLogDefaultMaxBytes)
	for range 3 {
		if err := l.Append(context.Background(), LocalLogTraces, []byte(`{"token":"s3cr3t"}`)); err == nil {
			t.Fatal("Append into a 0755 directory succeeded")
		}
	}
	other := NewLocalLog(filepath.Join(t.TempDir(), "x"), 800)
	_ = other.Append(context.Background(), LocalLogTraces, localLogRecord(t, 200, "s3cr3t"))
	s := buf.String()
	if strings.Count(s, "\n") != 1 {
		t.Fatalf("stderr = %q, want exactly one line for the process", s)
	}
	if !strings.Contains(s, dir) || !strings.Contains(s, LocalLogRuleMode) || strings.Contains(s, "s3cr3t") {
		t.Fatalf("stderr = %q, want the directory and rule and no content", s)
	}
}

func TestLocalLogCapZeroWritesNothing(t *testing.T) {
	buf := localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := NewLocalLog(dir, 0).Append(context.Background(), LocalLogTraces, []byte(`{}`)); err != nil {
		t.Fatalf("Append with cap 0: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cap 0 created %s (err %v)", dir, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", buf)
	}
}

func TestLocalLogRejectsInvalidInput(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	cases := []struct {
		name, dir, signal, record string
	}{
		{"relative directory", "rel/telemetry", LocalLogTraces, `{}`},
		{"unknown signal", dir, "profiles", `{}`},
		{"embedded newline", dir, LocalLogTraces, "{}\n{}"},
	}
	for _, c := range cases {
		err := NewLocalLog(c.dir, 800).Append(context.Background(), c.signal, []byte(c.record))
		if rule := localLogRule(t, err); rule != LocalLogRuleInvalid {
			t.Errorf("%s: rule = %q, want %q", c.name, rule, LocalLogRuleInvalid)
		}
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid input created %s", dir)
	}
}

func TestLocalLogLockWaitIsBounded(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := holder.Close(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()
	if err := unix.Flock(int(holder.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	prev := localLogLockWait
	localLogLockWait = 50 * time.Millisecond
	t.Cleanup(func() { localLogLockWait = prev })

	start := time.Now()
	err = NewLocalLog(dir, 800).Append(context.Background(), LocalLogTraces, []byte(`{}`))
	if rule := localLogRule(t, err); rule != LocalLogRuleLock {
		t.Fatalf("rule = %q, want %q", rule, LocalLogRuleLock)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Append waited %v for the lock, want about the 50ms bound", d)
	}

	localLogLockWait = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start = time.Now()
	err = NewLocalLog(dir, 800).Append(ctx, LocalLogTraces, []byte(`{}`))
	if rule := localLogRule(t, err); rule != LocalLogRuleLock {
		t.Fatalf("rule = %q, want %q", rule, LocalLogRuleLock)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Append waited %v past its context, want about 30ms", d)
	}
}

// localLogLockedTotal sums dir's *.jsonl while holding the writers' lock, so it sees only
// states between appends.
func localLogLockedTotal(t *testing.T, dir string) int64 {
	t.Helper()
	d, err := os.Open(dir)
	if err != nil {
		t.Errorf("open dir: %v", err)
		return 0
	}
	defer func() {
		if err := d.Close(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()
	if err := unix.Flock(int(d.Fd()), unix.LOCK_EX); err != nil {
		t.Errorf("flock: %v", err)
		return 0
	}
	defer func() { _ = unix.Flock(int(d.Fd()), unix.LOCK_UN) }()
	return localLogTotal(t, dir)
}

// runLocalLogWriters runs two writers, each its own LocalLog over dir, appending perWriter lines
// across all three signals, and returns the records they wrote.
func runLocalLogWriters(t *testing.T, dir string, capBytes int64, perWriter int, sample func()) []string {
	t.Helper()
	var wg sync.WaitGroup
	var done atomic.Bool
	written := make([][]string, 2)
	signals := []string{LocalLogTraces, LocalLogMetrics, LocalLogLogs}
	for w := range 2 {
		wg.Go(func() {
			l := NewLocalLog(dir, capBytes)
			for i := range perWriter {
				rec := fmt.Sprintf(`{"w":%d,"i":%05d,"pad":"%s"}`, w, i, strings.Repeat("y", i%23))
				if err := l.Append(context.Background(), signals[(i+w)%3], []byte(rec)); err != nil {
					t.Errorf("writer %d append %d: %v", w, i, err)
					return
				}
				written[w] = append(written[w], rec)
			}
		})
	}
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for sample != nil && !done.Load() {
			sample()
		}
	}()
	wg.Wait()
	done.Store(true)
	<-sampled
	return append(written[0], written[1]...)
}

func TestLocalLogConcurrentWritersLoseNoLine(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	const capBytes = 1 << 18 // S = 32 KiB; 2*1500 lines of ~50 bytes rotate but never reach the cap.
	written := runLocalLogWriters(t, dir, capBytes, 1500, nil)
	got := localLogLines(t, dir)
	rotated := false
	for _, name := range localLogNames(t, dir) {
		rotated = rotated || localLogRotated.MatchString(name)
	}
	if !rotated {
		t.Fatal("concurrent writers did not exercise rotation")
	}
	slices.Sort(got)
	slices.Sort(written)
	if !slices.Equal(got, written) {
		t.Fatalf("directory holds %d lines, want exactly the %d written (no line lost, torn or duplicated)", len(got), len(written))
	}
}

func TestLocalLogConcurrentWritersNeverExceedTheCap(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Widen the window between a writer's cap check and its append, where an unserialised
	// second writer would also fit its line under the cap.
	prev := localLogWrite
	localLogWrite = func(fd int, b []byte) (int, error) {
		time.Sleep(200 * time.Microsecond)
		return prev(fd, b)
	}
	t.Cleanup(func() { localLogWrite = prev })
	const capBytes = 8192 // S = 1024
	var maxSeen atomic.Int64
	runLocalLogWriters(t, dir, capBytes, 500, func() {
		if total := localLogLockedTotal(t, dir); total > maxSeen.Load() {
			maxSeen.Store(total)
		}
		time.Sleep(time.Millisecond)
	})
	if m := maxSeen.Load(); m > capBytes {
		t.Fatalf("the directory reached %d bytes, over the %d-byte cap", m, capBytes)
	}
	if total := localLogTotal(t, dir); total > capBytes {
		t.Fatalf("the directory ended at %d bytes, over the cap", total)
	}
	for _, name := range []string{"traces.jsonl", "metrics.jsonl", "logs.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("active file %s lost: %v", name, err)
		}
	}
	for _, line := range localLogLines(t, dir) {
		if !strings.HasPrefix(line, `{"w":`) || !strings.HasSuffix(line, `"}`) {
			t.Fatalf("torn line %q", line)
		}
	}
}

func TestLocalLogRotationCollisionKeepsBothSegments(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	l := NewLocalLog(dir, 800)
	first := localLogRecord(t, 60, "a")
	if err := l.Append(context.Background(), LocalLogTraces, first); err != nil {
		t.Fatal(err)
	}
	prevNow, prevRead := localLogNow, localLogRandomRead
	localLogNow = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	calls := 0
	localLogRandomRead = func(b []byte) (int, error) {
		clear(b)
		if calls > 0 {
			b[0] = 1
		}
		calls++
		return len(b), nil
	}
	t.Cleanup(func() { localLogNow, localLogRandomRead = prevNow, prevRead })
	collision := filepath.Join(dir, "traces-20260102T030405Z-00000000.jsonl")
	if err := os.WriteFile(collision, []byte("existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(context.Background(), LocalLogTraces, localLogRecord(t, 60, "b")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(collision); err != nil || string(b) != "existing\n" {
		t.Fatalf("colliding segment overwritten: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "traces-20260102T030405Z-01000000.jsonl")); err != nil || string(b) != string(first)+"\n" {
		t.Fatalf("rotated segment lost: %q, %v", b, err)
	}
}

func TestLocalLogCanceledAppendDoesNotWrite(t *testing.T) {
	localLogStderr(t)
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := NewLocalLog(dir, 800).Append(ctx, LocalLogTraces, []byte(`{}`))
	if rule := localLogRule(t, err); rule != LocalLogRuleLock {
		t.Fatalf("rule = %q, want %q", rule, LocalLogRuleLock)
	}
	if _, err := os.Stat(filepath.Join(dir, "traces.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled append created an active file: %v", err)
	}
}

// A stalled syscall must not strand exporters or launch a worker for every retry/instance.
func TestLocalLogStalledWriteBoundsCallerAndOutstandingWork(t *testing.T) {
	localLogStderr(t)
	entered, release := make(chan struct{}), make(chan struct{})
	prev := localLogWrite
	var calls atomic.Int64
	localLogWrite = func(fd int, b []byte) (int, error) {
		calls.Add(1)
		close(entered)
		<-release
		return prev(fd, b)
	}
	defer func() {
		close(release)
		localLogIO <- struct{}{}
		<-localLogIO
		localLogWrite = prev
	}()
	dir := filepath.Join(t.TempDir(), "telemetry")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- NewLocalLog(dir, 800).Append(ctx, LocalLogLogs, []byte(`{"secret":"never report"}`)) }()
	<-entered
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Append = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stalled write exceeded caller budget")
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			err := NewLocalLog(dir, 800).Append(ctx, LocalLogTraces, []byte(`{}`))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("queued Append = %v", err)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("stalled sink received %d writes, want one", n)
	}
}

func TestLocalLogFullStderrPipeBoundsCaller(t *testing.T) {
	localLogStderr(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// Fill the actual kernel pipe without blocking the test while doing so.
	fd := int(w.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	block := bytes.Repeat([]byte("x"), 4096)
	for {
		_, err := unix.Write(fd, block)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	stderr = w
	defer func() {
		// Closing the reader releases the single reporter even when the assertion fails.
		_ = r.Close()
		if localLogReportDone != nil {
			<-localLogReportDone
		}
		_ = w.Close()
	}()
	l := NewLocalLog("relative", 800)
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		start := time.Now()
		err := l.Append(ctx, LocalLogLogs, []byte(`{"secret":"never report"}`))
		cancel()
		if err == nil {
			t.Fatal("expected invalid path refusal")
		}
		if time.Since(start) > time.Second {
			t.Fatal("full stderr pipe blocked caller")
		}
	}
}

// The test executable is the child writer; no shell, external helper, or package wiring needed.
func TestLocalLogSubprocessWriter(t *testing.T) {
	dir := os.Getenv("LOTAN_LOCAL_LOG_TEST_DIR")
	if dir == "" {
		return
	}
	capBytes, err := strconv.ParseInt(os.Getenv("LOTAN_LOCAL_LOG_TEST_CAP"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	id := os.Getenv("LOTAN_LOCAL_LOG_TEST_ID")
	// Both children wait for the parent to start them together.
	for {
		if _, err := os.Stat(filepath.Join(dir, "start")); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	l := NewLocalLog(dir, capBytes)
	for i := range 1500 {
		record := fmt.Sprintf(`{"writer":%q,"i":%d,"pad":"%s"}`, id, i, strings.Repeat("x", 50))
		if err := l.Append(context.Background(), localLogSignals[i%3], []byte(record)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLocalLogSubprocessRotationAndCap(t *testing.T) {
	for _, capBytes := range []int64{1 << 19, 8192} {
		t.Run(strconv.FormatInt(capBytes, 10), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			var cmds []*exec.Cmd
			var outputs []*bytes.Buffer
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for i := range 2 {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalLogSubprocessWriter$")
				cmd.Env = append(os.Environ(), "LOTAN_LOCAL_LOG_TEST_DIR="+dir, "LOTAN_LOCAL_LOG_TEST_CAP="+strconv.FormatInt(capBytes, 10), "LOTAN_LOCAL_LOG_TEST_ID="+strconv.Itoa(i))
				out := &bytes.Buffer{}
				cmd.Stdout, cmd.Stderr = out, out
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				cmds, outputs = append(cmds, cmd), append(outputs, out)
			}
			if err := os.WriteFile(filepath.Join(dir, "start"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				for i, cmd := range cmds {
					if err := cmd.Wait(); err != nil {
						t.Errorf("child %d: %v: %s", i, err, outputs[i])
					}
				}
			}()
			// Sample consistent states while BOTH processes use the real directory flock.
			for {
				total := localLogLockedTotal(t, dir)
				if total > capBytes {
					t.Fatalf("processes reached %d bytes > cap %d", total, capBytes)
				}
				select {
				case <-done:
					goto finished
				default:
					time.Sleep(time.Millisecond)
				}
			}
		finished:
			rotated := false
			for _, name := range localLogNames(t, dir) {
				rotated = rotated || localLogRotated.MatchString(name)
			}
			if !rotated {
				t.Fatal("subprocesses did not rotate")
			}
			for _, signal := range localLogSignals {
				fi, err := os.Stat(filepath.Join(dir, signal+".jsonl"))
				if err != nil {
					t.Fatalf("active %s lost: %v", signal, err)
				}
				if fi.Size() > LocalLogSegmentLimit(capBytes) {
					t.Fatalf("active %s exceeds segment", signal)
				}
			}
			lines := localLogLines(t, dir)
			seen := make(map[string]bool)
			for _, line := range lines {
				if seen[line] {
					t.Fatalf("duplicated line %q", line)
				}
				seen[line] = true
			}
			if capBytes == 1<<19 {
				for w := range 2 {
					for i := range 1500 {
						record := fmt.Sprintf(`{"writer":%q,"i":%d,"pad":"%s"}`, strconv.Itoa(w), i, strings.Repeat("x", 50))
						if !seen[record] {
							t.Fatalf("lost/torn record %s", record)
						}
					}
				}
				if len(lines) != 3000 {
					t.Fatalf("got %d lines, want 3000", len(lines))
				}
			} else if localLogTotal(t, dir) > capBytes {
				t.Fatal("final cap exceeded")
			}
		})
	}
}
