package cli

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worktreesweep"
	"github.com/tehomio/lotan/internal/zellij"
)

// buildScheduler wires the production worktree sweep into the scheduler, so
// the tick can reach it; the scheduler gates on [worktree] sweep_enabled.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Loop worktree sweep reports every removal and keep
func TestFleetSchedulerWiresWorktreeSweep(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	st := store.New(cfg, nil)

	built, err := buildScheduler(cfg, zellij.Adapt(zellij.NewFake()), "session:test", st, false, "", nil, nil)
	if err != nil {
		t.Fatalf("buildScheduler: %v", err)
	}
	if _, ok := built.Sweeper.(*worktreesweep.Sweeper); !ok || built.Sweeper == nil {
		t.Fatalf("Sweeper = %T, want a non-nil *worktreesweep.Sweeper", built.Sweeper)
	}
}
