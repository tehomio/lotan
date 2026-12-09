package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/term"
)

// emitOut and emitErr are replaceable only for tests. They begin at the real
// process streams so command output and failures remain visible in production.
var (
	emitOut io.Writer = os.Stdout
	emitErr io.Writer = os.Stderr
)

// emit prints a command result through the process streams.
func emit(payload any, text string, asJSON bool) {
	emitTo(emitOut, emitErr, payload, text, asJSON)
}

// encodeJSONDocument is the CLI's one --json renderer: stdlib encoding/json,
// two-space indent, HTML escaping off, no trailing newline. Non-ASCII stays literal
// UTF-8 and whole floats print as 30. DEL, the C1 block and the Unicode
// format characters (bidi controls, zero-width, BOM, soft hyphen, tag
// characters) are then escaped by term.EscapeJSONControls: worker-controlled
// text reaches every --json payload, and the stdlib writes those raw. A
// value encoding/json refuses is returned as an error.
func encodeJSONDocument(payload any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return term.EscapeJSONControls(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// emitTo prints a command result as its human rendering or as indented JSON
// (see encodeJSONDocument for the JSON rendering). Every
// successful output has exactly one trailing newline, and JSON diagnostics go
// only to stderr.
func emitTo(stdout, stderr io.Writer, payload any, text string, asJSON bool) {
	if !asJSON {
		_, _ = fmt.Fprint(stdout, strings.TrimRight(text, "\n")+"\n")
		return
	}

	encoded, err := encodeJSONDocument(payload)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "could not render JSON output: %v\n", err)
		return
	}
	_, _ = fmt.Fprint(stdout, string(encoded)+"\n")
}
