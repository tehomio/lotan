package lifecycleconfig

import (
	"fmt"
	"net/url"
	"slices"
)

// UX surfaces. Native, TUI and hybrid surfaces cannot be verified in a browser,
// so they must name the command that does it.
const (
	uxSurfaceWeb    = "web"
	uxSurfaceNative = "native"
	uxSurfaceTUI    = "tui"
	uxSurfaceHybrid = "hybrid"
)

var uxSurfaceTokens = []string{uxSurfaceWeb, uxSurfaceNative, uxSurfaceTUI, uxSurfaceHybrid}

// UX is the resolved [ux] multi-surface UI/UX ownership and verification
// policy. Commands are data only: this package never executes them.
type UX struct {
	Surface        Point[*string]  `json:"surface,omitempty"`
	Paths          Point[[]string] `json:"paths"`
	Guidance       Point[*string]  `json:"guidance,omitempty"`
	PreviewCommand Point[*string]  `json:"preview_command,omitempty"`
	PreviewURL     Point[*string]  `json:"preview_url,omitempty"`
	VerifyCommand  Point[*string]  `json:"verify_command,omitempty"`
	ScreenshotDir  Point[*string]  `json:"screenshot_dir,omitempty"`
}

var uxRule = object(map[string]rule{
	// An empty string clears a lower layer's value for every optional string.
	"surface":         optionalRule(oneOf(uxSurfaceTokens...)),
	"paths":           list(uxPath),
	"guidance":        guidanceText,
	"preview_command": singleLine,
	"preview_url":     optionalRule(previewURL),
	"verify_command":  singleLine,
	"screenshot_dir":  optionalRule(architecturePath),
})

// optionalRule accepts the empty string, which clears a lower layer's value,
// and otherwise defers to check.
func optionalRule(check rule) rule {
	return func(value any, where string) error {
		if s, ok := value.(string); ok && s == "" {
			return nil
		}
		return check(value, where)
	}
}

func uxPath(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	if !validPrefix(text(value)) {
		return fmt.Errorf("%s: must be a non-empty relative path without a leading /, backslash, .. or drive", where)
	}
	return nil
}

// previewURL accepts an absolute http or https URL with a host and no userinfo.
func previewURL(value any, where string) error {
	if err := stringValue(value, where); err != nil {
		return err
	}
	raw := text(value)
	if hasControl(raw, false) {
		return fmt.Errorf("%s: control characters are not allowed", where)
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
		return fmt.Errorf("%s: must be an absolute http:// or https:// URL with a host", where)
	case u.User != nil:
		return fmt.Errorf("%s: must not contain userinfo", where)
	}
	return nil
}

// resolveUX layers the present declaration layers (Core -> Global -> Repo ->
// HomeLocal), each field keeping the source of the layer that last set it, then
// checks the effective cross-field combination. With no [ux] table the policy
// is inactive and every field is attributed to core.
func resolveUX(layers []layer) (UX, error) {
	u := UX{
		Surface:        Point[*string]{nil, Core},
		Paths:          Point[[]string]{[]string{}, Core},
		Guidance:       Point[*string]{nil, Core},
		PreviewCommand: Point[*string]{nil, Core},
		PreviewURL:     Point[*string]{nil, Core},
		VerifyCommand:  Point[*string]{nil, Core},
		ScreenshotDir:  Point[*string]{nil, Core},
	}
	for _, l := range layers {
		t := l.table.child("ux")
		if v, ok := t["surface"]; ok {
			u.Surface = optional(v, l.source)
		}
		if v, ok := t["paths"]; ok {
			u.Paths = Point[[]string]{texts(v), l.source}
		}
		if v, ok := t["guidance"]; ok {
			u.Guidance = optional(v, l.source)
		}
		if v, ok := t["preview_command"]; ok {
			u.PreviewCommand = optional(v, l.source)
		}
		if v, ok := t["preview_url"]; ok {
			u.PreviewURL = optional(v, l.source)
		}
		if v, ok := t["verify_command"]; ok {
			u.VerifyCommand = optional(v, l.source)
		}
		if v, ok := t["screenshot_dir"]; ok {
			u.ScreenshotDir = optional(v, l.source)
		}
	}
	if len(u.Paths.Value) == 0 {
		return u, nil
	}
	if u.Surface.Value == nil {
		return UX{}, fmt.Errorf("ux.surface is required when ux.paths is non-empty")
	}
	if surface := *u.Surface.Value; surface != uxSurfaceWeb && u.VerifyCommand.Value == nil {
		return UX{}, fmt.Errorf("ux.verify_command is required when ux.paths is non-empty and ux.surface is %q", surface)
	}
	return u, nil
}

// uxOwner is the package owner bound to the effective ux.paths, or nil when
// the policy is inactive.
func uxOwner(u UX) *Owner {
	if len(u.Paths.Value) == 0 {
		return nil
	}
	return &Owner{uxPersona, "none", slices.Clone(u.Paths.Value), u.Paths.Source}
}
