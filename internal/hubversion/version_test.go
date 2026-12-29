package hubversion

import "testing"

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Leading-`v` normalization in hub version admission
func TestCompareOrdersReleaseVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1},
		{"1.2.3", "1.2.3", 0},
		{"0.9.9", "1.0.0", -1},
		{"1.2.4-nightly.20260101120000.abc1234", "1.2.4", -1},
		{"1.2.4-nightly.20260101120000.abc1234", "1.2.3", 1},
		{"1.2.4-nightly.20260101120000", "1.2.4-nightly.20260102000000", -1},
		{"1.2.4-nightly.20260101120000.abc1234", "1.2.4-nightly.20260101120000.fff0000", 0},
		{"v0.8.0", "0.8.0", 0},
		{"v0.8.0-nightly.20260101120000.abc1234", "v0.8.0", -1},
	}
	for _, c := range cases {
		got, ok := Compare(c.a, c.b)
		if !ok || got != c.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, true", c.a, c.b, got, ok, c.want)
		}
	}
}

func TestCompareRejectsNonReleaseVersions(t *testing.T) {
	for _, v := range []string{
		"dev", "", "vv1.2.3", "V1.2.3", "0.0.0-push.abc1234", "1.2.3.abc1234",
		"1.2", "99999999999999999999.0.0",
	} {
		if _, ok := Compare(v, "1.0.0"); ok {
			t.Errorf("Compare(%q, 1.0.0) parsed; want ok=false", v)
		}
		if _, ok := Compare("1.0.0", v); ok {
			t.Errorf("Compare(1.0.0, %q) parsed; want ok=false", v)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Leading-`v` normalization in hub version admission
func TestAdmits(t *testing.T) {
	cases := []struct {
		minimum, client string
		want            bool
	}{
		{"0.9.0", "v0.8.0", false},
		{"1.2.0", "1.1.9", false},
		{"1.2.0", "1.2.0-nightly.20260101120000.abc1234", false},
		{"1.2.0", "1.2.0", true},
		{"1.2.0", "1.3.0", true},
		{"1.2.0", "dev", true},
		{"garbage", "0.0.1", true},
	}
	for _, c := range cases {
		if got := Admits(c.minimum, c.client); got != c.want {
			t.Errorf("Admits(%q, %q) = %v; want %v", c.minimum, c.client, got, c.want)
		}
	}
}
