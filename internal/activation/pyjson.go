// Ordered JSON values and their Python-compatible serialization. The package
// doc lives in doc.go.

package activation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// object is a JSON object that keeps its keys in insertion order, as a Python
// dict does. Its values are *object, []any, string, json.Number, bool or nil.
type object struct {
	members []member
}

type member struct {
	key string
	val any
}

// set assigns key like Python's d[key] = val: an existing key keeps its
// position and takes the new value, a new key is appended.
func (o *object) set(key string, val any) {
	for i := range o.members {
		if o.members[i].key == key {
			o.members[i].val = val
			return
		}
	}
	o.members = append(o.members, member{key, val})
}

// get returns the value of key and whether the object holds it.
func (o *object) get(key string) (any, bool) {
	for _, m := range o.members {
		if m.key == key {
			return m.val, true
		}
	}
	return nil, false
}

// clone returns a shallow copy: a new member list over the same values.
func (o *object) clone() *object {
	return &object{members: append([]member(nil), o.members...)}
}

// decodeOrdered parses exactly one JSON value from data, keeping object key
// order. Numbers stay json.Number. A repeated key keeps its first position
// and its last value, as Python's json.loads does.
func decodeOrdered(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing content after the JSON value")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '{' {
			return decodeObject(dec)
		}
		return decodeArray(dec)
	default:
		return t, nil
	}
}

func decodeObject(dec *json.Decoder) (*object, error) {
	o := &object{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		val, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		o.set(key, val)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return o, nil
}

func decodeArray(dec *json.Decoder) ([]any, error) {
	list := []any{}
	for dec.More() {
		val, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		list = append(list, val)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return list, nil
}

// dumps serializes v exactly as Python's json.dumps(v, indent=2) + "\n":
// two-space indent, ", " and ": " separators (a line break replaces the
// space after a comma), an empty object or list inline, and ensure_ascii
// string escaping with no HTML escaping.
func dumps(v any) ([]byte, error) {
	var b strings.Builder
	if err := encodeValue(&b, v, 0); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return []byte(b.String()), nil
}

func encodeValue(b *strings.Builder, v any, level int) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case string:
		writePyString(b, t)
	case json.Number:
		s, err := pyNumber(t)
		if err != nil {
			return err
		}
		b.WriteString(s)
	case *object:
		return encodeObject(b, t, level)
	case []any:
		return encodeArray(b, t, level)
	default:
		return fmt.Errorf("activation: cannot serialize %T", v)
	}
	return nil
}

func encodeObject(b *strings.Builder, o *object, level int) error {
	if len(o.members) == 0 {
		b.WriteString("{}")
		return nil
	}
	b.WriteByte('{')
	for i, m := range o.members {
		if i > 0 {
			b.WriteByte(',')
		}
		newline(b, level+1)
		writePyString(b, m.key)
		b.WriteString(": ")
		if err := encodeValue(b, m.val, level+1); err != nil {
			return err
		}
	}
	newline(b, level)
	b.WriteByte('}')
	return nil
}

func encodeArray(b *strings.Builder, list []any, level int) error {
	if len(list) == 0 {
		b.WriteString("[]")
		return nil
	}
	b.WriteByte('[')
	for i, v := range list {
		if i > 0 {
			b.WriteByte(',')
		}
		newline(b, level+1)
		if err := encodeValue(b, v, level+1); err != nil {
			return err
		}
	}
	newline(b, level)
	b.WriteByte(']')
	return nil
}

func newline(b *strings.Builder, level int) {
	b.WriteByte('\n')
	b.WriteString(strings.Repeat("  ", level))
}

// pyShortEscapes maps the characters Python's encoder writes as a
// two-character escape to that escape.
var pyShortEscapes = map[rune]string{
	'"':  `\"`,
	'\\': `\\`,
	'\n': `\n`,
	'\r': `\r`,
	'\t': `\t`,
	'\b': `\b`,
	'\f': `\f`,
}

// writePyString writes s quoted as Python's ensure_ascii encoder does: the
// two-character escapes for ", \, \n, \r, \t, \b and \f, and \uXXXX (lower
// case hex, a surrogate pair above the BMP) for every other character
// outside printable ASCII.
func writePyString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		if esc, ok := pyShortEscapes[r]; ok {
			b.WriteString(esc)
			continue
		}
		writePyRune(b, r)
	}
	b.WriteByte('"')
}

// writePyRune writes r verbatim when it is printable ASCII and otherwise as
// \uXXXX, a surrogate pair of them above the BMP.
func writePyRune(b *strings.Builder, r rune) {
	switch {
	case r >= 0x20 && r <= 0x7e:
		b.WriteRune(r)
	case r > 0xffff:
		r -= 0x10000
		fmt.Fprintf(b, `\u%04x\u%04x`, 0xd800+(r>>10), 0xdc00+(r&0x3ff))
	default:
		fmt.Fprintf(b, `\u%04x`, r)
	}
}

// pyNumber renders a decoded JSON number as Python re-emits what json.loads
// read: an integer literal as a Python int, any other literal as the repr of
// a Python float.
func pyNumber(n json.Number) (string, error) {
	lit := string(n)
	if !strings.ContainsAny(lit, ".eE") {
		if strings.Trim(lit, "-0") == "" {
			return "0", nil // -0 is the int 0
		}
		return lit, nil
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		var numErr *strconv.NumError
		if !errors.As(err, &numErr) || !errors.Is(numErr.Err, strconv.ErrRange) {
			return "", fmt.Errorf("activation: number %q: %w", lit, err)
		}
	}
	return pyFloatRepr(f), nil
}

// pyFloatRepr is Python's repr(float): the shortest round-tripping digits,
// in positional form with at least one fractional digit when the decimal
// exponent is in [-4, 16), in exponent form (two-digit minimum, explicit
// sign) otherwise.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64) // [-]d[.ddd]e±XX
	sign := ""
	if sci[0] == '-' {
		sign, sci = "-", sci[1:]
	}
	mant, expText, _ := strings.Cut(sci, "e")
	exp, _ := strconv.Atoi(expText)
	digits := strings.Replace(mant, ".", "", 1)
	if exp < -4 || exp >= 16 {
		out := digits[:1]
		if len(digits) > 1 {
			out += "." + digits[1:]
		}
		expSign := "+"
		if exp < 0 {
			expSign, exp = "-", -exp
		}
		return fmt.Sprintf("%s%se%s%02d", sign, out, expSign, exp)
	}
	if exp < 0 {
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	}
	if len(digits) <= exp+1 {
		return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
	}
	return sign + digits[:exp+1] + "." + digits[exp+1:]
}
