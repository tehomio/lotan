package mdstruct

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
)

// Severity grades a Finding.
type Severity string

// Severities.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Link finding codes.
const (
	CodeLinkAbsolute  = "link-absolute"
	CodeLinkEscape    = "link-escape"
	CodeLinkMissing   = "link-missing"
	CodeAnchorMissing = "anchor-missing"
)

// Finding is one link or path-leak problem at a slash path relative to the
// checked root and a 1-based line (0 when no line applies).
type Finding struct {
	Severity Severity
	Path     string
	Line     int
	Code     string
	Message  string
}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// LinkChecker validates the relative links of Markdown files inside one
// root. Every lookup goes through Root, which refuses any path (symlinks
// included) that resolves outside it.
type LinkChecker struct {
	Root *os.Root
	// Anchors returns the anchors of the Markdown file rel (a slash path
	// relative to Root), false when it cannot be read. Nil skips anchor
	// checks of other files.
	Anchors func(rel string) (map[string]struct{}, bool)
}

// Check validates every relative link of doc, parsed from the file rel whose
// body starts lineOffset lines into the file, and returns the resolved link
// targets (slash paths relative to Root) and its findings. URLs, scheme and
// protocol-relative links, and links in code examples are ignored and add no
// targets. A missing anchor is a warning; every other problem is an error.
func (c LinkChecker) Check(rel string, doc Document, lineOffset int) ([]string, []Finding) {
	var (
		targets  []string
		findings []Finding
	)
	add := func(sev Severity, line int, code, format string, args ...any) {
		findings = append(findings, Finding{Severity: sev, Path: rel, Line: line, Code: code, Message: fmt.Sprintf(format, args...)})
	}
	anchor := func(line int, dest string, anchors map[string]struct{}, frag string) {
		if un, err := url.PathUnescape(frag); err == nil {
			frag = un
		}
		if _, ok := anchors[frag]; !ok {
			add(SeverityWarning, line, CodeAnchorMissing, "link %q names an anchor the target does not define", dest)
		}
	}
	for _, l := range doc.Links {
		line := 0
		if l.Line > 0 {
			line = l.Line + lineOffset
		}
		dest := strings.TrimSpace(l.Destination)
		if dest == "" || schemeRE.MatchString(dest) || strings.HasPrefix(dest, "//") {
			continue
		}
		p, frag, _ := strings.Cut(dest, "#")
		p, _, _ = strings.Cut(p, "?")
		if p == "" {
			if frag != "" {
				anchor(line, dest, doc.Anchors, frag)
			}
			continue
		}
		if un, err := url.PathUnescape(p); err == nil {
			p = un
		}
		if strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
			add(SeverityError, line, CodeLinkAbsolute, "link %q is not a relative path", dest)
			continue
		}
		target := path.Join(path.Dir(rel), p)
		if target == ".." || strings.HasPrefix(target, "../") {
			add(SeverityError, line, CodeLinkEscape, "link %q leaves the target root", dest)
			continue
		}
		info, err := c.Root.Stat(target)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			add(SeverityError, line, CodeLinkMissing, "link %q: %s does not exist", dest, target)
			continue
		case err != nil:
			add(SeverityError, line, CodeLinkEscape, "link %q does not resolve inside the target root: %v", dest, trimPathError(err))
			continue
		}
		targets = append(targets, target)
		if frag != "" && c.Anchors != nil && info.Mode().IsRegular() && strings.HasSuffix(target, ".md") {
			if anchors, ok := c.Anchors(target); ok {
				anchor(line, dest, anchors, frag)
			}
		}
	}
	return targets, findings
}

func trimPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
