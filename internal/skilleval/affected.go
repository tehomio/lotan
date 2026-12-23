package skilleval

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// adapterTemplates are the wrapper templates whose change re-renders every
// advertised description.
var adapterTemplates = map[string]bool{
	fspath.AppDirName + "/adapters/templates/skill.md.tmpl":    true,
	fspath.AppDirName + "/adapters/templates/workflow.md.tmpl": true,
}

// affectedSkills is the blast radius of the changes under root since ref
// (committed, staged, unstaged and untracked):
//  1. every owned skill whose source, companion directory or rendered
//     wrapper changed;
//  2. every advertised skill, when an advertised skill's discovery metadata
//     (name, description, disable-model-invocation) differs from ref, or an
//     adapter template changed: a description edit can steal or lose
//     triggers from any sibling;
//  3. the parent router of every hidden skill selected so far.
func affectedSkills(root, ref string, corpus []corpusSkill) (map[string]bool, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return nil, refusef("--affected %q is not a git ref", ref)
	}
	if _, err := gitRun(root, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}"); err != nil {
		return nil, refusef("--affected %q is not a commit in %s", ref, root)
	}
	diff, err := gitRun(root, "diff", "--name-only", "--relative", "--no-renames", ref, "--")
	if err != nil {
		return nil, refusef("--affected %s: git diff: %v", ref, err)
	}
	untracked, err := gitRun(root, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, refusef("--affected %s: git ls-files: %v", ref, err)
	}
	byName := map[string]corpusSkill{}
	for _, s := range corpus {
		byName[s.name] = s
	}
	changed := map[string]bool{}
	templates := false
	for _, p := range strings.Split(diff+"\n"+untracked, "\n") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if adapterTemplates[p] {
			templates = true
		}
		if name, ok := changedSkill(p); ok {
			changed[name] = true
		}
	}
	out := map[string]bool{}
	widen := templates
	for name := range changed {
		cur, present := byName[name]
		if present {
			out[name] = true
		}
		if !widen {
			widen = metadataChanged(root, ref, name, cur, present)
		}
	}
	if widen {
		for _, s := range corpus {
			if s.advertised() {
				out[s.name] = true
			}
		}
	}
	for _, h := range corpus {
		if !out[h.name] || h.advertised() {
			continue
		}
		for _, r := range corpus {
			if isParentRouter(r, h.name) {
				out[r.name] = true
			}
		}
	}
	return out, nil
}

// changedSkill maps a root-relative changed path to the owned skill it
// belongs to: .lotan/{skills,workflows}/<name>.md or <name>/**, or
// .agents/skills/<name>/**.
func changedSkill(p string) (string, bool) {
	parts := strings.Split(p, "/")
	switch {
	case len(parts) >= 3 && parts[0] == fspath.AppDirName && (parts[1] == "skills" || parts[1] == "workflows"):
		if len(parts) == 3 {
			return strings.CutSuffix(parts[2], ".md")
		}
		return parts[2], true
	case len(parts) >= 4 && parts[0] == ".agents" && parts[1] == "skills":
		return parts[2], true
	}
	return "", false
}

// metadataChanged reports whether a changed skill's discovery metadata
// differs from ref in a way any advertised sibling can see: it is or was
// advertised, and it appeared, disappeared or changed its name, description
// or disable-model-invocation.
func metadataChanged(root, ref, name string, cur corpusSkill, present bool) bool {
	old, had := headerAt(root, ref, name)
	switch {
	case !present && !had:
		return false
	case present != had:
		return (present && cur.advertised()) || (had && !old.DisableModelInvocation)
	}
	if cur.advertised() == old.DisableModelInvocation {
		return true // visibility flipped
	}
	return cur.advertised() && (cur.header.Name != old.Name || cur.header.Description != old.Description)
}

// headerAt is the discovery header a skill had at ref: its source's
// frontmatter, else its rendered wrapper's. ok is false when neither existed
// or parsed.
func headerAt(root, ref, name string) (skillmeta.Header, bool) {
	for _, kind := range []string{"skills", "workflows"} {
		src, err := gitRun(root, "show", ref+":./"+fspath.AppDirName+"/"+kind+"/"+name+".md")
		if err != nil {
			continue
		}
		h, _, err := skillmeta.Parse([]byte(src))
		if err == nil {
			return h, true
		}
		if !errors.Is(err, skillmeta.ErrNoFrontmatter) {
			return skillmeta.Header{}, false
		}
		wrapper, err := gitRun(root, "show", ref+":./.agents/skills/"+name+"/"+skillFile)
		if err != nil {
			return skillmeta.Header{}, false
		}
		if h, _, err = skillmeta.Parse([]byte(wrapper)); err != nil {
			return skillmeta.Header{}, false
		}
		return h, true
	}
	return skillmeta.Header{}, false
}

// MainRef is the one reference whose content never needs a new eval: a
// skill an --affected selection picks that is unchanged against it is
// dropped, whatever base ref the selection was made against.
const MainRef = "origin/main"

// resolveCommit is ref's commit in root; ok is false when it does not
// resolve.
func resolveCommit(root, ref string) (string, bool) {
	out, err := gitRun(root, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", false
	}
	sha := strings.TrimSpace(out)
	return sha, sha != ""
}

// mainExclusion narrows an --affected selection against ref to the skills
// that also differ from MainRef: a skill identical to origin/main is never
// re-evaluated. When MainRef does not resolve the selection stays as it is
// (fail closed: evaluate more, never less). It returns MainRef's commit
// ("" when unresolved) and the names it dropped.
func mainExclusion(root, ref string, corpus []corpusSkill, names map[string]bool) (string, []string, error) {
	mainCommit, ok := resolveCommit(root, MainRef)
	if !ok {
		return "", nil, nil
	}
	if refCommit, _ := resolveCommit(root, ref); refCommit == mainCommit {
		return mainCommit, []string{}, nil
	}
	main, err := affectedSkills(root, MainRef, corpus)
	if err != nil {
		return "", nil, err
	}
	excluded := []string{}
	for name := range names {
		if !main[name] {
			delete(names, name)
			excluded = append(excluded, name)
		}
	}
	sort.Strings(excluded)
	return mainCommit, excluded, nil
}

// headState is root's HEAD commit and whether its work tree is dirty; ""
// when root is not a git work tree.
func headState(root string) (string, bool) {
	sha, ok := resolveCommit(root, "HEAD")
	if !ok {
		return "", false
	}
	st, err := gitRun(root, "status", "--porcelain")
	return sha, err != nil || strings.TrimSpace(st) != ""
}

// gitRun runs git in dir with hooks disabled and without inherited GIT_*
// variables, returning stdout.
func gitRun(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.quotePath=false"}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return string(out), nil
}
