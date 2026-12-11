package multiplexer

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

func TestDetectTable(t *testing.T) {
	cases := []struct {
		name             string
		flag, configured string
		env              map[string]string
		want             Backend
		wantSource       Source
		wantErr          bool
	}{
		{"flag beats config and env", "herdr", "zellij", map[string]string{"ZELLIJ": "1"}, BackendHerdr, SourceFlag, false},
		{"config beats env", "", "herdr", map[string]string{"ZELLIJ": "0"}, BackendHerdr, SourceConfig, false},
		{"config zellij beats herdr env", "", "zellij", map[string]string{"HERDR_ENV": "1"}, BackendZellij, SourceConfig, false},
		{"explicit auto flag overrides config", "auto", "zellij", map[string]string{"HERDR_ENV": ""}, BackendHerdr, SourceEnvHerdr, false},
		{"empty value counts", "", "", map[string]string{"HERDR_ENV": ""}, BackendHerdr, SourceEnvHerdr, false},
		{"auto config zellij env", "", "auto", map[string]string{"ZELLIJ": ""}, BackendZellij, SourceEnvZellij, false},
		{"both present herdr wins", "", "", map[string]string{"HERDR_ENV": "1", "ZELLIJ": "1"}, BackendHerdr, SourceEnvHerdr, false},
		{"nil env", "", "", nil, BackendZellij, SourceDefault, false},
		{"empty env", "", "", map[string]string{}, BackendZellij, SourceDefault, false},
		{"flag trimmed and folded", " HERDR ", "", nil, BackendHerdr, SourceFlag, false},
		{"whitespace flag is unset", "   ", "herdr", nil, BackendHerdr, SourceConfig, false},
		{"config not parsed when flag set", "zellij", "screen", nil, BackendZellij, SourceFlag, false},
		{"auto flag over herdr config, zellij marker", "auto", "herdr", map[string]string{"ZELLIJ": ""}, BackendZellij, SourceEnvZellij, false},
		{"auto flag over herdr config, no marker", " AUTO ", "herdr", nil, BackendZellij, SourceDefault, false},
		{"hc marker wins over herdr and zellij", "", "", map[string]string{"HC_TERMINAL_ID": "t1", "HERDR_ENV": "1", "ZELLIJ": "1"}, BackendHerdrCore, SourceEnvHerdrCore, false},
		{"hc empty value counts", "", "auto", map[string]string{"HC_TERMINAL_ID": ""}, BackendHerdrCore, SourceEnvHerdrCore, false},
		{"hc socket alone is no marker", "", "", map[string]string{"HC_TERMINAL_SOCKET": "/x", "HC_SCOPE": "s"}, BackendZellij, SourceDefault, false},
		{"config zellij beats hc env", "", "zellij", map[string]string{"HC_TERMINAL_ID": "t"}, BackendZellij, SourceConfig, false},
		{"flag herdr-core beats config", " Herdr-Core ", "zellij", nil, BackendHerdrCore, SourceFlag, false},
		{"config herdr-core", "", "herdr-core", map[string]string{"HERDR_ENV": ""}, BackendHerdrCore, SourceConfig, false},
		{"flag tmux", " TMUX ", "", nil, BackendTmux, SourceFlag, false},
		{"config tmux beats every marker", "", "tmux", map[string]string{"HC_TERMINAL_ID": "t", "HERDR_ENV": "1", "ZELLIJ": "1"}, BackendTmux, SourceConfig, false},
		{"tmux marker alone", "", "", map[string]string{"TMUX": "/tmp/tmux-1000/default,123,0"}, BackendTmux, SourceEnvTmux, false},
		{"empty tmux marker counts", "", "auto", map[string]string{"TMUX": ""}, BackendTmux, SourceEnvTmux, false},
		{"zellij marker outranks tmux", "", "", map[string]string{"ZELLIJ": "0", "TMUX": "x"}, BackendZellij, SourceEnvZellij, false},
		{"herdr marker outranks tmux", "", "", map[string]string{"HERDR_ENV": "1", "TMUX": "x"}, BackendHerdr, SourceEnvHerdr, false},
		{"hc marker outranks tmux", "", "", map[string]string{"HC_TERMINAL_ID": "t", "TMUX": "x"}, BackendHerdrCore, SourceEnvHerdrCore, false},
		{"headless flag", "headless", "", map[string]string{"TMUX": "x"}, BackendHeadless, SourceFlag, false},
		{"headless is never auto-detected", "", "", map[string]string{"HEADLESS": "1"}, BackendZellij, SourceDefault, false},
		{"bad flag", "screen", "", nil, "", "", true},
		{"bad config", "", "screen", nil, "", "", true},
		{"whitespace flag falls through to bad config", "  ", "screen", nil, "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Detect(c.flag, c.configured, c.env)
			gotWS, src, errWS := DetectWithSource(c.flag, c.configured, c.env)
			if got != gotWS || (err == nil) != (errWS == nil) {
				t.Errorf("Detect = %q, %v; DetectWithSource = %q, %v", got, err, gotWS, errWS)
			}
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				if !errors.Is(err, errs.ErrConfig) {
					t.Errorf("not ErrConfig: %v", err)
				}
				if !strings.Contains(err.Error(), "auto, zellij, herdr, herdr-core, tmux, headless") || !strings.Contains(err.Error(), `"screen"`) {
					t.Errorf("message %q", err.Error())
				}
				if src != "" {
					t.Errorf("source on error = %q, want empty", src)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want || got == BackendAuto {
				t.Errorf("got %q, want %q", got, c.want)
			}
			if src != c.wantSource {
				t.Errorf("source = %q, want %q", src, c.wantSource)
			}
		})
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Backend{"": BackendAuto, " Zellij ": BackendZellij, "auto": BackendAuto, "HERDR": BackendHerdr, " Herdr-Core ": BackendHerdrCore, " TMUX ": BackendTmux, "Headless": BackendHeadless} {
		got, err := Parse(in)
		if err != nil || got != want {
			t.Errorf("Parse(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := Parse("screen"); err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Errorf("Parse(screen) err = %v", err)
	}
}

func TestBackendNamesIsTheParseSet(t *testing.T) {
	if got, want := BackendNames(), "auto, zellij, herdr, herdr-core, tmux, headless"; got != want {
		t.Fatalf("BackendNames() = %q, want %q", got, want)
	}
	for _, name := range strings.Split(BackendNames(), ", ") {
		if got, err := Parse(name); err != nil || string(got) != name {
			t.Errorf("Parse(%q) = %q, %v; every listed name must parse to itself", name, got, err)
		}
	}
	_, err := Parse("screen")
	if err == nil || !strings.Contains(err.Error(), "one of "+BackendNames()+", not") {
		t.Errorf("Parse(screen) err = %v, want the BackendNames list", err)
	}
}
