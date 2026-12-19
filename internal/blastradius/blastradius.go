// Package blastradius is the Go-native replacement for
// .lotan/scripts/blast_radius.py: it flags high-blast-radius paths (infra,
// deploy, migrations, secrets, container definitions) and builds the
// informational callout a deploy card carries. It runs no external processes.
//
// Built-in rules (paths are normalized: backslashes to "/", leading "./"
// stripped, lowercased):
//   - directory segments infra/, terraform/, .github/workflows/, migrations/,
//     deploy/, k8s/, kubernetes/, helm/, secrets/ anywhere in the path;
//   - basename dockerfile or dockerfile.*, docker-compose*.yml|yaml;
//   - suffixes .tf and .tfvars;
//   - basenames containing "secret" or "credential".
//
// extraPatterns are trusted operator globs matched against the whole
// normalized path. Syntax: "dir/" matches anything under that directory;
// "*" matches within one segment, "?" one non-slash character, and "**"
// (as a whole segment, "**/") any number of segments. Patterns are
// lowercased before matching; an invalid pattern is ignored.
package blastradius

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// maxMatches bounds the Matches list; the callout still reports the full count.
const maxMatches = 50

// calloutSample is how many matches the callout names before "(+K more)".
const calloutSample = 5

var builtinDirs = []string{
	"infra", "terraform", ".github/workflows", "migrations", "deploy",
	"k8s", "kubernetes", "helm", "secrets",
}

var builtinCompose = regexp.MustCompile(`^docker-compose.*\.ya?ml$`)

// Evaluate returns the blast-radius summary for files, matched against the
// built-in rules and extraPatterns. Matches are sorted, deduplicated, and
// capped at 50 entries; Callout is empty when nothing is dangerous.
func Evaluate(files []string, extraPatterns []string) supervisorflows.DeployBlastRadius {
	extra := compileExtra(extraPatterns)
	seen := map[string]bool{}
	var matches []string
	for _, raw := range files {
		norm := normalize(raw)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		if isDangerous(norm, extra) {
			matches = append(matches, norm)
		}
	}
	if len(matches) == 0 {
		return supervisorflows.DeployBlastRadius{Dangerous: false, Matches: []string{}, Callout: ""}
	}
	sort.Strings(matches)
	total := len(matches)
	sample := matches
	if len(sample) > calloutSample {
		sample = sample[:calloutSample]
	}
	callout := fmt.Sprintf("High-blast-radius paths modified (%d): %s", total, strings.Join(sample, ", "))
	if total > calloutSample {
		callout += fmt.Sprintf(" (+%d more)", total-calloutSample)
	}
	if total > maxMatches {
		matches = matches[:maxMatches]
	}
	return supervisorflows.DeployBlastRadius{Dangerous: true, Matches: matches, Callout: callout}
}

type extraRule struct {
	re     *regexp.Regexp
	prefix string
	glob   string
}

func compileExtra(patterns []string) []extraRule {
	var rules []extraRule
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(p, "\\", "/")))
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			p = strings.TrimRight(p, "/")
			if p == "" {
				continue
			}
			if strings.ContainsAny(p, "*?[") {
				re, err := regexp.Compile("^(?:" + globBody(p) + "|" + globBody(p+"/**") + ")$")
				if err != nil {
					continue
				}
				rules = append(rules, extraRule{re: re})
				continue
			}
			rules = append(rules, extraRule{prefix: p})
			continue
		}
		if strings.Contains(p, "**") {
			re, err := regexp.Compile(globToRegexp(p))
			if err != nil {
				continue
			}
			rules = append(rules, extraRule{re: re})
			continue
		}
		if _, err := path.Match(p, ""); err != nil {
			continue
		}
		rules = append(rules, extraRule{glob: p})
	}
	return rules
}

// globToRegexp converts a glob containing "**" into an anchored regexp.
func globToRegexp(p string) string {
	return "^" + globBody(p) + "$"
}

// globBody converts a glob into unanchored regexp source.
func globBody(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 3
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i += 2
		case p[i] == '*':
			b.WriteString("[^/]*")
			i++
		case p[i] == '?':
			b.WriteString("[^/]")
			i++
		default:
			r, size := utf8.DecodeRuneInString(p[i:])
			b.WriteString(regexp.QuoteMeta(string(r)))
			i += size
		}
	}
	return b.String()
}

func normalize(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	for strings.HasPrefix(norm, "./") {
		norm = norm[2:]
	}
	return strings.ToLower(norm)
}

func isDangerous(norm string, extra []extraRule) bool {
	base := norm[strings.LastIndex(norm, "/")+1:]
	for _, d := range builtinDirs {
		if norm == d || strings.HasPrefix(norm, d+"/") || strings.Contains(norm, "/"+d+"/") || strings.HasSuffix(norm, "/"+d) {
			return true
		}
	}
	switch {
	case base == "dockerfile", strings.HasPrefix(base, "dockerfile."):
		return true
	case builtinCompose.MatchString(base):
		return true
	case strings.HasSuffix(base, ".tf"), strings.HasSuffix(base, ".tfvars"):
		return true
	case strings.Contains(base, "secret"), strings.Contains(base, "credential"):
		return true
	}
	for _, r := range extra {
		switch {
		case r.prefix != "":
			if norm == r.prefix || strings.HasPrefix(norm, r.prefix+"/") {
				return true
			}
		case r.re != nil:
			if r.re.MatchString(norm) {
				return true
			}
		default:
			if ok, _ := path.Match(r.glob, norm); ok {
				return true
			}
		}
	}
	return false
}
