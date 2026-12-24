//go:build race

package main

import (
	"os"
	"strings"
	"syscall"
)

// raceNoExitSleep is GORACE's setting that ends the race runtime's
// one-second sleep at process exit, which the suite's own environment sets
// (internal/itest/harness_test.go).
const raceNoExitSleep = "atexit_sleep_ms=0"

// init has a race-built seam lotan whose environment lost GORACE run again
// with it. The updater's children (`update --assets-only`, the post-swap
// and post-rollback health probes) run under an allowlisted environment
// (update.UserScopeEnv) that drops GORACE, and every such child would
// otherwise sleep a second at exit: that is most of a hub-following worker's
// update and rollback under -race. Test wiring only, like everything in this
// command.
func init() {
	if strings.Contains(os.Getenv("GORACE"), "atexit_sleep_ms") {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	env := []string{"GORACE=" + strings.TrimSpace(os.Getenv("GORACE")+" "+raceNoExitSleep)}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GORACE=") {
			env = append(env, kv)
		}
	}
	// syscall.Exec only returns on failure; the process then runs on, with
	// the exit sleep.
	_ = syscall.Exec(exe, os.Args, env)
}
