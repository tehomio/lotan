package redact

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// Value returns v, a decoded JSON value, with every string redacted. A
// string under a key that Secrets treats as a credential assignment
// ("token", "password", ...) is replaced whole. Scrubbing values rather than
// the marshalled JSON keeps the result valid JSON, which a pattern such as
// Bearer's \S+ would not.
func Value(v any) any {
	switch x := v.(type) {
	case string:
		return Secrets(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = Value(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			// Key sensitivity is decided on the key alone: a value that
			// also holds another pattern must not leave the rest of a
			// credential behind.
			if s, ok := e.(string); ok && s != "" && Secrets(k+"=x") != Secrets(k)+"=x" {
				e = Placeholder
			} else {
				e = Value(e)
			}
			out[Secrets(k)] = e
		}
		return out
	}
	return v
}

// JSON returns raw with every string value redacted as Value does, still
// valid JSON (numbers kept verbatim). ok is false when raw is not a single
// JSON value; the caller then falls back to scrubbing it as text.
func JSON(raw []byte) (out []byte, ok bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(Value(v)); err != nil {
		return nil, false
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), true
}
