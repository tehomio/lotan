package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

// TestConstructMultiplexerHerdrClientPersistsIntoStateDir proves the herdr
// client built for the fleet records a new tab's root pane in cfg.StateDir.
func TestConstructMultiplexerHerdrClientPersistsIntoStateDir(t *testing.T) {
	cfg := fleetCfg(t)
	cfg.Multiplexer.PanesPerTab = 2
	r := &process.RecordingRunner{}
	r.Register([]string{herdr.Bin, "--session", "fleet", "tab", "create"},
		`{"id":"x","result":{"tab":{"tab_id":"w1:t2","workspace_id":"w1"},"root_pane":{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1"}}}`, 0)
	herdrRunner = r
	t.Cleanup(func() { herdrRunner = nil })

	mux, err := newMultiplexer(cfg, multiplexer.BackendHerdr, "fleet", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mux.NewTab("w1", "slaves", "/repo"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(cfg.StateDir, herdr.FreshStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"session:fleet"`, `"w1:t2"`, `"w1:p2"`, `"w1"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("state file %s lacks %s", body, want)
		}
	}
}
