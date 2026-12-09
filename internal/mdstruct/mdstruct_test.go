package mdstruct

import (
	"strconv"
	"strings"
	"testing"
)

func TestDocumentExtraction(t *testing.T) {
	body := []byte("# Hello, World!\n\n[inline](foo\\(bar\\)) ![img](img.png) [ref][id]\n\n[id]: <other path>\n\n`[no](fake)`\n\n```\n# Example\n[no](fake)\n```\n\nHello, World!\n=============\n")
	d := Parse(body)
	if len(d.Links) != 3 || d.Links[0].Destination != "foo(bar)" || d.Links[1].Destination != "img.png" || d.Links[2].Destination != "other%20path" && d.Links[2].Destination != "other path" {
		t.Fatalf("links=%+v", d.Links)
	}
	for _, s := range []string{"hello-world", "hello-world-1"} {
		if _, ok := d.Anchors[s]; !ok {
			t.Errorf("missing %s: %v", s, d.Anchors)
		}
	}
	if _, ok := d.Anchors["example"]; ok {
		t.Fatal("fenced heading counted")
	}
}

func TestHTMLAnchorsIgnoreCommentsAndAttributeText(t *testing.T) {
	d := Parse([]byte("<div id=\"real\" title=\"<a id='fake'>\">\n<!-- <a id=\"comment\"> -->\n<a name=\"named\"></a>\n</div>\n"))
	for _, s := range []string{"real", "named"} {
		if _, ok := d.Anchors[s]; !ok {
			t.Errorf("missing %q", s)
		}
	}
	for _, s := range []string{"fake", "comment"} {
		if _, ok := d.Anchors[s]; ok {
			t.Errorf("false anchor %q", s)
		}
	}
}

func TestAutoLinkAndVisibleText(t *testing.T) {
	d := Parse([]byte("intro\n\n<https://example.org/a> and `visible`\n\n    hidden\n"))
	if len(d.Links) != 1 || d.Links[0].Destination != "https://example.org/a" || d.Links[0].Line != 3 {
		t.Fatalf("links: %+v", d.Links)
	}
	joined := strings.Join(d.Text, " ")
	if !strings.Contains(joined, "visible") || strings.Contains(joined, "hidden") {
		t.Fatalf("text: %q", joined)
	}
}

func TestVisibleTextDecodesMarkdownEscapes(t *testing.T) {
	d := Parse([]byte("# Rock &amp; Roll\n\nA \\*literal\\* and `&amp;`\n"))
	s := strings.Join(d.Text, " ")
	if !strings.Contains(s, "Rock & Roll") || !strings.Contains(s, "*literal*") || !strings.Contains(s, "&amp;") {
		t.Fatalf("text: %q", s)
	}
	if _, ok := d.Anchors["rock--roll"]; !ok {
		t.Fatalf("anchors: %v", d.Anchors)
	}
}

func TestRepeatedAutolinkLines(t *testing.T) {
	d := Parse([]byte("`<https://x>`\n\n<https://x>\n\n<https://x>\n"))
	if len(d.Links) != 2 || d.Links[0].Line != 3 || d.Links[1].Line != 5 {
		t.Fatalf("links: %+v", d.Links)
	}
}

func TestHeadingAutolinkAnchor(t *testing.T) {
	d := Parse([]byte("# <https://example.org>\n"))
	if _, ok := d.Anchors["httpsexampleorg"]; !ok {
		t.Fatalf("anchors: %v", d.Anchors)
	}
}

func tagSummary(d Document) []string {
	var out []string
	for _, tg := range d.Tags {
		s := tg.Name
		if tg.Closing {
			s = "/" + s
		}
		if tg.Standalone {
			s += "!"
		}
		out = append(out, s+"@"+strconv.Itoa(tg.Line))
	}
	return out
}

func TestSectionTagsStandaloneOnlyWhenBlankLineSeparated(t *testing.T) {
	body := "# T\n\n<workflow>\n\nSee [guide](g.md).\n\n</workflow>\n\n<stop-conditions>\ntight content\n\n</stop-conditions>\n\nText with <b>inline</b> and <when-to-use> here.\n\nPara\n</inputs>\n"
	d := Parse([]byte(body))
	got := strings.Join(tagSummary(d), " ")
	want := "workflow!@3 /workflow!@7 stop-conditions@9 /stop-conditions!@12 b@14 /b@14 when-to-use@14 /inputs@17"
	if got != want {
		t.Fatalf("tags:\n got %s\nwant %s", got, want)
	}
	// The blank-line separated section parses its inner Markdown normally...
	if len(d.Links) != 1 || d.Links[0].Destination != "g.md" || d.Links[0].Line != 5 {
		t.Fatalf("links inside a standalone section: %+v", d.Links)
	}
	// ...and the standalone block spans exactly its own line.
	if tg := d.Tags[0]; body[tg.Start:tg.End] != "<workflow>\n" {
		t.Errorf("standalone span = %q", body[tg.Start:tg.End])
	}
}

func TestTagsInCodeAndAttributesAreNotSectionTags(t *testing.T) {
	d := Parse([]byte("`<workflow>` mention\n\n```\n<workflow>\n</workflow>\n```\n\n    <inputs>\n\n<workflow id=\"x\">\n\n<workflow/>\n\n<!-- <outputs> -->\n"))
	got := strings.Join(tagSummary(d), " ")
	if got != "workflow@10 workflow@12" {
		t.Fatalf("tags = %s; want only the attribute and self-closing forms, neither standalone", got)
	}
}
