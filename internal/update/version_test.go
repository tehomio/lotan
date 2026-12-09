package update

import (
	"errors"
	"testing"
)

func TestParseVersion(t *testing.T) {
	for _, s := range []string{"1.2.3", "0.0.0-push.abc1234", "1.0.0-rc.1"} {
		v, err := ParseVersion(s)
		if err != nil || v.String() != s {
			t.Errorf("ParseVersion(%q) = %v, %v", s, v, err)
		}
	}
	if v, _ := ParseVersion("1.0.0-rc.1"); !v.Prerelease() {
		t.Error("rc.1 should be a prerelease")
	}
	for _, s := range []string{"dev", "1.2", "v1.2.3", " 1.2.3", "1.2.3\n", "1.2.3-", "1.2.3-a..b", "99999999999999999999.0.0"} {
		if _, err := ParseVersion(s); !errors.Is(err, ErrDevBuild) {
			t.Errorf("ParseVersion(%q) err = %v, want ErrDevBuild", s, err)
		}
	}
	if WatchEligible("dev") || !WatchEligible("1.2.3") {
		t.Error("WatchEligible wrong")
	}
}

func TestCompare(t *testing.T) {
	order := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2",
		"1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.9.0", "1.10.0", "2.0.0"}
	for i, a := range order {
		for j, b := range order {
			va, _ := ParseVersion(a)
			vb, _ := ParseVersion(b)
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := Compare(va, vb); got != want {
				t.Errorf("Compare(%s,%s) = %d, want %d", a, b, got, want)
			}
		}
	}
}
