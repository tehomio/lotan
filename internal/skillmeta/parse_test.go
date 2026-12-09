package skillmeta

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestParseFrontmatter(t *testing.T) {
	input := []byte("\xef\xbb\xbf---\r\nname: 'a: b'\r\ndescription: >\r\n  first\r\n  second\r\ndisable-model-invocation: true\r\nx-extra: yes\r\n---\r\nbody\r\n")
	h, body, err := Parse(input)
	if err != nil || h.Name != "a: b" || h.Description != "first second\n" || !h.DisableModelInvocation || len(h.ExtraKeys) != 1 || h.ExtraKeys[0] != "x-extra" || string(body) != "body\r\n" {
		t.Fatalf("header=%+v body=%q err=%v", h, body, err)
	}
}

func TestAbsentAndInvalid(t *testing.T) {
	input := []byte("ordinary\n")
	_, body, err := Parse(input)
	if !errors.Is(err, ErrNoFrontmatter) || !bytes.Equal(body, input) {
		t.Fatalf("body=%q err=%v", body, err)
	}
	for _, s := range []string{"---\nname: x\n", "---\nname: x\nname: y\ndescription: d\n---", "---\nname: 42\ndescription: d\n---", "---\nname: &x abc\ndescription: *x\n---", "---\nname: x\ndescription: d\nmetadata: {a: 2}\n---"} {
		_, _, err := Parse([]byte(s))
		if !errors.Is(err, ErrInvalidFrontmatter) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestInvalidHostileHeaders(t *testing.T) {
	tests := []string{
		"---\nname: x\ndescription: d\n---\n", // replaced below with invalid UTF-8
		"---\nname: x\ndescription: d\n" + strings.Repeat("x", 65537) + "\n---\n",
		"---\nname: x\ndescription: d\nextra: " + strings.Repeat("[", 33) + "a" + strings.Repeat("]", 33) + "\n---\n",
		"---\nname: x\ndescription: d\nmetadata: {a: x, a: y}\n---\n",
		"---\nname: x\ndescription: d\ncompatibility: null\n---\n",
	}
	tests[0] = "---\nname: x\ndescription: \xff\n---\n"
	for _, s := range tests {
		if _, _, err := Parse([]byte(s)); !errors.Is(err, ErrInvalidFrontmatter) {
			t.Errorf("expected invalid, got %v", err)
		}
	}
}

func TestBodyAndOptionalFields(t *testing.T) {
	in := []byte("---\nname: test\ndescription: |\n  one\n  two\ncompatibility: stable\nlicense: MIT\nallowed-tools: 'Read Write'\nmetadata: {author: Joe}\nz: x\na: y\n---\n\xffbody\r\n")
	h, b, err := Parse(in)
	if err != nil || h.Description != "one\ntwo\n" || h.Compatibility != "stable" || !bytes.Equal(b, []byte("\xffbody\r\n")) || strings.Join(h.ExtraKeys, ",") != "a,z" {
		t.Fatalf("%+v %q %v", h, b, err)
	}
}
