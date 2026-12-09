package main

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
)

func hardeningCfg(t *testing.T) config.Config {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	return cfg
}

func refuseHerdr(t *testing.T) {
	t.Helper()
	old := herdrRunner
	herdrRunner = refusingRunner{t}
	t.Cleanup(func() { herdrRunner = old })
}

func TestAmbientClientKeepsInsideSemantics(t *testing.T) {
	refuseHerdr(t)
	cfg := hardeningCfg(t)
	in := newAmbientMultiplexer(cfg, multiplexer.BackendHerdr, map[string]string{"HERDR_ENV": "1"})
	if !in.Inside() || in.RequireInside() != nil {
		t.Fatal("herdr with HERDR_ENV should be inside")
	}
	out := newAmbientMultiplexer(cfg, multiplexer.BackendHerdr, map[string]string{})
	if out.Inside() || out.RequireInside() == nil {
		t.Fatal("herdr without HERDR_ENV should be outside")
	}
	if !newAmbientMultiplexer(cfg, multiplexer.BackendZellij, map[string]string{"ZELLIJ": "0"}).Inside() {
		t.Fatal("zellij with ZELLIJ should be inside")
	}
	if newAmbientMultiplexer(cfg, multiplexer.BackendZellij, map[string]string{}).Inside() {
		t.Fatal("zellij with empty env should be outside")
	}
}

func TestResolveSeamMultiplexersBogusFlagCarriesDetectError(t *testing.T) {
	cfg := hardeningCfg(t)
	env := map[string]string{}
	_, want := multiplexer.Detect("bogus", cfg.Multiplexer.Backend, env)
	if want == nil {
		t.Fatal("Detect accepted bogus")
	}
	m := resolveSeamMultiplexers(cfg, "bogus", "", env)
	if _, err := m.scheduler(); err == nil || err.Error() != want.Error() {
		t.Fatalf("scheduler err = %v, want %v", err, want)
	}
	if c, err := m.operations(); err == nil || err.Error() != want.Error() || c != nil {
		t.Fatalf("operations = %v, %v; want nil, %v", c, err, want)
	}
}

func TestResolveSeamMultiplexersCarriesHerdrSessionRefusal(t *testing.T) {
	refuseHerdr(t)
	cfg := hardeningCfg(t)
	m := resolveSeamMultiplexers(cfg, "herdr", "", map[string]string{"HERDR_ENV": "1", "HERDR_SESSION": "-bad"})
	_, err := m.scheduler()
	requireHerdrSessionRefusal(t, err)
	_, err = m.operations()
	requireHerdrSessionRefusal(t, err)
}

func TestBuildSeamsBogusFlagErrorsWithoutPanic(t *testing.T) {
	cfg := hardeningCfg(t)
	seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "bogus"}, "", false, nil)
	if s, err := seams.MakeScheduler(cfg, nil, nil); err == nil || s != nil {
		t.Fatalf("MakeScheduler = %v, %v", s, err)
	}
	if c, err := seams.MakeCompactor(cfg, nil, "", ""); err == nil || c != nil {
		t.Fatalf("MakeCompactor = %v, %v", c, err)
	}
}

func TestResolveSeamMultiplexersValid(t *testing.T) {
	cfg := hardeningCfg(t)
	m := resolveSeamMultiplexers(cfg, "zellij", "named", map[string]string{"ZELLIJ": "0"})
	sched, err := m.scheduler()
	if err != nil || !sched.Inside() {
		t.Fatalf("scheduler inside=%v err=%v", sched.ambient != nil && sched.Inside(), err)
	}
	if op, err := m.operations(); err != nil || op == nil {
		t.Fatalf("operations = %v, %v", op, err)
	}
}

func TestNewMultiplexerNilEnvValidatesProcessEnv(t *testing.T) {
	badHerdrSessionEnv(t)
	cfg := hardeningCfg(t)
	_, err := newMultiplexer(cfg, multiplexer.BackendHerdr, "", nil)
	requireHerdrSessionRefusal(t, err)
}

func TestBuildMultiplexerNilEnvValidatesProcessEnv(t *testing.T) {
	badHerdrSessionEnv(t)
	cfg := hardeningCfg(t)
	_, err := buildMultiplexer(cfg, "herdr", "", nil)
	requireHerdrSessionRefusal(t, err)
}

func TestNewMultiplexerNilEnvExplicitSessionWins(t *testing.T) {
	badHerdrSessionEnv(t)
	cfg := hardeningCfg(t)
	c, err := newMultiplexer(cfg, multiplexer.BackendHerdr, "named", nil)
	if err != nil || c == nil {
		t.Fatalf("got %v, %v", c, err)
	}
}
