package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/worktrees"
)

// worktreeSyncRunner is the git runner used by `shachar worktrees setup|sync|cleanup`.
// Tests may swap it; nil falls back to process.Default.
var worktreeSyncRunner process.Runner = process.Default

type worktreeStopPayload struct {
	Action string `json:"action"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

func writeWorktreeJSON(stdout io.Writer, payload any) int {
	enc, err := json.Marshal(payload)
	if err != nil {
		return worktrees.ExitRefused
	}
	if _, err := fmt.Fprintln(stdout, string(enc)); err != nil {
		return exitUsage
	}
	return worktrees.ExitOK
}

func writeWorktreeStop(stdout io.Writer, action string, err error) int {
	if stop, ok := worktrees.AsStopError(err); ok {
		if code := writeWorktreeJSON(stdout, worktreeStopPayload{
			Action: action,
			Status: stop.Status,
			Reason: stop.Reason,
		}); code == exitUsage {
			return exitUsage
		}
		return stop.Code
	}
	if code := writeWorktreeJSON(stdout, worktreeStopPayload{
		Action: action,
		Status: "unverified",
		Reason: "git-error",
	}); code == exitUsage {
		return exitUsage
	}
	return worktrees.ExitRefused
}

func runWorktreesSetup(argv []string, opts options, stdout, stderr io.Writer) int {
	var repo, worktree, branch, base string
	fs := newSubcommandFlags("worktrees setup")
	fs.StringVar(&repo, "repo", "", "repository root")
	fs.StringVar(&worktree, "worktree", "", "target linked worktree path")
	fs.StringVar(&branch, "branch", "", "branch name to check out or create")
	fs.StringVar(&base, "base", "origin/main", "base ref when creating a new branch")
	if code, ok := parseNoPositional(fs, argv, worktreesSetupUsage, stdout, stderr); !ok {
		return code
	}
	if repo == "" {
		repo = opts.repo
	}
	if repo == "" || worktree == "" || branch == "" {
		return worktreesError(stderr, "%s: worktrees setup requires --repo, --worktree, and --branch\n", config.Program)
	}
	res, err := worktrees.Setup(worktreeSyncRunner, repo, worktree, branch, base)
	if err != nil {
		return writeWorktreeStop(stdout, "setup", err)
	}
	return writeWorktreeJSON(stdout, res)
}

func runWorktreesSync(argv []string, stdout, stderr io.Writer) int {
	var worktree, base, strategy string
	fs := newSubcommandFlags("worktrees sync")
	fs.StringVar(&worktree, "worktree", "", "linked worktree path to sync")
	fs.StringVar(&base, "base", "origin/main", "base ref to merge or rebase onto")
	fs.StringVar(&strategy, "strategy", "merge", "sync strategy: merge or rebase")
	if code, ok := parseNoPositional(fs, argv, worktreesSyncUsage, stdout, stderr); !ok {
		return code
	}
	if worktree == "" {
		return worktreesError(stderr, "%s: worktrees sync requires --worktree\n", config.Program)
	}
	if strategy != "merge" && strategy != "rebase" {
		return worktreesError(stderr, "%s: worktrees sync: --strategy must be merge or rebase\n", config.Program)
	}
	res, err := worktrees.Sync(worktreeSyncRunner, worktree, base, strategy, nil)
	if err != nil {
		return writeWorktreeStop(stdout, "sync", err)
	}
	return writeWorktreeJSON(stdout, res)
}

func runWorktreesCleanup(argv []string, opts options, stdout, stderr io.Writer) int {
	var repo, worktree, branch, base string
	var force bool
	fs := newSubcommandFlags("worktrees cleanup")
	fs.StringVar(&repo, "repo", "", "repository root")
	fs.StringVar(&worktree, "worktree", "", "linked worktree path to remove")
	fs.StringVar(&branch, "branch", "", "branch name to delete (defaults to worktree branch)")
	fs.StringVar(&base, "base", "origin/main", "base ref for ancestry check")
	fs.BoolVar(&force, "force", false, "skip ancestry check and force worktree removal")
	if code, ok := parseNoPositional(fs, argv, worktreesCleanupUsage, stdout, stderr); !ok {
		return code
	}
	if repo == "" {
		repo = opts.repo
	}
	if repo == "" || worktree == "" {
		return worktreesError(stderr, "%s: worktrees cleanup requires --repo and --worktree\n", config.Program)
	}
	res, err := worktrees.Cleanup(worktreeSyncRunner, repo, worktree, branch, base, force)
	if err != nil {
		return writeWorktreeStop(stdout, "cleanup", err)
	}
	return writeWorktreeJSON(stdout, res)
}

func worktreesSetupUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s worktrees setup --repo PATH --worktree PATH --branch NAME [--base REF]\n", config.Program)
}

func worktreesSyncUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s worktrees sync --worktree PATH [--base REF] [--strategy merge|rebase]\n", config.Program)
}

func worktreesCleanupUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s worktrees cleanup --repo PATH --worktree PATH [--branch NAME] [--base REF] [--force]\n", config.Program)
}
