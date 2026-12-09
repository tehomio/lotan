package telemetry

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var resourceAttributeKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,127}$`)

// ValidateResourceAttributes checks the union of both layer classes: at most 16
// distinct keys, ASCII keys of 1..128 bytes, and UTF-8 values of 1..128 bytes
// without control, format, line-separator or paragraph-separator code points.
// Errors contain a key or rule only, never an attribute value.
func ValidateResourceAttributes(local, add map[string]string) error {
	keys := make(map[string]bool, len(local)+len(add))
	for _, attrs := range []map[string]string{local, add} {
		names := make([]string, 0, len(attrs))
		for k := range attrs {
			names = append(names, k)
		}
		slices.Sort(names)
		for _, k := range names {
			v := attrs[k]
			keys[k] = true
			if !resourceAttributeKey.MatchString(k) {
				return fmt.Errorf("resource attributes: invalid key")
			}
			if len(v) < 1 || len(v) > 128 || !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool {
				return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
			}) {
				return fmt.Errorf("resource attributes: %s: value bounds", k)
			}
		}
	}
	if len(keys) > 16 {
		return fmt.Errorf("resource attributes: key count")
	}
	return nil
}

// parseResourceAttributes uses the header percent encoding without trimming
// decoded values: whitespace and code points must be checked before normalization.
func parseResourceAttributes(s string) (map[string]string, error) {
	m := map[string]string{}
	if s == "" {
		return m, nil
	}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("resource attributes: grammar")
		}
		k, err := url.PathUnescape(k)
		if err != nil {
			return nil, fmt.Errorf("resource attributes: encoding")
		}
		v, err = url.PathUnescape(v)
		if err != nil {
			return nil, fmt.Errorf("resource attributes: encoding")
		}
		m[k] = v
		// Check each occurrence, including one shadowed by a later duplicate.
		if err := ValidateResourceAttributes(map[string]string{k: v}, nil); err != nil {
			return nil, err
		}
	}
	return m, nil
}
