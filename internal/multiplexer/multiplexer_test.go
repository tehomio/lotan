package multiplexer

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

func TestTabIDJournalValueKeepsZellijIntegers(t *testing.T) {
	cases := []struct {
		in   TabID
		want any
	}{
		{"3", int64(3)},
		{"w1:t2", "w1:t2"},
		{"", ""},
		{"03", int64(3)},
		{"g1:t2", "g1:t2"},
		{"99999999999999999999", "99999999999999999999"},
		{"-3", "-3"},
	}
	for _, c := range cases {
		got := TabIDJournalValue(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("TabIDJournalValue(%q) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestDecimalTabIDAcceptsOnlyInt64Digits(t *testing.T) {
	cases := []struct {
		in   TabID
		n    int64
		isOK bool
	}{
		{"0", 0, true},
		{"42", 42, true},
		{"03", 3, true},
		{"9223372036854775807", 9223372036854775807, true},
		{"9223372036854775808", 0, false},
		{"", 0, false},
		{"-1", 0, false},
		{"+1", 0, false},
		{" 1", 0, false},
		{"1 ", 0, false},
		{"w1:t2", 0, false},
		{"\u0661", 0, false},
	}
	for _, c := range cases {
		n, ok := DecimalTabID(c.in)
		if n != c.n || ok != c.isOK {
			t.Errorf("DecimalTabID(%q) = %d, %v; want %d, %v", c.in, n, ok, c.n, c.isOK)
		}
		_, journalsInt := TabIDJournalValue(c.in).(int64)
		if journalsInt != c.isOK {
			t.Errorf("TabIDJournalValue(%q) journals int64 = %v, want %v (must agree with DecimalTabID)",
				c.in, journalsInt, c.isOK)
		}
	}
}

func TestSnapshotGroupNamedStripsMarkersAndPicksLowest(t *testing.T) {
	markers := []string{"[NEEDS INPUT]", "[BLOCKED]"}
	s := Snapshot{Groups: []GroupInfo{
		{Group: "g3", Name: "Rust [NEEDS INPUT]", Position: 3},
		{Group: "g1", Name: "  rust ", Position: 1},
		{Group: "g2", Name: "Agentic", Position: 2},
		{Group: "g4", Name: "Rust", Position: 1},
	}}
	cases := []struct {
		name  string
		want  GroupID
		count int
	}{
		{"Rust", "g1", 3},
		{"RUST [BLOCKED]", "g1", 3},
		{"Agentic", "g2", 1},
		{"Other", "", 0},
		{"", "", 0},
		{"[BLOCKED]", "", 0},
	}
	for _, c := range cases {
		g, n := s.GroupNamed(c.name, markers)
		if g.Group != c.want || n != c.count {
			t.Errorf("GroupNamed(%q) = (%v, %d), want (%q, %d)", c.name, g, n, c.want, c.count)
		}
		if c.count == 0 && g != (GroupInfo{}) {
			t.Errorf("GroupNamed(%q) with no match should be the zero GroupInfo, got %v", c.name, g)
		}
	}
}

func TestSnapshotLookupsNeverFindTheEmptyID(t *testing.T) {
	s := Snapshot{
		Panes: []PaneInfo{
			{PaneID: "", TabID: "", IsWorkerCandidate: true},
			{PaneID: "a", TabID: "t1", IsWorkerCandidate: true},
			{PaneID: "b", TabID: "t1", IsWorkerCandidate: false},
			{PaneID: "c", TabID: "t1", IsWorkerCandidate: true},
			{PaneID: "d", TabID: "t2", IsWorkerCandidate: true},
		},
		Tabs: []TabInfo{
			{TabID: "", Group: "g"},
			{TabID: "t1", Group: "g"},
			{TabID: "t2", Group: ""},
			{TabID: "t3", Group: "g"},
		},
	}
	if _, ok := s.Pane(""); ok {
		t.Error("Pane(\"\") found something")
	}
	if _, ok := s.Tab(""); ok {
		t.Error("Tab(\"\") found something")
	}
	if got := s.PanesInTab(""); got != nil {
		t.Errorf("PanesInTab(\"\") = %v, want nil", got)
	}
	if p, ok := s.Pane("c"); !ok || p.TabID != "t1" {
		t.Errorf("Pane(c) = %v, %v", p, ok)
	}
	if tb, ok := s.Tab("t2"); !ok || tb.TabID != "t2" {
		t.Errorf("Tab(t2) = %v, %v", tb, ok)
	}
	var ids []string
	for _, p := range s.PanesInTab("t1") {
		ids = append(ids, p.PaneID)
	}
	if !reflect.DeepEqual(ids, []string{"a", "c"}) {
		t.Errorf("PanesInTab(t1) = %v, want [a c]", ids)
	}
	var tabs []TabID
	for _, tb := range s.TabsInGroup("g") {
		tabs = append(tabs, tb.TabID)
	}
	if !reflect.DeepEqual(tabs, []TabID{"", "t1", "t3"}) {
		t.Errorf("TabsInGroup(g) = %v", tabs)
	}
	if got := s.TabsInGroup(""); len(got) != 1 || got[0].TabID != "t2" {
		t.Errorf("TabsInGroup(\"\") = %v, want the ungrouped t2", got)
	}
}

func TestLaunchSafeTable(t *testing.T) {
	bad := []string{"\x00", "\x03", "\x15", "\x1b[201~", "\r", "\n", "\x7f", "a\u0085b", "a\u009bb", "a\u0080b", "a\u009fb", "a\x1fb",
		// A raw, undecodable 0x80-0x9F byte is the 8-bit form of a C1
		// control (0x9B is CSI); ranging over it yields U+FFFD, so it must
		// be caught as a byte, not as a rune.
		"a\x9bb", "\x80", "\x9f", "\xe2\x80"}
	for _, x := range bad {
		err := LaunchSafe([]string{"wrapper", x, "ok"}, "/tmp")
		if err == nil {
			t.Errorf("LaunchSafe accepted %q", x)
			continue
		}
		if !errors.Is(err, errs.ErrHerdr) {
			t.Errorf("%q: error is not ErrHerdr: %v", x, err)
		}
		if !strings.Contains(err.Error(), "argv[1]") {
			t.Errorf("%q: message %q does not name argv[1]", x, err.Error())
		}
		if strings.Contains(err.Error(), x) {
			t.Errorf("%q: message echoes the offending bytes", x)
		}
	}
	// Printable neighbours of the control ranges must be accepted, so a
	// too-wide bound dies as surely as a too-narrow one.
	// U+0100 and U+0120 encode with 0x80 and 0xA0 continuation bytes, a real
	// U+FFFD is accepted, and an undecodable byte outside 0x80-0x9F (0xA0,
	// 0xFF) is not a C1 control in any 8-bit set, so it is not refused.
	for _, ok := range []string{" ", "a b", "~", "\u00a0", "a\u00a0b", "\u00a1", "\u0100", "\u0120", "\ufffd", "a\xa0b", "\xff"} {
		if err := LaunchSafe([]string{"w", ok}, "/tmp"); err != nil {
			t.Errorf("LaunchSafe refused %q: %v", ok, err)
		}
		if err := LaunchSafe([]string{"w"}, "/tmp/"+ok); err != nil {
			t.Errorf("LaunchSafe refused cwd %q: %v", ok, err)
		}
	}
	err := LaunchSafe([]string{"w"}, "/tmp/x\ty")
	if err == nil || !strings.Contains(err.Error(), "cwd") {
		t.Errorf("cwd with a tab: err = %v", err)
	} else if !errors.Is(err, errs.ErrHerdr) || strings.Contains(err.Error(), "\t") || strings.Contains(err.Error(), "/tmp") {
		t.Errorf("cwd error echoes the offending bytes: %q", err.Error())
	}
	if err := LaunchSafe([]string{"é a'b\\c", "--flag=x y"}, "/tmp/dir with space"); err != nil {
		t.Errorf("clean launch refused: %v", err)
	}
	if err := LaunchSafe(nil, ""); err != nil {
		t.Errorf("empty launch refused: %v", err)
	}
	// A non-empty cwd must be absolute; it is typed as "cd <cwd> && ".
	for _, rel := range []string{"rel", "./rel", "../rel", "-", "-P", "~/x"} {
		err := LaunchSafe([]string{"w"}, rel)
		if err == nil || !errors.Is(err, errs.ErrHerdr) || !strings.Contains(err.Error(), "not an absolute path") {
			t.Errorf("relative cwd %q: err = %v, want an ErrHerdr absolute-path refusal", rel, err)
		} else if strings.Contains(err.Error(), rel) {
			t.Errorf("relative cwd %q: message echoes the cwd: %q", rel, err.Error())
		}
	}
	// A cwd control character is named before its relativity.
	if err := LaunchSafe([]string{"w"}, "rel\n"); err == nil || !strings.Contains(err.Error(), "control character") {
		t.Errorf("relative cwd with a control byte: err = %v, want the control-character refusal", err)
	}
	// argv is checked before cwd; the first offending index wins.
	err = LaunchSafe([]string{"a", "b\n", "c\n"}, "d\n")
	if err == nil || !strings.Contains(err.Error(), "argv[1]") {
		t.Errorf("first offending index should win, got %v", err)
	}
}

func TestGroupInfoNamedAs(t *testing.T) {
	markers := []string{"[NEEDS INPUT]", "[BLOCKED]"}
	cases := []struct {
		name, query string
		want        bool
	}{
		{"Rust [NEEDS INPUT]", "Rust", true},
		{"  rust ", "RUST [BLOCKED]", true},
		{"Agentic", "Rust", false},
		{"Rust", "", false},
		{"Rust", "[BLOCKED]", false},
		{"", "", false},
		{"Rust-slaves", "Rust", false},
	}
	for _, c := range cases {
		if got := (GroupInfo{Name: c.name}).NamedAs(c.query, markers); got != c.want {
			t.Errorf("GroupInfo{%q}.NamedAs(%q) = %v, want %v", c.name, c.query, got, c.want)
		}
	}
}
