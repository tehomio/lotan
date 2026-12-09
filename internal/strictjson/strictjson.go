// Package strictjson decodes exactly one JSON value and REJECTS anything
// left over. It exists because Go's json.Decoder does not do that on its
// own: Decode consumes one JSON value and returns nil, silently ignoring
// whatever follows, so `{"id":"a"} {"id":"b"}` decodes as {id:a} with
// err == nil. json.Unmarshal does not have this hole, but callers reach for
// the streaming Decoder when they need UseNumber(), and a decode through it
// always needs a second Decode call checked against io.EOF. One shared
// decode-and-refuse mechanism, exercised by one test, is the only shape
// where a future edit cannot drop the trailing check from one caller while
// leaving it in the others.
//
// NON-FINITE TOKENS ARE REFUSED. Bare NaN, Infinity and -Infinity are not
// valid JSON; Decode refuses them like any other syntax error. No shachar
// writer emits them: encoding/json refuses non-finite floats. A
// valid-syntax number whose magnitude overflows, such as 1e999, still
// decodes as json.Number.
//
// Decode DOES NOT STRIP and DOES NOT NARROW. Both are caller decisions, and
// the callers differ on both; each caller documents its own two decisions
// where it makes them.
//
// ENCODING IS NOT HERE. Writers use stdlib encoding/json over a typed
// struct at their own call site.
//
// This package imports nothing from this module, so depending on it can
// never pull a caller's own package back in.
package strictjson

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// errTrailingContent is unexported on purpose. Decode returns two distinct
// errors - the decoder's own, and this sentinel for trailing content - but
// no caller outside this package can TELL THEM APART, and none wants to:
// all of them map any error onto their own single degradation or refusal.
// This package's own test asserts errors.Is against it in-package; nothing
// outside strictjson needs the sentinel. Exporting it is a decision to take
// when a caller that would branch on the difference actually appears.
var errTrailingContent = errors.New("trailing content after the JSON value")

// Decode decodes exactly one JSON value from text and rejects any content
// left over. Numbers
// decode as json.Number (UseNumber is load-bearing: a plain decode into
// `any` makes every number a float64, which silently loses integers past
// 2^53; UseNumber keeps an integer literal's text exact). Bare NaN,
// Infinity and -Infinity are refused like any other syntax error. Decode
// neither strips surrounding whitespace beyond what encoding/json already
// tolerates as legal JSON, nor narrows the returned value to any
// particular shape - both are caller decisions.
func Decode(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errTrailingContent
	}
	return parsed, nil
}
