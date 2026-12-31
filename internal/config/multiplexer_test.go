package config

import (
	"os"
	"strconv"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#The [multiplexer] table (R1)
func TestMultiplexerDefaults(t *testing.T) {
	if got := DefaultMultiplexer(); got != (Multiplexer{Backend: "auto", PanesPerTab: 2}) {
		t.Errorf("DefaultMultiplexer() = %+v, want {auto 2}", got)
	}
	if got := DefaultConfig("/repo").Multiplexer; got != DefaultMultiplexer() {
		t.Errorf("DefaultConfig().Multiplexer = %+v, want %+v", got, DefaultMultiplexer())
	}
	cfg := mustLoad(t, "")
	if cfg.Multiplexer != DefaultMultiplexer() {
		t.Errorf("empty layer Multiplexer = %+v, want %+v", cfg.Multiplexer, DefaultMultiplexer())
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#The [multiplexer] table (R1)
func TestMultiplexerValidation(t *testing.T) {
	mustRefuseLocal(t, "[multiplexer]\nbackend = \"screen\"\n",
		`[multiplexer] backend must be one of auto, zellij, herdr, herdr-core, tmux, headless, not "screen"`)
	mustRefuseLocal(t, "[multiplexer]\npanes_per_tab = 0\n",
		"[multiplexer] panes_per_tab must be at least 1, not 0")
	mustRefuseLocal(t, "[multiplexer]\npanes_per_tab = -3\n",
		"[multiplexer] panes_per_tab must be at least 1, not -3")
	mustRefuseLocal(t, "[multiplexer]\npanes_per_tab = 17\n",
		"[multiplexer] panes_per_tab must be at most 16, not 17")
	mustRefuseLocal(t, "[multiplexer]\npanes_per_tab = 9223372036854775807\n",
		"[multiplexer] panes_per_tab must be at most 16, not 9223372036854775807")
	mustRefuseLocal(t, "[multiplexer]\nfoo = 1\n", `unknown key "multiplexer.foo"`)

	for _, b := range []string{"auto", "zellij", "herdr", "herdr-core", "tmux", "headless"} {
		t.Run(b, func(t *testing.T) {
			cfg := mustLoadLocal(t, "[multiplexer]\nbackend = \""+b+"\"\n")
			if cfg.Multiplexer.Backend != b {
				t.Errorf("Backend = %q, want %q", cfg.Multiplexer.Backend, b)
			}
		})
	}

	// Load stores multiplexer.Parse's result, not the raw string, so a
	// consumer comparing cfg.Multiplexer.Backend directly sees the same
	// canonical name Detect would resolve.
	for _, tc := range []struct{ raw, want string }{
		{"", "auto"},
		{"HERDR", "herdr"},
		{" zellij ", "zellij"},
		{"Auto", "auto"},
	} {
		t.Run("normalises "+strconv.Quote(tc.raw), func(t *testing.T) {
			cfg := mustLoadLocal(t, "[multiplexer]\nbackend = "+strconv.Quote(tc.raw)+"\n")
			if cfg.Multiplexer.Backend != tc.want {
				t.Errorf("Backend = %q, want %q", cfg.Multiplexer.Backend, tc.want)
			}
		})
	}

	if got := mustLoadLocal(t, "[multiplexer]\npanes_per_tab = 16\n").Multiplexer.PanesPerTab; got != MaxPanesPerTab {
		t.Errorf("PanesPerTab at the cap = %d, want %d", got, MaxPanesPerTab)
	}

	cfg := mustLoadLocal(t, "[multiplexer]\nbackend = \"herdr\"\npanes_per_tab = 3\nspace = \"  sp-main  \"\n")
	if cfg.Multiplexer != (Multiplexer{Backend: "herdr", PanesPerTab: 3, Space: "sp-main"}) {
		t.Errorf("Multiplexer = %+v, want {herdr 3 sp-main}", cfg.Multiplexer)
	}
	if got := mustLoadLocal(t, "[multiplexer]\nspace = \"   \"\n").Multiplexer.Space; got != "" {
		t.Errorf("blank space = %q, want empty", got)
	}
	for _, bad := range []string{"\"sp\\n1\"", "\"sp\\r1\"", "\"sp\\t1\"", "\"sp\\u001b[31m\""} {
		mustRefuseLocal(t, "[multiplexer]\nspace = "+bad+"\n",
			"[multiplexer] space must not contain newlines or control characters")
	}
	// [multiplexer] space is local-only: the committed layer may not set it.
	mustRefuse(t, "[multiplexer]\nspace = \"sp-main\"\n", "local layer")
}

func TestLoadMultiplexerUserGlobal(t *testing.T) {
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if got, err := LoadMultiplexer(home); err != nil || got != DefaultMultiplexer() {
		t.Fatalf("missing file: LoadMultiplexer = %+v, %v; want defaults", got, err)
	}
	home = writeServerConfig(t, "[multiplexer]\nbackend = \"herdr-core\"\nspace = \" sp-global \"\n")
	got, err := LoadMultiplexer(home)
	if err != nil {
		t.Fatalf("LoadMultiplexer: %v", err)
	}
	if got != (Multiplexer{Backend: "herdr-core", PanesPerTab: 2, Space: "sp-global"}) {
		t.Errorf("LoadMultiplexer = %+v, want {herdr-core 2 sp-global}", got)
	}
	badHome := writeServerConfig(t, "[multiplexer]\nspace = \"bad\\nspace\"\n")
	if _, err := LoadMultiplexer(badHome); err == nil {
		t.Error("LoadMultiplexer accepted newline in space, want error")
	}
}
