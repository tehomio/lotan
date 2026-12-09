package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/multiplexer"
)

// TestConfigDocumentReportsMultiplexerFromConfig pins that the config document's
// multiplexer section is read from the loaded [multiplexer] table rather than
// hard-coded to the defaults. The goldens only ever resolve the defaults
// (auto, 2), so a document that ignored cfg.Multiplexer would stay green there.
//
// The config command reports the configuration only; it does not detect the
// backend the running process is inside. The herdr and zellij markers are
// cleared anyway so the assertion cannot depend on the host session.
func TestConfigDocumentReportsMultiplexerFromConfig(t *testing.T) {
	isolateEnvironment(t)
	for _, name := range []string{multiplexer.EnvHerdrInside, multiplexer.EnvZellijInside} {
		// Setenv registers the restore; Unsetenv makes the variable absent, since
		// the markers count by presence.
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("could not unset %s: %v", name, err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	schedulerTOML := fleetSchedulerTOML + `
[multiplexer]
backend = "herdr"
panes_per_tab = 3
`
	target := writeTempRepo(t, schedulerTOML)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", target, "--json", "config"}, &stdout, &stderr); code != exitOK {
		t.Fatalf("`config` exited %d for %s\nstderr:\n%s", code, target, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("`config` wrote to stderr on success:\n%s", stderr.String())
	}

	var document struct {
		Multiplexer map[string]any `json:"multiplexer"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &document); err != nil {
		t.Fatalf("`config` did not print a JSON document: %v\n%s", err, stdout.String())
	}
	want := map[string]any{"backend": "herdr", "panes_per_tab": float64(3)}
	if !reflect.DeepEqual(document.Multiplexer, want) {
		t.Errorf("multiplexer section = %v, want %v", document.Multiplexer, want)
	}
}
