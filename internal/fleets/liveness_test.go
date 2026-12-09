package fleets

import (
	"os"
	"syscall"
	"testing"
)

func TestStaleLoopTable(t *testing.T) {
	sources := []string{SourceLoop, SourceAttach, SourceServe, SourceConfig}
	signals := map[string]ProcessSignal{
		"alive": func(int) error { return nil },
		"esrch": func(int) error { return syscall.ESRCH },
		"eperm": func(int) error { return syscall.EPERM },
		"nil":   nil,
	}
	for _, src := range sources {
		for _, hasPID := range []bool{false, true} {
			for name, sig := range signals {
				reg := mkReg("alpha")
				reg.Source = src
				if hasPID {
					reg.LoopPID = intPtr(4242)
				}
				want := src == SourceLoop && hasPID && name == "esrch"
				if got := StaleLoop(reg, sig); got != want {
					t.Errorf("source=%s pid=%v signal=%s: got %v, want %v", src, hasPID, name, got, want)
				}
			}
		}
	}
	// A wrapped ESRCH still counts.
	reg := loopReg("alpha", intPtr(1))
	if !StaleLoop(reg, func(int) error { return &os.SyscallError{Syscall: "kill", Err: syscall.ESRCH} }) {
		t.Error("wrapped ESRCH not stale")
	}
}
