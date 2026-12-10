package contextaudit

import (
	"os"
	"path"
	"sort"

	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// Roll-up surfaces.
const (
	SurfaceEntrypoint = "entrypoint"
	SurfaceSkill      = "skill"
	SurfacePersona    = "persona"
)

// maxAdvertised bounds how many skill or persona entries one directory
// contributes to the roll-up.
const maxAdvertised = 1000

var (
	// rootEntrypoints are the root files a harness loads at session start, in
	// order of preference: the cross-harness AGENTS.md, else the first
	// harness-specific one.
	rootEntrypoints = []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"}
	// skillDirs hold one <name>/SKILL.md per skill a harness advertises.
	skillDirs = []string{".agents/skills", ".claude/skills"}
	// personaDirs hold one <name>.md subagent definition per persona a
	// harness advertises.
	personaDirs = []string{".agents/agents", ".claude/agents"}
)

// RollupItem is one surface's contribution to the session-start budget.
type RollupItem struct {
	Surface string `json:"surface"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Bytes   int    `json:"bytes"`
}

// BudgetRollup is the always-loaded session-start context of a repository:
// the root entrypoint in full, plus the description of every passively
// advertised skill and persona. A skill with disable-model-invocation: true
// is never advertised, so it is listed in HiddenSkills and not counted.
type BudgetRollup struct {
	Entrypoints int `json:"entrypoints"`
	Skills      int `json:"skills"`
	Personas    int `json:"personas"`
	Total       int `json:"total"`
	// Tokens estimates Total as ceil(bytes/4).
	Tokens int `json:"est_tokens"`
	// Limit is limits.max_always_loaded_bytes.
	Limit        int          `json:"limit"`
	Items        []RollupItem `json:"items"`
	HiddenSkills []string     `json:"hidden_skills"`
}

func (b BudgetRollup) count(surface string) int {
	n := 0
	for _, it := range b.Items {
		if it.Surface == surface {
			n++
		}
	}
	return n
}

// rollUp computes the session-start budget of the repository at root. It
// only reads: a skill or persona whose frontmatter cannot be parsed is left
// to its own suite's lint and contributes nothing here.
func rollUp(root *os.Root, limit int) BudgetRollup {
	b := BudgetRollup{Limit: limit, Items: []RollupItem{}, HiddenSkills: []string{}}
	for _, rel := range rootEntrypoints {
		if data, err := contextlint.ReadFile(root, rel); err == nil {
			b.Items = append(b.Items, RollupItem{SurfaceEntrypoint, rel, rel, len(data)})
			b.Entrypoints += len(data)
			break
		}
	}
	seen := map[string]bool{}
	hidden := map[string]bool{}
	for _, dir := range skillDirs {
		for _, name := range entries(root, dir, true) {
			rel := path.Join(dir, name, "SKILL.md")
			h, ok := header(root, rel)
			if !ok || seen[h.Name] || hidden[h.Name] {
				continue
			}
			if h.DisableModelInvocation {
				hidden[h.Name] = true
				b.HiddenSkills = append(b.HiddenSkills, h.Name)
				continue
			}
			seen[h.Name] = true
			b.Items = append(b.Items, RollupItem{SurfaceSkill, h.Name, rel, len(h.Description)})
			b.Skills += len(h.Description)
		}
	}
	seen = map[string]bool{}
	for _, dir := range personaDirs {
		for _, name := range entries(root, dir, false) {
			if path.Ext(name) != ".md" {
				continue
			}
			rel := path.Join(dir, name)
			h, ok := header(root, rel)
			if !ok || seen[h.Name] || h.DisableModelInvocation {
				continue
			}
			seen[h.Name] = true
			b.Items = append(b.Items, RollupItem{SurfacePersona, h.Name, rel, len(h.Description)})
			b.Personas += len(h.Description)
		}
	}
	b.Total = b.Entrypoints + b.Skills + b.Personas
	b.Tokens = (b.Total + 3) / 4
	sort.Strings(b.HiddenSkills)
	sort.SliceStable(b.Items, func(i, j int) bool {
		x, y := b.Items[i], b.Items[j]
		if x.Surface != y.Surface {
			return surfaceOrder(x.Surface) < surfaceOrder(y.Surface)
		}
		return x.Name < y.Name
	})
	return b
}

func surfaceOrder(s string) int {
	switch s {
	case SurfaceEntrypoint:
		return 0
	case SurfaceSkill:
		return 1
	}
	return 2
}

// entries lists the names in the repo-relative directory dir, sorted; dirs
// selects subdirectories (symlinks to them included) instead of files.
func entries(root *os.Root, dir string, dirs bool) []string {
	f, err := root.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	list, err := f.ReadDir(maxAdvertised)
	if err != nil && len(list) == 0 {
		return nil
	}
	var out []string
	for _, e := range list {
		info, err := root.Stat(path.Join(dir, e.Name()))
		if err != nil || info.IsDir() != dirs {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// header parses the frontmatter of rel.
func header(root *os.Root, rel string) (skillmeta.Header, bool) {
	data, err := contextlint.ReadFile(root, rel)
	if err != nil {
		return skillmeta.Header{}, false
	}
	h, _, err := skillmeta.Parse(data)
	return h, err == nil
}
