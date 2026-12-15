package config

import (
	"strconv"
	"testing"
)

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

	cfg := mustLoadLocal(t, "[multiplexer]\nbackend = \"herdr\"\npanes_per_tab = 3\n")
	if cfg.Multiplexer != (Multiplexer{Backend: "herdr", PanesPerTab: 3}) {
		t.Errorf("Multiplexer = %+v, want {herdr 3}", cfg.Multiplexer)
	}
}
