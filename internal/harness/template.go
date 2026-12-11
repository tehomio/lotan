package harness

import (
	"fmt"
	"sort"
	"strings"
)

// ExpandTemplate substitutes fields into one command-template argument: a
// doubled "{{" or "}}" is a literal brace and "{name}" is fields[name]. An
// unknown name or an unbalanced brace is a plain (not errs-wrapped) error, so
// a template bug propagates out of the scheduler's tick rather than being
// absorbed as a configuration refusal.
func ExpandTemplate(tmpl string, fields map[string]string) (string, error) {
	var b strings.Builder
	err := ScanTemplate(tmpl, b.WriteString, func(name string) error {
		val, ok := fields[name]
		if !ok {
			return fmt.Errorf(
				"worker command template %q: unknown placeholder %q (known: %s)",
				tmpl, name, knownFieldNames(fields))
		}
		b.WriteString(val)
		return nil
	})
	if err != nil {
		return "", err
	}
	return b.String(), nil
}

// ScanTemplate walks tmpl with ExpandTemplate's brace grammar, calling literal
// per literal chunk and placeholder per name, in order; an error from
// placeholder stops the scan and is returned, and an unbalanced '{' or '}' is
// an error. It is the single copy of the grammar.
func ScanTemplate(tmpl string, literal func(string) (int, error), placeholder func(name string) error) error {
	for i := 0; i < len(tmpl); {
		n := strings.IndexAny(tmpl[i:], "{}")
		if n == -1 {
			_, _ = literal(tmpl[i:])
			return nil
		}
		_, _ = literal(tmpl[i : i+n])
		i += n
		step, err := scanBrace(tmpl, i, literal, placeholder)
		if err != nil {
			return err
		}
		i += step
	}
	return nil
}

// scanBrace handles the brace at tmpl[i] and returns how many bytes it
// consumed.
func scanBrace(tmpl string, i int, literal func(string) (int, error), placeholder func(name string) error) (int, error) {
	c := tmpl[i]
	if i+1 < len(tmpl) && tmpl[i+1] == c {
		_, _ = literal(tmpl[i : i+1])
		return 2, nil
	}
	if c == '}' {
		return 0, fmt.Errorf("worker command template %q: unbalanced '}'", tmpl)
	}
	end := strings.IndexByte(tmpl[i+1:], '}')
	if end == -1 {
		return 0, fmt.Errorf("worker command template %q: unbalanced '{'", tmpl)
	}
	if err := placeholder(tmpl[i+1 : i+1+end]); err != nil {
		return 0, err
	}
	return end + 2, nil
}

// knownFieldNames renders fields' keys, sorted, for an error message.
func knownFieldNames(fields map[string]string) string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
