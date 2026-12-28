// Package speclint statically checks OpenSpec behavioral specification files
// (openspec/specs/**/spec.md) against the 7 locked structural and hygiene rules
// defined by specstd: required sections (## Purpose and ## Requirements),
// unique requirement titles, required scenarios, valid relative links,
// machine-local path leaks, static secret/credential leaks, and lowercase
// kebab-case paths under openspec/specs/.
//
// A target is either a repository root (walking spec_glob, default
// openspec/specs/**/spec.md, skipping .git, .worktrees, node_modules, and
// vendor) or a single spec.md file. Every file read is bounded by
// max_file_bytes and confined to the repository root via os.Root so symlinks
// cannot escape the root. It never executes anything or touches the network.
//
// Exit semantics: Lint returns (report, nil) with report.ExitCode() == 0 when
// clean or warnings-only, 1 when any error finding is reported, and a non-nil
// error (exit 2) for invalid paths, invalid globs, unreadable or symlink-
// escaping files, or files exceeding max_file_bytes.
package speclint
