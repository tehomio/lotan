package limits

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// writeFile creates parents and writes bytes, failing the test on any error.
func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestReadCgroupSurvivesNonUTF8BytesWithoutRaising: cgroup path components may
// contain arbitrary non-UTF-8 bytes. Repro: /proc/<pid>/cgroup containing
// "0::/\xff\xfe bad\n". That must collapse to an empty map exactly like a
// missing file — not propagate out of the read-back and kill the pane.
// readCgroup takes root precisely so this is reachable without touching the
// real /proc.
//
// readCgroup needs an EXPLICIT utf8.Valid check here, because os.ReadFile
// hands the bytes back happily. Without it the read-back would go on to
// classify a limit against an undecodable path.
//
// Root-proof: nothing here depends on uid.
func TestReadCgroupSurvivesNonUTF8BytesWithoutRaising(t *testing.T) {
	root := t.TempDir()
	// The invisible bytes are written as escapes on purpose: a raw \xff in
	// source is invisible to a reader and to most editors.
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/\xff\xfe bad\n"))

	result := readCgroup(123, "", root)

	if len(result) != 0 {
		t.Fatalf("readCgroup = %v, want an empty map", result)
	}
}

// TestReadCgroupSurvivesNonUTF8InAControlFile is the same collapse for the
// control-file read. An implementation that only checked the /proc line
// would decode a control file's bytes into replacement characters and hand
// the read-back a memory.high it can neither parse nor recognise.
//
// Root-proof: nothing here depends on uid.
func TestReadCgroupSurvivesNonUTF8InAControlFile(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/tevel-worker-x.scope\n"))
	writeFile(t, filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "tevel-worker-x.scope", "memory.high"), []byte("85899\xff34592"))

	result := readCgroup(123, "tevel-worker-x", root)

	if len(result) != 0 {
		t.Fatalf("readCgroup = %v, want an empty map", result)
	}
}

// TestReadCgroupCollapsesWhenProcIsMissingEntirely is the plain "the process is
// gone" case — the most ordinary way this seam fails in production.
func TestReadCgroupCollapsesWhenProcIsMissingEntirely(t *testing.T) {
	if result := readCgroup(123, "", t.TempDir()); len(result) != 0 {
		t.Fatalf("readCgroup = %v, want an empty map", result)
	}
}

// TestReadCgroupCollapsesWithoutAV2Line covers a hierarchy that is not cgroup
// v2: no line starts with "0::", so there is no path to read against, and
// readCgroup returns an empty map rather than reading /sys/fs/cgroup's root.
func TestReadCgroupCollapsesWithoutAV2Line(t *testing.T) {
	for name, content := range map[string]string{
		"cgroup v1 only":  "12:memory:/user.slice\n11:cpu:/user.slice\n",
		"empty v2 path":   "0::\n",
		"an empty file":   "",
		"whitespace only": "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte(content))

			if result := readCgroup(123, "", root); len(result) != 0 {
				t.Fatalf("readCgroup = %v, want an empty map", result)
			}
		})
	}
}

// TestReadCgroupTakesTheFirstV2Line pins that the scan stops at the first
// "0::" line rather than letting a later one win. A real /proc/<pid>/cgroup on
// a hybrid host carries v1 lines around the v2 one, and "last match wins" is
// the plausible transcription that a single-line fixture never distinguishes.
func TestReadCgroupTakesTheFirstV2Line(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"),
		[]byte("1:name=systemd:/first\n0::/the/real/one\n0::/a/later/decoy\n"))

	result := readCgroup(123, "", root)

	if result["cgroup"] != "/the/real/one" {
		t.Fatalf("cgroup = %q, want %q", result["cgroup"], "/the/real/one")
	}
}

// TestReadCgroupReadsTheRealControlFilesThatExist: every other test in this
// suite injects ReadCgroup directly, so the actual production body — the "0::"
// prefix strip, the proc-cgroup-to-sys-fs-cgroup path join, and the per-key file
// reads — had no positive-path coverage at all. Build a real fake filesystem and
// read it for real.
func TestReadCgroupReadsTheRealControlFilesThatExist(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/tevel-worker-x.scope\n"))
	scope := filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "tevel-worker-x.scope")
	writeFile(t, filepath.Join(scope, "memory.high"), []byte("8589934592"))
	writeFile(t, filepath.Join(scope, "memory.swap.max"), []byte("0"))
	// memory.max deliberately absent — not every key need exist.

	result := readCgroup(123, "", root)

	want := map[string]string{
		"cgroup":          "/user.slice/tevel-worker-x.scope",
		"memory.high":     "8589934592",
		"memory.swap.max": "0",
	}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("readCgroup = %v, want %v", result, want)
	}
}

// TestReadCgroupStripsTheControlFileValue pins the .strip() on each value: the
// kernel writes a trailing newline into every control file, and a memory.high
// of "8589934592\n" fails the read-back's exact-match classification for a
// limit that is in force.
func TestReadCgroupStripsTheControlFileValue(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/tevel-worker-x.scope\n"))
	scope := filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "tevel-worker-x.scope")
	writeFile(t, filepath.Join(scope, "memory.high"), []byte("  8589934592\n"))

	if got := readCgroup(123, "", root)["memory.high"]; got != "8589934592" {
		t.Fatalf("memory.high = %q, want %q", got, "8589934592")
	}
}

// TestReadCgroupReportsTheScopeEvenWithNoControlFilesAtAll is the headline case.
// On a real undelegated host the scope directory exists but has no memory.*
// files whatsoever. If readCgroup returned an empty map here instead of
// {"cgroup": path}, the read-back's "not actual" check would treat this as
// "process gone" and report UNKNOWN — silently converting the top acceptance
// criterion (an undelegated scope must be DROPPED) into the false-quiet "we
// don't know" outcome. That is exactly the drop/unknown fold this package
// forbids, and this is the test that stands between them.
func TestReadCgroupReportsTheScopeEvenWithNoControlFilesAtAll(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/tevel-worker-x.scope\n"))
	if err := os.MkdirAll(filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "tevel-worker-x.scope"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// No control files created at all.

	result := readCgroup(123, "", root)

	want := map[string]string{"cgroup": "/user.slice/tevel-worker-x.scope"}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("readCgroup = %v, want %v", result, want)
	}
}

// nestedLeafHost builds a host where the process sits one level BELOW its own
// scope.
//
// The cgroup-v2 no-internal-processes layout the own-scope check accepts: the
// limit lives on tevel-worker-x.scope, and the process itself is in the leaf
// cgroup underneath it, whose own memory.high is the kernel default because a
// control file only ever reports its cgroup's LOCAL setting.
func nestedLeafHost(t *testing.T, root string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/tevel-worker-x.scope/leaf\n"))
	scope := filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "tevel-worker-x.scope")
	writeFile(t, filepath.Join(scope, "memory.high"), []byte("8589934592"))
	writeFile(t, filepath.Join(scope, "leaf", "memory.high"), []byte("max"))
}

// TestReadCgroupReadsTheScopeNotTheLeafTheProcessSitsIn: reading the pid's own
// leaf misreports an enforced limit. cgroup v2 control files report a cgroup's
// LOCAL setting and never a limit inherited from an ancestor, so the leaf says
// "max" while the scope one level up carries the real 8G. Reading the leaf tells
// the journal the limit is "still the kernel default" for a limit that is fully
// in force — the cries-wolf failure this package's own comments forbid.
func TestReadCgroupReadsTheScopeNotTheLeafTheProcessSitsIn(t *testing.T) {
	root := t.TempDir()
	nestedLeafHost(t, root)

	result := readCgroup(123, "tevel-worker-x", root)

	// The membership path stays the pid's own — the read-back matches and
	// reports on that verbatim — while the value comes from the scope owning
	// the limit.
	if got, want := result["cgroup"], "/user.slice/tevel-worker-x.scope/leaf"; got != want {
		t.Errorf("cgroup = %q, want %q", got, want)
	}
	if got, want := result["memory.high"], "8589934592"; got != want {
		t.Errorf("memory.high = %q, want %q (the leaf's own %q would be the misreport)", got, want, "max")
	}
}

// TestReadCgroupNeverWalksAboveItsOwnScope: the walk-up must stop AT
// <unit>.scope, never keep climbing. An ancestor of the scope routinely carries
// its own memory.high — a user-1000.slice with a per-user cap is ordinary.
// Climbing past the matched component would report that ancestor's limit as this
// pane's: a false APPLIED, which is worse than the false DROPPED the walk-up
// removed.
func TestReadCgroupNeverWalksAboveItsOwnScope(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user-1000.slice/tevel-worker-x.scope\n"))
	slice := filepath.Join(root, "sys", "fs", "cgroup", "user-1000.slice")
	if err := os.MkdirAll(filepath.Join(slice, "tevel-worker-x.scope"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(slice, "memory.high"), []byte("1073741824"))
	// The scope itself is undelegated: no control files at all.

	result := readCgroup(123, "tevel-worker-x", root)

	want := map[string]string{"cgroup": "/user-1000.slice/tevel-worker-x.scope"}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("readCgroup = %v, want %v — the ancestor's 1073741824 must not be reported as this pane's", result, want)
	}
}

// TestReadCgroupFallsBackToTheLeafForAUnitNotInThePath: no match means no
// walk-up — the leaf is all there is to read. The read-back refuses to classify
// such a read anyway, so this pins only that a non-matching unit degrades to the
// previous behaviour rather than to {} or a path built from a truncated
// component list.
func TestReadCgroupFallsBackToTheLeafForAUnitNotInThePath(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc", "123", "cgroup"), []byte("0::/user.slice/session-2.scope\n"))
	writeFile(t, filepath.Join(root, "sys", "fs", "cgroup", "user.slice", "session-2.scope", "memory.high"), []byte("1073741824"))

	result := readCgroup(123, "tevel-worker-x", root)

	want := map[string]string{
		"cgroup":      "/user.slice/session-2.scope",
		"memory.high": "1073741824",
	}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("readCgroup = %v, want %v", result, want)
	}
}

// TestScopeDirMatchesWholeComponentsOnly pins the exact-component equality
// scopeDir's doc comment insists on. A prefix or substring match would find a
// colliding SIBLING unit — "tevel-worker-x2.scope" starts with the same text as
// "tevel-worker-x" — and would then read another pane's limits as this one's.
func TestScopeDirMatchesWholeComponentsOnly(t *testing.T) {
	for _, tc := range []struct {
		name, cgroupPath, unit, want string
	}{
		{
			name:       "exact component",
			cgroupPath: "/user.slice/tevel-worker-x.scope/leaf",
			unit:       "tevel-worker-x",
			want:       "/root/sys/fs/cgroup/user.slice/tevel-worker-x.scope",
		},
		{
			name:       "a sibling whose name merely starts the same is not a match",
			cgroupPath: "/user.slice/tevel-worker-x2.scope/leaf",
			unit:       "tevel-worker-x",
			want:       "/root/sys/fs/cgroup/user.slice/tevel-worker-x2.scope/leaf",
		},
		{
			name:       "a component that merely contains the scope is not a match",
			cgroupPath: "/user.slice/pre-tevel-worker-x.scope-post",
			unit:       "tevel-worker-x",
			want:       "/root/sys/fs/cgroup/user.slice/pre-tevel-worker-x.scope-post",
		},
		{
			name:       "an empty unit never walks up",
			cgroupPath: "/user.slice/tevel-worker-x.scope/leaf",
			unit:       "",
			want:       "/root/sys/fs/cgroup/user.slice/tevel-worker-x.scope/leaf",
		},
		{
			name:       "the scope itself is the leaf",
			cgroupPath: "/user.slice/tevel-worker-x.scope",
			unit:       "tevel-worker-x",
			want:       "/root/sys/fs/cgroup/user.slice/tevel-worker-x.scope",
		},
		{
			name:       "the first matching component wins, not the last",
			cgroupPath: "/tevel-worker-x.scope/a/tevel-worker-x.scope",
			unit:       "tevel-worker-x",
			want:       "/root/sys/fs/cgroup/tevel-worker-x.scope",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scopeDir("/root", tc.cgroupPath, tc.unit); got != tc.want {
				t.Fatalf("scopeDir = %q, want %q", got, tc.want)
			}
		})
	}
}
