package main

import (
	"os"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/store"
)

func TestLoopRegistrationAttachedStampsItsOwnPID(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	reg, err := conductAttachedLoopRegistration(config.DefaultConfig(t.TempDir()), "", herdrInsideEnv, multiplexer.BackendHerdr)
	if err != nil {
		t.Fatalf("attached herdr loop: %v", err)
	}
	if reg == nil || reg.LoopPID == nil || *reg.LoopPID != os.Getpid() {
		t.Fatalf("registration = %+v, want loop_pid %d", reg, os.Getpid())
	}
}

func TestServeRegistrationCarriesNoLoopPID(t *testing.T) {
	reg := conductRegistration("rust", "Rust", nil, fleets.SourceServe)
	if reg.LoopPID != nil {
		t.Fatalf("serve registration loop_pid = %d, want none", *reg.LoopPID)
	}
}

func TestBuildSeamsBindsTheLoopLivenessSignal(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	seams := buildSeams(cfg, store.New(cfg, nil), options{}, "", true, nil)
	if seams.Signal == nil {
		t.Fatal("buildSeams left Seams.Signal nil; want fleets.KillSignal()")
	}
	if err := seams.Signal(os.Getpid()); err != nil {
		t.Fatalf("Signal(own pid) = %v, want nil", err)
	}
}
