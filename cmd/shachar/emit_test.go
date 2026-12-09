package main

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func emitCapture(t *testing.T) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, err bytes.Buffer
	oldOut, oldErr := emitOut, emitErr
	emitOut, emitErr = &out, &err
	t.Cleanup(func() { emitOut, emitErr = oldOut, oldErr })
	return &out, &err
}

// TestEmitJSONEscapingAndKeyOrderBytes pins emit's --json spelling: struct
// field order is kept, HTML escaping is off (<&> stays literal), non-ASCII is
// literal UTF-8, and DEL is written as \u007f by term.EscapeJSONControls
// (tevel-m9zu6.159).
func TestEmitJSONEscapingAndKeyOrderBytes(t *testing.T) {
	out, stderr := emitCapture(t)
	emit(struct {
		Z string `json:"z"`
		A string `json:"a"`
	}{"<&>\x7f", "é"}, "ignored", true)
	if stderr.Len() != 0 {
		t.Fatalf("emit JSON wrote stderr: %s", stderr.String())
	}
	const want = "{\n  \"z\": \"<&>\\u007f\",\n  \"a\": \"é\"\n}\n"
	if out.String() != want {
		t.Fatalf("emit JSON bytes = %q, want %q", out.String(), want)
	}
}

func TestEmitToTextHasExactlyOneTrailingNewline(t *testing.T) {
	var stdout, stderr bytes.Buffer
	emitTo(&stdout, &stderr, nil, "result\n\n", false)
	if got := stdout.String(); got != "result\n" {
		t.Fatalf("emitTo text = %q, want one trailing newline", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("emitTo text wrote stderr: %q", stderr.String())
	}
}

func TestEmitRefusesUnsupportedValueOnStderr(t *testing.T) {
	out, stderr := emitCapture(t)
	emit(map[string]any{"value": make(chan int)}, "ignored", true)
	if out.Len() != 0 {
		t.Fatalf("emit refusal wrote stdout: %q", out.String())
	}
	const want = "could not render JSON output: json: unsupported type: chan int\n"
	if stderr.String() != want {
		t.Fatalf("emit stderr = %q, want %q", stderr.String(), want)
	}
}

func TestEmitRefusesNonFiniteNumbers(t *testing.T) {
	for name, value := range map[string]any{
		"NaN float":       math.NaN(),
		"NaN json.Number": json.Number("NaN"),
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			emitTo(&stdout, &stderr, map[string]any{"v": value}, "ignored", true)
			if stdout.Len() != 0 {
				t.Fatalf("non-finite value wrote stdout: %q", stdout.String())
			}
			if !strings.HasPrefix(stderr.String(), "could not render JSON output: ") {
				t.Fatalf("stderr = %q, want the render diagnostic", stderr.String())
			}
		})
	}
}

func TestEmitToEncoderErrorUsesOnlySuppliedStderr(t *testing.T) {
	globalOut, globalErr := emitCapture(t)
	var stdout, stderr bytes.Buffer

	emitTo(&stdout, &stderr, map[string]any{"bad": make(chan int)}, "ignored", true)

	if stdout.Len() != 0 {
		t.Fatalf("emitTo error wrote supplied stdout: %s", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("emitTo error did not report to supplied stderr")
	}
	if globalOut.Len() != 0 || globalErr.Len() != 0 {
		t.Fatalf("emitTo error touched global streams: stdout=%q stderr=%q", globalOut.String(), globalErr.String())
	}
}

// TestEncodeJSONDocumentEscapesTerminalControls pins tevel-m9zu6.159: DEL,
// the 8-bit CSI U+009B and a bidi override in a --json payload are written
// as \uXXXX escapes, not raw, and the document still decodes to the input.
func TestEncodeJSONDocumentEscapesTerminalControls(t *testing.T) {
	const title = "\x7f\u009b\u202e"
	got, err := encodeJSONDocument(map[string]string{"title": title})
	if err != nil {
		t.Fatal(err)
	}
	const want = "{\n  \"title\": \"\\u007f\\u009b\\u202e\"\n}"
	if string(got) != want {
		t.Fatalf("encodeJSONDocument = %q, want %q", got, want)
	}
	var back map[string]string
	if err := json.Unmarshal(got, &back); err != nil || back["title"] != title {
		t.Fatalf("decoded title = %q (err %v), want %q", back["title"], err, title)
	}
}
