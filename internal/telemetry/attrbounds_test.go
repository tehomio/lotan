package telemetry

import (
	"strings"
	"testing"
)

func TestAttrBoundsPreserveWhitespaceAndCountUnion(t *testing.T) {
	local := map[string]string{"team": " private "}
	if err := ValidateResourceAttributes(local, map[string]string{"team": "other"}); err != nil {
		t.Fatal("valid attributes refused")
	}
	b, err := RenderOTLPFile(FileConfig{ResourceAttributes: local})
	if err != nil {
		t.Fatal(err)
	}
	s := ResolveOTLP(func(string) string { return "" }, readUserFile(t, string(b)))
	if s.ResourceAttributes["team"] != local["team"] {
		t.Fatal("attribute whitespace lost")
	}
}

func TestAttrBoundsRefuseShadowedBadValue(t *testing.T) {
	for _, raw := range []string{"team=private%0A,team=valid", "team=%FF", "team=" + strings.Repeat("x", 129)} {
		f := readUserFile(t, attributesKey+"="+raw+"\n")
		if f.Problem == nil || f.Values != nil {
			t.Fatal("bad attributes accepted")
		}
		if strings.Contains(f.Problem.Error(), "private") {
			t.Fatal("attribute value leaked")
		}
	}
}
