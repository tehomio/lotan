package hubvault

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ErrPolicyParse is returned when a Vault ACL policy cannot be parsed as valid
// JSON or HCL syntax.
var ErrPolicyParse = errors.New("hubvault: invalid vault ACL policy")

// ACLRule represents one path rule in a parsed Vault ACL policy.
type ACLRule struct {
	Path         string
	Capabilities []string
}

// ACLPolicy is a parsed Vault ACL policy containing zero or more path rules.
type ACLPolicy struct {
	Rules []ACLRule
}

var validCapabilities = map[string]bool{
	"create":    true,
	"read":      true,
	"update":    true,
	"patch":     true,
	"delete":    true,
	"list":      true,
	"sudo":      true,
	"deny":      true,
	"subscribe": true,
	"scan":      true,
	"root":      true,
}

func legacyPolicyCapabilities(legacy string) ([]string, error) {
	switch legacy {
	case "read":
		return []string{"read", "list"}, nil
	case "write":
		return []string{"create", "read", "update", "delete", "list"}, nil
	case "sudo":
		return []string{"create", "read", "update", "delete", "list", "sudo"}, nil
	case "deny":
		return []string{"deny"}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported legacy policy %q", ErrPolicyParse, legacy)
	}
}

func validateCapabilities(caps []string) error {
	for _, c := range caps {
		if !validCapabilities[c] {
			return fmt.Errorf("%w: unsupported capability %q", ErrPolicyParse, c)
		}
	}
	return nil
}

// ParseACLPolicy parses a HashiCorp Vault ACL policy document in either JSON
// (`{"path": {...}}`) or HCL (`path "..." { ... }`) format. Any syntax error
// or unsupported capability/legacy policy fails closed with ErrPolicyParse.
func ParseACLPolicy(raw string) (*ACLPolicy, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return &ACLPolicy{}, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		return parseJSONACLPolicy(trimmed)
	}
	return parseHCLACLPolicy(trimmed)
}

func parseJSONACLPolicy(raw string) (*ACLPolicy, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPolicyParse, err)
	}
	for k := range top {
		if k != "path" {
			return nil, fmt.Errorf("%w: unexpected top-level JSON key %q", ErrPolicyParse, k)
		}
	}
	pathRaw, ok := top["path"]
	if !ok {
		return &ACLPolicy{}, nil
	}
	var paths map[string]json.RawMessage
	if err := json.Unmarshal(pathRaw, &paths); err != nil {
		return nil, fmt.Errorf("%w: invalid path map: %v", ErrPolicyParse, err)
	}
	keys := make([]string, 0, len(paths))
	for k := range paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pol := &ACLPolicy{Rules: make([]ACLRule, 0, len(keys))}
	for _, pathKey := range keys {
		var entry struct {
			Capabilities []string `json:"capabilities"`
			Policy       string   `json:"policy"`
		}
		if err := json.Unmarshal(paths[pathKey], &entry); err != nil {
			return nil, fmt.Errorf("%w: invalid rule for %q: %v", ErrPolicyParse, pathKey, err)
		}
		caps, err := mergeRuleCapabilities(entry.Capabilities, entry.Policy)
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, ACLRule{
			Path:         strings.TrimPrefix(pathKey, "/"),
			Capabilities: caps,
		})
	}
	return pol, nil
}

func mergeRuleCapabilities(caps []string, legacy string) ([]string, error) {
	if err := validateCapabilities(caps); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(caps)+6)
	out = append(out, caps...)
	if legacy != "" {
		legCaps, err := legacyPolicyCapabilities(legacy)
		if err != nil {
			return nil, err
		}
		out = append(out, legCaps...)
	}
	return dedupeSortedStrings(out), nil
}

// ---- Minimal pure-Go HCL parser for Vault ACL policies ----

type hclParser struct {
	src string
	pos int
}

func parseHCLACLPolicy(src string) (*ACLPolicy, error) {
	p := &hclParser{src: src}
	pol := &ACLPolicy{}
	for {
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, err
		}
		if p.eof() {
			return pol, nil
		}
		ident, err := p.readIdent()
		if err != nil {
			return nil, err
		}
		if ident != "path" {
			return nil, fmt.Errorf("%w: unexpected top-level identifier %q", ErrPolicyParse, ident)
		}
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, err
		}
		rulePath, err := p.readString()
		if err != nil {
			return nil, err
		}
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, err
		}
		if !p.consume('{') {
			return nil, fmt.Errorf("%w: expected '{' after path %q", ErrPolicyParse, rulePath)
		}
		caps, legacy, err := p.parsePathBlock()
		if err != nil {
			return nil, err
		}
		merged, err := mergeRuleCapabilities(caps, legacy)
		if err != nil {
			return nil, err
		}
		pol.Rules = append(pol.Rules, ACLRule{
			Path:         strings.TrimPrefix(rulePath, "/"),
			Capabilities: merged,
		})
	}
}

func (p *hclParser) parsePathBlock() ([]string, string, error) {
	var (
		caps   []string
		legacy string
	)
	for {
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, "", err
		}
		if p.eof() {
			return nil, "", fmt.Errorf("%w: unterminated path block", ErrPolicyParse)
		}
		if p.consume('}') {
			return caps, legacy, nil
		}
		key, err := p.readIdent()
		if err != nil {
			return nil, "", err
		}
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, "", err
		}
		switch key {
		case "capabilities":
			if !p.consume('=') {
				return nil, "", fmt.Errorf("%w: expected '=' after capabilities", ErrPolicyParse)
			}
			list, err := p.readStringList()
			if err != nil {
				return nil, "", err
			}
			caps = append(caps, list...)
		case "policy":
			if !p.consume('=') {
				return nil, "", fmt.Errorf("%w: expected '=' after policy", ErrPolicyParse)
			}
			if err := p.skipSpaceAndComments(); err != nil {
				return nil, "", err
			}
			val, err := p.readString()
			if err != nil {
				return nil, "", err
			}
			if _, err := legacyPolicyCapabilities(val); err != nil {
				return nil, "", err
			}
			legacy = val
		default:
			// Safely skip parameter blocks (allowed_parameters, denied_parameters,
			// required_parameters, min_wrapping_ttl, control_group, etc.) while
			// still verifying balanced HCL syntax.
			if p.consume('=') {
				if err := p.skipValue(); err != nil {
					return nil, "", err
				}
			} else if p.peek() == '{' {
				if err := p.skipBalanced('{', '}'); err != nil {
					return nil, "", err
				}
			} else {
				return nil, "", fmt.Errorf("%w: expected '=' or '{' after %q", ErrPolicyParse, key)
			}
		}
	}
}

func (p *hclParser) readStringList() ([]string, error) {
	if err := p.skipSpaceAndComments(); err != nil {
		return nil, err
	}
	if !p.consume('[') {
		return nil, fmt.Errorf("%w: expected '[' for capabilities list", ErrPolicyParse)
	}
	var out []string
	for {
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, err
		}
		if p.eof() {
			return nil, fmt.Errorf("%w: unterminated list", ErrPolicyParse)
		}
		if p.consume(']') {
			return out, nil
		}
		s, err := p.readString()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		if err := p.skipSpaceAndComments(); err != nil {
			return nil, err
		}
		if p.consume(',') {
			continue
		}
		if p.consume(']') {
			return out, nil
		}
		return nil, fmt.Errorf("%w: expected ',' or ']' in list", ErrPolicyParse)
	}
}

func (p *hclParser) skipValue() error {
	if err := p.skipSpaceAndComments(); err != nil {
		return err
	}
	if p.eof() {
		return fmt.Errorf("%w: unexpected EOF in value", ErrPolicyParse)
	}
	switch p.peek() {
	case '"':
		_, err := p.readString()
		return err
	case '[':
		return p.skipBalanced('[', ']')
	case '{':
		return p.skipBalanced('{', '}')
	default:
		// Scalar token (number, bool, identifier, duration like 5m).
		start := p.pos
		for !p.eof() {
			c := p.src[p.pos]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',' || c == '}' || c == ']' || c == '#' {
				break
			}
			if c == '/' && p.pos+1 < len(p.src) && (p.src[p.pos+1] == '/' || p.src[p.pos+1] == '*') {
				break
			}
			p.pos++
		}
		if p.pos == start {
			return fmt.Errorf("%w: unexpected character %q in value", ErrPolicyParse, p.src[p.pos])
		}
		return nil
	}
}

func (p *hclParser) skipBalanced(openCh, closeCh byte) error {
	if !p.consume(openCh) {
		return fmt.Errorf("%w: expected %q", ErrPolicyParse, openCh)
	}
	depth := 1
	for depth > 0 {
		if err := p.skipSpaceAndComments(); err != nil {
			return err
		}
		if p.eof() {
			return fmt.Errorf("%w: unterminated %q block", ErrPolicyParse, openCh)
		}
		c := p.src[p.pos]
		switch c {
		case '"':
			if _, err := p.readString(); err != nil {
				return err
			}
		case openCh:
			depth++
			p.pos++
		case closeCh:
			depth--
			p.pos++
		default:
			p.pos++
		}
	}
	return nil
}

func (p *hclParser) readIdent() (string, error) {
	if p.eof() {
		return "", fmt.Errorf("%w: unexpected EOF", ErrPolicyParse)
	}
	start := p.pos
	for !p.eof() {
		c := p.src[p.pos]
		isFirst := p.pos == start
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' ||
			(!isFirst && ((c >= '0' && c <= '9') || c == '-'))
		if !valid {
			break
		}
		p.pos++
	}
	if p.pos == start {
		return "", fmt.Errorf("%w: expected identifier at %q", ErrPolicyParse, p.src[p.pos])
	}
	return p.src[start:p.pos], nil
}

func (p *hclParser) readString() (string, error) {
	if !p.consume('"') {
		return "", fmt.Errorf("%w: expected '\"'", ErrPolicyParse)
	}
	var b strings.Builder
	for !p.eof() {
		c := p.src[p.pos]
		p.pos++
		switch c {
		case '"':
			return b.String(), nil
		case '\n', '\r':
			return "", fmt.Errorf("%w: unterminated string literal", ErrPolicyParse)
		case '\\':
			if p.eof() {
				return "", fmt.Errorf("%w: unterminated escape sequence", ErrPolicyParse)
			}
			esc := p.src[p.pos]
			p.pos++
			switch esc {
			case '"', '\\', '/':
				b.WriteByte(esc)
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				return "", fmt.Errorf("%w: invalid escape \\%c", ErrPolicyParse, esc)
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", fmt.Errorf("%w: unterminated string literal", ErrPolicyParse)
}

func (p *hclParser) skipSpaceAndComments() error {
	for !p.eof() {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			p.pos++
			continue
		}
		if c == '#' {
			p.skipLine()
			continue
		}
		if c == '/' && p.pos+1 < len(p.src) {
			next := p.src[p.pos+1]
			if next == '/' {
				p.pos += 2
				p.skipLine()
				continue
			}
			if next == '*' {
				p.pos += 2
				end := strings.Index(p.src[p.pos:], "*/")
				if end < 0 {
					return fmt.Errorf("%w: unterminated block comment", ErrPolicyParse)
				}
				p.pos += end + 2
				continue
			}
		}
		return nil
	}
	return nil
}

func (p *hclParser) skipLine() {
	for !p.eof() && p.src[p.pos] != '\n' {
		p.pos++
	}
}

func (p *hclParser) eof() bool { return p.pos >= len(p.src) }

func (p *hclParser) peek() byte { return p.src[p.pos] }

func (p *hclParser) consume(ch byte) bool {
	if !p.eof() && p.src[p.pos] == ch {
		p.pos++
		return true
	}
	return false
}

// ---- Vault ACL path matching & evaluation ----

type ruleSpecificity struct {
	rulePath         string
	isWildcard       bool
	firstWildcardPos int
	hasGlob          bool
	plusCount        int
}

func matchRule(rulePath, target string) (ruleSpecificity, bool) {
	rulePath = strings.TrimPrefix(rulePath, "/")
	hasGlob := strings.HasSuffix(rulePath, "*")
	prefix := rulePath
	if hasGlob {
		prefix = rulePath[:len(rulePath)-1]
	}

	rSegs := strings.Split(prefix, "/")
	plusCount := 0
	firstPlusPos := -1
	offset := 0
	for i, seg := range rSegs {
		if seg == "+" {
			plusCount++
			if firstPlusPos < 0 {
				firstPlusPos = offset
			}
		}
		offset += len(seg)
		if i < len(rSegs)-1 {
			offset++ // '/'
		}
	}

	isWildcard := hasGlob || plusCount > 0
	if !isWildcard {
		if rulePath != target {
			return ruleSpecificity{}, false
		}
		return ruleSpecificity{rulePath: rulePath, isWildcard: false}, true
	}

	if hasGlob {
		if plusCount == 0 {
			if !strings.HasPrefix(target, prefix) {
				return ruleSpecificity{}, false
			}
		} else {
			tSegs := strings.Split(target, "/")
			if len(tSegs) < len(rSegs) {
				return ruleSpecificity{}, false
			}
			for i := 0; i < len(rSegs)-1; i++ {
				if rSegs[i] == "+" {
					if tSegs[i] == "" {
						return ruleSpecificity{}, false
					}
				} else if rSegs[i] != tSegs[i] {
					return ruleSpecificity{}, false
				}
			}
			lastPrefix := rSegs[len(rSegs)-1]
			if !strings.HasPrefix(tSegs[len(rSegs)-1], lastPrefix) {
				return ruleSpecificity{}, false
			}
		}
	} else {
		// Finite-segment '+' wildcard rule (no trailing '*').
		tSegs := strings.Split(target, "/")
		if len(tSegs) != len(rSegs) {
			return ruleSpecificity{}, false
		}
		for i := range rSegs {
			if rSegs[i] == "+" {
				if tSegs[i] == "" {
					return ruleSpecificity{}, false
				}
			} else if rSegs[i] != tSegs[i] {
				return ruleSpecificity{}, false
			}
		}
	}

	firstWild := -1
	if firstPlusPos >= 0 {
		firstWild = firstPlusPos
	}
	if hasGlob {
		globPos := len(prefix)
		if firstWild < 0 || globPos < firstWild {
			firstWild = globPos
		}
	}

	return ruleSpecificity{
		rulePath:         rulePath,
		isWildcard:       true,
		firstWildcardPos: firstWild,
		hasGlob:          hasGlob,
		plusCount:        plusCount,
	}, true
}

// compareSpecificity returns >0 if a is more specific than b, <0 if less, 0 if
// tied, matching HashiCorp Vault's ACL path precedence:
// exact match beats all wildcards; among non-exact rules:
// (1) first wildcard ('+' or '*') occurs later;
// (2) not ending in '*' beats ending in '*';
// (3) fewer '+' segments;
// (4) longer path;
// (5) lexicographically greater.
func compareSpecificity(a, b ruleSpecificity) int {
	if a.isWildcard != b.isWildcard {
		if !a.isWildcard {
			return 1
		}
		return -1
	}
	if !a.isWildcard {
		return 0
	}
	if a.firstWildcardPos != b.firstWildcardPos {
		if a.firstWildcardPos > b.firstWildcardPos {
			return 1
		}
		return -1
	}
	if a.hasGlob != b.hasGlob {
		if !a.hasGlob {
			return 1
		}
		return -1
	}
	if a.plusCount != b.plusCount {
		if a.plusCount < b.plusCount {
			return 1
		}
		return -1
	}
	if len(a.rulePath) != len(b.rulePath) {
		if len(a.rulePath) > len(b.rulePath) {
			return 1
		}
		return -1
	}
	if a.rulePath != b.rulePath {
		if a.rulePath > b.rulePath {
			return 1
		}
		return -1
	}
	return 0
}

// EvaluatePolicies evaluates targetPath against one or more Vault ACL policies
// using Vault's NewACL/pathRules semantics: rules from all policies are merged
// by exact normalized rule path (unioning capabilities per pattern with "deny"
// winning on that pattern), then one most-specific winning rule is selected.
// "root" allows read; "sudo" alone does not imply "read"; "deny" yields no
// read capability.
func EvaluatePolicies(policies []*ACLPolicy, targetPath string) (capabilities []string, allowedRead bool) {
	target := strings.TrimPrefix(targetPath, "/")
	merged := make(map[string]map[string]bool)

	for _, pol := range policies {
		if pol == nil {
			continue
		}
		for _, rule := range pol.Rules {
			p := strings.TrimPrefix(rule.Path, "/")
			caps, ok := merged[p]
			if !ok {
				caps = make(map[string]bool, len(rule.Capabilities))
				merged[p] = caps
			}
			for _, c := range rule.Capabilities {
				caps[c] = true
			}
		}
	}

	var (
		matched  bool
		bestSpec ruleSpecificity
		bestCaps map[string]bool
	)
	for rulePath, caps := range merged {
		spec, ok := matchRule(rulePath, target)
		if !ok {
			continue
		}
		if !matched || compareSpecificity(spec, bestSpec) > 0 {
			matched = true
			bestSpec = spec
			bestCaps = caps
		}
	}

	if !matched {
		return nil, false
	}
	if bestCaps["deny"] {
		return []string{"deny"}, false
	}
	if len(bestCaps) == 0 {
		return nil, false
	}
	caps := make([]string, 0, len(bestCaps))
	for c := range bestCaps {
		caps = append(caps, c)
	}
	sort.Strings(caps)
	allowedRead = slices.Contains(caps, "read") || slices.Contains(caps, "root")
	return caps, allowedRead
}

func dedupeSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	cp := append([]string(nil), in...)
	sort.Strings(cp)
	out := cp[:0]
	for _, s := range cp {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}
