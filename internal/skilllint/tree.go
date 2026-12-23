package skilllint

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/skillmeta"
)

const (
	// maxFileBytes caps every single read.
	maxFileBytes = 1 << 20
	// maxResourceFiles caps a resource-directory walk.
	maxResourceFiles = 2000
	// maxBodyLines is the first body length that is an error.
	maxBodyLines = 500
	// maxDescriptionChars is the Agent Skills description limit.
	maxDescriptionChars = 1024
)

var (
	errTooLarge   = fmt.Errorf("larger than %d bytes", maxFileBytes)
	errNotRegular = errors.New("not a regular file")
)

// tree is a lint target root. Every read goes through os.Root, which refuses
// any path (symlinks included) that resolves outside the root.
type tree struct {
	root *os.Root
	core string // the checkout's core asset directory: .lotan
	// anchor is the absolute core root an installed pair's text names; its
	// own path is the install's, never a leaked machine path.
	anchor  string
	report  *Report
	anchors map[string]map[string]struct{}
}

func openTree(dir string, report *Report) (*tree, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &tree{root: root, core: fspath.AppDirName, report: report, anchors: map[string]map[string]struct{}{}}, nil
}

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

// readFinding reads rel and reports a failure as an error finding.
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

func (t *tree) isDir(rel string) bool {
	info, err := t.root.Stat(rel)
	return err == nil && info.IsDir()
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

// stripFrontmatter returns the Markdown body of data, frontmatter or not.
func stripFrontmatter(data []byte) []byte {
	if _, body, err := skillmeta.Parse(data); err == nil {
		return body
	}
	return data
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

func (t *tree) checkLength(d doc) {
	if n := lineCount(d.body); n >= maxBodyLines {
		t.report.add(SeverityError, d.rel, 0, "body-too-long", "body is %d lines; it must stay under %d", n, maxBodyLines)
	}
}

// checkLeaks flags machine-specific home paths anywhere in the file, code
// included: a leaked path in an example leaks just the same.
func (t *tree) checkLeaks(d doc) {
	data := d.data
	if t.anchor != "" {
		data = bytes.ReplaceAll(data, []byte(filepath.ToSlash(t.anchor)+"/"), []byte("<core-root>/"))
	}
	t.addFindings(mdstruct.CheckPathLeaks(d.rel, data))
}

// checkLinks validates every relative link of d against the tree root and
// returns the resolved targets (slash paths relative to the root). URLs and
// links in code examples are ignored and add no edges.
func (t *tree) checkLinks(d doc) []string {
	targets, findings := mdstruct.LinkChecker{Root: t.root, Anchors: t.anchorsOf}.Check(d.rel, d.md, d.offset)
	t.addFindings(findings)
	return targets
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
	a := mdstruct.Parse(stripFrontmatter(data)).Anchors
	t.anchors[rel] = a
	return a, true
}

// lintMarkdown runs the per-file checks shared by every Markdown file a skill
// carries and returns its link targets.
func (t *tree) lintMarkdown(d doc) []string {
	t.checkLeaks(d)
	return t.checkLinks(d)
}

// resourceFiles lists the regular files under dir (slash, relative to the
// root). Symlinks are not followed and not listed.
func (t *tree) resourceFiles(dir string) []string {
	if !t.isDir(dir) {
		return nil
	}
	var files []string
	err := fs.WalkDir(t.root.FS(), dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			if len(files) >= maxResourceFiles {
				return fmt.Errorf("more than %d files", maxResourceFiles)
			}
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.report.add(SeverityError, dir, 0, "unreadable", "cannot walk resources: %v", trimPathError(err))
	}
	return files
}

// resourceSubdirs are the package directories whose files a skill loads on
// demand. evals/ is deliberately absent: it is structured eval data, not prose
// the skill points at.
var resourceSubdirs = []string{"references", "scripts", "assets"}

// resourceDirs returns the resource directories of the package at pkg ("" for
// the tree root).
func resourceDirs(pkg string) []string {
	dirs := make([]string, len(resourceSubdirs))
	for i, d := range resourceSubdirs {
		dirs[i] = path.Join(pkg, d)
	}
	return dirs
}

// checkResources lints the Markdown files under dirs and reports any file
// there that entry does not link directly: reachable only through another
// resource (more than one hop) or not at all are both warnings.
func (t *tree) checkResources(entry string, entryTargets []string, dirs []string) {
	var files []string
	for _, dir := range dirs {
		files = append(files, t.resourceFiles(dir)...)
	}
	if len(files) == 0 {
		return
	}
	edges := map[string][]string{entry: entryTargets}
	for _, f := range files {
		if !strings.HasSuffix(f, ".md") {
			continue
		}
		data, ok := t.readFinding(f, "unreadable")
		if !ok {
			continue
		}
		edges[f] = t.lintMarkdown(newDoc(f, data, data))
	}
	depth := map[string]int{entry: 0}
	queue := []string{entry}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range edges[cur] {
			if _, seen := depth[next]; !seen {
				depth[next] = depth[cur] + 1
				queue = append(queue, next)
			}
		}
	}
	for _, f := range files {
		switch d, ok := depth[f]; {
		case !ok:
			t.report.add(SeverityWarning, f, 0, "resource-unreachable", "not linked from %s", entry)
		case d > 1:
			t.report.add(SeverityWarning, f, 0, "resource-deep", "reachable from %s only through %d links; link it directly", entry, d)
		}
	}
}
