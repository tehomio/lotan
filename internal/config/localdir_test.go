package config

import (
	"slices"
	"testing"
)

func TestFoldsOntoLocalConfigDir(t *testing.T) {
	yes := []string{
		".scheduler", ".SCHEDULER", ".Scheduler", ".\u017fcheduler", ".\u017fCHEDULER",
		".sched\u200duler", "\u200b.scheduler", ".scheduler\ufeff", ".s\u00adcheduler",
		".sch\u2060eduler", ".schedule\ufe0fr", ".sche\u034fduler", ".schedul\U000E0001er",
		".scheduler.", ".scheduler ", ".scheduler. . ", ".scheduler\u200d.",
		".scheduler:stream", ".scheduler::$INDEX_ALLOCATION", ".SCHEDULER .:x",
		"SCHEDU~1", "schedu~4", "Sched~12", "S~999999", "sc~9",
		// Hash-style aliases (Windows hash fallback, Samba hash2): any ASCII
		// name of at most 8 bytes containing `~` (tevel-m9zu6.150).
		"SC1A2B~1", "_ABCDE~F", "S~9ZZ", "SCHEDU~0", "SCHED~01", "SCHEDU~", "~1", "SCHEDX~1",
		"PROGRA~1", "SC~1.TXT", "~", "SCHED~1.",
	}
	no := []string{
		"", ".", "scheduler", ".sched", ".schedule", ".schedulerx", ".schedulers", "x.scheduler",
		". scheduler", " .scheduler", ".scheduler.x", ".scheduler/x",
		".s\u0441heduler", ".sch\u0435duler", ".\uff53cheduler", ".\U0001D42Ccheduler",
		".sche\u0301duler", ".sch\u00e9duler", ".sched\xffuler", ".scheduler\xff",
		"SCHEDUL~1", "SCHEDU~01", "SCHEDU~12", "SCHEDU~1x", "\u017fCHEDU~1", "SCHEDU-1", ".SCHEDU~1",
		"SC1A2B1", "_ABCDE~FG", "SC~1.TXTX",
	}
	for _, s := range yes {
		if !FoldsOntoLocalConfigDir(s) {
			t.Errorf("FoldsOntoLocalConfigDir(%+q) = false; want true", s)
		}
	}
	for _, s := range no {
		if FoldsOntoLocalConfigDir(s) {
			t.Errorf("FoldsOntoLocalConfigDir(%+q) = true; want false", s)
		}
	}
}

func TestTrackedLocalConfigDirEntries(t *testing.T) {
	listing := ".scheduler/config.toml\x00.\u017fcheduler/a\x00.\u017fcheduler/b\x00SCHEDU~1\x00README.md\x00" +
		".schedulerx/n\x00x/.scheduler/config.toml\x00.scheduler. \x00"
	want := []string{".scheduler", ".scheduler. ", ".\u017fcheduler", "SCHEDU~1"}
	if got := TrackedLocalConfigDirEntries(listing, ""); !slices.Equal(got, want) {
		t.Errorf("got %+q; want %+q", got, want)
	}
	for _, l := range []string{"", "README.md\x00go/x\x00"} {
		if got := TrackedLocalConfigDirEntries(l, ""); got != nil {
			t.Errorf("TrackedLocalConfigDirEntries(%+q) = %+q; want nil", l, got)
		}
	}
}

// tevel-m9zu6.149: with repoRoot below the work-tree top, the listing is from
// the top and every parent component must fold onto repoRoot's own.
func TestTrackedLocalConfigDirEntriesBelowTheTop(t *testing.T) {
	listing := "a/b/.scheduler/config.toml\x00A/B/.SCHEDULER/x\x00\u017f/\u0062/.scheduler/y\x00" +
		"a./b /.scheduler\x00a\u200b/B:x/SCHEDU~1/z\x00" +
		".scheduler/config.toml\x00a/.scheduler/x\x00a/b/c/.scheduler/x\x00ax/b/.scheduler/x\x00" +
		"a/b\x00a/b/.schedulerx/x\x00\u0430/b/.scheduler/x\x00"
	want := []string{"A/B/.SCHEDULER", "a./b /.scheduler", "a/b/.scheduler", "a\u200b/B:x/SCHEDU~1"}
	if got := TrackedLocalConfigDirEntries(listing, "a/b/"); !slices.Equal(got, want) {
		t.Errorf("got %+q; want %+q", got, want)
	}
	// "s" is the parent here: U+017F folds onto it.
	if got := TrackedLocalConfigDirEntries("\u017f/.scheduler/x\x00", "s/"); !slices.Equal(got, []string{"\u017f/.scheduler"}) {
		t.Errorf("long s parent: got %+q", got)
	}
}

func TestFoldsOntoComponent(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		want         bool
	}{
		{"sub", "sub", true}, {"SUB", "sub", true}, {"\u017fub", "sub", true}, {"sub.", "sub", true},
		{"sub ", "sub", true}, {"s\u200bub", "sub", true}, {"sub:x", "sub", true}, {"Sub", "s\u200bub", true},
		{"SUBDIR~1", "subdirectory", true}, {"subd~3", "sub.directory", true}, {"MY~1", "my dir", true},
		{"SUBDIR~0", "subdirectory", true}, {"SUBX~1", "subdirectory", true}, {"_ABCDE~F", "my dir", true},
		{"X~1", "file.text", true}, {"X~1", "a+b", true}, {"X~1", ".dir", true},
		{"subx", "sub", false}, {"su", "sub", false}, {"\u0441ub", "sub", false},
		{"SUBDIRE~1", "subdirectory", false}, {"SUBDIR~1", "sub", false}, {"X~1", "FILE.TXT", false},
		{"X~1", "subdir", false}, {"X~1y", "subdir", false},
	} {
		if got := foldsOntoComponent(tc.name, tc.target); got != tc.want {
			t.Errorf("foldsOntoComponent(%+q, %+q) = %v; want %v", tc.name, tc.target, got, tc.want)
		}
	}
}

func TestParseLocalConfigProbe(t *testing.T) {
	for _, tc := range []struct {
		stdout string
		want   LocalConfigProbe
		ok     bool
	}{
		{"true\n\n\n", LocalConfigProbe{InsideWorkTree: true}, true},
		{"true\n../../\na/b/\n", LocalConfigProbe{InsideWorkTree: true, CDUp: "../../", Prefix: "a/b/"}, true},
		{"true\n../\nn\nl/\n", LocalConfigProbe{InsideWorkTree: true, CDUp: "../", Prefix: "n\nl/"}, true},
		{"false\n\n", LocalConfigProbe{}, true},
		{"false\n", LocalConfigProbe{}, true},
		{"true\n", LocalConfigProbe{}, false},
		{"true\n\n", LocalConfigProbe{}, false},
		{"true\n../\n\n", LocalConfigProbe{}, false},
		{"true\n\na/\n", LocalConfigProbe{}, false},
		{"true\n../../\na/\n", LocalConfigProbe{}, false},
		{"true\n../\na\n", LocalConfigProbe{}, false},
		{"true\n..\na/\n", LocalConfigProbe{}, false},
		{"true\n../../\na//\n", LocalConfigProbe{}, false},
		{"true\n../\na/", LocalConfigProbe{}, false},
	} {
		got, ok := ParseLocalConfigProbe(tc.stdout)
		if got != tc.want || ok != tc.ok {
			t.Errorf("ParseLocalConfigProbe(%+q) = %+v, %v; want %+v, %v", tc.stdout, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLocalConfigListingArgv(t *testing.T) {
	if got, want := LocalConfigListingArgv("/r", ""), []string{"git", "-C", "/r", "ls-files", "-z"}; !slices.Equal(got, want) {
		t.Errorf("at the top: got %q; want %q", got, want)
	}
	if got, want := LocalConfigListingArgv("/r/a", "../"), []string{"git", "-C", "/r/a", "-C", "../", "ls-files", "-z"}; !slices.Equal(got, want) {
		t.Errorf("below the top: got %q; want %q", got, want)
	}
}
