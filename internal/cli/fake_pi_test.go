package cli

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// fakePiSpending writes a pi that answers every trial with answer and
// reports token usage from an unpriced model with no cost of its own.
func fakePiSpending(t *testing.T, answer string) string {
	t.Helper()
	event, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "provider": "nowhere", "model": "unpriced-1",
		"usage":   map[string]any{"input": 10, "output": 5, "totalTokens": 15},
		"content": []any{map[string]any{"type": "text", "text": answer}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	writeFiles(t, filepath.Dir(path), map[string]string{"pi": "#!/bin/sh\nprintf '%s\\n' '" + string(event) + "'\n"})
	return path
}

// fakeModelPi answers DONE as provider acme, model m, so its suite results
// are reuse candidates.
func fakeModelPi(t *testing.T) string {
	t.Helper()
	event, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "stopReason": "stop", "provider": "acme", "model": "m",
		"content": []any{map[string]any{"type": "text", "text": "DONE"}}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pi")
	writeFiles(t, filepath.Dir(path), map[string]string{"pi": "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo '0.0.0-test'; exit 0; fi\nprintf '%s\\n' '" + string(event) + "'\n"})
	return path
}
