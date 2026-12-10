package contextaudit

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/mdstruct"
)

const (
	// thinPointerLines is the most non-blank lines a harness entrypoint may
	// carry and still count as a thin pointer to AGENTS.md.
	thinPointerLines = 15
	// minParagraphTokens is the vocabulary a paragraph needs before it is
	// compared for duplication; shorter ones match by accident.
	minParagraphTokens = 8
	// maxRegexHits bounds the findings one regex-forbid rule reports per file.
	maxRegexHits = 20
)

// indexes are the repo-relative doc indexes docs-index-health judges when
// present.
var indexes = []string{contextlint.AgentDocsDir + "/README.md", "docs/README.md"}

type auditor struct {
	std    *contextstd.Standards
	lint   contextlint.Report
	root   *os.Root
	report Report
	// upgraded holds the rules an overlay raised to error.
	upgraded map[string]bool
}

func newAuditor(std *contextstd.Standards, lint contextlint.Report) (*auditor, error) {
	root, err := os.OpenRoot(lint.Root)
	if err != nil {
		return nil, err
	}
	a := &auditor{std: std, lint: lint, root: root, upgraded: map[string]bool{}}
	for _, o := range std.Overrides {
		if o.Action == contextstd.ActionError {
			a.upgraded[o.ID] = true
		}
	}
	return a, nil
}

func (a *auditor) close() { _ = a.root.Close() }

// auditFile runs every per-file machine check.
func (a *auditor) auditFile(f contextlint.File) {
	a.sizes(f)
	if contextlint.IsAlwaysLoaded(f.Kind) {
		a.duplication(f)
	}
	a.regexRules(f)
}

// sizes enforces an overlay that tightened a hard entrypoint limit below the
// one contextlint enforces, and the advisory target sizes.
func (a *auditor) sizes(f contextlint.File) {
	l := a.std.Limits
	if contextlint.IsAlwaysLoaded(f.Kind) {
		if f.Lines > l.MaxEntrypointLines && f.Lines <= contextstd.HardMaxEntrypointLines {
			a.addRule("entrypoint-size", f.Path, 0, contextlint.CodeEntrypointTooLong,
				"always-loaded file is %d lines; the limit is %d", f.Lines, l.MaxEntrypointLines)
		}
		if f.Bytes > l.MaxEntrypointBytes && f.Bytes <= contextstd.HardMaxEntrypointBytes {
			a.addRule("entrypoint-size", f.Path, 0, contextlint.CodeEntrypointTooLarge,
				"always-loaded file is %d bytes; the limit is %d", f.Bytes, l.MaxEntrypointBytes)
		}
		if f.Lines > l.TargetEntrypointLinesMax && f.Lines <= l.MaxEntrypointLines {
			a.addRule("entrypoint-target-size", f.Path, 0, "entrypoint-verbose",
				"always-loaded file is %d lines; aim for at most %d, moving detail behind a pointer", f.Lines, l.TargetEntrypointLinesMax)
		}
	}
	if f.Kind == contextlint.KindAgentDoc && f.Lines > l.MaxAgentDocLines {
		a.addRule("entrypoint-target-size", f.Path, 0, "agent-doc-too-long",
			"agent doc is %d lines; aim for at most %d, splitting it by topic", f.Lines, l.MaxAgentDocLines)
	}
}

// instructionBudget holds every file listed in .agents/instruction-budget.toml
// (only the target, for a single-file audit) to its byte ceiling.
func (a *auditor) instructionBudget() {
	budget, err := contextstd.LoadBudget(a.root)
	if errors.Is(err, contextstd.ErrNoBudget) {
		return
	}
	if err != nil {
		a.addRule("instruction-budget", contextstd.BudgetRel, 0, "instruction-budget-invalid", "%v", err)
		return
	}
	for _, rel := range slices.Sorted(maps.Keys(budget.Files)) {
		if a.lint.Kind == contextlint.ReportFile {
			if _, ok := a.lint.File(rel); !ok {
				continue
			}
		}
		info, err := a.root.Stat(rel)
		if err != nil || !info.Mode().IsRegular() {
			continue // a stale entry; the budget file's own gate reports it
		}
		if ceiling := budget.Files[rel]; info.Size() > int64(ceiling) {
			a.addRule("instruction-budget", rel, 0, "instruction-budget-exceeded",
				"file is %d bytes; its ceiling in %s is %d", info.Size(), contextstd.BudgetRel, ceiling)
		}
	}
}

// alwaysLoaded reports a session-start roll-up above its limit, with the
// per-surface breakdown.
func (a *auditor) alwaysLoaded(b BudgetRollup) {
	if b.Total <= b.Limit {
		return
	}
	at := "."
	for _, it := range b.Items {
		if it.Surface == SurfaceEntrypoint {
			at = it.Path
		}
	}
	a.addRule("always-loaded-budget", at, 0, "always-loaded-over-budget",
		"session-start context is %d bytes (entrypoints %d, skills %d, personas %d); the limit is %d",
		b.Total, b.Entrypoints, b.Skills, b.Personas, b.Limit)
}

// harnessDivergence reports a harness entrypoint that sits next to an
// AGENTS.md as a copy instead of a symlink or a thin pointer to it.
func (a *auditor) harnessDivergence() {
	for _, f := range a.lint.Files {
		if f.Kind != contextlint.KindHarness || f.Symlink {
			continue
		}
		agentsRel := path.Join(path.Dir(f.Path), contextlint.EntrypointName)
		agents, ok := a.lint.File(agentsRel)
		if !ok || isThinPointer(f.Data) {
			continue
		}
		if string(agents.Data) == string(f.Data) {
			a.addRule("harness-divergence", f.Path, 0, "harness-copy",
				"is a verbatim copy of %s; replace it with a symlink or a short pointer before the two drift apart", agentsRel)
			continue
		}
		a.addRule("harness-divergence", f.Path, 0, "harness-diverges",
			"carries %d lines of its own next to %s; make it a symlink or a short pointer so every harness reads one contract",
			nonBlank(f.Data), agentsRel)
	}
}

func nonBlank(data []byte) int {
	n := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func isThinPointer(data []byte) bool {
	return strings.Contains(string(data), contextlint.EntrypointName) && nonBlank(data) <= thinPointerLines
}

// docsIndexes judges every index present: each Markdown file below its
// directory must be reachable from it through links between those files, and
// its own links must resolve. A missing link of an index contextlint already
// read is reported there as links-valid instead.
func (a *auditor) docsIndexes() {
	for _, idx := range indexes {
		if a.lint.Kind == contextlint.ReportFile {
			if _, ok := a.lint.File(idx); !ok {
				continue
			}
		}
		if info, err := a.root.Stat(idx); err != nil || !info.Mode().IsRegular() {
			continue
		}
		a.docsIndex(idx)
	}
}

func (a *auditor) docsIndex(idx string) {
	dir := path.Dir(idx)
	docs := markdownBelow(a.lint.Root, dir)
	_, linted := a.lint.File(idx)
	reached := map[string]bool{idx: true}
	queue := []string{idx}
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]
		data, err := contextlint.ReadFile(a.root, rel)
		if err != nil {
			continue
		}
		targets, findings := mdstruct.LinkChecker{Root: a.root}.Check(rel, mdstruct.Parse(data), 0)
		if rel == idx && !linted {
			for _, f := range findings {
				if f.Code == mdstruct.CodeLinkMissing {
					a.addRule("docs-index-health", idx, f.Line, "index-link-missing", "%s", f.Message)
				}
			}
		}
		for _, t := range targets {
			if docs[t] && !reached[t] {
				reached[t] = true
				queue = append(queue, t)
			}
		}
	}
	for _, rel := range slices.Sorted(maps.Keys(docs)) {
		if !reached[rel] {
			a.addRule("docs-index-health", idx, 0, "index-unlisted",
				"%s is not reachable from the index; link it from %s or a page it links", rel, idx)
		}
	}
}

// markdownBelow lists the Markdown files below the repo-relative dir, as
// repo-relative slash paths. It skips the directories discovery skips.
func markdownBelow(rootDir, dir string) map[string]bool {
	out := map[string]bool{}
	base := filepath.Join(rootDir, filepath.FromSlash(dir))
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != base && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".md") {
			if rel, err := filepath.Rel(rootDir, p); err == nil {
				out[filepath.ToSlash(rel)] = true
			}
		}
		return nil
	})
	return out
}

// paragraph is a run of non-blank prose lines, starting at line.
type paragraph struct {
	line   int
	tokens map[string]struct{}
}

// paragraphs splits Markdown into prose paragraphs, skipping fenced code.
func paragraphs(data []byte) []paragraph {
	var (
		out   []paragraph
		cur   []string
		start int
		fence string
	)
	flush := func() {
		if len(cur) > 0 {
			out = append(out, paragraph{start, mdstruct.Tokenize(strings.Join(cur, " "))})
			cur = nil
		}
	}
	for i, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case fence != "":
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
			continue
		case strings.HasPrefix(trimmed, "```"), strings.HasPrefix(trimmed, "~~~"):
			flush()
			fence = trimmed[:3]
			continue
		case trimmed == "":
			flush()
			continue
		}
		if len(cur) == 0 {
			start = i + 1
		}
		cur = append(cur, trimmed)
	}
	flush()
	return out
}

// duplication reports an always-loaded paragraph that is a near copy of a
// paragraph in a Markdown doc the file links to: the doc is already one hop
// away, so inlining it pays for the same tokens in every session.
func (a *auditor) duplication(f contextlint.File) {
	limit := a.std.Limits.MaxDocJaccard
	type linked struct {
		rel   string
		paras []paragraph
	}
	var docs []linked
	seen := map[string]bool{}
	for _, t := range f.Links {
		kind, _ := contextlint.KindOf(t)
		if seen[t] || t == f.Path || !strings.HasSuffix(t, ".md") || contextlint.IsAlwaysLoaded(kind) {
			continue
		}
		seen[t] = true
		data, err := contextlint.ReadFile(a.root, t)
		if err != nil {
			continue
		}
		docs = append(docs, linked{t, paragraphs(data)})
	}
	if len(docs) == 0 {
		return
	}
	for _, p := range paragraphs(f.Data) {
		if len(p.tokens) < minParagraphTokens {
			continue
		}
		best, bestDoc := 0.0, ""
		for _, d := range docs {
			for _, q := range d.paras {
				if len(q.tokens) < minParagraphTokens {
					continue
				}
				if j := mdstruct.Jaccard(p.tokens, q.tokens); j > best {
					best, bestDoc = j, d.rel
				}
			}
		}
		if best > limit {
			a.addRule("doc-duplication", f.Path, p.line, "doc-duplicated",
				"paragraph shares %.0f%% of its vocabulary with %s (limit %.0f%%); point to the doc instead of inlining it",
				best*100, bestDoc, limit*100)
		}
	}
}

// regexRules applies the overlay's regex-forbid and regex-require rules.
func (a *auditor) regexRules(f contextlint.File) {
	for _, r := range a.std.Rules {
		if r.Mode != contextstd.ModeMachine || r.Suppressed ||
			(r.Check != contextstd.CheckRegexForbid && r.Check != contextstd.CheckRegexRequire) {
			continue
		}
		re := regexp.MustCompile(r.Params["pattern"]) // validated when the manifest was loaded
		if r.Check == contextstd.CheckRegexRequire {
			if !re.Match(f.Data) {
				a.addRule(r.ID, f.Path, 0, r.ID, "%s", ruleMessage(r, fmt.Sprintf("does not match the required pattern %q", re)))
			}
			continue
		}
		hits := 0
		for i, line := range strings.Split(string(f.Data), "\n") {
			if re.MatchString(line) {
				if hits++; hits > maxRegexHits {
					break
				}
				a.addRule(r.ID, f.Path, i+1, r.ID, "%s", ruleMessage(r, fmt.Sprintf("matches the forbidden pattern %q", re)))
			}
		}
	}
}

func ruleMessage(r contextstd.Rule, fallback string) string {
	if m := r.Params["message"]; m != "" {
		return m
	}
	return r.ID + ": " + fallback
}
