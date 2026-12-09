package update

import (
	"strings"
	"testing"
)

func TestParseChannel(t *testing.T) {
	for in, want := range map[string]Channel{"stable": ChannelStable, "nightly": ChannelNightly} {
		if got, err := ParseChannel(in); err != nil || got != want {
			t.Errorf("ParseChannel(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "Stable", "NIGHTLY", " nightly", "beta"} {
		_, err := ParseChannel(in)
		if err == nil {
			t.Errorf("ParseChannel(%q) accepted", in)
			continue
		}
		for _, w := range []string{`"` + in + `"`, `"stable"`, `"nightly"`} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("ParseChannel(%q) error %q lacks %s", in, err, w)
			}
		}
	}
}

func TestIsNightly(t *testing.T) {
	cases := map[string]bool{
		"0.4.1-nightly.20261009031500.abc1234":   true,
		"1.0.0-nightly.20261009031500.0123456":   true,
		"0.4.1":                                  false,
		"0.4.1-rc.1":                             false,
		"0.4.1-nightly":                          false,
		"0.4.1-nightly.2026100903150.abc1234":    false,
		"0.4.1-nightly.20261009031500.ABC1234":   false,
		"0.4.1-nightly.20261009031500.abc123":    false,
		"0.4.1-nightly.20261009031500.abc1234.x": false,
		"0.4.1-push.abc1234":                     false,
	}
	for in, want := range cases {
		v, err := ParseVersion(in)
		if err != nil {
			t.Fatalf("ParseVersion(%q): %v", in, err)
		}
		if got := IsNightly(v); got != want {
			t.Errorf("IsNightly(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNightlyOrdering(t *testing.T) {
	chains := [][]string{
		{"0.4.0", "0.4.1-nightly.20261009031500.abc1234", "0.4.1"},
		{"0.4.1-nightly.20261009031500.fffffff", "0.4.1-nightly.20261010000000.0000000"},
		{"0.4.1-nightly.20261010000000.0000000", "0.4.2-nightly.20261009031500.abc1234"},
	}
	for _, c := range chains {
		for i := 0; i+1 < len(c); i++ {
			lo, err1 := ParseVersion(c[i])
			hi, err2 := ParseVersion(c[i+1])
			if err1 != nil || err2 != nil {
				t.Fatal(err1, err2)
			}
			if Compare(lo, hi) >= 0 || Compare(hi, lo) <= 0 {
				t.Errorf("want %s < %s", c[i], c[i+1])
			}
		}
	}
}
