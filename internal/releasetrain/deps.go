package releasetrain

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// DepBumpKind is the semver magnitude of a dependency-update pull request.
type DepBumpKind string

const (
	// DepBumpMajor is a major (potentially breaking) version bump.
	DepBumpMajor DepBumpKind = "major"
	// DepBumpMinor is a minor version bump.
	DepBumpMinor DepBumpKind = "minor"
	// DepBumpPatch is a patch version bump.
	DepBumpPatch DepBumpKind = "patch"
	// DepBumpDigest is a digest, pin, or lockfile-only update.
	DepBumpDigest DepBumpKind = "digest"
	// DepBumpUnknown means no bump signal was found.
	DepBumpUnknown DepBumpKind = "unknown"
)

// rank orders bump kinds so the highest wins on grouped pull requests.
func (k DepBumpKind) rank() int {
	switch k {
	case DepBumpMajor:
		return 4
	case DepBumpMinor:
		return 3
	case DepBumpPatch:
		return 2
	case DepBumpDigest:
		return 1
	default:
		return 0
	}
}

// DepMatcher selects dependency-update pull requests by author login or label.
// A pull request matches when its author is in Authors or any label is in
// Labels. A matcher with both lists empty matches nothing.
type DepMatcher struct {
	Authors []string
	Labels  []string
}

// DefaultDepMatcher matches Renovate and Dependabot.
func DefaultDepMatcher() DepMatcher {
	return DepMatcher{Authors: []string{"renovate[bot]", "dependabot[bot]"}}
}

// LoginKey folds a login so "renovate[bot]", "app/renovate" and "Renovate"
// name one account.
func LoginKey(login string) string {
	login = strings.ToLower(strings.TrimSpace(login))
	return strings.TrimSuffix(strings.TrimPrefix(login, "app/"), "[bot]")
}

// Matches reports whether a pull request by author carrying labels is a
// dependency update. Authors compare by LoginKey and labels case-insensitively.
func (m DepMatcher) Matches(author string, labels []string) bool {
	if key := LoginKey(author); key != "" {
		for _, a := range m.Authors {
			if LoginKey(a) == key {
				return true
			}
		}
	}
	for _, want := range m.Labels {
		w := strings.ToLower(strings.TrimSpace(want))
		if w == "" {
			continue
		}
		for _, have := range labels {
			if strings.ToLower(strings.TrimSpace(have)) == w {
				return true
			}
		}
	}
	return false
}

// Validate rejects empty entries, control characters, and surrounding
// whitespace in Authors and Labels, plus any whitespace inside an author.
func (m DepMatcher) Validate() error {
	for _, a := range m.Authors {
		if err := validateMatcherEntry("authors", a, true); err != nil {
			return err
		}
	}
	for _, l := range m.Labels {
		if err := validateMatcherEntry("labels", l, false); err != nil {
			return err
		}
	}
	return nil
}

func validateMatcherEntry(field, v string, noSpace bool) error {
	if strings.TrimSpace(v) == "" {
		return errors.New("dependencies." + field + ": entries must not be empty")
	}
	if strings.TrimSpace(v) != v {
		return fmt.Errorf("dependencies.%s: %q has leading or trailing whitespace", field, v)
	}
	for _, r := range v {
		if unicode.IsControl(r) || (noSpace && unicode.IsSpace(r)) {
			return fmt.Errorf("dependencies.%s: %q contains whitespace or a control character", field, v)
		}
	}
	return nil
}

var (
	// depVersion matches one version token: `v2`, `1.2`, `1.2.3`, `v1.2.3-rc.1`.
	depVersion = `(?:v\d+(?:\.\d+){0,2}|\d+(?:\.\d+){1,2})(?:[-+][0-9A-Za-z][0-9A-Za-z.+-]*)?`

	depArrow = regexp.MustCompile("(?i)`?(" + depVersion + ")`?\\s*(?:->|=>|→)\\s*`?(" + depVersion + ")`?")
	depFrom  = regexp.MustCompile("(?i)\\bfrom\\s+`?(" + depVersion + ")`?\\s+to\\s+`?(" + depVersion + ")`?")

	depDependabotType = regexp.MustCompile(`(?i)\bsemver-(major|minor|patch)\b`)
	depTitleKind      = regexp.MustCompile(`(?i)\((major|minor|patch)\)|\bupdate\s+(major|minor|patch)\b|[\s-](major|minor|patch)\s+(?:group|updates?)\b`)
	depTitleDigest    = regexp.MustCompile(`(?i)\bdigests?\b|\block\s?file\b|^\s*pin\b`)
	depVersionParts   = regexp.MustCompile(`^v?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)
)

// ClassifyDependencyBump returns the semver magnitude of a Renovate or
// Dependabot pull request from its title, body, and labels, or DepBumpUnknown
// when nothing signals one. It reads conventional `!:` markers, "(major)" and
// "update major" titles, major/minor/patch/digest labels, Renovate update
// tables, Dependabot `update-type` metadata, `1.2.3 -> 2.0.0` and
// "from 1.2.3 to 2.0.0" version changes, and digest or lockfile updates. The
// highest bump wins on grouped pull requests (major > minor > patch > digest).
func ClassifyDependencyBump(title, body string, labels []string) DepBumpKind {
	best := DepBumpUnknown
	raise := func(k DepBumpKind) {
		if k.rank() > best.rank() {
			best = k
		}
	}

	if strings.Contains(title, "!:") {
		raise(DepBumpMajor)
	}
	for _, m := range depTitleKind.FindAllStringSubmatch(title, -1) {
		raise(DepBumpKind(strings.ToLower(m[1] + m[2] + m[3])))
	}
	if depTitleDigest.MatchString(title) {
		raise(DepBumpDigest)
	}

	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if i := strings.LastIndexAny(l, "/:"); i >= 0 {
			l = strings.TrimSpace(l[i+1:])
		}
		l = strings.TrimPrefix(l, "semver-")
		switch DepBumpKind(l) {
		case DepBumpMajor, DepBumpMinor, DepBumpPatch, DepBumpDigest:
			raise(DepBumpKind(l))
		}
	}

	for _, m := range depDependabotType.FindAllStringSubmatch(body, -1) {
		raise(DepBumpKind(strings.ToLower(m[1])))
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "|") {
			for _, cell := range strings.Split(line, "|") {
				raise(tableCellKind(cell))
			}
		}
	}

	for _, text := range []string{title, body} {
		for _, m := range depArrow.FindAllStringSubmatch(text, -1) {
			raise(versionChangeKind(m[1], m[2]))
		}
		for _, m := range depFrom.FindAllStringSubmatch(text, -1) {
			raise(versionChangeKind(m[1], m[2]))
		}
	}
	return best
}

// tableCellKind maps a Renovate update-table cell to a bump kind.
func tableCellKind(cell string) DepBumpKind {
	cell = strings.ToLower(strings.Trim(strings.TrimSpace(cell), "*_` "))
	switch cell {
	case "major", "minor", "patch", "digest":
		return DepBumpKind(cell)
	case "pin", "pindigest", "lockfilemaintenance":
		return DepBumpDigest
	}
	return DepBumpUnknown
}

// versionChangeKind compares two version strings by their leading numeric
// components. Identical numerics with differing suffixes count as a patch.
func versionChangeKind(from, to string) DepBumpKind {
	a, b := versionParts(from), versionParts(to)
	if a == nil || b == nil {
		return DepBumpUnknown
	}
	switch {
	case a[0] != b[0]:
		return DepBumpMajor
	case a[1] != b[1]:
		return DepBumpMinor
	case a[2] != b[2], strings.TrimPrefix(from, "v") != strings.TrimPrefix(to, "v"):
		return DepBumpPatch
	}
	return DepBumpUnknown
}

func versionParts(v string) []int {
	m := depVersionParts.FindStringSubmatch(v)
	if m == nil {
		return nil
	}
	parts := make([]int, 3)
	for i := range parts {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return nil
		}
		parts[i] = n
	}
	return parts
}
