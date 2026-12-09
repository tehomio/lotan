package config

import (
	"strings"
	"testing"
)

func TestWorktreeSweepKeysDefaults(t *testing.T) {
	cfg := mustLoad(t, "[worktree]\n")
	if !cfg.Worktree.SweepEnabled {
		t.Errorf("sweep_enabled = false, want the default true")
	}
	if cfg.Worktree.SweepGraceDays != 7 {
		t.Errorf("sweep_grace_days = %d, want the default 7", cfg.Worktree.SweepGraceDays)
	}
	if cfg.Worktree.SweepRefRetentionDays != 30 {
		t.Errorf("sweep_ref_retention_days = %d, want the default 30", cfg.Worktree.SweepRefRetentionDays)
	}
}

func TestWorktreeSweepKeysRoundTrip(t *testing.T) {
	cfg := mustLoad(t, "[worktree]\nsweep_enabled = false\nsweep_grace_days = 0\nsweep_ref_retention_days = 0\n")
	if cfg.Worktree.SweepEnabled {
		t.Errorf("sweep_enabled = true, want false")
	}
	if cfg.Worktree.SweepGraceDays != 0 {
		t.Errorf("sweep_grace_days = %d, want 0 accepted", cfg.Worktree.SweepGraceDays)
	}
	if cfg.Worktree.SweepRefRetentionDays != 0 {
		t.Errorf("sweep_ref_retention_days = %d, want 0 accepted", cfg.Worktree.SweepRefRetentionDays)
	}
}

func TestWorktreeSweepKeysRefuseNegativeDays(t *testing.T) {
	mustRefuse(t, "[worktree]\nsweep_grace_days = -1\n", "worktree.sweep_grace_days must not be negative")
	mustRefuse(t, "[worktree]\nsweep_ref_retention_days = -1\n", "worktree.sweep_ref_retention_days must not be negative")
}

func TestWorktreeSweepKeysRefuseWrongType(t *testing.T) {
	_, err := loadNeutral(t, "[worktree]\nsweep_grace_days = \"7\"\n")
	if err == nil {
		t.Fatalf("sweep_grace_days = \"7\" was accepted, want the decoder to refuse a string")
	}
	if !strings.Contains(err.Error(), "sweep_grace_days") {
		t.Errorf("error = %q, want it to name sweep_grace_days", err)
	}
}
