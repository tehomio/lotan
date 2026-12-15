package contexteval

import "strings"

// schemaMatches reports whether got names the same schema as want, accepting
// either the "lotan." or the legacy "shachar." product prefix on both sides, so
// artifacts written before and after the rename are both readable. The rest of
// the tag (kind and version) must match exactly.
func schemaMatches(got, want string) bool {
	if got == want {
		return true
	}
	g, gok := schemaTail(got)
	w, wok := schemaTail(want)
	return gok && wok && g == w
}

func schemaTail(s string) (string, bool) {
	if rest, ok := strings.CutPrefix(s, "lotan."); ok {
		return rest, true
	}
	return strings.CutPrefix(s, "shachar.")
}
