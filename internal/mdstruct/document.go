// Package mdstruct extracts and validates the structure of Markdown
// instruction files (skills, personas) without rendering them: a CommonMark
// parse of links, anchors, visible text and XML section tags (code blocks
// and code spans excluded), validation of blank-line-isolated section tags
// against a declared schema, relative-link checks confined to an os.Root,
// workstation path-leak detection and tokenized Jaccard similarity of short
// descriptions. It reads only what a caller hands it and never executes
// anything.
package mdstruct

import (
	"bytes"
	stdhtml "html"
	"strconv"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

// Link is a link or image destination and its 1-based body line (0 when
// unknown).
type Link struct {
	Destination string
	Line        int
}

// Tag is an XML-style tag that the Markdown carries as raw HTML outside code
// blocks and code spans (so `<workflow>` in backticks or a fence is never a
// Tag). Name is lower-case.
type Tag struct {
	Name    string
	Closing bool
	// Line is the 1-based line within the parsed body.
	Line int
	// Standalone is true only for a tag that is the whole of a top-level
	// single-line HTML block with no attributes, which CommonMark ends at the
	// next blank line: the shape that leaves the Markdown after it parsed as
	// Markdown. A tag inside a multi-line HTML block (for example
	// "<workflow>" directly followed by text) or inline in a paragraph is not
	// Standalone.
	Standalone bool
	// Start and End are the byte offsets in the body of the HTML block (or
	// inline element) holding the tag.
	Start, End int
}

// Document is what Parse extracts from a Markdown body.
type Document struct {
	Links   []Link
	Anchors map[string]struct{}
	Text    []string
	// Tags lists the raw HTML tags in document order.
	Tags []Tag
}

func sourceLine(n ast.Node, source []byte) int {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if t, ok := c.(*ast.Text); ok {
			return 1 + bytes.Count(source[:t.Segment.Start], []byte{'\n'})
		}
		if line := sourceLine(c, source); line > 0 {
			return line
		}
	}
	return 0
}
func autoLines(source []byte) map[*byte]int {
	lines := make(map[*byte]int)
	line := 1
	for i, b := range source {
		if b == '<' && i+1 < len(source) {
			lines[&source[i+1]] = line
		}
		if b == '\n' {
			line++
		}
	}
	return lines
}
func htmlAnchors(raw []byte, anchors map[string]struct{}) {
	z := html.NewTokenizer(bytes.NewReader(raw))
	for {
		tok := z.Next()
		if tok == html.ErrorToken {
			return
		}
		if tok != html.StartTagToken && tok != html.SelfClosingTagToken {
			continue
		}
		token := z.Token()
		for _, a := range token.Attr {
			if (a.Key == "id" || a.Key == "name") && a.Val != "" {
				anchors[a.Val] = struct{}{}
			}
		}
	}
}
func visibleText(t *ast.Text, body []byte) string {
	value := t.Segment.Value(body)
	if _, ok := t.Parent().(*ast.CodeSpan); ok {
		return string(value)
	}
	return stdhtml.UnescapeString(string(util.UnescapePunctuations(value)))
}
func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	return b.String()
}
func headingText(heading *ast.Heading, body []byte) string {
	var b strings.Builder
	_ = ast.Walk(heading, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Text:
			b.WriteString(visibleText(v, body))
			if v.SoftLineBreak() || v.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.AutoLink:
			b.Write(v.Label(body))
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

// Parse extracts a Document from a Markdown body.
func Parse(body []byte) Document {
	d := Document{Anchors: map[string]struct{}{}}
	counts := map[string]int{}
	lines := autoLines(body)
	root := goldmark.DefaultParser().Parse(text.NewReader(body))
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.HTMLBlock:
			var raw []byte
			for i := 0; i < v.Lines().Len(); i++ {
				s := v.Lines().At(i)
				raw = append(raw, s.Value(body)...)
			}
			htmlAnchors(raw, d.Anchors)
			if n := v.Lines().Len(); n > 0 {
				start, end := v.Lines().At(0).Start, v.Lines().At(n-1).Stop
				line := 1 + bytes.Count(body[:start], []byte{'\n'})
				topLevel := v.Parent() != nil && v.Parent().Kind() == ast.KindDocument
				d.Tags = append(d.Tags, htmlTags(raw, line, start, end, topLevel && n == 1)...)
			}
			return ast.WalkSkipChildren, nil
		case *ast.RawHTML:
			var raw []byte
			for i := 0; i < v.Segments.Len(); i++ {
				s := v.Segments.At(i)
				raw = append(raw, s.Value(body)...)
			}
			htmlAnchors(raw, d.Anchors)
			if n := v.Segments.Len(); n > 0 {
				start, end := v.Segments.At(0).Start, v.Segments.At(n-1).Stop
				line := 1 + bytes.Count(body[:start], []byte{'\n'})
				d.Tags = append(d.Tags, htmlTags(raw, line, start, end, false)...)
			}
			return ast.WalkSkipChildren, nil
		case *ast.Heading:
			s := slug(headingText(v, body))
			count := counts[s]
			counts[s]++
			if count > 0 {
				s += "-" + strconv.Itoa(count)
			}
			d.Anchors[s] = struct{}{}
		case *ast.Link:
			d.Links = append(d.Links, Link{string(util.UnescapePunctuations(v.Destination)), sourceLine(v, body)})
		case *ast.Image:
			d.Links = append(d.Links, Link{string(util.UnescapePunctuations(v.Destination)), sourceLine(v, body)})
		case *ast.AutoLink:
			dest := string(v.URL(body))
			if v.AutoLinkType == ast.AutoLinkEmail {
				dest = "mailto:" + dest
			}
			line := 0
			if label := v.Label(body); len(label) > 0 {
				line = lines[&label[0]]
			}
			d.Links = append(d.Links, Link{dest, line})
			d.Text = append(d.Text, string(v.Label(body)))
		case *ast.Text:
			d.Text = append(d.Text, visibleText(v, body))
		case *ast.String:
			d.Text = append(d.Text, string(v.Value))
		}
		return ast.WalkContinue, nil
	})
	return d
}

// htmlTags tokenizes raw HTML for its tags. oneLine marks a top-level
// single-line block: its only tag is Standalone when nothing else (text, a
// second tag, attributes, a self-closing slash) shares the line.
func htmlTags(raw []byte, line, start, end int, oneLine bool) []Tag {
	var tags []Tag
	other := false
	z := html.NewTokenizer(bytes.NewReader(raw))
	offset := 0
	for {
		tok := z.Next()
		if tok == html.ErrorToken {
			break
		}
		at := offset
		offset += len(z.Raw())
		switch tok {
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			t := z.Token()
			if tok == html.SelfClosingTagToken || len(t.Attr) > 0 {
				other = true
			}
			tags = append(tags, Tag{
				Name:    t.Data,
				Closing: tok == html.EndTagToken,
				Line:    line + bytes.Count(raw[:at], []byte{'\n'}),
				Start:   start,
				End:     end,
			})
		case html.CommentToken, html.DoctypeToken:
		default:
			if len(bytes.TrimSpace(z.Raw())) > 0 {
				other = true
			}
		}
	}
	if oneLine && len(tags) == 1 && !other {
		tags[0].Standalone = true
	}
	return tags
}
