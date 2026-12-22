package install

import (
	"bytes"
	"path"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload"
	"github.com/tehomio/lotan/internal/payload/archive"
)

func specRewritableEntry(p string) bool {
	if strings.HasSuffix(p, ".md") {
		if strings.HasPrefix(p, ".lotan/skills/") ||
			strings.HasPrefix(p, ".lotan/workflows/") ||
			strings.HasPrefix(p, ".lotan/personas/") {
			return true
		}
		switch path.Dir(p) {
		case ".lotan/harness/pi/agents/lotan",
			".lotan/harness/gemini/plugins/lotan/agents":
			return true
		}
		return false
	}
	return path.Dir(p) == ".beads/formulas" && strings.HasSuffix(p, ".formula.toml")
}

func TestRewriteCoreRefsRealPayload(t *testing.T) {
	entries, err := payload.Entries()
	if err != nil {
		t.Fatalf("payload.Entries: %v", err)
	}
	origByPath := make(map[string][]byte, len(entries))
	for _, e := range entries {
		origByPath[e.Path] = append([]byte(nil), e.Content...)
	}

	const coreRoot = "/home/tester/.lotan/user-assets"
	rewritten, err := RewriteCoreRefs(entries, coreRoot)
	if err != nil {
		t.Fatalf("RewriteCoreRefs: %v", err)
	}
	if len(rewritten) != len(entries) {
		t.Fatalf("len(rewritten) = %d, want %d", len(rewritten), len(entries))
	}

	// Input entries must not be mutated.
	for _, e := range entries {
		if !bytes.Equal(e.Content, origByPath[e.Path]) {
			t.Fatalf("input entry %s was mutated", e.Path)
		}
	}

	// Every rewritten <coreRoot>/.lotan/... reference must name a real payload file.
	absRefRe := regexp.MustCompile(regexp.QuoteMeta(coreRoot) + `/(\.lotan/[A-Za-z0-9._/-]+)`)
	totalRewrittenRefs := 0
	var sawPlaceholder, sawBareDir, sawPython bool

	for i, got := range rewritten {
		orig := entries[i]
		if got.Path != orig.Path {
			t.Fatalf("entry %d path = %q, want %q", i, got.Path, orig.Path)
		}

		if strings.HasSuffix(got.Path, ".py") {
			sawPython = true
			if !bytes.Equal(got.Content, orig.Content) {
				t.Errorf("Python source %s was modified", got.Path)
			}
			continue
		}

		if !specRewritableEntry(got.Path) {
			if !bytes.Equal(got.Content, orig.Content) {
				t.Errorf("non-rewritable entry %s was modified", got.Path)
			}
			continue
		}

		matches := absRefRe.FindAllSubmatch(got.Content, -1)
		for _, m := range matches {
			rel := strings.TrimRight(string(m[1]), ".,:;)")
			if _, ok := origByPath[rel]; !ok {
				t.Errorf("%s: rewritten ref %q does not name a payload file", got.Path, rel)
			}
			totalRewrittenRefs++
		}

		if bytes.Contains(orig.Content, []byte(".lotan/skills/<name>.md")) {
			sawPlaceholder = true
			if !bytes.Contains(got.Content, []byte(".lotan/skills/<name>.md")) {
				t.Errorf("%s: placeholder .lotan/skills/<name>.md was altered", got.Path)
			}
			if bytes.Contains(got.Content, []byte(coreRoot+"/.lotan/skills/<name>.md")) {
				t.Errorf("%s: placeholder .lotan/skills/<name>.md was rewritten", got.Path)
			}
		}

		if bytes.Contains(orig.Content, []byte("`.lotan/`")) {
			sawBareDir = true
			if !bytes.Contains(got.Content, []byte("`.lotan/`")) {
				t.Errorf("%s: bare `.lotan/` was altered", got.Path)
			}
		}
	}

	if totalRewrittenRefs == 0 {
		t.Fatal("expected real payload to contain rewritten core references, got 0")
	}
	if !sawPython {
		t.Fatal("expected real payload to contain Python sources")
	}
	if !sawPlaceholder {
		t.Fatal("expected real payload to contain .lotan/skills/<name>.md placeholder")
	}
	if !sawBareDir {
		t.Fatal("expected real payload to contain bare `.lotan/` mention")
	}
}

func TestRewriteCoreRefsIdempotent(t *testing.T) {
	entries, err := payload.Entries()
	if err != nil {
		t.Fatalf("payload.Entries: %v", err)
	}

	for _, coreRoot := range []string{
		"/home/tester/.lotan/user-assets",
		"/opt/lotan-assets",
	} {
		t.Run(coreRoot, func(t *testing.T) {
			once, err := RewriteCoreRefs(entries, coreRoot)
			if err != nil {
				t.Fatalf("first RewriteCoreRefs: %v", err)
			}
			twice, err := RewriteCoreRefs(once, coreRoot)
			if err != nil {
				t.Fatalf("second RewriteCoreRefs: %v", err)
			}
			if len(twice) != len(once) {
				t.Fatalf("len(twice) = %d, want %d", len(twice), len(once))
			}
			for i := range once {
				if twice[i].Path != once[i].Path || !bytes.Equal(twice[i].Content, once[i].Content) {
					t.Fatalf("entry %s differs on second rewrite", once[i].Path)
				}
			}
		})
	}
}

func TestRewriteCoreRefsRejectsInvalidCoreRoot(t *testing.T) {
	entries := []archive.Entry{
		{Path: ".lotan/scripts/x.py", Content: []byte("print(1)\n")},
	}
	badRoots := []string{
		"",
		"/",
		"//",
		"relative/path",
		"/home/with space/.lotan/user-assets",
		"/home/$USER/.lotan/user-assets",
		"/home/a;b/.lotan/user-assets",
		"/home/a`id`/.lotan/user-assets",
		"/home/a'b/.lotan/user-assets",
		`/home/a"b/.lotan/user-assets`,
	}
	for _, root := range badRoots {
		_, err := RewriteCoreRefs(entries, root)
		if err == nil {
			t.Errorf("RewriteCoreRefs(%q) succeeded, want error", root)
			continue
		}
		if !strings.Contains(err.Error(), root) && !strings.Contains(err.Error(), strconv.Quote(root)) {
			t.Errorf("error %q does not name bad coreRoot %q", err.Error(), root)
		}
	}
}

func TestRewriteCoreRefsRules(t *testing.T) {
	entries := []archive.Entry{
		{Path: ".lotan/scripts/tool.py", Content: []byte("ref = '.lotan/workflows/build.md'\n")},
		{Path: ".lotan/workflows/build.md", Content: []byte("see .lotan/scripts/tool.py.\n")},
		{
			Path: ".lotan/skills/sub/guide.md",
			Content: []byte(strings.Join([]string{
				"rel: ../../.lotan/scripts/tool.py",
				"punct: (.lotan/workflows/build.md), .lotan/scripts/tool.py; .lotan/scripts/tool.py:",
				"dir: .lotan/ .lotan/skills/ .lotan/scripts",
				"missing: .lotan/scripts/missing.py",
				"placeholders: .lotan/scripts/tool.py<arg> .lotan/scripts/tool.py{a} .lotan/scripts/tool.py* .lotan/scripts/tool.py$1 .lotan/skills/<name>.md",
				"anchored: ~/.lotan/scripts/tool.py $HOME/.lotan/scripts/tool.py /abs/.lotan/scripts/tool.py",
			}, "\n") + "\n"),
		},
		{Path: ".lotan/personas/sub/eng.md", Content: []byte("run .lotan/scripts/tool.py\n")},
		{Path: ".beads/formulas/lotan-demo.formula.toml", Content: []byte("# Overview: .lotan/workflows/build.md.\ncmd = 'python3 .lotan/scripts/tool.py'\n")},
		{Path: ".lotan/harness/pi/agents/lotan/eng.md", Content: []byte("use .lotan/scripts/tool.py\n")},
		{Path: ".lotan/harness/gemini/plugins/lotan/agents/agy-eng.md", Content: []byte("use .lotan/scripts/tool.py\n")},
		{Path: ".lotan/harness/pi/extensions/lotan/index.js", Content: []byte("const p = '.lotan/scripts/tool.py';\n")},
		{Path: ".lotan/adapters/adapter.toml", Content: []byte("path = '.lotan/scripts/tool.py'\n")},
		{Path: ".lotan/scripts/testdata/phase_tokens.json", Content: []byte(`{"ref": ".lotan/workflows/build.md"}` + "\n")},
		{Path: ".lotan/skills/sub/guide.md.tmpl", Content: []byte("see .lotan/scripts/tool.py\n")},
		{Path: ".lotan/docs/readme.md", Content: []byte("see .lotan/scripts/tool.py\n")},
		{Path: ".beads/formulas/sub/nested.formula.toml", Content: []byte("cmd = 'python3 .lotan/scripts/tool.py'\n")},
	}

	const root = "/home/u+1@host/.lotan/user-assets"
	got, err := RewriteCoreRefs(entries, root+"/")
	if err != nil {
		t.Fatalf("RewriteCoreRefs: %v", err)
	}
	byPath := make(map[string]string, len(got))
	for _, e := range got {
		byPath[e.Path] = string(e.Content)
	}

	want := map[string]string{
		".lotan/scripts/tool.py":    "ref = '.lotan/workflows/build.md'\n",
		".lotan/workflows/build.md": "see " + root + "/.lotan/scripts/tool.py.\n",
		".lotan/skills/sub/guide.md": strings.Join([]string{
			"rel: " + root + "/.lotan/scripts/tool.py",
			"punct: (" + root + "/.lotan/workflows/build.md), " + root + "/.lotan/scripts/tool.py; " + root + "/.lotan/scripts/tool.py:",
			"dir: .lotan/ .lotan/skills/ .lotan/scripts",
			"missing: .lotan/scripts/missing.py",
			"placeholders: .lotan/scripts/tool.py<arg> .lotan/scripts/tool.py{a} .lotan/scripts/tool.py* .lotan/scripts/tool.py$1 .lotan/skills/<name>.md",
			"anchored: ~/.lotan/scripts/tool.py $HOME/.lotan/scripts/tool.py /abs/.lotan/scripts/tool.py",
		}, "\n") + "\n",
		".lotan/personas/sub/eng.md":                            "run " + root + "/.lotan/scripts/tool.py\n",
		".beads/formulas/lotan-demo.formula.toml":               "# Overview: " + root + "/.lotan/workflows/build.md.\ncmd = 'python3 " + root + "/.lotan/scripts/tool.py'\n",
		".lotan/harness/pi/agents/lotan/eng.md":                 "use " + root + "/.lotan/scripts/tool.py\n",
		".lotan/harness/gemini/plugins/lotan/agents/agy-eng.md": "use " + root + "/.lotan/scripts/tool.py\n",
		".lotan/harness/pi/extensions/lotan/index.js":           "const p = '.lotan/scripts/tool.py';\n",
		".lotan/adapters/adapter.toml":                          "path = '.lotan/scripts/tool.py'\n",
		".lotan/scripts/testdata/phase_tokens.json":             `{"ref": ".lotan/workflows/build.md"}` + "\n",
		".lotan/skills/sub/guide.md.tmpl":                       "see .lotan/scripts/tool.py\n",
		".lotan/docs/readme.md":                                 "see .lotan/scripts/tool.py\n",
		".beads/formulas/sub/nested.formula.toml":               "cmd = 'python3 .lotan/scripts/tool.py'\n",
	}

	for p, w := range want {
		if byPath[p] != w {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", p, byPath[p], w)
		}
	}
}
