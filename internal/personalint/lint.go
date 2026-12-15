// Package personalint statically checks Shachar personas: a standalone persona
// file or directory, one owned core or overlay persona of a Shachar
// repository, or a whole repository's roster. It reads files only (bounded,
// confined to the target root through os.Root, so a symlink cannot lead a
// read outside it), never executes anything and never touches the network.
// Lint resolves an explicit target path; the result is a Report of error and
// warning findings plus the advertised description cost of every persona it
// saw. The standards audit (personaaudit) builds on the personas a Report
// carries.
package personalint

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/personastd"
)

const (
	// maxFileBytes caps every single read.
	maxFileBytes = 1 << 20
	// personaFile is the persona document of a standalone persona directory.
	personaFile = "PERSONA.md"
)

// nameRE is the persona name grammar, shared with the tier ladder and the
// overlay manifest.
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var (
	errTooLarge   = fmt.Errorf("larger than %d bytes", maxFileBytes)
	errNotRegular = errors.New("not a regular file")
)

// IsShacharRoot reports whether dir is a Shachar repository root: it carries
// the core persona sources and the adapter manifest, as both the Shachar
// source tree and an installed consumer repository do.
func IsShacharRoot(dir string) bool {
	core, err := fspath.CoreAssetDir(dir)
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, core, "personas"))
	if err != nil || !info.IsDir() {
		return false
	}
	return isRegular(filepath.Join(dir, core, "adapters", "adapter.toml"))
}

func isRegular(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}

// Lint resolves target (a path, relative to the working directory or
// absolute) and lints it:
//
//   - a Shachar repository root: every core and overlay persona;
//   - <root>/.lotan/personas/<name>.md, <root>/.agents/overlay/personas/<name>.md,
//     <root>/.agents/agents/<name>.md or <root>/.lotan/agy-agents/agy-<name>.md
//     of a Shachar repository: that one owned persona;
//   - any other directory holding PERSONA.md, or PERSONA.md itself, or any
//     other Markdown file: the standalone persona.
//
// A target it cannot resolve is an error, not a finding.
func Lint(target string) (Report, error) {
	abs, err := filepath.Abs(target)
	if err != nil {
		return Report{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Report{}, fmt.Errorf("persona lint: %w", err)
	}
	if info.IsDir() {
		if IsShacharRoot(abs) {
			return lintOwned(abs, "")
		}
		if isRegular(filepath.Join(abs, personaFile)) {
			return lintStandalone(abs, true)
		}
		return Report{}, fmt.Errorf("persona lint: %s is neither a Shachar repository root nor a directory holding %s", target, personaFile)
	}
	if root, name, ok := ownedTarget(abs); ok {
		return lintOwned(root, name)
	}
	if filepath.Base(abs) == personaFile {
		return lintStandalone(filepath.Dir(abs), true)
	}
	if strings.HasSuffix(abs, ".md") {
		return lintStandalone(abs, false)
	}
	return Report{}, fmt.Errorf("persona lint: %s is not a Markdown persona, a %s directory or a Shachar repository root", target, personaFile)
}

// ownedTarget recognises a file that names one owned persona below a Shachar
// repository root: its core or overlay source, or a generated adapter. It
// returns the root and the persona name the file stands for.
func ownedTarget(abs string) (root, name string, ok bool) {
	slash := filepath.ToSlash(abs)
	for _, layout := range []struct{ dir, prefix string }{
		{".lotan/personas/", ""},
		{".shachar/personas/", ""},
		{".agents/overlay/personas/", ""},
		{".agents/agents/", ""},
		{".lotan/agy-agents/", "agy-"},
		{".shachar/agy-agents/", "agy-"},
	} {
		i := strings.LastIndex(slash, "/"+layout.dir)
		if i < 0 {
			continue
		}
		rest := slash[i+1+len(layout.dir):]
		stem, isMD := strings.CutSuffix(rest, ".md")
		stem, hasPrefix := strings.CutPrefix(stem, layout.prefix)
		if !isMD || !hasPrefix || stem == "" || strings.Contains(stem, "/") {
			continue
		}
		r := filepath.FromSlash(slash[:i])
		if r == "" {
			r = string(filepath.Separator)
		}
		if IsShacharRoot(r) {
			return r, stem, true
		}
	}
	return "", "", false
}

// tree is a lint target root. Every read goes through os.Root, which refuses
// any path (symlinks included) that resolves outside the root.
type tree struct {
	root    *os.Root
	core    string // the checkout's core asset directory: .lotan, or the legacy .shachar
	report  *Report
	anchors map[string]map[string]struct{}
}

func openTree(dir string, report *Report) (*tree, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	core, err := fspath.CoreAssetDir(dir)
	if err != nil {
		core = fspath.AppDirName // both present: the reads below then report what is missing
	}
	return &tree{root: root, core: core, report: report, anchors: map[string]map[string]struct{}{}}, nil
}

// adapterPath is the adapter manifest under the checkout's core directory.
func (t *tree) adapterPath() string { return t.core + "/adapters/adapter.toml" }

// personasDir is the core persona source directory under the checkout's core directory.
func (t *tree) personasDir() string { return t.core + "/personas" }

func (t *tree) close() { _ = t.root.Close() }

// read returns a regular file's content, bounded by maxFileBytes.
func (t *tree) read(rel string) ([]byte, error) {
	info, err := t.root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegular
	}
	if info.Size() > maxFileBytes {
		return nil, errTooLarge
	}
	f, err := t.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileBytes {
		return nil, errTooLarge
	}
	return data, nil
}

// readFinding reads rel and reports a failure as an error finding named rule
// when the file is missing.
func (t *tree) readFinding(rel, rule string) ([]byte, bool) {
	data, err := t.read(rel)
	if err == nil {
		return data, true
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.report.add(SeverityError, rel, 0, rule, "file does not exist")
	} else {
		t.report.add(SeverityError, rel, 0, "unreadable", "cannot read inside the target: %v", trimPathError(err))
	}
	return nil, false
}

func trimPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func lineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// doc is one parsed Markdown file. offset is the number of lines before body.
type doc struct {
	rel    string
	data   []byte
	body   []byte
	offset int
	md     mdstruct.Document
}

func newDoc(rel string, data, body []byte) doc {
	offset := bytes.Count(data[:len(data)-len(body)], []byte{'\n'})
	return doc{rel: rel, data: data, body: body, offset: offset, md: mdstruct.Parse(body)}
}

func (t *tree) addFindings(findings []mdstruct.Finding) {
	for _, f := range findings {
		t.report.add(Severity(f.Severity), f.Path, f.Line, f.Code, "%s", f.Message)
	}
}

func (t *tree) anchorsOf(rel string) (map[string]struct{}, bool) {
	if a, ok := t.anchors[rel]; ok {
		return a, a != nil
	}
	data, err := t.read(rel)
	if err != nil {
		t.anchors[rel] = nil
		return nil, false
	}
	_, body, _ := splitFrontmatter(data)
	a := mdstruct.Parse(body).Anchors
	t.anchors[rel] = a
	return a, true
}

// lintDoc runs the checks every persona source shares: the hard length
// bounds, machine-specific paths and relative links.
func (t *tree) lintDoc(d doc) {
	if n := lineCount(d.body); n > personastd.HardMaxBodyLines {
		t.report.add(SeverityError, d.rel, 0, "body-too-long", "body is %d lines; the limit is %d", n, personastd.HardMaxBodyLines)
	}
	t.addFindings(mdstruct.CheckPathLeaks(d.rel, d.data))
	_, findings := mdstruct.LinkChecker{Root: t.root, Anchors: t.anchorsOf}.Check(d.rel, d.md, d.offset)
	t.addFindings(findings)
}

// checkDescription records the advertised description's cost and its hard
// length bound.
func (t *tree) checkDescription(name, path, description string) {
	cost := newCost(name, description)
	if cost.Chars > personastd.HardMaxDescriptionChars {
		t.report.add(SeverityError, path, 1, "description-too-long", "description of %s is %d characters; the limit is %d", name, cost.Chars, personastd.HardMaxDescriptionChars)
	}
	t.report.Costs = append(t.report.Costs, cost)
}

func checkName(r *Report, path, name string) {
	if !nameRE.MatchString(name) {
		r.add(SeverityError, path, 1, "name-invalid", "name %q must be lowercase letters, digits and hyphens, starting with a letter or digit", name)
	}
}

// frontmatter is the YAML header of a persona document or generated adapter.
// Only the keys the lint and audit judge are kept; others are ignored.
type frontmatter struct {
	Name            string
	Description     string
	Role            string
	ExcludeTools    string
	HasExcludeTools bool
	Tools           []string
	HasTools        bool
}

var errNoFrontmatter = errors.New("no frontmatter")

// splitFrontmatter separates a leading "---" YAML block from the Markdown
// below it. A document without one returns its whole content as the body and
// errNoFrontmatter.
func splitFrontmatter(data []byte) (raw, body []byte, err error) {
	d := bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	first, rest, _ := bytes.Cut(d, []byte("\n"))
	if string(bytes.TrimSuffix(first, []byte("\r"))) != "---" {
		return nil, data, errNoFrontmatter
	}
	pos := 0
	for {
		line, _, found := bytes.Cut(rest[pos:], []byte("\n"))
		if string(bytes.TrimSuffix(line, []byte("\r"))) == "---" {
			next := pos + len(line)
			if found {
				next++
			}
			return rest[:pos], rest[next:], nil
		}
		if !found {
			break
		}
		pos += len(line) + 1
	}
	return nil, nil, errors.New("missing closing --- delimiter")
}

// parseFrontmatter decodes the header of data and returns it with the body.
// err is errNoFrontmatter when the document has none, or a description of a
// malformed header (the body is then nil).
func parseFrontmatter(data []byte) (frontmatter, []byte, error) {
	raw, body, err := splitFrontmatter(data)
	if err != nil {
		return frontmatter{}, body, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return frontmatter{}, nil, errors.New("malformed YAML")
	}
	var fm frontmatter
	for k, v := range m {
		switch k {
		case "name":
			fm.Name, _ = v.(string)
		case "description":
			fm.Description, _ = v.(string)
		case "role":
			fm.Role, _ = v.(string)
		case "excludeTools":
			fm.HasExcludeTools = true
			fm.ExcludeTools, _ = v.(string)
		case "tools":
			fm.HasTools = true
			fm.Tools = toolList(v)
		}
	}
	return fm, body, nil
}

// toolList reads a tools declaration: a YAML list, or a comma or space
// separated string.
func toolList(v any) []string {
	var out []string
	switch x := v.(type) {
	case string:
		out = strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == ' ' || r == '[' || r == ']' })
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}
