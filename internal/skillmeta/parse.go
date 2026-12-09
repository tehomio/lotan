// Package skillmeta reads Agent Skills frontmatter without changing the body.
package skillmeta

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

var ErrNoFrontmatter = errors.New("no frontmatter")
var ErrInvalidFrontmatter = errors.New("invalid frontmatter")

type Header struct {
	Name, Description      string
	DisableModelInvocation bool
	Compatibility          string
	ExtraKeys              []string
}

func invalid(reason string, line int, field string) error {
	return fmt.Errorf("%w: %s (line %d, field %s)", ErrInvalidFrontmatter, reason, line, field)
}

func Parse(input []byte) (Header, []byte, error) {
	var zero Header
	data := bytes.TrimPrefix(input, []byte("\xef\xbb\xbf"))
	end := bytes.IndexByte(data, '\n')
	if end < 0 {
		end = len(data)
	}
	if string(bytes.TrimSuffix(data[:end], []byte("\r"))) != "---" {
		return zero, input, ErrNoFrontmatter
	}
	if end == len(data) {
		return zero, nil, invalid("missing closing delimiter", 0, "")
	}
	raw, body, err := delimit(data, end+1)
	if err != nil {
		return zero, nil, err
	}
	h, err := decode(raw)
	if err != nil {
		return zero, nil, err
	}
	return h, body, nil
}

func delimit(data []byte, start int) ([]byte, []byte, error) {
	pos := start
	for pos <= len(data) {
		next := bytes.IndexByte(data[pos:], '\n')
		lineEnd := len(data)
		after := len(data)
		if next >= 0 {
			lineEnd = pos + next
			after = lineEnd + 1
		}
		if string(bytes.TrimSuffix(data[pos:lineEnd], []byte("\r"))) == "---" {
			raw := data[start:pos]
			if len(raw) > 65536 {
				return nil, nil, invalid("header too large", 0, "")
			}
			if !utf8.Valid(raw) {
				return nil, nil, invalid("invalid UTF-8", 0, "")
			}
			return raw, data[after:], nil
		}
		if pos-start > 65536 {
			return nil, nil, invalid("header too large", 0, "")
		}
		if next < 0 {
			break
		}
		pos = after
	}
	return nil, nil, invalid("missing closing delimiter", 0, "")
}

func validate(n *yaml.Node, depth int) error {
	if depth > 32 {
		return invalid("nesting limit", n.Line, "")
	}
	if n.Anchor != "" || n.Kind == yaml.AliasNode {
		return invalid("anchors and aliases are not allowed", n.Line, "")
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" || k.Value == "<<" {
				return invalid("invalid mapping key", k.Line, "")
			}
			if seen[k.Value] {
				return invalid("duplicate key", k.Line, "")
			}
			seen[k.Value] = true
		}
	}
	for _, child := range n.Content {
		if err := validate(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func decode(raw []byte) (Header, error) {
	var h Header
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return h, invalid("malformed YAML", 0, "")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return h, invalid("multiple or malformed documents", 0, "")
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return h, invalid("expected mapping", 0, "")
	}
	root := doc.Content[0]
	if err := validate(root, 1); err != nil {
		return h, err
	}
	found := map[string]bool{}
	for i := 0; i < len(root.Content); i += 2 {
		k, v := root.Content[i].Value, root.Content[i+1]
		found[k] = true
		if err := decodeField(&h, k, v); err != nil {
			return Header{}, err
		}
	}
	for _, k := range []string{"name", "description"} {
		if !found[k] {
			return Header{}, invalid("missing required field", 0, k)
		}
	}
	sort.Strings(h.ExtraKeys)
	return h, nil
}

func decodeField(h *Header, k string, v *yaml.Node) error {
	switch k {
	case "name", "description", "compatibility", "license", "allowed-tools":
		return decodeStringField(h, k, v)
	case "disable-model-invocation":
		return decodeBooleanField(h, k, v)
	case "metadata":
		return validateMetadata(v, k)
	default:
		h.ExtraKeys = append(h.ExtraKeys, k)
	}
	return nil
}

func validateMetadata(v *yaml.Node, k string) error {
	if v.Kind != yaml.MappingNode {
		return invalid("expected mapping", v.Line, k)
	}
	for j := 1; j < len(v.Content); j += 2 {
		if v.Content[j].Kind != yaml.ScalarNode || v.Content[j].Tag != "!!str" {
			return invalid("expected string value", v.Content[j].Line, k)
		}
	}
	return nil
}

func decodeStringField(h *Header, k string, v *yaml.Node) error {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || ((k == "name" || k == "description" || k == "compatibility") && strings.TrimSpace(v.Value) == "") {
		return invalid("expected nonblank string", v.Line, k)
	}
	switch k {
	case "name":
		h.Name = v.Value
	case "description":
		h.Description = v.Value
	case "compatibility":
		h.Compatibility = v.Value
	}
	return nil
}

func decodeBooleanField(h *Header, k string, v *yaml.Node) error {
	if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" {
		return invalid("expected boolean", v.Line, k)
	}
	h.DisableModelInvocation = v.Value == "true" || v.Value == "True" || v.Value == "TRUE"
	return nil
}
