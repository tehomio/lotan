package lifecycleconfig

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

const defaultArchitecturePath = "ARCHITECTURE.md"

// Miro board modes.
const (
	miroModeShared  = "shared-board"
	miroModePerRepo = "per-repo"
)

var miroModeTokens = []string{miroModeShared, miroModePerRepo}

// Architecture is the resolved [architecture] documentation and diagram
// policy. Each field names the layer that set it.
type Architecture struct {
	Path     Point[string]  `json:"path"`
	Guidance Point[*string] `json:"guidance,omitempty"`
	Miro     Miro           `json:"miro"`
}

// Miro is the resolved [architecture.miro] board sync policy. It is data only:
// nothing in this package contacts Miro.
type Miro struct {
	Enabled  Point[bool]    `json:"enabled"`
	Mode     Point[*string] `json:"mode,omitempty"`
	BoardURL Point[*string] `json:"board_url,omitempty"`
	Section  Point[*string] `json:"section,omitempty"`
}

var (
	architectureRule = object(map[string]rule{
		"path":     architecturePath,
		"guidance": guidanceText,
		"miro": object(map[string]rule{
			"enabled":   boolValue,
			"mode":      oneOf(miroModeTokens...),
			"board_url": boardURL,
			// An empty section clears a lower layer's section.
			"section": singleLine,
		}),
	})
)

// architecturePath accepts a non-empty repository-relative path: no leading
// slash, no backslash, no control characters and no ".." segment.
func architecturePath(value any, where string) error {
	if err := nonEmptyString(value, where); err != nil {
		return err
	}
	p := text(value)
	switch {
	case hasControl(p, false):
		return fmt.Errorf("%s: control characters are not allowed", where)
	case strings.HasPrefix(p, "/") || strings.Contains(p, `\`):
		return fmt.Errorf("%s: must be a repository-relative path without a leading / or \\", where)
	}
	for _, segment := range strings.Split(p, "/") {
		if segment == ".." {
			return fmt.Errorf("%s: must not contain a .. segment", where)
		}
	}
	return nil
}

// guidanceText accepts any string without control characters other than
// newline and tab. The empty string clears a lower layer's guidance.
func guidanceText(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	if hasControl(text(value), true) {
		return fmt.Errorf("%s: control characters are not allowed", where)
	}
	return nil
}

// singleLine accepts a string without control characters.
func singleLine(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	if hasControl(text(value), false) {
		return fmt.Errorf("%s: must be a single line without control characters", where)
	}
	return nil
}

// boardURL accepts an absolute https URL with a host and no userinfo.
func boardURL(value any, where string) error {
	if err := nonEmptyString(value, where); err != nil {
		return err
	}
	raw := text(value)
	if hasControl(raw, false) {
		return fmt.Errorf("%s: control characters are not allowed", where)
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Scheme != "https" || u.Hostname() == "":
		return fmt.Errorf("%s: must be an absolute https:// URL with a host", where)
	case u.User != nil:
		return fmt.Errorf("%s: must not contain userinfo", where)
	}
	return nil
}

// hasControl reports a control character; newline and tab are tolerated when
// multiline is set.
func hasControl(s string, multiline bool) bool {
	for _, r := range s {
		if multiline && (r == '\n' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// resolveArchitecture layers the built-in defaults and the present declaration
// layers (Core -> Global -> Repo -> HomeLocal), each field keeping the source
// of the layer that last set it, then checks the effective Miro combination.
func resolveArchitecture(layers []layer) (Architecture, error) {
	a := Architecture{
		Path:     Point[string]{defaultArchitecturePath, Core},
		Guidance: Point[*string]{nil, Core},
		Miro: Miro{
			Enabled:  Point[bool]{false, Core},
			Mode:     Point[*string]{nil, Core},
			BoardURL: Point[*string]{nil, Core},
			Section:  Point[*string]{nil, Core},
		},
	}
	for _, l := range layers {
		t := l.table.child("architecture")
		if v, ok := t["path"]; ok {
			a.Path = Point[string]{text(v), l.source}
		}
		if v, ok := t["guidance"]; ok {
			a.Guidance = optional(v, l.source)
		}
		m := t.child("miro")
		if v, ok := m["enabled"].(bool); ok {
			a.Miro.Enabled = Point[bool]{v, l.source}
		}
		if v, ok := m["mode"]; ok {
			a.Miro.Mode = optional(v, l.source)
		}
		if v, ok := m["board_url"]; ok {
			a.Miro.BoardURL = optional(v, l.source)
		}
		if v, ok := m["section"]; ok {
			a.Miro.Section = optional(v, l.source)
		}
	}
	if !a.Miro.Enabled.Value {
		return a, nil
	}
	if a.Miro.Mode.Value == nil {
		return Architecture{}, fmt.Errorf("architecture.miro.mode is required when architecture.miro.enabled is true")
	}
	if a.Miro.BoardURL.Value == nil {
		return Architecture{}, fmt.Errorf("architecture.miro.board_url is required when architecture.miro.enabled is true")
	}
	switch mode, section := *a.Miro.Mode.Value, a.Miro.Section.Value; {
	case mode == miroModeShared && section == nil:
		return Architecture{}, fmt.Errorf("architecture.miro.section is required when architecture.miro.mode is %q", miroModeShared)
	case mode == miroModePerRepo && section != nil:
		return Architecture{}, fmt.Errorf("architecture.miro.section must be empty when architecture.miro.mode is %q", miroModePerRepo)
	}
	return a, nil
}

// optional is an optional string point: an empty string clears the value but
// keeps the clearing layer as its source.
func optional(value any, from Source) Point[*string] {
	out := Point[*string]{Source: from}
	if s := text(value); s != "" {
		out.Value = &s
	}
	return out
}
