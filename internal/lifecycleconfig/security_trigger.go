package lifecycleconfig

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/BurntSushi/toml"
)

// MaxSecurityTriggerTOMLBytes is the maximum size accepted by
// ParseSecurityTriggerFromTOML (64 KiB).
const MaxSecurityTriggerTOMLBytes = 64 << 10

var securityTriggerKeys = []string{
	"live_apply_roots",
	"tokens",
	"prefixes",
	"suffixes",
	"basenames",
}

// ParseSecurityTriggerFromTOML parses the [security_trigger] table from raw
// TOML bytes without reading any files or executing hooks. Inputs larger than
// MaxSecurityTriggerTOMLBytes are rejected.
func ParseSecurityTriggerFromTOML(data []byte) (map[string][]string, error) {
	if len(data) > MaxSecurityTriggerTOMLBytes {
		return nil, fmt.Errorf("lifecycleconfig: security_trigger TOML exceeds %d bytes", MaxSecurityTriggerTOMLBytes)
	}
	var doc struct {
		SecurityTrigger map[string][]string `toml:"security_trigger"`
	}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("lifecycleconfig: parse security_trigger TOML: %w", err)
	}
	out := make(map[string][]string, len(securityTriggerKeys))
	for _, k := range securityTriggerKeys {
		if vals := doc.SecurityTrigger[k]; len(vals) > 0 {
			cp := make([]string, len(vals))
			copy(cp, vals)
			out[k] = cp
		}
	}
	for k := range doc.SecurityTrigger {
		known := false
		for _, allowed := range securityTriggerKeys {
			if k == allowed {
				known = true
				break
			}
		}
		if !known {
			return nil, errors.New("lifecycleconfig: unknown key in [security_trigger]: " + k)
		}
	}
	return out, nil
}

// MatchSecurityTrigger reports whether relPath matches any rule in trigger
// (live_apply_roots, prefixes, suffixes, basenames, or tokens).
func MatchSecurityTrigger(trigger map[string][]string, relPath string) bool {
	if len(trigger) == 0 || relPath == "" {
		return false
	}
	norm := strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "./")
	base := path.Base(norm)

	for _, root := range trigger["live_apply_roots"] {
		r := strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(root, "\\", "/"), "./"), "/")
		if r != "" && (norm == r || strings.HasPrefix(norm, r+"/")) {
			return true
		}
	}
	for _, prefix := range trigger["prefixes"] {
		if prefix != "" && strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	for _, suffix := range trigger["suffixes"] {
		if suffix != "" && strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	for _, b := range trigger["basenames"] {
		if b != "" && base == b {
			return true
		}
	}
	for _, tok := range trigger["tokens"] {
		if tok != "" && strings.Contains(norm, tok) {
			return true
		}
	}
	return false
}
